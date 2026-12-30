package service

import (
	"errors"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func newDirectQuotaTask(t *testing.T, subscription, strict bool) *model.Task {
	t.Helper()
	setupAccountQuotaSettlement(t)
	require.NoError(t, model.DB.AutoMigrate(&model.Task{}, &model.Channel{}, &model.TaskBillingLedger{}, &model.TokenQuotaHold{}))
	info := seedAccountQuotaSettlement(t, 87201, 80, model.QuotaWriteDirect)
	seedChannel(t, 87201)
	seedChargedAccounting(t, info.UserId, 87201, info.TokenId, 20, 1)
	task := makeTask(info.UserId, 87201, 20, info.TokenId, BillingSourceWallet, 0)
	task.TaskID = "task_lcqa_synthetic"
	task.PrivateData.PublicTaskID = task.TaskID
	task.PrivateData.SubmitRequestId = info.RequestId
	task.PrivateData.StrictQuotaCap = strict
	task.Status = model.TaskStatusSuccess
	if subscription {
		seedSubscription(t, 87221, info.UserId, 30, 20)
		task.PrivateData.BillingSource, task.PrivateData.SubscriptionId = BillingSourceSubscription, 87221
	}
	if strict {
		require.NoError(t, model.DB.Create(&model.TokenQuotaHold{
			HoldID: task.TaskID, UserId: info.UserId, TokenId: info.TokenId, Quota: 20,
			Status: model.TokenQuotaHoldStatusActive, Source: model.TokenQuotaHoldSourceTask,
		}).Error)
	}
	require.NoError(t, model.DB.Create(task).Error)
	// 使用独立内存库，但统计队列属于整个测试进程。只撤销本用例的统计变化。
	initial := task.Quota
	t.Cleanup(func() {
		model.UpdateUserUsedQuota(task.UserId, initial-task.Quota)
		model.UpdateChannelUsedQuota(task.ChannelId, initial-task.Quota)
	})
	return task
}

func TestDirectTaskQuotaAtomicSettlement(t *testing.T) {
	task := newDirectQuotaTask(t, false, false)
	stale := *task
	t.Run("令牌失败回滚钱包和原单", func(t *testing.T) {
		failSettlementTokenWrites(t, false)
		RecalculateTaskQuota(t.Context(), task, 35, common.NewMessage("synthetic usage"))
	})
	assert.Equal(t, 80, getUserQuota(t, task.UserId))
	assert.Equal(t, 80, getTokenRemainQuota(t, task.PrivateData.TokenId))
	assert.Equal(t, 20, getTaskQuota(t, task.ID))
	assert.Zero(t, countLogs(t))

	t.Run("提交成功回执丢失", func(t *testing.T) {
		hookSettlementCommit(t, nil, loseSettlementAcknowledgement)
		RecalculateTaskQuota(t.Context(), task, 35, common.NewMessage("synthetic usage"))
	})
	RecalculateTaskQuota(t.Context(), &stale, 35, common.NewMessage("late worker"))
	assert.Equal(t, 65, getUserQuota(t, task.UserId))
	assert.Equal(t, 65, getTokenRemainQuota(t, task.PrivateData.TokenId))
	assert.Equal(t, 35, getTokenUsedQuota(t, task.PrivateData.TokenId))
	assert.Equal(t, 35, getTaskQuota(t, task.ID))
	assert.EqualValues(t, 1, countLogs(t))
}

func TestDirectTaskQuotaSubscriptionAndToken(t *testing.T) {
	task := newDirectQuotaTask(t, true, false)
	RecalculateTaskQuota(t.Context(), task, 35, common.NewMessage("synthetic usage"))
	assert.EqualValues(t, 30, getSubscriptionUsed(t, task.PrivateData.SubscriptionId))
	assert.Equal(t, 65, getTokenRemainQuota(t, task.PrivateData.TokenId))
	assert.Equal(t, 80, getUserQuota(t, task.UserId))
	assert.Equal(t, 35, getTaskQuota(t, task.ID))
}

func TestDirectTaskQuotaTrackedRefundAfterTokenDeletion(t *testing.T) {
	task := newDirectQuotaTask(t, false, false)
	task.Status = model.TaskStatusFailure
	task.PrivateData.SettlementVersion = model.TaskSettlementVersion
	require.NoError(t, model.DB.Save(task).Error)
	require.NoError(t, model.DB.Delete(&model.Token{}, task.PrivateData.TokenId).Error)
	SettleTrackedTerminalFailure(t.Context(), task, "synthetic failure")
	SettleTrackedTerminalFailure(t.Context(), task, "late worker")
	ledger, err := model.GetTaskTerminalLedger(task.ID)
	require.NoError(t, err)
	require.NotNil(t, ledger)
	assert.Equal(t, model.BillingStateApplied, ledger.State)
	assert.Equal(t, 100, getUserQuota(t, task.UserId))
	var token model.Token
	require.NoError(t, model.DB.Unscoped().Select("remain_quota", "used_quota", "deleted_at").Take(&token, task.PrivateData.TokenId).Error)
	assert.True(t, token.DeletedAt.Valid)
	assert.Equal(t, 100, token.RemainQuota)
	assert.Zero(t, token.UsedQuota)
	assert.Zero(t, getTaskQuota(t, task.ID))
	assert.EqualValues(t, 1, countLogs(t))
}

func TestDirectTaskQuotaOwnerMismatch(t *testing.T) {
	task := newDirectQuotaTask(t, true, false)
	other := seedAccountQuotaSettlement(t, 87202, 90, model.QuotaWriteDirect)
	forged := *task
	forged.PrivateData.TokenId = other.TokenId
	assert.False(t, RefundTaskQuota(t.Context(), &forged, "wrong token"))
	require.NoError(t, model.DB.Model(&model.UserSubscription{}).Where("id = ?", task.PrivateData.SubscriptionId).
		Update("user_id", other.UserId).Error)
	assert.False(t, RefundTaskQuota(t.Context(), task, "wrong subscription"))
	assert.EqualValues(t, 20, getSubscriptionUsed(t, task.PrivateData.SubscriptionId))
	assert.Equal(t, 80, getTokenRemainQuota(t, task.PrivateData.TokenId))
	assert.Equal(t, 90, getTokenRemainQuota(t, other.TokenId))
	assert.Equal(t, 20, getTaskQuota(t, task.ID))
	assert.Zero(t, countLogs(t))
}

func TestDirectTaskQuotaUnknownRefundNeedsReview(t *testing.T) {
	task := newDirectQuotaTask(t, false, false)
	task.Status = model.TaskStatusFailure
	task.PrivateData.SettlementVersion = model.TaskSettlementVersion
	require.NoError(t, model.DB.Save(task).Error)
	// 只让写回任务额度的资金事务丢掉提交回执，紧接着让原单复查失败一次。
	var writing, unavailable bool
	require.NoError(t, model.DB.Callback().Update().Before("gorm:update").Register("test:task_money", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Model.(*model.Task); ok {
			writing = true
		}
	}))
	require.NoError(t, model.DB.Callback().Query().Before("gorm:query").Register("test:task_proof", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*model.Task); ok && unavailable {
			unavailable = false
			tx.AddError(errors.New("proof unavailable"))
		}
	}))
	hookSettlementCommit(t, nil, func() error {
		if writing {
			writing, unavailable = false, true
			return loseSettlementAcknowledgement()
		}
		return nil
	})
	SettleTrackedTerminalFailure(t.Context(), task, "synthetic failure")
	ledger, err := model.GetTaskTerminalLedger(task.ID)
	require.NoError(t, err)
	require.NotNil(t, ledger)
	assert.Equal(t, model.BillingStateManualReview, ledger.State)
	plan, err := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
	require.NoError(t, err)
	assert.Equal(t, model.TaskTerminalFundingStepMoving, plan.FundingStepFor(ledger.AttemptCount))
	SettleTrackedTerminalFailure(t.Context(), task, "late worker")
	assert.Equal(t, 100, getUserQuota(t, task.UserId))
	assert.Equal(t, 100, getTokenRemainQuota(t, task.PrivateData.TokenId))
	assert.Zero(t, getTaskQuota(t, task.ID))
}

func TestDirectTaskQuotaStrictChildUsesHold(t *testing.T) {
	task := newDirectQuotaTask(t, false, true)
	strictReads := injectStrictCapReadFailure(t)
	RecalculateTaskQuota(t.Context(), task, 8, common.NewMessage("synthetic usage"))
	assert.Equal(t, 92, getUserQuota(t, task.UserId))
	assert.Equal(t, 92, getTokenRemainQuota(t, task.PrivateData.TokenId))
	assert.Equal(t, 8, getTokenUsedQuota(t, task.PrivateData.TokenId))
	assert.Equal(t, 8, getTaskQuota(t, task.ID))
	assert.Zero(t, *strictReads)
}
