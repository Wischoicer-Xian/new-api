package service

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectOperationReceiptMatchesSubscriptionAndLog(t *testing.T) {
	for i, tc := range []struct {
		name                        string
		reserve, actual, applied    int
		net, refunded, expired, gap int
		changed, unsent             bool
	}{
		{name: "切期后仅未消费部分失效", reserve: 20, actual: 12, applied: 20, net: 12, expired: 8, changed: true},
		{name: "切期后超出预留部分不追扣", reserve: 20, actual: 25, applied: 20, net: 20, gap: 5, changed: true},
		{name: "切期前未发出整笔失效", reserve: 20, applied: 20, expired: 20, changed: true, unsent: true},
		{name: "同周期未发送原额退回", reserve: 20, refunded: 20, unsent: true},
		{name: "同周期退回未用差额", reserve: 20, actual: 12, applied: 12, net: 12, refunded: 8},
		{name: "同周期按订阅余额封顶", reserve: 12, actual: 25, applied: 20, net: 20, gap: 5},
		{name: "零估价仅按后续实际用量扣款", actual: 12, applied: 12, net: 12},
		{name: "零估价切期后不追扣新一期", actual: 12, gap: 12, changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19600+i)
			info.UserSetting.BillingPreference = "subscription_first"
			sub := seedSubscriptionPlanAndInstance(t, info.UserId, 20, 0, true, time.Hour)
			require.Nil(t, PreConsumeBilling(ctx, tc.reserve, info))
			require.EqualValues(t, tc.reserve, getSubscriptionUsed(t, sub.Id))
			require.Equal(t, tc.reserve, getTokenUsedQuota(t, info.TokenId))
			if !tc.unsent {
				require.NoError(t, MarkDirectSending(info))
			}
			if tc.changed {
				// 只改虚构订阅的周期与新消费，原单必须由正常发送或退款路径结清。
				require.NoError(t, model.DB.Model(sub).UpdateColumns(map[string]any{"last_reset_time": common.GetTimestamp(), "amount_used": 7}).Error)
			}
			if tc.unsent {
				info.Billing.Refund(ctx)
			} else {
				require.NoError(t, info.Billing.Settle(tc.actual))
			}

			op, err := model.LookupDirectOperation(info.UserId, info.TokenId, info.RequestId)
			require.NoError(t, err)
			require.NotNil(t, op)
			assert.Equal(t, tc.applied, op.Applied)
			assert.Equal(t, tc.actual, op.Charged)
			assert.Equal(t, tc.net, op.NetCharge())
			assert.Equal(t, tc.expired, op.ExpiredRelease)
			assert.Equal(t, tc.gap, op.Uncovered)
			assert.Equal(t, tc.changed, op.PeriodChanged)
			assert.Equal(t, tc.actual, getTokenUsedQuota(t, info.TokenId))
			assert.Equal(t, 100, getUserQuota(t, info.UserId), "订阅结算不能追扣钱包")
			if tc.changed {
				assert.EqualValues(t, 7, getSubscriptionUsed(t, sub.Id), "切期后不动新一期")
			} else {
				assert.EqualValues(t, tc.applied, getSubscriptionUsed(t, sub.Id))
			}

			receipt, code, err := BuildRequestReceipt(info.UserId, info.TokenId, info.RequestId)
			require.NoError(t, err)
			require.Empty(t, code)
			require.NotNil(t, receipt)
			s := receipt.Settlement
			require.True(t, s.Final && s.Authoritative)
			assert.Equal(t, quotaPtr(tc.reserve), s.PreQuota)
			assert.Equal(t, quotaPtr(tc.actual), s.FinalQuota, "原始计量与净扣分开核对")
			assert.Equal(t, quotaPtr(tc.net), s.NetChargedQuota)
			assert.Equal(t, quotaPtr(tc.refunded), s.RefundQuota)
			assert.Equal(t, tc.gap > 0, s.Clamped)
			if tc.changed {
				assert.Equal(t, "subscription_period_changed", s.Reason)
			}
			if tc.expired > 0 {
				assert.Contains(t, receipt.Warnings, "subscription_release_expired")
			}
			if tc.gap > 0 {
				assert.Contains(t, receipt.Warnings, "subscription_quota_uncovered")
			}

			// 前台提交原始计量，日志和回执都要按同一笔原单的净扣展示。
			model.RecordConsumeLog(ctx, info.UserId, model.RecordConsumeLogParams{
				ModelName: info.OriginModelName, TokenId: info.TokenId, Quota: tc.actual, BillingStage: common.WischoicerStageRequest,
			})
			logs, err := model.GetBillingLogsByRequestID(info.RequestId)
			require.NoError(t, err)
			after, code, err := BuildRequestReceipt(info.UserId, info.TokenId, info.RequestId)
			require.NoError(t, err)
			require.Empty(t, code)
			require.NotNil(t, after)
			assert.Equal(t, receipt.Settlement, after.Settlement, "日志投递不能改变原单结算结果")
			require.Len(t, receipt.Entries, 1)
			entry := receipt.Entries[0]
			assert.Equal(t, info.RequestId+"#request", entry.EntryID)
			if tc.unsent {
				assert.Equal(t, ReceiptStateRefunded, s.State)
				assert.Equal(t, "refund", entry.Type)
				assert.Equal(t, tc.refunded, entry.Quota)
				assert.Empty(t, logs)
				return
			}
			require.Len(t, logs, 1)
			assert.Equal(t, ReceiptStateSettled, s.State)
			assert.Equal(t, "consume", entry.Type)
			assert.Equal(t, tc.net, entry.Quota)
			assert.Equal(t, logs[0].Quota, entry.Quota)
			assert.Equal(t, logs[0].RequestId, entry.RequestID)
			assert.Equal(t, logs[0].CreatedAt, entry.CreatedAt)
		})
	}
}

func TestDirectOperationReceiptConfirmsRejectedRequestWithoutEntries(t *testing.T) {
	for _, tc := range []struct {
		name, disposition string
		limitToken        bool
		want              error
	}{
		{name: "钱包余额不足", disposition: "insufficient_funds", want: model.ErrDirectOperationFunds},
		{name: "有限令牌额度不足", disposition: "token_limit", limitToken: true, want: model.ErrDirectOperationToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19620)
			if tc.limitToken {
				require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", info.TokenId).UpdateColumn("remain_quota", 5).Error)
			} else {
				require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", info.UserId).UpdateColumn("quota", 5).Error)
			}
			require.ErrorIs(t, PreConsumeBilling(ctx, 20, info), tc.want)
			view, code, err := BuildRequestReceipt(info.UserId, info.TokenId, info.RequestId)
			require.NoError(t, err)
			require.Empty(t, code)
			require.NotNil(t, view)
			s := view.Settlement
			assert.Equal(t, ReceiptStateRefunded, s.State)
			assert.Equal(t, ReceiptKindRefund, s.Kind)
			assert.Equal(t, tc.disposition, s.Reason)
			assert.True(t, s.Final && s.Authoritative)
			assert.False(t, s.NeedsReview)
			for _, quota := range []*int{s.PreQuota, s.FinalQuota, s.RefundQuota, s.NetChargedQuota} {
				assert.Equal(t, quotaPtr(0), quota)
			}
			assert.Empty(t, view.Entries)
		})
	}
}

func TestDirectOperationReceiptRequiresReviewForContradictoryRejection(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*model.DirectOperation)
	}{
		{"原因不明", func(op *model.DirectOperation) { op.Disposition = "unknown" }},
		{"已有预留", func(op *model.DirectOperation) { op.Reserved = 1 }},
		{"已有计量", func(op *model.DirectOperation) { op.Charged = 1 }},
		{"已有资金变动", func(op *model.DirectOperation) { op.Applied = 1 }},
		{"已有失效释放", func(op *model.DirectOperation) { op.ExpiredRelease = 1 }},
		{"已有未覆盖差额", func(op *model.DirectOperation) { op.Uncovered = 1 }},
		{"已有订阅切期", func(op *model.DirectOperation) { op.PeriodChanged = true }},
		{"已有发送渠道", func(op *model.DirectOperation) { op.ChannelID = 1 }},
		{"仍有执行租期", func(op *model.DirectOperation) { op.LeaseUntil = 1 }},
		{"仍在排队回收", func(op *model.DirectOperation) { op.RecoveryAfter = 1 }},
		{"已标记计费", func(op *model.DirectOperation) { op.Billable = true }},
		{"已有消费日志", func(op *model.DirectOperation) { op.LogState = "projected" }},
		{"已有资金来源", func(op *model.DirectOperation) { op.Funding = "wallet" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := model.DirectOperation{State: model.DirectRejected, RequestID: "rejected-fixture", Disposition: "insufficient_funds"}
			tc.edit(&op)
			view := directOperationReceipt(&op)
			assert.Equal(t, ReceiptStateManualReview, view.Settlement.State)
			assert.True(t, view.Settlement.NeedsReview)
			assert.False(t, view.Settlement.Final)
			assert.False(t, view.Settlement.Authoritative)
			assert.Nil(t, view.Settlement.NetChargedQuota)
			assert.Nil(t, view.Settlement.RefundQuota)
			assert.Empty(t, view.Entries)
		})
	}
}
