//go:build integration

package model

import (
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 真实 MySQL / PostgreSQL 行锁下：同一 holdId 并发预扣只扣一次，
// 并发结算/退款只有一个赢家释放，孤儿回收不双退。
func TestTokenQuotaHold_DatabaseConcurrentReserveAndRelease(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	seedWischoicerUser(t, 60090, 0)
	token := seedManagedToken(t, 60090, "hold-it-token", "{{SECRET_pw6vfafc}}", common.TokenStatusEnabled, 100)
	req := ReserveTokenQuotaHoldRequest{
		HoldID: "hold:it-1", UserID: 60090, TokenID: token.Id,
		Quota: 80, Source: TokenQuotaHoldSourceSync,
	}
	const callers = 8
	oks := make([]bool, callers)
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			oks[i], errs[i] = ReserveTokenQuotaHold(req)
		}()
	}
	wg.Wait()
	for i := range callers {
		require.NoError(t, errs[i])
		assert.True(t, oks[i])
	}
	assert.Equal(t, 20, reloadToken(t, token.Id).RemainQuota)
	summary, err := GetTokenQuotaInFlight(60090, token.Id)
	require.NoError(t, err)
	assert.Equal(t, 80, summary.InFlightQuota)

	// 并发「结算 60」与「全额退款」：CAS 只有一个赢家，子 Key 最终只留赢家的结果。
	const settlers = 10
	outcomes := make([]int, settlers)
	for i := range settlers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				_, credited, released, err := SettleTokenQuotaHold("hold:it-1", 60, TokenQuotaHoldReleasedBySettle)
				require.NoError(t, err)
				if released {
					outcomes[i] = credited
				}
				return
			}
			credited, released, err := ReleaseTokenQuotaHold("hold:it-1", TokenQuotaHoldReleasedByRefund)
			require.NoError(t, err)
			if released {
				outcomes[i] = credited
			}
		}(i)
	}
	wg.Wait()
	totalCredited := 0
	for _, credited := range outcomes {
		totalCredited += credited
	}
	remain := reloadToken(t, token.Id).RemainQuota
	assert.Equal(t, remain-20, totalCredited, "回补总额与余额变化一致，且只有一个赢家")
	assert.True(t, remain == 40 || remain == 100, "结算 60 留 20 → 余额 40；全额退款 → 余额 100，实际 %d", remain)
}
