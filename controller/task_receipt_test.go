package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaykitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 回执路由、人工核对入口与 fee-read 明细（WIS #83 / #88 N2）的对外契约。
// 用例经 HTTP handler 驱动，只断言状态码、错误体与响应字段。

type receiptTestAdaptor struct{ adjust int }

func (a receiptTestAdaptor) Init(*relaycommon.RelayInfo) {}
func (a receiptTestAdaptor) FetchTask(string, string, *model.Task, string) (*http.Response, error) {
	return nil, nil
}
func (a receiptTestAdaptor) ParseTaskResult(*model.Task, *http.Response, []byte) (*relaycommon.TaskInfo, error) {
	return nil, nil
}
func (a receiptTestAdaptor) AdjustBillingOnComplete(*model.Task, *relaycommon.TaskInfo) int {
	return a.adjust
}

const (
	receiptTestUser       = 6101
	receiptTestOtherUser  = 6102
	receiptTestToken      = 7101
	receiptTestOtherToken = 7102
	receiptTestOtherUserT = 7103
	receiptTestKey        = "receipt-test-token-key"
	// taskTerminalSettleGraceForTest mirrors the sweep's settle grace in seconds.
	taskTerminalSettleGraceForTest = 30
	// taskTerminalApplyingGraceForTest mirrors the sweep's applying grace in seconds.
	taskTerminalApplyingGraceForTest = 120
)

type receiptFixture struct {
	db   *gorm.DB
	next int
}

func setupReceiptTest(t *testing.T) *receiptFixture {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedis, previousMemory := common.RedisEnabled, common.MemoryCacheEnabled
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	db, _ := openTaskDialectDatabase(t, &model.Task{}, &model.User{}, &model.Token{}, &model.Log{},
		&model.TaskSubmitIntent{}, &model.TokenQuotaHold{}, &model.UserSubscription{}, &model.WischoicerRechargeCredit{})
	model.DB, model.LOG_DB = db, db
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled, common.MemoryCacheEnabled = previousRedis, previousMemory
	})
	for _, user := range []*model.User{
		{Id: receiptTestUser, Username: "receipt-user", AffCode: "rcpt1", Status: common.UserStatusEnabled, Group: "default", Quota: 10_000},
		{Id: receiptTestOtherUser, Username: "receipt-other-user", AffCode: "rcpt2", Status: common.UserStatusEnabled, Group: "default", Quota: 10_000},
	} {
		require.NoError(t, db.Create(user).Error)
	}
	for _, token := range []*model.Token{
		{Id: receiptTestToken, UserId: receiptTestUser, Key: receiptTestKey, Name: "receipt-token", Status: common.TokenStatusEnabled, RemainQuota: 20_000},
		{Id: receiptTestOtherToken, UserId: receiptTestUser, Key: "receipt-other-token-key", Name: "receipt-other-token", Status: common.TokenStatusEnabled, RemainQuota: 20_000},
		{Id: receiptTestOtherUserT, UserId: receiptTestOtherUser, Key: "receipt-other-user-token-key", Name: "receipt-other-user-token", Status: common.TokenStatusEnabled, RemainQuota: 20_000},
	} {
		require.NoError(t, db.Create(token).Error)
	}
	return &receiptFixture{db: db}
}

func mustCreate(t *testing.T, db *gorm.DB, value any) {
	t.Helper()
	require.NoError(t, db.Create(value).Error)
}

// task stores a tracked task. The reserved quota is already charged to the wallet.
func (f *receiptFixture) task(t *testing.T, status model.TaskStatus, quota, tokenID int, opts ...func(*model.Task)) *model.Task {
	t.Helper()
	name := fmt.Sprintf("task_receipt_%d", f.next)
	f.next++
	task := &model.Task{
		TaskID: name, UserId: receiptTestUser, ChannelId: 1, Group: "default",
		Status: status, Progress: "100%", Quota: quota, Platform: constant.TaskPlatform("task-plugin"),
		Action: "image_generation", SubmitTime: common.GetTimestamp(), CreatedAt: common.GetTimestamp(),
		PrivateData: model.TaskPrivateData{
			SettlementVersion: model.TaskSettlementVersion, TokenId: tokenID, BillingSource: service.BillingSourceWallet,
			PublicTaskID: name, SubmitRequestId: "req_" + name,
		},
	}
	if status == model.TaskStatusSuccess || status == model.TaskStatusFailure {
		task.FinishTime = common.GetTimestamp()
	}
	for _, opt := range opts {
		opt(task)
	}
	mustCreate(t, f.db, task)
	return task
}

// settle runs the terminal settlement of a tracked task the way the poller does.
func (f *receiptFixture) settle(task *model.Task, adjust int) {
	service.SettleTrackedTerminalTask(context.Background(), receiptTestAdaptor{adjust: adjust}, task,
		&relaycommon.TaskInfo{Status: string(task.Status)})
}

func (f *receiptFixture) log(t *testing.T, userID, logType, quota int, requestID, other string) *model.Log {
	t.Helper()
	lg := &model.Log{UserId: userID, TokenId: receiptTestToken, CreatedAt: common.GetTimestamp(), Type: logType, ModelName: "test-model",
		Quota: quota, RequestId: requestID, Other: other}
	mustCreate(t, f.db, lg)
	return lg
}

func (f *receiptFixture) hold(t *testing.T, holdID string, tokenID, quota int, source, status, releasedBy, requestID string) {
	t.Helper()
	mustCreate(t, f.db, &model.TokenQuotaHold{
		HoldID: holdID, UserId: receiptTestUser, TokenId: tokenID, Quota: quota, Source: source,
		Status: status, ReleasedBy: releasedBy, ReservedAt: common.GetTimestamp(), ReleasedAt: common.GetTimestamp(),
		RequestId: requestID,
	})
}

func (f *receiptFixture) intent(t *testing.T, userID, tokenID int, key, state, publicTaskID string) *model.TaskSubmitIntent {
	t.Helper()
	return f.intentFor(t, userID, tokenID, "op", key, state, publicTaskID)
}

// intentFor stores a submit intent. (user, operation, key) is unique: one key
// can match several intents only when it was used for several operations.
func (f *receiptFixture) intentFor(t *testing.T, userID, tokenID int, operation, key, state, publicTaskID string) *model.TaskSubmitIntent {
	t.Helper()
	row := &model.TaskSubmitIntent{OwnerUserID: userID, Operation: operation, IdempotencyKey: key, RequestHash: "hash",
		State: state, PublicTaskID: publicTaskID, TokenId: tokenID, CreatedAt: common.GetTimestamp(), UpdatedAt: common.GetTimestamp()}
	mustCreate(t, f.db, row)
	return row
}

func (f *receiptFixture) wallet(t *testing.T) int {
	t.Helper()
	var user model.User
	require.NoError(t, f.db.Select("quota").Where("id = ?", receiptTestUser).First(&user).Error)
	return user.Quota
}

func ageReceiptLedger(t *testing.T, ledgerID int64, age int64) {
	t.Helper()
	past := common.GetTimestamp() - age
	require.NoError(t, model.DB.Model(&model.TaskBillingLedger{}).Where("id = ?", ledgerID).
		Updates(map[string]any{"created_at": past, "updated_at": past}).Error)
}

// call drives one receipt handler the way its route does.
func call(t *testing.T, handler gin.HandlerFunc, userID, tokenID int, params gin.Params, target string) (int, string, http.Header) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("id", userID)
	c.Set("token_id", tokenID)
	c.Params = params
	c.Request = httptest.NewRequest(http.MethodGet, target, nil)
	handler(c)
	return recorder.Code, recorder.Body.String(), recorder.Header()
}

func callTask(t *testing.T, tokenID int, taskID, query string) (int, string, http.Header) {
	t.Helper()
	return call(t, GetTaskReceipt, receiptTestUser, tokenID, gin.Params{{Key: "key", Value: taskID}}, "/v1/tasks/"+taskID+"/receipt"+query)
}

func callRequest(t *testing.T, requestID, query string) (int, string, http.Header) {
	t.Helper()
	return call(t, GetRequestReceipt, receiptTestUser, receiptTestToken, gin.Params{{Key: "request_id", Value: requestID}},
		"/v1/requests/"+url.PathEscape(requestID)+"/receipt"+query)
}

func callSubmit(t *testing.T, userID, tokenID int, key, query string) (int, string, http.Header) {
	t.Helper()
	return call(t, GetTaskSubmitReceipt, userID, tokenID, nil, "/v1/task-submits/receipt?idempotency_key="+key+query)
}

type receiptErrorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// receiptCode asserts the error envelope and returns its code.
func receiptCode(t *testing.T, status int, body string) string {
	t.Helper()
	var parsed receiptErrorBody
	require.NoError(t, common.UnmarshalJsonStr(body, &parsed))
	assert.Equal(t, "invalid_request_error", parsed.Error.Type)
	assert.NotEmpty(t, parsed.Error.Message)
	_, isErrorCode := map[string]bool{
		service.ReceiptErrTaskNotFound: true, service.ReceiptErrTaskNotOwnedByToken: true,
		service.ReceiptErrTaskNotTerminal: true, service.ReceiptErrTaskNotSettled: true,
		service.ReceiptErrRequestNotFound: true, service.ReceiptErrReceiptUnavailable: true,
		service.ReceiptErrInvalidRequest: true, service.ReceiptErrIdempotencyKeyAmbiguous: true,
		service.ReceiptErrQueryFailed: true,
	}[parsed.Error.Code]
	assert.True(t, isErrorCode, "status %d body %s", status, body)
	return parsed.Error.Code
}

func decodeReceipt(t *testing.T, body string) *service.TaskReceipt {
	t.Helper()
	var receipt service.TaskReceipt
	require.NoError(t, common.UnmarshalJsonStr(body, &receipt))
	return &receipt
}

func quotaValue(quota *int) int {
	if quota == nil {
		return -1
	}
	return *quota
}

// 管线 I（图片任务处理器，平台 wis_image）的终态与结算是同一事务，回执直接读它自己的
// reserve / settle / refund 台账行（C49、C50）。这些任务没有跟踪标记，也不进兜底扫描。
func TestTaskReceipt_ImagePipelineReadsItsOwnLedger(t *testing.T) {
	f := setupReceiptTest(t)
	imageTask := func(t *testing.T, status model.TaskStatus, reserved int) *model.Task {
		t.Helper()
		task := f.task(t, status, 0, receiptTestToken, func(task *model.Task) {
			task.Quota = reserved
			task.Platform = constant.TaskPlatformWischoicerImage
			task.PrivateData.SettlementVersion = 0
		})
		return task
	}
	stage := func(t *testing.T, task *model.Task, stage model.TaskBillingStage, state string, quota int) {
		t.Helper()
		_, ledger, err := model.RecordBillingStage(model.DB, model.TaskBillingStageIntent{
			TaskDBID: task.ID, Stage: stage, QuotaAmount: quota,
		})
		require.NoError(t, err)
		if state != model.BillingStatePending {
			require.NoError(t, model.DB.Model(&model.TaskBillingLedger{}).Where("id = ?", ledger.ID).Update("state", state).Error)
		}
	}
	applied := model.BillingStateApplied

	t.Run("a running image task without an applied reserve row is not terminal", func(t *testing.T) {
		task := imageTask(t, model.TaskStatusInProgress, 500)
		receipt := taskReceipt(t, task)
		assert.Equal(t, service.ReceiptStateNotTerminal, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
		assert.Equal(t, service.ReceiptAmountTask, receipt.Settlement.AmountSource, "nothing is settled yet; the amount is the task's own quota")
		assert.Equal(t, 500, quotaValue(receipt.Settlement.PreQuota))
	})

	t.Run("a running image task is not terminal", func(t *testing.T) {
		task := imageTask(t, model.TaskStatusInProgress, 500)
		stage(t, task, model.TaskBillingReserve, applied, 500)
		receipt := taskReceipt(t, task)
		assert.Equal(t, service.ReceiptStateNotTerminal, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
		assert.True(t, receipt.Settlement.Authoritative)
		assert.Equal(t, 500, quotaValue(receipt.Settlement.PreQuota))
	})

	type stageRow struct {
		stage model.TaskBillingStage
		quota int
	}
	for _, tc := range []struct {
		name                string
		extra               []stageRow
		wantState, wantKind string
		wantNet, wantRefund int
	}{
		{name: "reserve only is settled", wantState: service.ReceiptStateSettled, wantKind: service.ReceiptKindNone, wantNet: 500},
		{name: "a settle stage is a charge", extra: []stageRow{{model.TaskBillingSettle, 200}},
			wantState: service.ReceiptStateSettled, wantKind: service.ReceiptKindCharge, wantNet: 700},
		{name: "a full refund stage is refunded", extra: []stageRow{{model.TaskBillingRefund, 500}},
			wantState: service.ReceiptStateRefunded, wantKind: service.ReceiptKindRefund, wantRefund: 500},
		{name: "a partial refund stage is partial_refunded", extra: []stageRow{{model.TaskBillingRefund, 200}},
			wantState: service.ReceiptStatePartialRefunded, wantKind: service.ReceiptKindPartialRefund, wantNet: 300, wantRefund: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := imageTask(t, model.TaskStatusSuccess, 0)
			stage(t, task, model.TaskBillingReserve, applied, 500)
			for _, extra := range tc.extra {
				stage(t, task, extra.stage, applied, extra.quota)
			}
			receipt := taskReceipt(t, task)
			assert.Equal(t, tc.wantState, receipt.Settlement.State)
			assert.Equal(t, tc.wantKind, receipt.Settlement.Kind)
			assert.True(t, receipt.Settlement.Final, "the terminal state and its ledger rows are one transaction")
			assert.True(t, receipt.Settlement.Authoritative)
			assert.Equal(t, service.ReceiptAmountLedger, receipt.Settlement.AmountSource)
			assert.Equal(t, 500, quotaValue(receipt.Settlement.PreQuota))
			assert.Equal(t, tc.wantNet, quotaValue(receipt.Settlement.NetChargedQuota))
			assert.Equal(t, tc.wantRefund, quotaValue(receipt.Settlement.RefundQuota))
			// 条目同样来自台账阶段：没有日志也按 reserve / settle / refund 行生成。
			require.Len(t, receipt.Entries, 2)
			assert.Equal(t, task.TaskID+"#submit", receipt.Entries[0].EntryID)
			assert.Equal(t, 500, receipt.Entries[0].Quota)
			assert.Nil(t, receipt.Entries[0].LogID)
			switch tc.wantKind {
			case service.ReceiptKindRefund, service.ReceiptKindPartialRefund:
				assert.Equal(t, task.TaskID+"#refund", receipt.Entries[1].EntryID)
				assert.Equal(t, "refund", receipt.Entries[1].Type)
				assert.Equal(t, tc.wantRefund, receipt.Entries[1].Quota)
			default:
				assert.Equal(t, task.TaskID+"#settle", receipt.Entries[1].EntryID)
				assert.Equal(t, "consume", receipt.Entries[1].Type)
				assert.Equal(t, tc.wantNet-500, receipt.Entries[1].Quota)
			}
			assert.Nil(t, receipt.Entries[1].LogID)
			assert.Equal(t, receipt.Settlement.SettledAt, receipt.Entries[1].CreatedAt)
		})
	}

	t.Run("a terminal image task without an applied reserve row has no receipt", func(t *testing.T) {
		task := imageTask(t, model.TaskStatusSuccess, 0)
		stage(t, task, model.TaskBillingReserve, model.BillingStatePending, 500)
		status, body, _ := callTask(t, receiptTestToken, task.TaskID, "")
		assert.Equal(t, http.StatusNotFound, status)
		assert.Equal(t, service.ReceiptErrReceiptUnavailable, receiptCode(t, status, body))
	})
}

// taskReceipt reads one task's receipt the way its route does and returns it.
func taskReceipt(t *testing.T, task *model.Task) *service.TaskReceipt {
	t.Helper()
	status, body, _ := callTask(t, receiptTestToken, task.TaskID, "")
	require.Equal(t, http.StatusOK, status, body)
	return decodeReceipt(t, body)
}

// 台账或在途预占读不出来是查询失败（500 receipt_query_failed），不能报成「没有台账行」
// 或「hold 已不在」：后者是调用方会当成结论的状态。
func TestTaskReceipt_ReadFailureIsQueryFailed(t *testing.T) {
	f := setupReceiptTest(t)
	failing := func(t *testing.T, table string) {
		t.Helper()
		callback := "test:receipt_read_failure_" + table
		require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
			if tx.Statement.Schema != nil && strings.HasSuffix(tx.Statement.Schema.Table, table) {
				_ = tx.AddError(errors.New("injected " + table + " read failure"))
			}
		}))
		t.Cleanup(func() { _ = f.db.Callback().Query().Remove(callback) })
	}

	t.Run("the ledger cannot be read", func(t *testing.T) {
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
		failing(t, "task_billing_ledgers")
		status, body, _ := callTask(t, receiptTestToken, task.TaskID, "")
		assert.Equal(t, http.StatusInternalServerError, status, body)
		assert.Equal(t, service.ReceiptErrQueryFailed, receiptCode(t, status, body))
	})

	t.Run("the hold cannot be read", func(t *testing.T) {
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken, func(task *model.Task) { task.PrivateData.StrictQuotaCap = true })
		f.hold(t, task.TaskID, receiptTestToken, 50, model.TokenQuotaHoldSourceTask, model.TokenQuotaHoldStatusActive, "", task.PrivateData.SubmitRequestId)
		failing(t, "token_quota_holds")
		status, body, _ := callTask(t, receiptTestToken, task.TaskID, "")
		assert.Equal(t, http.StatusInternalServerError, status, body)
		assert.Equal(t, service.ReceiptErrQueryFailed, receiptCode(t, status, body))
	})
}

// NA-4：归属按令牌。别的用户与不存在统一为 404；同用户别的令牌是 403。
func TestTaskReceipt_OwnershipIsByToken(t *testing.T) {
	f := setupReceiptTest(t)
	owned := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
	foreignToken := f.task(t, model.TaskStatusSuccess, 50, receiptTestOtherToken)
	unattributed := f.task(t, model.TaskStatusSuccess, 50, 0)

	status, _, _ := callTask(t, receiptTestToken, owned.TaskID, "")
	assert.Equal(t, http.StatusOK, status)

	status, body, _ := call(t, GetTaskReceipt, receiptTestOtherUser, receiptTestOtherUserT,
		gin.Params{{Key: "key", Value: owned.TaskID}}, "/v1/tasks/"+owned.TaskID+"/receipt")
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, service.ReceiptErrTaskNotFound, receiptCode(t, status, body), "another user's task is indistinguishable from a missing one")

	status, body, _ = callTask(t, receiptTestToken, "task_missing", "")
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, service.ReceiptErrTaskNotFound, receiptCode(t, status, body))

	status, body, _ = callTask(t, receiptTestToken, foreignToken.TaskID, "")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, service.ReceiptErrTaskNotOwnedByToken, receiptCode(t, status, body))

	status, body, _ = callTask(t, receiptTestToken, unattributed.TaskID, "")
	assert.Equal(t, http.StatusForbidden, status, "a task without a recorded token belongs to no token")
	assert.Equal(t, service.ReceiptErrTaskNotOwnedByToken, receiptCode(t, status, body))
}

// 契约字段不得缺省或改名：一份已结清的任务回执带全设计 §2.3 的每个键。
func TestTaskReceipt_WireContract(t *testing.T) {
	f := setupReceiptTest(t)
	task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken, func(task *model.Task) {
		task.PrivateData.Wischoicer = &common.WischoicerAttribution{
			SourceService: common.WischoicerSourceContentWorkstation, InternalFunction: true,
			FeatureCode: "image_creation", OperationCode: "image_creation.transcribe",
			BizTaskID: "biz-1", SubTaskID: "step-1", AccountID: "account-1",
		}
	})
	// The submit log comes first; the settle log is written by the settlement itself.
	f.log(t, receiptTestUser, model.LogTypeConsume, 50, task.PrivateData.SubmitRequestId,
		`{"is_task":true,"task_id":"`+task.TaskID+`"}`)
	f.settle(task, 80)

	status, body, header := callTask(t, receiptTestToken, task.TaskID, "")
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, "no-store", header.Get("Cache-Control"))

	var wire map[string]any
	require.NoError(t, common.UnmarshalJsonStr(body, &wire))
	assert.Equal(t, "task_receipt", wire["object"])
	for _, key := range []string{"object", "subject", "task", "settlement", "hold", "entries", "attribution", "warnings"} {
		assert.Contains(t, wire, key)
	}
	subject := wire["subject"].(map[string]any)
	for _, key := range []string{"kind", "id", "request_id", "idempotency_key"} {
		assert.Contains(t, subject, key)
	}
	assert.Equal(t, []any{"task", task.TaskID, task.PrivateData.SubmitRequestId, ""},
		[]any{subject["kind"], subject["id"], subject["request_id"], subject["idempotency_key"]})
	taskView := wire["task"].(map[string]any)
	assert.Equal(t, []any{"task-plugin", "image_generation", "SUCCESS", true, float64(task.FinishTime)},
		[]any{taskView["platform"], taskView["action"], taskView["status"], taskView["terminal"], taskView["finished_at"]})
	settlement := wire["settlement"].(map[string]any)
	for _, key := range []string{"state", "final", "authoritative", "kind", "pre_quota", "final_quota", "refund_quota",
		"net_charged_quota", "clamped", "settled_at", "reason", "record_id", "revision"} {
		assert.Contains(t, settlement, key)
	}
	assert.Equal(t, []any{"settled", true, true, "charge", float64(50), float64(80), float64(0), float64(80), false},
		[]any{settlement["state"], settlement["final"], settlement["authoritative"], settlement["kind"],
			settlement["pre_quota"], settlement["final_quota"], settlement["refund_quota"], settlement["net_charged_quota"], settlement["clamped"]})
	assert.Nil(t, wire["hold"], "a task without a strict sub-key hold has no hold")
	attribution := wire["attribution"].(map[string]any)
	for _, key := range []string{"account_id", "biz_task_id", "sub_task_id", "feature_code", "operation_code"} {
		assert.Contains(t, attribution, key)
	}
	entries := wire["entries"].([]any)
	require.Len(t, entries, 2)
	// entry_id = {subject_id}#{stage}，不依赖数据库自增 ID。
	assert.Equal(t, task.TaskID+"#submit", entries[0].(map[string]any)["entry_id"])
	assert.Equal(t, task.TaskID+"#settle", entries[1].(map[string]any)["entry_id"])
	for _, key := range []string{"entry_id", "log_id", "stage", "type", "quota", "created_at", "request_id"} {
		assert.Contains(t, entries[0].(map[string]any), key)
		assert.Contains(t, entries[1].(map[string]any), key)
	}
	assert.NotNil(t, entries[0].(map[string]any)["log_id"])
	assert.NotNil(t, entries[1].(map[string]any)["log_id"])

	// §2.3 的示例是零差额结算：没有 settle 日志，条目仍在，log_id 在 JSON 里是 null。
	zero := f.task(t, model.TaskStatusSuccess, 90000, receiptTestToken)
	f.log(t, receiptTestUser, model.LogTypeConsume, 90000, zero.PrivateData.SubmitRequestId,
		`{"is_task":true,"task_id":"`+zero.TaskID+`"}`)
	f.settle(zero, 90000)
	status, body, _ = callTask(t, receiptTestToken, zero.TaskID, "")
	require.Equal(t, http.StatusOK, status)
	var zeroWire map[string]any
	require.NoError(t, common.UnmarshalJsonStr(body, &zeroWire))
	zeroSettlement := zeroWire["settlement"].(map[string]any)
	assert.Equal(t, []any{"settled", true, true, "none", float64(90000), float64(90000), float64(0)},
		[]any{zeroSettlement["state"], zeroSettlement["final"], zeroSettlement["authoritative"], zeroSettlement["kind"],
			zeroSettlement["pre_quota"], zeroSettlement["final_quota"], zeroSettlement["refund_quota"]})
	zeroEntries := zeroWire["entries"].([]any)
	require.Len(t, zeroEntries, 2)
	submitEntry := zeroEntries[0].(map[string]any)
	settleEntry := zeroEntries[1].(map[string]any)
	assert.Equal(t, zero.TaskID+"#submit", submitEntry["entry_id"])
	assert.NotNil(t, submitEntry["log_id"])
	assert.Equal(t, zero.PrivateData.SubmitRequestId, submitEntry["request_id"])
	assert.Equal(t, zero.TaskID+"#settle", settleEntry["entry_id"])
	for _, key := range []string{"entry_id", "log_id", "stage", "type", "quota", "created_at"} {
		assert.Contains(t, settleEntry, key, "the settle entry carries the §2.3 keys even without a log")
	}
	assert.Nil(t, settleEntry["log_id"], "no settle log exists: log_id is null on the wire")
	assert.Equal(t, "settle", settleEntry["stage"])
	assert.Equal(t, "consume", settleEntry["type"])
	assert.EqualValues(t, 0, settleEntry["quota"])
	assert.Equal(t, zeroSettlement["settled_at"], settleEntry["created_at"])
}

// require=terminal|settled 不满足时是 409，而不是 200 加一个未决状态；取值非法是 400。
func TestTaskReceipt_RequireParameter(t *testing.T) {
	f := setupReceiptTest(t)
	running := f.task(t, model.TaskStatusInProgress, 50, receiptTestToken)
	settled := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
	f.settle(settled, 50)
	unsettled := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
	_, err := model.EnsureTaskTerminalLedger(unsettled.ID, 50)
	require.NoError(t, err)

	status, body, _ := callTask(t, receiptTestToken, running.TaskID, "")
	assert.Equal(t, http.StatusOK, status, "without require an existing task always answers 200")
	assert.Equal(t, service.ReceiptStateNotTerminal, decodeReceipt(t, body).Settlement.State)

	status, body, _ = callTask(t, receiptTestToken, running.TaskID, "?require=terminal")
	assert.Equal(t, http.StatusConflict, status)
	assert.Equal(t, service.ReceiptErrTaskNotTerminal, receiptCode(t, status, body))

	status, _, _ = callTask(t, receiptTestToken, settled.TaskID, "?require=terminal")
	assert.Equal(t, http.StatusOK, status)

	status, body, _ = callTask(t, receiptTestToken, unsettled.TaskID, "?require=settled")
	assert.Equal(t, http.StatusConflict, status, "terminal but not yet settled")
	assert.Equal(t, service.ReceiptErrTaskNotSettled, receiptCode(t, status, body))

	status, _, _ = callTask(t, receiptTestToken, settled.TaskID, "?require=settled")
	assert.Equal(t, http.StatusOK, status)

	status, body, _ = callTask(t, receiptTestToken, settled.TaskID, "?require=paid")
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, service.ReceiptErrInvalidRequest, receiptCode(t, status, body))

	status, body, _ = callRequest(t, "bad request id!", "")
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, service.ReceiptErrInvalidRequest, receiptCode(t, status, body))

	// require 在三条路由上是同一个参数，非法取值在哪条路由上都是 400。
	status, body, _ = callRequest(t, "20261220120000000000000000req00002", "?require=paid")
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, service.ReceiptErrInvalidRequest, receiptCode(t, status, body))
	status, body, _ = callSubmit(t, receiptTestUser, receiptTestToken, "some-key", "&require=paid")
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, service.ReceiptErrInvalidRequest, receiptCode(t, status, body))

	// 任务 ID 为空或超过长度上限：不查库。
	for _, taskID := range []string{"", strings.Repeat("t", 192)} {
		status, body, _ = call(t, GetTaskReceipt, receiptTestUser, receiptTestToken, gin.Params{{Key: "key", Value: taskID}},
			"/v1/tasks/"+taskID+"/receipt")
		assert.Equal(t, http.StatusBadRequest, status, "task id %q", taskID)
		assert.Equal(t, service.ReceiptErrInvalidRequest, receiptCode(t, status, body))
	}
}

// §2.10：可能让调用方误判「已结清」的情形，逐条钉住回执必须给出的结果。
// 标了「service」的条目在 service/task_settlement_test.go 里经回执组装函数断言。
func TestTaskReceipt_MisjudgmentCases(t *testing.T) {
	reviewReceipt := func(t *testing.T, task *model.Task) *service.TaskReceipt {
		t.Helper()
		_, body, _ := callTask(t, receiptTestToken, task.TaskID, "")
		return decodeReceipt(t, body)
	}
	toReview := func(t *testing.T, task *model.Task, kind string) {
		t.Helper()
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, task.Quota)
		require.NoError(t, err)
		plan := &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal, Kind: kind, PreQuota: task.Quota, FinalQuota: task.Quota}
		_, err = model.SendTaskTerminalLedgerToReview(ledger.ID, model.TaskTerminalReasonUsageResultLost, []string{model.BillingStatePending}, plan, common.GetTimestamp())
		require.NoError(t, err)
	}

	t.Run("1 terminal before the money step is pending", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		_, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStatePending, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
	})

	t.Run("1b a tracked task without its ledger row is pending and says so", func(t *testing.T) {
		// 带标记却没有台账行：扫描找不到它，回执不能把它混成「结算还没排到」。
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStatePending, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
		assert.Equal(t, []string{service.ReceiptWarnSettlementLedgerMissing}, receipt.Warnings)
	})

	t.Run("4 consume log unavailable keeps it final with no log id", func(t *testing.T) {
		f := setupReceiptTest(t)
		previousConsume := common.LogConsumeEnabled
		common.LogConsumeEnabled = false
		t.Cleanup(func() { common.LogConsumeEnabled = previousConsume })
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
		f.settle(task, 80)
		receipt := reviewReceipt(t, task)
		assert.True(t, receipt.Settlement.Final)
		require.Len(t, receipt.Entries, 2, "the ledger plan names both stages even though no log was written")
		assert.Equal(t, task.TaskID+"#submit", receipt.Entries[0].EntryID)
		assert.Equal(t, 50, receipt.Entries[0].Quota)
		assert.Nil(t, receipt.Entries[0].LogID)
		assert.Equal(t, task.TaskID+"#settle", receipt.Entries[1].EntryID)
		assert.Equal(t, "consume", receipt.Entries[1].Type)
		assert.Equal(t, 30, receipt.Entries[1].Quota)
		assert.Nil(t, receipt.Entries[1].LogID)
		assert.Equal(t, receipt.Settlement.SettledAt, receipt.Entries[1].CreatedAt)
	})

	t.Run("5 hold reclaimed before settlement is settled with a warning", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 80, receiptTestToken, func(task *model.Task) {
			task.PrivateData.StrictQuotaCap = true
			task.PrivateData.BillingContext = &model.TaskBillingContext{PerCallBilling: true}
		})
		f.hold(t, task.TaskID, receiptTestToken, 80, model.TokenQuotaHoldSourceTask, model.TokenQuotaHoldStatusReleased,
			model.TokenQuotaHoldReleasedByReclaim, task.PrivateData.SubmitRequestId)
		f.settle(task, 0)
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		assert.True(t, receipt.Hold.ReleasedBeforeSettle)
		assert.Equal(t, model.TokenQuotaHoldReleasedByReclaim, receipt.Hold.ReleasedBy)
		assert.Equal(t, []string{service.ReceiptWarnHoldReclaimed}, receipt.Warnings)
	})

	t.Run("6 hold record removed after retention is absent, not unreleased", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken, func(task *model.Task) {
			task.PrivateData.StrictQuotaCap = true
		})
		f.settle(task, 50)
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptHoldAbsent, receipt.Hold.Status)
		assert.True(t, receipt.Settlement.Final, "final looks at the ledger only")
	})

	t.Run("8 settled at submit while another task is not terminal", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusInProgress, 50, receiptTestToken)
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStateNotTerminal, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
	})

	t.Run("9 bulk failed task is pending until the sweep refunds it", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusInProgress, 50, receiptTestToken)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		ageReceiptLedger(t, ledger.ID, taskTerminalSettleGraceForTest+1)
		// 批量更新只改状态、不经 CAS：进程在它之后、结算之前退出，台账行停在 pending。
		require.NoError(t, model.TaskBulkUpdateByID([]int64{task.ID}, map[string]any{"status": "FAILURE", "progress": "100%"}))
		assert.Equal(t, service.ReceiptStatePending, reviewReceipt(t, task).Settlement.State)

		summary, err := service.RunTaskSettlementSweepOnce(context.Background(), common.GetTimestamp())
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStateRefunded, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
	})

	t.Run("10 a funding step that keeps failing ends in manual review", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken, func(task *model.Task) {
			task.PrivateData.BillingSource, task.PrivateData.SubscriptionId = service.BillingSourceSubscription, 9999
		})
		require.NoError(t, f.db.Save(task).Error)
		f.settle(task, 0)
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStatePending, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
		assert.Equal(t, 1, receipt.Settlement.Attempts)

		toReview(t, task, model.TaskTerminalKindRefund)
		receipt = reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStateManualReview, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.NeedsReview)
		assert.False(t, receipt.Settlement.Final)
	})

	t.Run("11 expression error keeps the reserve and is settled", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken, func(task *model.Task) {
			task.PrivateData.BillingContext = &model.TaskBillingContext{TieredSnapshot: &billingexpr.BillingSnapshot{
				ExprString: `tier("broken",`, ExprHash: billingexpr.ExprHashString(`tier("broken",`),
				GroupRatio: 1, QuotaPerUnit: 1, ExprVersion: 1, TaskUsageBilling: true,
			}}
		})
		require.NoError(t, f.db.Save(task).Error)
		f.settle(task, 0)
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, service.ReceiptKindNone, receipt.Settlement.Kind)
		assert.Equal(t, "expression_error", receipt.Settlement.Reason)
	})

	t.Run("12 subscription shortfall is settled at the recorded amount", func(t *testing.T) {
		f := setupReceiptTest(t)
		mustCreate(t, f.db, &model.UserSubscription{Id: 8101, UserId: receiptTestUser, AmountTotal: 60, AmountUsed: 50, Status: "active",
			StartTime: common.GetTimestamp(), EndTime: common.GetTimestamp() + 3600})
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken, func(task *model.Task) {
			task.PrivateData.BillingSource, task.PrivateData.SubscriptionId = service.BillingSourceSubscription, 8101
		})
		require.NoError(t, f.db.Save(task).Error)
		f.settle(task, 80)

		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, 80, quotaValue(receipt.Settlement.NetChargedQuota), "the receipt shows what new-api recorded")
		var stored model.UserSubscription
		require.NoError(t, f.db.First(&stored, 8101).Error)
		assert.EqualValues(t, 60, stored.AmountUsed, "only the remaining 10 were absorbed (current behaviour)")
	})

	t.Run("15 task settled by the previous version stays derived and not final", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken, func(task *model.Task) {
			task.PrivateData.SettlementVersion = 0
		})
		require.NoError(t, f.db.Save(task).Error)
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStateLegacyDerived, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Authoritative)
		assert.False(t, receipt.Settlement.Final)
	})

	t.Run("18 task before the refund waiver cutoff carries the waiver warning", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken, func(task *model.Task) {
			task.PrivateData.SettlementVersion = 0
			task.SubmitTime = model.TaskRefundLegacyCutoff - 60
		})
		require.NoError(t, f.db.Save(task).Error)
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStateLegacyDerived, receipt.Settlement.State)
		assert.Equal(t, []string{service.ReceiptWarnRefundWaivedLegacy}, receipt.Warnings)
	})

	t.Run("19 strict usage above the reserve is clamped", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken, func(task *model.Task) {
			task.PrivateData.StrictQuotaCap = true
		})
		f.settle(task, 500)
		receipt := reviewReceipt(t, task)
		assert.True(t, receipt.Settlement.Clamped)
		assert.Equal(t, 50, quotaValue(receipt.Settlement.NetChargedQuota))
		assert.True(t, receipt.Settlement.Final)
	})

	t.Run("22 free task is final with a zero net", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 0, receiptTestToken)
		f.settle(task, 0)
		receipt := reviewReceipt(t, task)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, 0, quotaValue(receipt.Settlement.NetChargedQuota))
		assert.Equal(t, 0, quotaValue(receipt.Settlement.PreQuota))
	})

	t.Run("23 a charge without a task row has no receipt", func(t *testing.T) {
		f := setupReceiptTest(t)
		// C05：任务行落库失败但响应已写出，留下扣款与日志、没有任务行。
		f.log(t, receiptTestUser, model.LogTypeConsume, 50, "req_orphan", `{"is_task":true,"task_id":"task_receipt_never_stored"}`)
		status, body, _ := callTask(t, receiptTestToken, "task_receipt_never_stored", "")
		assert.Equal(t, http.StatusNotFound, status)
		assert.Equal(t, service.ReceiptErrTaskNotFound, receiptCode(t, status, body), "known gap: this charge can only be reconciled by hand")
	})

	// §2.10 第 21 条：AI 层改写上游错误的场景主要在 ai-gateway A1 验证；本仓只钉住回执路由给真实非 200 与稳定 code（跨仓代码核对）。
	t.Run("21 an error status is a real non-200 with a stable code", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
		toReview(t, task, "")
		receipt := reviewReceipt(t, task)
		assert.Equal(t, service.ReceiptStateManualReview, receipt.Settlement.State)
		assert.Equal(t, model.TaskTerminalReasonUsageResultLost, receipt.Settlement.Reason)
		status, body, _ := callTask(t, receiptTestToken, task.TaskID, "?require=settled")
		assert.Equal(t, http.StatusConflict, status, "require=settled on a review item is a non-200 the caller treats as undecided")
		assert.Equal(t, service.ReceiptErrTaskNotSettled, receiptCode(t, status, body))
	})

	t.Run("R2 a corrupt snapshot never panics and is reported as unreadable", func(t *testing.T) {
		f := setupReceiptTest(t)
		// billing_snapshot is a JSON column on MySQL and PostgreSQL, which reject text that is not JSON
		// at all: a corrupt document there is valid JSON that does not decode into the plan.
		corrupt := func(t *testing.T, task *model.Task) {
			t.Helper()
			require.NoError(t, f.db.Model(&model.TaskBillingLedger{}).Where("task_db_id = ?", task.ID).
				Update("billing_snapshot", json.RawMessage("[]")).Error)
		}

		// applied 的行：金额读不出来，不能报成已结清。
		settled := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
		f.settle(settled, 80)
		corrupt(t, settled)
		receipt := reviewReceipt(t, settled)
		assert.Equal(t, service.ReceiptStateManualReview, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.NeedsReview)
		assert.False(t, receipt.Settlement.Final)
		assert.Equal(t, service.ReceiptReasonPlanUnreadable, receipt.Settlement.Reason)
		assert.Equal(t, service.ReceiptAmountUnavailable, receipt.Settlement.AmountSource)
		assert.Nil(t, receipt.Settlement.NetChargedQuota)
		assert.Nil(t, receipt.Settlement.FinalQuota)
		assert.Contains(t, receipt.Warnings, service.ReceiptWarnPlanUnreadable)
		assert.Equal(t, 50, quotaValue(receipt.Settlement.PreQuota))
		status, body, _ := callTask(t, receiptTestToken, settled.TaskID, "?require=settled")
		assert.Equal(t, http.StatusConflict, status)
		assert.Equal(t, service.ReceiptErrTaskNotSettled, receiptCode(t, status, body))

		// pending 的行：如实显示还没结算，带警告。
		pending := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		_, err := model.EnsureTaskTerminalLedger(pending.ID, 50)
		require.NoError(t, err)
		corrupt(t, pending)
		receipt = reviewReceipt(t, pending)
		assert.Equal(t, service.ReceiptStatePending, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
		assert.Contains(t, receipt.Warnings, service.ReceiptWarnPlanUnreadable)

		// applying 的行：宽限期内是 pending，超期后是 applying_stuck。
		stuck := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		ledger, err := model.EnsureTaskTerminalLedger(stuck.ID, 50)
		require.NoError(t, err)
		claimed, err := model.ClaimTaskTerminalLedger(ledger.ID, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, claimed)
		corrupt(t, stuck)
		receipt = reviewReceipt(t, stuck)
		assert.Equal(t, service.ReceiptStatePending, receipt.Settlement.State)
		require.NoError(t, f.db.Model(&model.TaskBillingLedger{}).Where("id = ?", ledger.ID).
			Update("updated_at", common.GetTimestamp()-taskTerminalApplyingGraceForTest-1).Error)
		receipt = reviewReceipt(t, stuck)
		assert.Equal(t, service.ReceiptStateManualReview, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.NeedsReview)
		assert.Equal(t, model.TaskTerminalReasonApplyingStuck, receipt.Settlement.Reason)
	})

	t.Run("R9 a cleaned-up submit log never renames the settle entry", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
		submitLog := f.log(t, receiptTestUser, model.LogTypeConsume, 50, task.PrivateData.SubmitRequestId,
			`{"is_task":true,"task_id":"`+task.TaskID+`"}`)
		f.settle(task, 80)
		var settleLog model.Log
		require.NoError(t, f.db.Where("type = ? AND quota = ?", model.LogTypeConsume, 30).First(&settleLog).Error)
		var other map[string]any
		require.NoError(t, common.UnmarshalJsonStr(settleLog.Other, &other))
		assert.Equal(t, common.WischoicerStageSettle, other["billing_stage"], "an unattributed task log carries its stage at the top level")
		full := taskReceipt(t, task)
		require.Len(t, full.Entries, 2)
		assert.Equal(t, task.TaskID+"#submit", full.Entries[0].EntryID)
		assert.Equal(t, task.TaskID+"#settle", full.Entries[1].EntryID)

		require.NoError(t, f.db.Delete(&model.Log{}, submitLog.Id).Error)
		cleaned := taskReceipt(t, task)
		require.Len(t, cleaned.Entries, 2, "cleaning the submit log keeps the #submit entry; only its log_id becomes null")
		assert.Equal(t, task.TaskID+"#submit", cleaned.Entries[0].EntryID)
		assert.Equal(t, "submit", cleaned.Entries[0].Stage)
		assert.Equal(t, 50, cleaned.Entries[0].Quota)
		assert.Nil(t, cleaned.Entries[0].LogID)
		assert.Equal(t, task.TaskID+"#settle", cleaned.Entries[1].EntryID, "the entry id does not depend on the submit log staying")
		assert.Equal(t, 30, cleaned.Entries[1].Quota)
		assert.NotNil(t, cleaned.Entries[1].LogID)
		assert.True(t, cleaned.Settlement.Final)

		// 结算日志也被清理：条目集合不变，两个 log_id 都为 null。
		require.NoError(t, f.db.Delete(&model.Log{}, settleLog.Id).Error)
		bare := taskReceipt(t, task)
		require.Len(t, bare.Entries, 2)
		assert.Equal(t, []string{task.TaskID + "#submit", task.TaskID + "#settle"}, receiptEntryIDs(bare))
		assert.Nil(t, bare.Entries[0].LogID)
		assert.Nil(t, bare.Entries[1].LogID)
		assert.Equal(t, 30, bare.Entries[1].Quota)
		assert.True(t, bare.Settlement.Final)
	})

	t.Run("R10 a task receipt carries the idempotency key of its accepted submission", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
		f.settle(task, 50)
		f.intent(t, receiptTestUser, receiptTestToken, "task-wire-key", model.TaskSubmitIntentStateAccepted, task.TaskID)
		status, body, _ := callTask(t, receiptTestToken, task.TaskID, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.Equal(t, "task-wire-key", decodeReceipt(t, body).Subject.IdempotencyKey)

		// 另一个令牌看不到这个任务。
		status, _, _ = callTask(t, receiptTestOtherToken, task.TaskID, "")
		assert.Equal(t, http.StatusForbidden, status)

		// 意向行不属于调用令牌（旧行 token_id=0）时留空，不把它借给谁。
		legacyTask := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
		f.settle(legacyTask, 50)
		f.intent(t, receiptTestUser, 0, "legacy-intent-key", model.TaskSubmitIntentStateAccepted, legacyTask.TaskID)
		status, body, _ = callTask(t, receiptTestToken, legacyTask.TaskID, "")
		require.Equal(t, http.StatusOK, status, body)
		assert.Empty(t, decodeReceipt(t, body).Subject.IdempotencyKey)
	})
}

// 同步调用回执（§2.6）：由在途预占与消费日志推导。
func TestRequestReceipt(t *testing.T) {
	const requestID = "20261220120000000000000000req00001"

	t.Run("13 response sent, settlement not done", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.hold(t, requestID, receiptTestToken, 50, model.TokenQuotaHoldSourceSync, model.TokenQuotaHoldStatusActive, "", requestID)
		status, body, _ := callRequest(t, requestID, "")
		require.Equal(t, http.StatusOK, status)
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStatePending, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
		assert.Equal(t, service.ReceiptHoldActive, receipt.Hold.Status)
		assert.Equal(t, service.ReceiptSubjectRequest, receipt.Subject.Kind)
		assert.Equal(t, requestID, receipt.Subject.RequestID)
		assert.Nil(t, receipt.Task)
	})

	t.Run("36 settled with the logged amount and stable entry ids", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.hold(t, requestID, receiptTestToken, 50, model.TokenQuotaHoldSourceSync, model.TokenQuotaHoldStatusReleased,
			model.TokenQuotaHoldReleasedBySettle, requestID)
		f.log(t, receiptTestUser, model.LogTypeConsume, 42, requestID, `{}`)
		// C39：违规费在同一请求 ID 下追加一条消费日志。
		f.log(t, receiptTestUser, model.LogTypeConsume, 7, requestID, `{"violation_fee":true}`)
		status, body, _ := callRequest(t, requestID, "")
		require.Equal(t, http.StatusOK, status)
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, 49, quotaValue(receipt.Settlement.NetChargedQuota))
		assert.Equal(t, service.ReceiptKindCharge, receipt.Settlement.Kind)
		require.Len(t, receipt.Entries, 2)
		assert.Equal(t, requestID+"#request", receipt.Entries[0].EntryID)
		assert.Equal(t, requestID+"#violation_fee", receipt.Entries[1].EntryID, "the violation fee is one of the entries")
		assert.Equal(t, "consume", receipt.Entries[1].Type)
		assert.Equal(t, 7, receipt.Entries[1].Quota)
		assert.NotNil(t, receipt.Entries[0].LogID)
	})

	t.Run("14 hold reclaimed by the orphan sweep is unknown", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.hold(t, requestID, receiptTestToken, 50, model.TokenQuotaHoldSourceSync, model.TokenQuotaHoldStatusReleased,
			model.TokenQuotaHoldReleasedByReclaim, requestID)
		_, body, _ := callRequest(t, requestID, "")
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateUnknown, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
	})

	t.Run("hold released by settle without a consume log is settled with no amount", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.hold(t, requestID, receiptTestToken, 50, model.TokenQuotaHoldSourceSync, model.TokenQuotaHoldStatusReleased,
			model.TokenQuotaHoldReleasedBySettle, requestID)
		_, body, _ := callRequest(t, requestID, "")
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		assert.Nil(t, receipt.Settlement.FinalQuota)
		assert.Equal(t, service.ReceiptAmountUnavailable, receipt.Settlement.AmountSource)
		assert.Contains(t, receipt.Warnings, service.ReceiptWarnAmountUnavailable)
		require.Len(t, receipt.Entries, 1, "the hold yields a stable #request entry when the log is missing")
		assert.Equal(t, requestID+"#request", receipt.Entries[0].EntryID)
		assert.Equal(t, 50, receipt.Entries[0].Quota)
		assert.Nil(t, receipt.Entries[0].LogID)
	})

	t.Run("24 hold released by refund reports refunded even if the funding refund failed", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.hold(t, requestID, receiptTestToken, 50, model.TokenQuotaHoldSourceSync, model.TokenQuotaHoldStatusReleased,
			model.TokenQuotaHoldReleasedByRefund, requestID)
		_, body, _ := callRequest(t, requestID, "")
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateRefunded, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final, "known gap: the funding refund result cannot be read back")
	})

	t.Run("a task log sharing the request id does not answer for the call", func(t *testing.T) {
		// 异步任务的提交日志带着提交请求的 ID，并且在任务结清之前就写了。
		f := setupReceiptTest(t)
		f.log(t, receiptTestUser, model.LogTypeConsume, 50, requestID, `{"is_task":true,"task_id":"task_receipt_other"}`)
		status, body, _ := callRequest(t, requestID, "")
		assert.Equal(t, http.StatusNotFound, status, "a task's submit log must not read as a settled call")
		assert.Equal(t, service.ReceiptErrRequestNotFound, receiptCode(t, status, body))

		// 同一请求 ID 下既有任务的日志又有同步调用的日志：金额只算同步调用自己的。
		f.hold(t, "req_task_and_call", receiptTestToken, 50, model.TokenQuotaHoldSourceSync, model.TokenQuotaHoldStatusReleased,
			model.TokenQuotaHoldReleasedBySettle, "req_task_and_call")
		f.log(t, receiptTestUser, model.LogTypeConsume, 50, "req_task_and_call", `{"is_task":true,"task_id":"task_receipt_other"}`)
		f.log(t, receiptTestUser, model.LogTypeConsume, 42, "req_task_and_call", `{}`)
		status, body, _ = callRequest(t, "req_task_and_call", "")
		require.Equal(t, http.StatusOK, status, body)
		receipt := decodeReceipt(t, body)
		assert.Equal(t, 42, quotaValue(receipt.Settlement.NetChargedQuota))
		require.Len(t, receipt.Entries, 1)
	})

	t.Run("C26 a task hold sharing the request id does not answer for the call", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.hold(t, "task_public_id", receiptTestToken, 50, model.TokenQuotaHoldSourceTask, model.TokenQuotaHoldStatusActive, "", requestID)
		status, body, _ := callRequest(t, requestID, "")
		assert.Equal(t, http.StatusNotFound, status)
		assert.Equal(t, service.ReceiptErrRequestNotFound, receiptCode(t, status, body))
	})

	t.Run("a hold reclaimed before the call settled is flagged", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.hold(t, requestID, receiptTestToken, 50, model.TokenQuotaHoldSourceSync, model.TokenQuotaHoldStatusReleased,
			model.TokenQuotaHoldReleasedByReclaim, requestID)
		f.log(t, receiptTestUser, model.LogTypeConsume, 42, requestID, `{}`)
		status, body, _ := callRequest(t, requestID, "")
		require.Equal(t, http.StatusOK, status, body)
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, 42, quotaValue(receipt.Settlement.NetChargedQuota))
		assert.True(t, receipt.Hold.ReleasedBeforeSettle)
		assert.Equal(t, []string{service.ReceiptWarnHoldReclaimed}, receipt.Warnings)
	})

	t.Run("a refund under the same request id is one entry and lowers the net", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.log(t, receiptTestUser, model.LogTypeConsume, 50, requestID,
			`{"wischoicer":{"internal_function":true,"source_service":"content-workstation","app_user_id":"app-1","biz_task_id":"biz-1","account_id":"acct-1","feature_code":"image_creation","operation_code":"image_creation.transcribe"}}`)
		f.log(t, receiptTestUser, model.LogTypeRefund, 20, requestID, `{}`)
		status, body, _ := callRequest(t, requestID, "")
		require.Equal(t, http.StatusOK, status, body)
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.Equal(t, service.ReceiptKindCharge, receipt.Settlement.Kind)
		assert.Equal(t, 30, quotaValue(receipt.Settlement.NetChargedQuota))
		assert.Equal(t, 20, quotaValue(receipt.Settlement.RefundQuota))
		require.Len(t, receipt.Entries, 2)
		assert.Equal(t, requestID+"#request", receipt.Entries[0].EntryID)
		assert.Equal(t, "consume", receipt.Entries[0].Type)
		assert.Equal(t, requestID+"#refund", receipt.Entries[1].EntryID)
		assert.Equal(t, "refund", receipt.Entries[1].Type)
		// 归因取自日志：同步调用没有任务行可读。
		require.NotNil(t, receipt.Attribution)
		assert.Equal(t, "acct-1", receipt.Attribution.AccountID)
		assert.Equal(t, "biz-1", receipt.Attribution.BizTaskID)
		assert.Equal(t, "image_creation", receipt.Attribution.FeatureCode)
	})

	t.Run("R4 logs unavailable degrades to the hold when there is one", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.hold(t, requestID, receiptTestToken, 50, model.TokenQuotaHoldSourceSync, model.TokenQuotaHoldStatusReleased,
			model.TokenQuotaHoldReleasedBySettle, requestID)
		callback := "test:receipt_log_read_failure"
		require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
			if tx.Statement.Schema != nil && strings.HasSuffix(tx.Statement.Schema.Table, "logs") {
				_ = tx.AddError(errors.New("injected logs read failure"))
			}
		}))
		t.Cleanup(func() { _ = f.db.Callback().Query().Remove(callback) })

		status, body, _ := callRequest(t, requestID, "")
		require.Equal(t, http.StatusOK, status, body)
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final, "the hold released by settle is enough to call it final")
		assert.Equal(t, service.ReceiptAmountUnavailable, receipt.Settlement.AmountSource)
		assert.Nil(t, receipt.Settlement.FinalQuota)
		require.Len(t, receipt.Entries, 1, "a stable #request entry remains when the log cannot be read")
		assert.Equal(t, requestID+"#request", receipt.Entries[0].EntryID)
		assert.Equal(t, "request", receipt.Entries[0].Stage)
		assert.Equal(t, "consume", receipt.Entries[0].Type)
		assert.Equal(t, 50, receipt.Entries[0].Quota)
		assert.Nil(t, receipt.Entries[0].LogID, "no log was read: log_id is null")
		assert.Contains(t, receipt.Warnings, service.ReceiptWarnLogsUnavailable)
		assert.Contains(t, receipt.Warnings, service.ReceiptWarnAmountUnavailable)
		assert.Equal(t, service.ReceiptHoldReleased, receipt.Hold.Status)

		// 连 hold 都没有：无从判断这次调用是否存在，仍是查询失败。
		status, body, _ = callRequest(t, "20261220120000000000000000req00077", "")
		assert.Equal(t, http.StatusInternalServerError, status)
		assert.Equal(t, service.ReceiptErrQueryFailed, receiptCode(t, status, body))
	})

	t.Run("require=terminal on a submission", func(t *testing.T) {
		f := setupReceiptTest(t)
		// 未知提交不是终态；上游明确拒绝是终态。
		f.intent(t, receiptTestUser, receiptTestToken, "key-unknown", model.TaskSubmitIntentStateUnknown, "")
		f.intent(t, receiptTestUser, receiptTestToken, "key-rejected", model.TaskSubmitIntentStateRejected, "")
		status, body, _ := callSubmit(t, receiptTestUser, receiptTestToken, "key-unknown", "&require=terminal")
		assert.Equal(t, http.StatusConflict, status, body)
		assert.Equal(t, service.ReceiptErrTaskNotTerminal, receiptCode(t, status, body))
		status, body, _ = callSubmit(t, receiptTestUser, receiptTestToken, "key-rejected", "&require=terminal")
		require.Equal(t, http.StatusOK, status, body)
		assert.Equal(t, service.ReceiptStateRefunded, decodeReceipt(t, body).Settlement.State)
	})

	t.Run("unknown request id is 404", func(t *testing.T) {
		setupReceiptTest(t)
		status, body, _ := callRequest(t, "20261220120000000000000000unknown1", "")
		assert.Equal(t, http.StatusNotFound, status)
		assert.Equal(t, service.ReceiptErrRequestNotFound, receiptCode(t, status, body))
	})

	t.Run("ownership is by token", func(t *testing.T) {
		f := setupReceiptTest(t)
		// 同用户的另一个令牌发起的调用：403，不给出任何金额。
		f.hold(t, requestID, receiptTestOtherToken, 50, model.TokenQuotaHoldSourceSync, model.TokenQuotaHoldStatusActive, "", requestID)
		status, body, _ := callRequest(t, requestID, "")
		assert.Equal(t, http.StatusForbidden, status)
		assert.Equal(t, service.ReceiptErrTaskNotOwnedByToken, receiptCode(t, status, body))

		// 别的用户的调用：与不存在统一为 404。
		mustCreate(t, f.db, &model.TokenQuotaHold{HoldID: "req_foreign", UserId: receiptTestOtherUser, TokenId: receiptTestOtherUserT,
			Quota: 50, Source: model.TokenQuotaHoldSourceSync, Status: model.TokenQuotaHoldStatusActive, ReservedAt: common.GetTimestamp(), RequestId: "req_foreign"})
		status, body, _ = callRequest(t, "req_foreign", "")
		assert.Equal(t, http.StatusNotFound, status)
		assert.Equal(t, service.ReceiptErrTaskNotFound, receiptCode(t, status, body))

		// hold 是本令牌的，同一请求 ID 下的日志却记着别的令牌：同样拒绝。
		f.hold(t, "req_mixed", receiptTestToken, 50, model.TokenQuotaHoldSourceSync, model.TokenQuotaHoldStatusReleased,
			model.TokenQuotaHoldReleasedBySettle, "req_mixed")
		mustCreate(t, f.db, &model.Log{UserId: receiptTestUser, TokenId: receiptTestOtherToken, CreatedAt: common.GetTimestamp(),
			Type: model.LogTypeConsume, ModelName: "test-model", Quota: 42, RequestId: "req_mixed", Other: `{}`})
		status, body, _ = callRequest(t, "req_mixed", "")
		assert.Equal(t, http.StatusForbidden, status)
		assert.Equal(t, service.ReceiptErrTaskNotOwnedByToken, receiptCode(t, status, body))
	})
}

// 提交回执（§2.7）：用幂等键定位提交，含提交结果未知的提交。
func TestTaskSubmitReceipt(t *testing.T) {
	t.Run("7 unknown submission keeps the hold and needs review", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.intent(t, receiptTestUser, receiptTestToken, "key/unknown", model.TaskSubmitIntentStateUnknown, "task_public_unknown")
		f.hold(t, "task_public_unknown", receiptTestToken, 50, model.TokenQuotaHoldSourceTask, model.TokenQuotaHoldStatusReleased,
			model.TokenQuotaHoldReleasedBySettle, "")
		status, body, _ := callSubmit(t, receiptTestUser, receiptTestToken, "key/unknown", "")
		require.Equal(t, http.StatusOK, status)
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateSubmitUnknown, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Authoritative)
		assert.False(t, receipt.Settlement.Final)
		assert.True(t, receipt.Settlement.NeedsReview)
		assert.Equal(t, 50, quotaValue(receipt.Settlement.PreQuota))
		assert.Equal(t, service.ReceiptHoldReleased, receipt.Hold.Status)
		assert.Equal(t, model.TokenQuotaHoldReleasedBySettle, receipt.Hold.ReleasedBy)
		assert.Equal(t, service.ReceiptSubjectSubmitIntent, receipt.Subject.Kind)
		assert.Equal(t, "key/unknown", receipt.Subject.ID)
		assert.Equal(t, "key/unknown", receipt.Subject.IdempotencyKey)
		assert.Nil(t, receipt.Task)
	})

	t.Run("provider rejected is not an unknown submission", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.intent(t, receiptTestUser, receiptTestToken, "key-rejected", model.TaskSubmitIntentStateRejected, "")
		_, body, _ := callSubmit(t, receiptTestUser, receiptTestToken, "key-rejected", "")
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateRefunded, receipt.Settlement.State)
		assert.NotEqual(t, service.ReceiptStateSubmitUnknown, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final, "the refund ran inside the submit request and is not tracked")
		assert.False(t, receipt.Settlement.Authoritative)
		assert.Equal(t, service.ReceiptReasonSubmitRejected, receipt.Settlement.Reason)
	})

	t.Run("recording submission is pending and not authoritative", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.intent(t, receiptTestUser, receiptTestToken, "key-recording", model.TaskSubmitIntentStateRecording, "")
		_, body, _ := callSubmit(t, receiptTestUser, receiptTestToken, "key-recording", "")
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStatePending, receipt.Settlement.State)
		assert.False(t, receipt.Settlement.Final)
		assert.False(t, receipt.Settlement.Authoritative)
	})

	t.Run("accepted submission points at the task receipt", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
		f.settle(task, 50)
		f.intent(t, receiptTestUser, receiptTestToken, "key/accepted", model.TaskSubmitIntentStateAccepted, task.TaskID)
		status, body, _ := callSubmit(t, receiptTestUser, receiptTestToken, "key/accepted", "")
		require.Equal(t, http.StatusOK, status)
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptSubjectTask, receipt.Subject.Kind, "the caller switches to the task receipt")
		assert.Equal(t, task.TaskID, receipt.Subject.ID)
		assert.Equal(t, "key/accepted", receipt.Subject.IdempotencyKey)
		assert.True(t, receipt.Settlement.Final)

		status, body, _ = callSubmit(t, receiptTestUser, receiptTestOtherToken, "key/accepted", "")
		assert.Equal(t, http.StatusForbidden, status, "another token of the same user cannot read it")
		assert.Equal(t, service.ReceiptErrTaskNotOwnedByToken, receiptCode(t, status, body))
	})

	t.Run("ownership ambiguity and validation", func(t *testing.T) {
		f := setupReceiptTest(t)
		f.intent(t, receiptTestUser, receiptTestOtherToken, "key-foreign", model.TaskSubmitIntentStateUnknown, "")
		f.intent(t, receiptTestUser, 0, "key-legacy", model.TaskSubmitIntentStateUnknown, "")
		f.intentFor(t, receiptTestUser, receiptTestToken, "op-a", "key-ambiguous", model.TaskSubmitIntentStateUnknown, "")
		f.intentFor(t, receiptTestUser, receiptTestToken, "op-b", "key-ambiguous", model.TaskSubmitIntentStateRejected, "")

		status, body, _ := callSubmit(t, receiptTestUser, receiptTestToken, "key-foreign", "")
		assert.Equal(t, http.StatusForbidden, status)
		assert.Equal(t, service.ReceiptErrTaskNotOwnedByToken, receiptCode(t, status, body))

		status, body, _ = callSubmit(t, receiptTestUser, receiptTestToken, "key-legacy", "")
		assert.Equal(t, http.StatusNotFound, status, "an intent written before the token column belongs to no token")
		assert.Equal(t, service.ReceiptErrTaskNotFound, receiptCode(t, status, body))

		status, _, _ = callSubmit(t, receiptTestOtherUser, receiptTestOtherUserT, "key-foreign", "")
		assert.Equal(t, http.StatusNotFound, status, "another user's intents are invisible")

		status, body, _ = callSubmit(t, receiptTestUser, receiptTestToken, "key-ambiguous", "")
		assert.Equal(t, http.StatusConflict, status)
		assert.Equal(t, service.ReceiptErrIdempotencyKeyAmbiguous, receiptCode(t, status, body))

		status, body, _ = callSubmit(t, receiptTestUser, receiptTestToken, "", "")
		assert.Equal(t, http.StatusBadRequest, status)
		assert.Equal(t, service.ReceiptErrInvalidRequest, receiptCode(t, status, body))

		status, _, _ = callSubmit(t, receiptTestUser, receiptTestToken, strings.Repeat("k", 192), "")
		assert.Equal(t, http.StatusBadRequest, status)

		status, body, _ = callSubmit(t, receiptTestUser, receiptTestToken, "key-missing", "?require=settled")
		assert.Equal(t, http.StatusNotFound, status, "a missing subject is 404, not a require conflict")
		assert.Equal(t, service.ReceiptErrTaskNotFound, receiptCode(t, status, body))
	})
}

// manual_review 的处置入口：只记录人工结论，不自动动钱；操作写审计。
// 终态 CAS 之前建的台账行：任务还没到终态时回执是 not_terminal，并带上这一行，等待处理的人能对上号。
func TestTaskReceipt_RunningTaskWithALedgerRowIsNotTerminal(t *testing.T) {
	f := setupReceiptTest(t)
	// 回滚窗口：标记已被整行写回抹掉，台账行还在。
	task := f.task(t, model.TaskStatusInProgress, 80, receiptTestToken, func(task *model.Task) { task.PrivateData.SettlementVersion = 0 })
	ledger, err := model.EnsureTaskTerminalLedger(task.ID, 80)
	require.NoError(t, err)

	receipt := taskReceipt(t, task)
	assert.Equal(t, service.ReceiptStateNotTerminal, receipt.Settlement.State)
	assert.False(t, receipt.Settlement.Final)
	assert.True(t, receipt.Settlement.Authoritative, "a task with a ledger row is tracked even if the marker is gone")
	assert.Equal(t, ledger.ID, receipt.Settlement.RecordID)
	assert.Equal(t, 80, quotaValue(receipt.Settlement.PreQuota))
	assert.Nil(t, receipt.Settlement.NetChargedQuota)
}

func TestTaskSubmitReceipt_AcceptedSubmissionNeedsItsTask(t *testing.T) {
	f := setupReceiptTest(t)
	// 已被接受却没有任务 ID 的意向行指向不了任何任务；任务行不在了也一样。两种都是 404。
	f.intent(t, receiptTestUser, receiptTestToken, "key-no-task-id", model.TaskSubmitIntentStateAccepted, "")
	status, body, _ := callSubmit(t, receiptTestUser, receiptTestToken, "key-no-task-id", "")
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, service.ReceiptErrTaskNotFound, receiptCode(t, status, body))

	f.intent(t, receiptTestUser, receiptTestToken, "key-vanished", model.TaskSubmitIntentStateAccepted, "task_never_stored")
	status, body, _ = callSubmit(t, receiptTestUser, receiptTestToken, "key-vanished", "")
	assert.Equal(t, http.StatusNotFound, status)
	assert.Equal(t, service.ReceiptErrTaskNotFound, receiptCode(t, status, body))
}

func TestTaskSettlementReviewEndpoints(t *testing.T) {
	callAdmin := func(t *testing.T, handler gin.HandlerFunc, method, target, body string, params gin.Params) (int, string, *gin.Context) {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("id", 1)
		c.Set("role", common.RoleRootUser)
		c.Params = params
		c.Request = httptest.NewRequest(method, target, strings.NewReader(body))
		handler(c)
		return recorder.Code, recorder.Body.String(), c
	}
	resolutionPath := func(ledgerID int64) (string, gin.Params) {
		return fmt.Sprintf("/api/task-settlement-reviews/%d/resolutions", ledgerID),
			gin.Params{{Key: "id", Value: fmt.Sprint(ledgerID)}}
	}
	reviewedRow := func(t *testing.T, f *receiptFixture, kind string) (*model.Task, *model.TaskBillingLedger) {
		t.Helper()
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		plan := &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal, Kind: kind, PreQuota: 50, FinalQuota: 50}
		_, err = model.SendTaskTerminalLedgerToReview(ledger.ID, model.TaskTerminalReasonRollbackUnverified, []string{model.BillingStatePending}, plan, common.GetTimestamp())
		require.NoError(t, err)
		return task, ledger
	}

	t.Run("list shows what the operator needs", func(t *testing.T) {
		f := setupReceiptTest(t)
		task, _ := reviewedRow(t, f, "")
		code, body, _ := callAdmin(t, ListTaskSettlementReviews, http.MethodGet, "/api/task-settlement-reviews?page=1&pageSize=20", "", nil)
		require.Equal(t, http.StatusOK, code)
		var listed struct {
			Success bool `json:"success"`
			Data    struct {
				Page     int              `json:"page"`
				PageSize int              `json:"pageSize"`
				Total    int              `json:"total"`
				Items    []map[string]any `json:"items"`
			} `json:"data"`
		}
		require.NoError(t, common.UnmarshalJsonStr(body, &listed))
		assert.True(t, listed.Success)
		assert.Equal(t, 1, listed.Data.Total)
		assert.Equal(t, 20, listed.Data.PageSize)
		require.Len(t, listed.Data.Items, 1)
		item := listed.Data.Items[0]
		for _, key := range []string{"ledgerId", "taskDbId", "taskId", "userId", "username", "quota", "reason", "lastError", "phase", "planKind", "attempts", "createdAt", "updatedAt"} {
			assert.Contains(t, item, key)
		}
		assert.Equal(t, float64(task.ID), item["taskDbId"])
		assert.Equal(t, task.TaskID, item["taskId"])
		assert.Equal(t, float64(receiptTestUser), item["userId"])
		assert.Equal(t, "receipt-user", item["username"])
		assert.Equal(t, float64(50), item["quota"])
		assert.Equal(t, model.TaskTerminalReasonRollbackUnverified, item["reason"])
		assert.Equal(t, model.TaskTerminalPhaseTerminal, item["phase"])
	})

	t.Run("list paging is clamped and a missing task is reported", func(t *testing.T) {
		f := setupReceiptTest(t)
		task, _ := reviewedRow(t, f, "")
		require.NoError(t, f.db.Unscoped().Delete(&model.Task{}, task.ID).Error)

		code, body, _ := callAdmin(t, ListTaskSettlementReviews, http.MethodGet, "/api/task-settlement-reviews?page=0&pageSize=5000", "", nil)
		require.Equal(t, http.StatusOK, code, body)
		var listed struct {
			Success bool `json:"success"`
			Data    struct {
				Page     int              `json:"page"`
				PageSize int              `json:"pageSize"`
				Items    []map[string]any `json:"items"`
			} `json:"data"`
		}
		require.NoError(t, common.UnmarshalJsonStr(body, &listed))
		assert.Equal(t, 1, listed.Data.Page)
		assert.Equal(t, 200, listed.Data.PageSize)
		require.Len(t, listed.Data.Items, 1)
		assert.Equal(t, true, listed.Data.Items[0]["taskMissing"], "the operator sees that the task row is gone")
		assert.Nil(t, listed.Data.Items[0]["taskId"])
	})

	t.Run("funds untouched hands the row back to the sweep", func(t *testing.T) {
		f := setupReceiptTest(t)
		task, ledger := reviewedRow(t, f, "")
		wallet := f.wallet(t)

		target, params := resolutionPath(ledger.ID)
		code, _, c := callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_untouched","note":"wallet shows the reserve"}`, params)
		require.Equal(t, http.StatusOK, code)
		assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyAuditLogged), "the resolution is audited")
		assert.Equal(t, wallet, f.wallet(t), "the endpoint itself moves no money")

		stored, err := model.GetTaskTerminalLedgerByID(ledger.ID)
		require.NoError(t, err)
		assert.Equal(t, model.BillingStatePending, stored.State)
		plan, err := model.DecodeTaskTerminalPlan(stored.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, model.TaskTerminalKindRefund, plan.Kind, "an executable plan is persisted for the sweep")
		require.NotNil(t, plan.ManualResolution)
		assert.Equal(t, "wallet shows the reserve", plan.ManualResolution.Note)

		ageReceiptLedger(t, ledger.ID, taskTerminalSettleGraceForTest+1)
		summary, err := service.RunTaskSettlementSweepOnce(context.Background(), common.GetTimestamp())
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Applied)
		assert.Equal(t, wallet+50, f.wallet(t), "the sweep refunds exactly once")
		_, body, _ := callTask(t, receiptTestToken, task.TaskID, "")
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateRefunded, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
	})

	t.Run("funds handled closes the row as applied", func(t *testing.T) {
		f := setupReceiptTest(t)
		task, ledger := reviewedRow(t, f, model.TaskTerminalKindRefund)
		wallet := f.wallet(t)

		target, params := resolutionPath(ledger.ID)
		code, body, c := callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_handled","net_quota":0,"note":"refunded by hand"}`, params)
		require.Equal(t, http.StatusOK, code)
		assert.Contains(t, body, `"state":"applied"`)
		assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyAuditLogged))
		assert.Equal(t, wallet, f.wallet(t), "recording a conclusion moves no money")
		_, body, _ = callTask(t, receiptTestToken, task.TaskID, "")
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateRefunded, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final, "the receipt follows the manual conclusion")
		assert.Equal(t, 50, quotaValue(receipt.Settlement.RefundQuota))
		assert.Equal(t, service.ReceiptReasonManualConfirmed, receipt.Settlement.Reason)
		ageReceiptLedger(t, ledger.ID, taskTerminalSettleGraceForTest+1)
		summary, err := service.RunTaskSettlementSweepOnce(context.Background(), common.GetTimestamp())
		require.NoError(t, err)
		assert.Zero(t, summary.Applied+summary.SentToReview, "a resolved row is never replayed")

		// 已经处置过的行不能重复处置。
		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{"decision":"funds_handled","net_quota":0}`, params)
		assert.Equal(t, http.StatusConflict, code)
	})

	t.Run("funds handled reports the net the operator declared, not the plan", func(t *testing.T) {
		// 同一条全额退款的方案：操作者核对后认定这笔钱应当照收。回执不能报成退款。
		f := setupReceiptTest(t)
		task, ledger := reviewedRow(t, f, model.TaskTerminalKindRefund)

		target, params := resolutionPath(ledger.ID)
		code, body, _ := callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_handled","net_quota":50,"note":"the charge stands"}`, params)
		require.Equal(t, http.StatusOK, code, body)
		_, body, _ = callTask(t, receiptTestToken, task.TaskID, "")
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.Equal(t, service.ReceiptKindNone, receipt.Settlement.Kind)
		assert.Equal(t, 50, quotaValue(receipt.Settlement.NetChargedQuota))
		assert.Equal(t, 0, quotaValue(receipt.Settlement.RefundQuota))
		assert.True(t, receipt.Settlement.Final)
	})

	t.Run("a submit stage row only closes as funds handled", func(t *testing.T) {
		// 提交即终态的行没有终态 CAS，它的方案只能在提交请求里执行；交回扫描没有谁会接手。
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 0, receiptTestToken)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 0)
		require.NoError(t, err)
		plan := &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseSubmit,
			Kind: model.TaskTerminalKindRefund, PreQuota: 30, FinalQuota: 0}
		_, err = model.SendTaskTerminalLedgerToReview(ledger.ID, model.TaskTerminalReasonSubmitSettlementFailed,
			[]string{model.BillingStatePending}, plan, common.GetTimestamp())
		require.NoError(t, err)

		target, params := resolutionPath(ledger.ID)
		code, _, _ := callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_untouched","note":"the wallet was not refunded"}`, params)
		assert.Equal(t, http.StatusConflict, code, "the row must stay in review instead of looping back to the sweep")
		stored, err := model.GetTaskTerminalLedgerByID(ledger.ID)
		require.NoError(t, err)
		assert.Equal(t, model.BillingStateManualReview, stored.State)

		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{"decision":"funds_handled","net_quota":0}`, params)
		require.Equal(t, http.StatusOK, code)
		_, body, _ := callTask(t, receiptTestToken, task.TaskID, "")
		receipt := decodeReceipt(t, body)
		assert.Equal(t, service.ReceiptStateRefunded, receipt.Settlement.State)
		assert.Equal(t, 30, quotaValue(receipt.Settlement.RefundQuota))
		assert.True(t, receipt.Settlement.Final)
	})

	t.Run("B1 funds untouched is 409 once the funding step moved money", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		plan := &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal,
			Kind: model.TaskTerminalKindRefund, PreQuota: 50, FinalQuota: 0, FundingStep: model.TaskTerminalFundingStepMoved}
		_, err = model.SendTaskTerminalLedgerToReview(ledger.ID, model.TaskTerminalReasonWritebackIncomplete, []string{model.BillingStatePending}, plan, common.GetTimestamp())
		require.NoError(t, err)
		wallet := f.wallet(t)

		target, params := resolutionPath(ledger.ID)
		code, body, _ := callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_untouched","note":"wallet was refunded"}`, params)
		assert.Equal(t, http.StatusConflict, code, body)
		assert.Contains(t, body, "funds_handled")
		stored, err := model.GetTaskTerminalLedgerByID(ledger.ID)
		require.NoError(t, err)
		assert.Equal(t, model.BillingStateManualReview, stored.State)
		assert.Equal(t, wallet, f.wallet(t))

		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_handled","net_quota":0,"note":"verified refund"}`, params)
		require.Equal(t, http.StatusOK, code)
		receipt := taskReceipt(t, task)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, service.ReceiptStateRefunded, receipt.Settlement.State)
	})

	t.Run("B2 funds untouched is 409 when the sweep has no plan it could execute", func(t *testing.T) {
		f := setupReceiptTest(t)
		// 成功且带用量快照的任务没有存储方案：它的差额只能靠轮询结果，轮询结果已丢。
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken, func(task *model.Task) {
			task.PrivateData.BillingContext = &model.TaskBillingContext{TieredSnapshot: &billingexpr.BillingSnapshot{
				ExprString: `tier("base", 1)`, ExprHash: "hash", GroupRatio: 1, QuotaPerUnit: 1, ExprVersion: 1, TaskUsageBilling: true,
			}}
		})
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		_, err = model.SendTaskTerminalLedgerToReview(ledger.ID, model.TaskTerminalReasonUsageResultLost, []string{model.BillingStatePending},
			&model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal}, common.GetTimestamp())
		require.NoError(t, err)

		target, params := resolutionPath(ledger.ID)
		code, body, _ := callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{"decision":"funds_untouched","note":"nothing moved"}`, params)
		assert.Equal(t, http.StatusConflict, code, body)
		assert.Contains(t, body, "no settlement it can execute")
		stored, err := model.GetTaskTerminalLedgerByID(ledger.ID)
		require.NoError(t, err)
		assert.Equal(t, model.BillingStateManualReview, stored.State, "the row stays in review instead of bouncing pending -> review")
		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{"decision":"funds_handled","net_quota":50}`, params)
		require.Equal(t, http.StatusOK, code)
	})

	t.Run("R2 a corrupt snapshot is listed as unreadable and can be closed", func(t *testing.T) {
		f := setupReceiptTest(t)
		task, ledger := reviewedRow(t, f, model.TaskTerminalKindRefund)
		require.NoError(t, f.db.Model(&model.TaskBillingLedger{}).Where("id = ?", ledger.ID).Update("billing_snapshot", json.RawMessage("[]")).Error)

		code, body, _ := callAdmin(t, ListTaskSettlementReviews, http.MethodGet, "/api/task-settlement-reviews", "", nil)
		require.Equal(t, http.StatusOK, code, body)
		var listed struct {
			Success bool `json:"success"`
			Data    struct {
				Items []map[string]any `json:"items"`
			} `json:"data"`
		}
		require.NoError(t, common.UnmarshalJsonStr(body, &listed))
		require.Len(t, listed.Data.Items, 1)
		item := listed.Data.Items[0]
		assert.Equal(t, true, item["planUnreadable"])
		assert.Equal(t, model.TaskTerminalReasonPlanUnreadable, item["reason"])
		assert.Equal(t, float64(50), item["quota"])

		// 回执不 panic：坏快照按待人工核对返回并带警告。
		receipt := taskReceipt(t, task)
		assert.Equal(t, service.ReceiptStateManualReview, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.NeedsReview)
		assert.Equal(t, service.ReceiptReasonPlanUnreadable, receipt.Settlement.Reason)
		assert.Contains(t, receipt.Warnings, service.ReceiptWarnPlanUnreadable)

		// 人工收口把它重写成可读文档。
		target, params := resolutionPath(ledger.ID)
		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_handled","net_quota":0,"note":"refunded offline"}`, params)
		require.Equal(t, http.StatusOK, code)
		final := taskReceipt(t, task)
		assert.True(t, final.Settlement.Final)
		assert.Equal(t, service.ReceiptStateRefunded, final.Settlement.State)
		assert.Equal(t, service.ReceiptReasonManualConfirmed, final.Settlement.Reason)
		assert.NotContains(t, final.Warnings, service.ReceiptWarnPlanUnreadable)
	})

	t.Run("R11 review endpoints report internal errors as 500", func(t *testing.T) {
		f := setupReceiptTest(t)
		_, ledger := reviewedRow(t, f, "")
		failing := func(t *testing.T, name string) {
			t.Helper()
			require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
				if tx.Statement.Schema != nil && strings.HasSuffix(tx.Statement.Schema.Table, "task_billing_ledgers") {
					_ = tx.AddError(errors.New("injected ledger read failure"))
				}
			}))
			t.Cleanup(func() { _ = f.db.Callback().Query().Remove(name) })
		}

		failing(t, "test:review_list_read_failure")
		code, body, _ := callAdmin(t, ListTaskSettlementReviews, http.MethodGet, "/api/task-settlement-reviews", "", nil)
		assert.Equal(t, http.StatusInternalServerError, code, body)
		var parsed map[string]any
		require.NoError(t, common.UnmarshalJsonStr(body, &parsed))
		assert.Equal(t, false, parsed["success"])

		failing(t, "test:review_resolve_read_failure")
		target, params := resolutionPath(ledger.ID)
		code, body, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{"decision":"funds_handled","net_quota":0}`, params)
		assert.Equal(t, http.StatusInternalServerError, code, body)
		require.NoError(t, common.UnmarshalJsonStr(body, &parsed))
		assert.Equal(t, false, parsed["success"])
	})

	t.Run("B1' funds untouched is 409 while the funding step has no recorded outcome", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		plan := &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal,
			Kind: model.TaskTerminalKindRefund, PreQuota: 50, FinalQuota: 0}
		claimed, err := model.ClaimTaskTerminalLedger(ledger.ID, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, claimed)
		// 动钱之前写入本轮的 moving 标记；进程恰好在资金调用与收尾之间死掉，行停在 applying。
		marked, err := model.MarkTaskTerminalFundingStarted(ledger.ID, plan, 1, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, marked)
		stuck, err := model.GetTaskTerminalLedgerByID(ledger.ID)
		require.NoError(t, err)
		sent, err := model.SendStuckTaskTerminalLedgerToReview(stuck, model.TaskTerminalReasonApplyingStuck, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, sent)

		code, body, _ := callAdmin(t, ListTaskSettlementReviews, http.MethodGet, "/api/task-settlement-reviews", "", nil)
		require.Equal(t, http.StatusOK, code, body)
		var listed struct {
			Data struct {
				Items []map[string]any `json:"items"`
			} `json:"data"`
		}
		require.NoError(t, common.UnmarshalJsonStr(body, &listed))
		require.Len(t, listed.Data.Items, 1)
		assert.Equal(t, model.TaskTerminalFundingStepMoving, listed.Data.Items[0]["fundingStep"], "the operator sees that the outcome is unknown")

		wallet := f.wallet(t)
		target, params := resolutionPath(ledger.ID)
		code, body, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_untouched","note":"probably fine"}`, params)
		assert.Equal(t, http.StatusConflict, code, body)
		assert.Contains(t, body, "outcome is unknown")

		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_handled","net_quota":0,"note":"refund verified in the wallet"}`, params)
		require.Equal(t, http.StatusOK, code)
		assert.Equal(t, wallet, f.wallet(t), "the endpoint moves no money")
		receipt := taskReceipt(t, task)
		assert.True(t, receipt.Settlement.Final)
	})

	t.Run("B1' the list does not present an earlier attempt's marker as the current one", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		// 更早轮次留下的 not_moved（行还没到过那个轮次）：对当前轮次不构成说法，按空展示。
		plan := &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal,
			FundingStep: model.TaskTerminalFundingStepNotMoved, FundingAttempt: 5}
		sent, err := model.SendTaskTerminalLedgerToReview(ledger.ID, model.TaskTerminalReasonRollbackUnverified, []string{model.BillingStatePending}, plan, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, sent)

		code, body, _ := callAdmin(t, ListTaskSettlementReviews, http.MethodGet, "/api/task-settlement-reviews", "", nil)
		require.Equal(t, http.StatusOK, code, body)
		var listed struct {
			Data struct {
				Items []map[string]any `json:"items"`
			} `json:"data"`
		}
		require.NoError(t, common.UnmarshalJsonStr(body, &listed))
		require.Len(t, listed.Data.Items, 1)
		assert.Empty(t, listed.Data.Items[0]["fundingStep"], "a marker of another attempt is not shown as fact")

		target, params := resolutionPath(ledger.ID)
		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_untouched","note":"wallet untouched"}`, params)
		assert.Equal(t, http.StatusOK, code, "the current attempt never started, so the row may go back to the sweep")
	})

	t.Run("R2 an applied row with an unreadable snapshot closes as funds handled", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		claimed, err := model.ClaimTaskTerminalLedger(ledger.ID, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, claimed)
		plan := &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal,
			Kind: model.TaskTerminalKindRefund, PreQuota: 50, FinalQuota: 0}
		require.NoError(t, model.FinishTaskTerminalLedger(ledger.ID, plan, 1, common.GetTimestamp()))
		require.NoError(t, f.db.Model(&model.TaskBillingLedger{}).Where("id = ?", ledger.ID).Update("billing_snapshot", json.RawMessage("[]")).Error)

		receipt := taskReceipt(t, task)
		assert.Equal(t, service.ReceiptStateManualReview, receipt.Settlement.State)
		assert.Equal(t, ledger.ID, receipt.Settlement.RecordID)

		target, params := resolutionPath(ledger.ID)
		code, _, _ := callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_untouched","note":"nothing moved"}`, params)
		assert.Equal(t, http.StatusConflict, code)
		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target,
			`{"decision":"funds_handled","net_quota":0,"note":"rewritten"}`, params)
		require.Equal(t, http.StatusOK, code)
		final := taskReceipt(t, task)
		assert.True(t, final.Settlement.Final)
		assert.Equal(t, service.ReceiptReasonManualConfirmed, final.Settlement.Reason)
		assert.NotContains(t, final.Warnings, service.ReceiptWarnPlanUnreadable)
	})

	t.Run("invalid input is rejected", func(t *testing.T) {
		f := setupReceiptTest(t)
		_, pending := reviewedRow(t, f, "")
		// 让这一行回到 pending：不在待处理状态的行不能被处置。
		ok, err := model.ResolveTaskTerminalLedgerReview(pending.ID, model.TaskTerminalReviewDecisionFundsUntouched, 0, nil, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, ok)

		target, params := resolutionPath(pending.ID)
		code, _, _ := callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{"decision":"funds_untouched"}`, params)
		assert.Equal(t, http.StatusConflict, code, "only a manual_review row can be resolved")

		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{"decision":"refund_now"}`, params)
		assert.Equal(t, http.StatusBadRequest, code)

		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{"decision":"funds_handled","note":"`+strings.Repeat("n", 501)+`"}`, params)
		assert.Equal(t, http.StatusBadRequest, code)

		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{broken`, params)
		assert.Equal(t, http.StatusBadRequest, code)

		// 人工收口必须带上核对后的净实扣。
		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{"decision":"funds_handled"}`, params)
		assert.Equal(t, http.StatusBadRequest, code)
		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, target, `{"decision":"funds_handled","net_quota":-1}`, params)
		assert.Equal(t, http.StatusBadRequest, code)

		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, "/api/task-settlement-reviews/999999/resolutions",
			`{"decision":"funds_handled","net_quota":0}`, gin.Params{{Key: "id", Value: "999999"}})
		assert.Equal(t, http.StatusNotFound, code)

		code, _, _ = callAdmin(t, ResolveTaskSettlementReview, http.MethodPost, "/api/task-settlement-reviews/x/resolutions",
			`{"decision":"funds_handled"}`, gin.Params{{Key: "id", Value: "x"}})
		assert.Equal(t, http.StatusBadRequest, code)
	})
}

// fee-read 明细（§2.9）带 log_id、task_id、request_id；客户侧 self 接口在线上不回请求链路 ID（WIS-514）。
func TestFeatureUsageDetails_FeeReadCarriesReceiptIdentifiers(t *testing.T) {
	previousDB, previousLogDB := model.DB, model.LOG_DB
	db, _ := openTaskDialectDatabase(t, &model.Log{}, &model.Token{})
	model.DB, model.LOG_DB = db, db
	t.Cleanup(func() { model.DB, model.LOG_DB = previousDB, previousLogDB })
	base := int64(1_700_000_900)
	const unattributedSubKeyID = 126
	// submit 阶段的链路 ID 取日志顶层列；settle / refund 阶段复用提交快照。
	const attribution = `"internal_function":true,"source_service":"content-workstation","feature_code":"image_creation","operation_code":"image_creation.transcribe","biz_task_id":"biz-fee","account_id":"acct","app_user_id":"app-fee"`
	mustCreate(t, db, &model.Log{UserId: receiptTestUser, CreatedAt: base + 5, Type: model.LogTypeConsume, ModelName: "test-model", Quota: 90, RequestId: "req-fee",
		Other: `{"task_id":"task_fee_read","wischoicer":{` + attribution + `,"billing_stage":"submit"}}`})
	mustCreate(t, db, &model.Log{UserId: receiptTestUser, CreatedAt: base + 6, Type: model.LogTypeRefund, ModelName: "test-model", Quota: 30, RequestId: "req-fee",
		Other: `{"task_id":"task_fee_read","wischoicer":{` + attribution + `,"request_id":"req-fee","billing_stage":"refund"}}`})
	mustCreate(t, db, &model.Log{UserId: receiptTestUser, CreatedAt: base + 7, Type: model.LogTypeConsume, ModelName: "test-model", Quota: 12, RequestId: "req-image",
		Other: `{"wischoicer":{` + attribution + `,"billing_stage":"request"}}`})

	mustCreate(t, db, &model.Log{UserId: receiptTestUser, CreatedAt: base + 8, Type: model.LogTypeConsume, ModelName: "test-model", Quota: 88, TokenId: unattributedSubKeyID, TokenName: "unattributed-sub-key", RequestId: "req-unattr",
		Other: `{"request_path":"/v1/tasks/_auto"}`})

	type item struct {
		model.FeatureUsageDetailItem
		RequestID         *string `json:"request_id"`
		UpstreamRequestID *string `json:"upstream_request_id"`
	}
	type envelope struct {
		Success bool                   `json:"success"`
		Data    struct{ Items []item } `json:"data"`
	}
	find := func(t *testing.T, items []item, stage string) item {
		t.Helper()
		for _, it := range items {
			if it.BillingStage == stage {
				return it
			}
		}
		require.FailNow(t, "no detail item for stage "+stage)
		return item{}
	}
	read := func(t *testing.T, handler gin.HandlerFunc, query string) []item {
		t.Helper()
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("id", receiptTestUser)
		c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/details?start_timestamp=%d&end_timestamp=%d%s", base, base+1000, query), nil)
		handler(c)
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		var parsed envelope
		require.NoError(t, common.UnmarshalJsonStr(recorder.Body.String(), &parsed))
		assert.True(t, parsed.Success)
		return parsed.Data.Items
	}

	feeRead := read(t, GetManagedFeatureUsageDetails, "")
	require.Len(t, feeRead, 3)
	submit := find(t, feeRead, "submit")
	assert.Equal(t, "task_fee_read", *submit.TaskID)
	assert.NotZero(t, submit.LogID)
	assert.Equal(t, "req-fee", *submit.RequestID)
	refund := find(t, feeRead, "refund")
	assert.Equal(t, "task_fee_read", *refund.TaskID)
	assert.Equal(t, "req-fee", *refund.RequestID, "a settle / refund log reuses the submit request id")
	request := find(t, feeRead, "request")
	assert.Nil(t, request.TaskID, "a synchronous call has no task")
	assert.Equal(t, "req-image", *request.RequestID)
	feeReadToken := read(t, GetManagedFeatureUsageDetails, "&token_id="+fmt.Sprint(unattributedSubKeyID)+"&include_unattributed=true")
	require.Len(t, feeReadToken, 1, "token_id filter keeps only the matching sub-key")
	assert.Equal(t, 126, feeReadToken[0].TokenID)
	assert.Equal(t, "unattributed-sub-key", feeReadToken[0].TokenName)
	assert.Equal(t, "req-unattr", *feeReadToken[0].RequestID, "unattributed logs keep their top-level request_id")
	
	logRecorder := httptest.NewRecorder()
	logCtx, _ := gin.CreateTestContext(logRecorder)
	logCtx.Set("id", receiptTestUser)
	logCtx.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/details?start_timestamp=%d&end_timestamp=%d&include_unattributed=true&log_id=abc", base, base+1000), nil)
	GetManagedFeatureUsageDetails(logCtx)
	assert.Equal(t, http.StatusBadRequest, logRecorder.Code, "malformed log_id must not fail open to all logs")
	feeReadUnattributed := read(t, GetManagedFeatureUsageDetails, "&include_unattributed=true")
	require.Len(t, feeReadUnattributed, 4, "unattributed rows are included when explicitly requested")
	selfUnattributed := read(t, GetFeatureUsageDetails, "&include_unattributed=true")
	assert.Len(t, selfUnattributed, 3, "self endpoint never exposes unattributed rows")
	selfToken := read(t, GetFeatureUsageDetails, "&token_id="+strconv.Itoa(unattributedSubKeyID))
	assert.Len(t, selfToken, 3, "self endpoint ignores token_id")
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("id", receiptTestUser)
	c.Request = httptest.NewRequest(http.MethodGet, fmt.Sprintf("/tasks?start_timestamp=%d&end_timestamp=%d&token_id=abc", base, base+1000), nil)
	GetManagedFeatureUsageTasks(c)
	assert.Equal(t, http.StatusBadRequest, recorder.Code, "malformed token_id must not fail open to all tokens")
	self := read(t, GetFeatureUsageDetails, "")
	require.Len(t, self, 3)
	selfSubmit := find(t, self, "submit")
	assert.Equal(t, "task_fee_read", *selfSubmit.TaskID, "the task id is additive and appears on the self endpoint too")
	assert.Nil(t, selfSubmit.RequestID, "the self response keeps request_id off the wire")
	assert.Nil(t, selfSubmit.UpstreamRequestID)

}

// 提交路径上的适配（C01、C04、C08、C25）：回执要读的东西都在提交时写好。
// setupSubmissionDatabaseWithLogs also points the log database at the fixture:
// the submit path writes its consume log through model.LOG_DB.
func setupSubmissionDatabaseWithLogs(t *testing.T, events *[]string) *gorm.DB {
	t.Helper()
	database := setupTaskSubmissionDatabase(t, true, events)
	migrateTaskFixtureTables(t, database, &model.TaskSubmitIntent{})
	previousLogDB := model.LOG_DB
	model.LOG_DB = database
	t.Cleanup(func() { model.LOG_DB = previousLogDB })
	return database
}

// migrateTaskFixtureTables migrates extra fixture models on an already opened
// dialect database and registers their DropTable cleanup. openTaskDialectDatabase
// only drops the models it was given, so anything migrated afterwards must go
// through this helper: besides leaking tables into external dialect databases,
// a leftover table's schema-scoped index name (PostgreSQL) makes a later
// fixture's CREATE INDEX IF NOT EXISTS a no-op. openTaskDialectDatabase's
// cleanup fails when any prefixed table is still there.
func migrateTaskFixtureTables(t *testing.T, database *gorm.DB, models ...any) {
	t.Helper()
	require.NoError(t, database.AutoMigrate(models...))
	t.Cleanup(func() { require.NoError(t, database.Migrator().DropTable(models...)) })
}

// receiptSubmissionBilling remembers the reservation the way a BillingSession does:
// it starts at the pre-consumed quota and Reserve only raises it. The submit path
// reads it back for the pre-quota of a task that is terminal at submit.
type receiptSubmissionBilling struct {
	taskSubmissionTestBilling
	reserved int
}

func (b *receiptSubmissionBilling) Reserve(quota int) error {
	if err := b.taskSubmissionTestBilling.Reserve(quota); err != nil {
		return err
	}
	b.reserved = max(b.reserved, quota)
	return nil
}

func (b *receiptSubmissionBilling) ReserveBeforeSubmit(quota int) error { return b.Reserve(quota) }

func (b *receiptSubmissionBilling) GetPreConsumedQuota() int { return b.reserved }

func TestTaskSubmission_RecordsWhatTheReceiptsNeed(t *testing.T) {
	previousRedis, previousMemory := common.RedisEnabled, common.MemoryCacheEnabled
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	t.Cleanup(func() { common.RedisEnabled, common.MemoryCacheEnabled = previousRedis, previousMemory })
	submitOK := func(quota int, immediate *relaycommon.TaskInfo) taskSubmitAttempt {
		return func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *taskdto.TaskError) {
			return &relay.TaskSubmitResult{UpstreamTaskID: "upstream_receipt", Platform: constant.TaskPlatform("plugin"), Quota: quota, Immediate: immediate}, nil
		}
	}

	t.Run("C04 a stored task carries the marker and its intent the token", func(t *testing.T) {
		events := make([]string, 0, 3)
		database := setupSubmissionDatabaseWithLogs(t, &events)
		billing := &taskSubmissionTestBilling{events: &events}
		c := taskSubmissionTestContext()
		c.Request.Header.Set("Idempotency-Key", "marker-key")
		info := taskSubmissionRelayInfo(billing)
		info.Action, info.TokenId = "submit", receiptTestToken

		outcome, taskErr := executeTaskSubmissionWith(c, info, submitOK(7, nil))

		require.Nil(t, taskErr)
		require.NotNil(t, outcome)
		assert.Equal(t, model.TaskSettlementVersion, outcome.Task.PrivateData.SettlementVersion)
		var stored model.Task
		require.NoError(t, database.Where("task_id = ?", outcome.Task.TaskID).First(&stored).Error)
		assert.True(t, stored.TracksSettlement(), "the marker survives the insert")
		ledger, err := model.GetTaskTerminalLedger(stored.ID)
		require.NoError(t, err)
		assert.Nil(t, ledger, "a running task has no terminal row yet")
		var intent model.TaskSubmitIntent
		require.NoError(t, database.Where("idempotency_key = ?", "marker-key").First(&intent).Error)
		assert.Equal(t, model.TaskSubmitIntentStateAccepted, intent.State)
		assert.Equal(t, receiptTestToken, intent.TokenId, "the submit receipt resolves the key to this token")
	})

	t.Run("C08 an unknown submission keeps the hold reference on its intent", func(t *testing.T) {
		events := make([]string, 0, 3)
		database := setupSubmissionDatabaseWithLogs(t, &events)
		billing := &taskSubmissionTestBilling{events: &events}
		c := taskSubmissionTestContext()
		c.Request.Header.Set("Idempotency-Key", "unknown-key")
		info := taskSubmissionRelayInfo(billing)
		info.Action, info.TokenId, info.StrictQuotaHoldID = "submit", receiptTestToken, "task_public"

		_, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *taskdto.TaskError) {
			return nil, service.TaskErrorWrapper(errors.New("connection reset"), "do_request_failed", http.StatusBadGateway)
		})

		require.NotNil(t, taskErr)
		assert.Zero(t, billing.refunds, "an unknown submission keeps the reservation for review")
		var intent model.TaskSubmitIntent
		require.NoError(t, database.Where("idempotency_key = ?", "unknown-key").First(&intent).Error)
		assert.Equal(t, model.TaskSubmitIntentStateUnknown, intent.State)
		assert.Equal(t, "task_public", intent.PublicTaskID, "the receipt reads the hold through this reference")
		assert.Equal(t, receiptTestToken, intent.TokenId)
	})

	t.Run("a provider rejection is recorded as rejected, never as unknown", func(t *testing.T) {
		events := make([]string, 0, 3)
		database := setupSubmissionDatabaseWithLogs(t, &events)
		billing := &taskSubmissionTestBilling{events: &events}
		c := taskSubmissionTestContext()
		c.Request.Header.Set("Idempotency-Key", "rejected-key")
		info := taskSubmissionRelayInfo(billing)
		info.Action, info.TokenId, info.StrictQuotaHoldID = "submit", receiptTestToken, "task_public"

		_, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *taskdto.TaskError) {
			return nil, &taskdto.TaskError{Code: "fail_to_fetch_task", StatusCode: http.StatusBadRequest,
				Error: errors.New("task submission returned HTTP 400"), ProviderRejected: true}
		})

		require.NotNil(t, taskErr)
		assert.Equal(t, 1, billing.refunds, "a definitive refusal refunds the reservation")
		var intent model.TaskSubmitIntent
		require.NoError(t, database.Where("idempotency_key = ?", "rejected-key").First(&intent).Error)
		assert.Equal(t, model.TaskSubmitIntentStateRejected, intent.State)
		assert.Empty(t, intent.PublicTaskID, "a rejection holds no reservation to read back")
	})

	t.Run("C25 an immediate terminal submit closes its ledger row", func(t *testing.T) {
		// 回执的预扣额取补扣之后、结算之前的预占额：成功时等于任务行的额度，失败时是结算退回的额度。
		cases := []struct {
			name                         string
			reserved                     int
			quota                        int
			immediate                    model.TaskStatus
			wantState, wantKind          string
			wantPre, wantRefund, wantNet int
		}{
			{name: "success", reserved: 5, quota: 7, immediate: model.TaskStatusSuccess,
				wantState: service.ReceiptStateSettled, wantKind: service.ReceiptKindNone, wantPre: 7, wantNet: 7},
			{name: "failure", reserved: 7, quota: 0, immediate: model.TaskStatusFailure,
				wantState: service.ReceiptStateRefunded, wantKind: service.ReceiptKindRefund, wantPre: 7, wantRefund: 7},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				events := make([]string, 0, 4)
				database := setupSubmissionDatabaseWithLogs(t, &events)
				billing := &receiptSubmissionBilling{reserved: tc.reserved}
				billing.events = &events
				c := taskSubmissionTestContext()
				info := taskSubmissionRelayInfo(billing)
				info.Action = "submit"

				outcome, taskErr := executeTaskSubmissionWith(c, info, submitOK(tc.quota, &relaycommon.TaskInfo{Status: string(tc.immediate), Progress: "100%"}))

				require.Nil(t, taskErr)
				ledger, err := model.GetTaskTerminalLedger(outcome.Task.ID)
				require.NoError(t, err)
				require.NotNil(t, ledger, "the row is stored with the task, in the same transaction")
				assert.Equal(t, model.BillingStateApplied, ledger.State)
				plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
				require.NoError(t, err)
				assert.Equal(t, model.TaskTerminalPhaseSubmit, plan.Phase)
				assert.Equal(t, model.TaskTerminalAppliedBySubmit, plan.AppliedBy)
				var rows int64
				require.NoError(t, database.Model(&model.TaskBillingLedger{}).Where("task_db_id = ?", outcome.Task.ID).Count(&rows).Error)
				assert.EqualValues(t, 1, rows, "exactly one ledger row per task")
				status, body, _ := call(t, GetTaskReceipt, outcome.Task.UserId, outcome.Task.PrivateData.TokenId,
					gin.Params{{Key: "key", Value: outcome.Task.TaskID}}, "/v1/tasks/"+outcome.Task.TaskID+"/receipt")
				require.Equal(t, http.StatusOK, status, body)
				receipt := decodeReceipt(t, body)
				assert.Equal(t, tc.wantState, receipt.Settlement.State)
				assert.True(t, receipt.Settlement.Final, "the receipt is final as soon as the submit responds")
				assert.Equal(t, tc.wantKind, receipt.Settlement.Kind)
				assert.Equal(t, tc.wantPre, quotaValue(receipt.Settlement.PreQuota), "pre_quota is the reservation after the submit-time adjustment")
				assert.Equal(t, tc.wantRefund, quotaValue(receipt.Settlement.RefundQuota))
				assert.Equal(t, tc.wantNet, quotaValue(receipt.Settlement.NetChargedQuota))
			})
		}
	})

	t.Run("C25 a failed submit settlement goes to review", func(t *testing.T) {
		events := make([]string, 0, 4)
		database := setupSubmissionDatabaseWithLogs(t, &events)
		billing := &taskSubmissionTestBilling{events: &events, settleErr: errors.New("settlement failed")}
		c := taskSubmissionTestContext()
		info := taskSubmissionRelayInfo(billing)
		info.Action = "submit"

		_, taskErr := executeTaskSubmissionWith(c, info, submitOK(7, &relaycommon.TaskInfo{Status: model.TaskStatusSuccess, Progress: "100%"}))

		require.NotNil(t, taskErr)
		assert.Equal(t, "task_billing_settlement_failed", taskErr.Code)
		var stored model.Task
		require.NoError(t, database.Where("task_id = ?", "task_public").First(&stored).Error)
		ledger, err := model.GetTaskTerminalLedger(stored.ID)
		require.NoError(t, err)
		require.NotNil(t, ledger)
		assert.Equal(t, model.BillingStateManualReview, ledger.State, "not left pending, where it could be read as reconciled")
	})
}

// C02、C03：钱包与订阅两种资金来源提交后，回执的 pre_quota 等于实际预扣，含提交阶段补扣后的额度。
// 提交阶段的结算不等于任务结清：任务未到终态，回执是 not_terminal。
func TestTaskReceipt_PreQuotaEqualsTheReservedQuota(t *testing.T) {
	previousRedis, previousMemory := common.RedisEnabled, common.MemoryCacheEnabled
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	t.Cleanup(func() { common.RedisEnabled, common.MemoryCacheEnabled = previousRedis, previousMemory })
	for i, tc := range []struct {
		name, preference string
		subscription     bool
	}{
		{name: "wallet", preference: "wallet_only"},
		{name: "subscription", preference: "subscription_only", subscription: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := make([]string, 0, 4)
			database := setupSubmissionDatabaseWithLogs(t, &events)
			migrateTaskFixtureTables(t, database, &model.TaskSubmitIntent{}, &model.User{}, &model.Token{}, &model.Log{},
				&model.WischoicerRechargeCredit{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{})
			t.Cleanup(func() { _ = model.PurgeSubscriptionPlanCache() })
			const initialReserve, finalQuota = 80, 120
			userID, tokenID, key := 6300+i, 7300+i, fmt.Sprintf("prequotatokenkey%d", i)
			mustCreate(t, database, &model.User{Id: userID, Username: "pre-quota-user", AffCode: fmt.Sprintf("pq%d", i), Role: common.RoleCommonUser,
				Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, Quota: 1000})
			mustCreate(t, database, &model.Token{Id: tokenID, UserId: userID, Key: key, Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000})
			var subscription model.UserSubscription
			if tc.subscription {
				plan := &model.SubscriptionPlan{Title: "Pre-quota plan", DurationUnit: model.SubscriptionDurationDay, DurationValue: 1,
					TotalAmount: 1000, QuotaResetPeriod: model.SubscriptionResetNever, AllowWalletOverflow: common.GetPointer(false), Enabled: true}
				mustCreate(t, database, plan)
				subscription = model.UserSubscription{UserId: userID, PlanId: plan.Id, AmountTotal: 1000, AllowWalletOverflow: false,
					Status: "active", StartTime: common.GetTimestamp(), EndTime: common.GetTimestamp() + 3600}
				mustCreate(t, database, &subscription)
			}
			info := taskSubmissionRelayInfo(nil)
			info.UserId, info.TokenId, info.TokenKey = userID, tokenID, key
			info.RequestId = fmt.Sprintf("req:pre-quota-%d", i)
			info.UserSetting = relaykitdto.UserSetting{BillingPreference: tc.preference}
			c := taskSubmissionTestContext()
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			session, apiErr := service.NewBillingSession(c, info, initialReserve)
			require.Nil(t, apiErr)
			info.Billing = session

			// 上游报出的费用高于估算：提交阶段把预扣补到最终额度。
			outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *taskdto.TaskError) {
				return &relay.TaskSubmitResult{UpstreamTaskID: "upstream_pre_quota", Platform: constant.TaskPlatform("plugin"), Quota: finalQuota}, nil
			})
			require.Nil(t, taskErr)

			if tc.subscription {
				var stored model.UserSubscription
				require.NoError(t, database.First(&stored, subscription.Id).Error)
				assert.EqualValues(t, finalQuota, stored.AmountUsed)
			} else {
				var quota int
				require.NoError(t, database.Model(&model.User{}).Where("id = ?", userID).Select("quota").Scan(&quota).Error)
				assert.Equal(t, 1000-finalQuota, quota)
			}
			status, body, _ := call(t, GetTaskReceipt, userID, tokenID, gin.Params{{Key: "key", Value: outcome.Task.TaskID}},
				"/v1/tasks/"+outcome.Task.TaskID+"/receipt")
			require.Equal(t, http.StatusOK, status, body)
			receipt := decodeReceipt(t, body)
			assert.Equal(t, service.ReceiptStateNotTerminal, receipt.Settlement.State)
			assert.False(t, receipt.Settlement.Final)
			assert.Equal(t, finalQuota, quotaValue(receipt.Settlement.PreQuota), "pre_quota is what was actually reserved")
			assert.Nil(t, receipt.Settlement.NetChargedQuota)
		})
	}
}

// 回执把两种容易读错的 hold 状态点出来：结清后仍在途（不应出现）、结算前被回收（§3.2）。
func TestTaskReceipt_HoldAgainstSettlement(t *testing.T) {
	t.Run("a hold still in flight after a final settlement is flagged", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken, func(task *model.Task) { task.PrivateData.StrictQuotaCap = true })
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		plan := &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal,
			Kind: model.TaskTerminalKindNone, PreQuota: 50, FinalQuota: 50}
		ok, err := model.MarkTaskTerminalLedgerApplied(ledger.ID, plan, []string{model.BillingStatePending}, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, ok)
		f.hold(t, task.TaskID, receiptTestToken, 50, model.TokenQuotaHoldSourceTask, model.TokenQuotaHoldStatusActive, "", task.PrivateData.SubmitRequestId)

		receipt := taskReceipt(t, task)
		assert.True(t, receipt.Settlement.Final, "final comes from the ledger alone")
		assert.Equal(t, service.ReceiptHoldActive, receipt.Hold.Status)
		assert.Equal(t, []string{service.ReceiptWarnHoldStillActive}, receipt.Warnings)
	})
}

// 同一阶段出现多条日志（带标记的任务不应出现）：条目 ID 带序号，另给一条警告，调用方不会把它们当成同一条。
func TestTaskReceipt_DuplicateStageEntriesAreDistinguished(t *testing.T) {
	f := setupReceiptTest(t)
	task := f.task(t, model.TaskStatusFailure, 0, receiptTestToken)
	other := `{"is_task":true,"task_id":"` + task.TaskID + `","wischoicer":{"billing_stage":"submit"}}`
	f.log(t, receiptTestUser, model.LogTypeConsume, 50, task.PrivateData.SubmitRequestId, other)
	f.log(t, receiptTestUser, model.LogTypeConsume, 50, task.PrivateData.SubmitRequestId, other)

	receipt := taskReceipt(t, task)
	require.Len(t, receipt.Entries, 2)
	assert.Equal(t, task.TaskID+"#submit", receipt.Entries[0].EntryID)
	assert.Equal(t, task.TaskID+"#submit:2", receipt.Entries[1].EntryID)
	assert.Contains(t, receipt.Warnings, service.ReceiptWarnDuplicateStageEntries)
}

func receiptEntryIDs(receipt *service.TaskReceipt) []string {
	ids := make([]string, 0, len(receipt.Entries))
	for _, entry := range receipt.Entries {
		ids = append(ids, entry.EntryID)
	}
	return ids
}

// 条目按阶段从台账方案生成：零差额、按次成功、日志关闭 / 清理只改变 log_id，不改变 entry_id 集合（§2.10 第 2/3/4 条，C43–C45）。
func TestTaskReceipt_EntriesAreStableStageEntries(t *testing.T) {
	t.Run("zero difference keeps a #settle entry with no log", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
		f.log(t, receiptTestUser, model.LogTypeConsume, 50, task.PrivateData.SubmitRequestId,
			`{"is_task":true,"task_id":"`+task.TaskID+`"}`)
		f.settle(task, 50)
		receipt := taskReceipt(t, task)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.Equal(t, service.ReceiptKindNone, receipt.Settlement.Kind)
		require.Len(t, receipt.Entries, 2)
		assert.Equal(t, []string{task.TaskID + "#submit", task.TaskID + "#settle"}, receiptEntryIDs(receipt))
		assert.NotNil(t, receipt.Entries[0].LogID)
		assert.Equal(t, 50, receipt.Entries[0].Quota)
		assert.Nil(t, receipt.Entries[1].LogID)
		assert.Equal(t, 0, receipt.Entries[1].Quota)
		assert.Equal(t, "consume", receipt.Entries[1].Type)
		assert.Equal(t, "settle", receipt.Entries[1].Stage)
		assert.Equal(t, receipt.Settlement.SettledAt, receipt.Entries[1].CreatedAt)
	})

	t.Run("per-call success keeps a zero #settle entry with no log", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken, func(task *model.Task) {
			task.PrivateData.BillingContext = &model.TaskBillingContext{PerCallBilling: true}
		})
		require.NoError(t, f.db.Save(task).Error)
		f.settle(task, 0)
		receipt := taskReceipt(t, task)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.Equal(t, service.ReceiptKindNone, receipt.Settlement.Kind)
		require.Len(t, receipt.Entries, 2)
		assert.Equal(t, []string{task.TaskID + "#submit", task.TaskID + "#settle"}, receiptEntryIDs(receipt))
		assert.Nil(t, receipt.Entries[0].LogID)
		assert.Nil(t, receipt.Entries[1].LogID)
		assert.Equal(t, 0, receipt.Entries[1].Quota)
		assert.Equal(t, receipt.Settlement.SettledAt, receipt.Entries[1].CreatedAt)
	})

	t.Run("a full refund plan names a #refund entry even after its log is cleaned", func(t *testing.T) {
		f := setupReceiptTest(t)
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		f.settle(task, 0)
		receipt := taskReceipt(t, task)
		assert.True(t, receipt.Settlement.Final)
		assert.Equal(t, service.ReceiptStateRefunded, receipt.Settlement.State)
		require.Len(t, receipt.Entries, 2)
		assert.Equal(t, []string{task.TaskID + "#submit", task.TaskID + "#refund"}, receiptEntryIDs(receipt))
		assert.Nil(t, receipt.Entries[0].LogID, "no submit log exists")
		assert.NotNil(t, receipt.Entries[1].LogID, "the refund log is attached")
		assert.Equal(t, "refund", receipt.Entries[1].Type)
		assert.Equal(t, 50, receipt.Entries[1].Quota)
		assert.Equal(t, receipt.Settlement.SettledAt, receipt.Entries[1].CreatedAt)

		require.NoError(t, f.db.Where("1 = 1").Delete(&model.Log{}).Error)
		cleaned := taskReceipt(t, task)
		require.Len(t, cleaned.Entries, 2, "the entry ids do not depend on any log")
		assert.Equal(t, []string{task.TaskID + "#submit", task.TaskID + "#refund"}, receiptEntryIDs(cleaned))
		assert.Nil(t, cleaned.Entries[0].LogID)
		assert.Nil(t, cleaned.Entries[1].LogID)
		assert.True(t, cleaned.Settlement.Final)
	})
}

// 结算阶段条目的三个分支按条目断言（settledEntrySpec）：条目金额是下游按 entry_id 去重与登记的输入，
// 不能只断言 settlement——退差 → `#refund` 差额；受限子 Key 夹到预扣 → 0 额 `#settle`；
// 人工 `funds_handled` 按声明的 `net_quota` 生成 `#refund` / `#settle`。
func TestTaskReceipt_SettledEntryAmountsFollowThePlan(t *testing.T) {
	f := setupReceiptTest(t)

	t.Run("a partial refund books the difference as #refund", func(t *testing.T) {
		partial := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
		f.settle(partial, 28)
		receipt := taskReceipt(t, partial)
		assert.Equal(t, service.ReceiptStatePartialRefunded, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		require.Len(t, receipt.Entries, 2)
		assert.Equal(t, []string{partial.TaskID + "#submit", partial.TaskID + "#refund"}, receiptEntryIDs(receipt))
		assert.Equal(t, "consume", receipt.Entries[0].Type)
		assert.Equal(t, 50, receipt.Entries[0].Quota)
		assert.Nil(t, receipt.Entries[0].LogID)
		assert.Equal(t, "refund", receipt.Entries[1].Stage)
		assert.Equal(t, "refund", receipt.Entries[1].Type)
		assert.Equal(t, 22, receipt.Entries[1].Quota, "pre 50 - final 28")
		assert.NotNil(t, receipt.Entries[1].LogID, "the difference refund log is attached")
		assert.Equal(t, receipt.Settlement.SettledAt, receipt.Entries[1].CreatedAt)
		assert.Equal(t, 22, quotaValue(receipt.Settlement.RefundQuota))
		assert.Equal(t, 28, quotaValue(receipt.Settlement.NetChargedQuota))
	})

	t.Run("a strict settlement clamped to the reserve books a zero #settle", func(t *testing.T) {
		clamped := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken, func(task *model.Task) {
			task.PrivateData.StrictQuotaCap = true
		})
		f.settle(clamped, 500)
		receipt := taskReceipt(t, clamped)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.True(t, receipt.Settlement.Final)
		assert.True(t, receipt.Settlement.Clamped)
		assert.Equal(t, service.ReceiptKindNone, receipt.Settlement.Kind)
		require.Len(t, receipt.Entries, 2)
		assert.Equal(t, []string{clamped.TaskID + "#submit", clamped.TaskID + "#settle"}, receiptEntryIDs(receipt))
		assert.Equal(t, 50, receipt.Entries[0].Quota)
		assert.Equal(t, "settle", receipt.Entries[1].Stage)
		assert.Equal(t, "consume", receipt.Entries[1].Type)
		assert.Equal(t, 0, receipt.Entries[1].Quota, "the usage above the reserve is not charged")
		assert.Nil(t, receipt.Entries[1].LogID, "a clamped settlement writes no log")
		assert.Equal(t, receipt.Settlement.SettledAt, receipt.Entries[1].CreatedAt)
		assert.Equal(t, 50, quotaValue(receipt.Settlement.NetChargedQuota))
	})

	// 行没有方案（只有建行时记下的预留额 50），操作者按核对后的净额收口。
	closedWithoutPlan := func(t *testing.T, netQuota int) (*model.Task, *service.TaskReceipt) {
		t.Helper()
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		_, err = model.SendTaskTerminalLedgerToReview(ledger.ID, model.TaskTerminalReasonRollbackUnverified, []string{model.BillingStatePending},
			&model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal}, common.GetTimestamp())
		require.NoError(t, err)
		ok, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsHandled, netQuota,
			&model.TaskTerminalManualResolution{Decision: model.TaskTerminalReviewDecisionFundsHandled, Note: "checked the wallet", AdminID: 1,
				ResolvedAt: common.GetTimestamp()}, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, ok)
		return task, taskReceipt(t, task)
	}
	for _, tc := range []struct {
		name, wantState, wantKind string
		netQuota                  int
		wantStage, wantType       string
		wantQuota                 int
	}{
		{name: "a net below the reserve books the returned part as #refund", netQuota: 30,
			wantState: service.ReceiptStatePartialRefunded, wantKind: service.ReceiptKindPartialRefund, wantStage: "refund", wantType: "refund", wantQuota: 20},
		{name: "a zero net books the whole reserve as #refund", netQuota: 0,
			wantState: service.ReceiptStateRefunded, wantKind: service.ReceiptKindRefund, wantStage: "refund", wantType: "refund", wantQuota: 50},
		{name: "a net above the reserve books the extra as #settle", netQuota: 70,
			wantState: service.ReceiptStateSettled, wantKind: service.ReceiptKindCharge, wantStage: "settle", wantType: "consume", wantQuota: 20},
	} {
		t.Run("funds_handled "+tc.name, func(t *testing.T) {
			task, receipt := closedWithoutPlan(t, tc.netQuota)
			assert.Equal(t, tc.wantState, receipt.Settlement.State)
			assert.Equal(t, tc.wantKind, receipt.Settlement.Kind)
			assert.True(t, receipt.Settlement.Final)
			require.Len(t, receipt.Entries, 2, "entries are built from the declared net, not from any log")
			assert.Equal(t, []string{task.TaskID + "#submit", task.TaskID + "#" + tc.wantStage}, receiptEntryIDs(receipt))
			assert.Equal(t, 50, receipt.Entries[0].Quota)
			assert.Nil(t, receipt.Entries[0].LogID)
			assert.Equal(t, tc.wantStage, receipt.Entries[1].Stage)
			assert.Equal(t, tc.wantType, receipt.Entries[1].Type)
			assert.Equal(t, tc.wantQuota, receipt.Entries[1].Quota)
			assert.Nil(t, receipt.Entries[1].LogID)
			assert.Equal(t, receipt.Settlement.SettledAt, receipt.Entries[1].CreatedAt)
			assert.Equal(t, tc.netQuota, quotaValue(receipt.Settlement.NetChargedQuota))
		})
	}

	t.Run("funds_handled keeps a stored refund plan that is charged in full at a zero #settle", func(t *testing.T) {
		task := f.task(t, model.TaskStatusFailure, 50, receiptTestToken)
		ledger, err := model.EnsureTaskTerminalLedger(task.ID, 50)
		require.NoError(t, err)
		plan := &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal,
			Kind: model.TaskTerminalKindRefund, PreQuota: 50, FinalQuota: 0}
		_, err = model.SendTaskTerminalLedgerToReview(ledger.ID, model.TaskTerminalReasonRollbackUnverified, []string{model.BillingStatePending},
			plan, common.GetTimestamp())
		require.NoError(t, err)
		ok, err := model.ResolveTaskTerminalLedgerReview(ledger.ID, model.TaskTerminalReviewDecisionFundsHandled, 50,
			&model.TaskTerminalManualResolution{Decision: model.TaskTerminalReviewDecisionFundsHandled, Note: "the charge stands", AdminID: 1,
				ResolvedAt: common.GetTimestamp()}, common.GetTimestamp())
		require.NoError(t, err)
		require.True(t, ok)
		receipt := taskReceipt(t, task)
		assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
		assert.Equal(t, service.ReceiptKindNone, receipt.Settlement.Kind)
		require.Len(t, receipt.Entries, 2)
		assert.Equal(t, []string{task.TaskID + "#submit", task.TaskID + "#settle"}, receiptEntryIDs(receipt))
		assert.Equal(t, 50, receipt.Entries[0].Quota)
		assert.Equal(t, "settle", receipt.Entries[1].Stage)
		assert.Equal(t, "consume", receipt.Entries[1].Type)
		assert.Equal(t, 0, receipt.Entries[1].Quota)
		assert.Nil(t, receipt.Entries[1].LogID)
	})
}

// 日志库读不到（独立日志库瞬时不可读）的任务回执：200、final 不变、两条阶段条目仍在且 log_id 为 null，
// 带且只带 logs_unavailable。四种「日志不可得」里这是唯一没有已提交断言的一种。
func TestTaskReceipt_LogDatabaseUnreadableKeepsStageEntries(t *testing.T) {
	f := setupReceiptTest(t)
	task := f.task(t, model.TaskStatusSuccess, 50, receiptTestToken)
	f.log(t, receiptTestUser, model.LogTypeConsume, 50, task.PrivateData.SubmitRequestId,
		`{"is_task":true,"task_id":"`+task.TaskID+`"}`)
	f.settle(task, 80)
	before := taskReceipt(t, task)
	require.Len(t, before.Entries, 2)
	require.NotNil(t, before.Entries[1].LogID, "the settle log is attached while the log database is readable")
	require.Empty(t, before.Warnings)

	const callback = "test:task_receipt_log_read_failure"
	require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && strings.HasSuffix(tx.Statement.Schema.Table, "logs") {
			_ = tx.AddError(errors.New("injected log database read failure"))
		}
	}))
	t.Cleanup(func() { _ = f.db.Callback().Query().Remove(callback) })

	status, body, _ := callTask(t, receiptTestToken, task.TaskID, "")
	require.Equal(t, http.StatusOK, status, body)
	receipt := decodeReceipt(t, body)
	assert.Equal(t, service.ReceiptStateSettled, receipt.Settlement.State)
	assert.True(t, receipt.Settlement.Final, "final comes from the ledger; the log database is not needed for it")
	assert.Equal(t, service.ReceiptAmountLedger, receipt.Settlement.AmountSource)
	require.Len(t, receipt.Entries, 2, "the ledger plan names both stages")
	assert.Equal(t, []string{task.TaskID + "#submit", task.TaskID + "#settle"}, receiptEntryIDs(receipt))
	assert.Equal(t, 50, receipt.Entries[0].Quota)
	assert.Equal(t, 30, receipt.Entries[1].Quota)
	assert.Nil(t, receipt.Entries[0].LogID)
	assert.Nil(t, receipt.Entries[1].LogID)
	assert.Empty(t, receipt.Entries[1].RequestID, "request ids come from the logs that could not be read")
	assert.Equal(t, receipt.Settlement.SettledAt, receipt.Entries[1].CreatedAt)
	assert.Equal(t, []string{service.ReceiptWarnLogsUnavailable}, receipt.Warnings)
	assert.Equal(t, 2, strings.Count(body, `"log_id":null`), "both entries carry an explicit JSON null")
}
