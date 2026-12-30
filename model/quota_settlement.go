package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
)

// A failed COMMIT may have reached the server. Replaying the delta could
// charge twice even though both writes were part of the same transaction.
var ErrSettlementCommitUnknown = errors.New("quota settlement commit outcome unknown")

// SettlementToken identifies the token charged alongside the funding source.
// Playground requests have no token.
type SettlementToken struct {
	ID  int
	Key string
}

// DirectQuotaForBilling 在请求前核实计费归属和写账方式，免预扣的请求也需核验。
func DirectQuotaForBilling(userID, tokenID int) (bool, error) {
	if userID <= 0 {
		return false, errQuotaWriteMode
	}
	owner, err := resolveQuotaOwner(DB, userID, tokenID)
	if err != nil || !owner.direct {
		return false, err
	}
	// 高余额免预扣也需要核实开户授权。已撤销账户的原单仍可收尾。
	var id int
	if err := owner.activeQuotaScope(DB).Model(&User{}).Where("id = ? AND status = ?", userID, common.UserStatusEnabled).Select("id").Take(&id).Error; err != nil {
		return false, err
	}
	return true, nil
}

// QuotaGeneration belongs to the live counters, not to a request. Concurrent
// settlements share it. Expiry and rehydration from SQL start a new generation.
// HSETNX never runs on a missing hash, and metadata refreshes leave it intact.
const quotaGenerationScript = `
if redis.call('HEXISTS', KEYS[1], ARGV[1]) == 0 then
  return ''
end
redis.call('HSETNX', KEYS[1], 'QuotaGeneration', ARGV[2])
return redis.call('HGET', KEYS[1], 'QuotaGeneration')`

const matchQuotaGeneration = `
if redis.call('HGET', KEYS[1], 'QuotaGeneration') ~= ARGV[4] then
  return -1
end
`

// A cache fill racing COMMIT may have read either side of the transaction.
// Discard only an untouched snapshot. Reservations and live deltas,
// including queued batch charges, claim a generation atomically.
const settleWalletCacheScript = `
if redis.call('HEXISTS', KEYS[1], 'QuotaGeneration') == 0 then
  if redis.call('HEXISTS', KEYS[1], 'Quota') == 1 then
    redis.call('DEL', KEYS[1])
  end
  return -1
end
` + matchQuotaGeneration + userQuotaDeltaScript

// A nil wallet generation skips Redis (disabled or unavailable). An empty
// generation is a confirmed miss that can race a refill before COMMIT.
func settlementCacheGenerations(walletID int, token *SettlementToken) (*string, string) {
	if !common.RedisEnabled || (walletID == 0 && token == nil) {
		return nil, ""
	}
	// Both rows may be locked until COMMIT. Bound this single Redis round trip.
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	var wallet, tokenHash *redis.Cmd
	_, err := common.RDB.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		if walletID > 0 {
			wallet = pipe.Eval(ctx, quotaGenerationScript, []string{getUserCacheKey(walletID)}, "Quota", common.GetUUID())
		}
		if token != nil {
			tokenHash = pipe.Eval(ctx, quotaGenerationScript, []string{getTokenCacheKey(token.Key)}, "RemainQuota", common.GetUUID())
		}
		return nil
	})
	if err != nil {
		common.SysError(common.LogText("failed to identify quota cache generations: %s", err))
	}
	var userGeneration *string
	var tokenGeneration string
	if wallet != nil {
		if generation, err := wallet.Text(); err == nil {
			userGeneration = &generation
		}
	}
	if tokenHash != nil {
		tokenGeneration, _ = tokenHash.Text()
	}
	return userGeneration, tokenGeneration
}

// A failed callback never attempted COMMIT. Once it has succeeded, the
// transaction error alone cannot tell us whether COMMIT took effect.
func settlementTransaction(apply func(*gorm.DB) error) error {
	readyToCommit := false
	err := DB.Transaction(func(tx *gorm.DB) error {
		err := apply(tx)
		readyToCommit = err == nil
		return err
	})
	if err != nil && readyToCommit {
		return fmt.Errorf("%w: %w", ErrSettlementCommitUnknown, err)
	}
	return err
}

// SettleWalletQuota charges the full difference, including wallet arrears.
func SettleWalletQuota(userID, delta int, token *SettlementToken) error {
	if delta == 0 {
		return nil
	}
	if delta < -common.MaxWalletQuota {
		return ErrWalletQuotaLimitExceeded
	}
	return settleQuota(int64(delta), token, userID, 0, nil)
}

// settleQuota applies the funding adjustment (a wallet or a subscription)
// and the token adjustment together. A positive delta is a charge.
func settleQuota(delta int64, token *SettlementToken, walletID, subscriptionID int, applySubscription func(*gorm.DB, *UserSubscription, bool) error) error {
	if token != nil && (token.ID <= 0 || delta < -common.MaxQuota || delta > common.MaxQuota) {
		return errors.New("invalid token settlement")
	}
	if applySubscription == nil && walletID <= 0 {
		return errors.New("invalid wallet settlement")
	}
	userID := walletID
	if applySubscription != nil {
		var sub UserSubscription
		if err := DB.Select("user_id").Take(&sub, "id = ?", subscriptionID).Error; err != nil {
			return err
		}
		userID = sub.UserId
	}
	if userID <= 0 {
		return errors.New("invalid settlement account")
	}
	tokenID := 0
	if token != nil {
		tokenID = token.ID
	}
	owner, err := resolveQuotaOwner(DB, userID, tokenID)
	direct := owner.direct
	if err != nil {
		return err
	}
	writeSubscription := func(tx *gorm.DB) error {
		var sub UserSubscription
		if err := lockForUpdate(tx).Take(&sub, "id = ? AND user_id = ?", subscriptionID, userID).Error; err != nil {
			return err
		}
		return applySubscription(tx, &sub, direct)
	}
	// Keep batch mode on the existing queues. An instance owns only its
	// own queue and must never reconstruct a Redis balance from that queue.
	if !direct && common.BatchUpdateEnabled {
		var walletDelta, tokenDelta int
		if applySubscription == nil {
			walletDelta = -int(delta)
		} else if err := settlementTransaction(writeSubscription); err != nil {
			return err
		}
		if token != nil {
			tokenDelta = -int(delta)
		}
		if err := owner.enqueueQuota(walletDelta, tokenDelta); err != nil {
			return err
		}
		if applySubscription == nil {
			if err := cacheDecrUserQuota(walletID, delta); err != nil {
				common.SysError(common.LogText("failed to sync settlement for user %d: %s", walletID, err))
			}
		}
		if token != nil {
			if common.RedisEnabled {
				if _, err := cacheApplyTokenQuotaDelta(token.ID, token.Key, -delta); err != nil {
					common.SysError(common.LogText("failed to sync settlement for token %d: %s", token.ID, err))
				}
			}
		}
		return nil
	}

	var userGeneration *string
	var tokenGeneration string
	for attempt := range 2 {
		var cache directQuotaCache
		if direct {
			cache = captureDirectQuotaCache(walletID, token)
		}
		tokenWriteFailed := false
		err := settlementTransaction(func(tx *gorm.DB) error {
			// 即时账户按钱包、令牌、订阅的顺序加锁，与转写预留保持一致。
			var err error
			switch {
			case applySubscription != nil && !direct:
				err = writeSubscription(tx)
			case walletID > 0 && delta > 0:
				err = applyUserQuotaDelta(tx, walletID, -int(delta))
			case walletID > 0:
				err = increaseUserQuota(tx, walletID, -int(delta))
			}
			if err != nil {
				return err
			}
			if token != nil {
				// 令牌软删后，进行中的请求仍可能需要按原单结算。
				if err := applyTokenQuotaDelta(tx.Unscoped().Where("user_id = ?", userID), token.ID, -int(delta)); err != nil {
					tokenWriteFailed = true
					return err
				}
			}
			if direct && applySubscription != nil {
				return writeSubscription(tx)
			}
			if !direct {
				userGeneration, tokenGeneration = settlementCacheGenerations(walletID, token)
			}
			return nil
		})
		if direct {
			cache.finish(-delta, err)
			if err == nil {
				return nil
			}
			if errors.Is(err, ErrSettlementCommitUnknown) {
				common.SysError(common.LogText("quota settlement pending review: user_id=%d subscription_id=%d token_id=%d delta=%d", userID, subscriptionID, tokenID, delta))
			}
		}
		if err == nil {
			break
		}
		// The relay normally calls Settle just once. Retry a failed token
		// write once, only when COMMIT was never attempted.
		if tokenWriteFailed && attempt == 0 && !errors.Is(err, gorm.ErrRecordNotFound) && !errors.Is(err, ErrSettlementCommitUnknown) {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		return err
	}

	// Apply a delta only to the same live counters. Never replace a balance
	// that may include reservations from other requests or other instances.
	ctx := context.Background()
	if userGeneration != nil {
		if err := common.RDB.Eval(ctx, settleWalletCacheScript,
			[]string{getUserCacheKey(walletID)}, -delta, walletID, userCacheSchemaVersion, *userGeneration).Err(); err != nil {
			common.SysError(common.LogText("failed to sync settlement for user %d: %s", walletID, err))
		}
	}
	if tokenGeneration != "" {
		if err := common.RDB.Eval(ctx, matchQuotaGeneration+tokenQuotaDeltaScript,
			[]string{getTokenCacheKey(token.Key)}, -delta, token.ID, common.GetTimestamp(), tokenGeneration).Err(); err != nil {
			common.SysError(common.LogText("failed to sync settlement for token %d: %s", token.ID, err))
		}
	}
	return nil
}
