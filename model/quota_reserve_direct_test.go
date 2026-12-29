package model

import (
	"context"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestTryReserveTokenQuotaDirectCompensatesRejectedCacheReservation(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)

	token := createReserveTestToken(t, 100)
	_, err := GetTokenByKey(token.Key, true)
	require.NoError(t, err)
	// 另一条写入路径已经扣减主库，但缓存仍保留旧余额。
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token.Id).Update("remain_quota", 40).Error)

	reserved, err := TryReserveTokenQuota(token.Id, token.Key, 50, false)
	require.NoError(t, err)
	assert.False(t, reserved)

	reloaded := getTokenFromDB(t, token.Id)
	assert.Equal(t, 40, reloaded.RemainQuota)
	assert.Zero(t, reloaded.UsedQuota)

	// 条件 UPDATE 拒绝后，只把这次缓存预占原样退回。
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 100, cached.RemainQuota)
	assert.Zero(t, cached.UsedQuota)
}

func TestTryReserveTokenQuotaDirectDoesNotCreditRotatedCache(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	server := useUserCacheMiniRedis(t)

	token := createReserveTestToken(t, 100)
	loaded, err := GetTokenByKey(token.Key, true)
	require.NoError(t, err)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token.Id).Update("remain_quota", 40).Error)

	rotated := *loaded
	rotated.RemainQuota = 40
	const callback = "test:rotate_token_cache_before_rejected_reserve"
	updates := DB.Callback().Update()
	require.NoError(t, updates.Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		server.FlushAll()
		if _, err := cacheInitToken(rotated); err != nil {
			tx.AddError(err)
			return
		}
		// 模拟刷新后的新代次；旧预占的补偿不得写入这里。
		if err := common.RDB.Eval(context.Background(), quotaGenerationScript,
			[]string{getTokenCacheKey(token.Key)}, "RemainQuota", "rotated-generation").Err(); err != nil {
			tx.AddError(err)
		}
	}))
	t.Cleanup(func() { require.NoError(t, updates.Remove(callback)) })

	reserved, err := TryReserveTokenQuota(token.Id, token.Key, 50, false)
	require.NoError(t, err)
	assert.False(t, reserved)

	reloaded := getTokenFromDB(t, token.Id)
	assert.Equal(t, 40, reloaded.RemainQuota)
	assert.Zero(t, reloaded.UsedQuota)

	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 40, cached.RemainQuota, "旧代次的补偿不能给刷新后的余额加钱")
	generation, err := common.RDB.HGet(context.Background(), getTokenCacheKey(token.Key), "QuotaGeneration").Result()
	require.NoError(t, err)
	assert.Equal(t, "rotated-generation", generation)
}

func TestTryReserveTokenQuotaDirectConcurrentReservationsCannotOverdrawSQL(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)

	token := createReserveTestToken(t, 100)
	_, err := GetTokenByKey(token.Key, true)
	require.NoError(t, err)
	// 缓存仍显示 100，两个 30 的预占都能通过；主库只够扣一次。
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token.Id).Update("remain_quota", 30).Error)

	type reserveResult struct {
		reserved bool
		err      error
	}
	results := make(chan reserveResult, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			<-start
			reserved, err := TryReserveTokenQuota(token.Id, token.Key, 30, false)
			results <- reserveResult{reserved: reserved, err: err}
		})
	}
	close(start)
	wg.Wait()
	close(results)

	var succeeded int
	for result := range results {
		require.NoError(t, result.err)
		if result.reserved {
			succeeded++
		}
	}
	assert.Equal(t, 1, succeeded)

	reloaded := getTokenFromDB(t, token.Id)
	assert.Zero(t, reloaded.RemainQuota)
	assert.Equal(t, 30, reloaded.UsedQuota)

	// 两次缓存预占共扣 60，被拒绝的一次只退回自己的 30。
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 70, cached.RemainQuota)
	assert.Equal(t, 30, cached.UsedQuota)
}

func TestQuotaCacheObjectLimitsLogFields(t *testing.T) {
	for _, kind := range []string{"wallet", "token"} {
		assert.JSONEq(t, `{"object_type":"`+kind+`","object_id":42}`, quotaCacheObject(kind, 42))
	}
}
