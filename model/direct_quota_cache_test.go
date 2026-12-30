package model

import (
	"strconv"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDirectQuotaCacheRefillDuringSettlement(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		warm, claim, unavailable, lostReply bool
	}{
		{name: "冷缓存回填后被其他请求领取代次", claim: true},
		{name: "热缓存过期后换代", warm: true, claim: true},
		{name: "热缓存过期后仅回填快照", warm: true},
		{name: "预读失败后缓存恢复", warm: true, unavailable: true, claim: true},
		{name: "换代后主库已提交但回执丢失", warm: true, claim: true, lostReply: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			server := useUserCacheMiniRedis(t)
			common.BatchUpdateEnabled = true
			user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
			walletKey, tokenKey := getUserCacheKey(user.Id), getTokenCacheKey(token.Key)
			pair := &SettlementToken{ID: token.Id, Key: token.Key}
			refill := func() {
				require.NoError(t, populateUserCache(user))
				_, err := cacheInitToken(token)
				require.NoError(t, err)
			}
			if tc.warm {
				refill()
			}
			if tc.unavailable {
				server.SetError("ERR synthetic cache unavailable")
			}

			// 让另一请求在预读之后、主库更新之前回填旧余额。领取新代次也不能证明快照包含本次结算。
			const callback = "test:refill_direct_quota_before_commit"
			updates := DB.Callback().Update()
			refilled := false
			require.NoError(t, updates.Before("gorm:update").Register(callback, func(tx *gorm.DB) {
				if tx.Statement.Table != "users" {
					return
				}
				server.SetError("")
				server.Del(walletKey)
				server.Del(tokenKey)
				refill()
				refilled = true
				if tc.claim {
					captureDirectQuotaCache(user.Id, pair)
					require.NotEmpty(t, server.HGet(walletKey, "QuotaGeneration"))
					require.NotEmpty(t, server.HGet(tokenKey, "QuotaGeneration"))
				}
			}))
			t.Cleanup(func() { require.NoError(t, updates.Remove(callback)) })
			if tc.lostReply {
				original := DB
				defer func() { DB = original }()
				wrapped, lost := loseASRTestCommitReply(t, original)
				DB = wrapped
				err := SettleWalletQuota(user.Id, 30, pair)
				DB = original
				require.ErrorIs(t, err, ErrSettlementCommitUnknown)
				require.ErrorIs(t, err, lost)
			} else {
				require.NoError(t, SettleWalletQuota(user.Id, 30, pair))
			}
			require.True(t, refilled, "必须在主库更新前完成旧余额回填")
			assert.Equal(t, 70, getUserQuotaFromDB(t, user.Id))
			assert.Equal(t, 30, getTokenFromDB(t, token.Id).UsedQuota)

			// 真实读路径重新水合。令牌直读主库，另查缓存确保旧计数没有被保留。
			wallet, err := GetUserCache(user.Id)
			require.NoError(t, err)
			assert.Equal(t, 70, wallet.Quota)
			_, err = GetTokenByKey(token.Key, false)
			require.NoError(t, err)
			cached, err := cacheGetTokenByKey(token.Key)
			require.NoError(t, err)
			assert.Equal(t, 70, cached.RemainQuota)
			assert.Equal(t, 30, cached.UsedQuota)
		})
	}
}

func TestDirectQuotaCacheProjectsCommittedDeltaOnlyOnce(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	server := useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
	require.NoError(t, populateUserCache(user))
	_, err := cacheInitToken(token)
	require.NoError(t, err)
	pair := &SettlementToken{ID: token.Id, Key: token.Key}
	walletKey, tokenKey := getUserCacheKey(user.Id), getTokenCacheKey(token.Key)

	// 同代的两笔增量可逆序到达，同一次捕获的副本并发收尾也只能计一次。
	first := captureDirectQuotaCache(user.Id, pair)
	second := captureDirectQuotaCache(user.Id, pair)
	originalWallet, originalToken := server.HGet(walletKey, "QuotaGeneration"), server.HGet(tokenKey, "QuotaGeneration")
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() { second.finish(-20, nil) })
	}
	wg.Wait()
	first.finish(-10, nil)
	assert.Equal(t, "70", server.HGet(walletKey, "Quota"))
	assert.Equal(t, "70", server.HGet(tokenKey, "RemainQuota"))
	assert.Equal(t, "30", server.HGet(tokenKey, "UsedQuota"))
	assert.Equal(t, originalWallet, server.HGet(walletKey, "QuotaGeneration"))
	assert.Equal(t, originalToken, server.HGet(tokenKey, "QuotaGeneration"))

	// 只有令牌换代时，钱包继续使用原代次。已完成的旧同步不得再清掉新填入的值。
	refund := captureDirectQuotaCache(user.Id, pair)
	server.HSet(tokenKey, "QuotaGeneration", "replacement")
	refund.finish(5, nil)
	assert.Equal(t, "75", server.HGet(walletKey, "Quota"))
	assert.False(t, server.Exists(tokenKey))
	token.RemainQuota, token.UsedQuota = 75, 25
	_, err = cacheInitToken(token)
	require.NoError(t, err)
	refund.finish(5, nil)
	assert.Equal(t, "75", server.HGet(tokenKey, "RemainQuota"))
	assert.Equal(t, "75", server.HGet(walletKey, "Quota"))
}

func TestDirectQuotaCacheUnknownCommitDoesNotReplay(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	server := useUserCacheMiniRedis(t)
	user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
	pair := &SettlementToken{ID: token.Id, Key: token.Key}
	counter := captureDirectQuotaCache(user.Id, pair)
	require.NoError(t, populateUserCache(user))
	_, err := cacheInitToken(token)
	require.NoError(t, err)
	captureDirectQuotaCache(user.Id, pair)
	// 冷缓存预读后出现的计数不能证明是否已包含这笔变动。回执丢失时只允许重新读取。
	counter.finish(10, ErrSettlementCommitUnknown)
	assert.False(t, server.Exists(getUserCacheKey(user.Id)))
	assert.False(t, server.Exists(getTokenCacheKey(token.Key)))
}

func TestDirectQuotaCachePreservesUnrelatedCounters(t *testing.T) {
	for _, tc := range []struct {
		name                                         string
		batchBefore, batchAfter, rotate, changeOwner bool
		delta                                        int64
		err                                          error
	}{
		{name: "已有批量计数", batchBefore: true, delta: -10},
		{name: "提交前标记批量", batchAfter: true, delta: -10},
		{name: "换代后标记批量", batchAfter: true, rotate: true, delta: -10},
		{name: "提交未确认且计数已转为批量", batchAfter: true, delta: 10, err: ErrSettlementCommitUnknown},
		{name: "换发后缓存属于其他对象", changeOwner: true, rotate: true, delta: 10},
		{name: "主库回滚保留新代次", rotate: true, delta: -10, err: gorm.ErrInvalidTransaction},
		{name: "零差额保留新代次", rotate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := useUserCacheMiniRedis(t)
			token := &SettlementToken{ID: 22, Key: "synthetic-counter"}
			walletKey, tokenKey := getUserCacheKey(11), getTokenCacheKey(token.Key)
			server.HSet(walletKey, "Id", "11", "Quota", "80", "CacheSchema", strconv.Itoa(userCacheSchemaVersion))
			server.HSet(tokenKey, "Id", "22", "RemainQuota", "80", "UsedQuota", "20")
			if tc.batchBefore {
				server.HSet(walletKey, "BatchQuota", "1")
				server.HSet(tokenKey, "BatchQuota", "1")
			}
			counter := captureDirectQuotaCache(11, token)
			for _, key := range []string{walletKey, tokenKey} {
				if tc.batchBefore {
					require.Empty(t, server.HGet(key, "QuotaGeneration"))
				}
				if tc.rotate {
					server.HSet(key, "QuotaGeneration", "replacement")
				}
				if tc.batchAfter {
					server.HSet(key, "BatchQuota", "1")
				}
				if tc.changeOwner {
					server.HSet(key, "Id", "33")
				}
			}
			counter.finish(tc.delta, tc.err)
			assert.Equal(t, "80", server.HGet(walletKey, "Quota"))
			assert.Equal(t, "80", server.HGet(tokenKey, "RemainQuota"))
			assert.Equal(t, "20", server.HGet(tokenKey, "UsedQuota"))
		})
	}
}
