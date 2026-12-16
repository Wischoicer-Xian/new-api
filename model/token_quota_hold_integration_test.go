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

	released := make([]bool, 2)
	quotas := make([]int, 2)
	for i, reason := range []string{TokenQuotaHoldReleasedBySettle, TokenQuotaHoldReleasedByRefund} {
		wg.Add(1)
		go func(i int, reason string) {
			defer wg.Done()
			quota, ok, err := ReleaseTokenQuotaHold("hold:it-1", reason)
			require.NoError(t, err)
			quotas[i], released[i] = quota, ok
		}(i, reason)
	}
	wg.Wait()
	assert.Equal(t, 80, quotas[0]+quotas[1])
	assert.Equal(t, 100, reloadToken(t, token.Id).RemainQuota)
}
