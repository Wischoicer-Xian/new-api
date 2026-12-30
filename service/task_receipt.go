package service

import (
	"fmt"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
)

// 回执读取侧（WIS #83 / #88 N2）。三条回执路由共用一个响应结构，用 subject.kind 区分：
// task（异步任务）、request（同步调用）、submit_intent（用幂等键定位的提交）。
// 回执只读已有数据：结算台账、在途预占、消费日志、提交意向。同步调用路径不为此
// 增加任何数据库写入。金额全部是 new-api 内部额度单位的整数，不换算。

const (
	ReceiptSubjectTask         = "task"
	ReceiptSubjectRequest      = "request"
	ReceiptSubjectSubmitIntent = "submit_intent"
)

// Receipt settlement states.
const (
	ReceiptStateNotTerminal     = "not_terminal"
	ReceiptStateSettled         = "settled"
	ReceiptStateRefunded        = "refunded"
	ReceiptStatePartialRefunded = "partial_refunded"
	ReceiptStatePending         = "pending"
	ReceiptStateManualReview    = "manual_review"
	ReceiptStateLegacyDerived   = "legacy_derived"
	ReceiptStateSubmitUnknown   = "submit_unknown"
	ReceiptStateUnknown         = "unknown"
)

// Receipt settlement kinds.
const (
	ReceiptKindNone          = "none"
	ReceiptKindCharge        = "charge"
	ReceiptKindRefund        = "refund"
	ReceiptKindPartialRefund = "partial_refunded"
)

// Receipt hold statuses.
const (
	ReceiptHoldActive   = "active"
	ReceiptHoldReleased = "released"
	ReceiptHoldAbsent   = "absent"
)

// Where the receipt's amounts come from.
const (
	ReceiptAmountLedger      = "ledger"
	ReceiptAmountLog         = "log"
	ReceiptAmountHold        = "hold"
	ReceiptAmountTask        = "task"
	ReceiptAmountDerived     = "derived"
	ReceiptAmountUnavailable = "unavailable"
)

// Receipt warnings. Each one marks a case a caller could mistake for "settled".
const (
	ReceiptWarnHoldReclaimed           = "hold_reclaimed_before_settle"
	ReceiptWarnHoldStillActive         = "hold_still_active"
	ReceiptWarnRefundWaivedLegacy      = "refund_waived_legacy"
	ReceiptWarnFailedTaskQuotaRetained = "failed_task_quota_retained"
	ReceiptWarnSettlementLedgerMissing = "settlement_ledger_missing"
	ReceiptWarnAmountUnavailable       = "amount_unavailable"
	ReceiptWarnLogsUnavailable         = "logs_unavailable"
	ReceiptWarnDuplicateStageEntries   = "duplicate_stage_entries"
	ReceiptWarnSubmitNeedsReview       = "submit_needs_review"
	ReceiptWarnSubmitRefundUntracked   = "submit_rejection_refund_untracked"
	ReceiptWarnSubmitOutcomeUnrecorded = "submit_outcome_unrecorded"
	ReceiptWarnPlanUnreadable          = "settlement_plan_unreadable"
	ReceiptWarnLegacyLogsIncomplete    = "legacy_logs_incomplete"
)

// Receipt error codes, the error.code of a non-200 receipt response.
const (
	ReceiptErrTaskNotFound            = "task_not_found"
	ReceiptErrTaskNotOwnedByToken     = "task_not_owned_by_token"
	ReceiptErrTaskNotTerminal         = "task_not_terminal"
	ReceiptErrTaskNotSettled          = "task_not_settled"
	ReceiptErrRequestNotFound         = "request_not_found"
	ReceiptErrReceiptUnavailable      = "receipt_unavailable"
	ReceiptErrInvalidRequest          = "invalid_request"
	ReceiptErrIdempotencyKeyAmbiguous = "idempotency_key_ambiguous"
	// ReceiptErrQueryFailed accompanies a database error; the route answers 500.
	ReceiptErrQueryFailed = "receipt_query_failed"
)

// Receipt reasons of submit receipts and of derived states.
const (
	ReceiptReasonSubmitRejected       = "submit_rejected"
	ReceiptReasonSubmissionInProgress = "submission_in_progress"
	ReceiptReasonManualConfirmed      = "manual_confirmed"
	ReceiptReasonApplyingStuck        = model.TaskTerminalReasonApplyingStuck
	ReceiptReasonPlanUnreadable       = model.TaskTerminalReasonPlanUnreadable
	ReceiptReasonRetryScheduled       = "retry_scheduled"
)

// TaskReceipt is the response of the three receipt routes.
type TaskReceipt struct {
	Object      string              `json:"object"`
	Subject     ReceiptSubject      `json:"subject"`
	Task        *ReceiptTask        `json:"task"`
	Settlement  ReceiptSettlement   `json:"settlement"`
	Hold        *ReceiptHold        `json:"hold"`
	Entries     []ReceiptEntry      `json:"entries"`
	Attribution *ReceiptAttribution `json:"attribution"`
	Warnings    []string            `json:"warnings"`
}

// ReceiptSubject names what the receipt is about. RequestID is the
// X-Oneapi-Request-Id of the request that created the subject, never the id of
// the receipt request itself.
type ReceiptSubject struct {
	Kind           string `json:"kind"`
	ID             string `json:"id"`
	RequestID      string `json:"request_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

type ReceiptTask struct {
	Platform   string `json:"platform"`
	Action     string `json:"action"`
	Status     string `json:"status"`
	Terminal   bool   `json:"terminal"`
	FinishedAt int64  `json:"finished_at"`
}

// ReceiptSettlement answers whether the money of the subject is settled.
// Final is the only field a caller should use to decide that; it is true only
// for a settled, refunded or partial_refunded state that is authoritative.
type ReceiptSettlement struct {
	State           string `json:"state"`
	Final           bool   `json:"final"`
	Authoritative   bool   `json:"authoritative"`
	Kind            string `json:"kind"`
	PreQuota        *int   `json:"pre_quota"`
	FinalQuota      *int   `json:"final_quota"`
	RefundQuota     *int   `json:"refund_quota"`
	NetChargedQuota *int   `json:"net_charged_quota"`
	Clamped         bool   `json:"clamped"`
	SettledAt       int64  `json:"settled_at"`
	Reason          string `json:"reason"`
	RecordID        int64  `json:"record_id"`
	Revision        int    `json:"revision"`
	NeedsReview     bool   `json:"needs_review"`
	AmountSource    string `json:"amount_source"`
	Attempts        int    `json:"attempts"`
	NextRetryAt     int64  `json:"next_retry_at"`
	UpdatedAt       int64  `json:"updated_at"`
}

// ReceiptHold is the strict sub-key in-flight reservation of the subject.
// Absent means the hold record is gone (released holds are kept for 7 days);
// it does not mean the hold was never released.
type ReceiptHold struct {
	HoldID               string `json:"hold_id"`
	Status               string `json:"status"`
	ReleasedBy           string `json:"released_by"`
	ReleasedAt           int64  `json:"released_at"`
	Quota                int    `json:"quota"`
	ReleasedBeforeSettle bool   `json:"released_before_settle"`
}

// ReceiptEntry is one usage log of the subject. EntryID is stable and does not
// depend on the database: it is "{subject id}#{stage}". LogID is null when the
// consume log was not written or was already cleaned up.
type ReceiptEntry struct {
	EntryID           string `json:"entry_id"`
	LogID             *int   `json:"log_id"`
	Stage             string `json:"stage"`
	Type              string `json:"type"`
	Quota             int    `json:"quota"`
	CreatedAt         int64  `json:"created_at"`
	RequestID         string `json:"request_id,omitempty"`
	UpstreamRequestID string `json:"upstream_request_id,omitempty"`
}

// ReceiptAttribution is the business attribution frozen at submit.
type ReceiptAttribution struct {
	AccountID     string `json:"account_id"`
	BizTaskID     string `json:"biz_task_id"`
	SubTaskID     string `json:"sub_task_id"`
	FeatureCode   string `json:"feature_code"`
	OperationCode string `json:"operation_code"`
}

func quotaPtr(quota int) *int { return &quota }

// unreadableSettlementAlerted keeps the ledgers this process already alerted
// about: receipts are polled, the alert must fire once per row.
var unreadableSettlementAlerted sync.Map

// alertUnreadableSettlementOnce raises a fixed-key error for an applied ledger
// row whose snapshot cannot be decoded. The row never shows up in the review
// list (it is not waiting for review), so this alert is how the operator learns
// the ledger id it can close with funds_handled.
func alertUnreadableSettlementOnce(ledger *model.TaskBillingLedger, task *model.Task) {
	if _, loaded := unreadableSettlementAlerted.LoadOrStore(ledger.ID, struct{}{}); loaded {
		return
	}
	taskID, userID := "", 0
	if task != nil {
		taskID, userID = task.TaskID, task.UserId
	}
	common.SysError(fmt.Sprintf("task_settlement_snapshot_unreadable: ledger_id=%d task_db_id=%d task_id=%s user_id=%d state=%s",
		ledger.ID, ledger.TaskDBID, taskID, userID, ledger.State))
}

func receiptTaskTerminal(status model.TaskStatus) bool {
	return status == model.TaskStatusSuccess || status == model.TaskStatusFailure
}

// ---------------------------------------------------------------------------
// 任务回执
// ---------------------------------------------------------------------------

// BuildTaskReceipt builds the receipt of one task. The caller has already
// checked that the task belongs to the calling token. A non-empty code is the
// error code of a non-200 response (the task type has no receipt).
func BuildTaskReceipt(task *model.Task, idempotencyKey string) (*TaskReceipt, string, error) {
	now := common.GetTimestamp()
	receipt := &TaskReceipt{
		Object: "task_receipt",
		Subject: ReceiptSubject{
			Kind: ReceiptSubjectTask, ID: task.TaskID,
			RequestID: task.PrivateData.SubmitRequestId, IdempotencyKey: idempotencyKey,
		},
		Task: &ReceiptTask{
			Platform: string(task.Platform), Action: constant.NormalizeTaskAction(task.Action),
			Status: string(task.Status), Terminal: receiptTaskTerminal(task.Status), FinishedAt: task.FinishTime,
		},
		Entries:  []ReceiptEntry{},
		Warnings: []string{},
	}
	if attr := task.PrivateData.Wischoicer; attr != nil && attr.IsAttributed() {
		receipt.Attribution = receiptAttributionOf(attr)
	}
	logs, err := model.GetTaskBillingLogs(task)
	if err != nil {
		// 日志读不到不影响最终性：final 只看台账。
		receipt.Warnings = append(receipt.Warnings, ReceiptWarnLogsUnavailable)
	}
	if task.PrivateData.StrictQuotaCap {
		hold, err := receiptHoldOf(strictTaskHoldID(task))
		if err != nil {
			return nil, ReceiptErrQueryFailed, err
		}
		receipt.Hold = hold
	}
	if constant.IsImageTaskPlatform(task.Platform) {
		settlement, entries, code := imagePipelineReceipt(task, logs, &receipt.Warnings)
		if code != "" {
			return nil, code, nil
		}
		receipt.Settlement = settlement
		receipt.Entries = entries
	} else {
		ledger, err := model.GetTaskTerminalLedger(task.ID)
		if err != nil {
			// 台账读不出来是查询失败，不能报成「没有台账行」。
			return nil, ReceiptErrQueryFailed, err
		}
		receipt.Settlement = terminalSettlement(task, ledger, logs, now, &receipt.Warnings)
		var plan *model.TaskTerminalPlan
		planUnreadable := false
		if ledger != nil {
			decoded, decodeErr := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
			if decodeErr != nil || decoded == nil {
				planUnreadable = true
			} else {
				plan = decoded
			}
			if planUnreadable && ledger.State == model.BillingStateApplied {
				// applied 的行快照损坏：回执只能报「待人工核对」，它又不在待处理列表里；
				// 固定 key 告警给出台账 ID，操作者对它提交 funds_handled 重写成可读文档。
				alertUnreadableSettlementOnce(ledger, task)
			}
		}
		receipt.Entries = buildTaskReceiptEntries(task, ledger, plan, planUnreadable, logs, &receipt.Warnings)
	}
	receipt.noteHoldAgainstSettlement()
	return receipt, "", nil
}

func receiptAttributionOf(attr *common.WischoicerAttribution) *ReceiptAttribution {
	return &ReceiptAttribution{
		AccountID: attr.AccountID, BizTaskID: attr.BizTaskID, SubTaskID: attr.SubTaskID,
		FeatureCode: attr.FeatureCode, OperationCode: attr.OperationCode,
	}
}

// receiptHoldOf reads one in-flight reservation for the receipt. A hold that
// is not there reads as absent; a hold that cannot be read is an error.
func receiptHoldOf(holdID string) (*ReceiptHold, error) {
	hold, err := model.FindTokenQuotaHold(holdID)
	if err != nil {
		return nil, err
	}
	if hold == nil {
		return &ReceiptHold{HoldID: holdID, Status: ReceiptHoldAbsent}, nil
	}
	view := &ReceiptHold{HoldID: hold.HoldID, Quota: hold.Quota, Status: ReceiptHoldActive}
	if hold.Status == model.TokenQuotaHoldStatusReleased {
		view.Status, view.ReleasedBy, view.ReleasedAt = ReceiptHoldReleased, hold.ReleasedBy, hold.ReleasedAt
		// 孤儿回收只发生在结算之前：结算之后 hold 已经释放，没有可回收的。
		view.ReleasedBeforeSettle = hold.ReleasedBy == model.TokenQuotaHoldReleasedByReclaim
	}
	return view, nil
}

// noteHoldAgainstSettlement marks the two hold states a caller could read
// wrongly: a hold reclaimed before the task settled, and a hold still in
// flight after the settlement is final.
func (r *TaskReceipt) noteHoldAgainstSettlement() {
	if r.Hold == nil {
		return
	}
	switch {
	case r.Hold.ReleasedBeforeSettle:
		r.Warnings = append(r.Warnings, ReceiptWarnHoldReclaimed)
	case r.Settlement.Final && r.Hold.Status == ReceiptHoldActive:
		r.Warnings = append(r.Warnings, ReceiptWarnHoldStillActive)
	}
}

// terminalSettlement derives the settlement of a generic relay task from its
// terminal ledger row. A task without the tracking marker and without a row is
// legacy_derived: the values are read off tasks.quota and the logs and NA does
// not guarantee them.
func terminalSettlement(task *model.Task, ledger *model.TaskBillingLedger, logs []*model.Log, now int64, warnings *[]string) ReceiptSettlement {
	tracked := task.TracksSettlement()
	if ledger != nil {
		tracked = true
	}
	terminal := receiptTaskTerminal(task.Status)
	if !terminal {
		settlement := ReceiptSettlement{
			State: ReceiptStateNotTerminal, Authoritative: tracked,
			Kind: ReceiptKindNone, PreQuota: quotaPtr(task.Quota), AmountSource: ReceiptAmountTask,
		}
		if ledger != nil {
			settlement.RecordID, settlement.Revision, settlement.UpdatedAt = ledger.ID, ledger.AttemptCount, ledger.UpdatedAt
		}
		return settlement
	}
	if ledger == nil {
		if tracked {
			// 带标记却没有台账行：扫描找不到它，不给出任何保证。
			*warnings = append(*warnings, ReceiptWarnSettlementLedgerMissing)
			return ReceiptSettlement{State: ReceiptStatePending, Kind: ReceiptKindNone, PreQuota: quotaPtr(task.Quota), AmountSource: ReceiptAmountTask}
		}
		return legacyDerivedSettlement(task, logs, warnings)
	}
	plan, decodeErr := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
	planUnreadable := decodeErr != nil || plan == nil
	if planUnreadable {
		// 快照损坏：没有可读的金额与依据，按没有方案处理并标出来。
		plan = &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal}
		*warnings = append(*warnings, ReceiptWarnPlanUnreadable)
	}
	settlement := ReceiptSettlement{
		Kind: ReceiptKindNone, Authoritative: true, AmountSource: ReceiptAmountLedger,
		RecordID: ledger.ID, Revision: ledger.AttemptCount, UpdatedAt: ledger.UpdatedAt,
		Attempts: ledger.AttemptCount, NextRetryAt: ledger.NextRunAt, Reason: plan.Reason, Clamped: plan.Clamped,
	}
	// 方案定下来之前预扣额取建行时记下的预留额。方案里的预扣额另有出处：提交即终态的行
	// 由提交请求记下结算前的预占额，对账的行取预留额（任务行上的额度已经被旧版本改过）。
	preQuota := plan.PreQuota
	if !plan.HasPlan() {
		preQuota = ledger.QuotaAmount
	}
	settlement.PreQuota = quotaPtr(preQuota)
	if planUnreadable {
		// 金额读不出来的行不能报成已结清：进了人工核对或已经 applied 的行都按待核对返回，
		// 由操作者收口；还在 pending / applying 的行如实显示。
		settlement.Kind, settlement.AmountSource = ReceiptKindNone, ReceiptAmountUnavailable
		switch ledger.State {
		case model.BillingStateApplied, model.BillingStateManualReview:
			settlement.State, settlement.NeedsReview, settlement.Reason = ReceiptStateManualReview, true, ReceiptReasonPlanUnreadable
		case model.BillingStateApplying:
			if now-ledger.UpdatedAt > taskTerminalApplyingGraceSeconds {
				settlement.State, settlement.NeedsReview, settlement.Reason = ReceiptStateManualReview, true, ReceiptReasonApplyingStuck
			} else {
				settlement.State = ReceiptStatePending
			}
		default:
			settlement.State = ReceiptStatePending
		}
		return settlement
	}
	switch ledger.State {
	case model.BillingStateApplied:
		settlement.Final = true
		amounts := plan
		if plan.AppliedBy == model.TaskTerminalAppliedByManual {
			// 人工收口：金额是操作者核对后声明的净实扣，不是方案原本要做的事。
			amounts = &model.TaskTerminalPlan{Kind: model.TaskTerminalKindRecalc, PreQuota: preQuota, FinalQuota: plan.NetQuota}
			if plan.NetQuota == 0 && preQuota > 0 {
				amounts.Kind = model.TaskTerminalKindRefund
			}
			settlement.Reason = ReceiptReasonManualConfirmed
		}
		settlement.Kind, settlement.FinalQuota, settlement.RefundQuota = receiptPlanAmounts(amounts)
		settlement.NetChargedQuota = quotaPtr(plan.NetQuota)
		settlement.SettledAt = plan.SettledAt
		switch settlement.Kind {
		case ReceiptKindRefund:
			settlement.State = ReceiptStateRefunded
		case ReceiptKindPartialRefund:
			settlement.State = ReceiptStatePartialRefunded
		default:
			settlement.State = ReceiptStateSettled
		}
	case model.BillingStateManualReview:
		settlement.State, settlement.NeedsReview, settlement.Reason = ReceiptStateManualReview, true, plan.ReviewReason
	case model.BillingStateApplying:
		if now-ledger.UpdatedAt > taskTerminalApplyingGraceSeconds {
			settlement.State, settlement.NeedsReview, settlement.Reason = ReceiptStateManualReview, true, ReceiptReasonApplyingStuck
		} else {
			settlement.State = ReceiptStatePending
		}
	default:
		settlement.State = ReceiptStatePending
		if ledger.AttemptCount > 0 {
			settlement.Reason = ReceiptReasonRetryScheduled
		}
	}
	return settlement
}

// receiptPlanAmounts maps a plan to the public kind and amounts.
func receiptPlanAmounts(plan *model.TaskTerminalPlan) (kind string, finalQuota, refundQuota *int) {
	switch plan.Kind {
	case model.TaskTerminalKindRefund:
		return ReceiptKindRefund, quotaPtr(0), quotaPtr(plan.PreQuota)
	case model.TaskTerminalKindRecalc:
		final := plan.FinalQuota
		if plan.Clamped {
			final = plan.PreQuota
		}
		switch {
		case final > plan.PreQuota:
			return ReceiptKindCharge, quotaPtr(final), quotaPtr(0)
		case final < plan.PreQuota:
			return ReceiptKindPartialRefund, quotaPtr(final), quotaPtr(plan.PreQuota - final)
		default:
			return ReceiptKindNone, quotaPtr(final), quotaPtr(0)
		}
	default:
		return ReceiptKindNone, quotaPtr(plan.PreQuota), quotaPtr(0)
	}
}

// legacyDerivedSettlement describes a task that predates the settlement
// ledger from tasks.quota and the logs. It is a reference, never final.
func legacyDerivedSettlement(task *model.Task, logs []*model.Log, warnings *[]string) ReceiptSettlement {
	settlement := ReceiptSettlement{
		State: ReceiptStateLegacyDerived, Kind: ReceiptKindNone, AmountSource: ReceiptAmountDerived,
	}
	submitQuota, refundQuota := taskLogTotals(logs)
	if submitQuota > 0 {
		settlement.PreQuota = quotaPtr(submitQuota)
	}
	settlement.FinalQuota, settlement.NetChargedQuota = quotaPtr(task.Quota), quotaPtr(task.Quota)
	if refundQuota > 0 {
		settlement.RefundQuota = quotaPtr(refundQuota)
		settlement.Kind = ReceiptKindPartialRefund
		if task.Quota == 0 {
			settlement.Kind = ReceiptKindRefund
		}
	}
	if task.Status == model.TaskStatusFailure {
		if task.SubmitTime > 0 && task.SubmitTime < model.TaskRefundLegacyCutoff {
			// 旧系统的任务明确不退款；超时扫描把它的 quota 清 0 之后这条警告仍然成立（§2.10 第 18 条）。
			*warnings = append(*warnings, ReceiptWarnRefundWaivedLegacy)
		} else if task.Quota > 0 {
			*warnings = append(*warnings, ReceiptWarnFailedTaskQuotaRetained)
		}
	}
	if len(logs) > 0 && !legacyLogsExplainQuota(task, logs) {
		// 任务行的 quota 与日志加起来对不上：旧版本写出的结算 / 退款日志带着随机 request_id，
		// 回执的回退查找找不到它们（§9 第 7 条）。参考金额可能残缺。
		*warnings = append(*warnings, ReceiptWarnLegacyLogsIncomplete)
	}
	return settlement
}

// legacyLogsExplainQuota reports whether the addressable logs account for the
// task's persisted quota: submit + difference settlements - refunds. A task
// whose logs do not add up is likely missing a settlement log this receipt
// cannot address.
func legacyLogsExplainQuota(task *model.Task, logs []*model.Log) bool {
	submitQuota, settleDelta, refundQuota := 0, 0, 0
	consumeSeen := false
	for _, lg := range logs {
		if lg == nil {
			continue
		}
		switch lg.Type {
		case model.LogTypeRefund:
			refundQuota += lg.Quota
		case model.LogTypeConsume:
			stage := taskLogStage(lg, !consumeSeen)
			consumeSeen = true
			if stage == common.WischoicerStageSubmit {
				submitQuota += lg.Quota
			} else {
				settleDelta += lg.Quota
			}
		}
	}
	if submitQuota == 0 {
		return true
	}
	return task.Quota == submitQuota+settleDelta-refundQuota
}

// imagePipelineReceipt reads the ledger of the image task processor (pipeline
// I): its terminal state and its settle / refund ledger rows are written in one
// transaction, so an applied reserve row on a terminal task is the settlement.
// Until the task is terminal nothing after the reserve has happened, and the
// receipt is not final. Its entries come from the same ledger stages (reserve
// → #submit, settle → #settle, refund → #refund), so logs only fill log ids.
func imagePipelineReceipt(task *model.Task, logs []*model.Log, warnings *[]string) (ReceiptSettlement, []ReceiptEntry, string) {
	ledgers, err := model.GetTaskBillingStageLedgers(task.ID)
	if err != nil {
		return ReceiptSettlement{}, nil, ReceiptErrQueryFailed
	}
	stages := map[model.TaskBillingStage]*model.TaskBillingLedger{}
	for _, ledger := range ledgers {
		if _, seen := stages[ledger.Stage]; !seen {
			stages[ledger.Stage] = ledger
		}
	}
	terminal := receiptTaskTerminal(task.Status)
	reserve := stages[model.TaskBillingReserve]
	if reserve == nil || reserve.State != model.BillingStateApplied {
		if !terminal {
			return ReceiptSettlement{State: ReceiptStateNotTerminal, Kind: ReceiptKindNone, PreQuota: quotaPtr(task.Quota), AmountSource: ReceiptAmountTask}, nil, ""
		}
		// 这类任务的计费不走台账，回执无从给出。
		return ReceiptSettlement{}, nil, ReceiptErrReceiptUnavailable
	}
	settlement := ReceiptSettlement{
		Kind: ReceiptKindNone, AmountSource: ReceiptAmountLedger,
		PreQuota: quotaPtr(reserve.QuotaAmount), FinalQuota: quotaPtr(reserve.QuotaAmount),
		RefundQuota: quotaPtr(0), SettledAt: reserve.UpdatedAt, RecordID: reserve.ID,
	}
	var specs []receiptEntrySpec
	submitAt := task.SubmitTime
	if submitAt == 0 {
		submitAt = reserve.CreatedAt
	}
	specs = append(specs, receiptEntrySpec{stage: common.WischoicerStageSubmit, typ: "consume", quota: reserve.QuotaAmount, createdAt: submitAt})
	if !terminal {
		settlement.State, settlement.Authoritative = ReceiptStateNotTerminal, true
		return settlement, buildStagedReceiptEntries(task.TaskID, specs, logs, taskLogStage, warnings), ""
	}
	settlement.State, settlement.Authoritative, settlement.Final = ReceiptStateSettled, true, true
	settlement.NetChargedQuota = quotaPtr(reserve.QuotaAmount)
	switch {
	case stageApplied(stages, model.TaskBillingRefund):
		refund := stages[model.TaskBillingRefund]
		net := max(reserve.QuotaAmount-refund.QuotaAmount, 0)
		settlement.NetChargedQuota, settlement.FinalQuota, settlement.RefundQuota = quotaPtr(net), quotaPtr(net), quotaPtr(refund.QuotaAmount)
		settlement.Kind, settlement.State, settlement.SettledAt = ReceiptKindPartialRefund, ReceiptStatePartialRefunded, refund.UpdatedAt
		if net == 0 {
			settlement.Kind, settlement.State = ReceiptKindRefund, ReceiptStateRefunded
		}
		specs = append(specs, receiptEntrySpec{stage: common.WischoicerStageRefund, typ: "refund", quota: refund.QuotaAmount, createdAt: refund.UpdatedAt})
	case stageApplied(stages, model.TaskBillingSettle):
		settle := stages[model.TaskBillingSettle]
		net := reserve.QuotaAmount + settle.QuotaAmount
		settlement.NetChargedQuota, settlement.FinalQuota, settlement.SettledAt = quotaPtr(net), quotaPtr(net), settle.UpdatedAt
		if settle.QuotaAmount > 0 {
			settlement.Kind = ReceiptKindCharge
		}
		specs = append(specs, receiptEntrySpec{stage: common.WischoicerStageSettle, typ: "consume", quota: settle.QuotaAmount, createdAt: settle.UpdatedAt})
	default:
		specs = append(specs, receiptEntrySpec{stage: common.WischoicerStageSettle, typ: "consume", quota: 0, createdAt: settlement.SettledAt})
	}
	return settlement, buildStagedReceiptEntries(task.TaskID, specs, logs, taskLogStage, warnings), ""
}

func stageApplied(stages map[model.TaskBillingStage]*model.TaskBillingLedger, stage model.TaskBillingStage) bool {
	ledger := stages[stage]
	return ledger != nil && ledger.State == model.BillingStateApplied
}

// ---------------------------------------------------------------------------
// 同步调用回执
// ---------------------------------------------------------------------------

// BuildRequestReceipt 按原用户和调用令牌读取同步回执。
// 即时操作以主库为准，其他调用沿用冻结记录和消费日志。
func BuildRequestReceipt(userID, tokenID int, requestID string) (*TaskReceipt, string, error) {
	operation, opErr := model.LookupDirectOperation(userID, tokenID, requestID)
	if opErr != nil {
		return nil, ReceiptErrQueryFailed, opErr
	}
	if operation != nil {
		return directOperationReceipt(operation), "", nil
	}
	receipt := &TaskReceipt{
		Object:   "task_receipt",
		Subject:  ReceiptSubject{Kind: ReceiptSubjectRequest, ID: requestID, RequestID: requestID},
		Entries:  []ReceiptEntry{},
		Warnings: []string{},
	}
	hold, err := model.FindSyncTokenQuotaHold(requestID)
	if err != nil {
		return nil, ReceiptErrQueryFailed, err
	}
	logs, logsErr := model.GetBillingLogsByRequestID(requestID)
	if logsErr != nil {
		// 日志库读不到：有 hold 时照常由 hold 给出状态与 final（entries 为空、带警告）；
		// 连 hold 都没有就无从判断这次调用是否存在，返回查询失败。
		if hold == nil {
			return nil, ReceiptErrQueryFailed, logsErr
		}
		receipt.Warnings = append(receipt.Warnings, ReceiptWarnLogsUnavailable)
		logs = nil
	}
	// 异步任务的提交、结算、退款日志带着提交请求的 ID，而提交日志在任务结清之前就写了：
	// 它们证明不了这次调用的钱已结清。同步回执只认同步调用自己的日志。
	sync := make([]*model.Log, 0, len(logs))
	for _, lg := range logs {
		if lg != nil && logOtherMap(lg)["is_task"] != true {
			sync = append(sync, lg)
		}
	}
	logs = sync
	if hold == nil && len(logs) == 0 {
		return nil, ReceiptErrRequestNotFound, nil
	}
	// 归属按令牌：别的用户的调用与不存在统一为 404，同用户别的令牌是 403。
	if hold != nil {
		if code := receiptOwnerCode(userID, tokenID, hold.UserId, hold.TokenId); code != "" {
			return nil, code, nil
		}
	}
	for _, lg := range logs {
		if lg == nil {
			continue
		}
		if code := receiptOwnerCode(userID, tokenID, lg.UserId, lg.TokenId); code != "" {
			return nil, code, nil
		}
	}
	if hold != nil {
		view := &ReceiptHold{HoldID: hold.HoldID, Quota: hold.Quota, Status: ReceiptHoldActive}
		if hold.Status == model.TokenQuotaHoldStatusReleased {
			view.Status, view.ReleasedBy, view.ReleasedAt = ReceiptHoldReleased, hold.ReleasedBy, hold.ReleasedAt
		}
		receipt.Hold = view
	}
	consumeQuota, refundQuota, consumedAt := requestLogTotals(logs)
	receipt.Attribution = receiptAttributionFromLogs(logs)
	receipt.Settlement = ReceiptSettlement{Kind: ReceiptKindNone, AmountSource: ReceiptAmountLog}
	if hold != nil {
		receipt.Settlement.RecordID = int64(hold.Id)
	}
	switch {
	case consumeQuota > 0 || consumedAt > 0:
		// 消费日志在结算之后写：日志在，资金结算就已完成。
		receipt.Settlement.State, receipt.Settlement.Authoritative, receipt.Settlement.Final = ReceiptStateSettled, true, true
		receipt.Settlement.Kind, receipt.Settlement.FinalQuota = ReceiptKindCharge, quotaPtr(consumeQuota)
		receipt.Settlement.RefundQuota, receipt.Settlement.NetChargedQuota, receipt.Settlement.SettledAt = quotaPtr(refundQuota), quotaPtr(consumeQuota-refundQuota), consumedAt
		if refundQuota > 0 && consumeQuota == 0 {
			receipt.Settlement.State, receipt.Settlement.Kind = ReceiptStateRefunded, ReceiptKindRefund
		}
	case hold != nil && hold.Status == model.TokenQuotaHoldStatusReleased && hold.ReleasedBy == model.TokenQuotaHoldReleasedByRefund:
		// 先以 refund 释放 hold、再退资金来源，且资金来源退款失败只记日志：
		// 这是现行代码能给出的最强证据，回执识别不了资金来源未退（已知缺口）。
		receipt.Settlement.State, receipt.Settlement.Authoritative, receipt.Settlement.Final = ReceiptStateRefunded, true, true
		receipt.Settlement.Kind, receipt.Settlement.AmountSource, receipt.Settlement.SettledAt = ReceiptKindRefund, ReceiptAmountUnavailable, hold.ReleasedAt
		receipt.Warnings = append(receipt.Warnings, ReceiptWarnAmountUnavailable)
	case hold != nil && hold.Status == model.TokenQuotaHoldStatusReleased && hold.ReleasedBy == model.TokenQuotaHoldReleasedBySettle:
		// hold 以 settle 释放说明资金已结，但实扣金额只能来自消费日志。
		receipt.Settlement.State, receipt.Settlement.Authoritative, receipt.Settlement.Final = ReceiptStateSettled, true, true
		receipt.Settlement.AmountSource, receipt.Settlement.SettledAt = ReceiptAmountUnavailable, hold.ReleasedAt
		receipt.Warnings = append(receipt.Warnings, ReceiptWarnAmountUnavailable)
	case hold != nil && hold.Status == model.TokenQuotaHoldStatusReleased:
		// 孤儿回收不是结算：两小时超时后回补，结果未知。
		receipt.Settlement.State, receipt.Settlement.Kind, receipt.Settlement.AmountSource = ReceiptStateUnknown, ReceiptKindNone, ReceiptAmountUnavailable
	case hold != nil:
		receipt.Settlement.State, receipt.Settlement.Kind, receipt.Settlement.AmountSource = ReceiptStatePending, ReceiptKindNone, ReceiptAmountHold
	default:
		receipt.Settlement.State, receipt.Settlement.Kind, receipt.Settlement.AmountSource = ReceiptStateUnknown, ReceiptKindNone, ReceiptAmountUnavailable
	}
	if receipt.Hold != nil && receipt.Hold.ReleasedBy == model.TokenQuotaHoldReleasedByReclaim && receipt.Settlement.State == ReceiptStateSettled {
		receipt.Hold.ReleasedBeforeSettle = true
	}
	receipt.Entries = buildStagedReceiptEntries(requestID, nil, logs, requestLogStage, &receipt.Warnings)
	if hold != nil && !hasReceiptStage(receipt.Entries, "request") {
		// 日志不可得（读失败、关闭、清理、写失败）时调用方仍要拿到稳定的提供方回执 ID：
		// 由 hold 给出 #request 条目，log_id 为 null，金额是 hold 记下的预占额。
		createdAt := hold.ReservedAt
		if hold.Status == model.TokenQuotaHoldStatusReleased && hold.ReleasedAt > 0 {
			createdAt = hold.ReleasedAt
		}
		receipt.Entries = append([]ReceiptEntry{{
			EntryID: requestID + "#request", Stage: "request", Type: "consume",
			Quota: hold.Quota, CreatedAt: createdAt,
		}}, receipt.Entries...)
	}
	receipt.noteHoldAgainstSettlement()
	return receipt, "", nil
}

func hasReceiptStage(entries []ReceiptEntry, stage string) bool {
	for _, entry := range entries {
		if entry.Stage == stage {
			return true
		}
	}
	return false
}

// receiptOwnerCode answers whether a row that records a user id and a token id
// belongs to the calling token: "" when it does, the error code when it does
// not. A row that recorded no token id belongs to no token.
func receiptOwnerCode(userID, tokenID, ownerUserID, ownerTokenID int) string {
	if ownerUserID != userID {
		return ReceiptErrTaskNotFound
	}
	if ownerTokenID != tokenID {
		return ReceiptErrTaskNotOwnedByToken
	}
	return ""
}

// ---------------------------------------------------------------------------
// 提交回执
// ---------------------------------------------------------------------------

// BuildSubmitReceipt locates a submission by its idempotency key for the
// calling token and builds its receipt. The key is looked up among the intents
// of the token's user from the last 7 days.
func BuildSubmitReceipt(userID, tokenID int, idempotencyKey string, now int64) (*TaskReceipt, string, error) {
	intents, err := model.FindTaskSubmitIntentsByIdempotencyKey(userID, idempotencyKey, now-model.TaskSubmitIntentReceiptLookbackSeconds)
	if err != nil {
		return nil, ReceiptErrQueryFailed, err
	}
	var owned, foreign []*model.TaskSubmitIntent
	for _, intent := range intents {
		// token_id 为 0 的行是这一列出现之前写入的，不归属任何令牌，对谁都按不存在处理。
		switch {
		case intent.TokenId == tokenID:
			owned = append(owned, intent)
		case intent.TokenId != 0:
			foreign = append(foreign, intent)
		}
	}
	if len(owned) == 0 {
		if len(foreign) > 0 {
			return nil, ReceiptErrTaskNotOwnedByToken, nil
		}
		return nil, ReceiptErrTaskNotFound, nil
	}
	if len(owned) > 1 {
		return nil, ReceiptErrIdempotencyKeyAmbiguous, nil
	}
	intent := owned[0]
	if intent.State == model.TaskSubmitIntentStateAccepted {
		if intent.PublicTaskID == "" {
			// 已被接受却没有任务 ID 的意向行无法指向任何任务。
			return nil, ReceiptErrTaskNotFound, nil
		}
		task, exists, err := model.GetByTaskId(userID, intent.PublicTaskID)
		if err != nil {
			return nil, ReceiptErrQueryFailed, err
		}
		if !exists || task == nil || task.PrivateData.TokenId != tokenID {
			return nil, ReceiptErrTaskNotFound, nil
		}
		// 提交已被接受：回执指向任务本身，调用方改用任务回执。
		return BuildTaskReceipt(task, idempotencyKey)
	}
	receipt := &TaskReceipt{
		Object: "task_receipt",
		Subject: ReceiptSubject{
			Kind: ReceiptSubjectSubmitIntent, ID: idempotencyKey, IdempotencyKey: idempotencyKey,
		},
		Entries:  []ReceiptEntry{},
		Warnings: []string{},
		Settlement: ReceiptSettlement{
			Kind: ReceiptKindNone, RecordID: intent.ID, UpdatedAt: intent.UpdatedAt,
		},
	}
	switch intent.State {
	case model.TaskSubmitIntentStateUnknown:
		// 上游可能已接收、应答丢失：钱包保留预扣等人工核对，没有任务行也没有日志。
		receipt.Settlement.State, receipt.Settlement.Authoritative = ReceiptStateSubmitUnknown, true
		receipt.Settlement.NeedsReview, receipt.Settlement.Reason = true, ReceiptStateSubmitUnknown
		receipt.Settlement.AmountSource = ReceiptAmountUnavailable
		receipt.Warnings = append(receipt.Warnings, ReceiptWarnSubmitNeedsReview)
		if intent.PublicTaskID != "" {
			hold, err := receiptHoldOf(intent.PublicTaskID)
			if err != nil {
				return nil, ReceiptErrQueryFailed, err
			}
			receipt.Hold = hold
			if receipt.Hold.Status != ReceiptHoldAbsent {
				receipt.Settlement.PreQuota, receipt.Settlement.AmountSource = quotaPtr(receipt.Hold.Quota), ReceiptAmountHold
			}
		}
	case model.TaskSubmitIntentStateRejected:
		// 上游明确拒绝：预扣在提交请求里退回，但退款不在台账里，NA 不为它背书。
		receipt.Settlement.State, receipt.Settlement.Reason = ReceiptStateRefunded, ReceiptReasonSubmitRejected
		receipt.Settlement.AmountSource = ReceiptAmountUnavailable
		receipt.Warnings = append(receipt.Warnings, ReceiptWarnSubmitRefundUntracked)
	default:
		// recording：提交仍在进行，或进程在记下结果之前退出；没有谁会再推进它。
		receipt.Settlement.State, receipt.Settlement.Reason = ReceiptStatePending, ReceiptReasonSubmissionInProgress
		receipt.Settlement.AmountSource = ReceiptAmountUnavailable
		receipt.Warnings = append(receipt.Warnings, ReceiptWarnSubmitOutcomeUnrecorded)
	}
	return receipt, "", nil
}

// ---------------------------------------------------------------------------
// 回执条目
// ---------------------------------------------------------------------------

// receiptEntrySpec is one stage entry derived from the ledger plan or the task
// row. A matching log only fills in its log_id / request_id / upstream id; the
// stage, type, quota and timestamp stay stable whether or not the log exists.
type receiptEntrySpec struct {
	stage     string
	typ       string
	quota     int
	createdAt int64
}

// buildTaskReceiptEntries builds a task receipt's entries. A tracked task gets
// its stage entries from the ledger plan and the task row: #submit always, and
// the settlement stage once the ledger is applied. Logs attach to their stage
// by billing_stage; a stage whose log is missing (zero difference, per-call
// success, consume logs off, log write failed, logs cleaned up, log DB
// unreachable) keeps its entry with log_id null. A legacy task without a ledger
// has no stable source and keeps the log-derived entries.
func buildTaskReceiptEntries(task *model.Task, ledger *model.TaskBillingLedger, plan *model.TaskTerminalPlan, planUnreadable bool, logs []*model.Log, warnings *[]string) []ReceiptEntry {
	if ledger == nil && !task.TracksSettlement() {
		return buildStagedReceiptEntries(task.TaskID, nil, logs, taskLogStage, warnings)
	}
	hasPlan := plan != nil && !planUnreadable && plan.HasPlan()
	submitQuota := task.Quota
	switch {
	case hasPlan:
		submitQuota = plan.PreQuota
	case ledger != nil:
		submitQuota = ledger.QuotaAmount
	}
	submitAt := task.SubmitTime
	if submitAt == 0 && ledger != nil {
		submitAt = ledger.CreatedAt
	}
	specs := []receiptEntrySpec{{stage: common.WischoicerStageSubmit, typ: "consume", quota: submitQuota, createdAt: submitAt}}
	if ledger != nil && ledger.State == model.BillingStateApplied && plan != nil && !planUnreadable {
		if spec, ok := settledEntrySpec(plan, ledger); ok {
			specs = append(specs, spec)
		}
	}
	return buildStagedReceiptEntries(task.TaskID, specs, logs, taskLogStage, warnings)
}

// settledEntrySpec is the settlement-stage entry of an applied ledger row: the
// stage, type and amount come from the plan (or from the net an operator
// declared on funds_handled), never from whether a log happens to exist. It
// mirrors receiptPlanAmounts: a refund is #refund; a recalc with delta > 0 is
// #settle with the difference; a negative delta is #refund with the difference;
// a zero delta (and kind none) is a zero amount #settle entry.
func settledEntrySpec(plan *model.TaskTerminalPlan, ledger *model.TaskBillingLedger) (receiptEntrySpec, bool) {
	if !plan.HasPlan() && plan.AppliedBy != model.TaskTerminalAppliedByManual {
		return receiptEntrySpec{}, false
	}
	preQuota := plan.PreQuota
	if !plan.HasPlan() {
		preQuota = ledger.QuotaAmount
	}
	settledAt := plan.SettledAt
	if settledAt == 0 {
		settledAt = ledger.UpdatedAt
	}
	kind, finalQuota, clamped := plan.Kind, plan.FinalQuota, plan.Clamped
	if plan.AppliedBy == model.TaskTerminalAppliedByManual {
		kind, finalQuota, clamped = model.TaskTerminalKindRecalc, plan.NetQuota, false
		if plan.NetQuota == 0 && preQuota > 0 {
			kind = model.TaskTerminalKindRefund
		}
	}
	switch kind {
	case model.TaskTerminalKindRefund:
		return receiptEntrySpec{stage: common.WischoicerStageRefund, typ: "refund", quota: preQuota, createdAt: settledAt}, true
	case model.TaskTerminalKindRecalc:
		final := finalQuota
		if clamped {
			final = preQuota
		}
		if final < preQuota {
			return receiptEntrySpec{stage: common.WischoicerStageRefund, typ: "refund", quota: preQuota - final, createdAt: settledAt}, true
		}
		return receiptEntrySpec{stage: common.WischoicerStageSettle, typ: "consume", quota: final - preQuota, createdAt: settledAt}, true
	default:
		// none（以及任何无法归类的 kind，与 receiptPlanAmounts 的默认一致）：零金额 #settle 条目。
		return receiptEntrySpec{stage: common.WischoicerStageSettle, typ: "consume", quota: 0, createdAt: settledAt}, true
	}
}

// buildStagedReceiptEntries lays out the stable stage entries in order and
// attaches the matching logs to them. Entry ids are "{subject id}#{stage}"; a
// stage that has more than one log (which a tracked subject never has) gets an
// ordinal suffix and a warning.
func buildStagedReceiptEntries(subjectID string, specs []receiptEntrySpec, logs []*model.Log, stageOf func(lg *model.Log, firstConsume bool) string, warnings *[]string) []ReceiptEntry {
	entries := make([]ReceiptEntry, 0, len(specs)+len(logs))
	index := make(map[string]int, len(specs))
	stageCount := make(map[string]int, len(specs))
	for _, spec := range specs {
		index[spec.stage] = len(entries)
		stageCount[spec.stage] = 1
		entries = append(entries, ReceiptEntry{
			EntryID: subjectID + "#" + spec.stage, Stage: spec.stage, Type: spec.typ,
			Quota: spec.quota, CreatedAt: spec.createdAt,
		})
	}
	attached := make(map[string]bool, len(specs))
	consumeSeen, duplicated := false, false
	for _, lg := range logs {
		if lg == nil || lg.Type != model.LogTypeConsume && lg.Type != model.LogTypeRefund {
			continue
		}
		stage := stageOf(lg, !consumeSeen)
		if lg.Type == model.LogTypeConsume {
			consumeSeen = true
		}
		if idx, ok := index[stage]; ok && !attached[stage] {
			attached[stage] = true
			entry := &entries[idx]
			if lg.Id != 0 {
				entry.LogID = quotaPtr(lg.Id)
			}
			entry.RequestID = lg.RequestId
			entry.UpstreamRequestID = lg.UpstreamRequestId
			continue
		}
		stageCount[stage]++
		entryID := subjectID + "#" + stage
		if stageCount[stage] > 1 {
			entryID += fmt.Sprintf(":%d", stageCount[stage])
			duplicated = true
		}
		entry := ReceiptEntry{
			EntryID: entryID, Stage: stage, Type: "consume",
			Quota: lg.Quota, CreatedAt: lg.CreatedAt,
			RequestID: lg.RequestId, UpstreamRequestID: lg.UpstreamRequestId,
		}
		if lg.Type == model.LogTypeRefund {
			entry.Type = "refund"
		}
		if lg.Id != 0 {
			entry.LogID = quotaPtr(lg.Id)
		}
		entries = append(entries, entry)
	}
	if duplicated {
		*warnings = append(*warnings, ReceiptWarnDuplicateStageEntries)
	}
	return entries
}

func logOtherMap(lg *model.Log) map[string]any {
	otherMap, _ := common.StrToMap(lg.Other)
	return otherMap
}

// logBillingStage reads the stage stamped on a log: under other.wischoicer for
// attributed logs (WIS-499), at the top level of other for unattributed task
// logs.
func logBillingStage(lg *model.Log) string {
	otherMap := logOtherMap(lg)
	if w, _ := otherMap["wischoicer"].(map[string]any); w != nil {
		if stage := common.WischoicerMapString(w, "billing_stage"); stage != "" {
			return stage
		}
	}
	return common.WischoicerMapString(otherMap, "billing_stage")
}

// taskLogStage names the stage of a task's usage log. A log carries its stage;
// the stage wins over position, so cleaning up the submit log never renames the
// settle log. Logs written before the stage was stamped fall back to the keys
// their writer used (a difference settle log carries actual_quota; the submit
// log does not), and only then to the old positional rule: the first consume
// log is the submission, any later one is a difference settlement. That last
// rule is order based and can rename entries when logs are cleaned up — it
// only ever applies to logs this change predates (documented in §9).
func taskLogStage(lg *model.Log, firstConsume bool) string {
	if lg.Type == model.LogTypeRefund {
		return common.WischoicerStageRefund
	}
	if stage := logBillingStage(lg); stage == common.WischoicerStageSubmit || stage == common.WischoicerStageSettle {
		return stage
	}
	if _, isDifference := logOtherMap(lg)["actual_quota"]; isDifference {
		return common.WischoicerStageSettle
	}
	if firstConsume {
		return common.WischoicerStageSubmit
	}
	return common.WischoicerStageSettle
}

// requestLogStage names the stage of a synchronous call's usage log.
func requestLogStage(lg *model.Log, _ bool) string {
	switch {
	case lg.Type == model.LogTypeRefund:
		return "refund"
	case logOtherMap(lg)["violation_fee"] == true:
		return "violation_fee"
	}
	return "request"
}

func taskLogTotals(logs []*model.Log) (submitQuota, refundQuota int) {
	consumeSeen := false
	for _, lg := range logs {
		if lg == nil {
			continue
		}
		switch {
		case lg.Type == model.LogTypeRefund:
			refundQuota += lg.Quota
		case lg.Type == model.LogTypeConsume && !consumeSeen:
			// 预扣额取提交那一条消费日志。
			submitQuota = lg.Quota
			consumeSeen = true
		}
	}
	return submitQuota, refundQuota
}

func requestLogTotals(logs []*model.Log) (consumeQuota, refundQuota int, consumedAt int64) {
	for _, lg := range logs {
		if lg == nil {
			continue
		}
		switch lg.Type {
		case model.LogTypeConsume:
			consumeQuota += lg.Quota
			if consumedAt == 0 || lg.CreatedAt < consumedAt {
				consumedAt = lg.CreatedAt
			}
		case model.LogTypeRefund:
			refundQuota += lg.Quota
		}
	}
	return consumeQuota, refundQuota, consumedAt
}

func receiptAttributionFromLogs(logs []*model.Log) *ReceiptAttribution {
	for _, lg := range logs {
		if lg == nil {
			continue
		}
		w, _ := logOtherMap(lg)["wischoicer"].(map[string]any)
		if attr := common.WischoicerAttributionFromMap(w); attr != nil && attr.IsAttributed() {
			return receiptAttributionOf(attr)
		}
	}
	return nil
}

// ReceiptIsTerminal reports whether the receipt's subject reached a final
// outcome; require=terminal is answered with it.
func ReceiptIsTerminal(receipt *TaskReceipt) bool {
	if receipt.Task != nil {
		return receipt.Task.Terminal
	}
	if receipt.Subject.Kind == ReceiptSubjectSubmitIntent {
		return receipt.Settlement.State == ReceiptStateRefunded
	}
	return receipt.Settlement.Final
}
