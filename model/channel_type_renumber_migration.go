package model

import (
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"gorm.io/gorm"
)

// channelTypeRenumberMarker 记录 ApiNebula 下线后的渠道编号重排已经执行过。
// 纯 ID 重排无法从数据本身判断“是否已经做过”（第二次执行会把 61 再推一遍），
// 必须用一次性标记保证幂等。
const channelTypeRenumberMarker = "ChannelTypeRenumberPostApiNebula"

// legacyChannelTypeApiNebula 是 fork 历史上 ApiNebula 占用的渠道编号。常量已随
// ApiNebula 一起删除，这里只保留迁移所需的字面值。
const legacyChannelTypeApiNebula = 61

// migrateChannelTypeRenumberPostApiNebula 把存量渠道行对齐到 ApiNebula 下线后的
// 上游编号：Task Plugin 61、vLLM 62、SGLang 63。不重排的话，原 62 的 Task Plugin
// 会被解释成 vLLM、原 63 的 vLLM 被解释成 SGLang，线上渠道直接错位。
//
// 重排顺序刻意从低到高（62→61、63→62、64→63）：每一步的目标槽位都已被上一步
// 腾空，不会级联。原 61 的 ApiNebula 行不删除（删渠道属于业务数据改写），只统一
// 置为手动停用并留在 61；它们没有 task_plugin_key，保存路径会拒绝把它们当成
// 真正的 Task Plugin，管理员确认后可自行清理。
//
// 整个重排在一个事务里完成并写入标记，启动时重复调用是安全的。
func migrateChannelTypeRenumberPostApiNebula(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("migrate channel type renumber: database is nil")
	}
	if !db.Migrator().HasTable(&Channel{}) || !db.Migrator().HasTable(&Option{}) {
		return nil
	}
	// Find 而不是 First：首次启动标记必然不存在，First 会把 ErrRecordNotFound 当
	// 错误打一行日志，每次冷启动都刷屏。
	var markers []Option
	if err := db.Where(Option{Key: channelTypeRenumberMarker}).Limit(1).Find(&markers).Error; err != nil {
		return fmt.Errorf("check channel type renumber marker: %w", err)
	}
	if len(markers) > 0 {
		return nil
	}

	// remap 按 from 升序执行，目标槽位总是已被上一步腾空。from 是 fork 的旧编号，
	// 对应常量已不存在，所以写字面值。
	type remap struct{ from, to int }
	remaps := []remap{
		{62, constant.ChannelTypeTaskPlugin}, // Task Plugin: fork 62 → upstream 61
		{63, constant.ChannelTypeVLLM},       // vLLM: fork 63 → upstream 62
		{64, constant.ChannelTypeSGLang},     // SGLang: fork 64 → upstream 63
	}

	var disabledLegacy int64
	moved := make([]int64, len(remaps))
	err := db.Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&Channel{}).
			Where("type = ?", legacyChannelTypeApiNebula).
			Update("status", common.ChannelStatusManuallyDisabled)
		if result.Error != nil {
			return result.Error
		}
		disabledLegacy = result.RowsAffected
		for i, step := range remaps {
			result := tx.Model(&Channel{}).
				Where("type = ?", step.from).
				Update("type", step.to)
			if result.Error != nil {
				return result.Error
			}
			moved[i] = result.RowsAffected
		}
		return tx.Create(&Option{Key: channelTypeRenumberMarker, Value: "1"}).Error
	})
	if err != nil {
		return fmt.Errorf("migrate channel type renumber: %w", err)
	}
	common.SysLog(common.LogText(
		"channel type renumber applied: legacy ApiNebula rows disabled=%d, task-plugin moved=%d, vllm moved=%d, sglang moved=%d",
		disabledLegacy, moved[0], moved[1], moved[2],
	))
	return nil
}
