package model

import (
	"context"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 钱包余额「加/减/退」收敛契约（wischoicer-workspace #361）：
// 三个入口各自只核实一次归属，结果在本次操作内贯穿；即时账户沿用主库+同代缓存，
// 批量账户沿用 Redis 缓存与批量队列；退款降级直写的存储硬界与提交不明禁止重放逐字不变。

func checkWalletBalanceRoutingDirectAndInherit(t *testing.T) {
	t.Helper()
	for _, redis := range []bool{false, true} {
		t.Run(map[bool]string{false: "no-redis", true: "redis"}[redis], func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			common.BatchUpdateEnabled = true
			if redis {
				useUserCacheMiniRedis(t)
			}
			directUser, directToken := quotaModeFixture(t, QuotaWriteDirect, 100)
			inheritUser, inheritToken := quotaModeFixture(t, QuotaWriteInherit, 100)

			if redis {
				require.NoError(t, populateUserCache(inheritUser))
				require.NoError(t, populateUserCache(directUser))
			}

			// 加：即时账户立即主库到账，批量账户留在队列与缓存。
			require.NoError(t, IncreaseUserQuota(directUser.Id, 30, true))
			require.NoError(t, IncreaseUserQuota(inheritUser.Id, 30, false))
			assert.Equal(t, 130, getUserQuotaFromDB(t, directUser.Id))
			assert.Equal(t, 100, getUserQuotaFromDB(t, inheritUser.Id))
			pending, err := pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, inheritUser.Id)
			require.NoError(t, err)
			assert.Equal(t, 30, pending)
			if redis {
				tracked := userCacheWithTracking(t)
				quota, hits := tracked(inheritUser.Id)
				assert.Equal(t, 130, quota)
				assert.Zero(t, hits, "批量账户加额同步缓存命中")
				quota, hits = tracked(directUser.Id)
				assert.Equal(t, 130, quota)
				assert.Zero(t, hits, "即时账户加额同步缓存命中")
			}

			// 减：即时账户按主库余额扣减，批量账户仍入队。
			require.NoError(t, DecreaseUserQuota(directUser.Id, 20, false))
			require.NoError(t, DecreaseUserQuota(inheritUser.Id, 20, false))
			assert.Equal(t, 110, getUserQuotaFromDB(t, directUser.Id))
			pending, err = pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, inheritUser.Id)
			require.NoError(t, err)
			assert.Equal(t, 10, pending)
			if redis {
				quota, err := getUserQuotaCache(inheritUser.Id)
				require.NoError(t, err)
				assert.Equal(t, 110, quota)
			}

			// 退：即时账户同步原代缓存，批量账户走异步缓存增量。
			require.NoError(t, RefundUserQuota(directUser.Id, 15))
			require.NoError(t, RefundUserQuota(inheritUser.Id, 15))
			assert.Equal(t, 125, getUserQuotaFromDB(t, directUser.Id))
			pending, err = pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, inheritUser.Id)
			require.NoError(t, err)
			assert.Equal(t, 10, pending)
			require.NoError(t, batchUpdate())
			assert.Equal(t, 125, getUserQuotaFromDB(t, inheritUser.Id))
			assert.Equal(t, 100, getTokenFromDB(t, inheritToken.Id).RemainQuota)
			assert.Equal(t, 100, getTokenFromDB(t, directToken.Id).RemainQuota)
		})
	}
}

func checkWalletBalanceRoutingFailClosed(t *testing.T) {
	t.Helper()
	for _, damage := range []struct {
		name   string
		apply  func(t *testing.T, userID int)
		revoke bool
	}{
		{"映射丢失", func(t *testing.T, userID int) {
			require.NoError(t, DB.Where("user_id = ?", userID).Delete(&WischoicerIdentity{}).Error)
		}, false},
		{"映射被换成继承", func(t *testing.T, userID int) {
			require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", userID).Update("quota_write_mode", QuotaWriteInherit).Error)
		}, false},
		{"映射被撤销", func(t *testing.T, userID int) {
			require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", userID).Update("revoked_at", 1).Error)
			// 归缓存槽位只按(user_id, token_id)验证写账方式，不缓存撤销状态。
		}, true},
		{"写账方式未知", func(t *testing.T, userID int) {
			require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", userID).Update("quota_write_mode", "unknown").Error)
		}, false},
	} {
		t.Run(damage.name, func(t *testing.T) {
			truncateTables(t)
			resetBatchUpdateTestState(t)
			common.BatchUpdateEnabled = true
			user, _ := quotaModeFixture(t, QuotaWriteDirect, 100)
			damage.apply(t, user.Id)

			if damage.revoke {
				// 撤销只禁新支出；已发生的消费退款仍归即时账户，不落批量队列。
				require.NoError(t, RefundUserQuota(user.Id, 7))
				assert.Equal(t, 107, getUserQuotaFromDB(t, user.Id))
			} else {
				require.Error(t, IncreaseUserQuota(user.Id, 7, true))
				require.Error(t, DecreaseUserQuota(user.Id, 7, false))
				require.Error(t, RefundUserQuota(user.Id, 7))
				assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
			}
			pending, err := pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, user.Id)
			require.NoError(t, err)
			assert.Zero(t, pending)
			require.NoError(t, batchUpdate())
		})
	}
}

func checkWalletBalanceRoutingCommitUnknownAndStorageCap(t *testing.T) {
	t.Helper()
	t.Run("提交不明禁止重放", func(t *testing.T) {
		truncateTables(t)
		resetBatchUpdateTestState(t)
		useUserCacheMiniRedis(t)
		common.BatchUpdateEnabled = true
		setWischoicerCapacity(t, 100)
		user, _ := quotaModeFixture(t, QuotaWriteDirect, 100)
		require.NoError(t, populateUserCache(user))
		held, err := TryReserveUserQuota(user.Id, 22)
		require.NoError(t, err)
		require.True(t, held)
		require.NoError(t, IncreaseUserQuota(user.Id, 22, true))

		original := DB
		var lost error
		DB, lost = loseASRTestCommitReply(t, original)
		err = RefundUserQuota(user.Id, 22)
		DB = original
		require.ErrorIs(t, err, ErrSettlementCommitUnknown)
		require.ErrorIs(t, err, lost)
		assert.Equal(t, 122, getUserQuotaFromDB(t, user.Id))
		pending, err := pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, user.Id)
		require.NoError(t, err)
		assert.Zero(t, pending)
		_, err = common.RDB.HGet(t.Context(), getUserCacheKey(user.Id), "Quota").Result()
		assert.Error(t, err)
	})

	t.Run("退款降级存储硬界", func(t *testing.T) {
		truncateTables(t)
		resetBatchUpdateTestState(t)
		common.BatchUpdateEnabled = true
		setWischoicerCapacity(t, 100)
		user, _ := quotaModeFixture(t, QuotaWriteDirect, 100)
		require.NoError(t, DB.Model(&user).UpdateColumn("quota", 9223372036854775805).Error)
		err := RefundUserQuota(user.Id, 22)
		require.ErrorIs(t, err, ErrWischoicerQuotaOverflow)
		assert.NotErrorIs(t, err, ErrSettlementCommitUnknown)
		assert.EqualValues(t, 9223372036854775805, getUserQuotaFromDB(t, user.Id))
	})
}

func checkWalletBalanceRoutingOwnershipPropagation(t *testing.T) {
	t.Helper()
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
	owner, err := lookupQuotaOwner(DB, user.Id, token.Id, true)
	require.NoError(t, err)
	require.True(t, owner.direct)
	// 单次操作内已核实归属贯穿到事务复验，无需在函数深处重新查归属。
	var id int
	require.NoError(t, owner.activeQuotaScope(DB).Model(&User{}).Where("id = ?", user.Id).Select("id").Take(&id).Error)
	assert.Equal(t, user.Id, id)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", user.Id).Update("revoked_at", 1).Error)
	require.ErrorIs(t, owner.activeQuotaScope(DB).Model(&User{}).Where("id = ?", user.Id).Select("id").Take(&id).Error, gorm.ErrRecordNotFound)
}

func checkWalletBalanceRoutingOwnershipBudget(t *testing.T) {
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

	var ownerLookups int
	const hook = "wallet_balance_count_owner_lookups"
	require.NoError(t, DB.Callback().Row().After("gorm:row").Register(hook, func(tx *gorm.DB) {
		if tx.DryRun {
			return
		}
		if strings.Contains(tx.Statement.SQL.String(), "AS owner_id") {
			ownerLookups++
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Row().Remove(hook)) })
	// 预热三条热路径，排除跨用例的归属槽位与缓存回填影响。
	require.NoError(t, IncreaseUserQuota(directUser.Id, 1, true))
	require.NoError(t, IncreaseUserQuota(inheritUser.Id, 1, false))
	require.NoError(t, RefundUserQuota(inheritUser.Id, 1))
	for _, tc := range []struct {
		name   string
		call   func() error
		budget int
	}{
		{"继承账户加额核实", func() error { return IncreaseUserQuota(inheritUser.Id, 3, false) }, 0},
		{"继承账户减额核实", func() error { return DecreaseUserQuota(inheritUser.Id, 3, false) }, 0},
		{"继承账户退款核实", func() error { return RefundUserQuota(inheritUser.Id, 3) }, 0},
		{"直接账户加额核实", func() error { return IncreaseUserQuota(directUser.Id, 3, true) }, 1},
		{"直接账户减额核实", func() error { return DecreaseUserQuota(directUser.Id, 3, false) }, 1},
		{"直接账户退款核实", func() error { return RefundUserQuota(directUser.Id, 3) }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ownerLookups = 0
			require.NoError(t, tc.call())
			t.Logf("归属核实主库查询次数=%d 预算=%d", ownerLookups, tc.budget)
			assert.LessOrEqual(t, ownerLookups, tc.budget, "热路径缓存命中不得新增主库归属查询")
		})
	}
}

// 观察缓存读路径是否命中 Redis，不改动生产代码。
func userCacheWithTracking(t *testing.T) func(int) (int, int) {
	t.Helper()
	hits := 0
	const hook = "wallet_balance_count_cache_reads"
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register(hook, func(tx *gorm.DB) {
		if !tx.DryRun {
			hits++
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove(hook)) })
	return func(id int) (int, int) {
		hits = 0
		q, err := getUserQuotaCache(id)
		require.NoError(t, err)
		return q, hits
	}
}

// 直接账户零额扣款在 MySQL（默认按 changed-rows 计数 RowsAffected=0）与 PostgreSQL 上均须为 no-op，
// 既不触碰 users 表，也不抓取或改写缓存代次。
func checkWalletBalanceRoutingDirectZeroDelta(t *testing.T) {
	t.Helper()
	truncateTables(t)
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = true
	setWischoicerCapacity(t, 100)
	user, _ := quotaModeFixture(t, QuotaWriteDirect, 100)
	require.NoError(t, populateUserCache(user))
	_, err := GetUserQuota(user.Id, false)
	require.NoError(t, err)
	genBefore, err := common.RDB.HGet(context.Background(), getUserCacheKey(user.Id), "QuotaGeneration").Result()
	if err != nil {
		require.ErrorIs(t, err, redis.Nil)
	}

	updates := 0
	const hook = "wallet_zero_delta_updates"
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" {
			updates++
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Update().Remove(hook)) })

	require.NoError(t, DecreaseUserQuota(user.Id, 0, false))
	require.NoError(t, DecreaseUserQuota(user.Id, 0, true))
	assert.Equal(t, 100, getUserQuotaFromDB(t, user.Id))
	assert.Zero(t, updates, "直接账户零额扣款不得执行 users 更新")
	genAfter, err := common.RDB.HGet(context.Background(), getUserCacheKey(user.Id), "QuotaGeneration").Result()
	if err != nil {
		require.ErrorIs(t, err, redis.Nil)
	}
	assert.Equal(t, genBefore, genAfter, "直接账户零额扣款不得触发缓存代次变更")

	// 继承账户与其它 0 额入口保持原 no-op 行为。
	inheritUser, _ := quotaModeFixture(t, QuotaWriteInherit, 100)
	require.NoError(t, DecreaseUserQuota(inheritUser.Id, 0, false))
	require.NoError(t, IncreaseUserQuota(inheritUser.Id, 0, false))
	require.NoError(t, IncreaseUserQuota(inheritUser.Id, 0, true))
	require.NoError(t, RefundUserQuota(inheritUser.Id, 0))
	require.NoError(t, RefundUserQuota(user.Id, 0))
	assert.Equal(t, 100, getUserQuotaFromDB(t, inheritUser.Id))
	pending, err := pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, inheritUser.Id)
	require.NoError(t, err)
	assert.Zero(t, pending)
}

// 继承账户非批量加额（db=false, BatchUpdateEnabled=false）走无容量守卫、无 FOR UPDATE 行锁的
// increaseUserQuota(DB, id, quota)，与基线行为逐字一致；db=true 仍走容量守卫 CreditUserQuota。
func checkWalletBalanceRoutingInheritNonBatchIncrease(t *testing.T) {
	t.Helper()
	truncateTables(t)
	DB.Exec("DELETE FROM wischoicer_recharge_credits")
	t.Cleanup(func() { DB.Exec("DELETE FROM wischoicer_recharge_credits") })
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	common.BatchUpdateEnabled = false
	setWischoicerCapacity(t, 100)
	user, _ := quotaModeFixture(t, QuotaWriteInherit, 90)
	require.NoError(t, populateUserCache(user))
	seedWischoicerReservedCredit(t, &WischoicerRechargeCredit{
		OrderNo:      "WALLET_INHERIT_NONBATCH_" + common.GetRandomString(8),
		NewAPIUserId: user.Id,
		Quota:        10,
		Status:       WischoicerCreditStatusReserved,
	})

	var lockSQLs []string
	const hook = "wallet_inherit_nonbatch_locks"
	require.NoError(t, DB.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if tx.DryRun || tx.Statement.Table != "users" {
			return
		}
		if _, ok := tx.Statement.Clauses["FOR"]; ok {
			vars := make([]any, len(tx.Statement.Vars))
			copy(vars, tx.Statement.Vars)
			sqlStr := tx.Dialector.Explain(tx.Statement.SQL.String(), vars...)
			if strings.Contains(strings.ToUpper(sqlStr), "FOR UPDATE") {
				lockSQLs = append(lockSQLs, sqlStr)
			}
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove(hook)) })

	require.NoError(t, IncreaseUserQuota(user.Id, 3, false))
	assert.Equal(t, 93, getUserQuotaFromDB(t, user.Id))
	assert.Empty(t, lockSQLs, "继承账户非批量加额不得触发 SELECT ... FOR UPDATE 行锁")
	quota, err := getUserQuotaCache(user.Id)
	require.NoError(t, err)
	assert.Equal(t, 93, quota)

	// db=true 仍受容量守卫约束，拒绝超出软上限的加额。
	err = IncreaseUserQuota(user.Id, 3, true)
	require.ErrorIs(t, err, ErrWischoicerQuotaCapacityExceeded)
	assert.Equal(t, 93, getUserQuotaFromDB(t, user.Id))
}

func TestWalletBalanceRouting(t *testing.T) {
	t.Run("DirectAndInherit", checkWalletBalanceRoutingDirectAndInherit)
	t.Run("FailClosed", checkWalletBalanceRoutingFailClosed)
	t.Run("CommitUnknownAndStorageCap", checkWalletBalanceRoutingCommitUnknownAndStorageCap)
	t.Run("OwnershipPropagation", checkWalletBalanceRoutingOwnershipPropagation)
	t.Run("OwnershipBudget", checkWalletBalanceRoutingOwnershipBudget)
	t.Run("DirectZeroDelta", checkWalletBalanceRoutingDirectZeroDelta)
	t.Run("InheritNonBatchIncrease", checkWalletBalanceRoutingInheritNonBatchIncrease)
}

// 直接账户事务内归属复验必须与最终写账一致；归属损坏时拒绝且不产生任何增量。
func TestWalletBalanceRoutingGuardedOwner(t *testing.T) {
	truncateTables(t)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	user, token := quotaModeFixture(t, QuotaWriteDirect, 100)
	owner, err := lookupQuotaOwner(DB, user.Id, token.Id, true)
	require.NoError(t, err)
	require.True(t, owner.direct)
	require.NoError(t, owner.activeQuotaScope(DB).Model(&User{}).Where("id = ?", user.Id).Update("quota", gorm.Expr("quota - ?", 9)).Error)
	assert.Equal(t, 91, getUserQuotaFromDB(t, user.Id))
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", user.Id).Update("revoked_at", 1).Error)
	var id int
	require.ErrorIs(t, owner.activeQuotaScope(DB).Model(&User{}).Where("id = ?", user.Id).Select("id").Take(&id).Error, gorm.ErrRecordNotFound)
}
