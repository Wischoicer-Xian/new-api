package model

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func directLogFixture(t *testing.T, separate bool) DirectOperation {
	t.Helper()
	db, op := directOperationFundsFixture(t, 100, 100, false)
	require.NoError(t, db.AutoMigrate(&DirectOperation{}, &Log{}, &Channel{}))
	oldDB, oldLogDB := DB, LOG_DB
	consume, export := common.LogConsumeEnabled, common.DataExportEnabled
	mainType, logType := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		DB, LOG_DB = oldDB, oldLogDB
		common.LogConsumeEnabled, common.DataExportEnabled = consume, export
		common.SetDatabaseTypes(mainType, logType)
	})
	DB, LOG_DB = db, db
	if separate {
		LOG_DB = openASRProjectionTestDB(t, &Log{})
	}
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.LogConsumeEnabled, common.DataExportEnabled = true, false
	op.OperationID = fmt.Sprintf("%064x", 1)
	return op
}

func TestDirectOperationLogOnlyAfterSettlementRecovery(t *testing.T) {
	for _, separate := range []bool{false, true} {
		t.Run(fmt.Sprintf("独立日志库=%t", separate), func(t *testing.T) {
			op := directLogFixture(t, separate)
			var version string
			require.NoError(t, DB.Raw("SELECT sqlite_version()").Scan(&version).Error)
			t.Log("SQLite", version)
			require.NoError(t, CreateDirectOperation(&op, 8, "wallet_only", 0))
			require.NoError(t, MarkDirectOperationSending(&op, 7))
			// 在结算目标提交后强制回滚实际扣款，复现前台仍拿到预扣额的情况。
			require.NoError(t, DB.Exec("CREATE TRIGGER reject_direct_charge BEFORE UPDATE ON tokens BEGIN SELECT RAISE(ABORT, 'fixture rollback'); END").Error)
			require.ErrorContains(t, FinishDirectOperation(&op, 12, true), "fixture rollback")
			c := newMaskTestContext(false, op.RequestID)
			c.Set("direct_billing_request_id", op.RequestID)
			params := RecordConsumeLogParams{ChannelId: 7, TokenId: op.TokenID, ModelName: op.Model, Quota: 8, PromptTokens: 61}
			RecordConsumeLog(c, op.UserID, params)
			require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
			logs, err := GetBillingLogsByRequestID(op.RequestID)
			require.NoError(t, err)
			require.Empty(t, logs)

			require.NoError(t, DB.Exec("DROP TRIGGER reject_direct_charge").Error)
			require.NoError(t, RecoverDirectOperations(t.Context(), 1))
			require.NoError(t, DB.Take(&op, op.ID).Error)
			require.Equal(t, DirectSettled, op.State)
			require.Equal(t, 12, op.Applied)
			require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
			logs, err = GetBillingLogsByRequestID(op.RequestID)
			require.NoError(t, err)
			assert.Empty(t, logs, "最近一分钟留给前台投递")

			// 将虚构原单整体前移，核对补记归属原结清秒，恢复时刻没有第二笔。
			at := op.UpdatedAt - time.Hour.Milliseconds()
			require.NoError(t, DB.Model(&op).UpdateColumns(map[string]any{"created_at": at - 1000, "updated_at": at, "recovery_after": 0}).Error)
			for range 2 {
				require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
				RecordConsumeLog(c, op.UserID, params)
			}
			logs, err = GetBillingLogsByRequestID(op.RequestID)
			require.NoError(t, err)
			require.Len(t, logs, 1)
			assert.Equal(t, 12, logs[0].Quota)
			assert.Equal(t, 7, logs[0].ChannelId)
			assert.Empty(t, logs[0].Content)
			assert.Zero(t, logs[0].PromptTokens)
			assert.Equal(t, at/1000, logs[0].CreatedAt)
			summary, err := GetTokenUsageSummary(op.UserID, op.TokenID, at/1000, at/1000)
			require.NoError(t, err)
			assert.Equal(t, 12, summary.NetConsumedQuota)
			assert.EqualValues(t, 1, summary.RequestCount)
			assert.Zero(t, summary.RefundCount)
			var user User
			require.NoError(t, DB.Select("quota", "used_quota", "request_count").Take(&user, op.UserID).Error)
			assert.Equal(t, 88, user.Quota)
			assert.Equal(t, 12, user.UsedQuota)
			assert.Equal(t, 1, user.RequestCount)
			var token Token
			require.NoError(t, DB.Select("remain_quota", "used_quota").Take(&token, op.TokenID).Error)
			assert.Equal(t, 88, token.RemainQuota)
			assert.Equal(t, 12, token.UsedQuota)
		})
	}
}

func TestDirectOperationLogForegroundPreservesDetailsAndNetQuota(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		charged, applied, want int
		separate               bool
	}{
		{"订阅封顶", 25, 20, 20, false},
		{"原周期退款没有冲抵新周期", 6, 12, 6, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := directLogFixture(t, tc.separate)
			now, err := asrNow(DB)
			require.NoError(t, err)
			op.State, op.LogState, op.Billable, op.UpdatedAt = DirectSettled, "pending", true, now
			op.Charged, op.Applied, op.ChannelID, op.Funding = tc.charged, tc.applied, 5, "subscription"
			require.NoError(t, DB.Create(&op).Error)
			c := newMaskTestContext(true, "fixture-transport")
			c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader("fixture-private-body"))
			c.Request.Header.Set("Authorization", "Bearer fictional-only")
			c.Set("direct_billing_request_id", op.RequestID)
			c.Set(common.UpstreamRequestIdKey, "fixture-upstream")
			c.Set("username", "fixture-user")
			other := NewLogOther()
			other.SetPublic("billing_source", "subscription")
			other.SetAdmin("local_count_tokens", true)
			params := RecordConsumeLogParams{
				TokenId: op.TokenID, ChannelId: 5, ModelName: op.Model, TokenName: "fixture-token",
				PromptTokens: 13, CompletionTokens: 19, UseTimeSeconds: 3, IsStream: true,
				Group: "fixture-group", Quota: 99, Other: other, BillingStage: common.WischoicerStageRequest,
			}
			for range 2 {
				RecordConsumeLog(c, op.UserID, params)
			}
			var logs []Log
			require.NoError(t, LOG_DB.Find(&logs).Error)
			require.Len(t, logs, 1)
			got := logs[0]
			assert.Equal(t, op.RequestID, got.RequestId)
			assert.Equal(t, tc.want, got.Quota)
			assert.Equal(t, now/1000, got.CreatedAt)
			assert.Equal(t, common.MaskedSystemModelAlias, got.ModelName)
			assert.Equal(t, "fixture-user", got.Username)
			assert.Equal(t, params.TokenName, got.TokenName)
			assert.Equal(t, params.Group, got.Group)
			assert.Equal(t, "fixture-upstream", got.UpstreamRequestId)
			assert.Equal(t, 13, got.PromptTokens)
			assert.Equal(t, 19, got.CompletionTokens)
			assert.Equal(t, 3, got.UseTime)
			assert.True(t, got.IsStream)
			assert.Contains(t, got.Other, "local_count_tokens")
			assert.Contains(t, got.Other, "subscription")
			assert.NotContains(t, got.Content+got.Other, "fixture-private-body")
			assert.NotContains(t, got.Content+got.Other, "fictional-only")
			require.NoError(t, DB.Take(&op, op.ID).Error)
			assert.Equal(t, "projected", op.LogState)
			assert.Equal(t, now, op.UpdatedAt)
		})
	}
}

func TestDirectOperationLogRejectsUnsettledRefundedAndDisabled(t *testing.T) {
	op := directLogFixture(t, false)
	op.UpdatedAt, op.Charged, op.Applied = 10000, 4, 4
	require.NoError(t, DB.Create(&op).Error)
	c := newMaskTestContext(false, op.RequestID)
	c.Set("direct_billing_request_id", op.RequestID)
	params := RecordConsumeLogParams{TokenId: op.TokenID, ModelName: op.Model, Quota: 10}
	for _, state := range []string{DirectReserved, DirectSending, DirectSettling, DirectReview, DirectRefunded} {
		require.NoError(t, DB.Model(&op).UpdateColumns(map[string]any{"state": state, "log_state": "pending"}).Error)
		RecordConsumeLog(c, op.UserID, params)
		require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
	}
	require.NoError(t, DB.Model(&op).UpdateColumns(map[string]any{"state": DirectSettled, "log_state": ""}).Error)
	RecordConsumeLog(c, op.UserID, params)
	require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
	require.NoError(t, DB.Model(&op).UpdateColumn("log_state", "pending").Error)
	RecordConsumeLog(c, op.UserID+1, params)
	common.LogConsumeEnabled = false
	RecordConsumeLog(c, op.UserID, params)
	require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
	common.LogConsumeEnabled = true
	require.NoError(t, DB.Model(&op).UpdateColumns(map[string]any{"charged": 0, "applied": 0, "billable": false}).Error)
	RecordConsumeLog(c, op.UserID, params)
	require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
	var count int64
	require.NoError(t, LOG_DB.Model(&Log{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestDirectOperationLogDeliveryFailureRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                string
		separate, lostReply bool
	}{
		{"同库写入回滚可重试", false, false},
		{"同库事务已提交但回执丢失", false, true},
		{"独立库提交确认丢失只查原号", true, true},
		{"独立库结果不明不重发", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := directLogFixture(t, tc.separate)
			op.State, op.LogState, op.UpdatedAt = DirectSettled, "pending", 10000
			op.Charged, op.Applied, op.Billable = 12, 12, true
			require.NoError(t, DB.Create(&op).Error)
			if tc.lostReply {
				main, logs := DB, LOG_DB
				wrapped, lostReply := loseASRTestCommitReply(t, LOG_DB)
				LOG_DB = wrapped
				if !tc.separate {
					DB = wrapped
				}
				require.ErrorIs(t, ProjectDirectOperationLogs(t.Context(), 1), lostReply)
				DB, LOG_DB = main, logs
			} else {
				require.NoError(t, LOG_DB.Exec("CREATE TRIGGER reject_direct_log BEFORE INSERT ON logs BEGIN SELECT RAISE(ABORT, 'fixture log failure'); END").Error)
				require.ErrorContains(t, ProjectDirectOperationLogs(t.Context(), 1), "fixture log failure")
				require.NoError(t, LOG_DB.Exec("DROP TRIGGER reject_direct_log").Error)
			}
			if tc.separate {
				require.NoError(t, DB.Take(&op, op.ID).Error)
				assert.Equal(t, "sending", op.LogState)
				require.NoError(t, DB.Model(&op).UpdateColumn("recovery_after", 0).Error)
			}
			if tc.separate && !tc.lostReply {
				require.ErrorContains(t, ProjectDirectOperationLogs(t.Context(), 1), "review")
				require.NoError(t, DB.Take(&op, op.ID).Error)
				assert.Equal(t, "review", op.LogState)
			} else {
				require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
			}
			require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
			logs, err := GetBillingLogsByRequestID(op.RequestID)
			require.NoError(t, err)
			if tc.separate && !tc.lostReply {
				assert.Empty(t, logs)
			} else {
				require.Len(t, logs, 1)
				assert.Equal(t, 12, logs[0].Quota)
				require.NoError(t, DB.Take(&op, op.ID).Error)
				assert.Equal(t, "projected", op.LogState)
			}
		})
	}
}

func TestDirectOperationLogConflictDoesNotBlockNextOriginal(t *testing.T) {
	op := directLogFixture(t, true)
	op.State, op.LogState, op.UpdatedAt = DirectSettled, "pending", 10000
	op.Charged, op.Applied, op.Billable = 12, 12, true
	require.NoError(t, DB.Create(&op).Error)
	require.NoError(t, LOG_DB.Create(&Log{RequestId: op.RequestID, Type: LogTypeConsume, UserId: op.UserID, TokenId: op.TokenID, Quota: 8}).Error)
	valid := op
	valid.ID, valid.OperationID, valid.RequestID = 0, fmt.Sprintf("%064x", 2), "fixture-second"
	require.NoError(t, DB.Create(&valid).Error)
	require.ErrorContains(t, ProjectDirectOperationLogs(t.Context(), 2), "review")
	require.NoError(t, ProjectDirectOperationLogs(t.Context(), 2))
	require.NoError(t, DB.Take(&op, op.ID).Error)
	assert.Equal(t, "review", op.LogState)
	assert.Equal(t, DirectSettled, op.State)
	var logs []Log
	require.NoError(t, LOG_DB.Order("id").Find(&logs).Error)
	require.Len(t, logs, 2)
	assert.Equal(t, 8, logs[0].Quota)
	assert.Equal(t, 12, logs[1].Quota)
	assert.Equal(t, valid.RequestID, logs[1].RequestId)
}

func TestDirectOperationLogRecoveryDuringForegroundWrite(t *testing.T) {
	op := directLogFixture(t, true)
	op.State, op.LogState, op.UpdatedAt = DirectSettled, "pending", 10000
	op.Charged, op.Applied, op.Billable = 12, 12, true
	require.NoError(t, DB.Create(&op).Error)
	// 前台已提交认领，独立日志库尚未收到插入。此时后台不能抢发或误判为丢单。
	entered, resume := make(chan struct{}), make(chan struct{})
	var writes atomic.Int32
	require.NoError(t, LOG_DB.Callback().Create().Before("gorm:begin_transaction").Register("fixture:pause_direct_log", func(*gorm.DB) {
		if writes.Add(1) == 1 {
			close(entered)
			<-resume
		}
	}))
	c := newMaskTestContext(false, op.RequestID)
	c.Set("direct_billing_request_id", op.RequestID)
	done := make(chan struct{})
	go func() {
		defer close(done)
		RecordConsumeLog(c, op.UserID, RecordConsumeLogParams{TokenId: op.TokenID, ModelName: op.Model, PromptTokens: 17})
	}()
	select {
	case <-entered:
	case <-done:
		require.FailNow(t, "前台未进入独立日志库写入")
	}
	err := ProjectDirectOperationLogs(t.Context(), 1)
	close(resume)
	<-done
	require.NoError(t, err)
	require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
	assert.EqualValues(t, 1, writes.Load())
	require.NoError(t, DB.Take(&op, op.ID).Error)
	assert.Equal(t, "projected", op.LogState)
	logs, err := GetBillingLogsByRequestID(op.RequestID)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, 17, logs[0].PromptTokens)
}

func TestDirectOperationRecoveryLogHidesDriverError(t *testing.T) {
	err := errors.Join(&directRecoveryFailure{id: 831, cause: fmt.Errorf("fixture private text: %w", context.DeadlineExceeded)}, errors.New("untrusted input"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	line := directRecoveryLog("log", err)
	require.Contains(t, line, "operation_id=831")
	require.Contains(t, line, "reason=timeout")
	require.NotContains(t, line, "fixture")
	require.NotContains(t, line, "untrusted")
}

func TestDirectOperationPolicyFeeAuditSurvivesExit(t *testing.T) {
	for _, separate := range []bool{false, true} {
		t.Run(fmt.Sprintf("独立日志库=%t", separate), func(t *testing.T) {
			op := directLogFixture(t, separate)
			require.NoError(t, CreateDirectOperation(&op, 20, "wallet_only", 0))
			require.NoError(t, MarkDirectOperationSending(&op, 7))
			clamp := common.QuotaClamp{Kind: common.QuotaClampOverflow, Op: "QuotaFromDecimal", Original: 1e30, Clamped: common.MaxQuota}
			require.ErrorIs(t, ResolveDirectFailure(&op, "waived", 0, &clamp), ErrDirectOperationInvalid)
			require.NoError(t, ResolveDirectFailure(&op, "policy_fee", common.MaxQuota, &clamp))
			require.ErrorIs(t, ResolveDirectFailure(&op, "policy_fee", common.MaxQuota, nil), ErrDirectOperationInvalid)
			// 模拟前台在资金结清后、写消费记录前退出，随后仅使用主库原单恢复。
			at := op.UpdatedAt - time.Hour.Milliseconds()
			require.NoError(t, DB.Model(&op).UpdateColumns(map[string]any{"created_at": at - 1000, "updated_at": at, "recovery_after": 0}).Error)
			for range 2 {
				require.NoError(t, ProjectDirectOperationLogs(t.Context(), 1))
			}
			var logs []Log
			require.NoError(t, LOG_DB.Where("request_id=?", op.RequestID).Find(&logs).Error)
			require.Len(t, logs, 1)
			require.Equal(t, common.MaxQuota, logs[0].Quota)
			var other struct {
				Fee      bool   `json:"violation_fee"`
				Code     string `json:"violation_fee_code"`
				FeeQuota int    `json:"fee_quota"`
				Admin    struct {
					Saturation *common.QuotaClamp `json:"quota_saturation"`
				} `json:"admin_info"`
			}
			require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
			require.True(t, other.Fee)
			require.Equal(t, string(types.ErrorCodeViolationFeeGrokCSAM), other.Code)
			require.Equal(t, common.MaxQuota, other.FeeQuota)
			require.Equal(t, &clamp, other.Admin.Saturation)
			var final User
			require.NoError(t, DB.First(&final, op.UserID).Error)
			require.Equal(t, 100-common.MaxQuota, final.Quota)
			require.Equal(t, 1, final.RequestCount)
		})
	}
}
