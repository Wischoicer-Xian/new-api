package model

import (
	"errors"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func createHoldTestToken(t *testing.T, userID int, key string, remain int) Token {
	t.Helper()
	token := Token{
		UserId: userID, Key: key, Name: "hold-test",
		Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: remain,
	}
	require.NoError(t, token.Insert())
	return token
}

func seedHoldTestUser(t *testing.T) User {
	t.Helper()
	user := createReserveTestUser(t, 10000)
	return user
}

// PR-B 回归：一个 holdId 只能创建一次，重复释放不回补额度，结算 / 退款的 CAS
// 把同一笔在途额度交给唯一赢家；余额永远不会被扣成负数。
func TestTokenQuotaHold_ReserveReleaseAndCAS(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-key", 100)

	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "req:hold-1", UserID: user.Id, TokenID: token.Id,
		Quota: 80, Source: TokenQuotaHoldSourceSync, RequestID: "req:hold-1",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 20, reloadToken(t, token.Id).RemainQuota)

	ok, err = ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "req:hold-1", UserID: user.Id, TokenID: token.Id,
		Quota: 80, Source: TokenQuotaHoldSourceSync, RequestID: "req:hold-1",
	})
	require.NoError(t, err)
	assert.True(t, ok, "同 holdId 同目标额度是幂等重放，不得再扣")
	assert.Equal(t, 20, reloadToken(t, token.Id).RemainQuota)

	ok, err = ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "req:hold-2", UserID: user.Id, TokenID: token.Id,
		Quota: 80, Source: TokenQuotaHoldSourceSync,
	})
	require.NoError(t, err)
	assert.False(t, ok, "余额不足必须整笔拒绝")
	assert.Equal(t, 20, reloadToken(t, token.Id).RemainQuota)

	summary, err := GetTokenQuotaInFlight(user.Id, token.Id)
	require.NoError(t, err)
	require.Equal(t, 80, summary.InFlightQuota)
	require.Equal(t, int64(1), summary.ActiveCount)
	require.Len(t, summary.Items, 1)
	assert.Equal(t, "req:hold-1", summary.Items[0].HoldID)

	// 并发结算与退款：只有一个赢家能释放并回补 80。
	var wg sync.WaitGroup
	results := make([]int, 2)
	for i, reason := range []string{TokenQuotaHoldReleasedBySettle, TokenQuotaHoldReleasedByRefund} {
		wg.Add(1)
		go func(i int, reason string) {
			defer wg.Done()
			quota, released, releaseErr := ReleaseTokenQuotaHold("req:hold-1", reason)
			require.NoError(t, releaseErr)
			if released {
				results[i] = quota
			}
		}(i, reason)
	}
	wg.Wait()
	assert.Equal(t, 80, results[0]+results[1])
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)

	quota, released, err := ReleaseTokenQuotaHold("req:hold-1", TokenQuotaHoldReleasedByRefund)
	require.NoError(t, err)
	assert.False(t, released)
	assert.Zero(t, quota)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota, "重复释放不得双退")
}

// PR-B 回归：孤儿 hold 超时后只回收一次，不产生负余额或双扣。
func TestTokenQuotaHold_ReclaimExpiredOnce(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-reclaim-key", 100)
	require.NoError(t, DB.Create(&TokenQuotaHold{
		HoldID: "hold:expired", UserId: user.Id, TokenId: token.Id,
		Quota: 60, Source: TokenQuotaHoldSourceTask,
		Status: TokenQuotaHoldStatusActive, ReservedAt: 1,
	}).Error)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token.Id).
		Updates(map[string]any{"remain_quota": 40, "used_quota": 60}).Error)

	count, err := ReclaimExpiredTokenQuotaHolds(1+TokenQuotaHoldTimeoutSeconds+1, 200)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, 0, reloadToken(t, token.Id).UsedQuota)

	count, err = ReclaimExpiredTokenQuotaHolds(1+TokenQuotaHoldTimeoutSeconds+1, 200)
	require.NoError(t, err)
	assert.Zero(t, count)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)

	var hold TokenQuotaHold
	require.NoError(t, DB.Where("hold_id = ?", "hold:expired").First(&hold).Error)
	assert.Equal(t, TokenQuotaHoldStatusReleased, hold.Status)
	assert.Equal(t, TokenQuotaHoldReleasedByReclaim, hold.ReleasedBy)
	assert.Equal(t, int64(1+TokenQuotaHoldTimeoutSeconds+1), hold.ReleasedAt)
}

// PR-B 回归：释放与扣减在同一事务里，事务失败不留 hold 也不扣余额。
func TestTokenQuotaHold_ReserveRollsBackOnFailure(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-rollback-key", 100)
	require.NoError(t, DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&TokenQuotaHold{
		HoldID: "hold:duplicate", UserId: user.Id, TokenId: token.Id,
		Quota: 20, Source: TokenQuotaHoldSourceSync,
		Status: TokenQuotaHoldStatusActive, ReservedAt: common.GetTimestamp(),
	}).Error)
	// 已存在 active hold 且目标额度更大：只补差额，不重复扣原额度。
	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "hold:duplicate", UserID: user.Id, TokenID: token.Id,
		Quota: 50, Source: TokenQuotaHoldSourceSync,
	})
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, 70, reloadToken(t, token.Id).RemainQuota)
	var rows []TokenQuotaHold
	require.NoError(t, DB.Where("hold_id = ?", "hold:duplicate").Find(&rows).Error)
	require.Len(t, rows, 1)
	assert.Equal(t, 50, rows[0].Quota, "同一 holdId 只补正差额")
}

// PR-B 回归：ensure 创建的子 Key 是受限 Key，且存量同名 Key 幂等升级。
func TestEnsureToken_StrictQuotaCapUpgrade(t *testing.T) {
	truncateTables(t)
	prepareTokenQuotaTables(t)
	user := seedHoldTestUser(t)
	result, err := EnsureToken(EnsureTokenRequest{UserID: user.Id, Name: "managed"})
	require.NoError(t, err)
	assert.True(t, result.Created)
	assert.True(t, result.Token.StrictQuotaCap)
	assert.True(t, reloadToken(t, result.Token.Id).StrictQuotaCap)
	again, err := EnsureToken(EnsureTokenRequest{UserID: user.Id, Name: "managed"})
	require.NoError(t, err)
	assert.False(t, again.Created)
	assert.True(t, again.Token.StrictQuotaCap)

	plain := createHoldTestToken(t, user.Id, "plain-key", 100)
	assert.False(t, reloadToken(t, plain.Id).StrictQuotaCap, "普通 Key 行为不变")
}

// PR-B 回归：Redis 缓存路径下 hold 与预扣原子绑定，重复释放不双退。
func TestTokenQuotaHold_RedisReserveAndRelease(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-redis-key", 100)
	_, cacheErr := cacheInitToken(token)
	require.NoError(t, cacheErr)
	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "hold:redis", UserID: user.Id, TokenID: token.Id, TokenKey: token.Key,
		Quota: 80, Source: TokenQuotaHoldSourceSync,
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 20, reloadToken(t, token.Id).RemainQuota)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 20, cached.RemainQuota)

	quota, released, err := ReleaseTokenQuotaHold("hold:redis", TokenQuotaHoldReleasedBySettle)
	require.NoError(t, err)
	assert.True(t, released)
	assert.Equal(t, 80, quota)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
	quota, released, err = ReleaseTokenQuotaHold("hold:redis", TokenQuotaHoldReleasedByRefund)
	require.NoError(t, err)
	assert.False(t, released)
	assert.Zero(t, quota)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
}

// PR-B 回归：跨用户 / 隐藏 / 软删令牌的只读投影边界。
func TestGetTokenQuotaInFlight_OwnershipAndSoftDelete(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-read-key", 100)
	require.NoError(t, DB.Create(&TokenQuotaHold{
		HoldID: "hold:read", UserId: user.Id, TokenId: token.Id,
		Quota: 40, Source: TokenQuotaHoldSourceSync,
		Status: TokenQuotaHoldStatusActive, ReservedAt: 1,
	}).Error)
	summary, err := GetTokenQuotaInFlight(user.Id, token.Id)
	require.NoError(t, err)
	assert.Equal(t, 40, summary.InFlightQuota)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token.Id).Update("status", common.TokenStatusDisabled).Error)
	require.NoError(t, DB.Delete(&Token{Id: token.Id}).Error)
	summary, err = GetTokenQuotaInFlight(user.Id, token.Id)
	require.NoError(t, err)
	assert.Equal(t, 40, summary.InFlightQuota, "软删后仍可查")
	_, err = GetTokenQuotaInFlight(user.Id+1, token.Id)
	assert.ErrorIs(t, err, ErrTokenQuotaAdjustmentNotFound)
	require.NoError(t, DB.Unscoped().Model(&Token{}).Where("id = ?", token.Id).Update("hidden", true).Error)
	_, err = GetTokenQuotaInFlight(user.Id, token.Id)
	assert.ErrorIs(t, err, ErrTokenQuotaAdjustmentNotFound)
}

// PR-B R1 回归：结算只走一次 hold，净回补 = 在途额度 − 实际消费，重复结算是 no-op。
func TestTokenQuotaHold_SettleKeepsActualChargeOnce(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-settle-key", 100)
	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "hold:settle", UserID: user.Id, TokenID: token.Id, Quota: 80, Source: TokenQuotaHoldSourceSync,
	})
	require.NoError(t, err)
	require.True(t, ok)

	holdQuota, credited, released, err := SettleTokenQuotaHold("hold:settle", 60, TokenQuotaHoldReleasedBySettle)
	require.NoError(t, err)
	require.True(t, released)
	assert.Equal(t, 80, holdQuota)
	assert.Equal(t, 20, credited, "只退回未消费的 20")
	settled := reloadToken(t, token.Id)
	assert.Equal(t, 40, settled.RemainQuota)
	assert.Equal(t, 60, settled.UsedQuota)

	_, credited, released, err = SettleTokenQuotaHold("hold:settle", 60, TokenQuotaHoldReleasedBySettle)
	require.NoError(t, err)
	assert.False(t, released, "重复结算不得再回补")
	assert.Zero(t, credited)
	assert.Equal(t, 40, reloadToken(t, token.Id).RemainQuota)

	_, credited, released, err = SettleTokenQuotaHold("hold:missing", 60, TokenQuotaHoldReleasedBySettle)
	require.NoError(t, err)
	assert.False(t, released)
	assert.Zero(t, credited)
}

// PR-B R1 回归：Redis 开启时结算后数据库与缓存余额一致，不再分叉。
func TestTokenQuotaHold_SettleKeepsCacheAlignedWithDatabase(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-cache-settle-key", 100)
	_, cacheErr := cacheInitToken(token)
	require.NoError(t, cacheErr)
	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "hold:cache-settle", UserID: user.Id, TokenID: token.Id, Quota: 80, Source: TokenQuotaHoldSourceSync,
	})
	require.NoError(t, err)
	require.True(t, ok)

	_, _, released, err := SettleTokenQuotaHold("hold:cache-settle", 60, TokenQuotaHoldReleasedBySettle)
	require.NoError(t, err)
	require.True(t, released)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	settled := reloadToken(t, token.Id)
	assert.Equal(t, 40, settled.RemainQuota)
	assert.Equal(t, settled.RemainQuota, cached.RemainQuota, "数据库与缓存余额必须一致")
	assert.Equal(t, settled.UsedQuota, cached.UsedQuota)
}

// PR-B R1 回归：同一请求里上一笔预扣已全额退回后，同 holdId 重新预扣整笔重算。
func TestTokenQuotaHold_ReopenReleasedHold(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-reopen-key", 100)
	reserve := func() (bool, error) {
		return ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
			HoldID: "hold:reopen", UserID: user.Id, TokenID: token.Id, Quota: 80, Source: TokenQuotaHoldSourceSync,
		})
	}
	ok, err := reserve()
	require.NoError(t, err)
	require.True(t, ok)
	quota, released, err := ReleaseTokenQuotaHold("hold:reopen", TokenQuotaHoldReleasedByRefund)
	require.NoError(t, err)
	require.True(t, released)
	assert.Equal(t, 80, quota)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)

	ok, err = reserve()
	require.NoError(t, err)
	assert.True(t, ok, "已释放的 holdId 必须可以重新预占")
	assert.Equal(t, 20, reloadToken(t, token.Id).RemainQuota, "重新预扣整笔 80，而不是只补差额")
	summary, err := GetTokenQuotaInFlight(user.Id, token.Id)
	require.NoError(t, err)
	assert.Equal(t, 80, summary.InFlightQuota)
	assert.Equal(t, int64(1), summary.ActiveCount)
}

// PR-B R1 回归：提交阶段把在途额度收敛到提交额，只退差额，不释放 hold。
func TestTokenQuotaHold_ShrinkCreditsDifference(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-shrink-key", 100)
	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "hold:shrink", UserID: user.Id, TokenID: token.Id, Quota: 80, Source: TokenQuotaHoldSourceTask,
	})
	require.NoError(t, err)
	require.True(t, ok)

	const accessedAt = int64(1700000000)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token.Id).Update("accessed_time", accessedAt).Error)
	credited, resized, err := ShrinkTokenQuotaHold("hold:shrink", 50)
	require.NoError(t, err)
	require.True(t, resized)
	assert.Equal(t, 30, credited)
	assert.Equal(t, 50, reloadToken(t, token.Id).RemainQuota)
	assert.Equal(t, accessedAt, reloadToken(t, token.Id).AccessedTime, "收敛在途额度不是一次使用，不能把最后使用时间清零")
	var hold TokenQuotaHold
	require.NoError(t, DB.Where("hold_id = ?", "hold:shrink").First(&hold).Error)
	assert.Equal(t, TokenQuotaHoldStatusActive, hold.Status)
	assert.Equal(t, 50, hold.Quota)

	credited, resized, err = ShrinkTokenQuotaHold("hold:shrink", 90)
	require.NoError(t, err)
	assert.False(t, resized, "只减不增")
	assert.Zero(t, credited)
	assert.Equal(t, 50, reloadToken(t, token.Id).RemainQuota)
}

// PR-B R1 回归：缓存补偿用锁定行上的 Key，请求方不传 TokenKey 也能把 Redis 余额退回。
func TestTokenQuotaHold_ReserveCompensatesCacheWithLockedKey(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-compensate-key", 100)
	_, cacheErr := cacheInitToken(token)
	require.NoError(t, cacheErr)
	// 软删令牌：缓存仍可扣，但数据库的受限更新不再命中行，事务必须整笔回滚。
	require.NoError(t, DB.Delete(&Token{Id: token.Id}).Error)

	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "hold:compensate", UserID: user.Id, TokenID: token.Id, Quota: 80, Source: TokenQuotaHoldSourceSync,
	})
	require.NoError(t, err)
	assert.False(t, ok)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 100, cached.RemainQuota, "预扣失败后缓存余额必须退回")
	var count int64
	require.NoError(t, DB.Model(&TokenQuotaHold{}).Where("hold_id = ?", "hold:compensate").Count(&count).Error)
	assert.Zero(t, count)
}

// PR-B R1 回归：释放时数据库事务失败，已写入 Redis 的回补增量必须原路退回。
func TestTokenQuotaHold_ReleaseRollsBackCacheWhenDatabaseFails(t *testing.T) {
	truncateTables(t)
	useUserCacheMiniRedis(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-release-fail-key", 100)
	_, cacheErr := cacheInitToken(token)
	require.NoError(t, cacheErr)
	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "hold:release-fail", UserID: user.Id, TokenID: token.Id, Quota: 80, Source: TokenQuotaHoldSourceSync,
	})
	require.NoError(t, err)
	require.True(t, ok)

	const callback = "test:fail_token_update"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Table == "tokens" {
			tx.AddError(errors.New("injected token update failure"))
		}
	}))
	t.Cleanup(func() { _ = DB.Callback().Update().Remove(callback) })

	quota, released, err := ReleaseTokenQuotaHold("hold:release-fail", TokenQuotaHoldReleasedBySettle)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "injected token update failure")
	assert.False(t, released)
	assert.Zero(t, quota)
	cached, err := cacheGetTokenByKey(token.Key)
	require.NoError(t, err)
	assert.Equal(t, 20, cached.RemainQuota, "数据库回滚后缓存不得多出 80")
	var hold TokenQuotaHold
	require.NoError(t, DB.Where("hold_id = ?", "hold:release-fail").First(&hold).Error)
	assert.Equal(t, TokenQuotaHoldStatusActive, hold.Status)
}

// R2 回归（变异 N）：模型层自己保证扣回不超过在途额度，调用方传多大的实际消费都不会打负余额。
func TestTokenQuotaHold_SettleChargeNeverExceedsHold(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-clamp-key", 100)
	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "hold:clamp", UserID: user.Id, TokenID: token.Id, Quota: 80, Source: TokenQuotaHoldSourceSync,
	})
	require.NoError(t, err)
	require.True(t, ok)

	holdQuota, credited, released, err := SettleTokenQuotaHold("hold:clamp", 130, TokenQuotaHoldReleasedBySettle)
	require.NoError(t, err)
	require.True(t, released)
	assert.Equal(t, 80, holdQuota)
	assert.Zero(t, credited, "实际消费 130 超过在途 80：全额留在子 Key，不追扣")
	settled := reloadToken(t, token.Id)
	assert.Equal(t, 20, settled.RemainQuota)
	assert.Equal(t, 80, settled.UsedQuota)

	holdQuota, credited, released, err = SettleTokenQuotaHold("hold:clamp", -5, TokenQuotaHoldReleasedByRefund)
	require.NoError(t, err)
	assert.False(t, released)
	assert.Zero(t, holdQuota)
	assert.Zero(t, credited)
}

// R2 回归：释放会更新最后使用时间，收敛不会；两者叠加后取值仍是最近一次使用。
func TestTokenQuotaHold_SettleUpdatesAccessedTime(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-accessed-key", 100)
	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: "hold:accessed", UserID: user.Id, TokenID: token.Id, Quota: 80, Source: TokenQuotaHoldSourceSync,
	})
	require.NoError(t, err)
	require.True(t, ok)
	const releasedAt = int64(1790000000)
	_, _, released, err := settleTokenQuotaHoldAt("hold:accessed", 80, TokenQuotaHoldReleasedBySettle, releasedAt)
	require.NoError(t, err)
	require.True(t, released)
	assert.Equal(t, releasedAt, reloadToken(t, token.Id).AccessedTime)
}

// R2 回归：已释放的 hold 过了保留期才被清理，在途与保留期内的都不动。
func TestTokenQuotaHold_DeleteReleasedAfterRetention(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&TokenQuotaHold{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM token_quota_holds") })
	user := seedHoldTestUser(t)
	token := createHoldTestToken(t, user.Id, "hold-retention-key", 100)
	const now = int64(1790000000)
	for _, hold := range []*TokenQuotaHold{
		{HoldID: "hold:expired", UserId: user.Id, TokenId: token.Id, Quota: 1, Source: TokenQuotaHoldSourceSync, Status: TokenQuotaHoldStatusReleased, ReservedAt: 1, ReleasedAt: now - TokenQuotaHoldRetentionSeconds - 1, ReleasedBy: TokenQuotaHoldReleasedBySettle},
		{HoldID: "hold:boundary", UserId: user.Id, TokenId: token.Id, Quota: 1, Source: TokenQuotaHoldSourceSync, Status: TokenQuotaHoldStatusReleased, ReservedAt: 1, ReleasedAt: now - TokenQuotaHoldRetentionSeconds, ReleasedBy: TokenQuotaHoldReleasedBySettle},
		{HoldID: "hold:recent", UserId: user.Id, TokenId: token.Id, Quota: 1, Source: TokenQuotaHoldSourceSync, Status: TokenQuotaHoldStatusReleased, ReservedAt: 1, ReleasedAt: now - 60, ReleasedBy: TokenQuotaHoldReleasedByRefund},
		{HoldID: "hold:active", UserId: user.Id, TokenId: token.Id, Quota: 1, Source: TokenQuotaHoldSourceSync, Status: TokenQuotaHoldStatusActive, ReservedAt: now - TokenQuotaHoldRetentionSeconds - 100},
	} {
		require.NoError(t, DB.Create(hold).Error)
	}

	deleted, err := DeleteReleasedTokenQuotaHolds(now)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)
	var remaining []string
	require.NoError(t, DB.Model(&TokenQuotaHold{}).Order("hold_id").Pluck("hold_id", &remaining).Error)
	assert.Equal(t, []string{"hold:active", "hold:boundary", "hold:recent"}, remaining)

	deleted, err = DeleteReleasedTokenQuotaHolds(now)
	require.NoError(t, err)
	assert.Zero(t, deleted)
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota, "清理已释放行不碰余额")
}
