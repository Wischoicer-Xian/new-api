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

// TestManagedGroupMappingIsolation 验证 #106：托管用户的可用分组由身份映射的
// 期望分组决定，托管分组不向普通用户暴露；公开同名分组（如自然人个人号的
// default）保持普通语义。
func TestManagedGroupMappingIsolation(t *testing.T) {
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.WischoicerIdentity{}))
	const cloudID = "p:ws:0123456789abcdef"
	const productGroup = "wisws"
	token, err := model.ProvisionWischoicer(cloudID, "group-mapping-owner", "group-mapping-password", productGroup)
	require.NoError(t, err)
	t.Cleanup(func() {
		model.DB.Where("cloud_id = ?", cloudID).Delete(&model.WischoicerIdentity{})
		model.DB.Unscoped().Delete(&model.Token{}, token.Id)
		model.DB.Unscoped().Delete(&model.User{}, token.UserId)
	})
	require.Contains(t, model.ManagedGroups(), productGroup)
	require.Equal(t, map[string]string{productGroup: "User group"}, GetUserUsableGroups(productGroup))
	require.False(t, GroupInUserUsableGroups(productGroup, "default"))
	require.False(t, GroupInUserUsableGroups("default", productGroup))
	require.False(t, GroupInUserUsableGroups("default", model.ManagedGroup))
	// 公开分组不受托管集合影响：default 里的普通用户与个人托管户都保持原视野
	publicGroups := GetUserUsableGroups("default")
	require.Contains(t, publicGroups, "default")
	require.Contains(t, publicGroups, "vip")
	require.NotContains(t, publicGroups, productGroup)
	require.NotContains(t, publicGroups, model.ManagedGroup)
}
