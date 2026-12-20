package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/bytedance/gopkg/util/gopool"
)

// 任务终态结算的台账推进与兜底扫描（WIS #83 / #88 N2）。
//
// 只处理带跟踪标记（model.TaskSettlementVersion）的管线 G 任务；不带标记的任务走原来的
// 结算路径，行为不变。资金动作一律调用既有的资金函数（RecalculateTaskQuota /
// RefundTaskQuota / settleStrictTaskTokenQuota），这里只在它们前后推进台账状态：
//
//	建行（pending）→ 写入方案（pending，资金一定没动）→ 认领（applying）
//	  → 执行资金函数 → applied
//
// 执行结果按「第一步资金动作是否报错」分流，见 applyTaskTerminalPlan：
// 确定没动钱的失败回到 pending 退避重试；钱已动而回写未完成的失败直接转 manual_review。

const (
	// taskTerminalMaxAttempts 是资金动作的总尝试次数（含第一次），用尽转 manual_review。
	taskTerminalMaxAttempts = 5
	// taskTerminalApplyingGraceSeconds：applying 超过它仍未结束即判为卡住。
	taskTerminalApplyingGraceSeconds = 120
	// taskTerminalSettleGraceSeconds：刚建的行留给轮询协程完成结算，扫描不抢。
	taskTerminalSettleGraceSeconds   = 30
	taskTerminalSweepIntervalSeconds = 60
	// taskTerminalReviewDigestSeconds：有待处理项时至少隔这么久再提醒一次。
	taskTerminalReviewDigestSeconds = 900
	// taskTerminalBulkFailRefundReason 是批量失败退款日志里的原因（该路径的任务没有 fail reason）。
	taskTerminalBulkFailRefundReason = "Task failed before its result could be polled"
)

// taskTerminalSweepLimit 是一轮扫描处理的行数上限，stale 与 due 共用。它是变量只为让测试
// 把它改小来验证共享配额，运行期不改它。
var taskTerminalSweepLimit = 200

// 结算方案的依据，回执的 settlement.reason 原样带出。
const (
	taskTerminalReasonUsageExpression = "usage_expression"
	taskTerminalReasonExpressionError = "expression_error"
	taskTerminalReasonAdaptorAdjust   = "adaptor_adjust"
	taskTerminalReasonTokenRecalc     = "token_recalc"
	taskTerminalReasonPerCall         = "per_call"
	taskTerminalReasonNoAdjustment    = "no_adjustment"
	taskTerminalReasonTaskFailed      = "task_failed"
	taskTerminalReasonReconciled      = "reconciled_by_scan"
)

// taskTerminalOutcome classifies one money attempt.
type taskTerminalOutcome int

const (
	taskTerminalApplied taskTerminalOutcome = iota
	// taskTerminalRetryable：第一步资金动作就报错，资金没动，方案可以重放。
	taskTerminalRetryable
	// taskTerminalNeedsReview：资金已动而回写未完成，或结果无法核实；这一行确实进了 manual_review。
	taskTerminalNeedsReview
	// taskTerminalSkipped：这次调用没有认领到行（或行已被别的路径推进），资金由对方处理。
	taskTerminalSkipped
	// taskTerminalError：读库或写台账本身出错，行留在原状态等下一轮；不是「已转人工」。
	taskTerminalError
)

// TaskSettlementSweepSummary counts what one sweep pass did.
type TaskSettlementSweepSummary struct {
	Due           int `json:"due"`
	Applied       int `json:"applied"`
	Deferred      int `json:"deferred"`
	Reconciled    int `json:"reconciled"`
	SentToReview  int `json:"sent_to_review"`
	StaleApplying int `json:"stale_applying"`
	NotTerminal   int `json:"not_terminal"`
	// Skipped counts rows that left the pending state while this pass held them:
	// another worker claimed them.
	Skipped int `json:"skipped"`
	Failed  int `json:"failed"`
}

// ---------------------------------------------------------------------------
// 终态结算入口（轮询协程 / 超时扫描 / 批量失败）
// ---------------------------------------------------------------------------

// prepareTrackedTerminalCAS makes sure a tracked task has its terminal ledger
// row before the task moves to a terminal status. A false return means the row
// could not be written: the caller must leave the task non-terminal so the next
// poll retries, instead of leaving a terminal task the sweep cannot find.
// Tasks without the tracking marker need nothing.
func prepareTrackedTerminalCAS(ctx context.Context, task *model.Task) bool {
	if !task.TracksSettlement() {
		return true
	}
	if _, err := model.EnsureTaskTerminalLedger(task.ID, task.Quota); err != nil {
		logger.LogError(ctx, common.LogText("task %s terminal settlement ledger row failed, retry next poll: %s", task.TaskID, err.Error()))
		return false
	}
	return true
}

// SettleTrackedTerminalTask settles a tracked task right after its terminal
// status CAS succeeded. taskResult is the upstream result of this poll.
func SettleTrackedTerminalTask(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) {
	plan := decideTrackedTerminalPlan(ctx, adaptor, task, taskResult)
	settleTrackedTerminalWithPlan(ctx, task, plan, model.TaskTerminalAppliedByPoll)
}

// SettleTrackedTerminalFailure settles a tracked task that failed without an
// upstream result to evaluate (timeout sweep, bulk failure): the plan is a full
// refund of the reserved quota.
func SettleTrackedTerminalFailure(ctx context.Context, task *model.Task, reason string) {
	settleTrackedTerminalWithPlan(ctx, task, trackedTerminalRefundPlan(task, reason), model.TaskTerminalAppliedByPoll)
}

// settleTrackedTerminalWithPlan records the plan and executes it once. A plan
// already stored on the row is kept: a settlement decision is never rewritten.
func settleTrackedTerminalWithPlan(ctx context.Context, task *model.Task, plan *model.TaskTerminalPlan, appliedBy string) {
	ledger, err := model.EnsureTaskTerminalLedger(task.ID, task.Quota)
	if err != nil {
		logger.LogError(ctx, common.LogText("task %s terminal settlement ledger row failed: %s", task.TaskID, err.Error()))
		return
	}
	if ledger.State != model.BillingStatePending {
		logger.LogInfo(ctx, common.LogText("task %s terminal settlement ledger is %s, leave it alone", task.TaskID, ledger.State))
		return
	}
	stored, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
	if err != nil {
		logger.LogError(ctx, common.LogText("task %s terminal settlement ledger %d cannot be decoded: %s", task.TaskID, ledger.ID, err.Error()))
		return
	}
	if stored.HasPlan() {
		plan = stored
	}
	written, err := model.WriteTaskTerminalPlan(ledger.ID, plan)
	if err != nil || !written {
		logger.LogError(ctx, common.LogText("task %s terminal settlement plan was not recorded (ledger %d): %v", task.TaskID, ledger.ID, err))
		return
	}
	executeTaskTerminalPlan(ctx, ledger, plan, task, appliedBy)
}

// executeTaskTerminalPlan claims the row and runs the money step. The claim is
// a compare-and-set on state=pending, so of two pollers or two master nodes
// acting on the same row only the one whose update matches executes. Every
// later transition of that attempt (finish, defer, review) is pinned to the
// attempt number the claim produced.
func executeTaskTerminalPlan(ctx context.Context, ledger *model.TaskBillingLedger, plan *model.TaskTerminalPlan, task *model.Task, appliedBy string) taskTerminalOutcome {
	if task.Quota != plan.PreQuota {
		// 方案是按写入时的预扣额算的。任务行上的额度已经不同，说明有别的路径动过这笔钱：
		// 不凭方案动钱，转人工核对。
		if sendTaskTerminalPendingToReview(ctx, ledger, plan, task, model.TaskTerminalReasonPlanQuotaMismatch,
			fmt.Sprintf("task quota is %d, the plan was decided for %d", task.Quota, plan.PreQuota)) {
			return taskTerminalNeedsReview
		}
		return taskTerminalError
	}
	now := common.GetTimestamp()
	claimed, err := model.ClaimTaskTerminalLedger(ledger.ID, now)
	if err != nil {
		logger.LogError(ctx, common.LogText("task %s terminal settlement ledger %d claim failed: %s", task.TaskID, ledger.ID, err.Error()))
		return taskTerminalError
	}
	if !claimed {
		logger.LogInfo(ctx, common.LogText("task %s terminal settlement ledger %d was claimed elsewhere, skip", task.TaskID, ledger.ID))
		return taskTerminalSkipped
	}
	// 栅栏令牌以库里的 attempt_count 为准，不用调用方手里那一份：列出到认领之间，别的执行者
	// 可能已经认领并延后过这一行，那份副本的计数已经旧了。读不到就不动钱——行停在 applying，
	// 由超期扫描转人工，好过凭推算的 attempt 在动钱之后结束不了这一行。
	claimedRow, err := model.GetTaskTerminalLedgerByID(ledger.ID)
	if err != nil || claimedRow == nil || claimedRow.State != model.BillingStateApplying {
		logger.LogError(ctx, common.LogText("task %s terminal settlement ledger %d cannot be read back after the claim: %v", task.TaskID, ledger.ID, err))
		return taskTerminalSkipped
	}
	attempt := claimedRow.AttemptCount
	localAttempt := attempt - plan.RetryBase
	if taskTerminalPlanMovesFunds(task, plan) {
		// 资金调用之前先把「本轮已开始」写进台账（带认领轮次条件）。此后只要这份标记没有被
		// 本轮的收尾改写，行上就是 moving：钱动了而随后的写入都没落库时，funds_untouched
		// 会被拒绝，不会重放方案。这次写入失败就不动钱：行留在 applying，由超期扫描转人工。
		marked, err := model.MarkTaskTerminalFundingStarted(ledger.ID, plan, attempt, common.GetTimestamp())
		if err != nil || !marked {
			logger.LogError(ctx, common.LogText("task %s terminal settlement ledger %d could not mark the funding step as started (attempt %d), skip the money step: %v",
				task.TaskID, ledger.ID, attempt, err))
			return taskTerminalError
		}
	}
	res := applyTaskTerminalPlan(ctx, task, plan)
	switch res.outcome {
	case taskTerminalApplied:
		plan.AppliedBy = appliedBy
		plan.NetQuota = res.netQuota
		plan.FundingStep, plan.FundingAttempt = "", 0
		if err := model.FinishTaskTerminalLedger(ledger.ID, plan, attempt, common.GetTimestamp()); err != nil {
			// The row stays applying on the attempt that claimed it; the stale-applying pass turns it into a review.
			logger.LogError(ctx, common.LogText("task %s terminal settlement ledger %d finish failed: %s", task.TaskID, ledger.ID, err.Error()))
			if res.fundsMoved && errors.Is(err, model.ErrTaskTerminalLedgerNotOnAttempt) {
				// 钱已经动了，而这一轮在资金调用进行期间被超期扫描或人工交回赶下了台。行不在我们
				// 手里，记不下这次动账；固定 key 告警让值班的人按流水对这笔钱。
				logger.LogError(ctx, common.LogText("task %s terminal settlement needs manual review (ledger %d): funding landed after the row moved on", task.TaskID, ledger.ID))
				common.SysError(fmt.Sprintf("task_settlement_late_funding: ledger_id=%d task_db_id=%d task_id=%s user_id=%d attempt=%d kind=%s pre_quota=%d final_quota=%d",
					ledger.ID, ledger.TaskDBID, task.TaskID, task.UserId, attempt, plan.Kind, plan.PreQuota, plan.FinalQuota))
			}
			return taskTerminalError
		}
		logger.LogInfo(ctx, common.LogText("task %s terminal settlement applied (ledger %d, kind=%s, net=%s, by=%s)",
			task.TaskID, ledger.ID, plan.Kind, logger.LogQuota(res.netQuota), appliedBy))
		return taskTerminalApplied
	case taskTerminalRetryable:
		// 第一步资金动作报错，本轮确定没动钱：退避的同时把标记改回 not_moved（绑定本轮），
		// 下一轮认领之前行上不会带着 moving。
		plan.FundingStep, plan.FundingAttempt = model.TaskTerminalFundingStepNotMoved, attempt
		if localAttempt >= taskTerminalMaxAttempts {
			if sendTaskTerminalApplyingToReview(ctx, ledger, plan, task, model.TaskTerminalReasonRetriesExhausted, res.detail, attempt, attempt) {
				return taskTerminalNeedsReview
			}
			return taskTerminalError
		}
		next := common.GetTimestamp() + taskTerminalRetryBackoff(localAttempt)
		deferred, err := model.DeferTaskTerminalLedger(ledger.ID, plan, res.detail, next, attempt, common.GetTimestamp())
		if err != nil {
			logger.LogError(ctx, common.LogText("task %s terminal settlement ledger %d deferral failed: %s", task.TaskID, ledger.ID, err.Error()))
			return taskTerminalError
		}
		if !deferred {
			// 这一行在资金步骤之前已被别的路径推进（例如超期扫描把它转进了人工核对）：
			// 不再排重试，避免日志与真实状态不符。
			logger.LogWarn(ctx, common.LogText("task %s terminal settlement attempt %d finished after the row moved on (ledger %d): %s",
				task.TaskID, attempt, ledger.ID, res.detail))
			return taskTerminalSkipped
		}
		logger.LogWarn(ctx, common.LogText("task %s terminal settlement attempt %d/%d did not move funds, retry at %d (ledger %d): %s",
			task.TaskID, localAttempt, taskTerminalMaxAttempts, next, ledger.ID, res.detail))
		return taskTerminalRetryable
	default:
		if res.fundsMoved {
			plan.FundingStep, plan.FundingAttempt = model.TaskTerminalFundingStepMoved, attempt
		} else {
			plan.FundingStep, plan.FundingAttempt = model.TaskTerminalFundingStepNotMoved, attempt
		}
		if sendTaskTerminalApplyingToReview(ctx, ledger, plan, task, res.reason, res.detail, attempt, attempt) {
			return taskTerminalNeedsReview
		}
		if res.fundsMoved {
			// 资金已动，而这一轮在收尾前被超期扫描或人工交回赶下了台，pinned 转人工也匹配不到：
			// 与 applied 分支同样用固定 key 告警，值班的人按流水对这笔钱。
			common.SysError(fmt.Sprintf("task_settlement_late_funding: ledger_id=%d task_db_id=%d task_id=%s user_id=%d attempt=%d kind=%s pre_quota=%d final_quota=%d",
				ledger.ID, ledger.TaskDBID, task.TaskID, task.UserId, attempt, plan.Kind, plan.PreQuota, plan.FinalQuota))
		}
		return taskTerminalError
	}
}

// taskTerminalRetryBackoff spaces out the retries of a money step that failed
// before moving funds.
func taskTerminalRetryBackoff(attempt int) int64 {
	backoff := int64(30) << (attempt - 1)
	return min(backoff, 600)
}

// sendTaskTerminalPendingToReview moves a pending row to manual_review. It
// reports whether the row is in review now.
func sendTaskTerminalPendingToReview(ctx context.Context, ledger *model.TaskBillingLedger, plan *model.TaskTerminalPlan, task *model.Task, reason, detail string) bool {
	return sendTaskTerminalToReview(ctx, ledger, plan, task, reason, detail, func() (bool, error) {
		return model.SendTaskTerminalLedgerToReviewAt(ledger.ID, reason, []string{model.BillingStatePending}, ledger.AttemptCount, plan, common.GetTimestamp())
	}, ledger.AttemptCount)
}

// sendTaskTerminalApplyingToReview moves the row this worker claimed (attempt)
// to manual_review. If the row moved on in the meantime the transition matches
// nothing and false is returned; the caller reports an error, not a review.
func sendTaskTerminalApplyingToReview(ctx context.Context, ledger *model.TaskBillingLedger, plan *model.TaskTerminalPlan, task *model.Task, reason, detail string, attempt, attempts int) bool {
	return sendTaskTerminalToReview(ctx, ledger, plan, task, reason, detail, func() (bool, error) {
		return model.SendTaskTerminalLedgerApplyingToReview(ledger.ID, reason, attempt, plan, common.GetTimestamp())
	}, attempts)
}

func sendTaskTerminalToReview(ctx context.Context, ledger *model.TaskBillingLedger, plan *model.TaskTerminalPlan, task *model.Task, reason, detail string, send func() (bool, error), attempts int) bool {
	message := reason
	if detail != "" {
		message = reason + ": " + detail
	}
	sent, err := send()
	if err != nil || !sent {
		logger.LogError(ctx, common.LogText("task %s terminal settlement ledger %d could not be sent to manual review: %v", task.TaskID, ledger.ID, err))
		return false
	}
	logger.LogError(ctx, common.LogText("task %s terminal settlement needs manual review (ledger %d): %s", task.TaskID, ledger.ID, message))
	alertTaskTerminalReview(ledger, task, reason, attempts, taskTerminalAlertQuota(ledger, plan))
	return true
}

// taskTerminalAlertQuota is the reserved amount the alert reports: the plan's
// pre-quota when one was decided, otherwise what the ledger row recorded.
func taskTerminalAlertQuota(ledger *model.TaskBillingLedger, plan *model.TaskTerminalPlan) int {
	if plan != nil && plan.PreQuota > 0 {
		return plan.PreQuota
	}
	return ledger.QuotaAmount
}

// alertTaskTerminalReview raises the review alert. The line starts with a fixed
// key so log based alerting and the runbook can find it; the amounts are
// new-api internal quota units. attempts is the attempt the alert is about
// (after a claim that is the attempt that just failed).
func alertTaskTerminalReview(ledger *model.TaskBillingLedger, task *model.Task, reason string, attempts, quota int) {
	taskID, userID := "", 0
	if task != nil {
		taskID, userID = task.TaskID, task.UserId
	}
	common.SysError(fmt.Sprintf("task_settlement_manual_review: ledger_id=%d task_db_id=%d task_id=%s user_id=%d quota=%d reason=%s attempts=%d",
		ledger.ID, ledger.TaskDBID, taskID, userID, quota, reason, attempts))
}

// ---------------------------------------------------------------------------
// 执行方案：哪些失败点可重试、哪些不可重试（NA-3）
// ---------------------------------------------------------------------------

// taskTerminalApplyResult is what one money attempt tells its caller.
type taskTerminalApplyResult struct {
	outcome  taskTerminalOutcome
	netQuota int
	reason   string
	detail   string
	// fundsMoved is true when the funding step succeeded: money left or entered
	// the wallet or subscription, so the plan must never be replayed.
	fundsMoved bool
}

// taskTerminalExpectedQuota is the persisted task quota a successful money
// step must leave behind: the plan's target, clamped to the reserve for a
// strict sub-key.
func taskTerminalExpectedQuota(task *model.Task, plan *model.TaskTerminalPlan) int {
	expected := plan.FinalQuota
	if task.PrivateData.StrictQuotaCap && expected > plan.PreQuota {
		expected = plan.PreQuota
	}
	return expected
}

// taskTerminalPlanMovesFunds reports whether the plan's money step changes the
// wallet or the subscription. Plans that only release the strict sub-key hold
// (per-call success, zero difference, nothing to refund) do not: replaying
// them is harmless, so they need no funding marker.
func taskTerminalPlanMovesFunds(task *model.Task, plan *model.TaskTerminalPlan) bool {
	if plan.Kind != model.TaskTerminalKindRecalc && plan.Kind != model.TaskTerminalKindRefund {
		return false
	}
	return taskTerminalExpectedQuota(task, plan) != plan.PreQuota
}

// applyTaskTerminalPlan runs the money step of a plan through the existing
// money functions and classifies the outcome.
//
//	none   不移动钱包或订阅，只释放受限子 Key 的在途预占。hold 的释放是单个事务里的
//	       CAS，幂等；失败或读不回来都可以重试。
//	recalc RecalculateTaskQuota：返回后 task.Quota 仍不等于目标值，说明第一步
//	       「资金调整」就报错返回了，资金没动，可重试。有效资金差额为 0（含受限 Key
//	       夹到预扣）时钱包没动，只释放 hold，失败可重试。资金调整成功后若
//	       tasks.quota 回写失败或 hold 仍未释放，钱已动，转人工。
//	refund RefundTaskQuota：返回 false 说明资金退款这一步报错，可重试；返回 true
//	       后若 tasks.quota 没有清零或 hold 仍未释放，钱已动，转人工。没有预扣可退
//	       （预扣额 0）时同 none，只需确认 hold 不在途。
//
// 日志写入失败（C45）与令牌额度增量调整失败（非受限 Key，既有行为只记日志）
// 不改变资金结果，不参与分流。
func applyTaskTerminalPlan(ctx context.Context, task *model.Task, plan *model.TaskTerminalPlan) taskTerminalApplyResult {
	switch plan.Kind {
	case model.TaskTerminalKindNone:
		return applyTaskTerminalHoldOnlyRelease(task)
	case model.TaskTerminalKindRecalc:
		applyTaskTerminalRecalcFacts(task, plan)
		expected := taskTerminalExpectedQuota(task, plan)
		delta := expected - plan.PreQuota
		RecalculateTaskQuota(ctx, task, plan.FinalQuota, taskTerminalRecalcReason(plan), plan.Clamp)
		if task.Quota != expected {
			return taskTerminalApplyResult{outcome: taskTerminalRetryable, detail: "funding adjustment did not complete"}
		}
		if delta == 0 {
			// 有效资金差额为 0：RecalculateTaskQuota 没有动钱包或订阅，只释放了受限子 Key 的
			// hold。此刻的失败都落在幂等的 hold 释放或读回上，可以重试。
			return applyTaskTerminalZeroDeltaResult(task, expected)
		}
		return taskTerminalVerifyWriteback(task, expected)
	case model.TaskTerminalKindRefund:
		if plan.PreQuota <= 0 {
			// 没有预扣可退：RefundTaskQuota 是 no-op，只需确认回写与 hold。
			return applyTaskTerminalZeroDeltaResult(task, 0)
		}
		if !RefundTaskQuota(ctx, task, plan.RefundReason) {
			return taskTerminalApplyResult{outcome: taskTerminalRetryable, detail: "funding refund did not complete"}
		}
		return taskTerminalVerifyWriteback(task, 0)
	}
	return taskTerminalApplyResult{outcome: taskTerminalNeedsReview, reason: model.TaskTerminalReasonWritebackIncomplete, detail: "unknown settlement plan kind " + plan.Kind}
}

// applyTaskTerminalHoldOnlyRelease releases the strict sub-key hold of a task
// whose settlement moves no money. The release is one CAS inside a
// transaction: failing, or failing to read the hold back, leaves the plan
// safe to retry.
func applyTaskTerminalHoldOnlyRelease(task *model.Task) taskTerminalApplyResult {
	if task.Status == model.TaskStatusSuccess {
		settleStrictTaskTokenQuota(task, task.Quota)
	}
	active, err := strictTaskHoldStillActive(task)
	if err != nil {
		return taskTerminalApplyResult{outcome: taskTerminalRetryable, detail: "read strict token quota hold: " + err.Error()}
	}
	if active {
		return taskTerminalApplyResult{outcome: taskTerminalRetryable, detail: "strict token quota hold is still active after the release"}
	}
	return taskTerminalApplyResult{outcome: taskTerminalApplied, netQuota: task.Quota}
}

// applyTaskTerminalZeroDeltaResult verifies the outcome of a plan that moves no
// money (delta zero, or nothing to refund). The task quota must already read
// back as expected; the hold is all that a retry would have to finish.
func applyTaskTerminalZeroDeltaResult(task *model.Task, expectedQuota int) taskTerminalApplyResult {
	persisted, err := model.GetTaskQuotaForSettlement(task.ID)
	if err != nil {
		return taskTerminalApplyResult{outcome: taskTerminalNeedsReview, reason: model.TaskTerminalReasonWritebackIncomplete, detail: "read back task quota: " + err.Error()}
	}
	if persisted != expectedQuota {
		return taskTerminalApplyResult{outcome: taskTerminalNeedsReview, reason: model.TaskTerminalReasonWritebackIncomplete,
			detail: fmt.Sprintf("task quota is %d, expected %d", persisted, expectedQuota)}
	}
	active, err := strictTaskHoldStillActive(task)
	if err != nil {
		return taskTerminalApplyResult{outcome: taskTerminalRetryable, detail: "read strict token quota hold: " + err.Error()}
	}
	if active {
		return taskTerminalApplyResult{outcome: taskTerminalRetryable, detail: "strict token quota hold is still active after the release"}
	}
	return taskTerminalApplyResult{outcome: taskTerminalApplied, netQuota: expectedQuota}
}

func taskTerminalRecalcReason(plan *model.TaskTerminalPlan) *common.Message {
	if plan.ReasonMessage != nil {
		return plan.ReasonMessage
	}
	return common.NewMessage(plan.Reason)
}

// taskTerminalVerifyWriteback runs after a money function moved funds (its
// funding step returned successfully). It checks what the function only logs on
// failure: the persisted task quota and the strict sub-key hold. Both failures
// are reported as fundsMoved, so the row can only be closed as funds_handled.
func taskTerminalVerifyWriteback(task *model.Task, expectedQuota int) taskTerminalApplyResult {
	persisted, err := model.GetTaskQuotaForSettlement(task.ID)
	if err != nil {
		return taskTerminalApplyResult{outcome: taskTerminalNeedsReview, reason: model.TaskTerminalReasonWritebackIncomplete,
			detail: "read back task quota: " + err.Error(), fundsMoved: true}
	}
	if persisted != expectedQuota {
		return taskTerminalApplyResult{outcome: taskTerminalNeedsReview, reason: model.TaskTerminalReasonWritebackIncomplete,
			detail: fmt.Sprintf("task quota write-back incomplete: persisted %d, expected %d", persisted, expectedQuota), fundsMoved: true}
	}
	if task.PrivateData.StrictQuotaCap {
		active, err := strictTaskHoldStillActive(task)
		if err != nil {
			return taskTerminalApplyResult{outcome: taskTerminalNeedsReview, reason: model.TaskTerminalReasonHoldReleaseIncomplete,
				detail: "read strict token quota hold: " + err.Error(), fundsMoved: true}
		}
		if active {
			return taskTerminalApplyResult{outcome: taskTerminalNeedsReview, reason: model.TaskTerminalReasonHoldReleaseIncomplete,
				detail: "strict token quota hold is still active after the funding step", fundsMoved: true}
		}
	}
	return taskTerminalApplyResult{outcome: taskTerminalApplied, netQuota: expectedQuota, fundsMoved: true}
}

// strictTaskHoldStillActive reports whether the task's strict sub-key hold is
// still in flight. A hold that was never created, or was already released by
// settlement, refund or the orphan reclaim, is not active.
func strictTaskHoldStillActive(task *model.Task) (bool, error) {
	if !task.PrivateData.StrictQuotaCap {
		return false, nil
	}
	hold, err := model.FindTokenQuotaHold(strictTaskHoldID(task))
	if err != nil || hold == nil {
		return false, err
	}
	return hold.Status == model.TokenQuotaHoldStatusActive, nil
}

// applyTaskTerminalRecalcFacts restores the completion usage facts the poller
// merged into the billing snapshot, so a plan executed by the sweep writes the
// same log as one executed by the poller.
func applyTaskTerminalRecalcFacts(task *model.Task, plan *model.TaskTerminalPlan) {
	bc := task.PrivateData.BillingContext
	if bc == nil || bc.TieredSnapshot == nil || plan.TieredUsageFacts == nil {
		return
	}
	bc.TieredSnapshot.UsageFacts = plan.TieredUsageFacts
	bc.TieredSnapshot.EstimatedTier = plan.MatchedTier
}

// ---------------------------------------------------------------------------
// 算出方案：与 settleTaskBillingOnComplete 同一套分支，只决策不动钱
// ---------------------------------------------------------------------------

func newTrackedTerminalPlan(task *model.Task) *model.TaskTerminalPlan {
	return &model.TaskTerminalPlan{
		Schema:     "wis.task_terminal_settlement/1",
		Phase:      model.TaskTerminalPhaseTerminal,
		PreQuota:   task.Quota,
		FinalQuota: task.Quota,
	}
}

func trackedTerminalRefundPlan(task *model.Task, reason string) *model.TaskTerminalPlan {
	plan := newTrackedTerminalPlan(task)
	plan.Kind = model.TaskTerminalKindRefund
	plan.Reason = taskTerminalReasonTaskFailed
	plan.RefundReason = reason
	plan.FinalQuota = 0
	return plan
}

func trackedTerminalRecalcPlan(task *model.Task, actualQuota int, reason string, message *common.Message, clamp *common.QuotaClamp, usageFacts map[string]any, matchedTier string) *model.TaskTerminalPlan {
	plan := newTrackedTerminalPlan(task)
	plan.Kind = model.TaskTerminalKindRecalc
	plan.Reason = reason
	plan.FinalQuota = actualQuota
	plan.ReasonMessage = message
	plan.Clamp = clamp
	plan.TieredUsageFacts = usageFacts
	plan.MatchedTier = matchedTier
	if task.PrivateData.StrictQuotaCap && actualQuota > task.Quota {
		plan.Clamped = true
	}
	return plan
}

// decideTrackedTerminalPlan decides how a task that just reached a terminal
// status is settled. It follows the branches of settleTaskBillingOnComplete in
// the same order and with the same conditions; the money step is left to the
// plan's execution. TestTrackedTerminalSettlement_MatchesUntrackedOutcome pins
// the two against each other.
func decideTrackedTerminalPlan(ctx context.Context, adaptor TaskPollingAdaptor, task *model.Task, taskResult *relaycommon.TaskInfo) *model.TaskTerminalPlan {
	bc := task.PrivateData.BillingContext
	if bc != nil && bc.TieredSnapshot != nil {
		// 用量表达式结算只适用于成功任务；失败任务全额退款。
		if task.Status == model.TaskStatusFailure {
			return trackedTerminalRefundPlan(task, task.FailReason)
		}
		result, usageFacts, err := EvaluateTaskCompletionUsage(bc.TieredSnapshot, taskResult.UsageFacts)
		if err != nil {
			// 表达式求值失败保留预扣额度，按现行口径视为已结清。
			logger.LogWarn(ctx, common.LogText("task %s expression settlement failed, keeping the pre-consumed quota: %v", task.TaskID, err))
			plan := newTrackedTerminalPlan(task)
			plan.Kind, plan.Reason = model.TaskTerminalKindNone, taskTerminalReasonExpressionError
			return plan
		}
		if result.Clamp != nil {
			logger.LogWarn(ctx, common.LogText("task %s expression settlement quota was clamped: %+v", task.TaskID, result.Clamp))
		}
		bc.TieredSnapshot.UsageFacts = usageFacts
		bc.TieredSnapshot.EstimatedTier = result.MatchedTier
		return trackedTerminalRecalcPlan(task, result.ActualQuotaAfterGroup, taskTerminalReasonUsageExpression,
			common.NewMessage("Settled by the task usage expression"), result.Clamp, usageFacts, result.MatchedTier)
	}
	if bc != nil && bc.PerCallBilling {
		// 按次计费的成功任务保持预扣；失败任务全额退款。
		logger.LogInfo(ctx, common.LogText("task %s is billed per request, skipping difference settlement", task.TaskID))
		if task.Status == model.TaskStatusFailure {
			return trackedTerminalRefundPlan(task, task.FailReason)
		}
		plan := newTrackedTerminalPlan(task)
		plan.Kind, plan.Reason = model.TaskTerminalKindNone, taskTerminalReasonPerCall
		return plan
	}
	if actualQuota := adaptor.AdjustBillingOnComplete(task, taskResult); actualQuota > 0 {
		return trackedTerminalRecalcPlan(task, actualQuota, taskTerminalReasonAdaptorAdjust,
			common.NewMessage("Adjusted by the channel adaptor"), nil, nil, "")
	}
	tokens := taskResult.TotalTokens
	if tokens == 0 && taskResult.CompletionTokens > 0 {
		tokens = taskResult.CompletionTokens
	}
	if tokens > 0 {
		if actualQuota, clamp, reason, ok := computeTaskTokenRecalcQuota(task, tokens); ok && actualQuota >= 0 {
			return trackedTerminalRecalcPlan(task, actualQuota, taskTerminalReasonTokenRecalc, reason, clamp, nil, "")
		}
	}
	if task.Status == model.TaskStatusFailure {
		return trackedTerminalRefundPlan(task, task.FailReason)
	}
	plan := newTrackedTerminalPlan(task)
	plan.Kind, plan.Reason = model.TaskTerminalKindNone, taskTerminalReasonNoAdjustment
	return plan
}

// computeTaskTokenRecalcQuota is the quota computation of
// RecalculateTaskQuotaByTokens without the money step.
func computeTaskTokenRecalcQuota(task *model.Task, totalTokens int) (int, *common.QuotaClamp, *common.Message, bool) {
	modelName := taskModelName(task)
	modelRatio, hasRatioSetting, _ := ratio_setting.GetModelRatio(modelName)
	// 只有配置了倍率（非固定价格）时才按 token 重新计费。
	if !hasRatioSetting || modelRatio <= 0 {
		return 0, nil, nil, false
	}
	group := task.Group
	if group == "" {
		user, err := model.GetUserById(task.UserId, false)
		if err == nil {
			group = user.Group
		}
	}
	if group == "" {
		return 0, nil, nil, false
	}
	groupRatio := ratio_setting.GetGroupRatio(group)
	userGroupRatio, hasUserGroupRatio := ratio_setting.GetGroupGroupRatio(group, group)
	finalGroupRatio := groupRatio
	if hasUserGroupRatio {
		finalGroupRatio = userGroupRatio
	}
	otherMultiplier := 1.0
	if priceData := taskBillingContextPriceData(task.PrivateData.BillingContext); priceData != nil {
		otherMultiplier = priceData.OtherRatioMultiplier()
	}
	actualQuota, clamp := common.QuotaFromFloatChecked(float64(totalTokens) * modelRatio * finalGroupRatio * otherMultiplier)
	reason := common.NewMessage(fmt.Sprintf("token重算：tokens=%d, modelRatio=%.2f, groupRatio=%.2f, otherMultiplier=%.4f", totalTokens, modelRatio, finalGroupRatio, otherMultiplier))
	return actualQuota, clamp, reason, true
}

// CompleteSubmitStageSettlement closes the terminal ledger row of a task that
// was stored already terminal. Such a task is settled inside its submit request
// by the request's BillingSession; the row only records how that ended. A
// failed settlement cannot be replayed after the request is gone (the task row
// already holds the final quota), so it goes to manual review at once.
func CompleteSubmitStageSettlement(task *model.Task, preQuota int, settleErr error) {
	if !task.TracksSettlement() || task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
		return
	}
	ledger, err := model.GetTaskTerminalLedger(task.ID)
	if err != nil || ledger == nil {
		common.SysError(common.LogText("task %s terminal settlement ledger row is missing after submit: %v", task.TaskID, err))
		return
	}
	plan := &model.TaskTerminalPlan{
		Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseSubmit,
		PreQuota: max(preQuota, 0), FinalQuota: task.Quota,
	}
	if task.Status == model.TaskStatusFailure {
		plan.Kind, plan.Reason, plan.FinalQuota = model.TaskTerminalKindRefund, taskTerminalReasonTaskFailed, 0
	} else {
		plan.Kind, plan.Reason = model.TaskTerminalKindRecalc, "settled_at_submit"
	}
	now := common.GetTimestamp()
	if settleErr != nil {
		sent, err := model.SendTaskTerminalLedgerToReview(ledger.ID, model.TaskTerminalReasonSubmitSettlementFailed, []string{model.BillingStatePending}, plan, now)
		if err != nil || !sent {
			common.SysError(common.LogText("task %s terminal settlement ledger %d review transition failed: %v", task.TaskID, ledger.ID, err))
			return
		}
		logger.LogError(context.Background(), common.LogText("task %s terminal settlement needs manual review (ledger %d): submit settlement failed: %s", task.TaskID, ledger.ID, settleErr.Error()))
		alertTaskTerminalReview(ledger, task, model.TaskTerminalReasonSubmitSettlementFailed, ledger.AttemptCount, taskTerminalAlertQuota(ledger, plan))
		return
	}
	plan.AppliedBy = model.TaskTerminalAppliedBySubmit
	plan.NetQuota = task.Quota
	if ok, err := model.MarkTaskTerminalLedgerApplied(ledger.ID, plan, []string{model.BillingStatePending}, now); err != nil || !ok {
		// 行停在 pending：兜底扫描超过宽限期后转人工，不会把它当成已结清。
		common.SysError(common.LogText("task %s terminal settlement ledger %d could not be closed after submit: %v", task.TaskID, ledger.ID, err))
	}
}

// ---------------------------------------------------------------------------
// 批量失败（C24）：任务 ID 为空、渠道信息读取失败
// ---------------------------------------------------------------------------

// failTasksByBulkUpdate fails tasks with one bulk update that only touches
// tasks which are not terminal yet: a task a poller moved to SUCCESS
// concurrently is never overwritten with FAILURE. A tracked task gets its
// terminal ledger row before the update and is then settled through the same
// ledger path as any terminal task, so its reserved quota is refunded exactly
// once; a task whose row cannot be written is left untouched for the next poll.
// After the update the row is re-read, so a task that reached a terminal state
// through another path is neither failed again nor settled as a failure. It
// returns the tasks the update failed.
func failTasksByBulkUpdate(ctx context.Context, tasks []*model.Task, params map[string]any) ([]*model.Task, error) {
	failedIDs := make([]int64, 0, len(tasks))
	failed := make([]*model.Task, 0, len(tasks))
	settle := make([]*model.Task, 0, len(tasks))
	for _, task := range tasks {
		if task == nil {
			continue
		}
		if task.TracksSettlement() {
			ledger, err := model.EnsureTaskTerminalLedger(task.ID, task.Quota)
			if err != nil {
				logger.LogError(ctx, common.LogText("task %s terminal settlement ledger row failed, retry next poll: %s", task.TaskID, err.Error()))
				continue
			}
			if ledger.State == model.BillingStatePending {
				settle = append(settle, task)
			}
		}
		failedIDs = append(failedIDs, task.ID)
		failed = append(failed, task)
	}
	// 更新之前先记下各任务的状态：调用前就已是 FAILURE 的任务不是这次更新失败的，
	// 不再当作这次失败上报（reportFailedTasks 会重复通知）。
	statuses, statusErr := model.TaskStatusesByID(failedIDs)
	if statusErr != nil {
		logger.LogError(ctx, common.LogText("bulk failure: read task statuses failed: %s", statusErr.Error()))
	}
	updated, err := model.TaskBulkFailIfNotTerminal(failedIDs, params)
	if err != nil {
		return nil, err
	}
	currentStatus := func(task *model.Task) (model.TaskStatus, bool) {
		row, err := model.GetTaskForSettlement(task.ID)
		if err != nil {
			logger.LogError(ctx, common.LogText("task %s reload after bulk failure failed: %s", task.TaskID, err.Error()))
			return "", false
		}
		if row == nil {
			return "", false
		}
		return row.Status, true
	}
	failedNow := failed
	if updated != int64(len(failedIDs)) {
		// Some row was terminal already (or turned terminal while we ran).
		failedNow = make([]*model.Task, 0, len(failed))
		for _, task := range failed {
			status, ok := currentStatus(task)
			if !ok || status != model.TaskStatusFailure {
				continue
			}
			if statusErr == nil && statuses[task.ID] == model.TaskStatusFailure {
				continue
			}
			failedNow = append(failedNow, task)
		}
	}
	for _, task := range settle {
		status, ok := currentStatus(task)
		if !ok || status != model.TaskStatusFailure {
			// The task moved to another terminal state (or is gone): its own
			// poller settles it through the ledger; never settle it as a failure.
			continue
		}
		task.Status = model.TaskStatusFailure
		task.Progress = "100%"
		reason := task.FailReason
		if strings.TrimSpace(reason) == "" {
			reason = taskTerminalBulkFailRefundReason
		}
		SettleTrackedTerminalFailure(ctx, task, reason)
	}
	return failedNow, nil
}

// ---------------------------------------------------------------------------
// 兜底扫描
// ---------------------------------------------------------------------------

var taskTerminalSweepGuard atomic.Bool

var taskTerminalReviewDigest struct {
	count int64
	at    int64
}

// StartTaskSettlementSweep starts the terminal settlement sweep on the master
// node: one pass every 60 seconds, guarded against re-entry, at most 200 rows
// per pass.
func StartTaskSettlementSweep() {
	if !common.IsMasterNode {
		return
	}
	gopool.Go(func() {
		common.SysLog(common.LogText("task terminal settlement sweep task started"))
		ticker := time.NewTicker(time.Duration(taskTerminalSweepIntervalSeconds) * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if !taskTerminalSweepGuard.CompareAndSwap(false, true) {
				continue
			}
			summary, err := RunTaskSettlementSweepOnce(context.Background(), common.GetTimestamp())
			if err != nil {
				common.SysError(common.LogText("task terminal settlement sweep failed: %s", err.Error()))
			}
			if summary.Due > 0 || summary.StaleApplying > 0 {
				common.SysLog(common.LogText("task terminal settlement sweep: due=%d applied=%d deferred=%d reconciled=%d sent_to_review=%d stale_applying=%d not_terminal=%d failed=%d",
					summary.Due, summary.Applied, summary.Deferred, summary.Reconciled, summary.SentToReview, summary.StaleApplying, summary.NotTerminal, summary.Failed))
			}
			taskTerminalSweepGuard.Store(false)
		}
	})
}

// RunTaskSettlementSweepOnce performs one sweep pass at the given time. One
// pass handles at most taskTerminalSweepLimit rows in total across the stale
// applying rows and the due pending rows.
func RunTaskSettlementSweepOnce(ctx context.Context, now int64) (TaskSettlementSweepSummary, error) {
	summary := TaskSettlementSweepSummary{}
	stale, err := model.ListStaleApplyingTaskTerminalLedgers(now, taskTerminalApplyingGraceSeconds, taskTerminalSweepLimit)
	if err != nil {
		return summary, err
	}
	for _, ledger := range stale {
		summary.StaleApplying++
		// applying 超过宽限期：资金可能已动，不动钱，只转人工并告警。
		sent, err := model.SendStuckTaskTerminalLedgerToReview(ledger, model.TaskTerminalReasonApplyingStuck, now)
		if err != nil {
			summary.Failed++
			logger.LogError(ctx, common.LogText("task terminal settlement ledger %d stuck review failed: %s", ledger.ID, err.Error()))
			continue
		}
		if !sent {
			// 行在我们处理期间被重新认领（或已离开 applying）：本轮不动它，告警由它自己的收尾路径负责。
			summary.Skipped++
			continue
		}
		summary.SentToReview++
		task, err := model.GetTaskForSettlement(ledger.TaskDBID)
		if err != nil {
			// 告警照发，只是缺任务与用户字段；台账 ID 与任务库内 ID 足以回查。
			logger.LogWarn(ctx, common.LogText("task terminal settlement ledger %d load task for alert failed: %s", ledger.ID, err.Error()))
		}
		alertTaskTerminalReview(ledger, task, model.TaskTerminalReasonApplyingStuck, ledger.AttemptCount, ledger.QuotaAmount)
	}
	if err := alertPendingTaskTerminalReviews(now); err != nil {
		logger.LogWarn(ctx, common.LogText("task terminal settlement review count failed: %s", err.Error()))
	}

	due, err := model.ListDueTaskTerminalLedgers(now, taskTerminalSweepLimit-len(stale))
	if err != nil {
		return summary, err
	}
	for _, ledger := range due {
		if now-ledger.CreatedAt < taskTerminalSettleGraceSeconds {
			// 刚建的行：轮询协程多半正在结算，留给它。
			continue
		}
		summary.Due++
		switch sweepTaskTerminalLedger(ctx, ledger, now) {
		case sweepOutcomeApplied:
			summary.Applied++
		case sweepOutcomeDeferred:
			summary.Deferred++
		case sweepOutcomeReconciled:
			summary.Reconciled++
		case sweepOutcomeNotTerminal:
			summary.NotTerminal++
		case sweepOutcomeSkipped:
			summary.Skipped++
		case sweepOutcomeReview:
			summary.SentToReview++
		default:
			summary.Failed++
		}
	}
	return summary, nil
}

// sweepOutcome is the result of handling one due row.
type sweepOutcome int

const (
	sweepOutcomeError sweepOutcome = iota
	sweepOutcomeApplied
	sweepOutcomeDeferred
	sweepOutcomeReconciled
	sweepOutcomeNotTerminal
	sweepOutcomeReview
	sweepOutcomeSkipped
)

func sweepOutcomeOf(outcome taskTerminalOutcome) sweepOutcome {
	switch outcome {
	case taskTerminalApplied:
		return sweepOutcomeApplied
	case taskTerminalRetryable:
		return sweepOutcomeDeferred
	case taskTerminalSkipped:
		return sweepOutcomeSkipped
	case taskTerminalNeedsReview:
		return sweepOutcomeReview
	default:
		return sweepOutcomeError
	}
}

// sweepTaskTerminalLedger handles one due pending row. It never moves money on
// the strength of the ledger row alone: a row without a plan is settled from
// the evidence table below.
//
//	方案已写入                → 执行方案（资金一定没动过）
//	无方案，提交即终态         → 扫描无法执行；超过宽限期转人工
//	无方案，FAILURE，quota=0   → 只记账（已退或从未预扣）
//	无方案，FAILURE，有退款证据 → 只记账
//	无方案，FAILURE，quota>0   → 带跟踪标记：全额退款；标记已丢（回滚窗口）：转人工
//	无方案，SUCCESS，按次      → 只记账并幂等释放 hold
//	无方案，SUCCESS，可能差额   → 轮询结果已丢，转人工
func sweepTaskTerminalLedger(ctx context.Context, ledger *model.TaskBillingLedger, now int64) sweepOutcome {
	task, err := model.GetTaskForSettlement(ledger.TaskDBID)
	if err != nil {
		logger.LogError(ctx, common.LogText("task terminal settlement ledger %d load task failed: %s", ledger.ID, err.Error()))
		return sweepOutcomeError
	}
	if task == nil {
		return sweepSendToReview(ctx, ledger, nil, model.TaskTerminalReasonTaskMissing)
	}
	if task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
		// 进程死在「建行」与「终态 CAS」之间：任务还没到终态，下一轮轮询会复用这一行。
		return sweepOutcomeNotTerminal
	}
	plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
	if err != nil {
		return sweepSendToReview(ctx, ledger, task, model.TaskTerminalReasonPlanUnreadable)
	}
	if plan.Phase == model.TaskTerminalPhaseSubmit {
		if now-ledger.CreatedAt < taskTerminalApplyingGraceSeconds {
			return sweepOutcomeSkipped
		}
		return sweepSendToReview(ctx, ledger, task, model.TaskTerminalReasonSubmitUnfinished)
	}
	if plan.HasPlan() && !task.TracksSettlement() && !operatorConfirmedFundsUntouched(plan) {
		// 方案已写入而任务上的跟踪标记没了：旧版本整行写回会抹掉标记，它可能已经把这个任务结算过
		// （只是 tasks.quota 的回写没落库，看起来仍等于预扣额）。不执行这份方案，转人工按流水核对。
		// 操作者核对流水后确认「没动过」的结论（funds_untouched 写在方案里）是再次执行的依据。
		return sweepSendToReview(ctx, ledger, task, model.TaskTerminalReasonRollbackUnverified)
	}
	if !plan.HasPlan() {
		derived, review, reconcileOnly := deriveTaskTerminalPlanFromEvidence(task, ledger.QuotaAmount)
		if review != "" {
			return sweepSendToReview(ctx, ledger, task, review)
		}
		derived.ManualResolution = plan.ManualResolution
		plan = derived
		if reconcileOnly {
			plan.AppliedBy = model.TaskTerminalAppliedByReconcile
			ok, err := model.MarkTaskTerminalLedgerApplied(ledger.ID, plan, []string{model.BillingStatePending}, now)
			if err != nil {
				logger.LogError(ctx, common.LogText("task %s terminal settlement ledger %d reconcile failed: %s", task.TaskID, ledger.ID, err.Error()))
				return sweepOutcomeError
			}
			if !ok {
				// 行已不在 pending：另一个执行者读到的是退款之前的任务行，正在处理它。
				return sweepOutcomeSkipped
			}
			logger.LogInfo(ctx, common.LogText("task %s terminal settlement reconciled by the sweep without moving money (ledger %d, net=%s)",
				task.TaskID, ledger.ID, logger.LogQuota(plan.NetQuota)))
			return sweepOutcomeReconciled
		}
	}
	written, err := model.WriteTaskTerminalPlan(ledger.ID, plan)
	if err != nil {
		logger.LogError(ctx, common.LogText("task %s terminal settlement plan was not recorded by the sweep (ledger %d): %s", task.TaskID, ledger.ID, err.Error()))
		return sweepOutcomeError
	}
	if !written {
		// 行已不在 pending：轮询协程或另一个 master 节点先认领了它。
		return sweepOutcomeSkipped
	}
	return sweepOutcomeOf(executeTaskTerminalPlan(ctx, ledger, plan, task, model.TaskTerminalAppliedByScan))
}

func sweepSendToReview(ctx context.Context, ledger *model.TaskBillingLedger, task *model.Task, reason string) sweepOutcome {
	// Keep the row's own document: a plan already stored there stays replayable
	// once an operator returns the row to pending. A document that cannot be
	// decoded is replaced by a readable one so the row can reach manual review.
	plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
	if err != nil || plan == nil || plan.Schema == "" {
		plan = &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal}
	}
	if plan.Phase == "" {
		plan.Phase = model.TaskTerminalPhaseTerminal
	}
	if task != nil && !plan.HasPlan() {
		plan.PreQuota, plan.FinalQuota = task.Quota, task.Quota
	}
	// 与其它推进一致，转人工也以列出时的认领轮次为条件：行在我们处理期间被认领走的，留给新 worker。
	sent, err := model.SendTaskTerminalLedgerToReviewAt(ledger.ID, reason, []string{model.BillingStatePending}, ledger.AttemptCount, plan, common.GetTimestamp())
	if err != nil {
		logger.LogError(ctx, common.LogText("task terminal settlement ledger %d review transition failed: %v", ledger.ID, err))
		return sweepOutcomeError
	}
	if !sent {
		logger.LogWarn(ctx, common.LogText("task terminal settlement ledger %d moved on before the review transition, leave it alone", ledger.ID))
		return sweepOutcomeSkipped
	}
	logger.LogError(ctx, common.LogText("task terminal settlement ledger %d sent to manual review: %s", ledger.ID, reason))
	alertTaskTerminalReview(ledger, task, reason, ledger.AttemptCount, taskTerminalAlertQuota(ledger, plan))
	return sweepOutcomeReview
}

// operatorConfirmedFundsUntouched reports whether an operator, after reviewing
// the wallet, confirmed that the current row never moved money.
func operatorConfirmedFundsUntouched(plan *model.TaskTerminalPlan) bool {
	return plan != nil && plan.ManualResolution != nil &&
		plan.ManualResolution.Decision == model.TaskTerminalReviewDecisionFundsUntouched
}

// deriveTaskTerminalPlanFromEvidence settles a plan-less row from what the
// task row, the hold and the logs prove. reservedQuota is what the ledger row
// recorded when it was created, before anything could change the task's quota:
// a refund that took place without the ledger (rollback window: the previous
// version settled the task) has already zeroed the task's own quota.
func deriveTaskTerminalPlanFromEvidence(task *model.Task, reservedQuota int) (plan *model.TaskTerminalPlan, review string, reconcileOnly bool) {
	if task.Status == model.TaskStatusFailure {
		if task.Quota == 0 || taskHasFullRefundEvidence(task) {
			// 只记账：退过了，或本来就没有预扣。任务行上的额度已经清零，预扣额取建行时的预留额。
			plan := trackedTerminalRefundPlan(task, task.FailReason)
			plan.Reason, plan.PreQuota = taskTerminalReasonReconciled, reservedQuota
			plan.NetQuota = 0
			return plan, "", true
		}
		if !task.TracksSettlement() {
			// 标记已丢（旧版本整行写回会抹掉它）：旧版本可能已经动过钱，不凭台账停在这里就退款。
			return nil, model.TaskTerminalReasonRollbackUnverified, false
		}
		plan := trackedTerminalRefundPlan(task, task.FailReason)
		plan.Reason = taskTerminalReasonReconciled
		return plan, "", false
	}
	if bc := task.PrivateData.BillingContext; bc != nil && bc.PerCallBilling {
		plan := newTrackedTerminalPlan(task)
		plan.Kind, plan.Reason = model.TaskTerminalKindNone, taskTerminalReasonReconciled
		return plan, "", false
	}
	return nil, model.TaskTerminalReasonUsageResultLost, false
}

// taskHasFullRefundEvidence reports whether the task's reserved quota is known
// to have been refunded in full: the strict sub-key hold was released by a
// refund, or a full refund log exists. A refund log that carries actual_quota is
// a difference refund, not a full one, and is not evidence.
func taskHasFullRefundEvidence(task *model.Task) bool {
	if task.PrivateData.StrictQuotaCap {
		hold, err := model.FindTokenQuotaHold(strictTaskHoldID(task))
		if err == nil && hold != nil && hold.Status == model.TokenQuotaHoldStatusReleased && hold.ReleasedBy == model.TokenQuotaHoldReleasedByRefund {
			return true
		}
	}
	logs, err := model.GetTaskBillingLogs(task)
	if err != nil {
		return false
	}
	for _, lg := range logs {
		if lg == nil || lg.Type != model.LogTypeRefund {
			continue
		}
		otherMap, _ := common.StrToMap(lg.Other)
		if _, isDifference := otherMap["actual_quota"]; !isDifference {
			return true
		}
	}
	return false
}

// alertPendingTaskTerminalReviews re-raises the alert while review items are
// waiting: whenever the count changes, and at least every 15 minutes.
func alertPendingTaskTerminalReviews(now int64) error {
	count, err := model.CountTaskTerminalLedgersInState(model.BillingStateManualReview)
	if err != nil {
		return err
	}
	if count == 0 {
		taskTerminalReviewDigest.count, taskTerminalReviewDigest.at = 0, 0
		return nil
	}
	if count == taskTerminalReviewDigest.count && now-taskTerminalReviewDigest.at < taskTerminalReviewDigestSeconds {
		return nil
	}
	taskTerminalReviewDigest.count, taskTerminalReviewDigest.at = count, now
	common.SysError(fmt.Sprintf("task_settlement_review_pending: count=%d", count))
	return nil
}
