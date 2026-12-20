package model

import (
	"errors"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 终态结算台账行（WIS #83 / #88 N2）：行的建立、状态推进与多节点认领。

func resetTaskTerminalLedger(t *testing.T) {
	t.Helper()
	truncateTaskBillingLedger(t)
	require.NoError(t, DB.AutoMigrate(&TaskSubmitIntent{}))
	t.Cleanup(func() { DB.Exec("DELETE FROM task_submit_intents") })
}

func terminalLedgerRow(t *testing.T, taskDBID int64) *TaskBillingLedger {
	t.Helper()
	var ledger TaskBillingLedger
	require.NoError(t, DB.Where("task_db_id = ? AND stage = ?", taskDBID, TaskBillingTerminal).First(&ledger).Error)
	return &ledger
}

func TestEnsureTaskTerminalLedger_IsIdempotentAndStartsPending(t *testing.T) {
	resetTaskTerminalLedger(t)

	first, err := EnsureTaskTerminalLedger(4201, 900)
	require.NoError(t, err)
	second, err := EnsureTaskTerminalLedger(4201, 900)
	require.NoError(t, err)

	assert.Equal(t, first.ID, second.ID)
	assert.Equal(t, BillingStatePending, second.State)
	assert.Equal(t, TaskBillingTerminal, second.Stage)
	assert.Equal(t, "billing:4201:terminal", second.OperationKey)
	assert.Equal(t, 900, second.QuotaAmount)
	plan, err := DecodeTaskTerminalPlan(second.BillingSnapshot)
	require.NoError(t, err)
	assert.Equal(t, "wis.task_terminal_settlement/1", plan.Schema)
	assert.Equal(t, TaskTerminalPhaseTerminal, plan.Phase)
	assert.False(t, plan.HasPlan(), "a new row carries no plan: money has not moved")

	var rows int64
	require.NoError(t, DB.Model(&TaskBillingLedger{}).Where("task_db_id = ?", 4201).Count(&rows).Error)
	assert.EqualValues(t, 1, rows)
}

// 两个 master 节点同时认领同一行：state=pending 上的 CAS 只让一个通过。
func TestClaimTaskTerminalLedger_LetsExactlyOneWorkerThrough(t *testing.T) {
	useConcurrentSQLiteDB(t, "task_terminal_claim_concurrency", &TaskBillingLedger{})
	truncateTaskBillingLedger(t)
	ledger, err := EnsureTaskTerminalLedger(4202, 500)
	require.NoError(t, err)

	const workers = 16
	var winners int32
	started := make(chan struct{})
	results := make(chan bool, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			<-started
			claimed, err := ClaimTaskTerminalLedger(ledger.ID, common.GetTimestamp())
			assert.NoError(t, err)
			results <- claimed
		})
	}
	close(started)
	wg.Wait()
	close(results)
	for claimed := range results {
		if claimed {
			winners++
		}
	}

	assert.EqualValues(t, 1, winners)
	stored := terminalLedgerRow(t, 4202)
	assert.Equal(t, BillingStateApplying, stored.State)
	assert.Equal(t, 1, stored.AttemptCount)
}

func TestTaskTerminalLedger_TransitionsAreGuardedByState(t *testing.T) {
	truncateTaskBillingLedger(t)
	ledger, err := EnsureTaskTerminalLedger(4203, 70)
	require.NoError(t, err)
	now := common.GetTimestamp()
	plan := &TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: TaskTerminalPhaseTerminal, Kind: TaskTerminalKindRefund, PreQuota: 70}

	// 只有 applying 的行能被置 applied。
	require.Error(t, FinishTaskTerminalLedger(ledger.ID, plan, now))
	claimed, err := ClaimTaskTerminalLedger(ledger.ID, now)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NoError(t, FinishTaskTerminalLedger(ledger.ID, plan, now))
	assert.Equal(t, BillingStateApplied, terminalLedgerRow(t, 4203).State)
	// 已完成的行不再接受任何推进。
	written, err := WriteTaskTerminalPlan(ledger.ID, plan)
	require.NoError(t, err)
	assert.False(t, written)
	claimed, err = ClaimTaskTerminalLedger(ledger.ID, now)
	require.NoError(t, err)
	assert.False(t, claimed, "an applied row is never claimed again")
	sent, err := SendTaskTerminalLedgerToReview(ledger.ID, TaskTerminalReasonApplyingStuck, []string{BillingStateApplying}, plan, now)
	require.NoError(t, err)
	assert.False(t, sent, "an applied row never goes back to review")

	t.Run("review resolution", func(t *testing.T) {
		truncateTaskBillingLedger(t)
		ledger, err := EnsureTaskTerminalLedger(4204, 70)
		require.NoError(t, err)
		sent, err := SendTaskTerminalLedgerToReview(ledger.ID, TaskTerminalReasonApplyingStuck, []string{BillingStatePending}, plan, now)
		require.NoError(t, err)
		require.True(t, sent)
		// 人工结论之外的状态不被接受。
		_, err = ResolveTaskTerminalLedgerReview(ledger.ID, "refund_now", 0, nil, now)
		require.Error(t, err)

		// 人工确认资金没动过：回到 pending，重试次数清零，扫描会接手。
		untouched := &TaskTerminalManualResolution{Decision: TaskTerminalReviewDecisionFundsUntouched, Note: "checked the wallet", AdminID: 1, ResolvedAt: now}
		ok, err := ResolveTaskTerminalLedgerReview(ledger.ID, TaskTerminalReviewDecisionFundsUntouched, 0, untouched, now)
		require.NoError(t, err)
		require.True(t, ok)
		stored := terminalLedgerRow(t, 4204)
		assert.Equal(t, BillingStatePending, stored.State)
		assert.Equal(t, 0, stored.AttemptCount)
		storedPlan, err := DecodeTaskTerminalPlan(stored.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, TaskTerminalKindRefund, storedPlan.Kind, "the retained plan stays executable")
		assert.Equal(t, TaskTerminalReviewDecisionFundsUntouched, storedPlan.ManualResolution.Decision)
		// 已经离开 manual_review 的行不能被重复处置。
		ok, err = ResolveTaskTerminalLedgerReview(ledger.ID, TaskTerminalReviewDecisionFundsHandled, 70, nil, now)
		require.NoError(t, err)
		assert.False(t, ok)

		// 人工确认资金已处理完毕：台账置 applied。
		claimed, err := ClaimTaskTerminalLedger(ledger.ID, now)
		require.NoError(t, err)
		require.True(t, claimed)
		sent, err = SendTaskTerminalLedgerToReview(ledger.ID, TaskTerminalReasonApplyingStuck, []string{BillingStateApplying}, storedPlan, now)
		require.NoError(t, err)
		require.True(t, sent)
		handled := &TaskTerminalManualResolution{Decision: TaskTerminalReviewDecisionFundsHandled, Note: "refunded by hand", AdminID: 1, ResolvedAt: now}
		ok, err = ResolveTaskTerminalLedgerReview(ledger.ID, TaskTerminalReviewDecisionFundsHandled, 30, handled, now)
		require.NoError(t, err)
		require.True(t, ok)
		stored = terminalLedgerRow(t, 4204)
		assert.Equal(t, BillingStateApplied, stored.State)
		handledPlan, err := DecodeTaskTerminalPlan(stored.BillingSnapshot)
		require.NoError(t, err)
		assert.Equal(t, TaskTerminalAppliedByManual, handledPlan.AppliedBy)
		// 人工声明的净实扣记在结果里；方案原本的目标额（全额退款）原样保留。
		assert.Equal(t, 30, handledPlan.NetQuota)
		assert.Equal(t, TaskTerminalKindRefund, handledPlan.Kind)
		assert.Equal(t, "refunded by hand", handledPlan.ManualResolution.Note)
	})

	t.Run("review resolution of a submit stage row", func(t *testing.T) {
		truncateTaskBillingLedger(t)
		ledger, err := EnsureTaskTerminalLedger(4206, 70)
		require.NoError(t, err)
		submitPlan := newTaskTerminalPlan(TaskTerminalPhaseSubmit)
		sent, err := SendTaskTerminalLedgerToReview(ledger.ID, TaskTerminalReasonSubmitSettlementFailed, []string{BillingStatePending}, submitPlan, now)
		require.NoError(t, err)
		require.True(t, sent)

		// 提交阶段的方案只能由提交请求执行：交回扫描没有意义，行必须留在待处理。
		_, err = ResolveTaskTerminalLedgerReview(ledger.ID, TaskTerminalReviewDecisionFundsUntouched, 0, nil, now)
		require.ErrorIs(t, err, ErrTaskTerminalSubmitPhaseManualOnly)
		assert.Equal(t, BillingStateManualReview, terminalLedgerRow(t, 4206).State)
		ok, err := ResolveTaskTerminalLedgerReview(ledger.ID, TaskTerminalReviewDecisionFundsHandled, 70, nil, now)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, BillingStateApplied, terminalLedgerRow(t, 4206).State)
	})

	t.Run("defer and stale review", func(t *testing.T) {
		truncateTaskBillingLedger(t)
		ledger, err := EnsureTaskTerminalLedger(4205, 70)
		require.NoError(t, err)
		claimed, err := ClaimTaskTerminalLedger(ledger.ID, now)
		require.NoError(t, err)
		require.True(t, claimed)
		require.NoError(t, DeferTaskTerminalLedger(ledger.ID, "funding refund did not complete", now+60, now))
		stored := terminalLedgerRow(t, 4205)
		assert.Equal(t, BillingStatePending, stored.State)
		assert.Equal(t, "funding refund did not complete", stored.LastError)
		assert.Equal(t, now+60, stored.NextRunAt)
		// 只有 next_run_at 到点的行才会被扫描选中。
		due, err := ListDueTaskTerminalLedgers(now+59, 10)
		require.NoError(t, err)
		assert.Empty(t, due)
		due, err = ListDueTaskTerminalLedgers(now+60, 10)
		require.NoError(t, err)
		require.Len(t, due, 1)

		claimed, err = ClaimTaskTerminalLedger(ledger.ID, now+60)
		require.NoError(t, err)
		require.True(t, claimed)
		stale, err := ListStaleApplyingTaskTerminalLedgers(now+60+taskTerminalApplyingGraceSecondsForTest, taskTerminalApplyingGraceSecondsForTest, 10)
		require.NoError(t, err)
		assert.Empty(t, stale, "an applying row inside the grace period is not stale")
		stale, err = ListStaleApplyingTaskTerminalLedgers(now+60+taskTerminalApplyingGraceSecondsForTest+1, taskTerminalApplyingGraceSecondsForTest, 10)
		require.NoError(t, err)
		require.Len(t, stale, 1)
		sent, err := SendStuckTaskTerminalLedgerToReview(stale[0], TaskTerminalReasonApplyingStuck, now)
		require.NoError(t, err)
		require.True(t, sent)
		stored = terminalLedgerRow(t, 4205)
		assert.Equal(t, BillingStateManualReview, stored.State)

		page, total, err := ListTaskTerminalLedgersForReview(1, 10)
		require.NoError(t, err)
		assert.EqualValues(t, 1, total)
		require.Len(t, page, 1)
		assert.Equal(t, stored.ID, page[0].ID)
	})
}

// The grace period the sweep applies is a service constant; the model only
// takes the threshold.
const taskTerminalApplyingGraceSecondsForTest = 120

// 提交即终态的任务：台账行与任务行同一事务落库；台账行写不进去，任务行也不落。
func TestInsertWithArtifact_StoresSubmitStageLedgerWithTheTask(t *testing.T) {
	truncateTables(t)
	truncateTaskBillingLedger(t)

	terminal := &Task{
		TaskID: "task_submit_terminal", UserId: 4210, ChannelId: 0, Quota: 30, Status: TaskStatusFailure, Group: "default",
		PrivateData: TaskPrivateData{SettlementVersion: TaskSettlementVersion},
	}
	require.NoError(t, terminal.Insert())
	ledger := terminalLedgerRow(t, terminal.ID)
	assert.Equal(t, BillingStatePending, ledger.State)
	plan, err := DecodeTaskTerminalPlan(ledger.BillingSnapshot)
	require.NoError(t, err)
	assert.Equal(t, TaskTerminalPhaseSubmit, plan.Phase)
	assert.Equal(t, 30, ledger.QuotaAmount)

	running := &Task{TaskID: "task_submit_running", UserId: 4210, Status: TaskStatusNotStart,
		PrivateData: TaskPrivateData{SettlementVersion: TaskSettlementVersion}}
	legacy := &Task{TaskID: "task_submit_legacy", UserId: 4210, Status: TaskStatusSuccess}
	require.NoError(t, running.Insert())
	require.NoError(t, legacy.Insert())
	for _, task := range []*Task{running, legacy} {
		row, err := GetTaskTerminalLedger(task.ID)
		require.NoError(t, err)
		assert.Nil(t, row)
	}

	const callback = "test:fail_terminal_ledger_create"
	require.NoError(t, DB.Callback().Create().Before("gorm:create").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Table == "task_billing_ledgers" {
			tx.AddError(errors.New("injected ledger create failure"))
		}
	}))
	t.Cleanup(func() { _ = DB.Callback().Create().Remove(callback) })

	blocked := &Task{TaskID: "task_submit_blocked", UserId: 4210, Status: TaskStatusSuccess, Group: "default",
		PrivateData: TaskPrivateData{SettlementVersion: TaskSettlementVersion}}
	require.Error(t, blocked.Insert())
	var stored int64
	require.NoError(t, DB.Model(&Task{}).Where("task_id = ?", blocked.TaskID).Count(&stored).Error)
	assert.Zero(t, stored, "no terminal task row without its ledger row")
}

// 提交回执按用户、幂等键和时间窗定位意向行。
func TestFindTaskSubmitIntentsByIdempotencyKey(t *testing.T) {
	resetTaskTerminalLedger(t)
	require.NoError(t, DB.AutoMigrate(&TaskSubmitIntent{}))
	assert.True(t, DB.Migrator().HasIndex(&TaskSubmitIntent{}, "idx_task_submit_intent_receipt"))
	assert.True(t, DB.Migrator().HasIndex(&TaskSubmitIntent{}, "uk_task_submit_intent"))

	now := common.GetTimestamp()
	rows := []TaskSubmitIntent{
		{OwnerUserID: 1, Operation: "a", IdempotencyKey: "key/receipt", RequestHash: "h1", State: TaskSubmitIntentStateAccepted, TokenId: 11, CreatedAt: now - 10},
		{OwnerUserID: 1, Operation: "b", IdempotencyKey: "key/receipt", RequestHash: "h2", State: TaskSubmitIntentStateUnknown, TokenId: 11, CreatedAt: now - 5},
		{OwnerUserID: 2, Operation: "a", IdempotencyKey: "key/receipt", RequestHash: "h3", State: TaskSubmitIntentStateUnknown, TokenId: 22, CreatedAt: now - 5},
		// 这一列出现之前写入的行：token_id 为 0，且已超出回执的时间窗。
		{OwnerUserID: 1, Operation: "c", IdempotencyKey: "old/key", RequestHash: "h4", State: TaskSubmitIntentStateUnknown, CreatedAt: now - TaskSubmitIntentReceiptLookbackSeconds - 60},
	}
	for i := range rows {
		require.NoError(t, DB.Create(&rows[i]).Error)
	}

	found, err := FindTaskSubmitIntentsByIdempotencyKey(1, "key/receipt", now-TaskSubmitIntentReceiptLookbackSeconds)
	require.NoError(t, err)
	require.Len(t, found, 2)
	assert.Equal(t, 11, found[0].TokenId)
	assert.Equal(t, 11, found[1].TokenId)

	old, err := FindTaskSubmitIntentsByIdempotencyKey(1, "old/key", now-TaskSubmitIntentReceiptLookbackSeconds)
	require.NoError(t, err)
	assert.Empty(t, old, "an intent older than the lookback window is not resolved")

	// hold 引用只挂在 unknown 意向上。
	require.NoError(t, AttachTaskSubmitIntentHoldRef(rows[0].ID, "task_hold_ref"))
	var stored TaskSubmitIntent
	require.NoError(t, DB.First(&stored, rows[0].ID).Error)
	assert.Empty(t, stored.PublicTaskID, "an accepted intent is not touched")
	require.NoError(t, AttachTaskSubmitIntentHoldRef(rows[1].ID, "task_hold_ref"))
	unknown := &TaskSubmitIntent{}
	require.NoError(t, DB.First(unknown, rows[1].ID).Error)
	assert.Equal(t, "task_hold_ref", unknown.PublicTaskID)

	// token_id 为 0 的存量意向行不归属任何令牌。
	var legacy TaskSubmitIntent
	require.NoError(t, DB.Where("owner_user_id = ?", 1).First(&legacy, "token_id = ?", 0).Error)
	assert.Equal(t, rows[3].ID, legacy.ID)
}
