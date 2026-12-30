package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

type cacheQuotaResult int

const (
	cacheQuotaInsufficient cacheQuotaResult = iota
	cacheQuotaOK
	cacheQuotaMiss
)

// A single Redis can serve both direct and batch writers. Only the batch
// writer knows when its queue has drained, so keep this marker for the
// lifetime of the counter. Neither marker creates a missing user hash.
const claimWalletCounter = `
redis.call('HSETNX', KEYS[1], 'QuotaGeneration', ARGV[4])
if ARGV[5] == '1' then
  redis.call('HSETNX', KEYS[1], 'BatchQuota', '1')
end
`

const userQuotaReserveScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or tonumber(redis.call('HGET', KEYS[1], 'CacheSchema') or '0') ~= tonumber(ARGV[3])
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return 'miss'
end
local quota = tonumber(redis.call('HGET', KEYS[1], 'Quota'))
if quota == nil or quota < tonumber(ARGV[1]) then
  return 'insufficient'
end
redis.call('HINCRBY', KEYS[1], 'Quota', -tonumber(ARGV[1]))
` + claimWalletCounter + `
return redis.call('HGET', KEYS[1], 'QuotaGeneration')`

const userQuotaDeltaScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or tonumber(redis.call('HGET', KEYS[1], 'CacheSchema') or '0') ~= tonumber(ARGV[3])
  or redis.call('HEXISTS', KEYS[1], 'Quota') == 0 then
  return -1
end
redis.call('HINCRBY', KEYS[1], 'Quota', ARGV[1])
` + claimWalletCounter + `
return 1`

// Reload a stale direct-only balance from SQL. If this counter also
// includes queued changes, undo only the rejected reservation.
const rejectedWalletReservationScript = matchQuotaGeneration + `
if redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 0 then
  return redis.call('DEL', KEYS[1])
end
` + userQuotaDeltaScript

const tokenQuotaReserveScriptBody = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'UsedQuota') == 0 then
  return -1
end
local remain = tonumber(redis.call('HGET', KEYS[1], 'RemainQuota'))
if remain == nil or remain < tonumber(ARGV[1]) then
  return 0
end
redis.call('HINCRBY', KEYS[1], 'RemainQuota', -tonumber(ARGV[1]))
redis.call('HINCRBY', KEYS[1], 'UsedQuota', tonumber(ARGV[1]))
redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
`

// 批量写账继续使用原有脚本：不创建缓存代次，也不改变既有返回值。
const tokenQuotaReserveScript = tokenQuotaReserveScriptBody + `return 1`

// 即时写账的预占需要把缓存代次一并返回：主库条件 UPDATE 拒绝时，
// 只能把这一次预占退回同一个代次，不能给刷新后的新哈希加钱。
const tokenQuotaReserveWithGenerationScript = tokenQuotaReserveScriptBody + `
redis.call('HSETNX', KEYS[1], 'QuotaGeneration', ARGV[4])
return redis.call('HGET', KEYS[1], 'QuotaGeneration')`

const tokenQuotaDecreaseScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('EXISTS', KEYS[2]) == 1
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'UsedQuota') == 0 then
  return -1
end
local remain = tonumber(redis.call('HGET', KEYS[1], 'RemainQuota'))
if remain == nil then
  return -1
end
local applied = math.min(tonumber(ARGV[1]), math.max(remain, 0))
-- 不足即拒模式：检查与扣减在同一个脚本里完成，不能先扣后拒，
-- 否则那段窗口里的并发预扣会看到一份临时变小的权威余额。
if ARGV[4] == '1' and applied < tonumber(ARGV[1]) then
  return -2
end
if applied > 0 then
  redis.call('HINCRBY', KEYS[1], 'RemainQuota', -applied)
  redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
end
return {applied, remain - applied}`

const tokenQuotaDecreaseRollbackScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0 then
  return 0
end
redis.call('HINCRBY', KEYS[1], 'RemainQuota', tonumber(ARGV[1]))
redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
return 1`

const tokenQuotaDeltaScript = `
if tonumber(redis.call('HGET', KEYS[1], 'Id') or '0') ~= tonumber(ARGV[2])
  or redis.call('HEXISTS', KEYS[1], 'RemainQuota') == 0
  or redis.call('HEXISTS', KEYS[1], 'UsedQuota') == 0 then
  return -1
end
redis.call('HINCRBY', KEYS[1], 'RemainQuota', tonumber(ARGV[1]))
redis.call('HINCRBY', KEYS[1], 'UsedQuota', -tonumber(ARGV[1]))
redis.call('HSET', KEYS[1], 'AccessedTime', ARGV[3])
return 1`

func quotaResultFromLua(result int, err error) (cacheQuotaResult, error) {
	if err != nil {
		return cacheQuotaMiss, err
	}
	switch result {
	case 1:
		return cacheQuotaOK, nil
	case 0:
		return cacheQuotaInsufficient, nil
	default:
		return cacheQuotaMiss, nil
	}
}

func cacheTryReserveUserQuota(userID int, amount int64) (cacheQuotaResult, string, error) {
	result, err := common.RDB.Eval(context.Background(), userQuotaReserveScript,
		[]string{getUserCacheKey(userID)}, amount, userID, userCacheSchemaVersion, common.GetUUID(), common.BatchUpdateEnabled).Text()
	if err != nil || result == "miss" {
		return cacheQuotaMiss, "", err
	}
	if result == "insufficient" {
		return cacheQuotaInsufficient, "", nil
	}
	return cacheQuotaOK, result, nil
}

func cacheApplyUserQuotaDelta(userID int, delta int64) (cacheQuotaResult, error) {
	result, err := common.RDB.Eval(context.Background(), userQuotaDeltaScript,
		[]string{getUserCacheKey(userID)}, delta, userID, userCacheSchemaVersion, common.GetUUID(), common.BatchUpdateEnabled).Int()
	return quotaResultFromLua(result, err)
}

func cacheTryReserveTokenQuota(id int, key string, amount int64) (cacheQuotaResult, error) {
	result, err := common.RDB.Eval(context.Background(), tokenQuotaReserveScript,
		[]string{getTokenCacheKey(key)}, amount, id, common.GetTimestamp()).Int()
	return quotaResultFromLua(result, err)
}

// 批量模式原样入队。即时写账成功预占后，保留同一代次用于主库拒绝时的补偿。
func cacheReserveTokenForWrite(id int, key string, amount int64, batch bool) (cacheQuotaResult, string, error) {
	if batch {
		result, err := cacheTryReserveTokenQuota(id, key, amount)
		return result, "", err
	}
	reply, err := common.RDB.Eval(context.Background(), tokenQuotaReserveWithGenerationScript,
		[]string{getTokenCacheKey(key)}, amount, id, common.GetTimestamp(), common.GetUUID()).Result()
	if err != nil {
		return cacheQuotaMiss, "", err
	}
	switch value := reply.(type) {
	case int64:
		switch value {
		case -1:
			return cacheQuotaMiss, "", nil
		case 0:
			return cacheQuotaInsufficient, "", nil
		}
	case string:
		return cacheQuotaOK, value, nil
	}
	return cacheQuotaMiss, "", fmt.Errorf("unexpected token quota reserve script result")
}

// cacheApplyTokenQuotaDecrease atomically takes at most `amount` from the cached
// balance. It returns the amount actually taken and the balance afterwards; the
// script refuses to act on an incomplete hash or while a mutation fence is up,
// so the caller can fail closed instead of guessing the balance.
func cacheApplyTokenQuotaDecrease(id int, amount int64, key string, rejectIfInsufficient bool) (int, int, cacheQuotaResult, error) {
	// 命中时脚本返回 {实际扣减量, 扣后余额}，未命中 / 围栏期内返回 -1，不足即拒返回 -2；
	// 用数组而不是拼字符串，是因为 Lua 的 tostring 会把大整数写成科学计数法。
	reject := "0"
	if rejectIfInsufficient {
		reject = "1"
	}
	reply, err := common.RDB.Eval(context.Background(), tokenQuotaDecreaseScript,
		[]string{getTokenCacheKey(key), getTokenCacheFenceKey(key)}, amount, id, common.GetTimestamp(), reject).Result()
	if err != nil {
		return 0, 0, cacheQuotaMiss, err
	}
	pair, ok := reply.([]any)
	if !ok || len(pair) != 2 {
		if code, missed := reply.(int64); missed {
			switch code {
			case -1:
				return 0, 0, cacheQuotaMiss, nil
			case -2:
				return 0, 0, cacheQuotaInsufficient, nil
			}
		}
		return 0, 0, cacheQuotaMiss, fmt.Errorf("unexpected token quota decrease script result")
	}
	applied, appliedOK := pair[0].(int64)
	remain, remainOK := pair[1].(int64)
	if !appliedOK || !remainOK {
		return 0, 0, cacheQuotaMiss, fmt.Errorf("unexpected token quota decrease script result")
	}
	return int(applied), int(remain), cacheQuotaOK, nil
}

// cacheRollbackTokenQuotaDecrease puts back exactly the amount taken (only the
// balance counter, never UsedQuota) when the database transaction fails.
func cacheRollbackTokenQuotaDecrease(id, applied int, key string) error {
	if applied <= 0 {
		return nil
	}
	result, err := common.RDB.Eval(context.Background(), tokenQuotaDecreaseRollbackScript,
		[]string{getTokenCacheKey(key)}, applied, id, common.GetTimestamp()).Int()
	if err != nil {
		return err
	}
	if result != 1 {
		return fmt.Errorf("token quota cache decrease rollback missed")
	}
	return nil
}

func cacheApplyTokenQuotaDelta(id int, key string, delta int64) (cacheQuotaResult, error) {
	result, err := common.RDB.Eval(context.Background(), tokenQuotaDeltaScript,
		[]string{getTokenCacheKey(key)}, delta, id, common.GetTimestamp()).Int()
	return quotaResultFromLua(result, err)
}

func applyUserQuotaDelta(tx *gorm.DB, id, delta int) error {
	result := tx.Model(&User{}).Where("id = ?", id).Update("quota", gorm.Expr("quota + ?", delta))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func applyTokenQuotaDelta(tx *gorm.DB, id, delta int) error {
	result := tx.Model(&Token{}).Where("id = ?", id).Updates(
		map[string]any{
			"remain_quota":  gorm.Expr("remain_quota + ?", delta),
			"used_quota":    gorm.Expr("used_quota - ?", delta),
			"accessed_time": common.GetTimestamp(),
		},
	)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func reserveUserQuotaDB(db *gorm.DB, id int, quota int) (bool, error) {
	result := db.Model(&User{}).
		Where("id = ? AND quota >= ?", id, quota).
		Update("quota", gorm.Expr("quota - ?", quota))
	return result.RowsAffected == 1, result.Error
}

func reserveTokenQuotaDB(db *gorm.DB, id int, quota int) (bool, error) {
	result := db.Model(&Token{}).
		Where("id = ? AND remain_quota >= ?", id, quota).
		Updates(map[string]any{
			"remain_quota":  gorm.Expr("remain_quota - ?", quota),
			"used_quota":    gorm.Expr("used_quota + ?", quota),
			"accessed_time": common.GetTimestamp(),
		})
	return result.RowsAffected == 1, result.Error
}

// 直接账户只允许主库决定是否预占。更新未命中时区分主体消失和余额不足，
// 并独立识别提交结果不明，禁止按“未扣款”重试。
func (owner quotaOwner) reserveDirectQuota(token *SettlementToken, amount int, unlimited bool) (bool, error) {
	walletID := owner.userID
	if token != nil {
		walletID = 0
	}
	counter := captureDirectQuotaCache(walletID, token)
	var reserved bool
	err := settlementTransaction(func(tx *gorm.DB) error {
		scope := owner.activeQuotaScope(tx)
		var err error
		if token != nil {
			scope = scope.Where("user_id = ? AND unlimited_quota = ? AND status = ? AND (expired_time = -1 OR expired_time >= ?)", owner.userID, unlimited, common.TokenStatusEnabled, common.GetTimestamp())
			if unlimited {
				err = applyTokenQuotaDelta(scope, owner.tokenID, -amount)
				reserved = err == nil
			} else {
				reserved, err = reserveTokenQuotaDB(scope.Session(&gorm.Session{}), owner.tokenID, amount)
				if err == nil && !reserved {
					return scope.Select("id").Take(&Token{}, "id = ?", owner.tokenID).Error
				}
			}
		} else {
			scope = scope.Where("status = ?", common.UserStatusEnabled)
			reserved, err = reserveUserQuotaDB(scope.Session(&gorm.Session{}), owner.userID, amount)
			if err == nil && !reserved {
				return scope.Select("id").Take(&User{}, "id = ?", owner.userID).Error
			}
		}
		return err
	})
	if reserved {
		counter.finish(-int64(amount), err)
	}
	return reserved && err == nil, err
}

// TryReserveUserQuota atomically checks and deducts a user's wallet quota.
// Batch mode trusts the live counter until flush. In direct mode another
// instance may already have charged the same wallet through a different Redis.
func TryReserveUserQuota(id int, quota int) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota cannot be negative")
	}
	if quota == 0 {
		return true, nil
	}
	owner, err := lookupQuotaOwner(DB, id, 0, true)
	direct := owner.direct
	if err != nil {
		return false, err
	}
	if direct {
		return owner.reserveDirectQuota(nil, quota, false)
	}
	if !common.RedisEnabled {
		return reserveUserQuotaDB(DB, id, quota)
	}

	result, generation, err := cacheTryReserveUserQuota(id, int64(quota))
	if err == nil && result == cacheQuotaMiss {
		if _, hydrateErr := GetUserCache(id); hydrateErr == nil {
			result, generation, err = cacheTryReserveUserQuota(id, int64(quota))
		}
	}
	if err != nil || result == cacheQuotaMiss {
		if err != nil {
			common.SysLog(common.LogText("user quota cache reserve unavailable, falling back to database: %s", err.Error()))
		}
		return reserveUserQuotaDB(DB, id, quota)
	}
	if result == cacheQuotaInsufficient {
		return false, nil
	}
	if common.BatchUpdateEnabled {
		err = owner.enqueueQuota(-quota, 0)
		return err == nil, err
	}

	reserved, err := reserveUserQuotaDB(DB, id, quota)
	if reserved && err == nil {
		return true, nil
	}
	if err == nil {
		// Only a rejected UPDATE needs to distinguish a deleted user from
		// insufficient funds. Never refund the reservation into a newer hash.
		err = DB.Select("id").Take(&User{}, "id = ?", id).Error
	}
	script := matchQuotaGeneration + userQuotaDeltaScript
	if err == nil {
		script = rejectedWalletReservationScript
	}
	if cacheErr := common.RDB.Eval(context.Background(), script, []string{getUserCacheKey(id)},
		quota, id, userCacheSchemaVersion, generation).Err(); cacheErr != nil {
		common.SysError(common.LogText("failed to sync settlement for user %d: %s", id, cacheErr))
	}
	return false, err
}

// TryReserveTokenQuota atomically checks and deducts a token quota. Unlimited
// tokens skip the balance check but still update remain/used accounting.
func TryReserveTokenQuota(id int, key string, quota int, unlimited bool) (bool, error) {
	if quota < 0 {
		return false, errors.New("quota cannot be negative")
	}
	if quota == 0 {
		return true, nil
	}
	owner, err := lookupQuotaOwner(DB, 0, id, true)
	direct := owner.direct
	if err != nil {
		return false, err
	}
	if direct {
		return owner.reserveDirectQuota(&SettlementToken{ID: id, Key: key}, quota, unlimited)
	}
	if unlimited {
		return true, DecreaseTokenQuota(id, key, quota)
	}
	if !common.RedisEnabled {
		return reserveTokenQuotaDB(DB, id, quota)
	}

	batch := common.BatchUpdateEnabled
	result, generation, err := cacheReserveTokenForWrite(id, key, int64(quota), batch)
	if err == nil && result == cacheQuotaMiss {
		if _, hydrateErr := GetTokenByKey(key, true); hydrateErr == nil {
			result, generation, err = cacheReserveTokenForWrite(id, key, int64(quota), batch)
		}
	}
	if err != nil || result == cacheQuotaMiss {
		if err != nil {
			common.SysLog(common.LogText("token quota cache reserve unavailable, falling back to database: %s", quotaCacheObject("token", id)))
		}
		return reserveTokenQuotaDB(DB, id, quota)
	}
	if result == cacheQuotaInsufficient {
		return false, nil
	}
	if batch {
		err = owner.enqueueQuota(0, -quota)
		return err == nil, err
	}

	// 即时写账也必须带余额条件：Redis 已接受预占，但并发写入可能已经
	// 让主库余额不足；此时不能把余额扣成负数。
	reserved, err := reserveTokenQuotaDB(DB, id, quota)
	if reserved && err == nil {
		return true, nil
	}
	if err == nil {
		// 条件 UPDATE 未命中时，区分令牌已删除和余额不足；
		// 只有确实存在的令牌才按“未预占”返回。
		err = DB.Select("id").Take(&Token{}, "id = ?", id).Error
	}
	// 只把这次缓存预占退回它原先的代次；缓存已经刷新时，
	// 代次不匹配，补偿不会污染新哈希。
	compensated, cacheErr := common.RDB.Eval(context.Background(), matchQuotaGeneration+tokenQuotaDeltaScript,
		[]string{getTokenCacheKey(key)}, quota, id, common.GetTimestamp(), generation).Int()
	if cacheErr != nil {
		common.SysError(common.LogText("failed to compensate reserved token quota: %s", quotaCacheObject("token", id)))
	} else if compensated != 1 {
		// 代次已轮换或哈希已被淘汰：新快照来自主库，无需也不应再退回旧预占。
		common.SysLog(common.LogText("token quota cache reservation compensation skipped: %s", quotaCacheObject("token", id)))
	}
	return false, err
}

// 缓存键可能包含凭证。日志只传内部编号和对象类型，避免带出原始键或错误正文。
func quotaCacheObject(kind string, id int) string {
	fields, err := common.Marshal(map[string]any{"object_type": kind, "object_id": id})
	if err != nil {
		return "{}"
	}
	return string(fields)
}
