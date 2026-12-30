//go:build integration

package model

import (
	"github.com/stretchr/testify/require"
	"sync"
	"testing"
)

func TestDirectQuotaConcurrentProvisionSameAccount(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	t.Setenv(directQuotaProductsEnv, "lcqa")
	const cloudID = "p:lcqa:7678901234567890"
	const login = "lcqa-qa-one"
	var wg sync.WaitGroup
	var ids [4]int
	var errs [4]error
	start := make(chan struct{})
	for i := range ids {
		wg.Go(func() {
			<-start
			token, err := ProvisionWischoicer(cloudID, login, "qa-mode-replay", "same", false)
			errs[i] = err
			if token != nil {
				ids[i] = token.Id
			}
		})
	}
	close(start)
	wg.Wait()
	for i := range ids {
		require.NoError(t, errs[i])
		require.Positive(t, ids[i])
		require.Equal(t, ids[0], ids[i])
	}
	var row WischoicerIdentity
	require.NoError(t, DB.Take(&row, "cloud_id=?", cloudID).Error)
	require.True(t, row.UsesDirectQuota())
	require.Equal(t, ids[0], row.TokenID)
	var count int64
	require.NoError(t, DB.Model(&Token{}).Where("user_id=?", row.UserID).Count(&count).Error)
	require.EqualValues(t, 1, count)
	_, err := ProvisionWischoicer(cloudID, login, "different-qa-password", "same", false)
	require.ErrorIs(t, err, ErrIdentityConflict)
}
