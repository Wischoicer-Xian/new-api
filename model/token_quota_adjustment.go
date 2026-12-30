package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ---------------------------------------------------------------------------
// 令牌额度调整：幂等流水 + 原子调额（正向加额与收敛减额共用一条流水）
// ---------------------------------------------------------------------------

// TokenQuotaAdjustment 是对单个令牌 remain_quota 的一次调整记录。
// (user_id, idempotency_key) 唯一，调用方重试同一键最多调整一次；
// Delta 为请求量（加额正、减额负），RemainAfter - RemainBefore 是实际生效量。
// 它只改令牌额度，不改 users.quota，也不进入 Relay 的预扣与结算路径。
//
// 幂等键的比较沿用数据库默认排序规则：MySQL 默认的 *_ci 掌控大小写不敏感，
// 仅大小写不同的两个键在 MySQL 上算同一个键，在 SQLite / PostgreSQL 上算两个。
// 这个方向的差异只会把请求判成重放或冲突，不会重复调额；调用方应使用
// 由服务端派生、大小写固定的键。
type TokenQuotaAdjustment struct {
	Id             int    `json:"id"`
	UserId         int    `json:"user_id" gorm:"not null;uniqueIndex:uk_token_adj_user_idem,priority:1"`
	TokenId        int    `json:"token_id" gorm:"not null;index:idx_token_adj_token_created,priority:1"`
	IdempotencyKey string `json:"idempotency_key" gorm:"type:varchar(128);not null;uniqueIndex:uk_token_adj_user_idem,priority:2"`
	Delta          int    `json:"delta" gorm:"not null"`
	RemainBefore   int    `json:"remain_before" gorm:"not null"`
	RemainAfter    int    `json:"remain_after" gorm:"not null"`
	CreatedTime    int64  `json:"created_time" gorm:"not null;autoCreateTime;index:idx_token_adj_token_created,priority:2"`
}

func (TokenQuotaAdjustment) TableName() string {
	return "token_quota_adjustments"
}

// 错误哨兵：Controller 据此映射稳定错误码与 HTTP 状态。
var (
	ErrTokenQuotaAdjustmentInvalid     = errors.New("INVALID_ARGUMENT")
	ErrTokenQuotaAdjustmentNotFound    = errors.New("TOKEN_NOT_FOUND")
	ErrTokenQuotaAdjustmentConflict    = errors.New("QUOTA_ADJUSTMENT_CONFLICT")
	ErrTokenQuotaAdjustmentUnavailable = errors.New("TOKEN_UNAVAILABLE")
	ErrTokenQuotaInsufficient          = errors.New("QUOTA_INSUFFICIENT")
	ErrTokenUsageLogDisabled           = errors.New("USAGE_LOGS_DISABLED")
	ErrTokenEnsureConflict             = errors.New("TOKEN_CONFLICT")
	ErrTokenEnsureLimitReached         = errors.New("TOKEN_LIMIT_REACHED")
)

const (
	tokenEnsureNameMaxLen          = 50
	tokenQuotaIdempotencyKeyMaxLen = 128
	tokenQuotaPeriodMaxLen         = 64
)

var (
	tokenQuotaIdempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9:._-]{1,128}$`)
	tokenQuotaPeriodPattern         = regexp.MustCompile(`^[A-Za-z0-9:._-]*$`)
)

// sqliteTokenMutationMu 只在主库为 SQLite 时使用：SQLite 没有行锁，
// 同一进程内的「查重后创建」与「查流水后加额」靠它串行化。多进程共用一个
// SQLite 文件不是受支持的部署形态。
var sqliteTokenMutationMu sync.Mutex

func lockSQLiteTokenMutation() func() {
	if !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		return func() {}
	}
	sqliteTokenMutationMu.Lock()
	return sqliteTokenMutationMu.Unlock
}

// ---------------------------------------------------------------------------
// EnsureToken：按 (user_id, name) 原子查重或创建
// ---------------------------------------------------------------------------

// EnsureTokenRequest 描述调用方要保证存在的令牌。额度恒为 0、永不过期、
// 不允许用该令牌查询用户额度；UnlimitedQuota 恒为 false。
type EnsureTokenRequest struct {
	UserID             int
	Name               string
	ModelLimitsEnabled bool
	ModelLimits        string
}

type EnsureTokenResult struct {
	Token   Token
	Created bool
}

// EnsureToken 在一个事务内锁定用户行，按 (user_id, name) 查找未删除的令牌：
// 存在且关键属性一致则原样返回（含明文 key，调用方必须持有 reveal 权限），
// 属性不一致返回 ErrTokenEnsureConflict；不存在则创建。
// 管理员隐藏的令牌对用户侧不可见，同名时同样按冲突处理，不返回也不另建。
func EnsureToken(req EnsureTokenRequest) (*EnsureTokenResult, error) {
	if req.UserID <= 0 || req.Name == "" || len(req.Name) > tokenEnsureNameMaxLen {
		return nil, ErrTokenQuotaAdjustmentInvalid
	}
	unlock := lockSQLiteTokenMutation()
	defer unlock()

	var result EnsureTokenResult
	err := runWischoicerTx(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Select("id").Where("id = ?", req.UserID).First(&user).Error; err != nil {
			return err
		}
		var existing Token
		err := tx.Where("user_id = ? AND name = ?", req.UserID, req.Name).First(&existing).Error
		if err == nil {
			if existing.Hidden || existing.UnlimitedQuota || existing.AllowUserQuotaQuery || existing.ExpiredTime != -1 ||
				existing.ModelLimitsEnabled != req.ModelLimitsEnabled || existing.ModelLimits != req.ModelLimits {
				return ErrTokenEnsureConflict
			}
			if !existing.StrictQuotaCap {
				// 存量同名 ensure Key 幂等升级；写前清缓存，避免旧元数据留在 Redis。
				if err := invalidateTokenCacheForMutation(existing.Key); err != nil {
					return err
				}
				if err := tx.Model(&Token{}).Where("id = ?", existing.Id).
					Update("strict_quota_cap", true).Error; err != nil {
					return err
				}
				existing.StrictQuotaCap = true
			}
			result = EnsureTokenResult{Token: existing}
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var count int64
		if err := tx.Model(&Token{}).Where("user_id = ? AND hidden = false", req.UserID).Count(&count).Error; err != nil {
			return err
		}
		if int(count) >= operation_setting.GetMaxUserTokens() {
			return ErrTokenEnsureLimitReached
		}
		key, err := common.GenerateKey()
		if err != nil {
			return fmt.Errorf("generate token key: %w", err)
		}
		now := common.GetTimestamp()
		token := Token{
			UserId:             req.UserID,
			Name:               req.Name,
			Key:                key,
			Status:             common.TokenStatusEnabled,
			CreatedTime:        now,
			AccessedTime:       now,
			ExpiredTime:        -1,
			ModelLimitsEnabled: req.ModelLimitsEnabled,
			ModelLimits:        req.ModelLimits,
			StrictQuotaCap:     true,
		}
		if err := tx.Create(&token).Error; err != nil {
			return err
		}
		result = EnsureTokenResult{Token: token, Created: true}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// ---------------------------------------------------------------------------
// AdjustTokenQuota：按 (user_id, idempotency_key) 幂等增减额度
// ---------------------------------------------------------------------------

type AdjustTokenQuotaRequest struct {
	UserID  int
	TokenID int
	// Delta 为正时加额、为负时减额；MaxRemainQuota 是加额后余额的硬上限，也是 |Delta| 的上限。
	Delta          int
	IdempotencyKey string
	MaxRemainQuota int
	// RejectIfInsufficient 只对减额有效：余额不足扣满时整笔拒绝，不按实际可扣减额结算。
	RejectIfInsufficient bool
	// Period 是调用方给的周期标识，原样写进结构化日志与审计；new-api 不解释它的业务含义。
	Period string
}

type AdjustTokenQuotaResult struct {
	TokenId      int
	Delta        int
	AppliedDelta int
	RemainQuota  int
	Status       int
	Duplicate    bool
}

// tokenQuotaAdjustmentLogFields 是加额与减额共用的结构化日志字段，不含明文 Key。
func tokenQuotaAdjustmentLogFields(req AdjustTokenQuotaRequest, result AdjustTokenQuotaResult) string {
	fields := []string{
		"token_id=" + strconv.Itoa(req.TokenID),
		"user_id=" + strconv.Itoa(req.UserID),
		"delta=" + strconv.Itoa(req.Delta),
		"applied_delta=" + strconv.Itoa(result.AppliedDelta),
		"remain_quota=" + strconv.Itoa(result.RemainQuota),
		"idempotency_key=" + req.IdempotencyKey,
		"duplicate=" + strconv.FormatBool(result.Duplicate),
	}
	if req.Period != "" {
		fields = append(fields, "period="+req.Period)
	}
	return strings.Join(fields, " ")
}

func logTokenQuotaAdjustment(req AdjustTokenQuotaRequest, result AdjustTokenQuotaResult) {
	common.SysLog("token quota adjustment: " + tokenQuotaAdjustmentLogFields(req, result))
}

// tryCacheDecrease 在 Redis 里把减额与预扣串行化：缓存命中就原子扣掉 min(余额, 请求量)，
// 返回实际扣减量与扣后的权威余额；缓存未命中时先水合再试一次，仍未命中或 Redis 出错原样返回。
// 与 cacheTryReserveTokenQuota 不同，它只动 RemainQuota —— 管理减额不是模型消费，不能计入 UsedQuota。
func tryCacheDecrease(token Token, amount int, rejectIfInsufficient bool) (int, int, cacheQuotaResult, error) {
	if common.BatchUpdateEnabled {
		// 批量模式下数据库落后于缓存：把已入队、还没落库的增量补进锁定行的快照，
		// 冷缓存才不会水合出一个过期的余额。
		pending, err := pendingBatchUpdateDelta(BatchUpdateTypeTokenQuota, token.Id)
		if err != nil {
			return 0, 0, cacheQuotaMiss, err
		}
		token.RemainQuota += pending
		token.UsedQuota -= pending
	}
	applied, remain, result, err := cacheApplyTokenQuotaDecrease(token.Id, int64(amount), token.Key, rejectIfInsufficient)
	if err == nil && result == cacheQuotaMiss {
		if _, hydrateErr := cacheInitToken(token); hydrateErr == nil {
			applied, remain, result, err = cacheApplyTokenQuotaDecrease(token.Id, int64(amount), token.Key, rejectIfInsufficient)
		}
	}
	return applied, remain, result, err
}

// rollbackCacheDecrease 把缓存里已经扣掉、却没等到数据库提交的量退回去；
// 退不回去就作废整个缓存，绝不让缓存留着数据库不认的扣减。
func rollbackCacheDecrease(tokenID, applied int, tokenKey string) {
	if applied <= 0 {
		return
	}
	if cacheErr := cacheRollbackTokenQuotaDecrease(tokenID, applied, tokenKey); cacheErr != nil {
		common.SysError(common.LogText("failed to roll back cached token quota decrease: %s", cacheErr.Error()))
		if fenceErr := invalidateTokenCacheForMutation(tokenKey); fenceErr != nil {
			common.SysError(common.LogText("failed to invalidate token cache after failed quota adjustment: %s", fenceErr.Error()))
		}
	}
}

// 管理调额和严格子令牌共用账户模式。先读取直接账户的计数代次，避免持有令牌
// 或 hold 行锁等待 Redis。预读不授予操作权限，事务内仍要锁行核对归属和 Key。
func prepareTokenQuotaWrite(userID, tokenID int) (bool, directQuotaCache, error) {
	direct, err := directQuotaForAccount(DB, userID, 0)
	if err != nil || !direct || !common.RedisEnabled || common.RDB == nil {
		return direct, directQuotaCache{}, err
	}
	var token Token
	err = DB.Unscoped().Select("id", "key").Where("id = ? AND user_id = ?", tokenID, userID).Limit(1).Find(&token).Error
	if err != nil || token.Key == "" {
		return direct, directQuotaCache{}, err
	}
	return direct, captureDirectQuotaCache(0, &SettlementToken{ID: token.Id, Key: token.Key}), nil
}

// AdjustTokenQuota 在一个事务内完成「写流水 + 令牌余额调整」。
// 事务先锁令牌行再查流水，同键并发请求在行锁上排队，后来者拿到锁时流水已经可见。
// 同键且 (token_id, delta) 一致返回 Duplicate=true 且不再调额；不一致返回冲突。
//
// 加额只收仍可用的有限额令牌；减额是收紧，已停用或已过期的令牌也照常生效，
// 但被管理员隐藏、已删除或不限额的令牌两种方向都拒绝。
// 减额默认按实际可扣减额结算（余额可能是负的，此时可扣减额为 0），
// RejectIfInsufficient 要求扣满，不足时整笔拒绝。减额不改状态和已用额度。
//
// 与 TryReserveTokenQuota / Settle / Refund 的串行化点：
//   - 直接账户或不开 Redis：令牌行锁串行 Settle / Refund 的增量更新，条件更新与预扣互斥；
//     SQLite 由单写模型与 sqliteTokenMutationMu 串行，runWischoicerTx 负责 BUSY 重试。
//   - 继承模式开 Redis：预扣以缓存余额为准，所以减额先在同一段 Lua 里原子扣缓存（与预扣脚本互斥），
//     数据库在同一事务里用增量表达式追上，绝不写绝对值。直写模式下提交后作废缓存，
//     读者从数据库重新取；批量模式下缓存是权威且已含本次扣减，保留它。
//     缓存被别的变更围栏挡住时：直写模式退回数据库余额（围栏期内预扣同样走数据库），
//     批量模式拿不到权威余额，失败关闭。Redis 出错同样失败关闭。
func AdjustTokenQuota(req AdjustTokenQuotaRequest) (*AdjustTokenQuotaResult, error) {
	if req.UserID <= 0 || req.TokenID <= 0 || req.Delta == 0 || req.MaxRemainQuota <= 0 ||
		req.Delta > 0 && (req.RejectIfInsufficient || req.Delta > req.MaxRemainQuota) ||
		// 不对 req.Delta 取负：math.MinInt 的负仍是 math.MinInt，会绕过上界。
		req.Delta < 0 && req.Delta < -req.MaxRemainQuota ||
		len(req.IdempotencyKey) > tokenQuotaIdempotencyKeyMaxLen ||
		!tokenQuotaIdempotencyKeyPattern.MatchString(req.IdempotencyKey) ||
		len(req.Period) > tokenQuotaPeriodMaxLen || !tokenQuotaPeriodPattern.MatchString(req.Period) {
		return nil, ErrTokenQuotaAdjustmentInvalid
	}
	direct, counter, err := prepareTokenQuotaWrite(req.UserID, req.TokenID)
	if err != nil {
		return nil, err
	}
	unlock := lockSQLiteTokenMutation()
	defer unlock()

	var result AdjustTokenQuotaResult
	var tokenKey string
	// cacheTaken 是缓存里已经扣掉、要等数据库提交才作数的量；cacheUsed 记录余额取自缓存。
	var cacheTaken int
	var cacheUsed bool
	err = runWischoicerTxWithCommitCheck(direct, func(tx *gorm.DB) error {
		// 每次进事务都从干净的缓存开始：上一次尝试扣了却没提交（BUSY 重试）就先退回。
		rollbackCacheDecrease(req.TokenID, cacheTaken, tokenKey)
		cacheTaken, cacheUsed = 0, false
		result = AdjustTokenQuotaResult{}

		var token Token
		err := lockForUpdate(tx).Where("id = ? AND user_id = ?", req.TokenID, req.UserID).First(&token).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrTokenQuotaAdjustmentNotFound
		}
		if err != nil {
			return err
		}
		tokenKey = token.Key
		if token.Hidden {
			return ErrTokenQuotaAdjustmentNotFound
		}
		if token.UnlimitedQuota {
			return ErrTokenQuotaAdjustmentInvalid
		}
		if req.Delta > 0 && (token.Status != common.TokenStatusEnabled && token.Status != common.TokenStatusExhausted ||
			token.ExpiredTime != -1 && token.ExpiredTime < common.GetTimestamp()) {
			return ErrTokenQuotaAdjustmentUnavailable
		}
		prior, err := findTokenQuotaAdjustment(tx, req.UserID, req.IdempotencyKey)
		if err != nil {
			return err
		}
		if prior != nil {
			if prior.TokenId != req.TokenID || prior.Delta != req.Delta {
				return ErrTokenQuotaAdjustmentConflict
			}
			remain, err := currentTokenBalance(token, direct)
			if err != nil {
				return err
			}
			result = AdjustTokenQuotaResult{
				TokenId: prior.TokenId, Delta: prior.Delta, AppliedDelta: prior.RemainAfter - prior.RemainBefore,
				RemainQuota: remain, Status: token.Status, Duplicate: true,
			}
			return nil
		}

		applied, before, after := req.Delta, token.RemainQuota, token.RemainQuota+req.Delta
		if req.Delta > 0 {
			if before > req.MaxRemainQuota-req.Delta {
				return ErrTokenQuotaAdjustmentInvalid
			}
		} else {
			if !direct && common.RedisEnabled {
				var taken, remain int
				var cacheResult cacheQuotaResult
				taken, remain, cacheResult, err = tryCacheDecrease(token, -req.Delta, req.RejectIfInsufficient)
				if err != nil {
					return fmt.Errorf("token quota cache decrease unavailable: %w", err)
				}
				if cacheResult == cacheQuotaInsufficient {
					return ErrTokenQuotaInsufficient
				}
				if cacheResult != cacheQuotaOK {
					fenced := common.RDB.Exists(context.Background(), getTokenCacheFenceKey(token.Key)).Val() > 0
					if !fenced || common.BatchUpdateEnabled {
						return fmt.Errorf("token quota cache decrease unavailable: no authoritative balance in cache")
					}
				} else {
					cacheTaken, cacheUsed = taken, true
					applied, before, after = -taken, remain+taken, remain
				}
			}
			if !cacheUsed {
				applied = -min(-req.Delta, max(before, 0))
				after = before + applied
			}
			if req.RejectIfInsufficient && applied != req.Delta {
				return ErrTokenQuotaInsufficient
			}
		}
		adjustment := TokenQuotaAdjustment{
			UserId:         req.UserID,
			TokenId:        token.Id,
			IdempotencyKey: req.IdempotencyKey,
			Delta:          req.Delta,
			RemainBefore:   before,
			RemainAfter:    after,
		}
		// 唯一索引兜底：同一幂等键被并发用在另一把令牌上时插入不生效。
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&adjustment).Error; err != nil {
			return err
		}
		// 不依赖插入返回的主键或影响行数判断是否插入成功（两者都随驱动配置变化），
		// 而是回读库里的那条流水核对归属。用锁定读：MySQL 默认隔离级别下普通读
		// 看不到事务开始后才提交的那一行。
		stored, err := findTokenQuotaAdjustment(lockForUpdate(tx), req.UserID, req.IdempotencyKey)
		if err != nil {
			return err
		}
		if stored == nil || stored.TokenId != token.Id || stored.Delta != req.Delta {
			return ErrTokenQuotaAdjustmentConflict
		}
		// 走到这里流水必然是本次写入的：同一令牌的同键请求被行锁串行，
		// 拿到锁时上面的查询就会看到旧流水而直接返回。
		updates := map[string]any{"remain_quota": gorm.Expr("remain_quota + ?", applied)}
		if req.Delta > 0 && token.Status == common.TokenStatusExhausted {
			updates["status"] = common.TokenStatusEnabled
			token.Status = common.TokenStatusEnabled
		}
		// 减额不写 status。开 Redis 时基线从不因余额写 Exhausted，而批量模式下缓存哈希
		// 是权威且会被保留：只写数据库会让缓存 status=Enabled、数据库 status=Exhausted，
		// 同一把令牌是否可用取决于缓存冷热，退款之后更会永久不可用。
		// ValidateUserToken 的 remain_quota <= 0 判定已经是「额度耗尽」的语义；
		// 加额恢复 Exhausted 是既有充值路径，保留。
		update := tx.Model(&Token{}).Where("id = ?", token.Id)
		if direct && applied < 0 {
			update = update.Where("remain_quota >= ?", -applied)
		}
		written := update.Updates(updates)
		if written.Error != nil {
			return written.Error
		}
		if direct && applied != 0 && written.RowsAffected != 1 {
			return errors.New("token quota adjustment did not update the locked token")
		}
		result = AdjustTokenQuotaResult{
			TokenId: token.Id, Delta: req.Delta, AppliedDelta: applied, RemainQuota: after, Status: token.Status,
		}
		return nil
	})
	// 管理调额只改余额，加额还可能恢复状态。不能用消费增量改写 UsedQuota。
	// 事务体成功后即使提交回执丢失，也只让旧代缓存失效，重试由流水判重。
	if !result.Duplicate && result.AppliedDelta != 0 && counter.token != nil && counter.token.Key == tokenKey {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		if cacheErr := common.RDB.Eval(ctx, invalidateQuotaGeneration, []string{getTokenCacheKey(tokenKey)}, counter.tokenGeneration).Err(); cacheErr != nil {
			common.SysError(common.LogText("failed to invalidate token cache after quota adjustment: %s", quotaCacheObject("token", req.TokenID)))
		}
	}
	if err != nil {
		// 只有继承模式可能在提交前扣过缓存。
		rollbackCacheDecrease(req.TokenID, cacheTaken, tokenKey)
		return nil, err
	}
	if !direct && common.RedisEnabled && tokenKey != "" && !(cacheUsed && common.BatchUpdateEnabled) {
		// 数据库已提交；缓存只是读加速，失效失败只记日志，哈希到期后自然收敛。
		if cacheErr := invalidateTokenCacheForMutation(tokenKey); cacheErr != nil {
			common.SysError(common.LogText("failed to invalidate token cache after quota adjustment: %s", cacheErr.Error()))
		}
	}
	logTokenQuotaAdjustment(req, result)
	return &result, nil
}

// 直接账户的幂等回执以锁定行余额为准。其他账户还要计入待刷增量。
func currentTokenBalance(token Token, direct bool) (int, error) {
	if direct {
		return token.RemainQuota, nil
	}
	pending, err := pendingBatchUpdateDelta(BatchUpdateTypeTokenQuota, token.Id)
	if err != nil {
		return 0, err
	}
	return token.RemainQuota + pending, nil
}

// findTokenQuotaAdjustment 按 (user_id, idempotency_key) 找已记录的调整；没有则返回 (nil, nil)。
func findTokenQuotaAdjustment(tx *gorm.DB, userID int, idempotencyKey string) (*TokenQuotaAdjustment, error) {
	var prior TokenQuotaAdjustment
	err := tx.Where("user_id = ? AND idempotency_key = ?", userID, idempotencyKey).First(&prior).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &prior, nil
}

// ---------------------------------------------------------------------------
// Wischoicer 钱包只读查询
// ---------------------------------------------------------------------------

// TokenQuotaSolvency 是一个账号的额度兑付视图：账号余额、有限额令牌的正余额合计与负余额令牌数。
// 批量更新模式下数据库可能落后于缓存，这里报告的是数据库里的值。
type TokenQuotaSolvency struct {
	UserQuota             int
	PositiveTokenQuotaSum int
	NegativeTokenCount    int64
}

// GetTokenQuotaSolvency 用一条语句同时读账号余额与令牌余额聚合，给出同一个快照上的兑付视图；
// 分两次读会在充值到账与划拨之间拿到对不上的两个数。
func GetTokenQuotaSolvency(userID int) (*TokenQuotaSolvency, error) {
	if userID <= 0 {
		return nil, ErrTokenQuotaAdjustmentInvalid
	}
	var row struct {
		UserQuota int
		Positive  int64
		Negative  int64
	}
	found := DB.Raw(`SELECT u.quota AS user_quota,
	COALESCE(agg.positive, 0) AS positive,
	COALESCE(agg.negative, 0) AS negative
FROM users u
LEFT JOIN (
	SELECT user_id,
		SUM(CASE WHEN remain_quota > 0 THEN remain_quota ELSE 0 END) AS positive,
		SUM(CASE WHEN remain_quota < 0 THEN 1 ELSE 0 END) AS negative
	FROM tokens
	WHERE user_id = ? AND unlimited_quota = ? AND deleted_at IS NULL
	GROUP BY user_id
) agg ON agg.user_id = u.id
WHERE u.id = ? AND u.deleted_at IS NULL`, userID, false, userID).Scan(&row)
	if found.Error != nil {
		return nil, found.Error
	}
	if found.RowsAffected == 0 {
		return nil, gorm.ErrRecordNotFound
	}
	return &TokenQuotaSolvency{
		UserQuota:             row.UserQuota,
		PositiveTokenQuotaSum: int(row.Positive),
		NegativeTokenCount:    row.Negative,
	}, nil
}

// WischoicerRechargePricingConsistent 用最近一笔已入账的充值凭据复核 quotaPerCny 是否仍是
// billing 的在用汇率（billing 公式：quota = (amountCents × quotaPerCny + 50) / 100）。
// 它只能发现「已经有订单按别的汇率入账」的漂移，billing 刚改汇率而还没有新订单时发现不了；
// 调用方划拨额度必须用订单的实际入账额度，不能拿这个汇率自己算。还没有任何已入账凭据时
// 无从复核，按一致处理。
func WischoicerRechargePricingConsistent(quotaPerCny int64) (bool, error) {
	var credits []WischoicerRechargeCredit
	err := DB.Where("status = ? AND amount_cents > 0", WischoicerCreditStatusSuccess).
		Order("id DESC").Limit(1).Find(&credits).Error
	if err != nil {
		return false, err
	}
	if len(credits) == 0 {
		return true, nil
	}
	credit := credits[0]
	if quotaPerCny <= 0 || credit.AmountCents > math.MaxInt64/quotaPerCny {
		return false, nil
	}
	return int64(credit.Quota) == (credit.AmountCents*quotaPerCny+50)/100, nil
}
