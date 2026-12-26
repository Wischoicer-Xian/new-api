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
	// 验证 AutoMigrate 连续跑两次幂等
	require.NoError(t, DB.AutoMigrate(&SubscriptionPlan{}, &UserSubscription{}, &WischoicerSubscriptionGrant{}))
	require.NoError(t, DB.AutoMigrate(&SubscriptionPlan{}, &UserSubscription{}, &WischoicerSubscriptionGrant{}))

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

	voidRes, err := VoidWischoicerSubscriptionGrant(context.Background(), "stgfo", "it:concurrent:1", "it void")
	require.NoError(t, err)
	assert.Equal(t, WischoicerGrantStatusVoided, voidRes.Status)
}
