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
	tokenQuotaHoldSweepLimit     = 200
)

const tokenQuotaHoldSweepIntervalSeconds = 60

// TokenQuotaHold 是一次子 Key 预扣的在途额度记录，不含业务周期语义。
// HoldID 与 #39 在 wischoicer-user 的预占记录共用；Quota 是 new-api 内部额度单位。
type TokenQuotaHold struct {
	Id         int    `json:"id"`
	HoldID     string `json:"hold_id" gorm:"column:hold_id;type:varchar(128);not null;uniqueIndex"`
	UserId     int    `json:"user_id" gorm:"not null;index:idx_token_hold_token_status,priority:1"`
	TokenId    int    `json:"token_id" gorm:"not null;index:idx_token_hold_token_status,priority:2"`
	Quota      int    `json:"quota" gorm:"not null"`
	Source     string `json:"source" gorm:"type:varchar(32);not null"`
	Status     string `json:"status" gorm:"type:varchar(16);not null;index:idx_token_hold_token_status,priority:3;index:idx_token_hold_status_reserved,priority:1"`
	ReservedAt int64  `json:"reserved_at" gorm:"not null;index:idx_token_hold_status_reserved,priority:2"`
	ReleasedAt int64  `json:"released_at"`
	ReleasedBy string `json:"released_by" gorm:"type:varchar(32)"`
	RequestId  string `json:"request_id" gorm:"column:request_id;type:varchar(128)"`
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
// Quota 是累计目标值：同 holdId 只补正差额；已释放的 holdId 返回 false 且不改状态。
// 返回 false 也表示余额不足，两种情形调用方都应当作「本次没有新增预扣」。
func ReserveTokenQuotaHold(req ReserveTokenQuotaHoldRequest) (bool, error) {
	if req.HoldID == "" || len(req.HoldID) > 128 || req.UserID <= 0 || req.TokenID <= 0 ||
		req.Quota < 0 || req.Source == "" {
		return false, fmt.Errorf("invalid token quota hold request")
	}
	if req.Quota == 0 {
		return true, nil
	}
	unlock := lockSQLiteTokenMutation()
	defer unlock()

	var reserved bool
	var cacheTaken int
	err := runWischoicerTx(func(tx *gorm.DB) error {
		// SQLite BUSY 重试整段事务时，先补回上次 Lua 里已扣但未落库的量。
		rollbackCacheHoldReserve(req.TokenID, req.TokenKey, cacheTaken)
		cacheTaken = 0
		reserved = false

		var token Token
		if err := lockForUpdate(tx).Unscoped().Where("id = ? AND user_id = ?", req.TokenID, req.UserID).
			First(&token).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if token.Hidden || token.UnlimitedQuota {
			return nil
		}
		var hold TokenQuotaHold
		err := lockForUpdate(tx).Where("hold_id = ?", req.HoldID).First(&hold).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		existing := err == nil
		if existing && (hold.Status != TokenQuotaHoldStatusActive ||
			hold.TokenId != req.TokenID || hold.UserId != req.UserID || hold.Source != req.Source) {
			return nil
		}
		target := req.Quota
		if existing && hold.Quota >= target {
			reserved = true
			return nil
		}
		delta := target
		if existing {
			delta = target - hold.Quota
		}
		cacheHit := false
		if common.RedisEnabled {
			result, cacheErr := cacheTryReserveTokenQuota(req.TokenID, token.Key, int64(delta))
			if cacheErr == nil && result == cacheQuotaMiss {
				if _, hydrateErr := cacheInitToken(token); hydrateErr == nil {
					result, cacheErr = cacheTryReserveTokenQuota(req.TokenID, token.Key, int64(delta))
				}
			}
			if cacheErr != nil || result == cacheQuotaMiss {
				if cacheErr != nil {
					common.SysLog(common.LogText("token quota hold cache unavailable, failing closed: %s", cacheErr.Error()))
				}
				return fmt.Errorf("token quota hold cache unavailable: no authoritative balance")
			} else if result == cacheQuotaInsufficient {
				return nil
			} else if result == cacheQuotaOK {
				cacheHit, cacheTaken = true, delta
			}
		}
		base := tx.Model(&Token{})
		if !cacheHit {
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
			return nil
		}
		if !existing {
			hold = TokenQuotaHold{
				HoldID: req.HoldID, UserId: req.UserID, TokenId: req.TokenID,
				Quota: target, Source: req.Source, Status: TokenQuotaHoldStatusActive,
				ReservedAt: common.GetTimestamp(), RequestId: req.RequestID,
			}
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&hold).Error; err != nil {
				return err
			}
		} else {
			if err := tx.Model(&TokenQuotaHold{}).Where("id = ? AND status = ?", hold.Id, TokenQuotaHoldStatusActive).
				Update("quota", gorm.Expr("quota + ?", delta)).Error; err != nil {
				return err
			}
		}
		stored := TokenQuotaHold{}
		if err := lockForUpdate(tx).Where("hold_id = ?", req.HoldID).First(&stored).Error; err != nil {
			return err
		}
		if stored.TokenId != req.TokenID || stored.UserId != req.UserID ||
			stored.Status != TokenQuotaHoldStatusActive || stored.Quota != target {
			return fmt.Errorf("token quota hold conflict: hold_id=%s", req.HoldID)
		}
		reserved = true
		return nil
	})
	if err != nil {
		rollbackCacheHoldReserve(req.TokenID, req.TokenKey, cacheTaken)
		return false, err
	}
	if reserved {
		logTokenQuotaHold(tokenQuotaHoldLogFields{
			TokenID: req.TokenID, UserID: req.UserID, HoldID: req.HoldID,
			Quota: req.Quota, Delta: -req.Quota, Status: TokenQuotaHoldStatusActive,
			Reason: req.Source, Source: req.Source,
		})
	}
	return reserved, nil
}

func rollbackCacheHoldReserve(tokenID int, key string, taken int) {
	if taken <= 0 || key == "" {
		return
	}
	if _, err := cacheApplyTokenQuotaDelta(tokenID, key, int64(taken)); err != nil {
		common.SysError(common.LogText("failed to compensate cached token quota hold: %s", err.Error()))
	}
}

// ReleaseTokenQuotaHold 用 CAS 把 active hold 释放掉并回补唯一一次额度。
// 返回的 quota 只有赢家非零；重复释放、结算 / 退款重放都是 no-op。
func ReleaseTokenQuotaHold(holdID, reason string) (int, bool, error) {
	return releaseTokenQuotaHoldAt(holdID, reason, common.GetTimestamp())
}

func releaseTokenQuotaHoldAt(holdID, reason string, releasedAt int64) (int, bool, error) {
	if holdID == "" {
		return 0, false, nil
	}
	unlock := lockSQLiteTokenMutation()
	defer unlock()
	var hold TokenQuotaHold
	var released bool
	err := runWischoicerTx(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx).Where("hold_id = ? AND status = ?", holdID, TokenQuotaHoldStatusActive).
			First(&hold).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		result := tx.Model(&TokenQuotaHold{}).
			Where("id = ? AND status = ?", hold.Id, TokenQuotaHoldStatusActive).
			Updates(map[string]any{
				"status":      TokenQuotaHoldStatusReleased,
				"released_at": releasedAt,
				"released_by": reason,
			})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return nil
		}
		cacheKey := ""
		if common.RedisEnabled {
			var token Token
			if err := tx.Unscoped().Select("key").Where("id = ?", hold.TokenId).First(&token).Error; err == nil {
				cacheKey = token.Key
			}
		}
		if cacheKey != "" {
			if _, err := cacheApplyTokenQuotaDelta(hold.TokenId, cacheKey, int64(hold.Quota)); err != nil {
				return err
			}
		}
		released = true
		// 与 hold CAS 同事务回补：软删令牌也要用 Unscoped 写回余额。
		if err := tx.Unscoped().Model(&Token{}).Where("id = ?", hold.TokenId).Updates(map[string]any{
			"remain_quota":  gorm.Expr("remain_quota + ?", hold.Quota),
			"used_quota":    gorm.Expr("used_quota - ?", hold.Quota),
			"accessed_time": releasedAt,
		}).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil || !released {
		return 0, false, err
	}
	logTokenQuotaHold(tokenQuotaHoldLogFields{
		TokenID: hold.TokenId, UserID: hold.UserId, HoldID: holdID,
		Quota: hold.Quota, Delta: hold.Quota, Status: TokenQuotaHoldStatusReleased,
		Reason: reason, Source: hold.Source, Released: true,
	})
	return hold.Quota, true, nil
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
		_, released, err := releaseTokenQuotaHoldAt(hold.HoldID, TokenQuotaHoldReleasedByReclaim, now)
		if err != nil {
			return count, err
		}
		if released {
			count++
		}
	}
	return count, nil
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

// TokenHasStrictQuotaCap 只读判定，供异步任务终态结算复用；不缓存，避免状态漂移。
func TokenHasStrictQuotaCap(tokenID int) bool {
	if tokenID <= 0 {
		return false
	}
	var cap bool
	if err := DB.Unscoped().Model(&Token{}).Where("id = ?", tokenID).
		Pluck("strict_quota_cap", &cap).Error; err != nil {
		common.SysError(common.LogText("failed to read strict quota cap: %s", err.Error()))
		return false
	}
	return cap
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
			_, err := ReclaimExpiredTokenQuotaHolds(common.GetTimestamp(), tokenQuotaHoldSweepLimit)
			if err != nil {
				common.SysError(common.LogText("token quota hold sweep failed: %s", err.Error()))
			}
			tokenQuotaHoldSweepGuard.Store(false)
		}
	})
}

// AdjustTokenQuotaForStrictCap 把受限子 Key 的实际消费从已释放的 hold 里扣回；
// 绝不超过已预扣额度，也不得使余额为负（上限由 hold 的原子预扣保证）。
func AdjustTokenQuotaForStrictCap(tokenID, quota int) error {
	if quota <= 0 {
		return nil
	}
	result := DB.Model(&Token{}).Where("id = ? AND remain_quota >= ?", tokenID, quota).
		Updates(map[string]any{
			"remain_quota":  gorm.Expr("remain_quota - ?", quota),
			"used_quota":    gorm.Expr("used_quota + ?", quota),
			"accessed_time": common.GetTimestamp(),
		})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("strict token quota cap balance cannot cover %d", quota)
	}
	return nil
}
