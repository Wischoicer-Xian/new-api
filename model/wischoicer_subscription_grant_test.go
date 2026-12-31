package model

import (
	"context"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupSubGrantTestTables(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(&User{}, &SubscriptionPlan{}, &UserSubscription{}, &SubscriptionPreConsumeRecord{}, &WischoicerGrantPlanAnchor{}, &WischoicerSubscriptionGrant{}, &WischoicerUsagePolicy{}))
	t.Cleanup(func() {
		DB.Where("1 = 1").Delete(&WischoicerUsagePolicy{})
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
		GrantKey:            "stgfo:window",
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
	assert.Equal(t, "stgfo:window", snapActive.Buckets[0].GrantKey)

	// 3. 剩余 700000 不足以覆盖 900000，应拒绝单张订阅预扣（由上层按 allow_wallet_overflow 走钱包溢出）
	_, err = PreConsumeUserSubscription("req-active-overflow", user.Id, "gpt-4o", 0, 900000)
	require.Error(t, err)

	// 4. 作废：剩余清零，已消耗 300000 不倒扣，重复作废幂等
	voided, err := VoidWischoicerSubscriptionGrant(context.Background(), "stgfo", "stgfo:window", "refunded")
	require.NoError(t, err)
	assert.Equal(t, WischoicerGrantStatusVoided, voided.Status)
	assert.False(t, voided.AlreadyVoided)
	assert.Equal(t, int64(300000), voided.AmountUsed)
	assert.Greater(t, voided.VoidedAt, int64(0))

	voidReplay, err := VoidWischoicerSubscriptionGrant(context.Background(), "stgfo", "stgfo:window", "refunded again")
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

// legacyWischoicerSubscriptionGrant 是 #332 之前发布的发放表结构：没有 timeline_version 列。
// 升级用例先用它建表并留一行数据，再用当前模型迁移，证明的是「旧库升级」而不只是全新建表。
type legacyWischoicerSubscriptionGrant struct {
	ID                  int
	ProductCode         string `gorm:"type:varchar(32);not null;uniqueIndex:uk_wis_sub_grant_key,priority:1"`
	GrantKey            string `gorm:"type:varchar(128);not null;uniqueIndex:uk_wis_sub_grant_key,priority:2"`
	CloudID             string `gorm:"type:varchar(64);not null"`
	UserID              int    `gorm:"not null;index:idx_wis_sub_grant_user"`
	UserSubscriptionID  int    `gorm:"not null;index:idx_wis_sub_grant_sub_id"`
	AmountTotal         int64  `gorm:"type:bigint;not null"`
	StartTime           int64  `gorm:"type:bigint;not null"`
	EndTime             int64  `gorm:"type:bigint;not null"`
	AllowWalletOverflow bool   `gorm:"not null;default:true"`
	Status              string `gorm:"type:varchar(16);not null"`
	Reason              string `gorm:"type:varchar(255);default:''"`
	CreatedAt           int64  `gorm:"type:bigint;not null"`
	VoidedAt            int64  `gorm:"type:bigint;not null;default:0"`
}

func (legacyWischoicerSubscriptionGrant) TableName() string { return "wischoicer_subscription_grants" }

// migrateWischoicerGrantAndPolicyTables 是发放表、订阅表与使用策略表的迁移集合。
// 刻意不含 SubscriptionPreConsumeRecord：它含无名 uniqueIndex，MySQL 上二次 AutoMigrate 有既有缺陷。
func migrateWischoicerGrantAndPolicyTables(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(
		&SubscriptionPlan{}, &UserSubscription{}, &WischoicerGrantPlanAnchor{},
		&WischoicerSubscriptionGrant{}, &WischoicerUsagePolicy{},
	))
}

// wischoicerUsagePolicyVersionMatrix 是使用策略「版本只增」的行为矩阵，SQLite 用例与 MySQL / PostgreSQL
// 集成用例共用同一份断言：只增不写旧版本、原文保留、旧库升级与重复迁移、并发首写与并发乱序。
func wischoicerUsagePolicyVersionMatrix(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	const policyV3 = `{"windows":[{"startTime":1798761600,"endTime":1830297600,"defaultPayRateBps":8000,"capabilityOverrides":{"VIDEO_GENERATION":9500},"allowWalletOverflow":false}],"futureField":{"nested":[1,2]}}`

	// 全新建表后重复启动：迁移幂等，唯一键在位。
	migrateWischoicerGrantAndPolicyTables(t)
	migrateWischoicerGrantAndPolicyTables(t)
	assert.True(t, DB.Migrator().HasIndex(&WischoicerUsagePolicy{}, "uk_wup_user"))

	// 从未写入过的账户：回读是「不存在」，不是零版本。
	_, err := GetWischoicerUsagePolicy(ctx, 70001, "stgfo")
	assert.ErrorIs(t, err, ErrWischoicerUsagePolicyNotFound)

	// 首写。
	applied, version, err := PutWischoicerUsagePolicy(ctx, WischoicerUsagePolicy{
		UserID: 70001, ProductCode: "stgfo", Version: 3, PolicyJSON: policyV3,
	})
	require.NoError(t, err)
	assert.True(t, applied)
	assert.Equal(t, int64(3), version)

	row, err := GetWischoicerUsagePolicy(ctx, 70001, "stgfo")
	require.NoError(t, err)
	assert.Equal(t, int64(3), row.Version)
	// 原文保存：new-api 不认识的 futureField 与键序原样回读。
	assert.Equal(t, policyV3, string(row.PolicyJSON))
	firstUpdatedAt := row.UpdatedAt

	// 同版本重推、旧版本乱序：都不写库，回当前版本。
	for _, stale := range []int64{3, 2, 1} {
		applied, version, err = PutWischoicerUsagePolicy(ctx, WischoicerUsagePolicy{
			UserID: 70001, ProductCode: "stgfo", Version: stale, PolicyJSON: `{"windows":[]}`,
		})
		require.NoError(t, err)
		assert.False(t, applied, "version %d", stale)
		assert.Equal(t, int64(3), version, "version %d", stale)
	}
	row, err = GetWischoicerUsagePolicy(ctx, 70001, "stgfo")
	require.NoError(t, err)
	assert.Equal(t, policyV3, string(row.PolicyJSON))
	assert.Equal(t, firstUpdatedAt, row.UpdatedAt, "未写入的调用不得触碰 updated_at")

	// 更大版本覆盖。
	applied, version, err = PutWischoicerUsagePolicy(ctx, WischoicerUsagePolicy{
		UserID: 70001, ProductCode: "stgfo", Version: 7, PolicyJSON: `{"windows":[]}`,
	})
	require.NoError(t, err)
	assert.True(t, applied)
	assert.Equal(t, int64(7), version)

	// 非对象或残缺的 policy、非正版本：拒绝且不落行。
	for name, bad := range map[string]WischoicerUsagePolicy{
		"array":     {UserID: 70002, ProductCode: "stgfo", Version: 1, PolicyJSON: `[]`},
		"scalar":    {UserID: 70002, ProductCode: "stgfo", Version: 1, PolicyJSON: `"x"`},
		"truncated": {UserID: 70002, ProductCode: "stgfo", Version: 1, PolicyJSON: `{"windows":`},
		"empty":     {UserID: 70002, ProductCode: "stgfo", Version: 1, PolicyJSON: ``},
		"zeroVer":   {UserID: 70002, ProductCode: "stgfo", Version: 0, PolicyJSON: `{}`},
		"noUser":    {UserID: 0, ProductCode: "stgfo", Version: 1, PolicyJSON: `{}`},
		"noProduct": {UserID: 70002, ProductCode: "", Version: 1, PolicyJSON: `{}`},
	} {
		_, _, err = PutWischoicerUsagePolicy(ctx, bad)
		assert.ErrorIs(t, err, ErrWischoicerUsagePolicyInvalidArgument, name)
	}
	_, err = GetWischoicerUsagePolicy(ctx, 70002, "stgfo")
	assert.ErrorIs(t, err, ErrWischoicerUsagePolicyNotFound)

	// 另一个账户一行：唯一键按 (user_id, product_code)，互不影响。
	applied, _, err = PutWischoicerUsagePolicy(ctx, WischoicerUsagePolicy{
		UserID: 70001, ProductCode: "other", Version: 1, PolicyJSON: `{"windows":[]}`,
	})
	require.NoError(t, err)
	assert.True(t, applied)

	// 并发首写：8 路带着互不相同的版本写同一个尚不存在的 (账户, 产品)。
	// 不变量：恰好一行；最终版本与内容都是最大的那个；任何一次调用里，返回 applied=true 则回显的版本就是入参版本，
	// 返回 applied=false 则回显的已存版本严格大于入参版本（旧版本从未盖掉更大版本），且最大版本必然生效。
	type putOutcome struct {
		version  int64
		applied  bool
		reported int64
	}
	runConcurrentVersions := func(userId int, productCode string, versions []int64) []putOutcome {
		t.Helper()
		outcomes := make([]putOutcome, len(versions))
		errs := make([]error, len(versions))
		var wg sync.WaitGroup
		for i, v := range versions {
			wg.Go(func() {
				outcomes[i].version = v
				outcomes[i].applied, outcomes[i].reported, errs[i] = PutWischoicerUsagePolicy(ctx, WischoicerUsagePolicy{
					UserID: userId, ProductCode: productCode, Version: v, PolicyJSON: LongText(`{"windows":[],"v":` + strconv.FormatInt(v, 10) + `}`),
				})
			})
		}
		wg.Wait()
		for i := range versions {
			require.NoError(t, errs[i])
			if outcomes[i].applied {
				assert.Equal(t, outcomes[i].version, outcomes[i].reported, "生效的写入必须回显入参版本")
			} else {
				assert.Greater(t, outcomes[i].reported, outcomes[i].version, "被拒的旧版本必须回显更大的已存版本")
			}
		}
		return outcomes
	}
	outcomes := runConcurrentVersions(70003, "stgfo", []int64{3, 1, 7, 5, 2, 8, 4, 6})
	var rowCount int64
	require.NoError(t, DB.Model(&WischoicerUsagePolicy{}).Where("user_id = ? AND product_code = ?", 70003, "stgfo").Count(&rowCount).Error)
	assert.Equal(t, int64(1), rowCount)
	row, err = GetWischoicerUsagePolicy(ctx, 70003, "stgfo")
	require.NoError(t, err)
	assert.Equal(t, int64(8), row.Version)
	assert.Equal(t, `{"windows":[],"v":8}`, string(row.PolicyJSON))
	assert.True(t, outcomes[5].applied, "最大版本必须生效")

	// 已有行上的并发乱序：最终仍是最大版本，内容与版本对应。
	outcomes = runConcurrentVersions(70003, "stgfo", []int64{12, 10, 15, 11, 14, 13})
	row, err = GetWischoicerUsagePolicy(ctx, 70003, "stgfo")
	require.NoError(t, err)
	assert.Equal(t, int64(15), row.Version)
	assert.Equal(t, `{"windows":[],"v":15}`, string(row.PolicyJSON))
	assert.True(t, outcomes[2].applied, "最大版本必须生效")
}

// wischoicerGrantWindowMatrix 是发放窗口调整的行为矩阵，SQLite 用例与 MySQL / PostgreSQL 集成用例共用：
// 旧库升级与重复迁移、只写更大版本、允许终点已成过去、停用窗口、过期后恢复、作废后不调整、失败整笔回滚、并发乱序。
func wischoicerGrantWindowMatrix(t *testing.T) {
	t.Helper()
	ctx := context.Background()

	// 升级路径：先建发布版旧表并留一行，再用当前模型迁移两次（第二次模拟再次启动）。
	require.NoError(t, DB.Migrator().DropTable(&WischoicerSubscriptionGrant{}))
	require.NoError(t, DB.AutoMigrate(&legacyWischoicerSubscriptionGrant{}))
	require.NoError(t, DB.Create(&legacyWischoicerSubscriptionGrant{
		ProductCode: "stgfo", GrantKey: "legacy:1", CloudID: "p:stgfo:0000000000000001",
		UserID: 1, UserSubscriptionID: 1, AmountTotal: 1, StartTime: 1, EndTime: 2,
		Status: WischoicerGrantStatusGranted, CreatedAt: 1,
	}).Error)
	migrateWischoicerGrantAndPolicyTables(t)
	migrateWischoicerGrantAndPolicyTables(t)
	var upgraded WischoicerSubscriptionGrant
	require.NoError(t, DB.Where("grant_key = ?", "legacy:1").First(&upgraded).Error)
	assert.Equal(t, WischoicerGrantStatusGranted, upgraded.Status)
	assert.Zero(t, upgraded.TimelineVersion, "旧数据升级后版本取默认值 0")
	assert.True(t, DB.Migrator().HasIndex(&WischoicerSubscriptionGrant{}, "uk_wis_sub_grant_key"), "升级后唯一键保留")
	var legacyDup int64
	require.NoError(t, DB.Model(&legacyWischoicerSubscriptionGrant{}).Where("grant_key = ?", "legacy:1").Count(&legacyDup).Error)
	assert.Equal(t, int64(1), legacyDup)

	user := seedWischoicerUser(t, 62001, 500000)
	t.Cleanup(func() { DB.Unscoped().Delete(&User{}, user.Id) })

	now := common.GetTimestamp()
	_, err := GrantWischoicerSubscription(ctx, WischoicerSubscriptionGrantRequest{
		CloudId:             "p:stgfo:0123456789abcdef",
		UserId:              user.Id,
		ProductCode:         "stgfo",
		GrantKey:            "stgfo:window",
		AmountQuota:         1000000,
		StartTime:           now - 60,
		EndTime:             now + 3600,
		AllowWalletOverflow: true,
	})
	require.NoError(t, err)

	view, err := GetWischoicerSubscriptionGrant(ctx, "stgfo", "stgfo:window")
	require.NoError(t, err)
	assert.Zero(t, view.TimelineVersion, "发放后尚未调整过")

	adjust := func(version, start, end int64) *WischoicerGrantWindowResult {
		t.Helper()
		result, err := AdjustWischoicerSubscriptionGrantWindow(ctx, WischoicerGrantWindowRequest{
			ProductCode: "stgfo", GrantKey: "stgfo:window", StartTime: start, EndTime: end, TimelineVersion: version,
		})
		require.NoError(t, err)
		return result
	}
	bucket := func() (WischoicerSubscriptionGrant, UserSubscription) {
		t.Helper()
		var g WischoicerSubscriptionGrant
		require.NoError(t, DB.Where("product_code = ? AND grant_key = ?", "stgfo", "stgfo:window").First(&g).Error)
		var s UserSubscription
		require.NoError(t, DB.Where("id = ?", g.UserSubscriptionId).First(&s).Error)
		return g, s
	}
	activeBucketCount := func() int {
		t.Helper()
		snapshot, err := GetManagedSubscriptionBalanceSnapshot(ctx, user.Id, common.GetTimestamp())
		require.NoError(t, err)
		count := 0
		for _, b := range snapshot.Buckets {
			if b.GrantKey == "stgfo:window" {
				count++
			}
		}
		return count
	}

	// 更大版本：发放记录与订阅行在同一个事务里改写。
	result := adjust(3, now-60, now+7200)
	assert.True(t, result.Applied)
	assert.Equal(t, int64(3), result.TimelineVersion)
	g, s := bucket()
	assert.Equal(t, int64(3), g.TimelineVersion)
	assert.Equal(t, now+7200, g.EndTime)
	assert.Equal(t, g.StartTime, s.StartTime)
	assert.Equal(t, g.EndTime, s.EndTime)
	assert.Equal(t, "active", s.Status)

	// 同版本与旧版本：200 语义（不报错）、不写库、回当前版本。
	for _, stale := range []int64{3, 2, 1} {
		result = adjust(stale, now-6000, now+9999)
		assert.False(t, result.Applied, "version %d", stale)
		assert.Equal(t, int64(3), result.TimelineVersion, "version %d", stale)
	}
	g, _ = bucket()
	assert.Equal(t, int64(3), g.TimelineVersion)
	assert.Equal(t, now-60, g.StartTime)
	assert.Equal(t, now+7200, g.EndTime)

	// 不合法入参与不存在的发放键。
	for name, bad := range map[string]WischoicerGrantWindowRequest{
		"zeroVersion":  {ProductCode: "stgfo", GrantKey: "stgfo:window", StartTime: now, EndTime: now, TimelineVersion: 0},
		"zeroStart":    {ProductCode: "stgfo", GrantKey: "stgfo:window", StartTime: 0, EndTime: now, TimelineVersion: 9},
		"negativeEnd":  {ProductCode: "stgfo", GrantKey: "stgfo:window", StartTime: now, EndTime: -1, TimelineVersion: 9},
		"missingGrant": {ProductCode: "stgfo", GrantKey: "stgfo:missing", StartTime: now, EndTime: now, TimelineVersion: 9},
	} {
		_, err = AdjustWischoicerSubscriptionGrantWindow(ctx, bad)
		if name == "missingGrant" {
			assert.ErrorIs(t, err, ErrWischoicerGrantNotFound, name)
		} else {
			assert.ErrorIs(t, err, ErrWischoicerGrantInvalidArgument, name)
		}
	}
	g, _ = bucket()
	assert.Equal(t, int64(3), g.TimelineVersion)

	// 暂停收窄：终点已是过去时刻，仍然生效；桶立刻不可用，过期巡检随后把订阅行置为 expired。
	result = adjust(4, now-60, now-30)
	assert.True(t, result.Applied, "不得要求 endTime 晚于当前时刻")
	assert.Equal(t, 0, activeBucketCount())
	expired, err := ExpireDueSubscriptions(200)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, expired, 1)
	g, s = bucket()
	assert.Equal(t, WischoicerGrantStatusGranted, g.Status)
	assert.Equal(t, "expired", s.Status)

	// 恢复：窗口重新覆盖当前时刻，自然过期的订阅行回到 active，余额不动。
	result = adjust(5, now-60, now+7200)
	assert.True(t, result.Applied)
	g, s = bucket()
	assert.Equal(t, int64(5), g.TimelineVersion)
	assert.Equal(t, "active", s.Status)
	assert.Equal(t, int64(1000000), s.AmountTotal)
	assert.Equal(t, int64(0), s.AmountUsed)
	assert.Equal(t, 1, activeBucketCount())

	// 停用：endTime <= startTime 的窗口永不命中，余额不动，也不被过期巡检改写状态。
	result = adjust(6, now+100, now+100)
	assert.True(t, result.Applied)
	assert.Equal(t, 0, activeBucketCount())
	_, err = ExpireDueSubscriptions(200)
	require.NoError(t, err)
	g, s = bucket()
	assert.Equal(t, int64(6), g.TimelineVersion)
	assert.Equal(t, "active", s.Status)
	assert.Equal(t, now+100, s.EndTime)

	// 用更大的版本重新打开。
	result = adjust(7, now-60, now+7200)
	assert.True(t, result.Applied)
	assert.Equal(t, 1, activeBucketCount())

	// 作废是终态：之后即使带着更大的版本也不调整，回已记录的版本且零写入。
	_, err = VoidWischoicerSubscriptionGrant(ctx, "stgfo", "stgfo:window", "refund")
	require.NoError(t, err)
	result = adjust(9, now-60, now+99999)
	assert.False(t, result.Applied)
	assert.Equal(t, int64(7), result.TimelineVersion)
	g, s = bucket()
	assert.Equal(t, int64(7), g.TimelineVersion)
	assert.Equal(t, WischoicerGrantStatusVoided, g.Status)
	assert.Equal(t, now+7200, g.EndTime)
	assert.Equal(t, "cancelled", s.Status)

	// 订阅行缺失：整笔回滚，发放记录上的版本与窗口都不变。
	_, err = GrantWischoicerSubscription(ctx, WischoicerSubscriptionGrantRequest{
		CloudId: "p:stgfo:0123456789abcdef", UserId: user.Id, ProductCode: "stgfo", GrantKey: "stgfo:orphan",
		AmountQuota: 500000, StartTime: now - 60, EndTime: now + 3600, AllowWalletOverflow: true,
	})
	require.NoError(t, err)
	require.NoError(t, DB.Where("id = ?", grantOrphanSubscriptionID(t)).Delete(&UserSubscription{}).Error)
	_, err = AdjustWischoicerSubscriptionGrantWindow(ctx, WischoicerGrantWindowRequest{
		ProductCode: "stgfo", GrantKey: "stgfo:orphan", StartTime: now - 60, EndTime: now + 7200, TimelineVersion: 2,
	})
	assert.ErrorIs(t, err, ErrWischoicerGrantInconsistent)
	var orphan WischoicerSubscriptionGrant
	require.NoError(t, DB.Where("grant_key = ?", "stgfo:orphan").First(&orphan).Error)
	assert.Zero(t, orphan.TimelineVersion, "失败的事务不得留下半截写入")
	assert.Equal(t, now+3600, orphan.EndTime)

	// 并发乱序：8 路带着互不相同的版本与窗口调整同一个桶。不变量：最终版本是最大值、窗口与该版本对应，
	// 发放记录与订阅行一致；生效的调整回显入参版本，被拒的旧版本回显严格更大的已存版本，最大版本必然生效。
	_, err = GrantWischoicerSubscription(ctx, WischoicerSubscriptionGrantRequest{
		CloudId: "p:stgfo:0123456789abcdef", UserId: user.Id, ProductCode: "stgfo", GrantKey: "stgfo:race",
		AmountQuota: 800000, StartTime: now - 60, EndTime: now + 3600, AllowWalletOverflow: true,
	})
	require.NoError(t, err)
	raceVersions := []int64{11, 18, 12, 16, 13, 15, 14, 17}
	raceApplied := make([]bool, len(raceVersions))
	raceReported := make([]int64, len(raceVersions))
	raceErrs := make([]error, len(raceVersions))
	var wg sync.WaitGroup
	for i, v := range raceVersions {
		wg.Go(func() {
			res, err := AdjustWischoicerSubscriptionGrantWindow(ctx, WischoicerGrantWindowRequest{
				ProductCode: "stgfo", GrantKey: "stgfo:race",
				StartTime: now - 60, EndTime: now + 1000*v, TimelineVersion: v,
			})
			raceErrs[i] = err
			if err == nil {
				raceApplied[i] = res.Applied
				raceReported[i] = res.TimelineVersion
			}
		})
	}
	wg.Wait()
	for i, v := range raceVersions {
		require.NoError(t, raceErrs[i])
		if raceApplied[i] {
			assert.Equal(t, v, raceReported[i], "生效的调整必须回显入参版本")
		} else {
			assert.Greater(t, raceReported[i], v, "被拒的旧版本必须回显更大的已存版本")
		}
	}
	assert.True(t, raceApplied[1], "最大版本必须生效")
	var raceGrant WischoicerSubscriptionGrant
	require.NoError(t, DB.Where("grant_key = ?", "stgfo:race").First(&raceGrant).Error)
	assert.Equal(t, int64(18), raceGrant.TimelineVersion)
	assert.Equal(t, now+18000, raceGrant.EndTime)
	var raceSub UserSubscription
	require.NoError(t, DB.Where("id = ?", raceGrant.UserSubscriptionId).First(&raceSub).Error)
	assert.Equal(t, raceGrant.StartTime, raceSub.StartTime)
	assert.Equal(t, raceGrant.EndTime, raceSub.EndTime)
	assert.Equal(t, "active", raceSub.Status)
}

// grantOrphanSubscriptionID 取 stgfo:orphan 桶对应的订阅行号。
func grantOrphanSubscriptionID(t *testing.T) int {
	t.Helper()
	var orphan WischoicerSubscriptionGrant
	require.NoError(t, DB.Where("grant_key = ?", "stgfo:orphan").First(&orphan).Error)
	return orphan.UserSubscriptionId
}

func TestWischoicerUsagePolicyVersionOnlyIncreases(t *testing.T) {
	setupSubGrantTestTables(t)
	wischoicerUsagePolicyVersionMatrix(t)
}

func TestWischoicerSubscriptionGrantWindowAdjust(t *testing.T) {
	setupSubGrantTestTables(t)
	wischoicerGrantWindowMatrix(t)
}

// TestWischoicerUsagePolicyConcurrencyOnSharedFileSQLite 在多连接的文件 SQLite 上重跑两个矩阵：
// 默认夹具是单连接内存库，事务在连接池处就被串行化，验证不到 SQLite 真并发下的写锁冲突与重试。
func TestWischoicerUsagePolicyConcurrencyOnSharedFileSQLite(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "usage-policy.db")+"?_pragma=busy_timeout(10000)"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(8)
	prevDB := DB
	DB = db
	t.Cleanup(func() {
		DB = prevDB
		_ = sqlDB.Close()
	})
	require.NoError(t, DB.AutoMigrate(&User{}))

	wischoicerUsagePolicyVersionMatrix(t)
	wischoicerGrantWindowMatrix(t)
}
