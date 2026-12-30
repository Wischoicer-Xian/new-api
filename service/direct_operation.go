package service

import (
	"errors"
	"math"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
)

const directOperationHeader = "X-Wischoicer-Operation-Id"
const directOriginalHeader = "X-Wischoicer-Original-Request-Id"

func operationAPIError(err error) *types.NewAPIError {
	switch {
	case errors.Is(err, model.ErrDirectOperationFunds):
		return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	case errors.Is(err, model.ErrDirectOperationToken):
		return types.NewErrorWithStatusCode(errors.Join(err, errTokenQuotaInsufficient), types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	case errors.Is(err, model.ErrDirectOperationDuplicate):
		return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusConflict, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	case errors.Is(err, model.ErrDirectOperationInvalid):
		return types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	default:
		return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}
}

func newDirectOperationSession(c *gin.Context, info *relaycommon.RelayInfo, amount int) (*BillingSession, *types.NewAPIError) {
	if c == nil || c.Request == nil {
		return nil, operationAPIError(model.ErrDirectOperationInvalid)
	}
	ids := c.Request.Header.Values(directOperationHeader)
	if len(ids) != 1 {
		return nil, operationAPIError(model.ErrDirectOperationInvalid)
	}
	op := &model.DirectOperation{UserID: info.UserId, TokenID: info.TokenId, OperationID: ids[0], RequestID: info.RequestId, Model: info.GetBillingModelName()}
	threshold := operation_setting.GetQuotaSetting().TrustQuotaUSD * common.QuotaPerUnit
	if info.ForcePreConsume || math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		threshold = 0
	}
	if err := model.CreateDirectOperation(op, amount, info.UserSetting.BillingPreference, threshold); err != nil {
		if errors.Is(err, model.ErrDirectOperationDuplicate) {
			c.Header(directOriginalHeader, op.RequestID)
		}
		if errors.Is(err, model.ErrSettlementCommitUnknown) {
			info.RealtimeCommitUnknown = true
			logBillingCommitUnknown(info.RequestId, op.Funding, "direct_preconsume")
		}
		return nil, operationAPIError(err)
	}
	c.Set("direct_billing_request_id", op.RequestID)
	s := &BillingSession{direct: true, operation: op, relayInfo: info, trusted: op.Trusted, preConsumedQuota: op.Reserved, tokenConsumed: op.Reserved}
	if op.Funding == BillingSourceSubscription {
		sub := &SubscriptionFunding{requestId: info.RequestId, userId: info.UserId, subscriptionId: op.SubscriptionID, modelName: op.Model, preConsumed: int64(op.Reserved), AmountTotal: op.SubscriptionTotal, AmountUsedAfter: op.SubscriptionUsed}
		if plan, err := model.GetSubscriptionPlanInfoByUserSubscriptionId(op.SubscriptionID); err == nil && plan != nil {
			sub.PlanId = plan.PlanId
			sub.PlanTitle = plan.PlanTitle
		}
		s.funding = sub
	} else {
		s.funding = &WalletFunding{userId: info.UserId, consumed: op.Reserved}
	}
	s.syncRelayInfo()
	return s, nil
}

func operationSession(info *relaycommon.RelayInfo) *BillingSession {
	if info == nil {
		return nil
	}
	s, _ := info.Billing.(*BillingSession)
	if s == nil || s.operation == nil {
		return nil
	}
	return s
}

// MarkDirectSending 由实际发送路径调用，先提交发送意图，再允许一次外发。
func MarkDirectSending(info *relaycommon.RelayInfo) error {
	s := operationSession(info)
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settled || s.refunded || s.commitErr != nil || s.sendAttempted || info.RealtimeCommitUnknown {
		return model.ErrDirectOperationInvalid
	}
	s.sendAttempted = true
	channelID := 0
	if info.HasChannelMeta() {
		channelID = info.ChannelId
	}
	err := model.MarkDirectOperationSending(s.operation, channelID)
	if err != nil {
		s.noteCommitUnknown("send", err)
	}
	return err
}

func DirectOperationStarted(info *relaycommon.RelayInfo) bool {
	s := operationSession(info)
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sendAttempted
}

func (s *BillingSession) finishOperation(actual int) error {
	if s.settlementDelta != 0 && s.settlementDelta != actual-s.preConsumedQuota {
		return model.ErrDirectOperationInvalid
	}
	s.settlementDelta = actual - s.preConsumedQuota
	// 中间计量可能被最终定价或免扣规则覆盖，只记录最终封顶的普通消费。
	var clamp *common.QuotaClamp
	if actual == common.MaxQuota {
		clamp = s.relayInfo.QuotaClamp
		if clamp != nil && math.IsInf(clamp.Original, 1) {
			// 前台日志与恢复日志使用同一个可由 JSON 表示的下界。
			snapshot := *clamp
			snapshot.Original = math.MaxFloat64
			clamp = &snapshot
			s.relayInfo.QuotaClamp = clamp
		}
	}
	if err := model.FinishDirectOperationWithClamp(s.operation, actual, actual > 0 || s.operationBillable, clamp); err != nil {
		s.noteCommitUnknown("direct_settle", err)
		return err
	}
	if s.operation.SubscriptionID > 0 {
		s.relayInfo.SubscriptionPostDelta += int64(s.operation.Applied - s.operation.Reserved)
	}
	s.settled = true
	return nil
}

func (s *BillingSession) increaseOperation(target int) error {
	if err := model.IncreaseDirectOperation(s.operation, target); err != nil {
		s.noteCommitUnknown("direct_increase", err)
		return operationAPIError(err)
	}
	s.extraReserved += s.operation.Reserved - s.preConsumedQuota
	s.tokenConsumed = s.operation.Reserved
	s.preConsumedQuota = s.operation.Reserved
	if sub, ok := s.funding.(*SubscriptionFunding); ok {
		sub.AmountTotal = s.operation.SubscriptionTotal
		sub.AmountUsedAfter = s.operation.SubscriptionUsed - int64(s.extraReserved)
	}
	s.trusted = s.operation.Trusted
	s.syncRelayInfo()
	return nil
}
