package model

import (
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 独立内存库保存虚构托管账户、原令牌和删除时涉及的关联表。
func directDeletionFixture(t *testing.T) DirectOperation {
	t.Helper()
	db, op := directOperationFundsFixture(t, 100, 100, false)
	require.NoError(t, db.AutoMigrate(&DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{}, &ASRStream{}, &ASRSegment{},
		&UserAccessToken{}, &UserSession{}, &AuthFlow{}, &TwoFABackupCode{}, &TwoFA{},
		&PasskeyCredential{}, &ExternalIdentityClaim{}, &UserOAuthBinding{}, &Channel{}, &Log{}))
	require.NoError(t, db.Create(&DirectQuotaAccount{UserID: op.UserID}).Error)
	old, logs := DB, LOG_DB
	mainType, logType := common.MainDatabaseType(), common.LogDatabaseType()
	redis, batch := common.RedisEnabled, common.BatchUpdateEnabled
	t.Cleanup(func() {
		DB, LOG_DB = old, logs
		common.SetDatabaseTypes(mainType, logType)
		common.RedisEnabled, common.BatchUpdateEnabled = redis, batch
	})
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled, common.BatchUpdateEnabled = false, true
	setDeletionLogging(t, true)
	op.OperationID = fmt.Sprintf("%064x", 1)
	return op
}

func setDeletionLogging(t *testing.T, enabled bool) {
	t.Helper()
	consume, export := common.LogConsumeEnabled, common.DataExportEnabled
	t.Cleanup(func() { common.LogConsumeEnabled, common.DataExportEnabled = consume, export })
	common.LogConsumeEnabled, common.DataExportEnabled = enabled, false
}

func requireHardDeleteDeferred(t *testing.T, userID int) {
	t.Helper()
	revoked, err := HardDeleteUserById(userID)
	require.ErrorIs(t, err, ErrDirectDeletionPending)
	assert.Zero(t, revoked)
	require.NoError(t, DB.Unscoped().Select("id").Take(&User{}, userID).Error)
}

func requireDirectAccountProtected(t *testing.T, userID int) {
	t.Helper()
	var before, after User
	require.NoError(t, DB.First(&before, userID).Error)
	for _, remove := range []func(int) (int64, error){DeleteUserById, HardDeleteUserById} {
		count, err := remove(userID)
		require.ErrorIs(t, err, ErrDirectDeletionPending)
		assert.Zero(t, count)
	}
	require.NoError(t, DB.First(&after, userID).Error)
	assert.Equal(t, before.AuthVersion, after.AuthVersion)
	assert.Equal(t, before.Quota, after.Quota)
}

func TestDirectDeletionProtectsOriginalUntilSettlement(t *testing.T) {
	op := directDeletionFixture(t)
	var version string
	require.NoError(t, DB.Raw("SELECT sqlite_version()").Scan(&version).Error)
	t.Log("SQLite", version)
	_, sub := seedDirectOperationSubscription(t, DB, op.UserID, 100, 4, false)
	require.NoError(t, CreateDirectOperation(&op, 20, "subscription_only", 0))
	require.Equal(t, sub.Id, op.SubscriptionID)
	require.NoError(t, DB.Create(&UserAccessToken{UserId: op.UserID, TokenHash: "fixture-access-hash"}).Error)
	check := func(state string) {
		t.Helper()
		var row DirectOperation
		require.NoError(t, DB.Take(&row, op.ID).Error)
		require.Equal(t, state, row.State)
		requireDirectAccountProtected(t, op.UserID)
		_, err := AdminDeleteUserSubscription(sub.Id)
		require.ErrorIs(t, err, ErrDirectDeletionPending)
		var count int64
		require.NoError(t, DB.Model(&UserAccessToken{}).Where("user_id = ?", op.UserID).Count(&count).Error)
		assert.EqualValues(t, 1, count)
	}
	check(DirectReserved)
	// 同账户同套餐的另一份订阅没有被本次操作使用。
	other := sub
	other.Id = 0
	require.NoError(t, DB.Create(&other).Error)
	_, err := AdminDeleteUserSubscription(other.Id)
	require.NoError(t, err)
	require.NoError(t, MarkDirectOperationSending(&op, 0))
	check(DirectSending)
	require.NoError(t, AbortDirectOperation(&op))
	check(DirectReview)

	// 停用用户、撤销开流资格及取消订阅均不能抹掉原预留，也不能禁止原单收尾。
	require.NoError(t, (&User{Id: op.UserID, Status: common.UserStatusDisabled}).Update(false))
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", op.UserID).UpdateColumn("revoked_at", common.GetTimestamp()).Error)
	_, err = AdminInvalidateUserSubscription(sub.Id)
	require.NoError(t, err)
	require.NoError(t, DB.Exec("CREATE TRIGGER reject_original_settlement BEFORE UPDATE ON tokens BEGIN SELECT RAISE(ABORT, 'fixture settlement failure'); END").Error)
	require.ErrorIs(t, FinishDirectOperation(&op, 8, true), ErrDirectOperationInvalid)
	admin, decision := directReviewFixture(t, op)
	decision.Actual = 8
	require.ErrorContains(t, ResolveReviewedDirectOperation(t.Context(), admin, decision), "fixture settlement failure")
	check(DirectSettling)
	require.NoError(t, DB.Take(&sub, sub.Id).Error)
	assert.Equal(t, "cancelled", sub.Status)
	assert.EqualValues(t, 24, sub.AmountUsed)
	require.NoError(t, DB.Exec("DROP TRIGGER reject_original_settlement").Error)
	require.NoError(t, RecoverDirectOperations(t.Context(), 1))
	require.NoError(t, DB.Take(&op, op.ID).Error)
	assert.Equal(t, DirectSettled, op.State)
	assert.Equal(t, 8, op.NetCharge())
	require.NoError(t, DB.Take(&sub, sub.Id).Error)
	assert.EqualValues(t, 12, sub.AmountUsed)
	_, err = AdminDeleteUserSubscription(sub.Id)
	require.NoError(t, err)
	// 原订阅已可删除。中断后的补记还需读取原令牌，不能连账户一起彻底删除。
	require.Equal(t, "pending", op.LogState)
	requireHardDeleteDeferred(t, op.UserID)
	require.NoError(t, DB.Model(&op).UpdateColumns(map[string]any{
		"created_at": op.CreatedAt - 120000, "updated_at": op.UpdatedAt - 120000, "recovery_after": 0,
	}).Error)
	require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
	logs, err := GetBillingLogsByRequestID(op.RequestID)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, 8, logs[0].Quota)
	count, err := HardDeleteUserById(op.UserID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
}

func TestDirectDeletionPreservesNaturalSubscriptionRollover(t *testing.T) {
	op := directDeletionFixture(t)
	plan, sub := seedDirectOperationSubscription(t, DB, op.UserID, 100, 0, false)
	now := common.GetTimestamp()
	plan.QuotaResetPeriod, plan.QuotaResetCustomSeconds = SubscriptionResetCustom, 3600
	require.NoError(t, DB.Save(&plan).Error)
	sub.LastResetTime, sub.NextResetTime = now-1800, now+1800
	require.NoError(t, DB.Save(&sub).Error)
	require.NoError(t, CreateDirectOperation(&op, 20, "subscription_only", 0))
	require.NoError(t, MarkDirectOperationSending(&op, 0))
	// 用固定的下一期时间运行自然切期逻辑，无需改机器时钟。
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		if err := lockForUpdate(tx).Take(&sub, sub.Id).Error; err != nil {
			return err
		}
		return maybeResetUserSubscriptionWithPlanTx(tx, &sub, &plan, now+1800)
	}))
	require.Equal(t, now+1800, sub.LastResetTime)
	require.Zero(t, sub.AmountUsed)
	require.NoError(t, DB.Model(&sub).UpdateColumn("amount_used", 7).Error)
	_, err := AdminDeleteUserSubscription(sub.Id)
	require.ErrorIs(t, err, ErrDirectDeletionPending)
	require.NoError(t, FinishDirectOperation(&op, 8, true))
	require.NoError(t, DB.Take(&sub, sub.Id).Error)
	assert.EqualValues(t, 7, sub.AmountUsed)
	_, err = AdminDeleteUserSubscription(sub.Id)
	require.NoError(t, err)
}

func TestDirectDeletionAllowsRefundedAndRejectedOriginals(t *testing.T) {
	op := directDeletionFixture(t)
	userID := op.UserID
	denied := op
	denied.OperationID, denied.RequestID = fmt.Sprintf("%064x", 2), "fixture-denied"
	require.ErrorIs(t, CreateDirectOperation(&denied, 101, "wallet_only", 0), ErrDirectOperationFunds)
	var receipt DirectOperation
	require.NoError(t, DB.Where("request_id = ?", denied.RequestID).Take(&receipt).Error)
	assert.Equal(t, DirectRejected, receipt.State)
	// 高余额免预扣仍有未结操作，不能依预占金额为零放行账户删除。
	require.NoError(t, CreateDirectOperation(&op, 10, "wallet_only", 1))
	require.Zero(t, op.Reserved)
	requireDirectAccountProtected(t, userID)
	// 自助删除仍先校验会话。原单拒绝删除时不会使有效会话失效。
	identity := AuthSessionIdentity{UserID: userID, SessionID: "fixture-session", UserAuthVersion: 1, SessionVersion: 1}
	require.NoError(t, DB.Create(&UserSession{
		SID: identity.SessionID, UserID: userID, UserAuthVersion: 1, Version: 1,
		Status: UserSessionStatusActive, ExpiresAt: common.GetTimestamp() + 3600,
	}).Error)
	stale := identity
	stale.SessionVersion++
	_, err := DeleteUserForSession(stale)
	require.ErrorIs(t, err, ErrUserSessionInactive)
	_, err = DeleteUserForSession(identity)
	require.ErrorIs(t, err, ErrDirectDeletionPending)
	_, sub := seedDirectOperationSubscription(t, DB, userID, 100, 0, false)
	_, err = AdminDeleteUserSubscription(sub.Id)
	require.NoError(t, err)
	require.NoError(t, AbortDirectOperation(&op))
	require.Equal(t, DirectRefunded, op.State)
	_, err = DeleteUserForSession(identity)
	require.NoError(t, err)
	_, err = HardDeleteUserById(userID)
	require.NoError(t, err)
}

func TestDirectDeletionUnrelatedUsersKeepExistingRules(t *testing.T) {
	op := directDeletionFixture(t)
	require.NoError(t, CreateDirectOperation(&op, 10, "wallet_only", 0))
	for _, managed := range []bool{false, true} {
		other := createReserveTestUser(t, 50)
		if managed {
			require.NoError(t, DB.Create(&WischoicerIdentity{
				UserID: other.Id, TokenID: 8001, CloudID: "p:ws:0000000000000081", QuotaWriteMode: QuotaWriteInherit,
			}).Error)
		}
		_, otherSub := seedDirectOperationSubscription(t, DB, other.Id, 100, 0, false)
		_, err := AdminDeleteUserSubscription(otherSub.Id)
		require.NoError(t, err)
		_, err = DeleteUserById(other.Id)
		require.NoError(t, err)
		_, err = HardDeleteUserById(other.Id)
		require.NoError(t, err)
	}
	requireDirectAccountProtected(t, op.UserID)
}

func TestDirectDeletionProtectsASROnlyWhileFundsOutstanding(t *testing.T) {
	cfg, in := asrFixture(t, 2200, 5000)
	ctx := t.Context()
	_, sub := seedDirectOperationSubscription(t, DB, cfg.OwnerID, 440, 0, true)
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	g, err := asrActivateFixture(ctx, st)
	require.NoError(t, err)
	requireDirectAccountProtected(t, cfg.OwnerID)
	_, err = AdminDeleteUserSubscription(sub.Id)
	require.ErrorIs(t, err, ErrDirectDeletionPending)
	other := sub
	other.Id = 0
	require.NoError(t, DB.Create(&other).Error)
	_, err = AdminDeleteUserSubscription(other.Id)
	require.NoError(t, err)

	// 实发进度不能替代终值。原订阅仍可能收到退款，关单后才能删除。
	_, err = st.Grant(ctx, g.GrantSeq, map[string]int64{"host": 16000, "guest": 16000})
	require.NoError(t, err)
	sent := map[string]int64{"host": 32000, "guest": 32000}
	require.NoError(t, st.Checkpoint(ctx, sent))
	_, err = AdminDeleteUserSubscription(sub.Id)
	require.ErrorIs(t, err, ErrDirectDeletionPending)
	requireDirectAccountProtected(t, cfg.OwnerID)
	require.NoError(t, st.Close(ctx, sent, "STOPPED"))
	_, err = AdminDeleteUserSubscription(sub.Id)
	require.NoError(t, err)
	assert.Equal(t, 2200, getUserQuotaFromDB(t, cfg.OwnerID))
	_, err = DeleteUserById(cfg.OwnerID)
	require.NoError(t, err)
}

func TestDirectDeletionASRRefundAfterSystemTokenSoftDelete(t *testing.T) {
	cfg, in := asrFixture(t, 1100, 2000)
	setDeletionLogging(t, true)
	ctx := t.Context()
	store := NewASRStore(cfg)
	require.NoError(t, store.Begin(ctx))
	_, err := store.Open(ctx, in)
	require.NoError(t, err)
	grant, err := asrActivateFixture(ctx, store)
	require.NoError(t, err)
	require.NoError(t, DeleteTokenById(cfg.TokenID, cfg.OwnerID))
	_, err = store.Grant(ctx, grant.GrantSeq, nil)
	require.ErrorIs(t, err, ErrASRRevoked)
	requireDirectAccountProtected(t, cfg.OwnerID)
	require.NoError(t, store.Close(ctx, nil, "STOPPED"))
	assert.Equal(t, 1100, getUserQuotaFromDB(t, cfg.OwnerID))
	var token Token
	require.NoError(t, DB.Unscoped().Select("deleted_at", "remain_quota", "used_quota").Take(&token, cfg.TokenID).Error)
	assert.True(t, token.DeletedAt.Valid)
	assert.Equal(t, 2000, token.RemainQuota)
	assert.Zero(t, token.UsedQuota)
	// 零帧没有消费日志，但投递器仍须读取原账户才能将分路标记为跳过。
	requireHardDeleteDeferred(t, cfg.OwnerID)
	require.NoError(t, ProjectASRLogs(ctx, 10))
	var skipped int64
	require.NoError(t, DB.Model(&ASRStream{}).Where("projection_state = ?", "skipped").Count(&skipped).Error)
	assert.EqualValues(t, 2, skipped)
	_, err = HardDeleteUserById(cfg.OwnerID)
	require.NoError(t, err)
}

func TestDirectDeletionASRSealWaitsForCloseAndPublication(t *testing.T) {
	cfg, in := asrFixture(t, 1100, 2000)
	setDeletionLogging(t, true)
	ctx := t.Context()
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	requireHardDeleteDeferred(t, cfg.OwnerID)
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	requireHardDeleteDeferred(t, cfg.OwnerID)
	_, err = asrActivateFixture(ctx, st)
	require.NoError(t, err)
	sent := map[string]int64{"host": 1600, "guest": 1600}
	require.NoError(t, st.Seal(ctx, sent, "STOPPED"))
	before, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.Equal(t, "draining", before.State)
	require.False(t, before.Final)
	require.Len(t, before.Streams, 2)
	for _, line := range before.Streams {
		assert.EqualValues(t, 550, line.Pending)
		assert.Zero(t, line.Charged+line.Released)
	}
	requireHardDeleteDeferred(t, cfg.OwnerID)
	// 禁用不影响已封口的组完成关单。
	require.NoError(t, (&User{Id: cfg.OwnerID, Status: common.UserStatusDisabled}).Update(false))
	require.NoError(t, st.Close(ctx, sent, "STOPPED"))
	after, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.True(t, after.Final)
	require.Len(t, after.Streams, len(before.Streams))
	for i, line := range after.Streams {
		assert.Equal(t, before.Streams[i].RequestID, line.RequestID)
		assert.Equal(t, before.Streams[i].ConfirmedSamples, line.ConfirmedSamples)
		assert.Zero(t, line.Pending)
		assert.EqualValues(t, 110, line.Charged)
		assert.EqualValues(t, 440, line.Released)
	}
	requireHardDeleteDeferred(t, cfg.OwnerID)
	require.NoError(t, ProjectASRLogs(ctx, 1))
	requireHardDeleteDeferred(t, cfg.OwnerID)
	require.NoError(t, ProjectASRLogs(ctx, 10))
	assert.Equal(t, 880, getUserQuotaFromDB(t, cfg.OwnerID))
	for _, line := range after.Streams {
		logs, err := GetBillingLogsByRequestID(line.RequestID)
		require.NoError(t, err)
		require.Len(t, logs, 1)
		assert.EqualValues(t, line.Charged, logs[0].Quota)
	}
	_, err = HardDeleteUserById(cfg.OwnerID)
	require.NoError(t, err)
}

func TestDirectDeletionASRAbandonedHandshakeReapedBeforeHardDelete(t *testing.T) {
	cfg, _ := asrFixture(t, 1100, 2000)
	ctx := t.Context()
	require.NoError(t, NewASRStore(cfg).Begin(ctx))
	// 升级前退出，没有分路和金额。租期到了仍要用原账户收回握手占位。
	require.NoError(t, DB.Model(&ASRGroup{}).Where("group_request_id = ?", cfg.GroupRequestID).UpdateColumn("lease_until", 1).Error)
	requireHardDeleteDeferred(t, cfg.OwnerID)
	require.NoError(t, ReapASR(ctx, 10))
	receipt, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	require.Empty(t, receipt.Streams)
	_, err = HardDeleteUserById(cfg.OwnerID)
	require.NoError(t, err)

	// 原映射仍在，迟到的握手也不能在硬删后创建孤立组。
	cfg.GroupRequestID = "fixture-late-handshake"
	require.Error(t, NewASRStore(cfg).Begin(ctx))
	var count int64
	require.NoError(t, DB.Model(&ASRGroup{}).Where("group_request_id = ?", cfg.GroupRequestID).Count(&count).Error)
	assert.Zero(t, count)
}

func TestDirectDeletionDisabledLoggingDoesNotStrandTerminalRows(t *testing.T) {
	cfg, in := asrFixture(t, 1100, 2000)
	setDeletionLogging(t, false)
	ctx := t.Context()
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	_, err = asrActivateFixture(ctx, st)
	require.NoError(t, err)
	sent := map[string]int64{"host": 1600, "guest": 0}
	require.NoError(t, st.Seal(ctx, sent, "STOPPED"))
	requireHardDeleteDeferred(t, cfg.OwnerID)
	require.NoError(t, st.Close(ctx, sent, "STOPPED"))
	// 模拟删除事务最后一步失败，未发送标记也应随之回滚。
	require.NoError(t, DB.Exec("CREATE TRIGGER reject_asr_delete BEFORE DELETE ON users BEGIN SELECT RAISE(ABORT, 'fixture rollback'); END").Error)
	t.Cleanup(func() { require.NoError(t, DB.Exec("DROP TRIGGER IF EXISTS reject_asr_delete").Error) })
	_, err = HardDeleteUserById(cfg.OwnerID)
	require.ErrorContains(t, err, "fixture rollback")
	require.NoError(t, DB.Exec("DROP TRIGGER reject_asr_delete").Error)
	var count int64
	require.NoError(t, DB.Model(&ASRStream{}).Where("projection_state = ?", "pending").Count(&count).Error)
	assert.EqualValues(t, 2, count)
	_, err = HardDeleteUserById(cfg.OwnerID)
	require.NoError(t, err)
	common.LogConsumeEnabled = true
	require.NoError(t, ProjectASRLogs(ctx, 10))
	require.NoError(t, LOG_DB.Model(&Log{}).Where("user_id = ? AND type = ?", cfg.OwnerID, LogTypeConsume).Count(&count).Error)
	assert.Zero(t, count)
}

func TestDirectDeletionNoLogRequiredForDisabledOrdinarySettlement(t *testing.T) {
	op := directDeletionFixture(t)
	common.LogConsumeEnabled = false
	require.NoError(t, CreateDirectOperation(&op, 20, "wallet_only", 0))
	require.NoError(t, MarkDirectOperationSending(&op, 0))
	require.NoError(t, FinishDirectOperation(&op, 8, true))
	require.Empty(t, op.LogState)
	_, err := HardDeleteUserById(op.UserID)
	require.NoError(t, err)
}

func TestDirectDeletionASRSendingStillNeedsOwnerAfterSoftDelete(t *testing.T) {
	cfg, in := asrFixture(t, 1100, 2000)
	setDeletionLogging(t, true)
	ctx := t.Context()
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	_, err = asrActivateFixture(ctx, st)
	require.NoError(t, err)
	require.NoError(t, st.Close(ctx, map[string]int64{"host": 1600, "guest": 1600}, "STOPPED"))
	original := LOG_DB
	t.Cleanup(func() { LOG_DB = original })
	logDB := openASRProjectionTestDB(t, &Log{})
	wrapped, lost := loseASRTestCommitReply(t, logDB)
	LOG_DB = wrapped
	require.ErrorIs(t, ProjectASRLogs(ctx, 1), lost)
	LOG_DB = logDB
	common.LogConsumeEnabled = false
	_, err = DeleteUserById(cfg.OwnerID)
	require.NoError(t, err)
	requireHardDeleteDeferred(t, cfg.OwnerID)
	common.LogConsumeEnabled = true
	require.NoError(t, DB.Model(&ASRStream{}).Where("projection_state = ?", "sending").UpdateColumn("next_retry_at", 0).Error)
	require.NoError(t, ProjectASRLogs(ctx, 10))
	var count int64
	require.NoError(t, logDB.Model(&Log{}).Count(&count).Error)
	assert.EqualValues(t, 2, count)
	_, err = HardDeleteUserById(cfg.OwnerID)
	require.NoError(t, err)
}

func TestDirectDeletionRequiresVerifiableLedger(t *testing.T) {
	op := directDeletionFixture(t)
	_, sub := seedDirectOperationSubscription(t, DB, op.UserID, 100, 0, false)
	require.NoError(t, DB.Migrator().DropTable(&DirectOperation{}))
	_, err := DeleteUserById(op.UserID)
	require.ErrorIs(t, err, ErrDirectOperationInvalid)
	_, err = HardDeleteUserById(op.UserID)
	require.ErrorIs(t, err, ErrDirectOperationInvalid)
	_, err = AdminDeleteUserSubscription(sub.Id)
	require.ErrorIs(t, err, ErrDirectOperationInvalid)
	require.NoError(t, DB.Take(&sub, sub.Id).Error)
	require.NoError(t, DB.Take(&User{}, op.UserID).Error)
	other := createReserveTestUser(t, 100)
	_, err = DeleteUserById(other.Id)
	require.NoError(t, err)
}

func TestDirectDeletionCannotCommitFromStaleSubscriptionSnapshot(t *testing.T) {
	// SQLite 不支持行锁。用两个连接在删除读完后提交预占，旧快照不得再删除原订阅。
	useFileSQLiteDB(t, "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)",
		&User{}, &Token{}, &WischoicerIdentity{}, &DirectQuotaAccount{}, &DirectOperation{},
		&ASRGroup{}, &ASRStream{}, &ASRSegment{}, &SubscriptionPlan{}, &UserSubscription{})
	user := createReserveTestUser(t, 100)
	token := Token{UserId: user.Id, Hidden: true, ExpiredTime: -1, Status: common.TokenStatusEnabled, RemainQuota: 100}
	require.NoError(t, DB.Create(&token).Error)
	require.NoError(t, DB.Create(&WischoicerIdentity{CloudID: "p:lcqa:0000000000000082", UserID: user.Id,
		TokenID: token.Id, QuotaWriteMode: QuotaWriteDirect}).Error)
	_, sub := seedDirectOperationSubscription(t, DB, user.Id, 100, 0, false)
	op := DirectOperation{UserID: user.Id, TokenID: token.Id, OperationID: fmt.Sprintf("%064x", 3),
		RequestID: "fixture-competing-reserve", Model: "fixture-model"}
	var reserved bool
	require.NoError(t, DB.Callback().Delete().Before("gorm:delete").Register("fixture:reserve_before_delete", func(tx *gorm.DB) {
		if !reserved {
			if err := CreateDirectOperation(&op, 20, "subscription_only", 0); err != nil {
				tx.AddError(err)
				return
			}
			reserved = true
		}
	}))
	_, err := AdminDeleteUserSubscription(sub.Id)
	require.True(t, reserved, "另一连接应成功提交预占，删除错误为 %v", err)
	require.Error(t, err)
	require.NoError(t, DB.Take(&sub, sub.Id).Error)
	assert.EqualValues(t, 20, sub.AmountUsed)
	_, err = AdminDeleteUserSubscription(sub.Id)
	require.ErrorIs(t, err, ErrDirectDeletionPending)
	require.NoError(t, AbortDirectOperation(&op))
	_, err = AdminDeleteUserSubscription(sub.Id)
	require.NoError(t, err)
}

func TestDirectDeletionRollsBackGroupAndAuthenticationOnFailure(t *testing.T) {
	op := directDeletionFixture(t)
	_, sub := seedDirectOperationSubscription(t, DB, op.UserID, 100, 0, false)
	require.NoError(t, DB.Model(&sub).UpdateColumn("downgrade_group", "fixture-lower").Error)
	require.NoError(t, DB.Exec("CREATE TRIGGER reject_original_subscription BEFORE DELETE ON user_subscriptions BEGIN SELECT RAISE(ABORT, 'fixture subscription failure'); END").Error)
	var before, after User
	require.NoError(t, DB.Take(&before, op.UserID).Error)
	_, err := AdminDeleteUserSubscription(sub.Id)
	require.ErrorContains(t, err, "fixture subscription failure")
	require.NoError(t, DB.Take(&sub, sub.Id).Error)
	require.NoError(t, DB.Take(&after, op.UserID).Error)
	assert.Equal(t, before.Group, after.Group)

	require.NoError(t, DB.Create(&UserAccessToken{UserId: op.UserID, TokenHash: "fixture-rollback-hash"}).Error)
	require.NoError(t, DB.Exec("CREATE TRIGGER reject_original_account BEFORE DELETE ON users BEGIN SELECT RAISE(ABORT, 'fixture account failure'); END").Error)
	revoked, err := HardDeleteUserById(op.UserID)
	require.ErrorContains(t, err, "fixture account failure")
	assert.Zero(t, revoked)
	require.NoError(t, DB.Take(&after, op.UserID).Error)
	assert.Equal(t, before.AuthVersion, after.AuthVersion)
	var count int64
	require.NoError(t, DB.Model(&UserAccessToken{}).Where("user_id = ?", op.UserID).Count(&count).Error)
	assert.EqualValues(t, 1, count)
	require.NoError(t, DB.Model(&Token{}).Where("user_id = ?", op.UserID).Count(&count).Error)
	assert.EqualValues(t, 2, count)
}
