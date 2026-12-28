package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWischoicerSubscriptionGrantTokenConfig(t *testing.T) {
	t.Run("empty disables route cleanly", func(t *testing.T) {
		t.Setenv(EnvWischoicerSubscriptionGrantToken, "")
		t.Setenv(EnvWischoicerSubscriptionGrantTokenNext, "")
		require.NoError(t, initWischoicerRechargeConfig())
		assert.False(t, WischoicerSubscriptionGrantEnabled)
	})

	t.Run("short current fails startup", func(t *testing.T) {
		t.Setenv(EnvWischoicerSubscriptionGrantToken, "too-short")
		t.Setenv(EnvWischoicerSubscriptionGrantTokenNext, "")
		err := initWischoicerRechargeConfig()
		require.Error(t, err)
		assert.Contains(t, err.Error(), EnvWischoicerSubscriptionGrantToken)
	})

	t.Run("short next fails startup", func(t *testing.T) {
		t.Setenv(EnvWischoicerSubscriptionGrantToken, "0123456789abcdef0123456789abcdef")
		t.Setenv(EnvWischoicerSubscriptionGrantTokenNext, "x")
		err := initWischoicerRechargeConfig()
		require.Error(t, err)
		assert.Contains(t, err.Error(), EnvWischoicerSubscriptionGrantTokenNext)
	})

	t.Run("valid current and next enable route", func(t *testing.T) {
		t.Setenv(EnvWischoicerSubscriptionGrantToken, "0123456789abcdef0123456789abcdef")
		t.Setenv(EnvWischoicerSubscriptionGrantTokenNext, "fedcba9876543210fedcba9876543210")
		require.NoError(t, initWischoicerRechargeConfig())
		assert.True(t, WischoicerSubscriptionGrantEnabled)
	})
}
