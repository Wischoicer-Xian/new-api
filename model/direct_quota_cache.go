package model

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
)

// 仅凭旧代次做补偿时，不得删除别的请求已领取的新代次。转写和管理调额也复用此脚本。
const invalidateQuotaGeneration = `
if redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 1 then return 0 end
local current = redis.call('HGET', KEYS[1], 'QuotaGeneration')
if current and current ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1])
`

// 只处理本次写入的对象。批量计数可能包含其他进程尚未落库的变化，连代次也不能替它领取。
const directQuotaOwnerGuard = `
if redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 1 or redis.call('HGET', KEYS[1], 'Id') ~= owner then
  return ''
end
`

const captureDirectQuotaGeneration = `local owner = ARGV[3]` + directQuotaOwnerGuard + quotaGenerationScript
const directQuotaWriteGuard = `local owner = ARGV[2]` + directQuotaOwnerGuard

// 换代只证明哈希被重建过，回填读到的主库余额可能仍在本次提交之前。
// 比较和删除在一条命令内完成，不能先发现失配、再无条件删除后来刷新的哈希。
const directQuotaProjection = directQuotaWriteGuard + `
if redis.call('HGET', KEYS[1], 'QuotaGeneration') ~= ARGV[4] then
  return redis.call('DEL', KEYS[1])
end
`

// 空代次表示无法证明当前快照包含主库变动。若在提交之后取得了代次，仍只清理这一代。
const invalidateDirectQuota = directQuotaWriteGuard + `
if ARGV[1] == '' then return redis.call('DEL', KEYS[1]) end
` + invalidateQuotaGeneration

const directQuotaTimeout = 250 * time.Millisecond

// 主库记账与缓存投影分离。只记录操作前已存在的计数代次，禁止用缓存判断
// 直接账户能否预留。令牌可能在处理期间换发，只更新当时的计数。
type directQuotaCache struct {
	userID          int
	wallet          *string
	token           *SettlementToken
	tokenGeneration string
	// 仅即时账户的预读会创建一次性同步标记。按值传递的副本也只能提交一次。
	projected *atomic.Bool
}

func captureDirectQuotaCache(userID int, token *SettlementToken) directQuotaCache {
	if !common.RedisEnabled || common.RDB == nil {
		return directQuotaCache{}
	}
	// 与共享的代次脚本一致，只给已有计数领取代次。预读失败仍记住受影响的对象，
	// 空代次要求提交后失效，nil 则表示本次根本不动钱包（如订阅扣款）。
	c := directQuotaCache{userID: userID, projected: new(atomic.Bool)}
	ctx, cancel := context.WithTimeout(context.Background(), directQuotaTimeout)
	defer cancel()
	var wallet, tokenHash *redis.Cmd
	pipe := common.RDB.Pipeline()
	if userID > 0 {
		wallet = pipe.Eval(ctx, captureDirectQuotaGeneration, []string{getUserCacheKey(userID)}, "Quota", common.GetUUID(), userID)
	}
	if token != nil && token.ID > 0 && token.Key != "" {
		captured := *token
		c.token = &captured
		tokenHash = pipe.Eval(ctx, captureDirectQuotaGeneration, []string{getTokenCacheKey(token.Key)}, "RemainQuota", common.GetUUID(), token.ID)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		common.SysError(common.LogText("failed to identify direct quota cache generations: %s", err))
	}
	if wallet != nil {
		generation, _ := wallet.Text()
		c.wallet = &generation
	}
	if tokenHash != nil {
		c.tokenGeneration, _ = tokenHash.Text()
	}
	return c
}

// delta 与数据库变化同号。只有确定提交且代次匹配时才能叠加差额。
func (c directQuotaCache) finish(delta int64, txErr error) {
	if common.RDB == nil || delta == 0 || c.wallet == nil && c.token == nil {
		return
	}
	unknown := errors.Is(txErr, ErrSettlementCommitUnknown)
	if txErr != nil && !unknown {
		return
	}
	if c.projected != nil && c.projected.Swap(true) {
		return
	}
	project := func(kind string, id int, key, generation, script string, metadata int64) {
		keys := []string{key}
		if !unknown && generation != "" {
			ctx, cancel := context.WithTimeout(context.Background(), directQuotaTimeout)
			var err error
			if c.projected != nil {
				// go-redis 的普通命令可能在读回执失败时重试。事务管道在 EXEC 回执丢失后不重发增量。
				pipe := common.RDB.TxPipeline()
				pipe.Eval(ctx, directQuotaProjection+script, keys, delta, id, metadata, generation)
				_, err = pipe.Exec(ctx)
			} else {
				// 只有原代次的调用不具备跨代失效权限。
				err = common.RDB.Eval(ctx, script, keys, delta, id, metadata, generation).Err()
			}
			cancel()
			if err == nil {
				return
			}
			common.SysError(common.LogText("direct quota synchronization failed: %s", quotaCacheObject(kind, id)))
		}
		// 钱包同步超时后，缓存失效和令牌同步仍可独立执行。
		ctx, cancel := context.WithTimeout(context.Background(), directQuotaTimeout)
		defer cancel()
		var err error
		if c.projected != nil {
			// 预读缺失、主库回执丢失或增量同步失败时，事务中换代的快照也可能是旧值。
			// 仅失效本次即时账户的计数，不向任何代次重放差额。
			err = common.RDB.Eval(ctx, invalidateDirectQuota, keys, "", id).Err()
		} else {
			err = common.RDB.Eval(ctx, invalidateQuotaGeneration, keys, generation).Err()
		}
		if err != nil {
			common.SysError(common.LogText("direct quota invalidation failed: %s", quotaCacheObject(kind, id)))
		}
	}
	if c.wallet != nil {
		project("wallet", c.userID, getUserCacheKey(c.userID), *c.wallet, settleWalletCacheScript, userCacheSchemaVersion)
	}
	if c.token != nil && c.token.Key != "" {
		project("token", c.token.ID, getTokenCacheKey(c.token.Key), c.tokenGeneration, matchQuotaGeneration+tokenQuotaDeltaScript, common.GetTimestamp())
	}
}

// 人工调额、充值等入口只在事务提交后给出差额，无法证明现有快照
// 是否已包含该笔变化。直接账户仅失效同代缓存，不再加一次。
func syncCommittedWalletChange(userID int, delta int64) error {
	if !common.RedisEnabled || delta == 0 {
		return nil
	}
	direct, err := directQuotaForAccount(DB, userID, 0)
	if err != nil {
		return err
	}
	if !direct {
		return cacheIncrUserQuota(userID, delta)
	}
	counter := captureDirectQuotaCache(userID, nil)
	if counter.wallet == nil {
		return errors.New("direct wallet cache unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), directQuotaTimeout)
	defer cancel()
	return common.RDB.Eval(ctx, invalidateDirectQuota, []string{getUserCacheKey(userID)}, *counter.wallet, userID).Err()
}
