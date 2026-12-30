package service

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const (
	BillingSourceWallet       = "wallet"
	BillingSourceSubscription = "subscription"
	directBillingLogKey       = "direct_billing_log"
)

// DirectRelayLogReason 返回即时请求的固定日志分类和是否为预期拒绝。其他产品沿用原日志。
func DirectRelayLogReason(c *gin.Context, apiErr *types.NewAPIError) (string, bool) {
	if apiErr == nil || c == nil || !c.GetBool(directBillingLogKey) {
		return "", false
	}
	if errors.Is(apiErr, model.ErrSettlementCommitUnknown) {
		return billingFailureLogReason(apiErr), false
	}
	switch {
	case errors.Is(apiErr, ErrDirectRouteUnsupported):
		return "unsupported_route", true
	case errors.Is(apiErr, model.ErrDirectOperationDuplicate):
		return "duplicate_operation", true
	case errors.Is(apiErr, model.ErrDirectOperationFunds):
		return "insufficient_funds", true
	case errors.Is(apiErr, model.ErrDirectOperationToken):
		return "token_limit", true
	case errors.Is(apiErr, model.ErrDirectOperationInvalid):
		return billingFailureLogReason(apiErr), apiErr.StatusCode == http.StatusBadRequest
	}
	// 错误码可能来自厂商，只记录网关确定的来源或本地计费分类。
	source := RelayErrorSource(apiErr)
	if source == "local" {
		switch apiErr.GetErrorCode() {
		case types.ErrorCodeUpdateDataError, types.ErrorCodeQueryDataError:
			return billingFailureLogReason(apiErr), false
		case types.ErrorCodeInvalidRequest:
			return "invalid_request", apiErr.StatusCode == http.StatusBadRequest || apiErr.StatusCode == http.StatusConflict
		}
	}
	return source, false
}

// PreConsumeBilling 根据用户计费偏好创建 BillingSession 并执行预扣费。
// 会话存储在 relayInfo.Billing 上，供后续 Settle / Refund 使用。
// 会话已存在时（任务重试换到另一个渠道）把预扣补到 preConsumedQuota，
// 和首次预扣一样必须由余额覆盖。
func PreConsumeBilling(c *gin.Context, preConsumedQuota int, relayInfo *relaycommon.RelayInfo) *types.NewAPIError {
	if relayInfo != nil && relayInfo.QuotaClamp != nil {
		return types.NewErrorWithStatusCode(
			relayInfo.QuotaClamp,
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if preConsumedQuota < 0 {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("pre-consume quota cannot be negative: %d", preConsumedQuota),
			types.ErrorCodeModelPriceError,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}
	if relayInfo != nil && relayInfo.Billing != nil {
		if err := relayInfo.Billing.ReserveBeforeSubmit(preConsumedQuota); err != nil {
			var apiErr *types.NewAPIError
			if errors.As(err, &apiErr) {
				return apiErr
			}
			return types.NewErrorWithStatusCode(err, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry())
		}
		return nil
	}
	session, apiErr := NewBillingSession(c, relayInfo, preConsumedQuota)
	if apiErr != nil {
		return apiErr
	}
	relayInfo.Billing = session
	return nil
}

// ---------------------------------------------------------------------------
// StrictSettleQuota 返回受限子 Key 本次结算实际生效的消费：超过预扣的部分不追，按预扣封顶；
// 普通令牌原样返回。结算、消费日志、用户与渠道用量都必须用它，才能与钱包、子 Key 的实扣对得上，
// 否则受限 Key 超额时日志与按日志聚合的净消费会高于实际扣费。
func StrictSettleQuota(relayInfo *relaycommon.RelayInfo, actualQuota int) int {
	if relayInfo == nil || !relayInfo.TokenStrictQuotaCap {
		return actualQuota
	}
	preConsumed := relayInfo.FinalPreConsumedQuota
	if relayInfo.Billing != nil {
		preConsumed = relayInfo.Billing.GetPreConsumedQuota()
	}
	return min(actualQuota, max(preConsumed, 0))
}

// SettleBilling — 后结算辅助函数
// ---------------------------------------------------------------------------

func settlementToken(info *relaycommon.RelayInfo) *model.SettlementToken {
	// Legacy wallet-only calls can have neither a session nor a token.
	if info.IsPlayground || info.StrictQuotaHoldID != "" || (info.Billing == nil && info.TokenId == 0 && info.TokenKey == "") {
		return nil
	}
	return &model.SettlementToken{ID: info.TokenId, Key: info.TokenKey}
}

// isEmptyGenerationFailure 只识别生成失败且没有实际产出的请求。
// 禁止仅凭输出 Token 为 0 免扣费。Embedding、重排、审核等接口本来就可能只计输入，
// Gemini 的生成和向量接口还共用同一个 RelayMode，必须按原始请求类型区分。
func isEmptyGenerationFailure(info *relaycommon.RelayInfo, usage *dto.Usage) bool {
	if info.Generation.HasOutput || info.Generation.DownstreamStopped || info.PerformanceBusinessRejection {
		return false
	}
	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		if info.RelayMode != relayconstant.RelayModeChatCompletions && info.RelayMode != relayconstant.RelayModeCompletions {
			return false
		}
	case types.RelayFormatClaude, types.RelayFormatOpenAIResponses:
		// Messages and Responses are generation protocols.
	case types.RelayFormatGemini:
		if _, ok := info.Request.(*dto.GeminiChatRequest); !ok || info.RelayMode != relayconstant.RelayModeGemini {
			return false
		}
	default:
		return false
	}
	failed := info.Generation.JSONUnfinished
	if info.StreamStatus != nil {
		failed = info.StreamStatus.FailedOrInterrupted()
	}
	return failed && !hasBillableOutput(info, usage)
}

// settleUsageQuota 在定价后、扣款和更新用量前统一判断「无输出失败不扣费」。
// 协议层只记录响应事实，不能为免扣费改写响应或触发重试。命中后仍须以 0 结算，
// 提前返回会留下预扣额度。消费日志必须使用本函数返回的实际扣费金额。
//
// 即时操作以主库结清记录为准。原有结算回滚时只扣了预扣额。提交结果未知时保留预扣额和预期扣费金额，供管理员核对。
func settleUsageQuota(ctx *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage, quota int, billable bool) (int, map[string]any) {
	info.EmptyFailure = isEmptyGenerationFailure(info, usage)
	waived := info.EmptyFailure && info.HasChannelMeta() && info.ChannelSetting.NoChargeEmptyFailure
	if waived {
		quota, billable = 0, false
	}
	// 受限子 Key 只退不追：传给结算、消费日志与用量计数的必须是同一个封顶后金额。
	quota = StrictSettleQuota(info, quota)
	var admin map[string]any
	operation := operationSession(info)
	var operationID int64
	if operation != nil {
		// 计价为零与没有结算依据是两种情况。已发原单走中止流程只转待核，保留资金和令牌的预扣。
		if !waived && !billable && quota == 0 && !confirmedZeroUsage(info) {
			operation.Refund(ctx)
			return operation.GetPreConsumedQuota(), nil
		}
		operation.mu.Lock()
		operationID = operation.operation.ID
		operation.operationBillable = billable
		operation.mu.Unlock()
	}
	if err := SettleBilling(ctx, info, quota); err != nil {
		reserved := info.FinalPreConsumedQuota
		if info.Billing != nil {
			reserved = info.Billing.GetPreConsumedQuota()
		}
		unknown := errors.Is(err, model.ErrSettlementCommitUnknown)
		failure := map[string]any{
			"expected_quota": quota, "pre_consumed_quota": reserved, "commit_unknown": unknown,
		}
		admin = map[string]any{"settlement_failure": failure}
		if operation != nil {
			reason := billingFailureLogReason(err)
			failure["reason"] = reason
			logger.LogError(ctx, common.LogText("direct billing settlement failed: operation_id=%d reason=%s", operationID, reason))
		} else {
			logger.LogError(ctx, common.LogText("error settling billing: %s", err.Error()))
			if !unknown {
				quota = reserved
			}
		}
	}
	if operation == nil && (billable || quota > 0) {
		model.UpdateUserUsedQuotaAndRequestCount(info.UserId, quota)
		model.UpdateChannelUsedQuota(info.ChannelId, quota)
	}
	return quota, admin
}

func confirmedZeroUsage(info *relaycommon.RelayInfo) bool {
	if info.Generation.Usage == nil || hasUsageCounts(info.Generation.Usage) {
		return false
	}
	if info.StreamStatus != nil {
		return info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted)
	}
	return !info.Generation.JSONUnfinished
}

// SettleBilling 执行调用方确定的最终扣款。不要在这里重新判断免扣费，
// 否则扣款会和 settleUsageQuota 记录的用量、消费日志不一致。
// 如果 RelayInfo 上有 BillingSession 则通过 session 结算，
// 否则回退到旧的 PostConsumeQuota 路径（兼容按次计费等场景）。
func SettleBilling(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, actualQuota int) error {
	if relayInfo.RealtimeCommitUnknown {
		return model.ErrSettlementCommitUnknown
	}
	if actualQuota < 0 {
		return errors.New("actual quota cannot be negative")
	}
	// 受限子 Key 终态只退不追：日志、通知、用量与结算都按封顶后的实际消费口径。
	actualQuota = StrictSettleQuota(relayInfo, actualQuota)
	if relayInfo.Billing != nil {
		preConsumed := relayInfo.Billing.GetPreConsumedQuota()
		delta := actualQuota - preConsumed

		if delta > 0 {
			logger.LogInfo(ctx, common.LogText("charging the difference after pre-consume: %s (actual %s, pre-consumed %s)",
				logger.FormatQuota(delta),
				logger.FormatQuota(actualQuota),
				logger.FormatQuota(preConsumed),
			))
		} else if delta < 0 {
			logger.LogInfo(ctx, common.LogText("refunding the difference after pre-consume: %s (actual %s, pre-consumed %s)",
				logger.FormatQuota(-delta),
				logger.FormatQuota(actualQuota),
				logger.FormatQuota(preConsumed),
			))
		} else {
			logger.LogInfo(ctx, common.LogText("pre-consumed quota matches the actual quota, no adjustment: %s (per-request billing)",
				logger.FormatQuota(actualQuota),
			))
		}

		if err := relayInfo.Billing.Settle(actualQuota); err != nil {
			return err
		}

		// 发送额度通知（订阅计费使用订阅剩余额度）
		if actualQuota != 0 {
			if relayInfo.BillingSource == BillingSourceSubscription {
				checkAndSendSubscriptionQuotaNotify(relayInfo)
			} else {
				checkAndSendQuotaNotify(relayInfo)
			}
		}
		return nil
	}

	// 回退：无 BillingSession 时使用旧路径
	quotaDelta := actualQuota - relayInfo.FinalPreConsumedQuota
	if quotaDelta != 0 {
		return PostConsumeQuota(relayInfo, quotaDelta, relayInfo.FinalPreConsumedQuota, true)
	}
	return nil
}
