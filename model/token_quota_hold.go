package model

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/bytedance/gopkg/util/gopool"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ---------------------------------------------------------------------------
// 在途预占：条件扣额 + hold 写入同事务，CAS 释放，孤儿回收
// ---------------------------------------------------------------------------

const (
	TokenQuotaHoldStatusActive   = "active"
	TokenQuotaHoldStatusReleased = "released"

	TokenQuotaHoldSourceSync = "sync"
	TokenQuotaHoldSourceTask = "task"

	TokenQuotaHoldReleasedBySettle  = "settle"
	TokenQuotaHoldReleasedByRefund  = "refund"
	TokenQuotaHoldReleasedByReclaim = "reclaim"

	// 最大任务窗口：超时后扫表回收，避免崩溃后永久占额。
	TokenQuotaHoldTimeoutSeconds = 2 * 60 * 60
	// 已释放 hold 的保留期：留给在途查询与对账排查，过期后由扫表任务删除，表不随请求数无限增长。
	TokenQuotaHoldRetentionSeconds = 7 * 24 * 60 * 60
	tokenQuotaHoldSweepLimit       = 200
	tokenQuotaHoldCleanupLimit     = 5000
)

const tokenQuotaHoldSweepIntervalSeconds = 60

// TokenQuotaHold 是一次子 Key 预扣的在途额度记录，不含业务周期语义。
// HoldID 与 #39 在 wischoicer-user 的预占记录共用；Quota 是 new-api 内部额度单位。
type TokenQuotaHold struct {
	Id      int    `json:"id"`
	HoldID  string `json:"hold_id" gorm:"column:hold_id;type:varchar(128);not null;uniqueIndex"`
	UserId  int    `json:"user_id" gorm:"not null;index:idx_token_hold_token_status,priority:1"`
	TokenId int    `json:"token_id" gorm:"not null;index:idx_token_hold_token_status,priority:2"`
	Quota   int    `json:"quota" gorm:"not null"`
	Source  string `json:"source" gorm:"type:varchar(32);not null"`
	Status  string `json:"status" gorm:"type:varchar(16);not null;index:idx_token_hold_token_status,priority:3;index:idx_token_hold_status_reserved,priority:1;index:idx_token_hold_status_released,priority:1"`
	// ReservedAt / ReleasedAt 都是 Unix 秒。
	ReservedAt int64  `json:"reserved_at" gorm:"not null;index:idx_token_hold_status_reserved,priority:2"`
	ReleasedAt int64  `json:"released_at" gorm:"index:idx_token_hold_status_released,priority:2"`
	ReleasedBy string `json:"released_by" gorm:"type:varchar(32)"`
	// RequestId 另存提交链路 ID 供对账；按它关联的查询走 request_id 索引，不扫全表。
	RequestId string `json:"request_id" gorm:"column:request_id;type:varchar(128);index"`
}

func (TokenQuotaHold) TableName() string { return "token_quota_holds" }

type ReserveTokenQuotaHoldRequest struct {
	HoldID   string
	UserID   int
	TokenID  int
	TokenKey string
	// Quota 是该 holdId 的累计目标预扣额；重复调用同值不改状态，补扣只增正差额。
	Quota     int
	Source    string
	RequestID string
}

type TokenQuotaInFlightItem struct {
	HoldID     string `json:"holdId"`
	Source     string `json:"source"`
	Quota      int    `json:"quota"`
	ReservedAt int64  `json:"reservedAt"`
	Status     string `json:"status"`
}

type TokenQuotaInFlight struct {
	TokenId       int                      `json:"tokenId"`
	InFlightQuota int                      `json:"inFlightQuota"`
	ActiveCount   int64                    `json:"activeCount"`
	Items         []TokenQuotaInFlightItem `json:"items"`
}

type tokenQuotaHoldLogFields struct {
	TokenID  int
	UserID   int
	HoldID   string
	Quota    int
	Delta    int
	Status   string
	Reason   string
	Source   string
	Released bool
}

func logTokenQuotaHold(f tokenQuotaHoldLogFields) {
	fields := []string{
		"token_id=" + strconv.Itoa(f.TokenID),
		"user_id=" + strconv.Itoa(f.UserID),
		"quota=" + strconv.Itoa(f.Quota),
		"delta=" + strconv.Itoa(f.Delta),
		"hold_id=" + f.HoldID,
		"hold_status=" + f.Status,
		"source=" + f.Source,
		"reason=" + f.Reason,
		"released=" + strconv.FormatBool(f.Released),
	}
	common.SysLog("token quota hold: " + strings.Join(fields, " "))
}

// ReserveTokenQuotaHold 把子 Key 预扣与 active hold 写入同一个事务。
// Quota 是累计目标值：同 holdId 只补正差额；已释放的 holdId 再次预扣时整笔重新预占
// （同一请求里钱包不足回退订阅等重试），上一笔既然已全额退回，就不会双扣。
// 返回 false 表示余额不足，调用方应当作「本次没有新增预扣」。
func ReserveTokenQuotaHold(req ReserveTokenQuotaHoldRequest) (bool, error) {
	if req.HoldID == "" || len(req.HoldID) > tokenQuotaIdempotencyKeyMaxLen || req.UserID <= 0 || req.TokenID <= 0 ||
		req.Quota < 0 || req.Source == "" {
		return false, fmt.Errorf("invalid token quota hold request")
	}
	if req.Quota == 0 {
		return true, nil
	}
	direct, counter, err := prepareTokenQuotaWrite(req.UserID, req.TokenID)
	if err != nil {
		return false, err
	}
	unlock := lockSQLiteTokenMutation()
	defer unlock()

	var (
		reserved     bool
		tokenKey     string
		appliedDelta int
		// cachePending 是已写入 Redis、还没等到数据库提交的净增量（预扣为负），失败时取反补回。
		cachePending int
	)
	err = runWischoicerTxWithCommitCheck(direct, func(tx *gorm.DB) error {
		// SQLite BUSY 重试整段事务时，先补回上次 Lua 里已扣但未落库的量。
		undoCacheHoldDelta(req.TokenID, tokenKey, cachePending)
		cachePending, reserved, appliedDelta = 0, false, 0

		var token Token
		if err := lockForUpdate(tx).Unscoped().Where("id = ? AND user_id = ?", req.TokenID, req.UserID).
			First(&token).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		// 缓存补偿只能用锁定行上的 Key：请求方传入的 TokenKey 允许为空。
		tokenKey = token.Key
		if token.Hidden || token.UnlimitedQuota {
			return nil
		}
		// hold 的读写一律排在令牌行锁之后：同一把令牌的预占、补扣、释放与扫表回收都先锁令牌行，
		// 锁顺序一致，补扣与回收相撞时才不会在 MySQL / PostgreSQL 上互相死锁。
		locked, err := lockTokenQuotaHold(tx, req.HoldID)
		if err != nil {
			return err
		}
		existing := locked != nil
		var hold TokenQuotaHold
		if existing {
			hold = *locked
		}
		if existing && (hold.TokenId != req.TokenID || hold.UserId != req.UserID || hold.Source != req.Source) {
			return nil
		}
		reopen := existing && hold.Status != TokenQuotaHoldStatusActive
		target := req.Quota
		if existing && !reopen && hold.Quota >= target {
			reserved = true
			return nil
		}
		delta := target
		if existing && !reopen {
			delta = target - hold.Quota
		}
		// 直接账户必须保留下方主库更新的余额条件，缓存只在提交后同步。
		if !direct && common.RedisEnabled {
			result, cacheErr := cacheTryReserveTokenQuota(req.TokenID, token.Key, int64(delta))
			if cacheErr == nil && result == cacheQuotaMiss {
				if _, hydrateErr := cacheInitToken(token); hydrateErr == nil {
					result, cacheErr = cacheTryReserveTokenQuota(req.TokenID, token.Key, int64(delta))
				}
			}
			switch {
			case cacheErr != nil:
				return fmt.Errorf("token quota hold cache unavailable: %w", cacheErr)
			case result == cacheQuotaMiss:
				return fmt.Errorf("token quota hold cache unavailable: no authoritative balance")
			case result == cacheQuotaInsufficient:
				return nil
			}
			cachePending = -delta
		}
		base := tx.Model(&Token{})
		if cachePending == 0 {
			base = base.Where("remain_quota >= ?", delta)
		}
		result := base.Where("id = ? AND user_id = ?", req.TokenID, req.UserID).Updates(map[string]any{
			"remain_quota":  gorm.Expr("remain_quota - ?", delta),
			"used_quota":    gorm.Expr("used_quota + ?", delta),
			"accessed_time": common.GetTimestamp(),
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			if direct && (token.DeletedAt.Valid || token.RemainQuota >= delta) {
				return errors.New("token quota reservation did not update the locked token")
			}
			return nil
		}
		switch {
		case !existing:
			hold = TokenQuotaHold{
				HoldID: req.HoldID, UserId: req.UserID, TokenId: req.TokenID,
				Quota: target, Source: req.Source, Status: TokenQuotaHoldStatusActive,
				ReservedAt: common.GetTimestamp(), RequestId: req.RequestID,
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&hold).Error; err != nil {
				return err
			}
		case reopen:
			reopened := tx.Model(&TokenQuotaHold{}).
				Where("id = ? AND status = ?", hold.Id, TokenQuotaHoldStatusReleased).
				Updates(map[string]any{
					"status":      TokenQuotaHoldStatusActive,
					"quota":       target,
					"reserved_at": common.GetTimestamp(),
					"released_at": 0,
					"released_by": "",
					"request_id":  req.RequestID,
				})
			if reopened.Error != nil {
				return reopened.Error
			}
			if reopened.RowsAffected != 1 {
				if direct {
					return errors.New("token quota hold was not reopened")
				}
				return nil
			}
		default:
			if err := tx.Model(&TokenQuotaHold{}).Where("id = ? AND status = ?", hold.Id, TokenQuotaHoldStatusActive).
				Update("quota", gorm.Expr("quota + ?", delta)).Error; err != nil {
				return err
			}
		}
		verified, err := lockTokenQuotaHold(tx, req.HoldID)
		if err != nil {
			return err
		}
		if verified == nil || verified.TokenId != req.TokenID || verified.UserId != req.UserID ||
			verified.Status != TokenQuotaHoldStatusActive || verified.Quota != target {
			return fmt.Errorf("token quota hold conflict: hold_id=%s", req.HoldID)
		}
		reserved, appliedDelta = true, delta
		return nil
	})
	if appliedDelta > 0 && counter.token != nil && counter.token.Key == tokenKey {
		counter.finish(-int64(appliedDelta), err)
	}
	if err != nil || !reserved {
		undoCacheHoldDelta(req.TokenID, tokenKey, cachePending)
		return false, err
	}
	logTokenQuotaHold(tokenQuotaHoldLogFields{
		TokenID: req.TokenID, UserID: req.UserID, HoldID: req.HoldID,
		Quota: req.Quota, Delta: -appliedDelta, Status: TokenQuotaHoldStatusActive,
		Reason: req.Source, Source: req.Source,
	})
	return reserved, nil
}

// undoCacheHoldDelta 撤销事务里已写入 Redis、却没等到数据库提交的净增量；
// 退不回去就作废整个缓存，绝不让缓存留着数据库不认的增量。
func undoCacheHoldDelta(tokenID int, key string, pending int) {
	if pending == 0 || key == "" || !common.RedisEnabled {
		return
	}
	if _, err := cacheApplyTokenQuotaDelta(tokenID, key, -int64(pending)); err != nil {
		common.SysError(common.LogText("failed to compensate cached token quota hold: %s", err.Error()))
		if fenceErr := invalidateTokenCacheForMutation(key); fenceErr != nil {
			common.SysError(common.LogText("failed to invalidate token cache after hold compensation: %s", fenceErr.Error()))
		}
	}
}

// lockTokenQuotaHold 在调用方已持有令牌行锁的前提下读取并锁定 hold 行，不存在时返回 nil。
// 先用普通读判断行是否存在、存在才加锁定读：对不存在的行加锁定读会在 MySQL 上落间隙锁，
// 两把不同令牌的首次预占可能因此互相死锁。令牌行锁已经串行化同一把令牌上的全部 hold 变更，
// 所以这次普通读看不到的行只可能来自别的令牌，按不存在处理是安全的。
func lockTokenQuotaHold(tx *gorm.DB, holdID string) (*TokenQuotaHold, error) {
	var probe TokenQuotaHold
	if err := tx.Select("id").Where("hold_id = ?", holdID).First(&probe).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var hold TokenQuotaHold
	if err := lockForUpdate(tx).Where("id = ?", probe.Id).First(&hold).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &hold, nil
}

// ReleaseTokenQuotaHold 用 CAS 把 active hold 释放掉并全额回补，只回补一次。
// 返回的 quota 只有赢家非零；重复释放、结算 / 退款重放都是 no-op。
func ReleaseTokenQuotaHold(holdID, reason string) (int, bool, error) {
	holdQuota, _, released, err := settleTokenQuotaHoldAt(holdID, 0, reason, common.GetTimestamp())
	return holdQuota, released, err
}

// SettleTokenQuotaHold 用 CAS 释放 active hold，并在同一事务里只把实际消费留在子 Key 上：
// 净回补 hold.Quota - min(charge, hold.Quota)，数据库与 Redis 同步。重复调用是 no-op，
// 释放没有成功时 charged 与 holdQuota 为零，调用方不得再另行扣回。
func SettleTokenQuotaHold(holdID string, charge int, reason string) (holdQuota, charged int, released bool, err error) {
	return settleTokenQuotaHoldAt(holdID, charge, reason, common.GetTimestamp())
}

func settleTokenQuotaHoldAt(holdID string, charge int, reason string, releasedAt int64) (int, int, bool, error) {
	holdQuota, credited, released, err := adjustTokenQuotaHold(holdID, true, charge, reason, releasedAt)
	return holdQuota, credited, released, err
}

// ShrinkTokenQuotaHold 把 active hold 的在途额度收敛到 target（只减不增），差额原路退回子 Key。
func ShrinkTokenQuotaHold(holdID string, target int) (int, bool, error) {
	_, credited, resized, err := adjustTokenQuotaHold(holdID, false, target, "", 0)
	return credited, resized, err
}

// adjustTokenQuotaHold 在一个事务里完成 hold 的 CAS 与子 Key 的净回补。
// release 为 true 时把 hold 置为 released 并只保留 keep 作为已消费额度；
// 为 false 时把在途额度收敛到 keep。两种情形的净回补都是「原在途额度 − keep」，
// 直接账户提交后同步原代计数，其他账户保留原有 Redis 预写和补偿。
func adjustTokenQuotaHold(holdID string, release bool, keep int, reason string, releasedAt int64) (holdQuota, credited int, changed bool, err error) {
	if holdID == "" {
		return 0, 0, false, nil
	}
	// 先无锁读取原单归属。事务内按令牌、hold 的顺序加锁后再次核对。
	var probe TokenQuotaHold
	if err := DB.Select("id", "token_id", "user_id").Where("hold_id = ? AND status = ?", holdID, TokenQuotaHoldStatusActive).First(&probe).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, 0, false, nil
		}
		return 0, 0, false, err
	}
	direct, counter, err := prepareTokenQuotaWrite(probe.UserId, probe.TokenId)
	if err != nil {
		return 0, 0, false, err
	}
	unlock := lockSQLiteTokenMutation()
	defer unlock()
	var hold TokenQuotaHold
	var token Token
	var tokenKey string
	var cachePending int
	err = runWischoicerTxWithCommitCheck(direct, func(tx *gorm.DB) error {
		undoCacheHoldDelta(hold.TokenId, tokenKey, cachePending)
		cachePending, changed = 0, false
		hold = TokenQuotaHold{}

		if err := lockForUpdate(tx).Unscoped().Select("id", "user_id", "key").Where("id = ?", probe.TokenId).First(&token).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		// 缓存补偿只能用锁定行上的 Key。
		tokenKey = token.Key
		locked, err := lockTokenQuotaHold(tx, holdID)
		if err != nil {
			return err
		}
		if locked == nil || locked.Status != TokenQuotaHoldStatusActive {
			return nil
		}
		if locked.Id != probe.Id || locked.TokenId != token.Id || locked.UserId != token.UserId || locked.UserId != probe.UserId {
			return errQuotaWriteMode
		}
		hold = *locked
		keep = min(max(keep, 0), hold.Quota)
		if !release && hold.Quota <= keep {
			return nil
		}
		credit := hold.Quota - keep
		if !direct && common.RedisEnabled {
			if _, err := cacheApplyTokenQuotaDelta(hold.TokenId, tokenKey, int64(credit)); err != nil {
				return fmt.Errorf("token quota hold cache credit unavailable: %w", err)
			}
			cachePending = credit
		}
		updates := map[string]any{"quota": keep}
		if release {
			updates["status"] = TokenQuotaHoldStatusReleased
			updates["released_at"] = releasedAt
			updates["released_by"] = reason
		}
		cas := tx.Model(&TokenQuotaHold{}).Where("id = ? AND status = ?", hold.Id, TokenQuotaHoldStatusActive)
		if !release {
			cas = cas.Where("quota = ?", hold.Quota)
		}
		result := cas.Updates(updates)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}
		// 软删令牌也要用 Unscoped 写回余额，在途结算不因令牌状态丢失回补。
		// 收敛在途额度不是一次使用：releasedAt 为 0 时不改「最后使用时间」。
		tokenUpdates := map[string]any{
			"remain_quota": gorm.Expr("remain_quota + ?", credit),
			"used_quota":   gorm.Expr("used_quota - ?", credit),
		}
		if releasedAt > 0 {
			tokenUpdates["accessed_time"] = releasedAt
		}
		written := tx.Unscoped().Model(&Token{}).Where("id = ?", hold.TokenId).Updates(tokenUpdates)
		if written.Error != nil {
			return written.Error
		}
		if direct && credit > 0 && written.RowsAffected != 1 {
			return errors.New("token quota hold refund did not update the locked token")
		}
		holdQuota, credited, changed = hold.Quota, credit, true
		return nil
	})
	if changed && credited > 0 && counter.token != nil && counter.token.Key == tokenKey {
		counter.finish(int64(credited), err)
	}
	if err != nil || !changed {
		undoCacheHoldDelta(hold.TokenId, tokenKey, cachePending)
		return 0, 0, false, err
	}
	logTokenQuotaHold(tokenQuotaHoldLogFields{
		TokenID: hold.TokenId, UserID: hold.UserId, HoldID: holdID,
		Quota: holdQuota, Delta: credited, Status: hold.Status,
		Reason: reason, Source: hold.Source, Released: release,
	})
	return holdQuota, credited, true, nil
}

// ReclaimExpiredTokenQuotaHolds 扫 active 且超时的 hold，逐条 CAS 释放并回补。
func ReclaimExpiredTokenQuotaHolds(now int64, limit int) (int, error) {
	if limit <= 0 {
		limit = tokenQuotaHoldSweepLimit
	}
	var holds []TokenQuotaHold
	if err := DB.Where("status = ? AND reserved_at < ?", TokenQuotaHoldStatusActive, now-TokenQuotaHoldTimeoutSeconds).
		Order("reserved_at ASC").Limit(limit).Find(&holds).Error; err != nil {
		return 0, err
	}
	count := 0
	for _, hold := range holds {
		_, _, released, err := settleTokenQuotaHoldAt(hold.HoldID, 0, TokenQuotaHoldReleasedByReclaim, now)
		if err != nil {
			return count, err
		}
		if released {
			count++
		}
	}
	return count, nil
}

// DeleteReleasedTokenQuotaHolds 删除保留期之外的已释放 hold，返回删除行数。
// 先按主键分批取出再删除：PostgreSQL 的 DELETE 不支持 LIMIT，三种数据库走同一条路径。
func DeleteReleasedTokenQuotaHolds(now int64) (int64, error) {
	var ids []int
	if err := DB.Model(&TokenQuotaHold{}).
		Where("status = ? AND released_at > 0 AND released_at < ?", TokenQuotaHoldStatusReleased, now-TokenQuotaHoldRetentionSeconds).
		Order("released_at ASC").Limit(tokenQuotaHoldCleanupLimit).Pluck("id", &ids).Error; err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	result := DB.Where("id IN ?", ids).Delete(&TokenQuotaHold{})
	return result.RowsAffected, result.Error
}

// GetTokenQuotaInFlight 只读投影：停用、过期、软删的 Key 仍可查，跨用户按不存在处理。
func GetTokenQuotaInFlight(userID, tokenID int) (*TokenQuotaInFlight, error) {
	if userID <= 0 || tokenID <= 0 {
		return nil, ErrTokenQuotaAdjustmentInvalid
	}
	var token Token
	err := DB.Unscoped().Select("id", "user_id", "hidden").
		Where("id = ? AND user_id = ?", tokenID, userID).First(&token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && token.Hidden {
		return nil, ErrTokenQuotaAdjustmentNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("resolve token for in-flight holds: %w", err)
	}
	var holds []TokenQuotaHold
	if err := DB.Where("token_id = ? AND user_id = ? AND status = ?", tokenID, userID, TokenQuotaHoldStatusActive).
		Order("reserved_at ASC").Order("id ASC").Find(&holds).Error; err != nil {
		return nil, err
	}
	summary := &TokenQuotaInFlight{TokenId: tokenID, Items: []TokenQuotaInFlightItem{}}
	for _, hold := range holds {
		summary.InFlightQuota += hold.Quota
		summary.ActiveCount++
		summary.Items = append(summary.Items, TokenQuotaInFlightItem{
			HoldID: hold.HoldID, Source: hold.Source, Quota: hold.Quota,
			ReservedAt: hold.ReservedAt, Status: hold.Status,
		})
	}
	return summary, nil
}

var tokenQuotaHoldSweepGuard atomic.Bool

// StartTokenQuotaHoldSweep 启动 master 节点上的孤儿 hold 回收扫表任务。
func StartTokenQuotaHoldSweep() {
	if !common.IsMasterNode {
		return
	}
	gopool.Go(func() {
		common.SysLog(common.LogText("token quota hold sweep task started"))
		ticker := time.NewTicker(time.Duration(tokenQuotaHoldSweepIntervalSeconds) * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if !tokenQuotaHoldSweepGuard.CompareAndSwap(false, true) {
				continue
			}
			now := common.GetTimestamp()
			if _, err := ReclaimExpiredTokenQuotaHolds(now, tokenQuotaHoldSweepLimit); err != nil {
				common.SysError(common.LogText("token quota hold sweep failed: %s", err.Error()))
			}
			if _, err := DeleteReleasedTokenQuotaHolds(now); err != nil {
				common.SysError(common.LogText("token quota hold cleanup failed: %s", err.Error()))
			}
			tokenQuotaHoldSweepGuard.Store(false)
		}
	})
}

// TokenQuotaHoldReleaseReason 只读查询 hold 的释放原因；hold 不存在时 found 为 false。
func TokenQuotaHoldReleaseReason(holdID string) (releasedBy string, found bool, err error) {
	if holdID == "" {
		return "", false, nil
	}
	var hold TokenQuotaHold
	if err := DB.Select("status", "released_by").Where("hold_id = ?", holdID).First(&hold).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	if hold.Status != TokenQuotaHoldStatusReleased {
		return "", false, nil
	}
	return hold.ReleasedBy, true, nil
}
