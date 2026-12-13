package service

import (
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestManagedGroupIsolation(t *testing.T) {
	require.Equal(t, map[string]string{model.ManagedGroup: "User group"}, GetUserUsableGroups(model.ManagedGroup))
	require.False(t, GroupInUserUsableGroups("default", model.ManagedGroup))
	require.Empty(t, FilterUserTokenAutoGroups(model.ManagedGroup, []string{"default", "vip"}))
}
