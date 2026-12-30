package model

import (
	"errors"
	"math"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func directOperationFundsFixture(t *testing.T, wallet, remain int, unlimited bool) (*gorm.DB, DirectOperation) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}, &SubscriptionPlan{}, &UserSubscription{}, &WischoicerRechargeCredit{}))

	user := User{Username: "operation-fixture", Status: common.UserStatusEnabled, Quota: wallet}
	require.NoError(t, db.Create(&user).Error)
	system := Token{UserId: user.Id, Key: "fixture-system-token", Hidden: true, UnlimitedQuota: true}
	require.NoError(t, db.Create(&system).Error)
	identity := WischoicerIdentity{CloudID: "p:lcqa:0000000000000080", UserID: user.Id, TokenID: system.Id, QuotaWriteMode: QuotaWriteDirect}
	require.NoError(t, db.Create(&identity).Error)
	token := Token{UserId: user.Id, Key: "fixture-operation-token", RemainQuota: remain, UnlimitedQuota: unlimited}
	require.NoError(t, db.Create(&token).Error)
	return db, DirectOperation{UserID: user.Id, TokenID: token.Id, Model: "fixture-model", OperationID: "fixture-operation", RequestID: "fixture-request"}
}

func seedDirectOperationSubscription(t *testing.T, db *gorm.DB, userID int, total, used int64, allowWallet bool) (SubscriptionPlan, UserSubscription) {
	t.Helper()
	plan := SubscriptionPlan{Title: "测试订阅", QuotaResetPeriod: SubscriptionResetNever}
	require.NoError(t, db.Create(&plan).Error)
	now := common.GetTimestamp()
	sub := UserSubscription{UserId: userID, PlanId: plan.Id, AmountTotal: total, AmountUsed: used,
		StartTime: now - 3600, EndTime: now + 7200, Status: "active", AllowWalletOverflow: allowWallet}
	require.NoError(t, db.Create(&sub).Error)
	return plan, sub
}

// 对账时同时读取钱包与实际请求令牌，软删除的令牌也必须能核对净消费。
func assertDirectOperationBalances(t *testing.T, db *gorm.DB, op DirectOperation, wallet, remain, used int) {
	t.Helper()
	var user User
	var token Token
	require.NoError(t, db.Take(&user, op.UserID).Error)
	require.NoError(t, db.Unscoped().Take(&token, op.TokenID).Error)
	assert.Equal(t, wallet, user.Quota, "钱包余额")
	assert.Zero(t, user.UsedQuota, "用户用量由外层事务更新")
	assert.Zero(t, user.RequestCount, "请求数由外层事务更新")
	assert.Equal(t, remain, token.RemainQuota, "令牌余额")
	assert.Equal(t, used, token.UsedQuota, "令牌净消费")
}

func TestDirectOperationReserveSelectsSourceAndAppliesTrust(t *testing.T) {
	for _, tc := range []struct {
		name, preference, funding string
		wallet, token, amount     int
		threshold                 float64
		unlimited, trusted        bool
		subTotal, subUsed         int64
		allowWallet               bool
		reserved                  int
		wantErr                   error
	}{
		{name: "高钱包与高令牌余额免预扣", preference: "wallet_only", funding: "wallet", wallet: 100, token: 40, amount: 45, threshold: 30, trusted: true},
		{name: "钱包等于阈值仍预扣", preference: "wallet_only", funding: "wallet", wallet: 30, token: 40, amount: 20, threshold: 30, reserved: 20},
		{name: "令牌等于阈值仍预扣", preference: "wallet_only", funding: "wallet", wallet: 100, token: 30, amount: 20, threshold: 30, reserved: 20},
		{name: "阈值为零关闭免扣", preference: "wallet_only", funding: "wallet", wallet: 100, token: 40, amount: 20, reserved: 20},
		{name: "不限令牌先允许免扣", preference: "wallet_only", funding: "wallet", wallet: 100, amount: 20, threshold: 30, unlimited: true, trusted: true},
		{name: "不限令牌预扣仍记净消费", preference: "wallet_only", funding: "wallet", wallet: 100, amount: 20, unlimited: true, reserved: 20},
		{name: "高余额不能免除钱包估算检查", preference: "wallet_only", wallet: 40, token: 80, amount: 45, threshold: 30, wantErr: ErrDirectOperationFunds},
		{name: "订阅优先且永不免预扣", preference: "subscription_first", funding: "subscription", wallet: 100, token: 70, amount: 20, threshold: 30, subTotal: 50, reserved: 20},
		{name: "钱包不足后使用订阅", preference: "wallet_first", funding: "subscription", wallet: 5, token: 70, amount: 20, subTotal: 50, reserved: 20},
		{name: "订阅不足允许用钱包", preference: "subscription_first", funding: "wallet", wallet: 100, token: 70, amount: 20, subTotal: 50, subUsed: 40, allowWallet: true, reserved: 20},
		{name: "订阅不足禁止用钱包", preference: "subscription_first", wallet: 100, token: 70, amount: 20, subTotal: 50, subUsed: 40, wantErr: ErrDirectOperationFunds},
		{name: "令牌不足不能触发回退", preference: "subscription_first", wallet: 100, token: 10, amount: 20, threshold: 5, subTotal: 50, subUsed: 40, allowWallet: true, wantErr: ErrDirectOperationToken},
		{name: "仅订阅时无订阅则拒绝", preference: "subscription_only", wallet: 100, token: 70, amount: 20, wantErr: ErrDirectOperationFunds},
		{name: "默认偏好无订阅使用钱包", funding: "wallet", wallet: 100, token: 70, amount: 20, reserved: 20},
		{name: "零估价不预扣订阅和令牌", preference: "subscription_only", funding: "subscription", wallet: 100, token: 70, subTotal: 50, subUsed: 49},
		{name: "零估价订阅耗尽且允许钱包回退", preference: "subscription_first", funding: "wallet", wallet: 100, token: 70, subTotal: 50, subUsed: 50, allowWallet: true},
		{name: "零估价订阅耗尽且禁止钱包回退", preference: "subscription_first", wallet: 100, token: 70, subTotal: 50, subUsed: 50, wantErr: ErrDirectOperationFunds},
		{name: "零估价仅订阅时仍拒绝耗尽的订阅", preference: "subscription_only", wallet: 100, token: 70, subTotal: 50, subUsed: 50, allowWallet: true, wantErr: ErrDirectOperationFunds},
		{name: "零估价钱包无余额时选订阅", preference: "wallet_first", funding: "subscription", token: 70, subTotal: 50},
		{name: "零估价仍拒绝耗尽的有限令牌", preference: "subscription_only", wallet: 100, subTotal: 50, wantErr: ErrDirectOperationToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, op := directOperationFundsFixture(t, tc.wallet, tc.token, tc.unlimited)
			var sub UserSubscription
			if tc.subTotal > 0 {
				_, sub = seedDirectOperationSubscription(t, db, op.UserID, tc.subTotal, tc.subUsed, tc.allowWallet)
			}
			err := db.Transaction(func(tx *gorm.DB) error { return reserveOperationFunds(tx, &op, tc.amount, tc.preference, tc.threshold) })
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Empty(t, op.Funding)
				assertDirectOperationBalances(t, db, op, tc.wallet, tc.token, 0)
				return
			}
			require.NoError(t, err)
			var identity WischoicerIdentity
			require.NoError(t, db.Take(&identity, "user_id = ?", op.UserID).Error)
			assert.Equal(t, identity.TokenID, op.SystemTokenID)
			assert.Equal(t, identity.CloudID, op.CloudID)
			assert.Equal(t, tc.unlimited, op.Unlimited)
			assert.Equal(t, tc.trusted, op.Trusted)
			assert.Equal(t, tc.funding, op.Funding)
			assert.Equal(t, tc.reserved, op.Reserved)
			wallet := tc.wallet
			if tc.funding == "wallet" {
				wallet -= tc.reserved
				assert.Zero(t, op.SubscriptionID)
				assert.Zero(t, op.Period)
				assert.Zero(t, op.SubscriptionTotal)
				assert.Zero(t, op.SubscriptionUsed)
			} else {
				assert.Equal(t, sub.Id, op.SubscriptionID)
				assert.Equal(t, sub.LastResetTime, op.Period)
				require.NoError(t, db.Take(&sub, sub.Id).Error)
				assert.Equal(t, tc.subUsed+int64(tc.reserved), sub.AmountUsed)
				assert.Equal(t, sub.AmountTotal, op.SubscriptionTotal)
				assert.Equal(t, sub.AmountUsed, op.SubscriptionUsed)
			}
			assertDirectOperationBalances(t, db, op, wallet, tc.token-tc.reserved, tc.reserved)
		})
	}
}

func TestDirectOperationReserveRejectsInvalidOwnerOrQuota(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edits  func(*gorm.DB, DirectOperation) error
		amount int
	}{
		{name: "非批准账户", amount: 10, edits: func(db *gorm.DB, op DirectOperation) error {
			return db.Model(&WischoicerIdentity{}).Where("user_id = ?", op.UserID).UpdateColumn("quota_write_mode", QuotaWriteInherit).Error
		}},
		{name: "撤销的账户", amount: 10, edits: func(db *gorm.DB, op DirectOperation) error {
			return db.Model(&WischoicerIdentity{}).Where("user_id = ?", op.UserID).UpdateColumn("revoked_at", 1).Error
		}},
		{name: "令牌属于另一人", amount: 10, edits: func(db *gorm.DB, op DirectOperation) error {
			return db.Model(&Token{}).Where("id = ?", op.TokenID).UpdateColumn("user_id", op.UserID+100).Error
		}},
		{name: "严格子令牌留在原路径", amount: 10, edits: func(db *gorm.DB, op DirectOperation) error {
			return db.Model(&Token{}).Where("id = ?", op.TokenID).UpdateColumn("strict_quota_cap", true).Error
		}},
		{name: "负金额", amount: -1},
		{name: "超过单请求额度界限", amount: common.MaxQuota + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, op := directOperationFundsFixture(t, 100, 100, false)
			if tc.edits != nil {
				require.NoError(t, tc.edits(db, op))
			}
			err := db.Transaction(func(tx *gorm.DB) error { return reserveOperationFunds(tx, &op, tc.amount, "wallet_only", 1) })
			require.ErrorIs(t, err, ErrDirectOperationInvalid)
			assert.Empty(t, op.CloudID)
			assertDirectOperationBalances(t, db, op, 100, 100, 0)
		})
	}
}

func TestDirectOperationWalletReserveAndSettlementAreAtomic(t *testing.T) {
	db, op := directOperationFundsFixture(t, 100, 105, false)
	reserve := func(tx *gorm.DB) error { return reserveOperationFunds(tx, &op, 80, "wallet_only", 0) }
	wantErr := errors.New("测试令牌写入失败")
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:direct_operation_token_write", func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" {
			tx.AddError(wantErr)
		}
	}))
	require.ErrorIs(t, db.Transaction(reserve), wantErr)
	assert.Zero(t, op.Reserved)
	assertDirectOperationBalances(t, db, op, 100, 105, 0)
	require.NoError(t, db.Callback().Update().Remove("test:direct_operation_token_write"))
	require.NoError(t, db.Transaction(reserve))

	change := func(target int, final bool) error {
		return db.Transaction(func(tx *gorm.DB) error { return changeOperationFunds(tx, &op, target, final) })
	}
	require.ErrorIs(t, change(106, false), ErrDirectOperationToken)
	require.ErrorIs(t, change(101, false), ErrDirectOperationFunds)
	assert.Equal(t, 80, op.Reserved)
	assertDirectOperationBalances(t, db, op, 20, 25, 80)
	require.NoError(t, change(100, false))
	assert.Equal(t, 100, op.Reserved)
	assert.Zero(t, op.SubscriptionTotal)
	assert.Zero(t, op.SubscriptionUsed)
	assertDirectOperationBalances(t, db, op, 0, 5, 100)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return validateOperationFunds(tx, &op) }))

	// 最终实耗追记钱包和有限令牌欠额，预留基线保持不变。
	require.NoError(t, change(130, true))
	assert.Equal(t, 100, op.Reserved)
	assert.Equal(t, 130, op.Charged)
	assert.Equal(t, 130, op.Applied)
	assertDirectOperationBalances(t, db, op, -30, -25, 130)
}

func TestDirectOperationChangedIdentityBlocksSettlement(t *testing.T) {
	db, op := directOperationFundsFixture(t, 50, 50, false)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return reserveOperationFunds(tx, &op, 12, "wallet_only", 0) }))
	require.NoError(t, db.Model(&WischoicerIdentity{}).Where("user_id = ?", op.UserID).UpdateColumn("token_id", op.SystemTokenID+100).Error)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error { return validateOperationFunds(tx, &op) }), ErrDirectOperationInvalid)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error { return changeOperationFunds(tx, &op, 4, true) }), ErrDirectOperationInvalid)
	assert.Zero(t, op.Applied)
	assert.Zero(t, op.Charged)
	assertDirectOperationBalances(t, db, op, 38, 38, 12)
}

func TestDirectOperationIncreaseReturnsLockedSubscriptionUsage(t *testing.T) {
	db, op := directOperationFundsFixture(t, 100, 80, false)
	const base int64 = 1 << 33
	_, sub := seedDirectOperationSubscription(t, db, op.UserID, base+50, base+5, false)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return reserveOperationFunds(tx, &op, 20, "subscription_only", 0) }))
	assert.Equal(t, base+50, op.SubscriptionTotal)
	assert.Equal(t, base+25, op.SubscriptionUsed)

	// 两次预留之间订阅总额和其他消费都有变化，追加时必须基于刚锁定的订阅行。
	require.NoError(t, db.Model(&sub).UpdateColumns(map[string]any{"amount_total": base + 60, "amount_used": base + 32}).Error)
	increase := func(target int) error {
		return db.Transaction(func(tx *gorm.DB) error { return changeOperationFunds(tx, &op, target, false) })
	}
	before := op
	require.ErrorIs(t, increase(49), ErrDirectOperationFunds)
	assert.Equal(t, before, op, "追加失败保留上次成功预留的快照")
	require.NoError(t, increase(30))
	require.NoError(t, db.Take(&sub, sub.Id).Error)
	assert.Equal(t, base+42, sub.AmountUsed)
	assert.Equal(t, sub.AmountTotal, op.SubscriptionTotal)
	assert.Equal(t, sub.AmountUsed, op.SubscriptionUsed)
	assert.Equal(t, 30, op.Reserved)
	assertDirectOperationBalances(t, db, op, 100, 50, 30)
}

func TestDirectOperationSubscriptionRefundPreservesOtherUsage(t *testing.T) {
	db, op := directOperationFundsFixture(t, 100, 80, false)
	_, sub := seedDirectOperationSubscription(t, db, op.UserID, 35, 5, false)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return reserveOperationFunds(tx, &op, 20, "subscription_only", 0) }))
	change := func(target int, final bool) error {
		return db.Transaction(func(tx *gorm.DB) error { return changeOperationFunds(tx, &op, target, final) })
	}
	require.ErrorIs(t, change(31, false), ErrDirectOperationFunds)
	assertDirectOperationBalances(t, db, op, 100, 60, 20)
	require.NoError(t, change(30, false))
	require.NoError(t, change(13, true))
	require.NoError(t, db.Take(&sub, sub.Id).Error)
	assert.EqualValues(t, 18, sub.AmountUsed)
	assert.Equal(t, 30, op.Reserved)
	assert.Equal(t, 13, op.Charged)
	assert.Equal(t, 13, op.Applied)
	assertDirectOperationBalances(t, db, op, 100, 67, 13)
}

func TestDirectOperationRefundHonorsRechargeStorageCapAfterRevocation(t *testing.T) {
	db, op := directOperationFundsFixture(t, 80, 65, false)
	setWischoicerCapacity(t, 100)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return reserveOperationFunds(tx, &op, 25, "wallet_only", 0) }))
	credit := WischoicerRechargeCredit{OrderNo: "fixture-recharge", NewAPIUserId: op.UserID, Quota: 45, Status: WischoicerCreditStatusReserved}
	require.NoError(t, db.Create(&credit).Error)
	require.NoError(t, db.Model(&WischoicerIdentity{}).Where("user_id = ?", op.UserID).UpdateColumn("revoked_at", 1).Error)
	require.NoError(t, db.Model(&User{}).Where("id = ?", op.UserID).UpdateColumn("status", common.UserStatusDisabled).Error)
	require.NoError(t, db.Model(&Token{}).Where("id = ?", op.TokenID).UpdateColumn("status", common.TokenStatusDisabled).Error)
	require.NoError(t, db.Delete(&Token{}, op.TokenID).Error)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error { return validateOperationFunds(tx, &op) }), ErrDirectOperationInvalid)

	refund := func(tx *gorm.DB) error { return changeOperationFunds(tx, &op, 0, true) }
	setQuota := func(quota int) {
		require.NoError(t, db.Model(&User{}).Where("id = ?", op.UserID).UpdateColumn("quota", quota).Error)
	}
	// 钱包本身可容纳退款，但加上已受理充值后突破存储硬界，必须整笔回滚。
	setQuota(math.MaxInt64 - 60)
	require.ErrorIs(t, db.Transaction(refund), ErrWischoicerQuotaOverflow)
	assertDirectOperationBalances(t, db, op, math.MaxInt64-60, 40, 25)
	setQuota(55)
	require.NoError(t, db.Transaction(refund))
	assert.Equal(t, 25, op.Reserved)
	assert.Zero(t, op.Charged)
	assert.Zero(t, op.Applied)
	assertDirectOperationBalances(t, db, op, 80, 65, 0)
	var token Token
	require.NoError(t, db.Unscoped().Take(&token, op.TokenID).Error)
	assert.True(t, token.DeletedAt.Valid)
	assert.Equal(t, common.TokenStatusDisabled, token.Status)
	require.NoError(t, db.Take(&credit, credit.Id).Error)
	assert.Equal(t, WischoicerCreditStatusReserved, credit.Status)
}

func TestDirectOperationSubscriptionReserveFreezesCurrentPeriod(t *testing.T) {
	db, op := directOperationFundsFixture(t, 100, 45, false)
	plan, sub := seedDirectOperationSubscription(t, db, op.UserID, 50, 45, false)
	now := common.GetTimestamp()
	require.NoError(t, db.Model(&plan).Updates(map[string]any{"quota_reset_period": SubscriptionResetCustom, "quota_reset_custom_seconds": 3600}).Error)
	require.NoError(t, db.Model(&sub).Updates(map[string]any{"last_reset_time": now - 3700, "next_reset_time": now - 100}).Error)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return reserveOperationFunds(tx, &op, 45, "subscription_only", 1) }))
	assert.Equal(t, now-100, op.Period)
	require.NoError(t, db.Take(&sub, sub.Id).Error)
	assert.EqualValues(t, 45, sub.AmountUsed)
	assertDirectOperationBalances(t, db, op, 100, 0, 45)
	validate := func(tx *gorm.DB) error { return validateOperationFunds(tx, &op) }
	require.NoError(t, db.Transaction(validate))

	// 已经预占的最后一单位可以发送，过期的令牌或订阅周期则必须拒绝。
	require.NoError(t, db.Model(&Token{}).Where("id = ?", op.TokenID).UpdateColumn("expired_time", now-1).Error)
	require.ErrorIs(t, db.Transaction(validate), ErrDirectOperationInvalid)
	require.NoError(t, db.Model(&Token{}).Where("id = ?", op.TokenID).UpdateColumn("expired_time", -1).Error)
	require.NoError(t, db.Model(&sub).UpdateColumn("next_reset_time", now-1).Error)
	require.ErrorIs(t, db.Transaction(validate), ErrDirectOperationInvalid)
	require.NoError(t, db.Model(&sub).UpdateColumn("next_reset_time", now+3600).Error)

	// 原订阅到期后不能追加，结算仍按原周期封顶，令牌记全额实耗。
	require.NoError(t, db.Model(&sub).UpdateColumn("end_time", now-1).Error)
	require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error { return changeOperationFunds(tx, &op, 46, false) }), ErrDirectOperationInvalid)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return changeOperationFunds(tx, &op, 60, true) }))
	require.NoError(t, db.Take(&sub, sub.Id).Error)
	assert.EqualValues(t, 50, sub.AmountUsed)
	assert.Equal(t, 45, op.Reserved)
	assert.Equal(t, 60, op.Charged)
	assert.Equal(t, 50, op.Applied)
	assertDirectOperationBalances(t, db, op, 100, -15, 60)
}

func TestDirectOperationSubscriptionSettlementSeparatesAppliedAndCharged(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		target, applied, used, net int
		expiredRelease, uncovered  int
		newPeriod, expired         bool
	}{
		{name: "无差额仍记录实际预留", target: 20, applied: 20, used: 30, net: 20},
		{name: "补扣按剩余量封顶", target: 45, applied: 30, used: 40, net: 30, uncovered: 15},
		{name: "同周期到期后原额退款", expired: true, target: 0, applied: 0, used: 10},
		{name: "同周期到期后部分退款", expired: true, target: 8, applied: 8, used: 18, net: 8},
		{name: "跨周期未发释放全部失效", newPeriod: true, target: 0, applied: 20, used: 7, expiredRelease: 20},
		{name: "跨周期仅未消费部分失效", newPeriod: true, target: 12, applied: 20, used: 7, net: 12, expiredRelease: 8},
		{name: "跨周期不消费新额度", newPeriod: true, target: 25, applied: 20, used: 7, net: 20, uncovered: 5},
		{name: "跨周期零差额不重复记账", newPeriod: true, target: 20, applied: 20, used: 7, net: 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, op := directOperationFundsFixture(t, 100, 80, false)
			_, sub := seedDirectOperationSubscription(t, db, op.UserID, 40, 10, true)
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return reserveOperationFunds(tx, &op, 20, "subscription_only", 0) }))
			if tc.newPeriod {
				require.NoError(t, db.Model(&sub).UpdateColumns(map[string]any{"last_reset_time": common.GetTimestamp(), "amount_used": 7}).Error)
			}
			if tc.expired {
				require.NoError(t, db.Model(&sub).UpdateColumns(map[string]any{"end_time": common.GetTimestamp() - 1, "status": "expired"}).Error)
			}
			if tc.newPeriod || tc.expired {
				require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error { return validateOperationFunds(tx, &op) }), ErrDirectOperationInvalid)
				require.ErrorIs(t, db.Transaction(func(tx *gorm.DB) error { return changeOperationFunds(tx, &op, 25, false) }), ErrDirectOperationInvalid)
			}
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return changeOperationFunds(tx, &op, tc.target, true) }))
			require.NoError(t, db.Take(&sub, sub.Id).Error)
			assert.EqualValues(t, tc.used, sub.AmountUsed)
			assert.Equal(t, 20, op.Reserved)
			assert.Equal(t, tc.target, op.Charged)
			assert.Equal(t, tc.applied, op.Applied)
			assert.Equal(t, tc.net, op.NetCharge())
			assert.Equal(t, tc.expiredRelease, op.ExpiredRelease)
			assert.Equal(t, tc.uncovered, op.Uncovered)
			assert.Equal(t, tc.newPeriod, op.PeriodChanged)
			assertDirectOperationBalances(t, db, op, 100, 80-tc.target, tc.target)
		})
	}
}

func TestDirectOperationWalletZeroDeltaRecordsReservedAmount(t *testing.T) {
	db, op := directOperationFundsFixture(t, 30, 20, false)
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return reserveOperationFunds(tx, &op, 20, "wallet_only", 0) }))
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return changeOperationFunds(tx, &op, 20, true) }))
	assert.Equal(t, 20, op.Applied)
	assert.Equal(t, 20, op.Charged)
	assertDirectOperationBalances(t, db, op, 10, 0, 20)
}

func TestDirectOperationAdminResetProtectsUnsettledSamePeriodOnly(t *testing.T) {
	db, op := directOperationFundsFixture(t, 100, 100, false)
	require.NoError(t, db.AutoMigrate(&ASRSegment{}))
	plan, sub := seedDirectOperationSubscription(t, db, op.UserID, 50, 17, false)
	other := UserSubscription{UserId: op.UserID + 100, PlanId: plan.Id, Status: "active", StartTime: sub.StartTime, EndTime: sub.EndTime, AmountUsed: 19}
	require.NoError(t, db.Create(&other).Error)
	now := common.GetTimestamp()
	resetUser := func(userID int, advance bool) error {
		return db.Transaction(func(tx *gorm.DB) error {
			_, err := adminResetUserSubscriptionsByPlanTx(tx, userID, &plan, now, advance)
			return err
		})
	}
	resetPlan := func() error {
		return db.Transaction(func(tx *gorm.DB) error {
			_, err := adminResetPlanSubscriptionsTx(tx, &plan, now, false)
			return err
		})
	}
	// 缺操作表的旧测试仍能重置。新表存在时按订阅、周期和未结状态保护。
	require.NoError(t, resetUser(other.UserId, false))
	require.NoError(t, db.Model(&other).UpdateColumn("amount_used", 19).Error)
	require.NoError(t, db.AutoMigrate(&DirectOperation{}))
	op.Funding, op.SubscriptionID, op.Period, op.State = "subscription", sub.Id, sub.LastResetTime, DirectReserved
	require.NoError(t, db.Create(&op).Error)
	for _, state := range []string{DirectReserved, DirectSending, DirectReview, DirectSettling} {
		require.NoError(t, db.Model(&op).UpdateColumn("state", state).Error)
		require.ErrorIs(t, resetUser(op.UserID, false), ErrDirectOperationInvalid)
		require.ErrorIs(t, resetPlan(), ErrDirectOperationInvalid)
	}
	// 对不自动重置的套餐，选择推进时间也不会生成新周期编号。
	require.ErrorIs(t, resetUser(op.UserID, true), ErrDirectOperationInvalid)
	require.NoError(t, db.Take(&sub, sub.Id).Error)
	require.NoError(t, db.Take(&other, other.Id).Error)
	assert.EqualValues(t, 17, sub.AmountUsed)
	assert.EqualValues(t, 19, other.AmountUsed)
	require.NoError(t, resetUser(other.UserId, false))

	for _, edits := range []map[string]any{{"state": DirectSettled}, {"state": DirectRefunded}, {"state": DirectSending, "period": sub.LastResetTime + 1}} {
		require.NoError(t, db.Model(&sub).UpdateColumn("amount_used", 17).Error)
		require.NoError(t, db.Model(&op).UpdateColumns(edits).Error)
		require.NoError(t, resetPlan())
		require.NoError(t, db.Take(&sub, sub.Id).Error)
		assert.Zero(t, sub.AmountUsed)
	}
	// 确实生成新周期时，原来同周期的未结记录也不会阻挡重置。
	require.NoError(t, db.Model(&op).UpdateColumn("period", sub.LastResetTime).Error)
	plan.QuotaResetPeriod, plan.QuotaResetCustomSeconds = SubscriptionResetCustom, 3600
	require.NoError(t, resetUser(op.UserID, true))
	require.NoError(t, db.Take(&sub, sub.Id).Error)
	assert.Equal(t, now, sub.LastResetTime)
}
