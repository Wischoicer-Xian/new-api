package model

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ---------------------------------------------------------------------------
// 令牌额度正向增量：幂等流水 + 原子调额
// ---------------------------------------------------------------------------

// TokenQuotaAdjustment 是对单个令牌 remain_quota 的一次正向增量记录。
// (user_id, idempotency_key) 唯一，调用方重试同一键最多加额一次；
// 它只改令牌额度，不改 users.quota，也不进入 Relay 的预扣与结算路径。
//
// 幂等键的比较沿用数据库默认排序规则：MySQL 默认的 *_ci 掌控大小写不敏感，
// 仅大小写不同的两个键在 MySQL 上算同一个键，在 SQLite / PostgreSQL 上算两个。
// 这个方向的差异只会把请求判成重放或冲突，不会多加额度；调用方应使用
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
	ErrTokenEnsureConflict             = errors.New("TOKEN_CONFLICT")
	ErrTokenEnsureLimitReached         = errors.New("TOKEN_LIMIT_REACHED")
)

const (
	tokenEnsureNameMaxLen          = 50
	tokenQuotaIdempotencyKeyMaxLen = 128
)

var tokenQuotaIdempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9:._-]{1,128}$`)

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
// AdjustTokenQuota：按 (user_id, idempotency_key) 幂等增量调整
// ---------------------------------------------------------------------------

type AdjustTokenQuotaRequest struct {
	UserID         int
	TokenID        int
	Delta          int
	IdempotencyKey string
	// MaxRemainQuota 是调额后余额的硬上限，必须为正；没有上限的调用不被接受。
	MaxRemainQuota int
}

type AdjustTokenQuotaResult struct {
	TokenId     int
	Delta       int
	RemainQuota int
	Status      int
	Duplicate   bool
	tokenKey    string
}

// AdjustTokenQuota 在一个事务内完成「写流水 + remain_quota += delta」。
// 先锁令牌行再查流水，同键并发请求在行锁上排队，后来者拿到锁时流水已经可见。
// 同键且 (token_id, delta) 一致返回 Duplicate=true 且不再加额；不一致返回冲突。
// 只接受仍可用的有限额令牌：被人工禁用、已过期或被管理员隐藏的令牌不收额度，
// 避免钱进了用户用不了的令牌而调用方无从察觉。
func AdjustTokenQuota(req AdjustTokenQuotaRequest) (*AdjustTokenQuotaResult, error) {
	if req.UserID <= 0 || req.TokenID <= 0 || req.Delta <= 0 || req.MaxRemainQuota <= 0 ||
		req.Delta > req.MaxRemainQuota ||
		len(req.IdempotencyKey) > tokenQuotaIdempotencyKeyMaxLen ||
		!tokenQuotaIdempotencyKeyPattern.MatchString(req.IdempotencyKey) {
		return nil, ErrTokenQuotaAdjustmentInvalid
	}
	unlock := lockSQLiteTokenMutation()
	defer unlock()

	var result AdjustTokenQuotaResult
	err := runWischoicerTx(func(tx *gorm.DB) error {
		var token Token
		err := lockForUpdate(tx).Where("id = ? AND user_id = ?", req.TokenID, req.UserID).First(&token).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrTokenQuotaAdjustmentNotFound
		}
		if err != nil {
			return err
		}
		if token.Hidden {
			return ErrTokenQuotaAdjustmentNotFound
		}
		if token.UnlimitedQuota {
			return ErrTokenQuotaAdjustmentInvalid
		}
		if token.Status != common.TokenStatusEnabled && token.Status != common.TokenStatusExhausted ||
			token.ExpiredTime != -1 && token.ExpiredTime < common.GetTimestamp() {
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
			result = AdjustTokenQuotaResult{
				TokenId: prior.TokenId, Delta: prior.Delta,
				RemainQuota: token.RemainQuota, Status: token.Status, Duplicate: true,
			}
			return nil
		}
		if token.RemainQuota > req.MaxRemainQuota-req.Delta {
			return ErrTokenQuotaAdjustmentInvalid
		}
		after := token.RemainQuota + req.Delta
		adjustment := TokenQuotaAdjustment{
			UserId:         req.UserID,
			TokenId:        token.Id,
			IdempotencyKey: req.IdempotencyKey,
			Delta:          req.Delta,
			RemainBefore:   token.RemainQuota,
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
		if stored == nil {
			return ErrTokenQuotaAdjustmentConflict
		}
		if stored.TokenId != token.Id || stored.Delta != req.Delta {
			return ErrTokenQuotaAdjustmentConflict
		}
		// 走到这里流水必然是本次写入的：同一令牌的同键请求被行锁串行，
		// 拿到锁时上面的查询就会看到旧流水而直接返回。
		updates := map[string]any{"remain_quota": after}
		if token.Status == common.TokenStatusExhausted && after > 0 {
			updates["status"] = common.TokenStatusEnabled
			token.Status = common.TokenStatusEnabled
		}
		if err := tx.Model(&Token{}).Where("id = ?", token.Id).Updates(updates).Error; err != nil {
			return err
		}
		result = AdjustTokenQuotaResult{
			TokenId: token.Id, Delta: req.Delta, RemainQuota: after, Status: token.Status, tokenKey: token.Key,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// 数据库已提交；缓存只是读加速，失效失败只记日志，哈希到期后自然收敛。
	if cacheErr := invalidateTokenCacheForMutation(result.tokenKey); cacheErr != nil {
		common.SysError(common.LogText("failed to invalidate token cache after quota adjustment: %s", cacheErr.Error()))
	}
	return &result, nil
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
