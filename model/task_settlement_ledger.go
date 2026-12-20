package model

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// 任务终态结算台账（WIS #83 / #88 N2）。
//
// 管线 G（通用任务插件中继）的任务先写终态、再另行结算。这里用既有的
// task_billing_ledger 表为每个带跟踪标记的任务记一行 stage=terminal 的台账，
// 回答「钱结清了没」：
//
//	pending（方案未写入，资金一定没动）
//	  → pending（方案已写入，资金一定没动）
//	  → applying（正在执行资金动作，资金是否已动不确定）
//	  → applied（已完成）
//
// 执行失败的分流由 service 层判定：第一步资金动作就报错（确定没动钱）回到 pending 退避重试；
// 钱已动而回写未完成、或重试耗尽，转 manual_review，不再自动动钱。
// 资金动作一律由既有的资金函数完成，本文件只推进台账状态。
// 管线 I（图片任务处理器）继续使用 reserve / settle / refund 三个 stage，互不影响。

// Plan phases: who executes the plan.
const (
	// TaskTerminalPhaseTerminal 的方案由轮询协程或兜底扫描经任务级资金函数执行。
	TaskTerminalPhaseTerminal = "terminal"
	// TaskTerminalPhaseSubmit 的方案只能由提交请求里的 BillingSession 执行（提交即终态），
	// 兜底扫描不能执行，停在 pending 超过宽限期即转人工。
	TaskTerminalPhaseSubmit = "submit"
)

// Plan kinds. The receipt derives its public kind (none / charge / partial_refund / refund)
// from Kind plus PreQuota and FinalQuota.
const (
	TaskTerminalKindNone   = "none"
	TaskTerminalKindRecalc = "recalc"
	TaskTerminalKindRefund = "refund"
)

// Manual review reasons, surfaced as the receipt's settlement.reason.
const (
	TaskTerminalReasonRetriesExhausted       = "retries_exhausted"
	TaskTerminalReasonApplyingStuck          = "applying_stuck"
	TaskTerminalReasonWritebackIncomplete    = "funds_moved_writeback_incomplete"
	TaskTerminalReasonHoldReleaseIncomplete  = "hold_release_incomplete"
	TaskTerminalReasonUsageResultLost        = "usage_result_lost"
	TaskTerminalReasonRollbackUnverified     = "rollback_window_unverified"
	TaskTerminalReasonSubmitSettlementFailed = "submit_settlement_failed"
	TaskTerminalReasonSubmitUnfinished       = "submit_settlement_unfinished"
	TaskTerminalReasonTaskMissing            = "task_missing"
	TaskTerminalReasonPlanUnreadable         = "plan_unreadable"
	TaskTerminalReasonPlanQuotaMismatch      = "plan_quota_mismatch"
)

// AppliedBy records which path completed the plan.
const (
	TaskTerminalAppliedByPoll      = "poll"
	TaskTerminalAppliedByScan      = "scan"
	TaskTerminalAppliedByReconcile = "scan_reconcile"
	TaskTerminalAppliedBySubmit    = "submit"
	TaskTerminalAppliedByManual    = "manual"
)

// Manual resolution decisions accepted by the root review endpoint.
const (
	TaskTerminalReviewDecisionFundsHandled   = "funds_handled"
	TaskTerminalReviewDecisionFundsUntouched = "funds_untouched"
)

const taskTerminalPlanSchema = "wis.task_terminal_settlement/1"

// TaskTerminalPlan is the JSON document stored in the terminal ledger row's
// BillingSnapshot. It is written before any money moves, so a process that dies
// mid-settlement leaves a row the sweep can act on without guessing.
type TaskTerminalPlan struct {
	Schema string `json:"schema"`
	Phase  string `json:"phase"`
	// Kind is empty until the plan is decided.
	Kind         string `json:"kind,omitempty"`
	Reason       string `json:"reason,omitempty"`
	RefundReason string `json:"refund_reason,omitempty"`
	PreQuota     int    `json:"pre_quota"`
	FinalQuota   int    `json:"final_quota"`
	Clamped      bool   `json:"clamped,omitempty"`
	// ReasonMessage / Clamp / TieredUsageFacts / MatchedTier reproduce the
	// arguments RecalculateTaskQuota receives, so the sweep's log matches the
	// poller's.
	ReasonMessage    *common.Message    `json:"reason_message,omitempty"`
	Clamp            *common.QuotaClamp `json:"clamp,omitempty"`
	TieredUsageFacts map[string]any     `json:"tiered_usage_facts,omitempty"`
	MatchedTier      string             `json:"matched_tier,omitempty"`

	// FundingStep records what the money step of attempt FundingAttempt is known
	// to have done. It is written BEFORE the money function is called
	// (TaskTerminalFundingStepMoving) and settled after it returned
	// (TaskTerminalFundingStepMoved / TaskTerminalFundingStepNotMoved), each time
	// in an update pinned to that attempt. So a row that moved money can never
	// say "not moved" or "not started": at worst it says "moving". Empty when no
	// attempt has started a money step. funds_untouched is accepted only while
	// FundingStepFor says the current attempt did not move money.
	FundingStep string `json:"funding_step,omitempty"`
	// FundingAttempt is the row's attempt_count the FundingStep belongs to. A
	// marker of an earlier attempt says nothing about the current one; see
	// FundingStepFor.
	FundingAttempt int `json:"funding_attempt,omitempty"`
	// RetryBase is the row's attempt_count when an operator returned the row to
	// pending. attempt_count itself never resets: it is the fencing token that
	// keeps an overtaken worker from matching a later claim. The retry budget of
	// the new series counts attempts after this base.
	RetryBase int `json:"retry_base,omitempty"`
	// Result fields, filled when the row leaves the executing states.
	ReviewReason     string                        `json:"review_reason,omitempty"`
	AppliedBy        string                        `json:"applied_by,omitempty"`
	SettledAt        int64                         `json:"settled_at,omitempty"`
	NetQuota         int                           `json:"net_quota,omitempty"`
	ManualResolution *TaskTerminalManualResolution `json:"manual_resolution,omitempty"`
}

// TaskTerminalManualResolution is the operator conclusion recorded by the root
// review endpoint. The endpoint records the conclusion only; it never moves money.
type TaskTerminalManualResolution struct {
	Decision   string `json:"decision"`
	Note       string `json:"note"`
	AdminID    int    `json:"admin_id"`
	ResolvedAt int64  `json:"resolved_at"`
}

// Funding steps recorded on a plan.
const (
	// TaskTerminalFundingStepMoving is written, pinned to the attempt, right
	// before the money function is called. Until the attempt replaces it, the
	// money may or may not have moved.
	TaskTerminalFundingStepMoving   = "moving"
	TaskTerminalFundingStepMoved    = "moved"
	TaskTerminalFundingStepNotMoved = "not_moved"
)

// FundingStepFor is the funding step that can be trusted for the row's current
// attempt. A marker of an earlier attempt is not one: the current attempt has
// not started its money step until it writes its own marker, so the result is
// empty. A marker that carries no attempt (written before attempts were bound
// to markers) is taken at face value; that only matters for rows written before
// the binding existed, where the only writer of an unbound not_moved is an
// operator confirming attempt 0 never moved money.
func (p *TaskTerminalPlan) FundingStepFor(attempt int) string {
	if p == nil || p.FundingStep == "" {
		return ""
	}
	if p.FundingAttempt == 0 || p.FundingAttempt == attempt {
		return p.FundingStep
	}
	return ""
}

// Plan reasons the ledger derives itself when an operator confirms that no
// money moved on a row that never had a plan. They match the reasons the
// service writes on decided plans.
const (
	taskTerminalPlanReasonReconciled = "reconciled_by_scan"
	taskTerminalPlanReasonPerCall    = "per_call"
)

// HasPlan reports whether a settlement plan has been decided for the row.
func (p *TaskTerminalPlan) HasPlan() bool {
	return p != nil && p.Kind != ""
}

func (p *TaskTerminalPlan) JSON() (string, error) {
	b, err := common.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("marshal task terminal plan: %w", err)
	}
	return string(b), nil
}

func DecodeTaskTerminalPlan(snapshot json.RawMessage) (*TaskTerminalPlan, error) {
	plan := &TaskTerminalPlan{}
	if len(snapshot) == 0 {
		return plan, nil
	}
	if err := common.Unmarshal(snapshot, plan); err != nil {
		return nil, fmt.Errorf("decode task terminal plan: %w", err)
	}
	return plan, nil
}

func newTaskTerminalPlan(phase string) *TaskTerminalPlan {
	return &TaskTerminalPlan{Schema: taskTerminalPlanSchema, Phase: phase}
}

// recordSubmitStageTerminalLedgerTx creates the terminal ledger row of a task
// that is stored already terminal, inside the transaction that stores the task.
func recordSubmitStageTerminalLedgerTx(tx *gorm.DB, task *Task) error {
	if task == nil || !task.TracksSettlement() || task.Status != TaskStatusSuccess && task.Status != TaskStatusFailure {
		return nil
	}
	plan := newTaskTerminalPlan(TaskTerminalPhaseSubmit)
	snapshot, err := plan.JSON()
	if err != nil {
		return err
	}
	_, _, err = insertTaskTerminalLedger(tx, task.ID, task.Quota, snapshot)
	return err
}

// insertTaskTerminalLedger inserts the terminal row through RecordBillingStage
// (the single idempotent insert of the ledger) and stores the snapshot.
func insertTaskTerminalLedger(tx *gorm.DB, taskDBID int64, reservedQuota int, snapshot string) (bool, *TaskBillingLedger, error) {
	if taskDBID <= 0 {
		return false, nil, fmt.Errorf("task terminal ledger: task db id is required")
	}
	created, ledger, err := RecordBillingStage(tx, TaskBillingStageIntent{TaskDBID: taskDBID, Stage: TaskBillingTerminal, QuotaAmount: max(reservedQuota, 0)})
	if err != nil {
		return false, nil, err
	}
	if created && snapshot != "" {
		if err := tx.Model(&TaskBillingLedger{}).Where("id = ?", ledger.ID).
			Updates(map[string]any{"billing_snapshot": json.RawMessage(snapshot), "updated_at": common.GetTimestamp()}).Error; err != nil {
			return false, nil, err
		}
		ledger.BillingSnapshot = json.RawMessage(snapshot)
	}
	return created, ledger, nil
}

// EnsureTaskTerminalLedger returns the task's terminal ledger row, creating it
// (pending, no plan) when absent. Call it before the terminal status CAS: a
// failure means this round must not advance the task to terminal.
func EnsureTaskTerminalLedger(taskDBID int64, reservedQuota int) (*TaskBillingLedger, error) {
	snapshot, err := newTaskTerminalPlan(TaskTerminalPhaseTerminal).JSON()
	if err != nil {
		return nil, err
	}
	_, ledger, err := insertTaskTerminalLedger(DB, taskDBID, reservedQuota, snapshot)
	return ledger, err
}

// GetTaskTerminalLedger returns the task's terminal ledger row, or nil when the
// task has none.
func GetTaskTerminalLedger(taskDBID int64) (*TaskBillingLedger, error) {
	var ledger TaskBillingLedger
	err := DB.Where("task_db_id = ? AND stage = ?", taskDBID, TaskBillingTerminal).First(&ledger).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ledger, nil
}

func transitionTaskTerminalLedger(ledgerID int64, fromStates []string, changes map[string]any) (bool, error) {
	result := DB.Model(&TaskBillingLedger{}).
		Where("id = ? AND stage = ? AND state IN ?", ledgerID, TaskBillingTerminal, fromStates).
		Updates(changes)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// WriteTaskTerminalPlan stores the decided plan while the row stays pending.
// Money has not moved at this point, so the sweep may execute the plan later.
// It reports false when the row is no longer pending or nothing was written.
func WriteTaskTerminalPlan(ledgerID int64, plan *TaskTerminalPlan) (bool, error) {
	snapshot, err := plan.JSON()
	if err != nil {
		return false, err
	}
	now := common.GetTimestamp()
	return transitionTaskTerminalLedger(ledgerID, []string{BillingStatePending}, map[string]any{
		"billing_snapshot": json.RawMessage(snapshot),
		"updated_at":       now,
		"next_run_at":      0,
	})
}

// ClaimTaskTerminalLedger takes the pending → applying transition. Only the
// caller whose update matches a row executes the money step, which is what keeps
// two pollers or two master nodes from moving money twice.
func ClaimTaskTerminalLedger(ledgerID int64, now int64) (bool, error) {
	return transitionTaskTerminalLedger(ledgerID, []string{BillingStatePending}, map[string]any{
		"state":         BillingStateApplying,
		"attempt_count": gorm.Expr("attempt_count + 1"),
		"last_error":    "",
		"next_run_at":   0,
		"updated_at":    now,
	})
}

// transitionTaskTerminalLedgerAt is transitionTaskTerminalLedger pinned to one
// attempt. A worker whose claim was overtaken (a stale pass moved the row to
// review, an operator returned it and another worker claimed it again) cannot
// finish or defer the newer attempt.
func transitionTaskTerminalLedgerAt(ledgerID int64, fromStates []string, attempt int, changes map[string]any) (bool, error) {
	result := DB.Model(&TaskBillingLedger{}).
		Where("id = ? AND stage = ? AND state IN ? AND attempt_count = ?", ledgerID, TaskBillingTerminal, fromStates, attempt).
		Updates(changes)
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected == 1, nil
}

// ErrTaskTerminalLedgerNotOnAttempt is returned when a transition pinned to an
// attempt matches nothing: the row is no longer applying on that attempt (a
// stale pass moved it to review, or another worker claimed it again).
var ErrTaskTerminalLedgerNotOnAttempt = errors.New("task terminal ledger: the row is no longer applying on this attempt")

// MarkTaskTerminalFundingStarted records, before the money function is called,
// that this attempt started its money step. The update is pinned to the attempt
// that claimed the row and reports false when the row moved on in the meantime,
// in which case the caller must not call the money function.
func MarkTaskTerminalFundingStarted(ledgerID int64, plan *TaskTerminalPlan, attempt int, now int64) (bool, error) {
	plan.FundingStep, plan.FundingAttempt = TaskTerminalFundingStepMoving, attempt
	snapshot, err := plan.JSON()
	if err != nil {
		return false, err
	}
	return transitionTaskTerminalLedgerAt(ledgerID, []string{BillingStateApplying}, attempt, map[string]any{
		"billing_snapshot": json.RawMessage(snapshot),
		"updated_at":       now,
	})
}

// FinishTaskTerminalLedger takes applying → applied and stores the result. The
// update is pinned to the attempt that claimed the row; it returns
// ErrTaskTerminalLedgerNotOnAttempt when the row is no longer on it.
func FinishTaskTerminalLedger(ledgerID int64, plan *TaskTerminalPlan, attempt int, now int64) error {
	plan.SettledAt = now
	snapshot, err := plan.JSON()
	if err != nil {
		return err
	}
	ok, err := transitionTaskTerminalLedgerAt(ledgerID, []string{BillingStateApplying}, attempt, map[string]any{
		"state":            BillingStateApplied,
		"billing_snapshot": json.RawMessage(snapshot),
		"last_error":       "",
		"updated_at":       now,
	})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: ledger %d could not be finished", ErrTaskTerminalLedgerNotOnAttempt, ledgerID)
	}
	return nil
}

// MarkTaskTerminalLedgerApplied records a plan as applied without an applying
// phase: the submit request's own settlement, a sweep that only reconciles the
// books, or an operator's confirmation. fromStates lists the states accepted.
func MarkTaskTerminalLedgerApplied(ledgerID int64, plan *TaskTerminalPlan, fromStates []string, now int64) (bool, error) {
	plan.SettledAt = now
	snapshot, err := plan.JSON()
	if err != nil {
		return false, err
	}
	return transitionTaskTerminalLedger(ledgerID, fromStates, map[string]any{
		"state":            BillingStateApplied,
		"billing_snapshot": json.RawMessage(snapshot),
		"last_error":       "",
		"next_run_at":      0,
		"updated_at":       now,
	})
}

// DeferTaskTerminalLedger returns applying → pending with a backoff, only while
// the row is still on the attempt that claimed it. The money step reported that
// it did not move funds, which is recorded on the plan in the same update, so
// the retained plan is safe to execute again. It reports false when the row
// moved on in the meantime (for example a stale pass sent it to review).
func DeferTaskTerminalLedger(ledgerID int64, plan *TaskTerminalPlan, lastError string, nextRunAt int64, attempt int, now int64) (bool, error) {
	plan.FundingStep, plan.FundingAttempt = TaskTerminalFundingStepNotMoved, attempt
	snapshot, err := plan.JSON()
	if err != nil {
		return false, err
	}
	return transitionTaskTerminalLedgerAt(ledgerID, []string{BillingStateApplying}, attempt, map[string]any{
		"state":            BillingStatePending,
		"billing_snapshot": json.RawMessage(snapshot),
		"last_error":       truncateTaskTerminalError(lastError),
		"next_run_at":      nextRunAt,
		"updated_at":       now,
	})
}

// SendTaskTerminalLedgerToReview moves the row to manual_review from any of
// fromStates. Automatic money movement stops here until an operator decides.
func SendTaskTerminalLedgerToReview(ledgerID int64, reason string, fromStates []string, plan *TaskTerminalPlan, now int64) (bool, error) {
	plan.ReviewReason = reason
	snapshot, err := plan.JSON()
	if err != nil {
		return false, err
	}
	return transitionTaskTerminalLedger(ledgerID, fromStates, map[string]any{
		"state":            BillingStateManualReview,
		"billing_snapshot": json.RawMessage(snapshot),
		"last_error":       truncateTaskTerminalError(reason),
		"next_run_at":      0,
		"updated_at":       now,
	})
}

// SendTaskTerminalLedgerToReviewAt is SendTaskTerminalLedgerToReview pinned to
// one attempt_count. It reports false when the row is not in fromStates on that
// attempt, so a worker acting on a stale copy never moves a row that was
// claimed again in the meantime.
func SendTaskTerminalLedgerToReviewAt(ledgerID int64, reason string, fromStates []string, attempt int, plan *TaskTerminalPlan, now int64) (bool, error) {
	plan.ReviewReason = reason
	snapshot, err := plan.JSON()
	if err != nil {
		return false, err
	}
	return transitionTaskTerminalLedgerAt(ledgerID, fromStates, attempt, map[string]any{
		"state":            BillingStateManualReview,
		"billing_snapshot": json.RawMessage(snapshot),
		"last_error":       truncateTaskTerminalError(reason),
		"next_run_at":      0,
		"updated_at":       now,
	})
}

// SendTaskTerminalLedgerApplyingToReview moves an applying row to manual_review,
// pinned to the attempt that claimed it.
func SendTaskTerminalLedgerApplyingToReview(ledgerID int64, reason string, attempt int, plan *TaskTerminalPlan, now int64) (bool, error) {
	return SendTaskTerminalLedgerToReviewAt(ledgerID, reason, []string{BillingStateApplying}, attempt, plan, now)
}

// SendStuckTaskTerminalLedgerToReview is the sweep's path for a row that has
// been applying beyond the grace period. It keeps the row's own document and
// only stamps the review reason onto it. A document that cannot be decoded is
// replaced by a readable one: the row has to reach manual review, it must not
// stay applying forever. The write is pinned to the attempt the sweep saw: a
// row that was claimed again in the meantime is left to its new worker.
func SendStuckTaskTerminalLedgerToReview(ledger *TaskBillingLedger, reason string, now int64) (bool, error) {
	plan, err := DecodeTaskTerminalPlan(ledger.BillingSnapshot)
	if err != nil || plan == nil {
		plan = newTaskTerminalPlan(TaskTerminalPhaseTerminal)
	}
	if plan.Schema == "" {
		plan.Schema = taskTerminalPlanSchema
	}
	if plan.Phase == "" {
		plan.Phase = TaskTerminalPhaseTerminal
	}
	return SendTaskTerminalLedgerApplyingToReview(ledger.ID, reason, ledger.AttemptCount, plan, now)
}

func truncateTaskTerminalError(text string) string {
	const maxLen = 255
	if len(text) <= maxLen {
		return text
	}
	return text[:maxLen]
}

// ListDueTaskTerminalLedgers returns pending terminal rows whose backoff has
// elapsed. The state index serves the lookup; the tasks table is not scanned.
func ListDueTaskTerminalLedgers(now int64, limit int) ([]*TaskBillingLedger, error) {
	if limit <= 0 {
		return nil, nil
	}
	var ledgers []*TaskBillingLedger
	err := DB.Where("stage = ? AND state = ? AND next_run_at <= ?", TaskBillingTerminal, BillingStatePending, now).
		Order("next_run_at ASC").Order("id ASC").Limit(limit).Find(&ledgers).Error
	return ledgers, err
}

// ListStaleApplyingTaskTerminalLedgers returns terminal rows that have been
// applying for longer than graceSeconds. Such a row may have moved money.
func ListStaleApplyingTaskTerminalLedgers(now int64, graceSeconds int64, limit int) ([]*TaskBillingLedger, error) {
	if limit <= 0 {
		return nil, nil
	}
	var ledgers []*TaskBillingLedger
	err := DB.Where("stage = ? AND state = ? AND updated_at < ?", TaskBillingTerminal, BillingStateApplying, now-graceSeconds).
		Order("updated_at ASC").Order("id ASC").Limit(limit).Find(&ledgers).Error
	return ledgers, err
}

// CountTaskTerminalLedgersInState counts terminal ledger rows in one state.
func CountTaskTerminalLedgersInState(state string) (int64, error) {
	var count int64
	err := DB.Model(&TaskBillingLedger{}).Where("stage = ? AND state = ?", TaskBillingTerminal, state).Count(&count).Error
	return count, err
}

// ListTaskTerminalLedgersForReview lists the rows waiting for an operator,
// oldest first, with the total count.
func ListTaskTerminalLedgersForReview(page, pageSize int) ([]*TaskBillingLedger, int64, error) {
	var total int64
	if err := DB.Model(&TaskBillingLedger{}).
		Where("stage = ? AND state = ?", TaskBillingTerminal, BillingStateManualReview).Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var ledgers []*TaskBillingLedger
	err := DB.Where("stage = ? AND state = ?", TaskBillingTerminal, BillingStateManualReview).
		Order("updated_at ASC").Order("id ASC").Offset((page - 1) * pageSize).Limit(pageSize).
		Find(&ledgers).Error
	return ledgers, total, err
}

// GetTaskTerminalLedgerByID loads one terminal ledger row.
func GetTaskTerminalLedgerByID(ledgerID int64) (*TaskBillingLedger, error) {
	var ledger TaskBillingLedger
	if err := DB.Where("id = ? AND stage = ?", ledgerID, TaskBillingTerminal).First(&ledger).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &ledger, nil
}

// ErrTaskTerminalSubmitPhaseManualOnly is returned when an operator tries to
// hand a submit-stage row back to the sweep. The plan of such a row can only
// run inside the submit request that created it, which is gone; nothing
// automatic is left to execute it, so only funds_handled closes the row.
var ErrTaskTerminalSubmitPhaseManualOnly = errors.New("task terminal ledger: a submit-stage settlement can only be closed as funds_handled")

// ErrTaskTerminalFundingAlreadyMoved is returned when funds_untouched is
// submitted for a row whose funding step already succeeded. Replaying that plan
// would move money twice; the row must be closed as funds_handled.
var ErrTaskTerminalFundingAlreadyMoved = errors.New("task terminal ledger: the settlement already moved funds; close it as funds_handled")

// ErrTaskTerminalFundingStarted is returned when funds_untouched is submitted
// for a row whose current attempt started its money step and never recorded the
// outcome (the worker died in or right after the money call). Whether money
// moved can only be read off the wallet, so the row must be closed as
// funds_handled.
var ErrTaskTerminalFundingStarted = errors.New("task terminal ledger: the funding step of this attempt started and its outcome is unknown; close it as funds_handled")

// ErrTaskTerminalSweepCannotExecute is returned when funds_untouched is
// submitted for a row the sweep has no plan it could execute: the task row is
// gone, or the settlement depended on a usage result that no longer exists.
// Returning such a row to pending would only send it back to review.
var ErrTaskTerminalSweepCannotExecute = errors.New("task terminal ledger: the sweep has no settlement it can execute for this row; close it as funds_handled")

// ResolveTaskTerminalLedgerReview records an operator's conclusion on a
// manual_review row. funds_handled closes the row as applied (the receipt
// becomes final); netQuota is the net amount the operator verified was charged
// in the end, which the receipt then reports in place of the plan's target. An
// applied row whose snapshot cannot be decoded also closes this way: its
// receipt reads as needing review, so the operator needs a way to rewrite the
// document.
//
// funds_untouched puts the row back to pending so the sweep executes a plan,
// but only when the row's current attempt is known not to have moved money:
//   - a row whose current attempt moved funds, or started its money step and
//     never recorded the outcome, is refused: replaying the plan could move
//     money twice, so the row must be closed as funds_handled. A marker left
//     by an earlier attempt does not count (see FundingStepFor);
//   - a submit-stage row is refused: nothing is left that could run its plan;
//   - a row without an executable plan is refused too, so it never bounces
//     between pending and review. When a plan can be derived from the task's
//     current state (a failed task is refunded in full) that plan is stored on
//     the row.
//
// Neither decision moves money here.
func ResolveTaskTerminalLedgerReview(ledgerID int64, decision string, netQuota int, resolution *TaskTerminalManualResolution, now int64) (bool, error) {
	ledger, err := GetTaskTerminalLedgerByID(ledgerID)
	if err != nil {
		return false, err
	}
	if ledger == nil {
		return false, nil
	}
	plan, decodeErr := DecodeTaskTerminalPlan(ledger.BillingSnapshot)
	unreadable := decodeErr != nil || plan == nil
	if unreadable {
		// 快照损坏：按没有方案处理，人工结论会把它重写成一份可读的文档。
		plan = newTaskTerminalPlan(TaskTerminalPhaseTerminal)
	}
	plan.ManualResolution = resolution
	switch decision {
	case TaskTerminalReviewDecisionFundsHandled:
		// 待处理的行；applied 却快照损坏的行不在待处理列表里，只能这样收口。
		resolvable := ledger.State == BillingStateManualReview || ledger.State == BillingStateApplied && unreadable
		if !resolvable {
			return false, nil
		}
		plan.AppliedBy = TaskTerminalAppliedByManual
		plan.NetQuota = netQuota
		plan.FundingStep, plan.FundingAttempt = "", 0
		plan.ReviewReason = ""
		return MarkTaskTerminalLedgerApplied(ledgerID, plan, []string{ledger.State}, now)
	case TaskTerminalReviewDecisionFundsUntouched:
		if ledger.State != BillingStateManualReview {
			return false, nil
		}
		if plan.Phase == TaskTerminalPhaseSubmit {
			return false, ErrTaskTerminalSubmitPhaseManualOnly
		}
		switch plan.FundingStepFor(ledger.AttemptCount) {
		case TaskTerminalFundingStepMoved:
			return false, ErrTaskTerminalFundingAlreadyMoved
		case TaskTerminalFundingStepMoving:
			return false, ErrTaskTerminalFundingStarted
		}
		if err := prepareTerminalPlanForSweep(ledger, plan); err != nil {
			return false, err
		}
		// 操作者确认当前这一轮没有动过钱：以人工结论作为证据写进方案，并绑定到当前轮次。
		// attempt_count 不归零（它是认领的栅栏令牌），新的重试预算从这一刻的计数起算；
		// 下一轮认领后、动钱之前会写入它自己的 moving 标记。
		plan.FundingStep, plan.FundingAttempt = TaskTerminalFundingStepNotMoved, ledger.AttemptCount
		plan.RetryBase = ledger.AttemptCount
		plan.ReviewReason = ""
		snapshot, err := plan.JSON()
		if err != nil {
			return false, err
		}
		return transitionTaskTerminalLedger(ledgerID, []string{BillingStateManualReview}, map[string]any{
			"state":            BillingStatePending,
			"billing_snapshot": json.RawMessage(snapshot),
			"last_error":       "",
			"next_run_at":      now,
			"updated_at":       now,
		})
	default:
		return false, fmt.Errorf("task terminal ledger: unknown review decision %q", decision)
	}
}

// prepareTerminalPlanForSweep makes sure a plan on a row returned to pending can
// be executed by the sweep as it stands.
func prepareTerminalPlanForSweep(ledger *TaskBillingLedger, plan *TaskTerminalPlan) error {
	if plan.Schema == "" {
		plan.Schema = taskTerminalPlanSchema
	}
	if plan.Phase == "" {
		plan.Phase = TaskTerminalPhaseTerminal
	}
	task, err := GetTaskForSettlement(ledger.TaskDBID)
	if err != nil {
		return err
	}
	if task == nil {
		return ErrTaskTerminalSweepCannotExecute
	}
	if !plan.HasPlan() {
		derived, ok := derivableTerminalPlanForSweep(task)
		if !ok {
			return ErrTaskTerminalSweepCannotExecute
		}
		derived.ManualResolution = plan.ManualResolution
		*plan = *derived
		return nil
	}
	if task.Quota != plan.PreQuota {
		// 方案与任务行的额度对不上（plan_quota_mismatch）：人工已确认资金没动过，
		// 以任务行当前的额度作为预扣额重新对齐方案。
		plan.PreQuota = task.Quota
		switch plan.Kind {
		case TaskTerminalKindRefund:
			plan.FinalQuota = 0
		case TaskTerminalKindNone:
			plan.FinalQuota = task.Quota
		}
		plan.Clamped = task.PrivateData.StrictQuotaCap && plan.Kind == TaskTerminalKindRecalc && plan.FinalQuota > plan.PreQuota
	}
	return nil
}

// derivableTerminalPlanForSweep is the plan the sweep executes after an operator
// confirmed that no money moved on a row that never had one: a failed task is
// refunded in full, a per-call success only releases its hold. Anything else
// would need a usage result that is no longer there.
func derivableTerminalPlanForSweep(task *Task) (*TaskTerminalPlan, bool) {
	if task.Status == TaskStatusFailure {
		plan := newTaskTerminalPlan(TaskTerminalPhaseTerminal)
		plan.Kind, plan.Reason, plan.RefundReason = TaskTerminalKindRefund, taskTerminalPlanReasonReconciled, task.FailReason
		plan.PreQuota, plan.FinalQuota = task.Quota, 0
		return plan, true
	}
	if bc := task.PrivateData.BillingContext; bc != nil && bc.PerCallBilling {
		plan := newTaskTerminalPlan(TaskTerminalPhaseTerminal)
		plan.Reason = taskTerminalPlanReasonPerCall
		plan.Kind = TaskTerminalKindNone
		plan.PreQuota, plan.FinalQuota = task.Quota, task.Quota
		return plan, true
	}
	return nil, false
}

// GetTaskQuotaForSettlement reads the persisted quota of one task without
// loading its data column. Settlement uses it to verify a money function's
// write-back completed.
func GetTaskQuotaForSettlement(taskDBID int64) (int, error) {
	var quota int
	err := DB.Model(&Task{}).Select("quota").Where("id = ?", taskDBID).Scan(&quota).Error
	return quota, err
}

// GetTaskForReceipt loads one task of a user for its receipt without the data
// column (which can hold large upstream payloads the receipt never reads).
func GetTaskForReceipt(userID int, taskID string) (*Task, bool, error) {
	if taskID == "" {
		return nil, false, nil
	}
	var task Task
	err := DB.Omit("data").Where("user_id = ? and task_id = ?", userID, taskID).First(&task).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &task, true, nil
}

// GetTaskForSettlement loads a task for the sweep, without the data column the
// money functions never read.
func GetTaskForSettlement(taskDBID int64) (*Task, error) {
	var task Task
	err := DB.Omit("data").First(&task, taskDBID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &task, nil
}
