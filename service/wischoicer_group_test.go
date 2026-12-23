package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/require"
)

func TestManagedGroupIsolation(t *testing.T) {
	require.False(t, GroupInUserUsableGroupsByID(0, "default", model.ManagedGroup))
	require.Equal(t, []string{"default", "vip"}, FilterUserTokenAutoGroupsByID(0, "default", []string{"default", "vip"}))
}

// TestManagedGroupMappingIsolation 验证 #106：托管用户的可用分组由身份映射的
// 期望分组决定，托管分组不向普通用户暴露；公开同名分组（自然人个人号的
// default）保留普通语义，其余同名分组一律按身份映射判定。
func TestManagedGroupMappingIsolation(t *testing.T) {
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.WischoicerIdentity{}))
	const cloudID = "p:ws:0123456789abcdef"
	const productGroup = "wisws"
	token, err := model.ProvisionWischoicer(cloudID, "group-mapping-owner", "group-mapping-password", productGroup, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		model.DB.Where("cloud_id = ?", cloudID).Delete(&model.WischoicerIdentity{})
		model.DB.Unscoped().Delete(&model.Token{}, token.Id)
		model.DB.Unscoped().Delete(&model.User{}, token.UserId)
	})
	require.Contains(t, model.ManagedGroups(), productGroup)
	require.Equal(t, map[string]string{productGroup: "User group"}, GetUserUsableGroupsByID(token.UserId, productGroup))
	require.False(t, GroupInUserUsableGroupsByID(token.UserId, productGroup, "default"))
	require.False(t, GroupInUserUsableGroupsByID(token.UserId, productGroup, "vip"))
	require.False(t, GroupInUserUsableGroupsByID(0, "default", productGroup))
	require.False(t, GroupInUserUsableGroupsByID(0, "default", model.ManagedGroup))
	// 自然人个人号 default 例外：普通用户与个人托管户都保持原公开视野。
	publicGroups := GetUserUsableGroupsByID(0, "default")
	require.Contains(t, publicGroups, "default")
	require.Contains(t, publicGroups, "vip")
	require.NotContains(t, publicGroups, productGroup)
	require.NotContains(t, publicGroups, model.ManagedGroup)
}

// TestSameNamedProductGroupIsolation 钉住 R1 B1：产品分组与公开可用分组同名时，
// 仍按用户是否有身份映射判定——托管用户只见该分组，普通用户看不到该分组。
func TestSameNamedProductGroupIsolation(t *testing.T) {
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.WischoicerIdentity{}))
	const cloudID = "p:vip:abcdef0123456789"
	const sameNameGroup = "vip" // 与 setting.userUsableGroups 的公开 vip 同名
	token, err := model.ProvisionWischoicer(cloudID, "same-name-owner", "same-name-password", sameNameGroup, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		model.DB.Where("cloud_id = ?", cloudID).Delete(&model.WischoicerIdentity{})
		model.DB.Unscoped().Delete(&model.Token{}, token.Id)
		model.DB.Unscoped().Delete(&model.User{}, token.UserId)
	})
	require.Contains(t, model.ManagedGroups(), sameNameGroup)
	// 托管用户：按身份只可见自身映射的 vip；auto 列表里的 default 不可选。
	require.Equal(t, map[string]string{sameNameGroup: "User group"}, GetUserUsableGroupsByID(token.UserId, sameNameGroup))
	require.False(t, GroupInUserUsableGroupsByID(token.UserId, sameNameGroup, "default"))
	require.Equal(t, []string{sameNameGroup}, FilterUserTokenAutoGroupsByID(token.UserId, sameNameGroup, []string{"default", "vip"}))
	require.Empty(t, GetUserAutoGroupByID(token.UserId, sameNameGroup))
	// 普通用户：即使分组名 vip 相同，也只看到公开分组配置（不含任何映射分组）。
	plain := model.User{Username: "plain-vip-user", Group: "default", Password: "{{SECRET_yq7n3pj9}}", Status: common.UserStatusEnabled, Role: common.RoleCommonUser}
	require.NoError(t, model.DB.Create(&plain).Error)
	t.Cleanup(func() { model.DB.Unscoped().Delete(&model.User{}, plain.Id) })
	require.Contains(t, GetUserUsableGroupsByID(plain.Id, plain.Group), "default")
	require.False(t, GroupInUserUsableGroupsByID(plain.Id, plain.Group, sameNameGroup),
		"a plain user must not see the same-named mapped group vip")
	require.False(t, GroupInUserUsableGroupsByID(plain.Id, plain.Group, model.ManagedGroup))

	// 同一普通用户被授予公开 vip 视野时，同名映射分组必须从可用分组中剔除：
	// 若把普通用户过滤改回按组名判断或删掉，断言会因 vip 仍在而失败。
	specialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup
	originalSpecial := specialGroups.ReadAll()
	originalUsable := setting.UserUsableGroups2JSONString()
	t.Cleanup(func() {
		specialGroups.Clear()
		specialGroups.AddAll(originalSpecial)
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsable))
	})
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default group","vip":"VIP group"}`))
	specialGroups.Set("default", map[string]string{"+:vip": "VIP group"})
	require.Equal(t, map[string]string{"default": "Default group", "vip": "VIP group"}, getUserPublicUsableGroups(plain.Group), "special usable group config is applied")
	require.Equal(t, map[string]string{"default": "Default group"}, GetUserUsableGroupsByID(plain.Id, plain.Group),
		"the mapped same-named vip group must be removed for plain users")
	require.False(t, GroupInUserUsableGroupsByID(plain.Id, plain.Group, sameNameGroup), "mapped same-named vip stays hidden from plain users")
}
