package service

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

// GetUserUsableGroupsByID 按用户 ID 判定身份，决定可用分组（#106 R1 B1）。
// 判定依据是 users.id 是否存在有效 wischoicer_identities 映射，不看组名：
// 映射中的期望分组一律托管专用（含与公开配置同名的分组），托管用户只见自身
// 映射分组；普通用户列表剔除全部映射分组，仅保留 default 例外——自然人个人号
// 使用 default 分组，若把它也剔除会导致所有普通用户失去默认分组。
func GetUserUsableGroupsByID(userID int, userGroup string) map[string]string {
	if model.IsManagedUserGroup(userID) {
		return map[string]string{userGroup: "User group"}
	}
	groups := getUserPublicUsableGroups(userGroup)
	for group := range model.ManagedGroups() {
		if group == "default" {
			continue
		}
		delete(groups, group)
	}
	return groups
}

func GetUserUsableGroups(userGroup string) map[string]string {
	return getUserPublicUsableGroups(userGroup)
}

func getUserPublicUsableGroups(userGroup string) map[string]string {
	groupsCopy := setting.GetUserUsableGroupsCopy()
	if userGroup != "" {
		specialSettings, b := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.Get(userGroup)
		if b {
			// 处理特殊可用分组
			for specialGroup, desc := range specialSettings {
				if after, ok := strings.CutPrefix(specialGroup, "-:"); ok {
					// 移除分组
					groupToRemove := after
					delete(groupsCopy, groupToRemove)
				} else if after, ok := strings.CutPrefix(specialGroup, "+:"); ok {
					// 添加分组
					groupToAdd := after
					groupsCopy[groupToAdd] = desc
				} else {
					// 直接添加分组
					groupsCopy[specialGroup] = desc
				}
			}
		}
		// 如果userGroup不在UserUsableGroups中，返回UserUsableGroups + userGroup。
		// 描述是英文源文本，由 web 控制台翻译；管理员配置的描述原样显示。
		if _, ok := groupsCopy[userGroup]; !ok {
			groupsCopy[userGroup] = "User group"
		}
	}
	// 历史托管分组恒不向普通用户暴露。
	delete(groupsCopy, model.ManagedGroup)
	return groupsCopy
}

func GroupInUserUsableGroups(userGroup, groupName string) bool {
	_, ok := GetUserUsableGroups(userGroup)[groupName]
	return ok
}

func GroupInUserUsableGroupsByID(userID int, userGroup, groupName string) bool {
	_, ok := GetUserUsableGroupsByID(userID, userGroup)[groupName]
	return ok
}

func IsUserSelectableGroup(userGroup, groupName string) bool {
	if groupName == "" || groupName == "auto" {
		return false
	}
	return GroupInUserUsableGroups(userGroup, groupName) && ratio_setting.ContainsGroupRatio(groupName)
}

func IsUserSelectableGroupByID(userID int, userGroup, groupName string) bool {
	if groupName == "" || groupName == "auto" {
		return false
	}
	return GroupInUserUsableGroupsByID(userID, userGroup, groupName) && ratio_setting.ContainsGroupRatio(groupName)
}

// GetUserAutoGroup 根据用户分组获取自动分组设置
func GetUserAutoGroup(userGroup string) []string {
	return getAutoGroups(userGroup, IsUserSelectableGroup)
}

func GetUserAutoGroupByID(userID int, userGroup string) []string {
	return getAutoGroups(userGroup, func(ug, group string) bool {
		return IsUserSelectableGroupByID(userID, ug, group)
	})
}

func getAutoGroups(userGroup string, selectable func(userGroup, groupName string) bool) []string {
	autoGroups := make([]string, 0)
	seen := make(map[string]struct{})
	for _, group := range setting.GetAutoGroups() {
		if !selectable(userGroup, group) {
			continue
		}
		if _, ok := seen[group]; ok {
			continue
		}
		seen[group] = struct{}{}
		autoGroups = append(autoGroups, group)
	}
	return autoGroups
}

// FilterUserTokenAutoGroups applies current permissions before the current
// per-token limit. It intentionally does not fall back to the global Auto list.
func FilterUserTokenAutoGroups(userGroup string, groups []string) []string {
	return filterTokenAutoGroups(groups, func(group string) bool {
		return IsUserSelectableGroup(userGroup, group)
	})
}

func FilterUserTokenAutoGroupsByID(userID int, userGroup string, groups []string) []string {
	return filterTokenAutoGroups(groups, func(group string) bool {
		return IsUserSelectableGroupByID(userID, userGroup, group)
	})
}

func filterTokenAutoGroups(groups []string, selectable func(string) bool) []string {
	maxCount := setting.GetMaxTokenAutoGroups()
	filtered := make([]string, 0, min(len(groups), maxCount))
	seen := make(map[string]struct{})
	for _, group := range groups {
		if !selectable(group) {
			continue
		}
		if _, ok := seen[group]; ok {
			continue
		}
		seen[group] = struct{}{}
		filtered = append(filtered, group)
		if len(filtered) == maxCount {
			break
		}
	}
	return filtered
}

// GetRequestAutoGroups resolves the ordered Auto groups for the current token.
// The absence of the context value means that the token inherits the complete
// global Auto list; a present (even empty) value is an explicit token snapshot.
func GetRequestAutoGroups(c *gin.Context, userGroup string) []string {
	value, ok := common.GetContextKey(c, constant.ContextKeyTokenAutoGroups)
	if !ok {
		return GetUserAutoGroupByID(c.GetInt("id"), userGroup)
	}
	groups, ok := value.([]string)
	if !ok {
		return []string{}
	}
	return FilterUserTokenAutoGroupsByID(c.GetInt("id"), userGroup, groups)
}

// GetGroupsEnabledModels 按 groups 顺序获取各分组启用的模型并去重
func GetGroupsEnabledModels(groups []string) []string {
	seen := make(map[string]struct{})
	models := make([]string, 0)
	for _, group := range groups {
		for _, modelName := range model.GetGroupEnabledModels(group) {
			if _, ok := seen[modelName]; !ok {
				seen[modelName] = struct{}{}
				models = append(models, modelName)
			}
		}
	}
	return models
}

// GetUserGroupRatio 获取用户使用某个分组的倍率
// userGroup 用户分组
// group 需要获取倍率的分组
func GetUserGroupRatio(userGroup, group string) float64 {
	ratio, ok := ratio_setting.GetGroupGroupRatio(userGroup, group)
	if ok {
		return ratio
	}
	return ratio_setting.GetGroupRatio(group)
}
