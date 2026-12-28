package model

import (
	"context"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupSubGrantTestTables(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(&User{}, &SubscriptionPlan{}, &UserSubscription{}, &SubscriptionPreConsumeRecord{}, &WischoicerGrantPlanAnchor{}, &WischoicerSubscriptionGrant{}))
	t.Cleanup(func() {
		DB.Where("1 = 1").Delete(&WischoicerSubscriptionGrant{})
		DB.Where("1 = 1").Delete(&WischoicerGrantPlanAnchor{})
		DB.Where("1 = 1").Delete(&SubscriptionPreConsumeRecord{})
		DB.Where("1 = 1").Delete(&UserSubscription{})
		DB.Where("title = ?", WischoicerCreditGrantPlanTitle).Delete(&SubscriptionPlan{})
	})
}

func TestWischoicerSubscriptionGrantIdempotentAndConflict(t *testing.T) {
	setupSubGrantTestTables(t)
	user := seedWischoicerUser(t, 61001, 500000)
	t.Cleanup(func() { DB.Unscoped().Delete(&User{}, user.Id) })

	now := common.GetTimestamp()
	req := WischoicerSubscriptionGrantRequest{
		CloudId:             "p:stgfo:0123456789abcdef",
		UserId:              user.Id,
		ProductCode:         "stgfo",
		GrantKey:            "stgfo:2026-12:pro",
		AmountQuota:         3000000,
		StartTime:           now - 60,
		EndTime:             now + 86400,
		AllowWalletOverflow: true,
		Reason:              "pro monthly credits",
	}

	first, err := GrantWischoicerSubscription(context.Background(), req)
	require.NoError(t, err)
	assert.False(t, first.Duplicate)
	assert.Equal(t, WischoicerGrantStatusGranted, first.Status)
	assert.Equal(t, int64(3000000), first.AmountTotal)
	assert.Equal(t, int64(0), first.AmountUsed)
	require.Greater(t, first.SubscriptionId, 0)

	// 相同参数幂等重放
	replay, err := GrantWischoicerSubscription(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, replay.Duplicate)
	assert.Equal(t, first.SubscriptionId, replay.SubscriptionId)

	// 相同 grant_key 但额度不同 → 冲突
	conflictReq := req
	conflictReq.AmountQuota = 4000000
	_, err = GrantWischoicerSubscription(context.Background(), conflictReq)
	assert.ErrorIs(t, err, ErrWischoicerGrantConflict)

	// 校验哨兵计划不改写用户分组且禁用商店展示
	var plan SubscriptionPlan
	require.NoError(t, DB.Where("title = ?", WischoicerCreditGrantPlanTitle).First(&plan).Error)
	assert.False(t, plan.Enabled)
	assert.Equal(t, SubscriptionResetNever, plan.QuotaResetPeriod)
	assert.Empty(t, plan.UpgradeGroup)
	assert.Empty(t, plan.DowngradeGroup)

	// 相同 grant_key 但 AllowWalletOverflow 不同 → 冲突
	overflowConflict := req
	overflowConflict.AllowWalletOverflow = false
	_, err = GrantWischoicerSubscription(context.Background(), overflowConflict)
	assert.ErrorIs(t, err, ErrWischoicerGrantConflict)

	// 超出单笔上限 WischoicerMaxUserQuota → 参数非法
	origCap := common.WischoicerMaxUserQuota
	common.WischoicerMaxUserQuota = 1000
	t.Cleanup(func() { common.WischoicerMaxUserQuota = origCap })
	overCapReq := req
	overCapReq.GrantKey = "stgfo:overcap"
	overCapReq.AmountQuota = 1001
	_, err = GrantWischoicerSubscription(context.Background(), overCapReq)
	assert.ErrorIs(t, err, ErrWischoicerGrantInvalidArgument)
	common.WischoicerMaxUserQuota = origCap

	// 关联订阅被删除 → 返回 ErrWischoicerGrantInconsistent（不再伪装 amount_used=0 返回成功）
	require.NoError(t, DB.Where("id = ?", first.SubscriptionId).Delete(&UserSubscription{}).Error)
	_, err = GetWischoicerSubscriptionGrant(context.Background(), "stgfo", "stgfo:2026-12:pro")
	assert.ErrorIs(t, err, ErrWischoicerGrantInconsistent)
}

func TestWischoicerGrantBalanceOverflowAndImageFundingStartTime(t *testing.T) {
	setupSubGrantTestTables(t)
	user := seedWischoicerUser(t, 61003, 100000)
	t.Cleanup(func() { DB.Unscoped().Delete(&User{}, user.Id) })
	now := common.GetTimestamp()

	// 1. int64 溢出检测
	_, ok := SafeAddInt64(9223372036854775800, 100)
	assert.False(t, ok)

	// 2. 图片任务资金预扣不选中尚未生效的未来订阅（start_time > now）
	_, err := GrantWischoicerSubscription(context.Background(), WischoicerSubscriptionGrantRequest{
		CloudId:             "p:stgfo:9988776655443322",
		UserId:              user.Id,
		ProductCode:         "stgfo",
		GrantKey:            "stgfo:img-future",
		AmountQuota:         500000,
		StartTime:           now + 3600,
		EndTime:             now + 86400,
		AllowWalletOverflow: true,
	})
	require.NoError(t, err)

	var futureSubs []UserSubscription
	require.NoError(t, DB.Where("user_id = ? AND status = ? AND start_time <= ? AND end_time > ?", user.Id, "active", now, now).Find(&futureSubs).Error)
	assert.Empty(t, futureSubs)
	// 验证 image_task_billing_funding 逻辑（直接跑其 SQL 选择器语义）——同时确认两笔大额订阅汇总溢出被拦截
	bigSub1 := UserSubscription{UserId: user.Id, PlanId: 1, AmountTotal: 9000000000000000000, AmountUsed: 0, StartTime: now - 10, EndTime: now + 3600, Status: "active"}
	bigSub2 := UserSubscription{UserId: user.Id, PlanId: 1, AmountTotal: 9000000000000000000, AmountUsed: 0, StartTime: now - 10, EndTime: now + 3600, Status: "active"}
	require.NoError(t, DB.Create(&bigSub1).Error)
	require.NoError(t, DB.Create(&bigSub2).Error)
	_, err = GetManagedSubscriptionBalanceSnapshot(context.Background(), user.Id, now)
	assert.ErrorIs(t, err, ErrWischoicerGrantInconsistent)
}

func TestWischoicerSubscriptionGrantStartTimeGateAndVoid(t *testing.T) {
	setupSubGrantTestTables(t)
	user := seedWischoicerUser(t, 61002, 500000)
	t.Cleanup(func() { DB.Unscoped().Delete(&User{}, user.Id) })

	now := common.GetTimestamp()
	// 1. 未来生效订阅不应被预检/扣费/余额统计计入
	future, err := GrantWischoicerSubscription(context.Background(), WischoicerSubscriptionGrantRequest{
		CloudId:             "p:stgfo:abcdef0123456789",
		UserId:              user.Id,
		ProductCode:         "stgfo",
		GrantKey:            "stgfo:future",
		AmountQuota:         2000000,
		StartTime:           now + 3600,
		EndTime:             now + 86400,
		AllowWalletOverflow: true,
	})
	require.NoError(t, err)

	hasActive, err := HasActiveUserSubscription(user.Id)
	require.NoError(t, err)
	assert.False(t, hasActive)

	activeList, err := GetAllActiveUserSubscriptions(user.Id)
	require.NoError(t, err)
	assert.Empty(t, activeList)

	_, err = PreConsumeUserSubscription("req-future-1", user.Id, "gpt-4o", 0, 1000)
	require.Error(t, err)

	snapFuture, err := GetManagedSubscriptionBalanceSnapshot(context.Background(), user.Id, now)
	require.NoError(t, err)
	assert.Equal(t, int64(0), snapFuture.ActiveRemaining)
	assert.Empty(t, snapFuture.Buckets)
	assert.Greater(t, future.SubscriptionId, 0)

	// 2. 当前生效订阅：可被扣费与双账户快照计入
	active, err := GrantWischoicerSubscription(context.Background(), WischoicerSubscriptionGrantRequest{
		CloudId:             "p:stgfo:abcdef0123456789",
		UserId:              user.Id,
		ProductCode:         "stgfo",
		GrantKey:            "stgfo:active",
		AmountQuota:         1000000,
		StartTime:           now - 10,
		EndTime:             now + 7200,
		AllowWalletOverflow: true,
	})
	require.NoError(t, err)

	res, err := PreConsumeUserSubscription("req-active-1", user.Id, "gpt-4o", 0, 300000)
	require.NoError(t, err)
	assert.Equal(t, active.SubscriptionId, res.UserSubscriptionId)

	// 模拟后结算不改钱包 users.quota
	require.NoError(t, PostConsumeSubscriptionQuota(active.SubscriptionId, 0, nil))
	assert.Equal(t, 500000, reloadUserQuota(t, user.Id))

	snapActive, err := GetManagedSubscriptionBalanceSnapshot(context.Background(), user.Id, now)
	require.NoError(t, err)
	assert.Equal(t, int64(1000000), snapActive.ActiveTotal)
	assert.Equal(t, int64(300000), snapActive.ActiveUsed)
	assert.Equal(t, int64(700000), snapActive.ActiveRemaining)
	assert.Len(t, snapActive.Buckets, 1)
	assert.Equal(t, "stgfo:active", snapActive.Buckets[0].GrantKey)

	// 3. 剩余 700000 不足以覆盖 900000，应拒绝单张订阅预扣（由上层按 allow_wallet_overflow 走钱包溢出）
	_, err = PreConsumeUserSubscription("req-active-overflow", user.Id, "gpt-4o", 0, 900000)
	require.Error(t, err)

	// 4. 作废：剩余清零，已消耗 300000 不倒扣，重复作废幂等
	voided, err := VoidWischoicerSubscriptionGrant(context.Background(), "stgfo", "stgfo:active", "refunded")
	require.NoError(t, err)
	assert.Equal(t, WischoicerGrantStatusVoided, voided.Status)
	assert.False(t, voided.AlreadyVoided)
	assert.Equal(t, int64(300000), voided.AmountUsed)
	assert.Greater(t, voided.VoidedAt, int64(0))

	voidReplay, err := VoidWischoicerSubscriptionGrant(context.Background(), "stgfo", "stgfo:active", "refunded again")
	require.NoError(t, err)
	assert.True(t, voidReplay.AlreadyVoided)
	assert.Equal(t, int64(300000), voidReplay.AmountUsed)

	snapAfterVoid, err := GetManagedSubscriptionBalanceSnapshot(context.Background(), user.Id, now)
	require.NoError(t, err)
	assert.Equal(t, int64(0), snapAfterVoid.ActiveRemaining)
	assert.Empty(t, snapAfterVoid.Buckets)
}

func TestValidateSentinelPlanStrictAttributes(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	validPlan := func() *SubscriptionPlan {
		return &SubscriptionPlan{
			Title:               WischoicerCreditGrantPlanTitle,
			Enabled:             false,
			QuotaResetPeriod:    SubscriptionResetNever,
			DurationUnit:        SubscriptionDurationCustom,
			CustomSeconds:       86400,
			AllowBalancePay:     boolPtr(false),
			AllowWalletOverflow: boolPtr(true),
			UpgradeGroup:        "",
			DowngradeGroup:      "",
		}
	}

	require.NoError(t, validateSentinelPlan(validPlan()))

	cases := []struct {
		name   string
		mutate func(p *SubscriptionPlan)
	}{
		{name: "empty quota reset period", mutate: func(p *SubscriptionPlan) { p.QuotaResetPeriod = "" }},
		{name: "unknown quota reset period", mutate: func(p *SubscriptionPlan) { p.QuotaResetPeriod = "unknown" }},
		{name: "nil allow balance pay", mutate: func(p *SubscriptionPlan) { p.AllowBalancePay = nil }},
		{name: "true allow balance pay", mutate: func(p *SubscriptionPlan) { p.AllowBalancePay = boolPtr(true) }},
		{name: "nil allow wallet overflow", mutate: func(p *SubscriptionPlan) { p.AllowWalletOverflow = nil }},
		{name: "false allow wallet overflow", mutate: func(p *SubscriptionPlan) { p.AllowWalletOverflow = boolPtr(false) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := validPlan()
			tc.mutate(p)
			err := validateSentinelPlan(p)
			assert.ErrorIs(t, err, ErrWischoicerGrantInconsistent)
		})
	}
}
