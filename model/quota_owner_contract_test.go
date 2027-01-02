package model

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 归属核实接缝契约（wischoicer-workspace #360）。按资金域收敛判定时，经 DirectQuotaForBilling
// 与各资金入口可观察的行为逐条不变：映射损坏、被撤销、名单冲突不按继承账户回落；
// 提交不明不重试、只失效缓存、不重放差额；热路径缓存命中的主库查询次数不增加。

func checkQuotaOwnerContractFailClosed(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		name    string
		damage  func(t *testing.T, userID int)
		revoked bool
	}{
		{"映射丢失", func(t *testing.T, userID int) {
			require.NoError(t, DB.Where("user_id = ?", userID).Delete(&WischoicerIdentity{}).Error)
		}, false},
		{"映射被换成继承", func(t *testing.T, userID int) {
			require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", userID).Update("quota_write_mode", QuotaWriteInherit).Error)
		}, false},
		{"写账方式未知", func(t *testing.T, userID int) {
			require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", userID).Update("quota_write_mode", "unknown").Error)
		}, false},
		{"映射被撤销", func(t *testing.T, userID int) {
			require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", userID).Update("revoked_at", 1).Error)
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			common.BatchUpdateEnabled = true
			user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
			direct, err := DirectQuotaForBilling(user.Id, token.Id)
			require.NoError(t, err)
			require.True(t, direct)
			tc.damage(t, user.Id)

			// 入口重新核实后拒绝新支出；预占走缓存命中的热路径，由同一条 SQL 复验账户。
			direct, err = DirectQuotaForBilling(user.Id, token.Id)
			require.Error(t, err)
			assert.False(t, direct)
			ok, err := TryReserveUserQuota(user.Id, 7)
			require.Error(t, err)
			assert.False(t, ok)
			ok, err = TryReserveTokenQuota(token.Id, token.Key, 7, false)
			require.Error(t, err)
			assert.False(t, ok)

			settlement := &SettlementToken{ID: token.Id, Key: token.Key}
			balance := 100
			if tc.revoked {
				// 撤销只禁新支出；已发生的消费仍归即时账户同步结算，不进批量队列。
				require.NoError(t, SettleWalletQuota(user.Id, 7, settlement))
				balance = 93
			} else {
				require.Error(t, SettleWalletQuota(user.Id, 7, settlement))
				require.Error(t, DecreaseUserQuota(user.Id, 7, false))
				require.Error(t, RefundUserQuota(user.Id, 7))
			}
			for _, row := range []batchRow{{BatchUpdateTypeUserQuota, user.Id}, {BatchUpdateTypeTokenQuota, token.Id}} {
				n, err := pendingBatchUpdateDelta(row.kind, row.id)
				require.NoError(t, err)
				assert.Zero(t, n)
			}
			require.NoError(t, batchUpdate())
			assert.Equal(t, balance, getUserQuotaFromDB(t, user.Id))
			assert.Equal(t, balance, getTokenFromDB(t, token.Id).RemainQuota)
		})
	}

	t.Run("运行时名单不改写已开户账户", func(t *testing.T) {
		truncateTables(t)
		resetBatchUpdateTestState(t)
		common.BatchUpdateEnabled = true
		t.Setenv(directQuotaProductsEnv, "vt001")
		directUser, directToken := quotaModeFixture(t, QuotaWriteDirect, 100)
		inheritUser, inheritToken := quotaModeFixture(t, QuotaWriteInherit, 200)

		direct, err := DirectQuotaForBilling(directUser.Id, directToken.Id)
		require.NoError(t, err)
		assert.True(t, direct, "名单不再列出 lcqa，已开户的即时账户不退回继承")
		require.NoError(t, DecreaseUserQuota(directUser.Id, 7, false))
		assert.Equal(t, 93, getUserQuotaFromDB(t, directUser.Id))
		for _, row := range []batchRow{{BatchUpdateTypeUserQuota, directUser.Id}, {BatchUpdateTypeTokenQuota, directToken.Id}} {
			n, err := pendingBatchUpdateDelta(row.kind, row.id)
			require.NoError(t, err)
			assert.Zero(t, n)
		}

		// 在首次核实 inheritUser 之前把 lcqa 新列入运行时名单，确认存量继承账户不会被升为即时。
		t.Setenv(directQuotaProductsEnv, "lcqa")
		direct, err = DirectQuotaForBilling(inheritUser.Id, inheritToken.Id)
		require.NoError(t, err)
		assert.False(t, direct, "名单新列出 lcqa 不能把继承账户改成即时")
		require.NoError(t, DecreaseUserQuota(inheritUser.Id, 13, false))
		assert.Equal(t, 200, getUserQuotaFromDB(t, inheritUser.Id))
		pending, err := pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, inheritUser.Id)
		require.NoError(t, err)
		// DecreaseUserQuota 向批量队列写入带符号增量 -13，刷批时叠加到用户余额。
		assert.Equal(t, -13, pending)
		require.NoError(t, batchUpdate())
		assert.Equal(t, 187, getUserQuotaFromDB(t, inheritUser.Id))
		pending, err = pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, inheritUser.Id)
		require.NoError(t, err)
		assert.Zero(t, pending)
	})
}

func checkQuotaOwnerContractCommitUnknownNeverReplays(t *testing.T) {
	t.Helper()
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
	require.NoError(t, populateUserCache(user))
	_, err := cacheInitToken(token)
	require.NoError(t, err)

	sqlDB, err := DB.DB()
	require.NoError(t, err)
	originalPool, originalStatement := DB.ConnPool, DB.Statement.ConnPool
	pool := &batchCommitPool{ConnPool: sqlDB, nextCommit: func(tx *sql.Tx) error {
		if err := tx.Commit(); err != nil {
			return err
		}
		return errors.New("lost commit response")
	}}
	DB.ConnPool, DB.Statement.ConnPool = pool, pool
	t.Cleanup(func() { DB.ConnPool, DB.Statement.ConnPool = originalPool, originalStatement })
	updates := 0
	const hook = "contract_count_user_quota_updates"
	require.NoError(t, DB.Callback().Update().After("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" {
			updates++
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Update().Remove(hook)) })

	err = SettleWalletQuota(user.Id, 7, &SettlementToken{ID: token.Id, Key: token.Key})
	require.ErrorIs(t, err, ErrSettlementCommitUnknown)
	assert.Equal(t, 1, updates, "提交不明不重试")
	assert.Equal(t, 93, getUserQuotaFromDB(t, user.Id))
	assert.Equal(t, 93, getTokenFromDB(t, token.Id).RemainQuota)

	// 缓存只失效，不向任何一代重放差额。
	ctx := context.Background()
	_, err = common.RDB.HGet(ctx, getUserCacheKey(user.Id), "Quota").Result()
	assert.ErrorIs(t, err, redis.Nil)
	_, err = common.RDB.HGet(ctx, getTokenCacheKey(token.Key), "RemainQuota").Result()
	assert.ErrorIs(t, err, redis.Nil)
}

func checkQuotaOwnerContractWarmRouteQueryBudget(t *testing.T) {
	t.Helper()
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	directUser, directToken := quotaModeFixture(t, QuotaWriteDirect, 100)
	inheritUser, inheritToken := quotaModeFixture(t, QuotaWriteInherit, 100)
	_, err := GetUserQuota(inheritUser.Id, false)
	require.NoError(t, err)
	_, err = GetUserQuota(directUser.Id, false)
	require.NoError(t, err)
	_, err = DirectQuotaForBilling(inheritUser.Id, inheritToken.Id)
	require.NoError(t, err)
	_, err = DirectQuotaForBilling(directUser.Id, directToken.Id)
	require.NoError(t, err)

	queries := 0
	const hook = "contract_count_queries"
	// 归属查询用 Scan 走 Row 回调；activeQuotaScope 的 EXISTS 子查询以 DryRun 方式经 Query 回调拼 SQL，不是主库往返。
	count := func(tx *gorm.DB) {
		if !tx.DryRun {
			queries++
		}
	}
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register(hook, count))
	require.NoError(t, DB.Callback().Row().After("gorm:row").Register(hook, count))
	t.Cleanup(func() {
		require.NoError(t, DB.Callback().Query().Remove(hook))
		require.NoError(t, DB.Callback().Row().Remove(hook))
	})
	for _, tc := range []struct {
		name   string
		call   func() error
		budget int
	}{
		{"继承账户准入核实", func() error { _, err := DirectQuotaForBilling(inheritUser.Id, inheritToken.Id); return err }, 0},
		{"继承账户余额读取", func() error { _, err := GetUserQuota(inheritUser.Id, false); return err }, 0},
		{"直接账户准入核实", func() error { _, err := DirectQuotaForBilling(directUser.Id, directToken.Id); return err }, 2},
		{"直接账户余额读取", func() error { _, err := GetUserQuota(directUser.Id, false); return err }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries = 0
			require.NoError(t, tc.call())
			t.Logf("主库查询次数=%d 预算=%d", queries, tc.budget)
			assert.LessOrEqual(t, queries, tc.budget, "热路径缓存命中不得新增主库归属查询")
		})
	}
}

// SQLite 与真库（quota_owner_contract_integration_test.go）跑同一份契约。
func TestQuotaOwnerContractFailClosed(t *testing.T) { checkQuotaOwnerContractFailClosed(t) }
func TestQuotaOwnerContractCommitUnknownNeverReplays(t *testing.T) {
	checkQuotaOwnerContractCommitUnknownNeverReplays(t)
}
func TestQuotaOwnerContractWarmRouteQueryBudget(t *testing.T) {
	checkQuotaOwnerContractWarmRouteQueryBudget(t)
}
