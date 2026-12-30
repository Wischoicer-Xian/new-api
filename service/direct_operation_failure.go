package service

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// PrepareFreeGeneration 仅对即时普通调用登记零预扣，与正价调用共用入口检查。
func PrepareFreeGeneration(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if info.IsChannelTest || info.UserId <= 0 {
		return nil
	}
	tokenID := info.TokenId
	if info.IsPlayground {
		tokenID = 0
	}
	direct, err := model.DirectQuotaForBilling(info.UserId, tokenID)
	if err != nil {
		return types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
	}
	if !direct {
		return nil
	}
	return PreConsumeBilling(c, 0, info)
}

// 只有出站层确认未发出，或计费规则明确免扣，才能覆盖发送后的待核默认值。
func NoteDirectNoSend(info *relaycommon.RelayInfo) { noteDirectFailure(info, "not_sent") }
func NoteDirectWaiver(info *relaycommon.RelayInfo) { noteDirectFailure(info, "waived") }

func noteDirectFailure(info *relaycommon.RelayInfo, reason string) {
	if s := operationSession(info); s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.operation.State == model.DirectSending && s.confirmedFailure == "" {
			s.confirmedFailure = reason
		}
	}
}

// billingFailureLogReason 只映射已知错误类型，避免输出驱动、上游或包装错误的原文。
func billingFailureLogReason(err error) string {
	switch {
	case errors.Is(err, model.ErrSettlementCommitUnknown):
		return "commit_unknown"
	case errors.Is(err, model.ErrDirectOperationInvalid):
		return "operation_state_invalid"
	case errors.Is(err, model.ErrNoActiveSubscription):
		return "subscription_inactive"
	case errors.Is(err, model.ErrSubscriptionAllowanceExceeded):
		return "subscription_allowance_exceeded"
	default:
		return "settlement_failed"
	}
}

func (s *BillingSession) resolveFailure(c *gin.Context, reason string, amount int, clamp *common.QuotaClamp) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.needsRefundLocked() || s.operation.State != model.DirectSending || s.confirmedFailure == "not_sent" && reason != "not_sent" {
		return false
	}
	// 先锁住本次处理，提交不明时也不能再换一种方式扣退。
	s.refunded = true
	if err := model.ResolveDirectFailure(s.operation, reason, amount, clamp); err != nil {
		s.noteCommitUnknown("failure", err)
		logger.LogWarn(c, common.LogText("direct operation outcome pending: operation_id=%d reason=%s", s.operation.ID, billingFailureLogReason(err)))
		return false
	}
	s.settled = true
	return true
}

// HandleDirectFailure 由统一收尾路径调用，只接管直接账户的普通操作。
// 既有费用规则只会命中已外发的原单。无规则、无明确结论时交给待核流程。
func HandleDirectFailure(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) bool {
	s := operationSession(info)
	if s == nil {
		return false
	}
	s.mu.Lock()
	reason := s.confirmedFailure
	s.mu.Unlock()
	if reason != "not_sent" && ChargeViolationFeeIfNeeded(c, info, apiErr) {
		return true
	}
	if reason != "" {
		s.resolveFailure(c, reason, 0, nil)
	} else {
		s.Refund(c)
	}
	return true
}
