//go:build integration

package model

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWischoicerSubscriptionGrantMySQLIntegration(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	// 既有 SubscriptionPreConsumeRecord 含无名 uniqueIndex，受 GORM MySQL 二次迁移已知 bug 影响只迁移一次；
	// 本次新增表（WischoicerGrantPlanAnchor、WischoicerSubscriptionGrant）验证连续跑两次 AutoMigrate 幂等。
	require.NoError(t, DB.AutoMigrate(&SubscriptionPreConsumeRecord{}))
	require.NoError(t, DB.AutoMigrate(&SubscriptionPlan{}, &UserSubscription{}, &WischoicerGrantPlanAnchor{}, &WischoicerSubscriptionGrant{}))
	require.NoError(t, DB.AutoMigrate(&SubscriptionPlan{}, &UserSubscription{}, &WischoicerGrantPlanAnchor{}, &WischoicerSubscriptionGrant{}))

	user := seedWischoicerUser(t, 72001, 100000)
	now := common.GetTimestamp()
	req := WischoicerSubscriptionGrantRequest{
		CloudId:             "p:stgfo:0011223344556677",
		UserId:              user.Id,
		ProductCode:         "stgfo",
		GrantKey:            "it:concurrent:1",
		AmountQuota:         500000,
		StartTime:           now - 5,
		EndTime:             now + 3600,
		AllowWalletOverflow: true,
		Reason:              "mysql concurrency test",
	}

	// 并发 8 路同 grant_key 发放，断言仅创建 1 条 UserSubscription
	var wg sync.WaitGroup
	var errCount atomic.Int32
	subIDs := make([]int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			res, err := GrantWischoicerSubscription(context.Background(), req)
			if err != nil {
				t.Logf("goroutine %d err: %v", idx, err)
				errCount.Add(1)
				return
			}
			subIDs[idx] = res.SubscriptionId
		}(i)
	}
	wg.Wait()
	require.Zero(t, errCount.Load())
	for i := 1; i < len(subIDs); i++ {
		assert.Equal(t, subIDs[0], subIDs[i])
	}

	var grantCount int64
	require.NoError(t, DB.Model(&WischoicerSubscriptionGrant{}).Where("product_code = ? AND grant_key = ?", "stgfo", "it:concurrent:1").Count(&grantCount).Error)
	assert.Equal(t, int64(1), grantCount)

	var anchorCount int64
	require.NoError(t, DB.Model(&WischoicerGrantPlanAnchor{}).Count(&anchorCount).Error)
	assert.Equal(t, int64(1), anchorCount)

	var planCount int64
	require.NoError(t, DB.Model(&SubscriptionPlan{}).Where("title = ?", WischoicerCreditGrantPlanTitle).Count(&planCount).Error)
	assert.Equal(t, int64(1), planCount)

	// 并发 Void vs PreConsume，验证无死锁且作废后新请求不会再选中已取消订阅
	var raceWG sync.WaitGroup
	raceWG.Add(2)
	go func() {
		defer raceWG.Done()
		_, _ = VoidWischoicerSubscriptionGrant(context.Background(), "stgfo", "it:concurrent:1", "it void race")
	}()
	go func() {
		defer raceWG.Done()
		_, _ = PreConsumeUserSubscription("it-race-req-1", user.Id, "gpt-4o", 0, 100)
	}()
	raceWG.Wait()

	var afterVoid WischoicerSubscriptionGrant
	require.NoError(t, DB.Where("product_code = ? AND grant_key = ?", "stgfo", "it:concurrent:1").First(&afterVoid).Error)
	assert.Equal(t, WischoicerGrantStatusVoided, afterVoid.Status)

	_, err := PreConsumeUserSubscription("it-after-void-req", user.Id, "gpt-4o", 0, 100)
	require.Error(t, err)
}

// TestWischoicerUsagePolicyAndWindowAdjustIntegration 在真实 MySQL / PostgreSQL 上重跑 #332 的两个行为矩阵：
// 使用策略版本只增（含旧库升级、并发首写与乱序）与发放窗口调整（含旧库升级、暂停收窄、停用、过期恢复、作废、回滚、并发）。
// 两个矩阵与 SQLite 用例是同一份断言，见 wischoicerUsagePolicyVersionMatrix / wischoicerGrantWindowMatrix。
func TestWischoicerUsagePolicyAndWindowAdjustIntegration(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	wischoicerUsagePolicyVersionMatrix(t)
	wischoicerGrantWindowMatrix(t)
}
