package service

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func operationFixture(t *testing.T, uid int) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	setupAccountQuotaSettlement(t)
	ctx := newBillingTestContext(t)
	ctx.Request.Header.Set(directOperationHeader, fmt.Sprintf("%064x", uid))
	return ctx, seedAccountQuotaSettlement(t, uid, 100, model.QuotaWriteDirect)
}

func operationReceiptFor(t *testing.T, info *relaycommon.RelayInfo) ReceiptSettlement {
	t.Helper()
	got, code, err := BuildRequestReceipt(info.UserId, info.TokenId, info.RequestId)
	require.NoError(t, err)
	require.Empty(t, code)
	require.Equal(t, info.RequestId, got.Subject.RequestID)
	require.Equal(t, ReceiptAmountLedger, got.Settlement.AmountSource)
	return got.Settlement
}

func TestDirectOperationStableOriginalRequest(t *testing.T) {
	ctx, info := operationFixture(t, 19003)
	for _, header := range [][]string{nil, {"wrong"}, {"", ""}, {fmt.Sprintf("%064x", 1), fmt.Sprintf("%064x", 2)}} {
		ctx.Request.Header[directOperationHeader] = header
		fail := PreConsumeBilling(ctx, 10, info)
		require.NotNil(t, fail)
		require.Equal(t, http.StatusBadRequest, fail.StatusCode)
		require.Equal(t, 100, getUserQuota(t, info.UserId))
	}
	ctx.Request.Header.Set(directOperationHeader, fmt.Sprintf("%064x", 8))
	require.Nil(t, PreConsumeBilling(ctx, 10, info))
	require.Equal(t, 90, getUserQuota(t, info.UserId))
	require.False(t, operationReceiptFor(t, info).Final)
	retry := func() {
		next := newBillingTestContext(t)
		next.Request.Header.Set(directOperationHeader, ctx.Request.Header.Get(directOperationHeader))
		copyInfo := *info
		copyInfo.Billing = nil
		copyInfo.RequestId = "another-transport-request"
		fail := PreConsumeBilling(next, 10, &copyInfo)
		require.ErrorIs(t, fail, model.ErrDirectOperationDuplicate)
		require.Equal(t, http.StatusConflict, fail.StatusCode)
		require.Equal(t, info.RequestId, next.Writer.Header().Get(directOriginalHeader))
		require.Nil(t, copyInfo.Billing)
	}
	retry()
	require.NoError(t, MarkDirectSending(info))
	require.Error(t, MarkDirectSending(info))
	require.True(t, DirectOperationStarted(info))
	require.NoError(t, info.Billing.Settle(14))
	retry()
	require.NoError(t, info.Billing.Settle(14))
	require.Equal(t, 86, getUserQuota(t, info.UserId))
	require.Equal(t, 86, getTokenRemainQuota(t, info.TokenId))
	got := operationReceiptFor(t, info)
	require.True(t, got.Final && got.Authoritative)
	require.Equal(t, 14, *got.NetChargedQuota)
	var u model.User
	require.NoError(t, model.DB.First(&u, info.UserId).Error)
	require.Equal(t, 1, u.RequestCount)
	require.Equal(t, 14, u.UsedQuota)
	other, err := model.LookupDirectOperation(info.UserId, info.TokenId+1, info.RequestId)
	require.NoError(t, err)
	require.Nil(t, other)
}

func TestDirectOperationCancelBeforeAndAfterSending(t *testing.T) {
	for _, started := range []bool{false, true} {
		t.Run(fmt.Sprint(started), func(t *testing.T) {
			ctx, info := operationFixture(t, 19004)
			require.Nil(t, PreConsumeBilling(ctx, 11, info))
			if started {
				require.NoError(t, MarkDirectSending(info))
			}
			info.Billing.Refund(ctx)
			info.Billing.Refund(ctx)
			require.Error(t, MarkDirectSending(info))
			require.NoError(t, model.RecoverDirectOperations(t.Context(), 10))
			got := operationReceiptFor(t, info)
			if started {
				require.True(t, got.NeedsReview)
				require.False(t, got.Final)
				require.Nil(t, got.NetChargedQuota)
				require.Equal(t, 89, getUserQuota(t, info.UserId))
			} else {
				require.Equal(t, ReceiptStateRefunded, got.State)
				require.True(t, got.Final)
				require.Equal(t, 0, *got.NetChargedQuota)
				require.Equal(t, 100, getUserQuota(t, info.UserId))
			}
		})
	}
}

func TestDirectOperationRecoverAfterSettlementTarget(t *testing.T) {
	ctx, info := operationFixture(t, 19005)
	require.Nil(t, PreConsumeBilling(ctx, 8, info))
	require.NoError(t, MarkDirectSending(info))
	original := operationSession(info).operation
	t.Run("令牌写失败", func(t *testing.T) {
		failed := failSettlementTokenWrites(t, true)
		require.ErrorIs(t, info.Billing.Settle(12), failed)
		require.Equal(t, 92, getUserQuota(t, info.UserId))
		require.Equal(t, 8, getTokenUsedQuota(t, info.TokenId))
		require.Equal(t, ReceiptStatePending, operationReceiptFor(t, info).State)
	})
	require.ErrorIs(t, model.FinishDirectOperation(original, 7, true), model.ErrDirectOperationInvalid)
	for range 2 {
		require.NoError(t, model.RecoverDirectOperations(t.Context(), 20))
	}
	got := operationReceiptFor(t, info)
	require.True(t, got.Final)
	require.Equal(t, 12, *got.NetChargedQuota)
	require.Equal(t, 88, getUserQuota(t, info.UserId))
	require.Equal(t, 12, getTokenUsedQuota(t, info.TokenId))
}

func TestDirectOperationStaleWorkerAndUncertainCommit(t *testing.T) {
	ctx, info := operationFixture(t, 19006)
	require.Nil(t, PreConsumeBilling(ctx, 12, info))
	require.NoError(t, model.DB.Model(&model.DirectOperation{}).Where("request_id=?", info.RequestId).UpdateColumn("lease_until", 1).Error)
	require.Error(t, MarkDirectSending(info))
	require.NoError(t, model.RecoverDirectOperations(t.Context(), 20))
	require.Equal(t, 100, getUserQuota(t, info.UserId))
	require.Equal(t, ReceiptStateRefunded, operationReceiptFor(t, info).State)
	next := seedAccountQuotaSettlement(t, 19007, 100, model.QuotaWriteDirect)
	require.Nil(t, PreConsumeBilling(ctx, 12, next))
	t.Run("发送标记提交成功但回执丢失", func(t *testing.T) {
		hookSettlementCommit(t, nil, loseSettlementAcknowledgement)
		require.ErrorIs(t, MarkDirectSending(next), model.ErrSettlementCommitUnknown)
		require.True(t, DirectOperationStarted(next))
	})
	require.NoError(t, model.DB.Model(&model.DirectOperation{}).Where("request_id=?", next.RequestId).UpdateColumn("lease_until", 1).Error)
	require.NoError(t, model.RecoverDirectOperations(t.Context(), 20))
	require.Equal(t, 88, getUserQuota(t, next.UserId))
	require.True(t, operationReceiptFor(t, next).NeedsReview)
}

func TestDirectOperationSubscriptionAndNoDoubleStatistics(t *testing.T) {
	ctx, info := operationFixture(t, 19008)
	info.UserSetting.BillingPreference = "subscription_first"
	sub := seedSubscriptionPlanAndInstance(t, info.UserId, 20, 0, true, time.Hour)
	require.Nil(t, PreConsumeBilling(ctx, 12, info))
	require.EqualValues(t, 20, info.SubscriptionAmountTotal)
	require.EqualValues(t, 12, info.SubscriptionAmountUsedAfterPreConsume)
	require.NoError(t, MarkDirectSending(info))
	require.NoError(t, info.Billing.Settle(25))
	require.EqualValues(t, 20, getSubscriptionUsed(t, sub.Id))
	require.Equal(t, 25, getTokenUsedQuota(t, info.TokenId))
	require.Equal(t, 100, getUserQuota(t, info.UserId))
	op, err := model.LookupDirectOperation(info.UserId, info.TokenId, info.RequestId)
	require.NoError(t, err)
	require.Equal(t, 20, op.Applied)
	require.Equal(t, 20, *operationReceiptFor(t, info).NetChargedQuota)
	require.EqualValues(t, 8, info.SubscriptionPostDelta)
}

func TestDirectOperationCommitErrorCannotCreateSecondDebit(t *testing.T) {
	ctx, info := operationFixture(t, 19009)
	t.Run("首笔未得到确认", func(t *testing.T) {
		hookSettlementCommit(t, nil, loseSettlementAcknowledgement)
		fail := PreConsumeBilling(ctx, 22, info)
		require.True(t, errors.Is(fail, model.ErrSettlementCommitUnknown))
	})
	require.Equal(t, 78, getUserQuota(t, info.UserId))
	require.Equal(t, 22, getTokenUsedQuota(t, info.TokenId))
	next := *info
	next.RealtimeCommitUnknown = false
	next.RequestId = "duplicate"
	require.ErrorIs(t, PreConsumeBilling(ctx, 22, &next), model.ErrDirectOperationDuplicate)
	require.Equal(t, info.RequestId, ctx.Writer.Header().Get(directOriginalHeader))
	require.NoError(t, model.DB.Model(&model.DirectOperation{}).Where("request_id=?", info.RequestId).UpdateColumn("lease_until", 1).Error)
	require.NoError(t, model.RecoverDirectOperations(t.Context(), 10))
	require.Equal(t, 100, getUserQuota(t, info.UserId))
	require.Equal(t, 0, getTokenUsedQuota(t, info.TokenId))
}

func TestDirectOperationRecoveryBackoffCannotRestoreSendLease(t *testing.T) {
	ctx, info := operationFixture(t, 19010)
	require.Nil(t, PreConsumeBilling(ctx, 16, info))
	op := operationSession(info).operation
	db := model.DB
	require.NoError(t, db.Model(&model.DirectOperation{}).Where("id=?", op.ID).UpdateColumn("lease_until", 1).Error)
	t.Run("回收首次退款回滚", func(t *testing.T) {
		failed := failSettlementTokenWrites(t, true)
		require.ErrorIs(t, model.RecoverDirectOperations(t.Context(), 5), failed)
	})
	stored, err := model.LookupDirectOperation(info.UserId, info.TokenId, info.RequestId)
	require.NoError(t, err)
	require.Equal(t, model.DirectReserved, stored.State)
	require.EqualValues(t, 1, stored.LeaseUntil)
	require.Greater(t, stored.RecoveryAfter, time.Now().UnixMilli())
	require.ErrorIs(t, model.MarkDirectOperationSending(op, 0), model.ErrDirectOperationInvalid)
	require.ErrorIs(t, model.IncreaseDirectOperation(op, 38), model.ErrDirectOperationInvalid)
	require.Equal(t, 84, getUserQuota(t, info.UserId))
	second := seedAccountQuotaSettlement(t, 19011, 100, model.QuotaWriteDirect)
	require.Nil(t, PreConsumeBilling(ctx, 16, second))
	require.NoError(t, db.Model(&model.DirectOperation{}).Where("request_id=?", second.RequestId).UpdateColumn("lease_until", 1).Error)
	require.NoError(t, model.RecoverDirectOperations(t.Context(), 1))
	require.Equal(t, ReceiptStateRefunded, operationReceiptFor(t, second).State)
	require.Equal(t, 84, getUserQuota(t, info.UserId))
	require.NoError(t, db.Model(&model.DirectOperation{}).Where("id=?", op.ID).UpdateColumn("recovery_after", 0).Error)
	require.NoError(t, model.RecoverDirectOperations(t.Context(), 1))
	require.Equal(t, 100, getUserQuota(t, info.UserId))
	require.Equal(t, 100, getTokenRemainQuota(t, info.TokenId))
	require.Equal(t, ReceiptStateRefunded, operationReceiptFor(t, info).State)
}

func TestDirectOperationZeroQuoteMatchesAdmission(t *testing.T) {
	ctx, info := operationFixture(t, 19303)
	quote := func(token *model.Token) *QuoteResult {
		return finishQuote(&QuoteResult{}, info.UserId, info.UserSetting, 0, true, "调用", token)
	}
	require.True(t, quote(nil).CanStart)
	require.Equal(t, QuoteReasonInsufficientTokenQuota, quote(&model.Token{}).Reason)
	require.True(t, quote(&model.Token{UnlimitedQuota: true}).CanStart)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id=?", info.UserId).Update("quota", 0).Error)
	result := quote(nil)
	require.False(t, result.CanStart)
	require.Equal(t, "insufficient_user_quota", result.Reason)
	require.Zero(t, result.RequiredQuota)
	var n int64
	require.NoError(t, model.DB.Model(&model.DirectOperation{}).Count(&n).Error)
	require.Zero(t, n)
	denied := PrepareFreeGeneration(ctx, info)
	require.NotNil(t, denied)
	require.Equal(t, http.StatusForbidden, denied.StatusCode)
	require.Zero(t, getUserQuota(t, info.UserId))
	require.Equal(t, 100, getTokenRemainQuota(t, info.TokenId))
	other := seedAccountQuotaSettlement(t, 19304, 0, model.QuotaWriteInherit)
	require.True(t, finishQuote(&QuoteResult{}, other.UserId, other.UserSetting, 0, true, "调用", nil).CanStart)
	info.UserSetting.BillingPreference = "subscription_only"
	sub := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 4, true, time.Hour)
	require.True(t, quote(nil).CanStart)
	require.EqualValues(t, 4, getSubscriptionUsed(t, sub.Id))
}

func TestDirectOperationRejectsSpecialEntryBeforeReserving(t *testing.T) {
	ctx, info := operationFixture(t, 19306)
	for _, kind := range []string{"strict", "task", "playground"} {
		t.Run(kind, func(t *testing.T) {
			x := *info
			switch kind {
			case "strict":
				x.TokenStrictQuotaCap = true
			case "task":
				x.TaskRelayInfo = &relaycommon.TaskRelayInfo{}
			case "playground":
				x.IsPlayground = true
			}
			require.ErrorIs(t, PreConsumeBilling(ctx, 17, &x), ErrDirectRouteUnsupported)
			require.ErrorIs(t, PrepareFreeGeneration(ctx, &x), ErrDirectRouteUnsupported)
			require.Nil(t, x.Billing)
		})
	}
	var n int64
	require.NoError(t, model.DB.Model(&model.DirectOperation{}).Count(&n).Error)
	require.Zero(t, n)
	require.Equal(t, 100, getUserQuota(t, info.UserId))
	require.Equal(t, 100, getTokenRemainQuota(t, info.TokenId))
}
