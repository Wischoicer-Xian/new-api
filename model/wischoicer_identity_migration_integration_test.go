//go:build integration

// Compiled ONLY with `go test -tags integration ./model/...`（CI 见
// .github/workflows/integration.yml，database: [mysql, postgres]）。本文件把
// WIS-1086（RFC v4）T10 主体转换的三库门控（new-api AGENTS.md：涉及行锁与
// 两表写入的改动必须在真实 SQLite / MySQL / PostgreSQL 各验证一次）落到真实
// 引擎上：FOR UPDATE 行锁、锁序（身份行 → 用户行）、唯一键兜底与迟到请求时序。
// 失败一律 t.Fatalf（fail-closed），容器不可用不得静默跳过。
package model

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// runManagedIdentityMigrationScenario 是三库共用的端到端场景：个人首次转换、
// 重放幂等、同操作异参拒绝、阶段漂移拒绝（零写入）、PERSONAL→ENTERPRISE 原子
// 推进（剥离 + 两表企业组 + 一次升版）、企业重放确认与迟到个人请求无条件 409。
func runManagedIdentityMigrationScenario(t *testing.T) {
	t.Helper()
	ensureMigrationTables(t)
	const cloud = "1234567890abcdef"
	provisionMigrationFixture(t, cloud, "integration-migrate")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)

	// 首次个人转换：两表置 default、升版、阶段落库。
	result, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-0000000000a1", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err)
	require.True(t, result.IsChanged)
	var afterUser User
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, TransitionPersonalTargetGroup, afterUser.Group)
	version := afterUser.AuthVersion

	// 重放：isChanged=false、不升版。
	replay, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-0000000000a1", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err)
	require.False(t, replay.IsChanged)
	require.Equal(t, version, replay.AuthVersion)

	// 沿用个人操作 ID 换阶段：同操作异参，409 且零写入（RFC v4 兜底行）。
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-0000000000a1", TransitionPhaseEnterprise, ManagedGroup)
	require.ErrorIs(t, err, ErrIdentityConflict)
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, TransitionPersonalTargetGroup, afterUser.Group, "同操作异参零写入")

	// 阶段与实际数据冲突：两表被外部同时改成企业组后，新操作的企业请求 409 且零写入
	//（RFC v4 兜底行；与无阶段记录时的首次剥离不同）。两表恢复后同一操作重放照常推进。
	require.NoError(t, DB.Model(&User{}).Where("id = ?", identity.UserID).Update("group", ManagedGroup).Error)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("cloud_id = ?", cloud).Update("user_group", ManagedGroup).Error)
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-0000000000a2", TransitionPhaseEnterprise, ManagedGroup)
	require.ErrorIs(t, err, ErrIdentityConflict)
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, version, afterUser.AuthVersion, "冲突拒绝零写入")
	require.NotEqual(t, "ent_"+cloud, afterUser.Username, "冲突拒绝不得剥离")
	require.NoError(t, DB.Model(&User{}).Where("id = ?", identity.UserID).
		Update("group", TransitionPersonalTargetGroup).Error)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("cloud_id = ?", cloud).
		Update("user_group", TransitionPersonalTargetGroup).Error)

	// PERSONAL→ENTERPRISE 原子推进：同事务剥离 + 两表企业组 + 恰好一次升版。
	entropyBefore := version
	ent, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-0000000000a2", TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, err)
	require.True(t, ent.EnterpriseDetach)
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, ManagedGroup, afterUser.Group)
	require.Equal(t, "ent_"+cloud, afterUser.Username)
	require.Equal(t, entropyBefore+1, afterUser.AuthVersion, "企业推进恰好升一次版")

	// 企业重放确认：不重复剥离、不重复升版。
	entReplay, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-0000000000a2", TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, err)
	require.False(t, entReplay.IsChanged)
	require.Equal(t, afterUser.AuthVersion, entReplay.AuthVersion)

	// 迟到个人请求（含曾成功旧操作重放）：无条件 409，零写入。
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-0000000000a3", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrStalePersonalTransition)
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-0000000000a1", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrStalePersonalTransition)
	var finalUser User
	require.NoError(t, DB.First(&finalUser, identity.UserID).Error)
	require.Equal(t, afterUser.AuthVersion, finalUser.AuthVersion, "迟到请求零写入")
}

func TestManagedIdentityMigrationMySQL(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	runManagedIdentityMigrationScenario(t)
}

func TestManagedIdentityMigrationPostgreSQL(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	runManagedIdentityMigrationScenario(t)
}

// TestManagedIdentityMigrationLatePersonalRaceOnRowLockDB 是 v4 故障时序的
// 模型层等价：P（个人请求）已取身份行锁、尚未推进时被「user 超时」回滚释放
// 行锁 → E（企业请求）在行锁上等待并在 P 回滚后提交 → P 放行后重放仍须
// 409 STALE_PERSONAL_TRANSITION——即使企业目标组与迁移前分组相同。
// 行锁等待只在真实 MySQL / PostgreSQL 上有意义（SQLite 单写者，见
// wischoicer_identity_test.go 的顺序版）。
func TestManagedIdentityMigrationLatePersonalRaceOnRowLockDB(t *testing.T) {
	setupWischoicerIntegrationDB(t)
	ensureMigrationTables(t)
	const cloud = "23456789abcdef01"
	provisionMigrationFixture(t, cloud, "integration-race")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)
	// 企业目标组与迁移前分组相同：两表已是企业组（历史漂移形态），
	// 企业请求仍要完成首次剥离并落 ENTERPRISE 终态。
	require.NoError(t, DB.Model(&User{}).Where("id = ?", identity.UserID).Update("group", ManagedGroup).Error)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("cloud_id = ?", cloud).Update("user_group", ManagedGroup).Error)

	// P：取身份行锁后停在钩子里（等价停在远端取锁前、user 侧持锁在途），
	// 收到 resume 后注入失败回滚（等价 user 超时释放行锁）。
	identityTable := WischoicerIdentity{}.TableName()
	var armed bool
	pLocked := make(chan struct{})
	resume := make(chan struct{})
	const pauseHook = "test:migration_pause_after_identity_lock"
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register(pauseHook, func(tx *gorm.DB) {
		if !armed || tx.Statement.Table != identityTable {
			return
		}
		armed = false
		close(pLocked)
		<-resume
		tx.AddError(errors.New("test: user-side timeout rolls back the personal request"))
	}))
	t.Cleanup(func() { DB.Callback().Query().Remove(pauseHook) })

	armed = true
	pDone := make(chan error, 1)
	go func() {
		_, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
			"01800000-0000-7000-8000-0000000000b1", TransitionPhasePersonal, TransitionPersonalTargetGroup)
		pDone <- err
	}()
	<-pLocked // P 持身份行锁在途。

	// E：在行锁上等待 P 回滚释放锁，然后完成企业转换。
	entDone := make(chan error, 1)
	go func() {
		_, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
			"01800000-0000-7000-8000-0000000000b2", TransitionPhaseEnterprise, ManagedGroup)
		entDone <- err
	}()
	select {
	case err := <-entDone:
		t.Fatalf("E 未等待 P 的行锁就完成（锁序被破坏）: %v", err)
	case <-time.After(300 * time.Millisecond):
		// E 仍在锁上等待——行锁生效。
	}

	// P 放行：注入失败回滚（等价 user 超时），行锁释放，E 推进。
	close(resume)
	require.Error(t, <-pDone, "P 的 tx 以注入失败回滚（等价 user 超时）")
	require.NoError(t, <-entDone)
	var count int64
	require.NoError(t, DB.Model(&WischoicerIdentityTransition{}).Where("cloud_id = ?", cloud).Count(&count).Error)
	require.Equal(t, int64(1), count, "P 回滚零落行，E 落企业终态")

	var afterUser User
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, ManagedGroup, afterUser.Group)
	require.Equal(t, "ent_"+cloud, afterUser.Username)

	// P 放行重放：无条件 409（即使企业组与迁移前相同），状态不再变化。
	_, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-0000000000b1", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrStalePersonalTransition)
	var finalUser User
	require.NoError(t, DB.First(&finalUser, identity.UserID).Error)
	require.Equal(t, afterUser.AuthVersion, finalUser.AuthVersion)
	require.Equal(t, "ent_"+cloud, finalUser.Username)
}
