package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"encoding/json"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 终态结算台账、失败重试边界与兜底扫描（WIS #83 / #88 N2）。
// 这里只断言可观察的结果：钱包、子 Key、在途预占、任务行、日志与台账状态。

func resetTaskTerminalSettlement(t *testing.T) {
	t.Helper()
	truncate(t)
	require.NoError(t, model.DB.AutoMigrate(&model.TokenQuotaHold{}))
	t.Cleanup(func() { model.DB.Exec("DELETE FROM token_quota_holds") })
	taskTerminalReviewDigest.count, taskTerminalReviewDigest.at = 0, 0
	unreadableSettlementAlerted.Range(func(key, _ any) bool {
		unreadableSettlementAlerted.Delete(key)
		return true
	})
}

// settleAccount seeds a user, a channel and, for a strict sub-key, its token.
// id seeds every primary key so that fixtures of different cases never share a row.
type settleAccount struct {
	userID, tokenID, channelID, wallet int
}

func newSettleAccount(t *testing.T, id, wallet int, strict bool) settleAccount {
	t.Helper()
	acct := settleAccount{userID: id, tokenID: id, channelID: id, wallet: wallet}
	// 邀请码显式给值：同一用例里连着建两个用户时，随机邀请码可能相撞。
	require.NoError(t, model.DB.Create(&model.User{
		Id: acct.userID, Username: fmt.Sprintf("settle-user-%d", id), AffCode: fmt.Sprintf("stl%d", id),
		Quota: wallet, Status: common.UserStatusEnabled,
	}).Error)
	seedChannel(t, acct.channelID)
	if strict {
		require.NoError(t, model.DB.Create(&model.Token{
			Id: acct.tokenID, UserId: acct.userID, Key: fmt.Sprintf("settle-key-%d", id),
			Name: "settle-token", Status: common.TokenStatusEnabled, RemainQuota: 20_000, StrictQuotaCap: true,
		}).Error)
	}
	return acct
}

// task builds a persisted task in the given status. The reserved quota is
// already charged: the wallet was debited when the task was submitted.
func (acct settleAccount) task(t *testing.T, name string, status model.TaskStatus, quota int, tracked, strict bool) *model.Task {
	t.Helper()
	task := makeTask(acct.userID, acct.channelID, quota, 0, BillingSourceWallet, 0)
	task.TaskID, task.PrivateData.PublicTaskID = name, name
	task.PrivateData.SubmitRequestId = "req-" + name
	task.Status, task.Progress = status, "100%"
	task.FailReason = "upstream failed"
	now := common.GetTimestamp()
	task.SubmitTime, task.CreatedAt, task.UpdatedAt = now, now, now
	if status == model.TaskStatusSuccess || status == model.TaskStatusFailure {
		task.FinishTime = now
	}
	if strict {
		task.PrivateData.StrictQuotaCap = true
		task.PrivateData.TokenId = acct.tokenID
	}
	if tracked {
		task.PrivateData.SettlementVersion = model.TaskSettlementVersion
	}
	require.NoError(t, model.DB.Create(task).Error)
	return task
}

// hold opens the task's strict sub-key hold. The sub-key balance already
// excludes the reserved quota.
func (acct settleAccount) hold(t *testing.T, task *model.Task, reservedAt int64) {
	t.Helper()
	require.NoError(t, model.DB.Create(&model.TokenQuotaHold{
		HoldID: task.TaskID, UserId: acct.userID, TokenId: acct.tokenID, Quota: task.Quota,
		Source: model.TokenQuotaHoldSourceTask, Status: model.TokenQuotaHoldStatusActive,
		ReservedAt: reservedAt, RequestId: task.PrivateData.SubmitRequestId,
	}).Error)
}

// recordSubmitLogForSettleTest writes the consume log a submission leaves behind.
func recordSubmitLogForSettleTest(t *testing.T, task *model.Task) {
	t.Helper()
	other := model.NewLogOther()
	other.SetPublic("is_task", true)
	other.SetPublic("task_id", task.TaskID)
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		UserId: task.UserId, CreatedAt: task.SubmitTime, Type: model.LogTypeConsume,
		ModelName: "test-model", Quota: task.Quota, TokenId: task.PrivateData.TokenId,
		RequestId: task.PrivateData.SubmitRequestId, Other: other.JSONString(),
	}).Error)
}

// legacyTaskBillingLog writes a task usage log the way an older build (or a
// direct insert) did: the request id is empty and no billing_stage is stamped;
// other.task_id still names the task. Builds after 2026-06-22 stamp a random
// request id instead — see RecordTaskBillingLog in the F10 random id case.
func legacyTaskBillingLog(t *testing.T, userID, logType, quota int, taskID string, extra map[string]any) *model.Log {
	t.Helper()
	other := model.NewLogOther()
	other.SetPublic("is_task", true)
	other.SetPublic("task_id", taskID)
	other.MergePublic(extra)
	lg := &model.Log{UserId: userID, CreatedAt: common.GetTimestamp(), Type: logType, ModelName: "test-model",
		Quota: quota, Other: other.JSONString()}
	require.NoError(t, model.LOG_DB.Create(lg).Error)
	return lg
}

func terminalLedgerOf(t *testing.T, task *model.Task) *model.TaskBillingLedger {
	t.Helper()
	ledger, err := model.GetTaskTerminalLedger(task.ID)
	require.NoError(t, err)
	require.NotNil(t, ledger, "the task must have a terminal ledger row")
	return ledger
}

func receiptEntryIDs(receipt *TaskReceipt) []string {
	ids := make([]string, 0, len(receipt.Entries))
	for _, entry := range receipt.Entries {
		ids = append(ids, entry.EntryID)
	}
	return ids
}

func taskReceiptOf(t *testing.T, task *model.Task) *TaskReceipt {
	t.Helper()
	receipt, code, err := BuildTaskReceipt(task, "")
	require.NoError(t, err)
	require.Empty(t, code)
	return receipt
}

func taskBillingLogs(t *testing.T, task *model.Task) []*model.Log {
	t.Helper()
	logs, err := model.GetTaskBillingLogs(task)
	require.NoError(t, err)
	return logs
}

// injectTableWriteFailure fails every create, or every update, of one table.
// When setKeys is given only updates that set exactly those columns fail, so a
// whole-row write of the same table still succeeds.
type writeFailure struct {
	enabled, hits int32
}

// writeFailureSeq keeps every injected callback name unique inside a test.
var writeFailureSeq int32

func (f *writeFailure) disable() { atomic.StoreInt32(&f.enabled, 0) }

func injectTableWriteFailure(t *testing.T, kind, table string, setKeys ...string) *writeFailure {
	t.Helper()
	failure := &writeFailure{enabled: 1}
	callback := fmt.Sprintf("test:task_terminal_write_failure_%d", atomic.AddInt32(&writeFailureSeq, 1))
	matcher := func(tx *gorm.DB) bool {
		if tx.Statement.Schema == nil || tx.Statement.Schema.Table != table {
			return false
		}
		if len(setKeys) == 0 {
			return true
		}
		updates, ok := tx.Statement.Dest.(map[string]any)
		if !ok || len(updates) != len(setKeys) {
			return false
		}
		for _, key := range setKeys {
			if _, present := updates[key]; !present {
				return false
			}
		}
		return true
	}
	if kind == "create" {
		require.NoError(t, model.DB.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
			if atomic.LoadInt32(&failure.enabled) == 1 && matcher(tx) {
				atomic.AddInt32(&failure.hits, 1)
				_ = tx.AddError(errors.New("injected " + table + " create failure"))
			}
		}))
		t.Cleanup(func() { _ = model.DB.Callback().Create().Remove(callback) })
		return failure
	}
	require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if atomic.LoadInt32(&failure.enabled) == 1 && matcher(tx) {
			atomic.AddInt32(&failure.hits, 1)
			_ = tx.AddError(errors.New("injected " + table + " update failure"))
		}
	}))
	t.Cleanup(func() { _ = model.DB.Callback().Update().Remove(callback) })
	return failure
}

// captureSysErrors collects what common.SysError writes during the test.
func captureSysErrors(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &buf
	t.Cleanup(func() { gin.DefaultErrorWriter = previous })
	return &buf
}

// ageLedger rewrites the row's timestamps to place it in the past. nextRunAt,
// when above zero, also makes a deferred retry due.
func ageLedger(t *testing.T, ledgerID int64, createdAt, updatedAt int64, nextRunAt ...int64) {
	t.Helper()
	changes := map[string]any{"created_at": createdAt, "updated_at": updatedAt}
	for _, at := range nextRunAt {
		changes["next_run_at"] = at
	}
	require.NoError(t, model.DB.Model(&model.TaskBillingLedger{}).Where("id = ?", ledgerID).Updates(changes).Error)
}

// settlePollAdaptor answers every poll with one status, in the new-api response format.
type settlePollAdaptor struct{ status model.TaskStatus }

func (a *settlePollAdaptor) Init(*relaycommon.RelayInfo) {}
func (a *settlePollAdaptor) FetchTask(_ string, _ string, task *model.Task, _ string) (*http.Response, error) {
	body, err := common.Marshal(taskdto.TaskResponse[model.Task]{
		Code: taskdto.TaskSuccessCode,
		Data: model.Task{TaskID: task.GetUpstreamTaskID(), Status: a.status, Progress: "100%"},
	})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body))}, nil
}
func (a *settlePollAdaptor) ParseTaskResult(*model.Task, *http.Response, []byte) (*relaycommon.TaskInfo, error) {
	return &relaycommon.TaskInfo{Status: string(a.status)}, nil
}
func (a *settlePollAdaptor) AdjustBillingOnComplete(*model.Task, *relaycommon.TaskInfo) int { return 0 }

func withPollAdaptor(t *testing.T, adaptor TaskPollingAdaptor) {
	t.Helper()
	previous := GetTaskAdaptorFunc
	GetTaskAdaptorFunc = func(constant.TaskPlatform) TaskPollingAdaptor { return adaptor }
	t.Cleanup(func() { GetTaskAdaptorFunc = previous })
}

// pollingChannel turns the account's channel into a pollable one.
func (acct settleAccount) pollingChannel(t *testing.T) {
	t.Helper()
	var channel model.Channel
	require.NoError(t, model.DB.First(&channel, acct.channelID).Error)
	channel.Type, channel.Name, channel.Key = constant.ChannelTypeKling, "settle-polling-channel", "sk-settle"
	channel.SetOtherSettings(dto.ChannelOtherSettings{DisableTaskPollingSleep: true})
	require.NoError(t, model.DB.Save(&channel).Error)
}

func tieredSnapshotOf(expression string, facts map[string]any) *billingexpr.BillingSnapshot {
	return &billingexpr.BillingSnapshot{
		ExprString: expression, ExprHash: billingexpr.ExprHashString(expression),
		GroupRatio: 1, QuotaPerUnit: 1, ExprVersion: 1, TaskUsageBilling: true,
		UsageFacts: facts, EstimatedTier: "base",
	}
}

const settleTieredExpression = `tier("base", u("seconds") + u("clips") * 10)`

// settleOutcome is what a terminal settlement leaves behind.
type settleOutcome struct {
	wallet, tokenRemain, taskQuota int
	holdStatus, holdReleasedBy     string
	logs                           []string
}

// quotaValue reads an optional receipt amount; a missing amount fails the test.
func quotaValue(quota *int) int {
	if quota == nil {
		return -1
	}
	return *quota
}

func readSettleOutcome(t *testing.T, acct settleAccount, task *model.Task, strict bool) settleOutcome {
	t.Helper()
	out := settleOutcome{
		wallet: getUserQuota(t, acct.userID), taskQuota: getTaskQuota(t, task.ID),
		holdStatus: "", holdReleasedBy: "", logs: []string{},
	}
	if strict {
		out.tokenRemain = getTokenRemainQuota(t, acct.tokenID)
		var hold *model.TokenQuotaHold
		hold, err := model.FindTokenQuotaHold(task.TaskID)
		require.NoError(t, err)
		if hold != nil {
			out.holdStatus, out.holdReleasedBy = hold.Status, hold.ReleasedBy
		}
	}
	for _, lg := range taskBillingLogs(t, task) {
		out.logs = append(out.logs, fmt.Sprintf("%d:%d", lg.Type, lg.Quota))
	}
	return out
}

// C11–C16：带跟踪标记的终态结算与原路径在每一个分支上留下同样的资金结果。
// 两条路径的分支判定必须一致；这里把同一组输入分别送进原路径和台账路径再逐项比较。
func TestTrackedTerminalSettlement_MatchesUntrackedOutcome(t *testing.T) {
	previousRatios := ratio_setting.ModelRatio2JSONString()
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"test-model":1}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios)) })

	cases := []struct {
		name       string
		status     model.TaskStatus
		strict     bool
		perCall    bool
		tiered     *billingexpr.BillingSnapshot
		adjust     int
		tokens     int
		completion int
		usage      map[string]any
		// model 为空时用夹具默认的 test-model（配了倍率）；否则两条路径都换用这个没有倍率的模型。
		model       string
		userGroup   bool               // 任务行不记分组，倍率取用户所在分组
		otherRatios map[string]float64 // 计费上下文带其它倍率（时长、折扣）
	}{
		{name: "tiered success recomputes", status: model.TaskStatusSuccess, tiered: tieredSnapshotOf(settleTieredExpression, map[string]any{"seconds": float64(5), "clips": float64(2)}), usage: map[string]any{"seconds": float64(8)}},
		{name: "tiered expression error keeps the reserve", status: model.TaskStatusSuccess, tiered: tieredSnapshotOf(`tier("broken",`, nil)},
		{name: "tiered failure refunds", status: model.TaskStatusFailure, tiered: tieredSnapshotOf(settleTieredExpression, map[string]any{"seconds": float64(5)}), usage: map[string]any{"seconds": float64(8)}},
		{name: "strict per call success keeps the reserve", status: model.TaskStatusSuccess, strict: true, perCall: true},
		{name: "strict per call failure refunds", status: model.TaskStatusFailure, strict: true, perCall: true},
		{name: "strict adaptor adjustment below the reserve", status: model.TaskStatusSuccess, strict: true, adjust: 30},
		{name: "adaptor adjustment above the reserve", status: model.TaskStatusSuccess, adjust: 80},
		{name: "token recalculation", status: model.TaskStatusSuccess, tokens: 80},
		{name: "token recalculation from completion tokens alone", status: model.TaskStatusSuccess, completion: 80},
		{name: "token recalculation is skipped when the model has no ratio", status: model.TaskStatusSuccess, tokens: 80, model: "unpriced-model"},
		{name: "token recalculation with the user's group and other ratios", status: model.TaskStatusSuccess, tokens: 80, userGroup: true, otherRatios: map[string]float64{"seconds": 2}},
		{name: "no adjustment", status: model.TaskStatusSuccess},
		{name: "failure refunds", status: model.TaskStatusFailure},
		{name: "failure with adaptor adjustment", status: model.TaskStatusFailure, adjust: 20},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetTaskTerminalSettlement(t)
			ctx := context.Background()
			const preConsumed = 50
			build := func(tracked bool, id int) (settleAccount, *model.Task) {
				acct := newSettleAccount(t, id, 10_000, tc.strict)
				task := acct.task(t, fmt.Sprintf("task_equiv_%d_%v", i, tracked), model.TaskStatusInProgress, preConsumed, tracked, tc.strict)
				if tc.strict {
					acct.hold(t, task, common.GetTimestamp())
				}
				task.Status, task.FailReason = tc.status, "upstream failed"
				task.PrivateData.BillingContext.PerCallBilling = tc.perCall
				task.PrivateData.BillingContext.TieredSnapshot = tc.tiered
				if tc.model != "" {
					task.Properties.OriginModelName, task.PrivateData.BillingContext.OriginModelName = tc.model, tc.model
				}
				if tc.userGroup {
					task.Group = ""
				}
				task.PrivateData.BillingContext.OtherRatios = tc.otherRatios
				return acct, task
			}
			result := &relaycommon.TaskInfo{Status: string(tc.status), UsageFacts: tc.usage, TotalTokens: tc.tokens, CompletionTokens: tc.completion}
			adaptor := &mockAdaptor{adjustReturn: tc.adjust}

			legacyAcct, legacyTask := build(false, 100+i)
			finalizeTerminalTask(ctx, adaptor, legacyTask, result)

			trackedAcct, trackedTask := build(true, 200+i)
			finalizeTerminalTask(ctx, adaptor, trackedTask, result)

			assert.Equal(t, readSettleOutcome(t, legacyAcct, legacyTask, tc.strict), readSettleOutcome(t, trackedAcct, trackedTask, tc.strict))
			assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, trackedTask).State)
			assert.True(t, taskReceiptOf(t, trackedTask).Settlement.Final)
		})
	}
}

// 每个结算分支后台账为 applied，回执给出对应的状态与依据（C12–C15，§2.10 第 2、3、11、19、22 条）。
func TestTrackedTerminalSettlement_StatesAndFinality(t *testing.T) {
	previousRatios := ratio_setting.ModelRatio2JSONString()
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"test-model":1}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousRatios)) })

	cases := []struct {
		name       string
		status     model.TaskStatus
		quota      int
		strict     bool
		perCall    bool
		tiered     *billingexpr.BillingSnapshot
		adjust     int
		tokens     int
		usage      map[string]any
		wantState  string
		wantKind   string
		wantReason string
		wantNet    int
		wantRefund int
		wantClamp  bool
		wantLogs   int
	}{
		{name: "zero difference has no settle log and is still final", status: model.TaskStatusSuccess, quota: 50, adjust: 50, wantState: ReceiptStateSettled, wantKind: ReceiptKindNone, wantReason: taskTerminalReasonAdaptorAdjust, wantNet: 50, wantLogs: 0},
		{name: "per call success has no settle log and is still final", status: model.TaskStatusSuccess, quota: 50, perCall: true, wantState: ReceiptStateSettled, wantKind: ReceiptKindNone, wantReason: taskTerminalReasonPerCall, wantNet: 50, wantLogs: 0},
		{name: "expression error keeps the reserve and is final", status: model.TaskStatusSuccess, quota: 50, tiered: tieredSnapshotOf(`tier("broken",`, nil), wantState: ReceiptStateSettled, wantKind: ReceiptKindNone, wantReason: taskTerminalReasonExpressionError, wantNet: 50, wantLogs: 0},
		{name: "tiered usage below the reserve is a partial refund", status: model.TaskStatusSuccess, quota: 50, tiered: tieredSnapshotOf(settleTieredExpression, map[string]any{"clips": float64(2)}), usage: map[string]any{"seconds": float64(8)}, wantState: ReceiptStatePartialRefunded, wantKind: ReceiptKindPartialRefund, wantReason: taskTerminalReasonUsageExpression, wantNet: 28, wantRefund: 22, wantLogs: 1},
		{name: "token usage above the reserve is a charge", status: model.TaskStatusSuccess, quota: 50, tokens: 80, wantState: ReceiptStateSettled, wantKind: ReceiptKindCharge, wantReason: taskTerminalReasonTokenRecalc, wantNet: 80, wantLogs: 1},
		{name: "strict usage above the reserve is clamped to the reserve", status: model.TaskStatusSuccess, quota: 50, strict: true, adjust: 500, wantState: ReceiptStateSettled, wantKind: ReceiptKindNone, wantReason: taskTerminalReasonAdaptorAdjust, wantNet: 50, wantClamp: true, wantLogs: 0},
		{name: "failure refunds the reserve", status: model.TaskStatusFailure, quota: 50, wantState: ReceiptStateRefunded, wantKind: ReceiptKindRefund, wantReason: taskTerminalReasonTaskFailed, wantNet: 0, wantRefund: 50, wantLogs: 1},
		{name: "failure of a free task is final with a zero net", status: model.TaskStatusFailure, quota: 0, wantState: ReceiptStateRefunded, wantKind: ReceiptKindRefund, wantReason: taskTerminalReasonTaskFailed, wantNet: 0, wantLogs: 0},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetTaskTerminalSettlement(t)
			acct := newSettleAccount(t, 300+i, 10_000, tc.strict)
			task := acct.task(t, fmt.Sprintf("task_state_%d", i), tc.status, tc.quota, true, tc.strict)
			if tc.strict {
				acct.hold(t, task, common.GetTimestamp())
			}
			task.PrivateData.BillingContext.PerCallBilling = tc.perCall
			task.PrivateData.BillingContext.TieredSnapshot = tc.tiered

			finalizeTerminalTask(context.Background(), &mockAdaptor{adjustReturn: tc.adjust}, task,
				&relaycommon.TaskInfo{Status: string(tc.status), UsageFacts: tc.usage, TotalTokens: tc.tokens})

			ledger := terminalLedgerOf(t, task)
			assert.Equal(t, model.BillingStateApplied, ledger.State)
			applied, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
			require.NoError(t, err)
			assert.Equal(t, model.TaskTerminalAppliedByPoll, applied.AppliedBy)
			receipt := taskReceiptOf(t, task)
			assert.Equal(t, tc.wantState, receipt.Settlement.State)
			assert.True(t, receipt.Settlement.Final)
			assert.True(t, receipt.Settlement.Authoritative)
			assert.Equal(t, tc.wantKind, receipt.Settlement.Kind)
			assert.Equal(t, tc.wantReason, receipt.Settlement.Reason)
			assert.Equal(t, tc.wantNet, quotaValue(receipt.Settlement.NetChargedQuota))
			assert.Equal(t, tc.wantRefund, quotaValue(receipt.Settlement.RefundQuota))
			assert.Equal(t, tc.wantClamp, receipt.Settlement.Clamped)
			assert.Equal(t, tc.wantNet, getTaskQuota(t, task.ID), "net charged equals the persisted task quota")
			logs := taskBillingLogs(t, task)
			require.Len(t, logs, tc.wantLogs)
			for _, lg := range logs {
				// C07：settle / refund 日志带提交时的请求 ID。
				assert.Equal(t, task.PrivateData.SubmitRequestId, lg.RequestId)
			}
			if tc.strict {
				status, releasedBy := holdReleaseState(t, task.TaskID)
				assert.Equal(t, model.TokenQuotaHoldStatusReleased, status)
				assert.Equal(t, model.TokenQuotaHoldReleasedBySettle, releasedBy)
			}
		})
	}
}

// NA-3：每个失败点各自的可重试性。第一步资金动作报错 = 没动钱，退避重试；
// 钱已动而回写未完成 = 转人工，不再动钱。
func TestTrackedTerminalSettlement_RetryBoundaries(t *testing.T) {
	// subscriptionFundingTask 让「资金调整 / 退款」这一步必然报错：订阅不存在。
	subscriptionFundingTask := func(t *testing.T, id int, status model.TaskStatus, quota int) *model.Task {
		acct := newSettleAccount(t, id, 10_000, false)
		task := acct.task(t, fmt.Sprintf("task_retry_%d", id), status, quota, true, false)
		task.PrivateData.BillingSource, task.PrivateData.SubscriptionId = BillingSourceSubscription, 9999
		require.NoError(t, model.DB.Save(task).Error)
		return task
	}

	t.Run("refund funding error is retried without moving money", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		alerts := captureSysErrors(t)
		task := subscriptionFundingTask(t, 401, model.TaskStatusFailure, 50)
		SettleTrackedTerminalFailure(context.Background(), task, "upstream failed")

		ledger := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStatePending, ledger.State)
		assert.Equal(t, 1, ledger.AttemptCount)
		assert.Greater(t, ledger.NextRunAt, common.GetTimestamp())
		assert.Equal(t, 50, getTaskQuota(t, task.ID))
		// 动钱之前写 moving，第一步报错后退避把 not_moved（绑定本轮）写回。
		markerPlan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalFundingStepNotMoved, markerPlan.FundingStep)
		assert.Equal(t, 1, markerPlan.FundingAttempt)
		assert.NotContains(t, alerts.String(), "task_settlement_manual_review:", "a first-step failure is a retry, not a review alert")
	})

	t.Run("refund retries are exhausted and go to review", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		alerts := captureSysErrors(t)
		task := subscriptionFundingTask(t, 402, model.TaskStatusFailure, 50)
		SettleTrackedTerminalFailure(context.Background(), task, "upstream failed")
		start := common.GetTimestamp()
		for _, elapsed := range []int64{31, 92, 213} {
			summary, err := RunTaskSettlementSweepOnce(context.Background(), start+elapsed)
			require.NoError(t, err)
			assert.Equal(t, 1, summary.Deferred, "sweep at +%d", elapsed)
		}
		// 第五次失败：用尽，转人工。
		summary, err := RunTaskSettlementSweepOnce(context.Background(), start+454)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)

		ledger := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStateManualReview, ledger.State)
		assert.Equal(t, 5, ledger.AttemptCount)
		receipt := taskReceiptOf(t, task)
		assert.Equal(t, ReceiptStateManualReview, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
		assert.True(t, receipt.Settlement.NeedsReview)
		assert.Equal(t, model.TaskTerminalReasonRetriesExhausted, receipt.Settlement.Reason)
		assert.Contains(t, alerts.String(), fmt.Sprintf("ledger_id=%d task_db_id=%d task_id=task_retry_402 user_id=402 quota=50 reason=%s attempts=5",
			ledger.ID, task.ID, model.TaskTerminalReasonRetriesExhausted))
		assert.Zero(t, countLogs(t))
		plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalFundingStepNotMoved, plan.FundingStep, "every attempt failed before moving funds")
		// 资金确实没动过：可以交回扫描；重试预算从头算，认领的轮次继续单调递增。
		ok, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, ok)
		back := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStatePending, back.State)
		assert.Equal(t, 5, back.AttemptCount, "the fencing counter is not reset")
	})

	t.Run("refund moved money but the task quota write-back failed", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		alerts := captureSysErrors(t)
		failure := injectTableWriteFailure(t, "update", "tasks", "quota")
		acct := newSettleAccount(t, 403, 10_000, false)
		task := acct.task(t, "task_writeback_refund", model.TaskStatusFailure, 50, true, false)
		SettleTrackedTerminalFailure(context.Background(), task, "upstream failed")

		assert.Equal(t, int32(1), atomic.LoadInt32(&failure.hits), "the quota write-back was attempted")
		ledger := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStateManualReview, ledger.State)
		assert.Equal(t, model.TaskTerminalReasonWritebackIncomplete, taskReceiptOf(t, task).Settlement.Reason)
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the wallet was refunded exactly once")
		assert.Equal(t, 50, getTaskQuota(t, task.ID), "the write-back did not land")
		plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalFundingStepMoved, plan.FundingStep, "the plan records that money moved")
		assert.Equal(t, 1, plan.FundingAttempt)
		// B1：钱已经退了，不能再让 funds_untouched 把它放回 pending 重放一次。
		_, err = model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, common.GetTimestamp())
		require.ErrorIs(t, err, model.ErrTaskTerminalFundingAlreadyMoved)
		_, err = RunTaskSettlementSweepOnce(context.Background(), common.GetTimestamp()+taskTerminalApplyingGraceSeconds+1)
		require.NoError(t, err)
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "a review row is never replayed")
		assert.Contains(t, alerts.String(), fmt.Sprintf("ledger_id=%d task_db_id=%d task_id=task_writeback_refund user_id=%d quota=50 reason=%s attempts=1",
			ledger.ID, task.ID, acct.userID, model.TaskTerminalReasonWritebackIncomplete),
			"the alert reports the reserved amount and the attempt that failed, not the in-memory zeroed quota")
	})

	t.Run("refund moved money but the strict hold release failed", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		failure := injectTableWriteFailure(t, "update", "token_quota_holds")
		acct := newSettleAccount(t, 404, 10_000, true)
		task := acct.task(t, "task_hold_refund", model.TaskStatusFailure, 80, true, true)
		acct.hold(t, task, common.GetTimestamp())
		SettleTrackedTerminalFailure(context.Background(), task, "upstream failed")

		assert.Positive(t, atomic.LoadInt32(&failure.hits))
		ledger := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStateManualReview, ledger.State)
		assert.Equal(t, model.TaskTerminalReasonHoldReleaseIncomplete, taskReceiptOf(t, task).Settlement.Reason)
		assert.Equal(t, acct.wallet+80, getUserQuota(t, acct.userID), "the wallet refund is not retried")
		status, _ := holdReleaseState(t, task.TaskID)
		assert.Equal(t, model.TokenQuotaHoldStatusActive, status)
		plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalFundingStepMoved, plan.FundingStep)
		_, err = model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, common.GetTimestamp())
		require.ErrorIs(t, err, model.ErrTaskTerminalFundingAlreadyMoved)
	})

	t.Run("recalc funding error is retried without moving money", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		task := subscriptionFundingTask(t, 405, model.TaskStatusSuccess, 50)
		SettleTrackedTerminalTask(context.Background(), &mockAdaptor{adjustReturn: 80}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})

		ledger := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStatePending, ledger.State)
		assert.Equal(t, 1, ledger.AttemptCount)
		assert.Equal(t, 50, getTaskQuota(t, task.ID))
		plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalKindRecalc, plan.Kind)
		assert.Equal(t, 80, plan.FinalQuota, "the plan is kept for the retry")
	})

	t.Run("recalc moved money but the task quota write-back failed", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		injectTableWriteFailure(t, "update", "tasks", "quota")
		acct := newSettleAccount(t, 406, 10_000, false)
		task := acct.task(t, "task_writeback_recalc", model.TaskStatusSuccess, 50, true, false)
		SettleTrackedTerminalTask(context.Background(), &mockAdaptor{adjustReturn: 80}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})

		assert.Equal(t, model.BillingStateManualReview, terminalLedgerOf(t, task).State)
		assert.Equal(t, acct.wallet-30, getUserQuota(t, acct.userID), "the difference was charged exactly once")
		assert.Equal(t, 50, getTaskQuota(t, task.ID))
		// B1 的对称情形：差额已补扣，funds_untouched 必须被拒绝，扫描也不会再扣一次。
		ledger := terminalLedgerOf(t, task)
		plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalFundingStepMoved, plan.FundingStep)
		_, err = model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, common.GetTimestamp())
		require.ErrorIs(t, err, model.ErrTaskTerminalFundingAlreadyMoved)
		_, err = RunTaskSettlementSweepOnce(context.Background(), common.GetTimestamp()+taskTerminalApplyingGraceSeconds+1)
		require.NoError(t, err)
		assert.Equal(t, acct.wallet-30, getUserQuota(t, acct.userID), "no second charge")
	})

	t.Run("recalc moved money but the strict hold release failed", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		injectTableWriteFailure(t, "update", "token_quota_holds")
		acct := newSettleAccount(t, 407, 10_000, true)
		task := acct.task(t, "task_hold_recalc", model.TaskStatusSuccess, 80, true, true)
		acct.hold(t, task, common.GetTimestamp())
		SettleTrackedTerminalTask(context.Background(), &mockAdaptor{adjustReturn: 30}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})

		ledger := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStateManualReview, ledger.State)
		assert.Equal(t, model.TaskTerminalReasonHoldReleaseIncomplete, taskReceiptOf(t, task).Settlement.Reason)
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
		assert.Equal(t, 30, getTaskQuota(t, task.ID))
		status, _ := holdReleaseState(t, task.TaskID)
		assert.Equal(t, model.TokenQuotaHoldStatusActive, status)
		plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalFundingStepMoved, plan.FundingStep)
		_, err = model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, common.GetTimestamp())
		require.ErrorIs(t, err, model.ErrTaskTerminalFundingAlreadyMoved)
	})

	t.Run("per call hold release error is retried and then succeeds", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		failure := injectTableWriteFailure(t, "update", "token_quota_holds")
		acct := newSettleAccount(t, 408, 10_000, true)
		task := acct.task(t, "task_hold_percall", model.TaskStatusSuccess, 80, true, true)
		task.PrivateData.BillingContext.PerCallBilling = true
		require.NoError(t, model.DB.Save(task).Error)
		acct.hold(t, task, common.GetTimestamp())
		SettleTrackedTerminalTask(context.Background(), &mockAdaptor{}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})

		assert.Positive(t, atomic.LoadInt32(&failure.hits))
		ledger := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStatePending, ledger.State, "the hold release is one atomic step: its failure moved nothing")
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))

		failure.disable()
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalRetryBackoff(1)-1)
		summary, err := RunTaskSettlementSweepOnce(context.Background(), start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, task).State)
		status, releasedBy := holdReleaseState(t, task.TaskID)
		assert.Equal(t, model.TokenQuotaHoldStatusReleased, status)
		assert.Equal(t, model.TokenQuotaHoldReleasedBySettle, releasedBy)
		// 预扣额留在子 Key 上：释放只把未消费的部分退回，这里是 0。
		assert.Equal(t, 20_000, getTokenRemainQuota(t, acct.tokenID))
		assert.True(t, taskReceiptOf(t, task).Settlement.Final)
	})

	t.Run("per call hold cannot be read back is retried", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 410, 10_000, true)
		task := acct.task(t, "task_hold_unreadable", model.TaskStatusSuccess, 80, true, true)
		task.PrivateData.BillingContext.PerCallBilling = true
		require.NoError(t, model.DB.Save(task).Error)
		acct.hold(t, task, common.GetTimestamp())
		// 读 hold 报错：hold 的释放是幂等的 CAS，钱包没有动，可以重试。
		var failing int32 = 1
		require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register("test:task_terminal_hold_read_failure", func(tx *gorm.DB) {
			if atomic.LoadInt32(&failing) == 1 && tx.Statement.Schema != nil && tx.Statement.Schema.Table == "token_quota_holds" {
				_ = tx.AddError(errors.New("injected hold read failure"))
			}
		}))
		t.Cleanup(func() { _ = model.DB.Callback().Query().Remove("test:task_terminal_hold_read_failure") })

		SettleTrackedTerminalTask(context.Background(), &mockAdaptor{}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})
		atomic.StoreInt32(&failing, 0)

		ledger := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStatePending, ledger.State)
		assert.Equal(t, 1, ledger.AttemptCount)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "a per call success moves no funds")

		// 故障排除之后，扫描重试把它结清。
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1, start-1)
		summary, err := RunTaskSettlementSweepOnce(context.Background(), start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, task).State)
		status, releasedBy := holdReleaseState(t, task.TaskID)
		assert.Equal(t, model.TokenQuotaHoldStatusReleased, status)
		assert.Equal(t, model.TokenQuotaHoldReleasedBySettle, releasedBy)
	})

	t.Run("recalc zero difference with hold release failure is retried", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		failure := injectTableWriteFailure(t, "update", "token_quota_holds")
		acct := newSettleAccount(t, 411, 10_000, true)
		task := acct.task(t, "task_hold_recalc_zero", model.TaskStatusSuccess, 50, true, true)
		acct.hold(t, task, common.GetTimestamp())
		// 适配器调整后的额度等于预扣额：有效资金差额为 0，钱包不动；hold 释放失败可重试。
		SettleTrackedTerminalTask(context.Background(), &mockAdaptor{adjustReturn: 50}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})

		assert.Positive(t, atomic.LoadInt32(&failure.hits), "the hold release was attempted")
		ledger := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStatePending, ledger.State, "a zero delta recalc moves no money: its hold failure is retryable")
		assert.Equal(t, 1, ledger.AttemptCount)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalKindRecalc, plan.Kind)

		failure.disable()
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1, start-1)
		summary, err := RunTaskSettlementSweepOnce(context.Background(), start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, task).State)
		status, releasedBy := holdReleaseState(t, task.TaskID)
		assert.Equal(t, model.TokenQuotaHoldStatusReleased, status)
		assert.Equal(t, model.TokenQuotaHoldReleasedBySettle, releasedBy)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		assert.True(t, taskReceiptOf(t, task).Settlement.Final)
	})

	t.Run("a deferred plan is executed by the next sweep exactly once", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		failure := injectTableWriteFailure(t, "update", "users", "quota")
		acct := newSettleAccount(t, 409, 10_000, false)
		task := acct.task(t, "task_retry_then_succeed", model.TaskStatusFailure, 50, true, false)
		SettleTrackedTerminalFailure(context.Background(), task, "upstream failed")
		assert.Equal(t, model.BillingStatePending, terminalLedgerOf(t, task).State)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))

		failure.disable()
		start := common.GetTimestamp()
		ledger := terminalLedgerOf(t, task)
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1, ledger.NextRunAt-1)
		for _, elapsed := range []int64{0, 60} {
			_, err := RunTaskSettlementSweepOnce(context.Background(), start+elapsed)
			require.NoError(t, err)
		}
		assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, task).State)
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "refunded once across both sweeps")
		assert.Equal(t, int64(1), countLogs(t))
	})
}

// 兜底扫描的证据表（§2.5）与故障注入 F1、F2、F3、F10。
func TestTaskSettlementSweep_EvidenceTable(t *testing.T) {
	ctx := context.Background()
	const quota = 50

	t.Run("F1 failure settled before its money step is refunded once", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 501, 10_000, false)
		task := acct.task(t, "task_f1", model.TaskStatusFailure, quota, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, acct.wallet+quota, getUserQuota(t, acct.userID))
		ledger = terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStateApplied, ledger.State)
		plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalAppliedByScan, plan.AppliedBy)

		again, err := RunTaskSettlementSweepOnce(ctx, start+60)
		require.NoError(t, err)
		assert.Zero(t, again.Due)
		assert.Equal(t, acct.wallet+quota, getUserQuota(t, acct.userID), "money does not move twice")
		assert.Equal(t, int64(1), countLogs(t))
		receipt := taskReceiptOf(t, task)
		assert.Equal(t, ReceiptStateRefunded, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
	})

	t.Run("F2 a plan written before a crash is executed once", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 502, 10_000, false)
		task := acct.task(t, "task_f2", model.TaskStatusSuccess, quota, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		plan := trackedTerminalRecalcPlan(task, 80, taskTerminalReasonAdaptorAdjust, common.NewMessage("Adjusted by the channel adaptor"), nil, nil, "")
		written, err := model.WriteTaskTerminalPlan(ledger.ID, plan)
		require.NoError(t, err)
		require.True(t, written)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, acct.wallet-30, getUserQuota(t, acct.userID), "charged the 30 difference once")
		assert.Equal(t, 80, getTaskQuota(t, task.ID))
		logs := taskBillingLogs(t, task)
		require.Len(t, logs, 1)
		assert.Equal(t, "Adjusted by the channel adaptor", logs[0].Content)
		_, err = RunTaskSettlementSweepOnce(ctx, start+60)
		require.NoError(t, err)
		assert.Equal(t, acct.wallet-30, getUserQuota(t, acct.userID))
	})

	t.Run("F3 an applying row past the grace period goes to review untouched", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		alerts := captureSysErrors(t)
		acct := newSettleAccount(t, 503, 10_000, false)
		task := acct.task(t, "task_f3", model.TaskStatusFailure, quota, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		_, err = model.WriteTaskTerminalPlan(ledger.ID, trackedTerminalRefundPlan(task, "upstream failed"))
		require.NoError(t, err)
		claimed, err := model.ClaimTaskTerminalLedger(ledger.ID, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, claimed)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalApplyingGraceSeconds-60, start-taskTerminalApplyingGraceSeconds-60)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.StaleApplying)
		assert.Equal(t, 1, summary.SentToReview)
		ledger = terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStateManualReview, ledger.State)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "the sweep moved no money")
		// 告警带得上任务与用户，值班的人不用先回查台账才知道是哪一笔。
		assert.Contains(t, alerts.String(), fmt.Sprintf("task_settlement_manual_review: ledger_id=%d task_db_id=%d task_id=task_f3 user_id=%d quota=50",
			ledger.ID, task.ID, acct.userID))
		assert.Equal(t, model.TaskTerminalReasonApplyingStuck, taskReceiptOf(t, task).Settlement.Reason)
	})

	t.Run("a fresh applying row is left to its worker", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 504, 10_000, false)
		task := acct.task(t, "task_fresh_applying", model.TaskStatusFailure, quota, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		_, err = model.ClaimTaskTerminalLedger(ledger.ID, common.GetTimestamp())
		require.NoError(t, err)
		summary, err := RunTaskSettlementSweepOnce(ctx, common.GetTimestamp())
		require.NoError(t, err)
		assert.Zero(t, summary.StaleApplying)
		assert.Equal(t, model.BillingStateApplying, terminalLedgerOf(t, task).State)
		// 宽限期之内的 applying 读作 pending，不是 manual_review。
		fresh := taskReceiptOf(t, task)
		assert.Equal(t, ReceiptStatePending, fresh.Settlement.State)
		assert.False(t, fresh.Settlement.Final)

		// 超过宽限期：不等扫描动手，回执就已经把它读成待人工核对。
		past := common.GetTimestamp() - taskTerminalApplyingGraceSeconds - 1
		require.NoError(t, model.DB.Model(&model.TaskBillingLedger{}).Where("id = ?", ledger.ID).Update("updated_at", past).Error)
		stuck := taskReceiptOf(t, task)
		assert.Equal(t, ReceiptStateManualReview, stuck.Settlement.State)
		assert.True(t, stuck.Settlement.NeedsReview)
		assert.Equal(t, model.TaskTerminalReasonApplyingStuck, stuck.Settlement.Reason)
		assert.False(t, stuck.Settlement.Final)
	})

	t.Run("F10 rollback window books a refunded task without moving money", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 505, 10_000, false)
		// 旧版本整行写回会抹掉跟踪标记，并留下空 request_id 的退款日志与 tasks.quota=0（更早版本日志的形态）。
		task := acct.task(t, "task_f10_refunded", model.TaskStatusFailure, 0, false, false)
		_, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		legacyTaskBillingLog(t, acct.userID, model.LogTypeRefund, quota, task.TaskID, map[string]any{"reason": "upstream failed"})
		ledger := terminalLedgerOf(t, task)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Reconciled)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "no second refund")
		plan, err := model.DecodeTaskTerminalPlan(terminalLedgerOf(t, task).BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalAppliedByReconcile, plan.AppliedBy)
		receipt := taskReceiptOf(t, task)
		assert.Equal(t, ReceiptStateRefunded, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final, "a tracked row that was reconciled is authoritative")
		assert.Equal(t, taskTerminalReasonReconciled, receipt.Settlement.Reason)
		// 任务行上的额度已被旧版本清零：回执的预扣额与退款额仍要说出退了多少。
		assert.Equal(t, quota, quotaValue(receipt.Settlement.PreQuota))
		assert.Equal(t, quota, quotaValue(receipt.Settlement.RefundQuota))
		assert.Equal(t, 0, quotaValue(receipt.Settlement.NetChargedQuota))
		// 条目按方案生成：#submit 与 #refund 都在；更早版本的日志没有 request_id，回退按 other.task_id
		// 找到它并挂到 #refund 上。
		require.Len(t, receipt.Entries, 2)
		assert.Equal(t, task.TaskID+"#submit", receipt.Entries[0].EntryID)
		assert.Equal(t, "submit", receipt.Entries[0].Stage)
		assert.Nil(t, receipt.Entries[0].LogID, "no submit log exists; the entry still comes from the ledger")
		assert.Equal(t, quota, receipt.Entries[0].Quota)
		assert.Equal(t, task.TaskID+"#refund", receipt.Entries[1].EntryID)
		assert.Equal(t, "refund", receipt.Entries[1].Type)
		assert.NotNil(t, receipt.Entries[1].LogID, "the legacy refund log is found by its task id")
	})

	t.Run("F10 a legacy refund log with a random request id cannot be verified and goes to review", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 517, 10_000, false)
		// 2026-06-22 之后的旧版本经 createLog 落库时会给日志盖上随机 request_id，回执按
		// request_id 找不到它，回退查询只找空 request_id 的行也找不到。方向 fail-closed：转人工。
		task := acct.task(t, "task_f10_random_request", model.TaskStatusFailure, quota, false, false)
		_, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		other := model.NewLogOther()
		other.SetPublic("is_task", true)
		other.SetPublic("task_id", task.TaskID)
		model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
			UserId: acct.userID, LogType: model.LogTypeRefund, ModelName: "test-model", Quota: quota, Other: other,
		})
		require.Empty(t, taskBillingLogs(t, task), "the old-version refund log carries a random request id and is not addressable")
		var stored model.Log
		require.NoError(t, model.LOG_DB.Where("type = ? AND quota = ?", model.LogTypeRefund, quota).First(&stored).Error)
		assert.NotEmpty(t, stored.RequestId, "the old call path stamps a random request id on the log")

		start := common.GetTimestamp()
		ageLedger(t, terminalLedgerOf(t, task).ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		assert.Zero(t, summary.Reconciled, "the unaddressable refund log is not evidence")
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "no second refund")
		assert.Equal(t, model.TaskTerminalReasonRollbackUnverified, taskReceiptOf(t, task).Settlement.Reason)
	})

	t.Run("F10 a stored plan whose tracking marker was erased is not executed", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 518, 10_000, false)
		// 旧版本整行写回抹掉标记，它可能已经结算过（只是 quota 回写没落库，看起来仍等于预扣额）。
		task := acct.task(t, "task_f10_plan_marker_lost", model.TaskStatusFailure, quota, false, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		written, err := model.WriteTaskTerminalPlan(ledger.ID, trackedTerminalRefundPlan(task, "upstream failed"))
		require.NoError(t, err)
		require.True(t, written)

		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		assert.Zero(t, summary.Applied, "a stored plan is not proof that money did not move when the marker is gone")
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		assert.Equal(t, model.TaskTerminalReasonRollbackUnverified, taskReceiptOf(t, task).Settlement.Reason)
	})

	t.Run("F10 rollback window sends an unverified failure to review", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 506, 10_000, false)
		task := acct.task(t, "task_f10_unverified", model.TaskStatusFailure, quota, false, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "the marker is gone: the previous version may have moved money")
		assert.Equal(t, model.TaskTerminalReasonRollbackUnverified, taskReceiptOf(t, task).Settlement.Reason)
	})

	t.Run("F10 rollback window accepts a strict hold released by refund as evidence", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 507, 10_000, true)
		task := acct.task(t, "task_f10_hold", model.TaskStatusFailure, quota, false, true)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		acct.hold(t, task, common.GetTimestamp())
		_, _, released, err := model.SettleTokenQuotaHold(task.TaskID, 0, model.TokenQuotaHoldReleasedByRefund)
		require.NoError(t, err)
		require.True(t, released)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Reconciled)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, task).State)
	})

	t.Run("per call success without a plan is booked and releases its hold", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 508, 10_000, true)
		task := acct.task(t, "task_percall_noplan", model.TaskStatusSuccess, quota, true, true)
		task.PrivateData.BillingContext.PerCallBilling = true
		require.NoError(t, model.DB.Save(task).Error)
		acct.hold(t, task, common.GetTimestamp())
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "per call billing changes no funds")
		status, releasedBy := holdReleaseState(t, task.TaskID)
		assert.Equal(t, model.TokenQuotaHoldStatusReleased, status)
		assert.Equal(t, model.TokenQuotaHoldReleasedBySettle, releasedBy)
		// 预扣额留在子 Key 上，释放只退回未消费的部分（按次计费为 0）。
		assert.Equal(t, 20_000, getTokenRemainQuota(t, acct.tokenID))
		assert.True(t, taskReceiptOf(t, task).Settlement.Final)
	})

	t.Run("success that may carry a difference loses its usage and goes to review", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 509, 10_000, false)
		task := acct.task(t, "task_usage_lost", model.TaskStatusSuccess, quota, true, false)
		task.PrivateData.BillingContext.TieredSnapshot = tieredSnapshotOf(settleTieredExpression, nil)
		require.NoError(t, model.DB.Save(task).Error)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		assert.Equal(t, model.TaskTerminalReasonUsageResultLost, taskReceiptOf(t, task).Settlement.Reason)
	})

	t.Run("a task that is not terminal keeps its row for the next poll", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 510, 10_000, false)
		task := acct.task(t, "task_not_terminal", model.TaskStatusInProgress, quota, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.NotTerminal)
		assert.Equal(t, model.BillingStatePending, terminalLedgerOf(t, task).State)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
	})

	t.Run("a submit stage row is never executed by the sweep", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 511, 10_000, false)
		task := acct.task(t, "task_submit_stage", model.TaskStatusFailure, 0, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 0)
		require.NoError(t, err)
		plan := newTrackedTerminalPlan(task)
		plan.Phase = model.TaskTerminalPhaseSubmit
		written, err := model.WriteTaskTerminalPlan(ledger.ID, plan)
		require.NoError(t, err)
		require.True(t, written)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalApplyingGraceSeconds-1, start-taskTerminalApplyingGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		assert.Equal(t, model.TaskTerminalReasonSubmitUnfinished, taskReceiptOf(t, task).Settlement.Reason)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
	})

	t.Run("a fresh submit stage row is skipped until the grace period passes", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 513, 10_000, false)
		task := acct.task(t, "task_submit_fresh", model.TaskStatusFailure, 0, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 0)
		require.NoError(t, err)
		plan := newTrackedTerminalPlan(task)
		plan.Phase = model.TaskTerminalPhaseSubmit
		written, err := model.WriteTaskTerminalPlan(ledger.ID, plan)
		require.NoError(t, err)
		require.True(t, written)
		// 过了「留给轮询协程」的 30 秒，还没到提交阶段的 120 秒宽限期。
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Skipped, "the submit request may still be settling it")
		assert.Equal(t, model.BillingStatePending, terminalLedgerOf(t, task).State)
		assert.Equal(t, ReceiptStatePending, taskReceiptOf(t, task).Settlement.State)
		assert.Equal(t, ledger.ID, terminalLedgerOf(t, task).ID)
	})

	t.Run("a plan that cannot be decoded goes to review without touching money", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 514, 10_000, false)
		task := acct.task(t, "task_plan_unreadable", model.TaskStatusFailure, quota, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		require.NoError(t, model.DB.Model(&model.TaskBillingLedger{}).Where("id = ?", ledger.ID).Update("billing_snapshot", []byte("{not json")).Error)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		assert.Equal(t, model.TaskTerminalReasonPlanUnreadable, taskReceiptOf(t, task).Settlement.Reason)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
	})

	t.Run("F10 rollback window trusts a full refund log even when the task quota was not cleared", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 515, 10_000, false)
		// 更早版本的旧版本退了钱（空 request_id 日志），但 tasks.quota 的回写没有落库：额度看起来还留着。不能再退一次。
		task := acct.task(t, "task_f10_refund_log", model.TaskStatusFailure, quota, false, false)
		_, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		legacyTaskBillingLog(t, acct.userID, model.LogTypeRefund, quota, task.TaskID, nil)
		start := common.GetTimestamp()
		ageLedger(t, terminalLedgerOf(t, task).ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Reconciled, "booked, not refunded again")
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		receipt := taskReceiptOf(t, task)
		assert.Equal(t, ReceiptStateRefunded, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, quota, quotaValue(receipt.Settlement.RefundQuota))
		require.Len(t, receipt.Entries, 2)
		assert.Equal(t, task.TaskID+"#submit", receipt.Entries[0].EntryID)
		assert.Nil(t, receipt.Entries[0].LogID)
		assert.Equal(t, task.TaskID+"#refund", receipt.Entries[1].EntryID)
		assert.NotNil(t, receipt.Entries[1].LogID, "the legacy full refund log is evidence and is attached to #refund")
	})

	t.Run("a difference refund log is not evidence of a full refund", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 516, 10_000, false)
		// 失败任务只退过差额：预扣还在，标记已丢。既不能当作已退，也不能凭台账就再退。
		task := acct.task(t, "task_f10_difference", model.TaskStatusFailure, quota, false, false)
		_, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		legacyTaskBillingLog(t, acct.userID, model.LogTypeRefund, 10, task.TaskID, map[string]any{"actual_quota": quota})
		// 旧版本日志（无 request_id）能按 other.task_id 找到，但带 actual_quota 的差额退款不是全额退款证据。
		require.Len(t, taskBillingLogs(t, task), 1)
		start := common.GetTimestamp()
		ageLedger(t, terminalLedgerOf(t, task).ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		assert.Equal(t, model.TaskTerminalReasonRollbackUnverified, taskReceiptOf(t, task).Settlement.Reason)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
	})

	t.Run("a row younger than the settle grace is left to its poller", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 512, 10_000, false)
		task := acct.task(t, "task_young", model.TaskStatusFailure, quota, true, false)
		_, err := model.EnsureTaskTerminalLedger(task.ID, quota)
		require.NoError(t, err)
		summary, err := RunTaskSettlementSweepOnce(ctx, common.GetTimestamp())
		require.NoError(t, err)
		assert.Zero(t, summary.Applied)
		assert.Equal(t, model.BillingStatePending, terminalLedgerOf(t, task).State)
	})
}

// 两个 master 节点同时拿到同一行：写入方案与认领都是 state=pending 上的 CAS，
// 只有一个赢并动钱，其余读到行已离开 pending 后跳过（不报错、不重复动钱）。
func TestTaskSettlementSweep_TwoMastersMoveMoneyOnce(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 520, 10_000, false)
	task := acct.task(t, "task_two_masters", model.TaskStatusFailure, 50, true, false)
	ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
	require.NoError(t, err)
	start := common.GetTimestamp()
	ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)

	// 每个 master 手里是同一行、同一个时刻：同时处理，不靠时序碰运气。
	const masters = 8
	outcomes := make(chan sweepOutcome, masters)
	started := make(chan struct{})
	var wg sync.WaitGroup
	for range masters {
		wg.Go(func() {
			<-started
			outcomes <- sweepTaskTerminalLedger(context.Background(), ledger, start)
		})
	}
	close(started)
	wg.Wait()
	close(outcomes)

	applied := 0
	for outcome := range outcomes {
		switch outcome {
		case sweepOutcomeApplied:
			applied++
		case sweepOutcomeSkipped:
		default:
			t.Errorf("a master that lost the row must skip it, got outcome %d", outcome)
		}
	}

	assert.Equal(t, 1, applied, "exactly one master settled the row")
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
	assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, task).State)
	assert.Equal(t, int64(1), countLogs(t), "one refund log")
	// 整轮扫描（先列出、后处理）再跑一次也不会再动钱。
	again, err := RunTaskSettlementSweepOnce(context.Background(), start+60)
	require.NoError(t, err)
	assert.Zero(t, again.Applied+again.SentToReview)
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
}

// F4 / F5：对同一任务并发到达终态两次，只有一个赢家动钱，台账只有一行。
func TestTrackedTerminalSettlement_ConcurrentTerminalCallbacksMoveMoneyOnce(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 530, 10_000, false)
	task := acct.task(t, "task_concurrent_terminal", model.TaskStatusFailure, 50, true, false)
	result := &relaycommon.TaskInfo{Status: model.TaskStatusFailure}
	started := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-started
			SettleTrackedTerminalTask(context.Background(), &mockAdaptor{}, task, result)
		})
	}
	close(started)
	wg.Wait()

	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
	assert.Equal(t, 0, getTaskQuota(t, task.ID))
	var rows int64
	require.NoError(t, model.DB.Model(&model.TaskBillingLedger{}).Where("task_db_id = ?", task.ID).Count(&rows).Error)
	assert.EqualValues(t, 1, rows)
	assert.Equal(t, int64(1), countLogs(t))
	assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, task).State)
}

// F7：hold 两小时后被孤儿回收，任务之后才结算。钱包按预扣结算，子 Key 额度不被重复扣，
// 回执带出回收标记（§2.10 第 5 条）。
func TestTrackedTerminalSettlement_AfterOrphanReclaim(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 531, 10_000, true)
	task := acct.task(t, "task_after_reclaim", model.TaskStatusSuccess, 80, true, true)
	task.PrivateData.BillingContext.PerCallBilling = true
	require.NoError(t, model.DB.Save(task).Error)
	acct.hold(t, task, common.GetTimestamp()-model.TokenQuotaHoldTimeoutSeconds-10)

	reclaimed, err := model.ReclaimExpiredTokenQuotaHolds(common.GetTimestamp(), 200)
	require.NoError(t, err)
	require.Equal(t, 1, reclaimed)
	SettleTrackedTerminalTask(context.Background(), &mockAdaptor{}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})

	assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, task).State)
	assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "the wallet keeps the reserved charge")
	assert.Equal(t, 20_080, getTokenRemainQuota(t, acct.tokenID), "the reclaim credited the whole hold; settlement charges the sub-key nothing more")
	status, releasedBy := holdReleaseState(t, task.TaskID)
	assert.Equal(t, model.TokenQuotaHoldStatusReleased, status)
	assert.Equal(t, model.TokenQuotaHoldReleasedByReclaim, releasedBy)
	receipt := taskReceiptOf(t, task)
	assert.Equal(t, ReceiptStateSettled, receipt.Settlement.State)
	assert.True(t, receipt.Settlement.Final)
	assert.Equal(t, ReceiptWarnHoldReclaimed, receipt.Warnings[0])
	assert.True(t, receipt.Hold.ReleasedBeforeSettle)
	assert.Equal(t, model.TokenQuotaHoldReleasedByReclaim, receipt.Hold.ReleasedBy)
}

// F9：孤儿回收与终态结算同时操作同一个 hold。只有一方释放成功，另一方读到已释放且不报错；
// 子 Key 既不被重复扣，也不被重复退。
func TestTrackedTerminalSettlement_ReclaimRacingSettlementKeepsSubKeyConsistent(t *testing.T) {
	for i := range 8 {
		t.Run(fmt.Sprintf("round %d", i), func(t *testing.T) {
			resetTaskTerminalSettlement(t)
			acct := newSettleAccount(t, 534, 10_000, true)
			task := acct.task(t, "task_reclaim_race", model.TaskStatusSuccess, 80, true, true)
			task.PrivateData.BillingContext.PerCallBilling = true
			require.NoError(t, model.DB.Save(task).Error)
			acct.hold(t, task, common.GetTimestamp()-model.TokenQuotaHoldTimeoutSeconds-10)

			started := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				<-started
				_, err := model.ReclaimExpiredTokenQuotaHolds(common.GetTimestamp(), 200)
				assert.NoError(t, err)
			})
			wg.Go(func() {
				<-started
				SettleTrackedTerminalTask(context.Background(), &mockAdaptor{}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})
			})
			close(started)
			wg.Wait()

			ledger := terminalLedgerOf(t, task)
			assert.Equal(t, model.BillingStateApplied, ledger.State)
			assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "the wallet keeps the reserved charge")
			// 先结算：释放留下 80，余额 20000；先回收：回补 80，余额 20080。此外没有第三种结果。
			remain := getTokenRemainQuota(t, acct.tokenID)
			assert.Contains(t, []int{20_000, 20_080}, remain, "the sub-key is neither charged nor credited twice")
			status, _ := holdReleaseState(t, task.TaskID)
			assert.Equal(t, model.TokenQuotaHoldStatusReleased, status)
			assert.True(t, taskReceiptOf(t, task).Settlement.Final)
		})
	}
}

// F11：日志库不可用。结算完成，回执 final=true，两个阶段条目仍在，log_id 为空。
func TestTrackedTerminalSettlement_LogWriteFailureKeepsItFinal(t *testing.T) {
	resetTaskTerminalSettlement(t)
	injectTableWriteFailure(t, "create", "logs")
	acct := newSettleAccount(t, 532, 10_000, false)
	task := acct.task(t, "task_log_failure", model.TaskStatusSuccess, 50, true, false)
	SettleTrackedTerminalTask(context.Background(), &mockAdaptor{adjustReturn: 80}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})

	assert.Equal(t, acct.wallet-30, getUserQuota(t, acct.userID))
	receipt := taskReceiptOf(t, task)
	assert.Equal(t, ReceiptStateSettled, receipt.Settlement.State)
	assert.True(t, receipt.Settlement.Final)
	require.Len(t, receipt.Entries, 2, "the ledger plan, not a log, says which stages happened")
	assert.Equal(t, task.TaskID+"#submit", receipt.Entries[0].EntryID)
	assert.Equal(t, 50, receipt.Entries[0].Quota)
	assert.Nil(t, receipt.Entries[0].LogID)
	assert.Equal(t, task.TaskID+"#settle", receipt.Entries[1].EntryID)
	assert.Equal(t, "consume", receipt.Entries[1].Type)
	assert.Equal(t, 30, receipt.Entries[1].Quota)
	assert.Nil(t, receipt.Entries[1].LogID)
	assert.Equal(t, receipt.Settlement.SettledAt, receipt.Entries[1].CreatedAt)
}

// F12：hold 记录过保留期被清理。回执 hold.status=absent，final 只看台账。
func TestTrackedTerminalSettlement_HoldRecordRemovedAfterRetention(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 533, 10_000, true)
	task := acct.task(t, "task_hold_removed", model.TaskStatusSuccess, 50, true, true)
	task.PrivateData.BillingContext.PerCallBilling = true
	require.NoError(t, model.DB.Save(task).Error)
	acct.hold(t, task, common.GetTimestamp())
	SettleTrackedTerminalTask(context.Background(), &mockAdaptor{}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})
	require.NoError(t, model.DB.Where("hold_id = ?", task.TaskID).Delete(&model.TokenQuotaHold{}).Error)

	receipt := taskReceiptOf(t, task)
	assert.Equal(t, ReceiptHoldAbsent, receipt.Hold.Status)
	assert.True(t, receipt.Settlement.Final)
	assert.Equal(t, ReceiptStateSettled, receipt.Settlement.State)
}

// C24：批量失败（任务 ID 为空、渠道信息读取失败）原先既不退款也不记日志。
// 带跟踪标记的任务建台账行并走同一条终态收尾；不带标记的任务保持原样。
func TestFailTasksByBulkUpdate_SettlesTrackedTasksAndLeavesLegacyTasks(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 540, 10_000, false)
	tracked := acct.task(t, "task_bulk_tracked", model.TaskStatusInProgress, 50, true, false)
	// 批量失败的任务还没有拿到过轮询结果，没有 fail reason。
	tracked.FailReason = ""
	legacy := acct.task(t, "task_bulk_legacy", model.TaskStatusInProgress, 50, false, false)
	failed, err := failTasksByBulkUpdate(context.Background(), []*model.Task{tracked, legacy},
		map[string]any{"fail_reason": "channel unavailable", "status": "FAILURE", "progress": "100%"})
	require.NoError(t, err)
	require.Len(t, failed, 2)

	assert.Equal(t, model.TaskStatus(model.TaskStatusFailure), tracked.Status)
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the tracked task is refunded once")
	assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, tracked).State)
	receipt := taskReceiptOf(t, tracked)
	assert.Equal(t, ReceiptStateRefunded, receipt.Settlement.State)
	assert.True(t, receipt.Settlement.Final)
	refundLogs := taskBillingLogs(t, tracked)
	require.Len(t, refundLogs, 1)
	assert.Equal(t, taskTerminalBulkFailRefundReason, logOtherMap(refundLogs[0])["reason"], "the refund log says why")
	// 存量任务：保持现状（不退款、无日志），回执如实显示未结清。
	var reloaded model.Task
	require.NoError(t, model.DB.Where("id = ?", legacy.ID).First(&reloaded).Error)
	assert.Equal(t, model.TaskStatus(model.TaskStatusFailure), reloaded.Status)
	assert.Equal(t, ReceiptStateLegacyDerived, taskReceiptOf(t, &reloaded).Settlement.State)
	assert.False(t, taskReceiptOf(t, &reloaded).Settlement.Final)
	assert.Contains(t, taskReceiptOf(t, &reloaded).Warnings, ReceiptWarnFailedTaskQuotaRetained)
}

// C24 的轮询入口：上游任务 ID 为空的任务被批量置 FAILURE，带标记的经台账退款。
func TestRunTaskPollingOnce_NullTaskIdFailsTrackedTaskThroughLedger(t *testing.T) {
	resetTaskTerminalSettlement(t)
	withPollAdaptor(t, &settlePollAdaptor{status: model.TaskStatusInProgress})
	// 轮询窗口只在进程启动时从环境变量读取；测试进程里要显式给值。
	previousLimit := constant.TaskQueryLimit
	constant.TaskQueryLimit = 1000
	t.Cleanup(func() { constant.TaskQueryLimit = previousLimit })
	acct := newSettleAccount(t, 541, 10_000, false)
	acct.pollingChannel(t)
	task := acct.task(t, "task_null_upstream", model.TaskStatusInProgress, 50, true, false)
	// 旧数据没有 UpstreamTaskID 时 TaskID 本身就是上游 ID：两者都为空才算「任务 ID 为空」。
	task.TaskID, task.PrivateData.UpstreamTaskID = "", ""
	// 共享轮询器只认渠道类型的数字串平台；命名别名 kling 只进超时扫描。
	task.Platform = constant.TaskPlatform(strconv.Itoa(constant.ChannelTypeKling))
	require.NoError(t, model.DB.Save(task).Error)

	summary := RunTaskPollingOnce(context.Background(), nil)

	assert.Equal(t, 1, summary.NullTasksFailed)
	var reloaded model.Task
	require.NoError(t, model.DB.Where("id = ?", task.ID).First(&reloaded).Error)
	assert.Equal(t, model.TaskStatus(model.TaskStatusFailure), reloaded.Status)
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
	assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, &reloaded).State)
}

// 建行失败则本轮不推进终态：轮询、超时扫描和批量失败三条路径都一样。
func TestTrackedTerminalTransition_WaitsForItsLedgerRow(t *testing.T) {
	t.Run("poll leaves the task non-terminal", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		withPollAdaptor(t, &settlePollAdaptor{status: model.TaskStatusFailure})
		acct := newSettleAccount(t, 550, 10_000, false)
		acct.pollingChannel(t)
		task := acct.task(t, "task_no_row_poll", model.TaskStatusInProgress, 50, true, false)
		task.Platform, task.Action = constant.TaskPlatform("kling"), constant.TaskActionImageToVideo
		task.PrivateData.UpstreamTaskID = "up-no-row"
		require.NoError(t, model.DB.Save(task).Error)
		injectTableWriteFailure(t, "create", "task_billing_ledgers")

		require.NoError(t, UpdateVideoTasks(context.Background(), task.Platform,
			map[int][]string{acct.channelID: {"up-no-row"}}, map[string]*model.Task{"up-no-row": task}))

		var reloaded model.Task
		require.NoError(t, model.DB.Where("id = ?", task.ID).First(&reloaded).Error)
		assert.Equal(t, model.TaskStatus(model.TaskStatusInProgress), reloaded.Status, "no terminal status without the ledger row")
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		assert.Zero(t, countLogs(t))
	})

	t.Run("bulk failure leaves the task alone", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 551, 10_000, false)
		task := acct.task(t, "task_no_row_bulk", model.TaskStatusInProgress, 50, true, false)
		injectTableWriteFailure(t, "create", "task_billing_ledgers")

		failed, err := failTasksByBulkUpdate(context.Background(), []*model.Task{task},
			map[string]any{"status": "FAILURE", "progress": "100%"})
		require.NoError(t, err)
		assert.Empty(t, failed)
		var reloaded model.Task
		require.NoError(t, model.DB.Where("id = ?", task.ID).First(&reloaded).Error)
		assert.Equal(t, model.TaskStatus(model.TaskStatusInProgress), reloaded.Status)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
	})

	t.Run("timeout sweep leaves the task unfinished", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 552, 10_000, false)
		previousTimeout := constant.TaskTimeoutMinutes
		constant.TaskTimeoutMinutes = 1
		t.Cleanup(func() { constant.TaskTimeoutMinutes = previousTimeout })
		task := acct.task(t, "task_no_row_timeout", model.TaskStatusInProgress, 50, true, false)
		task.Platform = constant.TaskPlatform("kling")
		require.NoError(t, model.DB.Save(task).Error)
		require.NoError(t, model.DB.Model(&model.Task{}).Where("id = ?", task.ID).
			Update("submit_time", time.Now().Unix()-int64(constant.TaskTimeoutMinutes)*60-60).Error)
		injectTableWriteFailure(t, "create", "task_billing_ledgers")

		sweepTimedOutTasks(context.Background())

		var reloaded model.Task
		require.NoError(t, model.DB.Where("id = ?", task.ID).First(&reloaded).Error)
		assert.Equal(t, model.TaskStatus(model.TaskStatusInProgress), reloaded.Status, "no terminal status without the ledger row")
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		ledger, err := model.GetTaskTerminalLedger(task.ID)
		require.NoError(t, err)
		assert.Nil(t, ledger)
	})

	t.Run("batch poll leaves the task non-terminal", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 553, 10_000, false)
		acct.pollingChannel(t)
		task := acct.task(t, "task_no_row_batch_poll", model.TaskStatusInProgress, 50, true, false)
		task.PrivateData.UpstreamTaskID = "up-no-row-batch"
		task.Platform = constant.TaskPlatform("kling")
		require.NoError(t, model.DB.Save(task).Error)
		injectTableWriteFailure(t, "create", "task_billing_ledgers")
		adaptor := &scriptedBatchPollingAdaptor{results: map[string]*BatchTaskResult{
			"up-no-row-batch": {TaskInfo: relaycommon.TaskInfo{TaskID: "up-no-row-batch", Status: string(model.TaskStatusFailure), Reason: "upstream failed"}},
		}}

		require.NoError(t, UpdateBatchTasks(context.Background(), adaptor,
			map[int][]string{acct.channelID: {"up-no-row-batch"}}, map[string]*model.Task{"up-no-row-batch": task}))

		var reloaded model.Task
		require.NoError(t, model.DB.Where("id = ?", task.ID).First(&reloaded).Error)
		assert.Equal(t, model.TaskStatus(model.TaskStatusInProgress), reloaded.Status, "no terminal status without the ledger row")
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		ledger, err := model.GetTaskTerminalLedger(task.ID)
		require.NoError(t, err)
		assert.Nil(t, ledger)
	})

	t.Run("poll failure cutoff leaves the task unfinished", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 554, 10_000, false)
		previousMax := constant.TaskPollMaxFailures
		constant.TaskPollMaxFailures = 1
		t.Cleanup(func() { constant.TaskPollMaxFailures = previousMax })
		task := acct.task(t, "task_no_row_poll_failure", model.TaskStatusInProgress, 50, true, false)
		injectTableWriteFailure(t, "create", "task_billing_ledgers")

		err := recordPollFailure(context.Background(), &mockAdaptor{}, task, task.Status, pollClassTransient, 500, "upstream unavailable")
		require.Error(t, err, "the failure cutoff cannot advance a tracked task without its ledger row")
		var reloaded model.Task
		require.NoError(t, model.DB.Where("id = ?", task.ID).First(&reloaded).Error)
		assert.Equal(t, model.TaskStatus(model.TaskStatusInProgress), reloaded.Status)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		ledger, err := model.GetTaskTerminalLedger(task.ID)
		require.NoError(t, err)
		assert.Nil(t, ledger)
	})
}

// C19：超时扫描把带标记的任务经台账退款一次。不带标记的任务照旧：豁免期之后的旧任务
// 走原路径退款，豁免期之前的旧任务不退款，两者都不产生台账行。
func TestSweepTimedOutTasks_SettlesTrackedTaskThroughLedger(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 560, 10_000, false)
	previousTimeout := constant.TaskTimeoutMinutes
	constant.TaskTimeoutMinutes = 1
	t.Cleanup(func() { constant.TaskTimeoutMinutes = previousTimeout })
	timedOut := time.Now().Unix() - int64(constant.TaskTimeoutMinutes)*60 - 60
	tracked := acct.task(t, "task_timeout_tracked", model.TaskStatusInProgress, 50, true, false)
	legacy := acct.task(t, "task_timeout_legacy", model.TaskStatusInProgress, 50, false, false)
	waived := acct.task(t, "task_timeout_waived", model.TaskStatusInProgress, 50, false, false)
	for _, task := range []*model.Task{tracked, legacy, waived} {
		// 超时扫描的 SQL 带平台允许列表；空平台不在其中。
		task.Platform = constant.TaskPlatform("kling")
		require.NoError(t, model.DB.Save(task).Error)
		require.NoError(t, model.DB.Model(&model.Task{}).Where("id = ?", task.ID).Update("submit_time", timedOut).Error)
	}
	require.NoError(t, model.DB.Model(&model.Task{}).Where("id = ?", waived.ID).Update("submit_time", model.TaskRefundLegacyCutoff-60).Error)

	sweepTimedOutTasks(context.Background())

	var reloadedTracked, reloadedLegacy, reloadedWaived model.Task
	require.NoError(t, model.DB.First(&reloadedTracked, tracked.ID).Error)
	require.NoError(t, model.DB.First(&reloadedLegacy, legacy.ID).Error)
	require.NoError(t, model.DB.First(&reloadedWaived, waived.ID).Error)
	for _, reloaded := range []*model.Task{&reloadedTracked, &reloadedLegacy, &reloadedWaived} {
		assert.Equal(t, model.TaskStatus(model.TaskStatusFailure), reloaded.Status)
	}
	assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, &reloadedTracked).State)
	trackedReceipt := taskReceiptOf(t, &reloadedTracked)
	assert.True(t, trackedReceipt.Settlement.Final)
	assert.Equal(t, ReceiptStateRefunded, trackedReceipt.Settlement.State)
	require.Len(t, trackedReceipt.Entries, 2)
	assert.Equal(t, []string{tracked.TaskID + "#submit", tracked.TaskID + "#refund"}, receiptEntryIDs(trackedReceipt))
	// 豁免期之后的旧任务由原路径退款（各退 50）；豁免期之前的旧任务不退款。
	assert.Equal(t, acct.wallet+100, getUserQuota(t, acct.userID))
	assert.Zero(t, reloadedWaived.Quota, "a waived task has its refundable quota cleared")
	waivedLedger, err := model.GetTaskTerminalLedger(reloadedWaived.ID)
	require.NoError(t, err)
	assert.Nil(t, waivedLedger, "the sweep never creates a ledger row for an untracked task")
	waivedReceipt := taskReceiptOf(t, &reloadedWaived)
	assert.Equal(t, ReceiptStateLegacyDerived, waivedReceipt.Settlement.State)
	assert.Contains(t, waivedReceipt.Warnings, ReceiptWarnRefundWaivedLegacy, "the waiver warning survives the sweep clearing the quota")

	sweepTimedOutTasks(context.Background())
	assert.Equal(t, acct.wallet+100, getUserQuota(t, acct.userID), "a second sweep moves no money")
}

// C20：轮询连续失败达到上限时，带标记的任务经台账退款一次，回执 final。
func TestPollFailureCutoff_SettlesTrackedTaskThroughLedger(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 561, 10_000, false)
	previousMax := constant.TaskPollMaxFailures
	constant.TaskPollMaxFailures = 2
	t.Cleanup(func() { constant.TaskPollMaxFailures = previousMax })
	task := acct.task(t, "task_poll_failures", model.TaskStatusInProgress, 50, true, false)

	require.NoError(t, recordPollFailure(context.Background(), &mockAdaptor{}, task, task.Status, pollClassTransient, 500, "upstream unavailable"))
	var first model.Task
	require.NoError(t, model.DB.Where("id = ?", task.ID).First(&first).Error)
	assert.Equal(t, model.TaskStatus(model.TaskStatusInProgress), first.Status, "below the cutoff the task keeps polling")
	assert.Equal(t, 1, first.PrivateData.PollFailures)
	assert.Nil(t, terminalLedgerOrNil(t, task))

	require.NoError(t, recordPollFailure(context.Background(), &mockAdaptor{}, task, task.Status, pollClassTransient, 500, "upstream unavailable"))
	var reloaded model.Task
	require.NoError(t, model.DB.Where("id = ?", task.ID).First(&reloaded).Error)
	assert.Equal(t, model.TaskStatus(model.TaskStatusFailure), reloaded.Status)
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "refunded once through the ledger")
	assert.Zero(t, getTaskQuota(t, task.ID))
	ledger := terminalLedgerOf(t, task)
	assert.Equal(t, model.BillingStateApplied, ledger.State)
	receipt := taskReceiptOf(t, &reloaded)
	assert.Equal(t, ReceiptStateRefunded, receipt.Settlement.State)
	assert.True(t, receipt.Settlement.Final)

	// 迟到的又一次轮询失败（重复终态回调）：任务已是 FAILURE，收尾经已 applied 的台账，不再动钱。
	require.NoError(t, recordPollFailure(context.Background(), &mockAdaptor{}, task, model.TaskStatusFailure, pollClassTransient, 500, "upstream unavailable"))
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "a later pass does not refund again")
	assert.Equal(t, int64(1), countLogs(t), "still one refund log")
	assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, task).State)
}

func terminalLedgerOrNil(t *testing.T, task *model.Task) *model.TaskBillingLedger {
	t.Helper()
	ledger, err := model.GetTaskTerminalLedger(task.ID)
	require.NoError(t, err)
	return ledger
}

// 轮询把带标记的任务推到终态：整行写回之后跟踪标记仍在，结算经台账完成（C11、C23）。
func TestTrackedTerminalTransition_KeepsMarkerAndSettlesThroughLedger(t *testing.T) {
	resetTaskTerminalSettlement(t)
	withPollAdaptor(t, &settlePollAdaptor{status: model.TaskStatusFailure})
	acct := newSettleAccount(t, 561, 10_000, false)
	acct.pollingChannel(t)
	task := acct.task(t, "task_poll_terminal", model.TaskStatusInProgress, 50, true, false)
	task.Platform, task.Action = constant.TaskPlatform("kling"), constant.TaskActionImageToVideo
	task.PrivateData.UpstreamTaskID = "up-terminal"
	require.NoError(t, model.DB.Save(task).Error)

	require.NoError(t, UpdateVideoTasks(context.Background(), task.Platform,
		map[int][]string{acct.channelID: {"up-terminal"}}, map[string]*model.Task{"up-terminal": task}))

	var reloaded model.Task
	require.NoError(t, model.DB.First(&reloaded, task.ID).Error)
	assert.Equal(t, model.TaskStatus(model.TaskStatusFailure), reloaded.Status)
	assert.True(t, reloaded.TracksSettlement(), "the whole-row terminal write keeps the marker")
	assert.Equal(t, model.TaskSettlementVersion, reloaded.PrivateData.SettlementVersion)
	assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, &reloaded).State)
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
}

// C23：客户端查询触发的实时拉取会整行写回任务。终态前后的写回都不能丢标记。
func TestSettlementVersion_SurvivesWholeRowWriteBack(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 562, 10_000, false)
	task := acct.task(t, "task_marker", model.TaskStatusInProgress, 50, true, false)

	// 非终态的整行写回（进度更新）。
	reloaded, exists, err := model.GetByTaskId(acct.userID, task.TaskID)
	require.NoError(t, err)
	require.True(t, exists)
	from := reloaded.Status
	reloaded.Progress, reloaded.PrivateData.PollFailures = "40%", 1
	won, err := reloaded.UpdateWithStatus(from)
	require.NoError(t, err)
	require.True(t, won)
	reloaded, _, err = model.GetByTaskId(acct.userID, task.TaskID)
	require.NoError(t, err)
	assert.Equal(t, model.TaskSettlementVersion, reloaded.PrivateData.SettlementVersion)
	assert.Equal(t, 1, reloaded.PrivateData.PollFailures)

	// 终态的整行写回。
	reloaded.Status = model.TaskStatusFailure
	won, err = reloaded.UpdateWithStatus(from)
	require.NoError(t, err)
	require.True(t, won)
	reloaded, _, err = model.GetByTaskId(acct.userID, task.TaskID)
	require.NoError(t, err)
	assert.True(t, reloaded.TracksSettlement())

	// 一个只带标记的 private_data 不能被当成空值丢掉。
	value, err := (model.TaskPrivateData{SettlementVersion: model.TaskSettlementVersion}).Value()
	require.NoError(t, err)
	assert.Equal(t, `{"settlement_version":1}`, value)
}

// 提交即终态（C25）：台账行在任务行落库的同一事务里建好，提交请求结算完把它置 applied；
// 结算失败直接转人工。
func TestCompleteSubmitStageSettlement_RecordsTheSubmitOutcome(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 570, 10_000, false)

	t.Run("settled at submit is final at once", func(t *testing.T) {
		task := &model.Task{
			TaskID: "task_submit_ok", UserId: acct.userID, ChannelId: acct.channelID, Quota: 7,
			Status: model.TaskStatusSuccess, Progress: "100%", Group: "default",
			PrivateData: model.TaskPrivateData{SettlementVersion: model.TaskSettlementVersion, SubmitRequestId: "req-submit-ok"},
			Data:        json.RawMessage(`{}`),
		}
		require.NoError(t, task.Insert())
		ledger := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStatePending, ledger.State, "the row exists before the request settles")
		plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalPhaseSubmit, plan.Phase)

		CompleteSubmitStageSettlement(task, 20, nil)

		receipt := taskReceiptOf(t, task)
		assert.Equal(t, ReceiptStatePartialRefunded, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, ReceiptKindPartialRefund, receipt.Settlement.Kind)
		assert.Equal(t, 20, quotaValue(receipt.Settlement.PreQuota))
		assert.Equal(t, 13, quotaValue(receipt.Settlement.RefundQuota))
		assert.Equal(t, 7, quotaValue(receipt.Settlement.NetChargedQuota))
	})

	t.Run("a failed submit settlement goes to review", func(t *testing.T) {
		alerts := captureSysErrors(t)
		task := &model.Task{
			TaskID: "task_submit_failed", UserId: acct.userID, ChannelId: acct.channelID, Quota: 0,
			Status: model.TaskStatusFailure, Group: "default",
			PrivateData: model.TaskPrivateData{SettlementVersion: model.TaskSettlementVersion},
		}
		require.NoError(t, task.Insert())

		CompleteSubmitStageSettlement(task, 30, errors.New("settle failed"))

		receipt := taskReceiptOf(t, task)
		assert.Equal(t, ReceiptStateManualReview, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
		assert.Equal(t, model.TaskTerminalReasonSubmitSettlementFailed, receipt.Settlement.Reason)
		assert.Contains(t, alerts.String(), "task_settlement_manual_review:")
	})

	t.Run("a non terminal or untracked task stores no row", func(t *testing.T) {
		running := &model.Task{TaskID: "task_submit_running", UserId: acct.userID, Status: model.TaskStatusNotStart,
			PrivateData: model.TaskPrivateData{SettlementVersion: model.TaskSettlementVersion}}
		legacy := &model.Task{TaskID: "task_submit_legacy", UserId: acct.userID, Status: model.TaskStatusSuccess}
		require.NoError(t, running.Insert())
		require.NoError(t, legacy.Insert())
		for _, task := range []*model.Task{running, legacy} {
			ledger, err := model.GetTaskTerminalLedger(task.ID)
			require.NoError(t, err)
			assert.Nil(t, ledger)
		}
		CompleteSubmitStageSettlement(legacy, 1, nil)
		CompleteSubmitStageSettlement(running, 1, nil)
	})
}

// 存量任务：没有跟踪标记的任务不建台账行，回执是推导出来的参考值，永不 final（§2.10 第 15、18 条）。
func TestUntrackedTask_KeepsLegacySettlementAndDerivedReceipt(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 571, 10_000, false)
	task := acct.task(t, "task_legacy", model.TaskStatusFailure, 50, false, false)
	recordSubmitLogForSettleTest(t, task)

	before := taskReceiptOf(t, task)
	assert.Equal(t, ReceiptStateLegacyDerived, before.Settlement.State)
	assert.False(t, before.Settlement.Final)
	assert.False(t, before.Settlement.Authoritative)
	assert.Equal(t, 50, quotaValue(before.Settlement.PreQuota), "the reference pre-quota is the submit log")
	assert.Equal(t, ReceiptWarnFailedTaskQuotaRetained, before.Warnings[0])

	finalizeTerminalTask(context.Background(), &mockAdaptor{}, task, &relaycommon.TaskInfo{Status: model.TaskStatusFailure})

	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the legacy path refunds as before")
	ledger, err := model.GetTaskTerminalLedger(task.ID)
	require.NoError(t, err)
	assert.Nil(t, ledger, "the legacy path never touches the ledger")
	after := taskReceiptOf(t, task)
	assert.Equal(t, ReceiptStateLegacyDerived, after.Settlement.State)
	assert.False(t, after.Settlement.Final)
	assert.Equal(t, 50, quotaValue(after.Settlement.RefundQuota))
	assert.Equal(t, 0, quotaValue(after.Settlement.NetChargedQuota))
	assert.Equal(t, ReceiptKindRefund, after.Settlement.Kind)
	require.Len(t, after.Entries, 2)
	assert.Equal(t, task.TaskID+"#submit", after.Entries[0].EntryID)
	assert.Equal(t, task.TaskID+"#refund", after.Entries[1].EntryID)
}

// 存量任务的日志加起来对不上 tasks.quota 时，回执如实标注参考金额可能残缺（§9 第 7 条）。
func TestUntrackedTask_WarnsWhenAddressableLogsDoNotExplainTheQuota(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 638, 10_000, false)
	task := acct.task(t, "task_legacy_incomplete", model.TaskStatusSuccess, 80, false, false)
	other := model.NewLogOther()
	other.SetPublic("is_task", true)
	other.SetPublic("task_id", task.TaskID)
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		UserId: task.UserId, CreatedAt: task.SubmitTime, Type: model.LogTypeConsume,
		ModelName: "test-model", Quota: 50, RequestId: task.PrivateData.SubmitRequestId, Other: other.JSONString(),
	}).Error)

	receipt := taskReceiptOf(t, task)
	assert.Equal(t, ReceiptStateLegacyDerived, receipt.Settlement.State)
	assert.Contains(t, receipt.Warnings, ReceiptWarnLegacyLogsIncomplete, "submit 50 but the task quota is 80: the settlement log is missing")
}

// 没到终态的带标记任务：回执 not_terminal，受限子 Key 的在途预占仍是 active（C06）。
func TestTrackedRunningTask_ReceiptIsNotTerminal(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 572, 10_000, true)
	task := acct.task(t, "task_running", model.TaskStatusInProgress, 80, true, true)
	acct.hold(t, task, common.GetTimestamp())

	receipt := taskReceiptOf(t, task)
	assert.Equal(t, ReceiptStateNotTerminal, receipt.Settlement.State)
	assert.False(t, receipt.Settlement.Final)
	assert.True(t, receipt.Settlement.Authoritative)
	assert.Equal(t, 80, quotaValue(receipt.Settlement.PreQuota))
	assert.Nil(t, receipt.Settlement.NetChargedQuota)
	assert.Equal(t, ReceiptHoldActive, receipt.Hold.Status)
	assert.False(t, ReceiptIsTerminal(receipt))
}

// 待处理的 manual_review 行会按固定 key 周期性提醒；数量变化时立即提醒。
func TestTaskSettlementSweep_ReviewDigestAlert(t *testing.T) {
	resetTaskTerminalSettlement(t)
	alerts := captureSysErrors(t)
	acct := newSettleAccount(t, 573, 10_000, false)
	task := acct.task(t, "task_digest", model.TaskStatusFailure, 50, true, false)
	ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
	require.NoError(t, err)
	_, err = model.SendTaskTerminalLedgerToReview(ledger.ID, model.TaskTerminalReasonUsageResultLost, []string{model.BillingStatePending},
		newTrackedTerminalPlan(task), common.GetTimestamp())
	require.NoError(t, err)

	start := common.GetTimestamp()
	require.NoError(t, alertPendingTaskTerminalReviews(start))
	assert.Equal(t, 1, bytes.Count(alerts.Bytes(), []byte("task_settlement_review_pending: count=1")))
	require.NoError(t, alertPendingTaskTerminalReviews(start+60))
	assert.Equal(t, 1, bytes.Count(alerts.Bytes(), []byte("task_settlement_review_pending:")), "no repeat inside the digest interval")
	require.NoError(t, alertPendingTaskTerminalReviews(start+taskTerminalReviewDigestSeconds))
	assert.Equal(t, 2, bytes.Count(alerts.Bytes(), []byte("task_settlement_review_pending:")), "repeat after the digest interval")
}

// 方案一经写入就以它为准。执行前任务行上的额度已经和方案记下的预扣额不同，说明有别的路径
// 动过这笔钱：不凭方案动钱，转人工核对。
func TestTrackedTerminalSettlement_PlanIsNotExecutedWhenTheTaskQuotaChanged(t *testing.T) {
	resetTaskTerminalSettlement(t)
	alerts := captureSysErrors(t)
	failure := injectTableWriteFailure(t, "update", "users", "quota")
	acct := newSettleAccount(t, 581, 10_000, false)
	task := acct.task(t, "task_plan_quota_changed", model.TaskStatusFailure, 50, true, false)
	SettleTrackedTerminalFailure(context.Background(), task, "upstream failed")
	ledger := terminalLedgerOf(t, task)
	require.Equal(t, model.BillingStatePending, ledger.State)

	// 第一次资金步骤报错之后，任务行上的额度被别的路径改了（人工，或回滚窗口里的旧版本）。
	// 再次到达的终态回调沿用台账里的方案，不改写它；执行前发现额度对不上，转人工。
	failure.disable()
	require.NoError(t, model.DB.Model(&model.Task{}).Where("id = ?", task.ID).Update("quota", 70).Error)
	var reloaded model.Task
	require.NoError(t, model.DB.Omit("data").First(&reloaded, task.ID).Error)
	SettleTrackedTerminalFailure(context.Background(), &reloaded, "a different reason")

	assert.Equal(t, model.BillingStateManualReview, terminalLedgerOf(t, task).State)
	start := common.GetTimestamp()
	ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1, start-1)

	summary, err := RunTaskSettlementSweepOnce(context.Background(), start)
	require.NoError(t, err)
	assert.Zero(t, summary.SentToReview, "the row is already in review")
	assert.Zero(t, summary.Applied)
	assert.Equal(t, model.BillingStateManualReview, terminalLedgerOf(t, task).State)
	assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "no money moves on the strength of a plan that no longer describes the task")
	receipt := taskReceiptOf(t, &reloaded)
	assert.Equal(t, model.TaskTerminalReasonPlanQuotaMismatch, receipt.Settlement.Reason)
	assert.False(t, receipt.Settlement.Final)
	assert.Contains(t, alerts.String(), "task_settlement_manual_review:")
	assert.Zero(t, countLogs(t))
}

// 钱已经动完，台账却没能置 applied：行停在 applying，宽限期之后转人工，扫描不会再动一次钱。
func TestTrackedTerminalSettlement_LedgerFinishFailureIsNotReplayed(t *testing.T) {
	resetTaskTerminalSettlement(t)
	alerts := captureSysErrors(t)
	// 只让「置 applied」这一次更新失败：它恰好写 state、billing_snapshot、last_error、updated_at 四列。
	failure := injectTableWriteFailure(t, "update", "task_billing_ledgers", "state", "billing_snapshot", "last_error", "updated_at")
	acct := newSettleAccount(t, 582, 10_000, false)
	task := acct.task(t, "task_ledger_finish", model.TaskStatusFailure, 50, true, false)
	SettleTrackedTerminalFailure(context.Background(), task, "upstream failed")

	assert.Equal(t, int32(1), atomic.LoadInt32(&failure.hits), "the finish was attempted")
	assert.Equal(t, model.BillingStateApplying, terminalLedgerOf(t, task).State)
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the refund happened once")
	fresh := taskReceiptOf(t, task)
	assert.Equal(t, ReceiptStatePending, fresh.Settlement.State, "inside the grace period the row only reads as not final")
	assert.False(t, fresh.Settlement.Final)

	failure.disable()
	stuck, err := RunTaskSettlementSweepOnce(context.Background(), common.GetTimestamp()+taskTerminalApplyingGraceSeconds+1)
	require.NoError(t, err)
	assert.Equal(t, 1, stuck.StaleApplying)
	assert.Equal(t, 1, stuck.SentToReview)
	assert.Equal(t, model.BillingStateManualReview, terminalLedgerOf(t, task).State)
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the sweep never repeats the refund")
	assert.Equal(t, model.TaskTerminalReasonApplyingStuck, taskReceiptOf(t, task).Settlement.Reason)
	assert.Contains(t, alerts.String(), "task_settlement_manual_review:")
}

// 复审返工：manual_review 的 funds_untouched 只在「能证明没动钱且扫描能执行」时接受；
// 批量失败不碰终态任务；扫描上限共享、数据库错误不算转人工（B1、B2、应修 7、8、11）。
func TestManualReviewReviewReasons_FundsUntouched(t *testing.T) {
	ctx := context.Background()

	t.Run("B1 funds_moved_writeback_incomplete is refused and never replayed", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		alerts := captureSysErrors(t)
		failure := injectTableWriteFailure(t, "update", "tasks", "quota")
		acct := newSettleAccount(t, 601, 10_000, false)
		task := acct.task(t, "task_b1_refund_probe", model.TaskStatusFailure, 50, true, false)
		SettleTrackedTerminalFailure(ctx, task, "upstream failed")
		failure.disable()
		ledger := terminalLedgerOf(t, task)
		require.Equal(t, model.BillingStateManualReview, ledger.State)
		require.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the refund moved the wallet")

		// 复审探针：钱包已经从 10000 变成 10050，操作者却报「资金没动」。
		_, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0,
			&model.TaskTerminalManualResolution{Decision: model.TaskTerminalReviewDecisionFundsUntouched, Note: "operator checked"}, common.GetTimestamp())
		require.ErrorIs(t, err, model.ErrTaskTerminalFundingAlreadyMoved)
		stored, err := model.GetTaskTerminalLedgerByID(ledger.ID)
		require.NoError(t, err)
		require.Equal(t, model.BillingStateManualReview, stored.State, "the refused resolution changes nothing")

		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1, start-1)
		for _, elapsed := range []int64{0, 60, 120, 180, 240} {
			summary, err := RunTaskSettlementSweepOnce(ctx, start+elapsed)
			require.NoError(t, err)
			assert.Zero(t, summary.Applied+summary.Reconciled, "sweep at +%d", elapsed)
		}
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the wallet is never credited twice")
		assert.Equal(t, 50, getTaskQuota(t, task.ID), "the write-back never landed; only the wallet reflects the refund")

		// 资金已动只能按 funds_handled 收口。
		resolved, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsHandled, 0, nil, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, resolved)
		final := taskReceiptOf(t, task)
		assert.True(t, final.Settlement.Final)
		assert.Equal(t, ReceiptStateRefunded, final.Settlement.State)
		assert.Contains(t, alerts.String(), "reason="+model.TaskTerminalReasonWritebackIncomplete+" attempts=1")
	})

	t.Run("B2 rollback_window_unverified derives a refund plan and keeps the resolution", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 602, 10_000, false)
		task := acct.task(t, "task_b2_rollback", model.TaskStatusFailure, 50, false, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		require.Equal(t, 1, summary.SentToReview)
		require.Equal(t, model.TaskTerminalReasonRollbackUnverified, taskReceiptOf(t, task).Settlement.Reason)

		resolution := &model.TaskTerminalManualResolution{Decision: model.TaskTerminalReviewDecisionFundsUntouched,
			Note: "wallet untouched", AdminID: 1, ResolvedAt: start}
		ok, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, resolution, start+1)
		require.NoError(t, err)
		require.True(t, ok)
		back := terminalLedgerOf(t, task)
		require.Equal(t, model.BillingStatePending, back.State)
		plan, err := model.DecodeTaskTerminalPlan(back.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalKindRefund, plan.Kind, "an executable plan is persisted instead of an empty row")
		assert.Equal(t, 50, plan.PreQuota)
		assert.Equal(t, 0, plan.FinalQuota)
		assert.Equal(t, model.TaskTerminalFundingStepNotMoved, plan.FundingStep)
		require.NotNil(t, plan.ManualResolution)
		assert.Equal(t, "wallet untouched", plan.ManualResolution.Note)
		assert.Empty(t, plan.ReviewReason)

		summary, err = RunTaskSettlementSweepOnce(ctx, start+2)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
		assert.Equal(t, 0, getTaskQuota(t, task.ID))
		assert.Equal(t, int64(1), countLogs(t))
		final := terminalLedgerOf(t, task)
		require.Equal(t, model.BillingStateApplied, final.State)
		settled, err := model.DecodeTaskTerminalPlan(final.BillingSnapshot)
		require.NoError(t, err)
		require.NotNil(t, settled.ManualResolution, "the execution does not drop the manual resolution")
		assert.Equal(t, "wallet untouched", settled.ManualResolution.Note)
		assert.Equal(t, ReceiptStateRefunded, taskReceiptOf(t, task).Settlement.State)
	})

	t.Run("B2 usage_result_lost is refused instead of looping back to review", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		alerts := captureSysErrors(t)
		acct := newSettleAccount(t, 603, 10_000, false)
		task := acct.task(t, "task_b2_usage_lost", model.TaskStatusSuccess, 50, true, false)
		task.PrivateData.BillingContext.TieredSnapshot = tieredSnapshotOf(settleTieredExpression, nil)
		require.NoError(t, model.DB.Save(task).Error)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		require.Equal(t, 1, summary.SentToReview)
		require.Equal(t, model.TaskTerminalReasonUsageResultLost, taskReceiptOf(t, task).Settlement.Reason)

		_, err = model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, start+1)
		require.ErrorIs(t, err, model.ErrTaskTerminalSweepCannotExecute)
		stored, err := model.GetTaskTerminalLedgerByID(ledger.ID)
		require.NoError(t, err)
		assert.Equal(t, model.BillingStateManualReview, stored.State)
		assert.Equal(t, model.TaskTerminalReasonUsageResultLost, taskReceiptOf(t, task).Settlement.Reason, "the reason stays intact")
		_, err = RunTaskSettlementSweepOnce(ctx, start+2)
		require.NoError(t, err)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		assert.Equal(t, 1, bytes.Count(alerts.Bytes(), []byte("reason="+model.TaskTerminalReasonUsageResultLost)),
			"the sweep never re-alerts for a row already in review")
	})

	t.Run("B2 task_missing is refused", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 604, 10_000, false)
		task := acct.task(t, "task_b2_missing", model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		require.NoError(t, model.DB.Unscoped().Delete(&model.Task{}, task.ID).Error)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		require.Equal(t, 1, summary.SentToReview)
		_, err = model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, start+1)
		require.ErrorIs(t, err, model.ErrTaskTerminalSweepCannotExecute)
		stored, err := model.GetTaskTerminalLedgerByID(ledger.ID)
		require.NoError(t, err)
		assert.Equal(t, model.BillingStateManualReview, stored.State)
	})

	t.Run("B2 plan_unreadable derives an executable refund plan", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 605, 10_000, false)
		task := acct.task(t, "task_b2_corrupt", model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		require.NoError(t, model.DB.Model(&model.TaskBillingLedger{}).Where("id = ?", ledger.ID).Update("billing_snapshot", []byte("{not json")).Error)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		require.Equal(t, 1, summary.SentToReview)
		require.Equal(t, model.TaskTerminalReasonPlanUnreadable, taskReceiptOf(t, task).Settlement.Reason)

		ok, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, start+1)
		require.NoError(t, err)
		require.True(t, ok)
		summary, err = RunTaskSettlementSweepOnce(ctx, start+2)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
		assert.Equal(t, 0, getTaskQuota(t, task.ID))
		assert.True(t, taskReceiptOf(t, task).Settlement.Final)
	})

	t.Run("B2 a corrupt snapshot on a stuck applying row reaches review and can be resolved", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 608, 10_000, false)
		task := acct.task(t, "task_b2_corrupt_stuck", model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		claimed, err := model.ClaimTaskTerminalLedger(ledger.ID, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, claimed)
		require.NoError(t, model.DB.Model(&model.TaskBillingLedger{}).Where("id = ?", ledger.ID).Update("billing_snapshot", []byte("{not json")).Error)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalApplyingGraceSeconds-60, start-taskTerminalApplyingGraceSeconds-60)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.StaleApplying)
		assert.Equal(t, 1, summary.SentToReview)
		stored := terminalLedgerOf(t, task)
		require.Equal(t, model.BillingStateManualReview, stored.State, "a corrupt row must not stay applying forever")
		decoded, err := model.DecodeTaskTerminalPlan(stored.BillingSnapshot)
		require.NoError(t, err, "the review row carries a readable document")
		assert.Equal(t, model.TaskTerminalReasonApplyingStuck, decoded.ReviewReason)

		ok, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, start+1)
		require.NoError(t, err)
		require.True(t, ok)
		summary, err = RunTaskSettlementSweepOnce(ctx, start+2)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
	})

	t.Run("B2 plan_quota_mismatch realigns the plan to the task row", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		alerts := captureSysErrors(t)
		acct := newSettleAccount(t, 606, 10_000, false)
		task := acct.task(t, "task_b2_mismatch", model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		written, err := model.WriteTaskTerminalPlan(ledger.ID, trackedTerminalRefundPlan(task, "upstream failed"))
		require.NoError(t, err)
		require.True(t, written)
		// 任务行上的额度被别的路径改成 90（预扣被补扣过）：方案还停在 50。钱包相应多扣 40 使账自洽。
		require.NoError(t, model.DB.Model(&model.Task{}).Where("id = ?", task.ID).Update("quota", 90).Error)
		require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", acct.userID).Update("quota", acct.wallet-90).Error)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1, start-1)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		assert.Equal(t, model.TaskTerminalReasonPlanQuotaMismatch, taskReceiptOf(t, task).Settlement.Reason)
		assert.Equal(t, acct.wallet-90, getUserQuota(t, acct.userID))
		assert.Contains(t, alerts.String(), "reason="+model.TaskTerminalReasonPlanQuotaMismatch)

		ok, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, start+1)
		require.NoError(t, err)
		require.True(t, ok)
		realigned, err := model.DecodeTaskTerminalPlan(terminalLedgerOf(t, task).BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, 90, realigned.PreQuota)
		assert.Equal(t, 0, realigned.FinalQuota)
		summary, err = RunTaskSettlementSweepOnce(ctx, start+2)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "the 90 reserve is refunded in full")
		assert.Equal(t, 0, getTaskQuota(t, task.ID))
	})

	t.Run("B2 applying_stuck with a stored plan executes once after funds_untouched", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 607, 10_000, false)
		task := acct.task(t, "task_b2_stuck", model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		_, err = model.WriteTaskTerminalPlan(ledger.ID, trackedTerminalRefundPlan(task, "upstream failed"))
		require.NoError(t, err)
		claimed, err := model.ClaimTaskTerminalLedger(ledger.ID, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, claimed)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalApplyingGraceSeconds-60, start-taskTerminalApplyingGraceSeconds-60)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		require.Equal(t, 1, summary.StaleApplying)
		require.Equal(t, 1, summary.SentToReview)
		require.Equal(t, model.BillingStateManualReview, terminalLedgerOf(t, task).State)

		ok, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, start+1)
		require.NoError(t, err)
		require.True(t, ok)
		summary, err = RunTaskSettlementSweepOnce(ctx, start+2)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the stored plan runs once the operator confirmed nothing moved")
		assert.Equal(t, 2, terminalLedgerOf(t, task).AttemptCount, "the fencing counter keeps counting across attempts")
	})
}

// 应修 7：批量失败只改还没到终态的任务；CAS 输掉的任务不按失败结算。
func TestFailTasksByBulkUpdate_LeavesTerminalTasksAlone(t *testing.T) {
	ctx := context.Background()

	t.Run("a task that reached SUCCESS concurrently is not overwritten or refunded", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 611, 10_000, false)
		// 轮询器已经把任务置 SUCCESS 并结清；批量失败手里还是它在内存里的旧副本。
		success := acct.task(t, "task_bulk_success", model.TaskStatusSuccess, 50, true, false)
		SettleTrackedTerminalTask(ctx, &mockAdaptor{adjustReturn: 50}, success, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})
		staleCopy := *success
		staleCopy.Status = model.TaskStatusInProgress
		// 另一个 SUCCESS 任务的台账行还是 pending（轮询器赢了 CAS 但还没结清）。
		unsettled := acct.task(t, "task_bulk_success_pending", model.TaskStatusSuccess, 50, true, false)
		_, err := model.EnsureTaskTerminalLedger(unsettled.ID, 50)
		require.NoError(t, err)
		unsettledCopy := *unsettled
		unsettledCopy.Status = model.TaskStatusInProgress
		// 真正还在进行中的任务会被批量失败并退款。
		running := acct.task(t, "task_bulk_running", model.TaskStatusInProgress, 50, true, false)

		failed, err := failTasksByBulkUpdate(ctx, []*model.Task{&staleCopy, &unsettledCopy, running},
			map[string]any{"fail_reason": "channel unavailable", "status": "FAILURE", "progress": "100%"})
		require.NoError(t, err)
		require.Len(t, failed, 1)
		assert.Equal(t, running.ID, failed[0].ID)

		for _, task := range []*model.Task{success, unsettled} {
			row, err := model.GetTaskForSettlement(task.ID)
			require.NoError(t, err)
			require.NotNil(t, row)
			assert.Equal(t, model.TaskStatus(model.TaskStatusSuccess), row.Status, "a terminal task is never overwritten")
		}
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "only the running task was refunded")
		assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, success).State)
		assert.Equal(t, 50, getTaskQuota(t, success.ID), "the SUCCESS settlement stands")
		receipt := taskReceiptOf(t, success)
		assert.Equal(t, ReceiptStateSettled, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		// 还没结清的成功任务保持 pending，等它自己的轮询/扫描按成功结算，不按失败退款。
		assert.Equal(t, model.BillingStatePending, terminalLedgerOf(t, unsettled).State)
		assert.Equal(t, 50, getTaskQuota(t, unsettled.ID))
		assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, running).State)
		assert.Equal(t, 0, getTaskQuota(t, running.ID))
	})

	t.Run("a claim error is counted as failed, not sent to review", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		alerts := captureSysErrors(t)
		acct := newSettleAccount(t, 612, 10_000, false)
		task := acct.task(t, "task_claim_error", model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		written, err := model.WriteTaskTerminalPlan(ledger.ID, trackedTerminalRefundPlan(task, "upstream failed"))
		require.NoError(t, err)
		require.True(t, written)
		// 只让认领这一次更新失败（state/attempt_count/last_error/next_run_at/updated_at 五列）。
		failure := injectTableWriteFailure(t, "update", "task_billing_ledgers", "state", "attempt_count", "last_error", "next_run_at", "updated_at")
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Positive(t, atomic.LoadInt32(&failure.hits))
		assert.Equal(t, 1, summary.Due)
		assert.Equal(t, 1, summary.Failed, "a database error is a failed row, not a review item")
		assert.Zero(t, summary.SentToReview)
		assert.Equal(t, model.BillingStatePending, terminalLedgerOf(t, task).State)
		assert.Equal(t, 50, getTaskQuota(t, task.ID))
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
		assert.NotContains(t, alerts.String(), "task_settlement_manual_review:")
		failure.disable()
	})

	t.Run("a deferral that loses the row to the stale pass is skipped, not reported as review", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		failure := injectTableWriteFailure(t, "update", "users", "quota")
		acct := newSettleAccount(t, 613, 10_000, false)
		task := acct.task(t, "task_defer_lost", model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		plan := trackedTerminalRefundPlan(task, "upstream failed")
		written, err := model.WriteTaskTerminalPlan(ledger.ID, plan)
		require.NoError(t, err)
		require.True(t, written)
		// 认领之后、延后之前，超期扫描把这一行转进了人工核对。
		const callback = "test:task_terminal_move_row_to_review_before_defer"
		require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
			if tx.Statement.Schema == nil || tx.Statement.Schema.Table != "task_billing_ledgers" {
				return
			}
			updates, ok := tx.Statement.Dest.(map[string]any)
			if !ok {
				return
			}
			// 只匹配延后这一次更新（带 next_run_at 与 last_error；billing_snapshot 是本轮的 not_moved）。
			for _, key := range []string{"state", "last_error", "next_run_at", "updated_at", "billing_snapshot"} {
				if _, has := updates[key]; !has {
					return
				}
			}
			if err := tx.Exec("UPDATE task_billing_ledgers SET state = ? WHERE id = ?", model.BillingStateManualReview, ledger.ID).Error; err != nil {
				_ = tx.AddError(err)
			}
		}))
		t.Cleanup(func() { _ = model.DB.Callback().Update().Remove(callback) })

		outcome := executeTaskTerminalPlan(ctx, ledger, plan, task, model.TaskTerminalAppliedByScan)
		failure.disable()
		assert.Equal(t, taskTerminalSkipped, outcome)
		assert.Equal(t, model.BillingStateManualReview, terminalLedgerOf(t, task).State)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID))
	})
}

// 栅栏令牌在认领之后回读：调用方手里的台账副本可能已经旧了（列出到执行之间别的执行者认领并
// 延后过这一行）。凭旧副本推算的 attempt 会在动钱之后结束不了这一行。
func TestTrackedTerminalSettlement_FencingAttemptIsReadBackAfterClaim(t *testing.T) {
	ctx := context.Background()
	t.Run("a stale ledger copy still finishes the row it claimed", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		failure := injectTableWriteFailure(t, "update", "users", "quota")
		acct := newSettleAccount(t, 614, 10_000, false)
		task := acct.task(t, "task_attempt_drift", model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		plan := trackedTerminalRefundPlan(task, "upstream failed")
		written, err := model.WriteTaskTerminalPlan(ledger.ID, plan)
		require.NoError(t, err)
		require.True(t, written)
		// 另一个 master 手里的副本：attempt_count = 0。
		stale := ledger
		// 列出之后、认领之前，这一行已被认领过一次（attempt 1），资金步骤报错后延后回 pending。
		first := executeTaskTerminalPlan(ctx, stale, plan, task, model.TaskTerminalAppliedByScan)
		assert.Equal(t, taskTerminalRetryable, first)
		require.Equal(t, 1, terminalLedgerOf(t, task).AttemptCount)
		failure.disable()

		outcome := executeTaskTerminalPlan(ctx, stale, plan, task, model.TaskTerminalAppliedByScan)
		assert.Equal(t, taskTerminalApplied, outcome)
		final := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStateApplied, final.State)
		assert.Equal(t, 2, final.AttemptCount, "the row is finished on the attempt the claim actually produced")
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "refunded once")
	})

	t.Run("nothing moves when the claimed row cannot be read back", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 615, 10_000, false)
		task := acct.task(t, "task_claim_readback_failure", model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		plan := trackedTerminalRefundPlan(task, "upstream failed")
		written, err := model.WriteTaskTerminalPlan(ledger.ID, plan)
		require.NoError(t, err)
		require.True(t, written)
		// 认领成功之后，按 ID 回读这一行失败（只拦 First，认领的 Updates 不受影响）。
		var failing int32 = 1
		const callback = "test:task_terminal_claim_readback_failure"
		require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
			if atomic.LoadInt32(&failing) == 1 && tx.Statement.Schema != nil && tx.Statement.Schema.Table == "task_billing_ledgers" {
				_ = tx.AddError(errors.New("injected ledger read-back failure"))
			}
		}))
		t.Cleanup(func() { _ = model.DB.Callback().Query().Remove(callback) })

		outcome := executeTaskTerminalPlan(ctx, ledger, plan, task, model.TaskTerminalAppliedByScan)
		atomic.StoreInt32(&failing, 0)
		assert.Equal(t, taskTerminalSkipped, outcome)
		stuck := terminalLedgerOf(t, task)
		assert.Equal(t, model.BillingStateApplying, stuck.State, "the claim is held; the stale pass takes the row to review")
		assert.Equal(t, 1, stuck.AttemptCount)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "no money moves on a guessed attempt")
		assert.Equal(t, 50, getTaskQuota(t, task.ID))
	})
}

// B1′：`moving` 标记在资金调用之前写入、绑定认领轮次。「钱已动、但 `tasks.quota` 回写与台账
// 写入都没落库」的行带着 `moving` 进入 `applying_stuck`，`funds_untouched` 被拒，扫描不重放。
func TestTrackedTerminalSettlement_FundingMarkerGuardsReplay(t *testing.T) {
	ctx := context.Background()
	// 只放「tasks.quota 回写」与「台账 5 列收尾写入」失败：等价于退款已落库、随后两次写入都没落。
	bothWritesFail := func(t *testing.T) (*writeFailure, *writeFailure) {
		return injectTableWriteFailure(t, "update", "tasks", "quota"),
			injectTableWriteFailure(t, "update", "task_billing_ledgers", "state", "billing_snapshot", "last_error", "next_run_at", "updated_at")
	}

	t.Run("the refund landed but neither the write-back nor the ledger write did", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		alerts := captureSysErrors(t)
		acct := newSettleAccount(t, 630, 10_000, false)
		task := acct.task(t, "task_b1p_empty_marker", model.TaskStatusFailure, 50, true, false)
		writeBack, ledgerWrite := bothWritesFail(t)
		SettleTrackedTerminalFailure(ctx, task, "upstream failed")
		writeBack.disable()
		ledgerWrite.disable()

		ledger := terminalLedgerOf(t, task)
		require.Equal(t, model.BillingStateApplying, ledger.State, "both trailing writes failed; the row cannot leave applying")
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the refund landed")
		marker, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalFundingStepMoving, marker.FundingStep)
		assert.Equal(t, 1, marker.FundingAttempt)

		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalApplyingGraceSeconds-60, start-taskTerminalApplyingGraceSeconds-60)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.StaleApplying)
		assert.Equal(t, 1, summary.SentToReview)
		require.Equal(t, model.BillingStateManualReview, terminalLedgerOf(t, task).State)
		assert.Contains(t, alerts.String(), "reason="+model.TaskTerminalReasonApplyingStuck)

		_, err = model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, common.GetTimestamp())
		require.ErrorIs(t, err, model.ErrTaskTerminalFundingStarted)
		for _, elapsed := range []int64{0, 60, 120} {
			summary, err := RunTaskSettlementSweepOnce(ctx, start+elapsed+taskTerminalApplyingGraceSeconds+120)
			require.NoError(t, err)
			assert.Zero(t, summary.Applied+summary.Reconciled)
		}
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the replay is refused: no second refund")

		resolved, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsHandled, 0, nil, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, resolved)
		final := taskReceiptOf(t, task)
		assert.True(t, final.Settlement.Final)
		assert.Equal(t, ReceiptStateRefunded, final.Settlement.State)
	})

	t.Run("an expired not_moved marker cannot survive into a moved attempt", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 631, 10_000, false)
		// 标记已丢的失败任务：第一轮转人工，操作者确认没动钱（此时属实）。
		task := acct.task(t, "task_b1p_stale_marker", model.TaskStatusFailure, 50, false, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		require.Equal(t, 1, summary.SentToReview)
		ok, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0,
			&model.TaskTerminalManualResolution{Decision: model.TaskTerminalReviewDecisionFundsUntouched, Note: "checked"}, start+1)
		require.NoError(t, err)
		require.True(t, ok)
		marker, err := model.DecodeTaskTerminalPlan(terminalLedgerOf(t, task).BillingSnapshot)
		require.NoError(t, err)
		require.Equal(t, model.TaskTerminalFundingStepNotMoved, marker.FundingStep)

		// 扫描重放：动钱之前写入本轮的 moving；退款已落而两次收尾写入都没落库。
		writeBack, ledgerWrite := bothWritesFail(t)
		summary, err = RunTaskSettlementSweepOnce(ctx, start+2)
		require.NoError(t, err)
		writeBack.disable()
		ledgerWrite.disable()
		assert.Zero(t, summary.Applied+summary.Reconciled)
		stuck := terminalLedgerOf(t, task)
		require.Equal(t, model.BillingStateApplying, stuck.State)
		marker, err = model.DecodeTaskTerminalPlan(stuck.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalFundingStepMoving, marker.FundingStep)
		assert.Equal(t, 1, marker.FundingAttempt, "the replay wrote its own marker; the stale one is gone")

		ageLedger(t, stuck.ID, start-taskTerminalApplyingGraceSeconds-120, start-taskTerminalApplyingGraceSeconds-120)
		summary, err = RunTaskSettlementSweepOnce(ctx, start+taskTerminalApplyingGraceSeconds+120)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		_, err = model.ResolveTaskTerminalLedgerReview(stuck.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, common.GetTimestamp())
		require.ErrorIs(t, err, model.ErrTaskTerminalFundingStarted, "the row may have moved money; the operator must check the wallet")
		summary, err = RunTaskSettlementSweepOnce(ctx, start+taskTerminalApplyingGraceSeconds+180)
		require.NoError(t, err)
		assert.Zero(t, summary.Applied+summary.Reconciled)
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the wallet is refunded once, not twice")
	})

	t.Run("a worker interrupted between the mark and the money call is fail-closed", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 632, 10_000, false)
		task := acct.task(t, "task_b1p_mark_only", model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		plan := trackedTerminalRefundPlan(task, "upstream failed")
		written, err := model.WriteTaskTerminalPlan(ledger.ID, plan)
		require.NoError(t, err)
		require.True(t, written)
		claimed, err := model.ClaimTaskTerminalLedger(ledger.ID, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, claimed)
		// 进程恰好死在「写入 moving」与资金调用之间：行停在 applying、标记 moving。
		marked, err := model.MarkTaskTerminalFundingStarted(ledger.ID, plan, 1, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, marked)

		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalApplyingGraceSeconds-60, start-taskTerminalApplyingGraceSeconds-60)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		_, err = model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, common.GetTimestamp())
		require.ErrorIs(t, err, model.ErrTaskTerminalFundingStarted)
		resolved, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsHandled, 50, nil, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, resolved)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "no automatic replay either way")
	})

	t.Run("a failing mark keeps the money in place and the row can be handed back", func(t *testing.T) {
		resetTaskTerminalSettlement(t)
		acct := newSettleAccount(t, 633, 10_000, false)
		task := acct.task(t, "task_b1p_mark_fails", model.TaskStatusFailure, 50, true, false)
		// 只让「写入 moving」这一次更新失败（billing_snapshot + updated_at 两列）。同形的更新还有
		// 建行后的初始快照写入，放行第一次、只拦第二次。
		var marks int32
		const callback = "test:task_terminal_mark_failure"
		require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
			if tx.Statement.Schema == nil || tx.Statement.Schema.Table != "task_billing_ledgers" {
				return
			}
			updates, ok := tx.Statement.Dest.(map[string]any)
			if !ok || len(updates) != 2 {
				return
			}
			if _, has := updates["billing_snapshot"]; !has {
				return
			}
			if _, has := updates["updated_at"]; !has {
				return
			}
			// 两列更新有两处：Ensure 建行后的初始快照写入（放行）与本轮的 moving 标记（拦下）。
			if atomic.AddInt32(&marks, 1) != 2 {
				return
			}
			_ = tx.AddError(errors.New("injected funding mark failure"))
		}))
		t.Cleanup(func() { _ = model.DB.Callback().Update().Remove(callback) })
		SettleTrackedTerminalFailure(ctx, task, "upstream failed")
		require.EqualValues(t, 2, atomic.LoadInt32(&marks), "the mark was attempted")

		ledger := terminalLedgerOf(t, task)
		require.Equal(t, model.BillingStateApplying, ledger.State)
		assert.Equal(t, 1, ledger.AttemptCount)
		assert.Equal(t, acct.wallet, getUserQuota(t, acct.userID), "the money step never ran")

		start := common.GetTimestamp()
		ageLedger(t, ledger.ID, start-taskTerminalApplyingGraceSeconds-60, start-taskTerminalApplyingGraceSeconds-60)
		summary, err := RunTaskSettlementSweepOnce(ctx, start)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.SentToReview)
		// 什么都没动过：funds_untouched 被接受，扫描把方案执行一次。
		ok, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, ok)
		summary, err = RunTaskSettlementSweepOnce(ctx, start+taskTerminalSettleGraceSeconds+1)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
	})
}

// 应修 3 的残留窗口：栅栏管不到资金调用本身。原 worker 卡在资金调用里、行被人工收口之后
// 它的调用才落账——自动重放已被 moving 挡住，但这次落账只能靠固定 key 告警让值班的人对流水。
func TestTrackedTerminalSettlement_LateFundingAfterSupersedeIsAlerted(t *testing.T) {
	ctx := context.Background()
	resetTaskTerminalSettlement(t)
	alerts := captureSysErrors(t)
	acct := newSettleAccount(t, 634, 10_000, false)
	task := acct.task(t, "task_late_funding", model.TaskStatusFailure, 50, true, false)
	ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
	require.NoError(t, err)
	plan := trackedTerminalRefundPlan(task, "upstream failed")
	written, err := model.WriteTaskTerminalPlan(ledger.ID, plan)
	require.NoError(t, err)
	require.True(t, written)

	// 在退款的钱包更新那一刻：超期扫描把行转人工，操作者没对照到这笔（它还没落）就 funds_handled 收口。
	// 回调里只能用 tx 执行（SQLite 测试库单连接，另开连接会死锁）。
	const callback = "test:task_terminal_supersede_during_funding"
	fired := int32(0)
	require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Schema == nil || tx.Statement.Schema.Table != "users" || atomic.SwapInt32(&fired, 1) == 1 {
			return
		}
		now := common.GetTimestamp()
		// 1) 超期扫描：applying（attempt 1）→ manual_review。
		if err := tx.Exec("UPDATE task_billing_ledgers SET state = ?, last_error = ?, next_run_at = 0, updated_at = ? WHERE id = ? AND state = ? AND attempt_count = 1",
			model.BillingStateManualReview, model.TaskTerminalReasonApplyingStuck, now, ledger.ID, model.BillingStateApplying).Error; err != nil {
			_ = tx.AddError(err)
			return
		}
		// 2) 操作者没对照到这笔（它还没落）就 funds_handled 收口。
		closure := trackedTerminalRefundPlan(task, "upstream failed")
		closure.AppliedBy, closure.NetQuota, closure.ReviewReason = model.TaskTerminalAppliedByManual, 50, ""
		snapshot, err := closure.JSON()
		if err != nil {
			_ = tx.AddError(err)
			return
		}
		if err := tx.Exec("UPDATE task_billing_ledgers SET state = ?, billing_snapshot = ?, last_error = '', next_run_at = 0, updated_at = ? WHERE id = ? AND state = ?",
			model.BillingStateApplied, json.RawMessage(snapshot), now, ledger.ID, model.BillingStateManualReview).Error; err != nil {
			_ = tx.AddError(err)
		}
	}))
	t.Cleanup(func() { _ = model.DB.Callback().Update().Remove(callback) })

	SettleTrackedTerminalFailure(ctx, task, "upstream failed")

	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the superseded worker's refund landed")
	assert.Contains(t, alerts.String(), fmt.Sprintf("task_settlement_late_funding: ledger_id=%d task_db_id=%d task_id=task_late_funding user_id=%d attempt=1 kind=refund pre_quota=50 final_quota=0",
		ledger.ID, task.ID, acct.userID))
}

// needs-review 分支的晚到资金告警：钱已动而回写没完成（资金结果 NeedsReview），且这一轮在资金调用期间
// 被赶下台、行已被人工收口。pinned 转人工匹配不到这一行，task_settlement_late_funding 是这笔钱唯一的发现手段。
func TestTrackedTerminalSettlement_LateFundingOnNeedsReviewIsAlerted(t *testing.T) {
	ctx := context.Background()
	resetTaskTerminalSettlement(t)
	alerts := captureSysErrors(t)
	acct := newSettleAccount(t, 640, 10_000, false)
	task := acct.task(t, "task_late_funding_review", model.TaskStatusFailure, 50, true, false)
	ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
	require.NoError(t, err)
	written, err := model.WriteTaskTerminalPlan(ledger.ID, trackedTerminalRefundPlan(task, "upstream failed"))
	require.NoError(t, err)
	require.True(t, written)
	// 退款落库之后的 tasks.quota 回写失败：资金结果按「钱已动、回写未完成」上报。
	writeBack := injectTableWriteFailure(t, "update", "tasks", "quota")

	// 在退款的钱包更新那一刻：超期扫描把行转人工，操作者没对照到这笔（它还没落）就 funds_handled 收口。
	// 回调里只能用 tx 执行（SQLite 测试库单连接，另开连接会死锁）。
	const callback = "test:task_terminal_supersede_during_funding_review"
	fired := int32(0)
	require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Schema == nil || tx.Statement.Schema.Table != "users" || atomic.SwapInt32(&fired, 1) == 1 {
			return
		}
		now := common.GetTimestamp()
		// 1) 超期扫描：applying（attempt 1）→ manual_review。
		if err := tx.Exec("UPDATE task_billing_ledgers SET state = ?, last_error = ?, next_run_at = 0, updated_at = ? WHERE id = ? AND state = ? AND attempt_count = 1",
			model.BillingStateManualReview, model.TaskTerminalReasonApplyingStuck, now, ledger.ID, model.BillingStateApplying).Error; err != nil {
			_ = tx.AddError(err)
			return
		}
		// 2) 操作者没对照到这笔就 funds_handled 收口。
		closure := trackedTerminalRefundPlan(task, "upstream failed")
		closure.AppliedBy, closure.NetQuota, closure.ReviewReason = model.TaskTerminalAppliedByManual, 50, ""
		snapshot, err := closure.JSON()
		if err != nil {
			_ = tx.AddError(err)
			return
		}
		if err := tx.Exec("UPDATE task_billing_ledgers SET state = ?, billing_snapshot = ?, last_error = '', next_run_at = 0, updated_at = ? WHERE id = ? AND state = ?",
			model.BillingStateApplied, json.RawMessage(snapshot), now, ledger.ID, model.BillingStateManualReview).Error; err != nil {
			_ = tx.AddError(err)
		}
	}))
	t.Cleanup(func() { _ = model.DB.Callback().Update().Remove(callback) })

	SettleTrackedTerminalFailure(ctx, task, "upstream failed")

	assert.Equal(t, int32(1), atomic.LoadInt32(&fired), "the row was superseded during the money call")
	assert.Equal(t, int32(1), atomic.LoadInt32(&writeBack.hits), "the quota write-back was attempted and failed")
	assert.Equal(t, 50, getTaskQuota(t, task.ID), "the write-back did not land; only the wallet reflects the refund")
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID), "the superseded worker's refund landed once")
	assert.Equal(t, model.BillingStateApplied, terminalLedgerOf(t, task).State, "the operator's closure stands; the pinned review transition matched nothing")
	assert.Equal(t, 1, bytes.Count(alerts.Bytes(), []byte("task_settlement_late_funding:")), "one fixed-key alert for the money that landed after the row moved on")
	assert.Contains(t, alerts.String(), fmt.Sprintf("task_settlement_late_funding: ledger_id=%d task_db_id=%d task_id=task_late_funding_review user_id=%d attempt=1 kind=refund pre_quota=50 final_quota=0",
		ledger.ID, task.ID, acct.userID))
}

// applied 且快照损坏的行不在待处理列表里：回执读成待人工核对，告警（每行一次）给出台账 ID。
func TestTrackedTerminalSettlement_AppliedCorruptSnapshotIsAlertedOnce(t *testing.T) {
	ctx := context.Background()
	resetTaskTerminalSettlement(t)
	alerts := captureSysErrors(t)
	acct := newSettleAccount(t, 635, 10_000, false)
	task := acct.task(t, "task_corrupt_applied", model.TaskStatusSuccess, 50, true, false)
	SettleTrackedTerminalTask(ctx, &mockAdaptor{adjustReturn: 50}, task, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess})
	ledger := terminalLedgerOf(t, task)
	require.NoError(t, model.DB.Model(&model.TaskBillingLedger{}).Where("id = ?", ledger.ID).Update("billing_snapshot", []byte("[]")).Error)

	receipt := taskReceiptOf(t, task)
	assert.Equal(t, ReceiptStateManualReview, receipt.Settlement.State)
	assert.True(t, receipt.Settlement.NeedsReview)
	assert.Equal(t, ledger.ID, receipt.Settlement.RecordID, "the receipt carries the ledger id the operator closes with")
	_ = taskReceiptOf(t, task)

	assert.Equal(t, 1, bytes.Count(alerts.Bytes(), []byte("task_settlement_snapshot_unreadable:")))
	assert.Contains(t, alerts.String(), fmt.Sprintf("task_settlement_snapshot_unreadable: ledger_id=%d task_db_id=%d task_id=task_corrupt_applied user_id=%d state=applied",
		ledger.ID, task.ID, acct.userID))
}

// 盖阶段之前写的差额结算日志按 other.actual_quota 识别为 #settle：提交日志被清理后条目名不变。
func TestTaskReceipt_LegacyDifferenceSettleLogKeepsItsStage(t *testing.T) {
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 636, 10_000, false)
	task := acct.task(t, "task_legacy_stage", model.TaskStatusSuccess, 50, false, false)
	recordSubmitLogForSettleTest(t, task)
	other := model.NewLogOther()
	other.SetPublic("is_task", true)
	other.SetPublic("task_id", task.TaskID)
	other.SetPublic("pre_consumed_quota", 50)
	other.SetPublic("actual_quota", 80)
	require.NoError(t, model.LOG_DB.Create(&model.Log{UserId: task.UserId, CreatedAt: common.GetTimestamp(), Type: model.LogTypeConsume,
		ModelName: "test-model", Quota: 30, RequestId: task.PrivateData.SubmitRequestId, Other: other.JSONString()}).Error)

	receipt := taskReceiptOf(t, task)
	require.Len(t, receipt.Entries, 2)
	assert.Equal(t, task.TaskID+"#submit", receipt.Entries[0].EntryID)
	assert.Equal(t, task.TaskID+"#settle", receipt.Entries[1].EntryID)

	// 提交日志被按保留期清理：剩下的差额结算条目仍是 #settle（先按 actual_quota 认，不靠顺序）。
	require.NoError(t, model.DB.Where("request_id = ? AND quota = ?", task.PrivateData.SubmitRequestId, 50).Delete(&model.Log{}).Error)
	receipt = taskReceiptOf(t, task)
	require.Len(t, receipt.Entries, 1)
	assert.Equal(t, task.TaskID+"#settle", receipt.Entries[0].EntryID)
}

// 应修 7 的提示：调用前就已是 FAILURE 的任务不是这次批量更新失败的，不再重复上报。
func TestFailTasksByBulkUpdate_AlreadyFailedTaskIsNotReportedAgain(t *testing.T) {
	ctx := context.Background()
	resetTaskTerminalSettlement(t)
	acct := newSettleAccount(t, 637, 10_000, false)
	already := acct.task(t, "task_bulk_already_failed", model.TaskStatusFailure, 50, false, false)
	staleCopy := *already
	staleCopy.Status = model.TaskStatusInProgress
	running := acct.task(t, "task_bulk_still_running", model.TaskStatusInProgress, 50, false, false)

	failed, err := failTasksByBulkUpdate(ctx, []*model.Task{&staleCopy, running},
		map[string]any{"fail_reason": "channel unavailable", "status": "FAILURE", "progress": "100%"})
	require.NoError(t, err)
	require.Len(t, failed, 1)
	assert.Equal(t, running.ID, failed[0].ID, "a task that was FAILURE before the call is not reported again")
}

// 应修 11：一轮扫描的行数上限由超期 applying 与到期 pending 共用。
func TestTaskSettlementSweep_SharedPassLimit(t *testing.T) {
	resetTaskTerminalSettlement(t)
	previous := taskTerminalSweepLimit
	taskTerminalSweepLimit = 2
	t.Cleanup(func() { taskTerminalSweepLimit = previous })

	acct := newSettleAccount(t, 621, 10_000, false)
	start := common.GetTimestamp()
	// 1 行超期 applying 占掉共享上限的一半，只给到期行留下 1 个名额。
	stuck := acct.task(t, "task_limit_stuck", model.TaskStatusFailure, 50, true, false)
	stuckLedger, err := model.EnsureTaskTerminalLedger(stuck.ID, 50)
	require.NoError(t, err)
	claimed, err := model.ClaimTaskTerminalLedger(stuckLedger.ID, start)
	require.NoError(t, err)
	require.True(t, claimed)
	ageLedger(t, stuckLedger.ID, start-taskTerminalApplyingGraceSeconds-60, start-taskTerminalApplyingGraceSeconds-60)
	var due []*model.Task
	for i := range 3 {
		task := acct.task(t, fmt.Sprintf("task_limit_due_%d", i), model.TaskStatusFailure, 50, true, false)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		ageLedger(t, ledger.ID, start-taskTerminalSettleGraceSeconds-1, start-taskTerminalSettleGraceSeconds-1)
		due = append(due, task)
	}

	summary, err := RunTaskSettlementSweepOnce(context.Background(), start)
	require.NoError(t, err)
	assert.Equal(t, 1, summary.StaleApplying)
	assert.Equal(t, 1, summary.SentToReview)
	assert.Equal(t, 1, summary.Due, "stale and due share one pass limit")
	assert.Equal(t, 1, summary.Applied)

	pending := 0
	for _, task := range due {
		if terminalLedgerOf(t, task).State == model.BillingStatePending {
			pending++
		}
	}
	assert.Equal(t, 2, pending, "rows over the limit wait for the next pass")
	assert.Equal(t, acct.wallet+50, getUserQuota(t, acct.userID))
}
