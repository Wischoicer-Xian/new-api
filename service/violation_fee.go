package service

import (
	"math"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/shopspring/decimal"

	"github.com/gin-gonic/gin"
)

const (
	ViolationFeeCodePrefix     = "violation_fee."
	CSAMViolationMarker        = "Failed check: SAFETY_CHECK_TYPE"
	ContentViolatesUsageMarker = "Content violates usage guidelines"
)

func IsViolationFeeCode(code types.ErrorCode) bool {
	return strings.HasPrefix(string(code), ViolationFeeCodePrefix)
}

func HasCSAMViolationMarker(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	if strings.Contains(err.Error(), CSAMViolationMarker) || strings.Contains(err.Error(), ContentViolatesUsageMarker) {
		return true
	}
	msg := err.ToOpenAIError().Message
	return strings.Contains(msg, CSAMViolationMarker) || strings.Contains(err.Error(), ContentViolatesUsageMarker)
}

func WrapAsViolationFeeGrokCSAM(err *types.NewAPIError) *types.NewAPIError {
	if err == nil {
		return nil
	}
	oai := err.ToOpenAIError()
	oai.Type = string(types.ErrorCodeViolationFeeGrokCSAM)
	oai.Code = string(types.ErrorCodeViolationFeeGrokCSAM)
	return types.WithOpenAIError(oai, err.StatusCode, types.ErrOptionWithSkipRetry())
}

// NormalizeViolationFeeError ensures:
// - if the CSAM marker is present, error.code is set to a stable violation-fee code and skip-retry is enabled.
// - if error.code already has the violation-fee prefix, skip-retry is enabled.
//
// It must be called before retry decision logic.
func NormalizeViolationFeeError(err *types.NewAPIError) *types.NewAPIError {
	if err == nil {
		return nil
	}

	if HasCSAMViolationMarker(err) {
		return WrapAsViolationFeeGrokCSAM(err)
	}

	if IsViolationFeeCode(err.GetErrorCode()) {
		oai := err.ToOpenAIError()
		return types.WithOpenAIError(oai, err.StatusCode, types.ErrOptionWithSkipRetry())
	}

	return err
}

func shouldChargeViolationFee(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	if err.GetErrorCode() == types.ErrorCodeViolationFeeGrokCSAM {
		return true
	}
	// In case some callers didn't normalize, keep a safety net.
	return HasCSAMViolationMarker(err)
}

func calcViolationFeeQuota(amount, groupRatio float64) (int, *common.QuotaClamp) {
	if amount <= 0 || math.IsInf(amount, 0) || math.IsNaN(amount) {
		return 0, nil
	}
	if groupRatio <= 0 || math.IsInf(groupRatio, 0) || math.IsNaN(groupRatio) {
		return 0, nil
	}
	quota, clamp := common.QuotaFromDecimalChecked(decimal.NewFromFloat(amount).
		Mul(decimal.NewFromFloat(common.QuotaPerUnit)).
		Mul(decimal.NewFromFloat(groupRatio)))
	return max(0, quota), clamp
}

// ChargeViolationFeeIfNeeded charges an additional fee after the normal flow finishes (including refund).
// It uses Grok fee settings as the fee policy.
func ChargeViolationFeeIfNeeded(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, apiErr *types.NewAPIError) bool {
	if ctx == nil || relayInfo == nil || apiErr == nil {
		return false
	}
	//if relayInfo.IsPlayground {
	//	return false
	//}
	if !shouldChargeViolationFee(apiErr) {
		return false
	}

	settings := model_setting.GetGrokSettings()
	if settings == nil || !settings.ViolationDeductionEnabled {
		return false
	}

	groupRatio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
	baseAmount := settings.ViolationDeductionAmount
	feeQuota, feeClamp := calcViolationFeeQuota(baseAmount, groupRatio)
	if feeQuota <= 0 {
		return false
	}

	if s := operationSession(relayInfo); s != nil {
		// 先确认已有的费用规则，直接用原预扣结清。不得再另走钱包差额路径。
		if !s.resolveFailure(ctx, "policy_fee", feeQuota, feeClamp) {
			return false
		}
	} else {
		if err := PostConsumeQuota(relayInfo, feeQuota, 0, true); err != nil {
			logger.LogError(ctx, common.LogText("failed to charge violation fee: %s", billingFailureLogReason(err)))
			return false
		}
		model.UpdateUserUsedQuotaAndRequestCount(relayInfo.UserId, feeQuota)
		model.UpdateChannelUsedQuota(relayInfo.ChannelId, feeQuota)
	}

	useTimeSeconds := time.Now().Unix() - relayInfo.StartTime.Unix()
	tokenName := ctx.GetString("token_name")
	feeCode := string(types.ErrorCodeViolationFeeGrokCSAM)

	other := model.NewLogOther()
	// 日志只保留网关认定的规则编号，上游错误类型和编号也可能带任意内容。
	other.MergePublic(map[string]any{
		"violation_fee":        true,
		"violation_fee_code":   feeCode,
		"fee_quota":            feeQuota,
		"base_amount":          baseAmount,
		"group_ratio":          groupRatio,
		"status_code":          apiErr.StatusCode,
		"upstream_error_type":  feeCode,
		"upstream_error_code":  feeCode,
		"violation_fee_marker": CSAMViolationMarker,
	})
	if feeClamp != nil {
		// 有限的金额与倍率相乘仍可能超过 float64，审计用可表示的下界保住 JSON 日志。
		if math.IsInf(feeClamp.Original, 1) {
			feeClamp.Original = math.MaxFloat64
		}
		// 违规费独立审计，保留原请求的饱和标志，也无需把模型名带进告警。
		attachQuotaSaturation(ctx, &relaycommon.RelayInfo{UserId: relayInfo.UserId, QuotaClamp: feeClamp}, other)
	}

	model.RecordConsumeLog(ctx, relayInfo.UserId, model.RecordConsumeLogParams{
		ChannelId:      relayInfo.ChannelId,
		ModelName:      relayInfo.OriginModelName,
		TokenName:      tokenName,
		Quota:          feeQuota,
		Content:        []*common.Message{common.NewMessage("Violation fee charged")},
		TokenId:        relayInfo.TokenId,
		UseTimeSeconds: int(useTimeSeconds),
		IsStream:       relayInfo.IsStream,
		Group:          relayInfo.UsingGroup,
		Other:          other,
	})

	return true
}
