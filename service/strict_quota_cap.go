package service

import (
	"math"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/samber/lo"
)

// strictQuotaMaxOutputTokens 是余额反推的硬上界，沿用 max_tokens 家族的既有边界口径。
const strictQuotaMaxOutputTokens = common.MaxQuota / 2

// ApplyStrictQuotaCap 把受限子 Key 的最大可能费用折进预扣估算，并把输出上限注入请求 DTO。
// 非受限 Key 返回原预扣额度；受限 Key 未传 max_tokens 时按剩余余额反推，已传的只收紧。
func ApplyStrictQuotaCap(info *relaycommon.RelayInfo, meta *types.TokenCountMeta, baseQuota int) (int, error) {
	if info == nil || !info.TokenStrictQuotaCap {
		return baseQuota, nil
	}
	multiplier, err := operation_setting.InputPreConsumeMultiplier()
	if err != nil {
		return 0, err
	}
	modelRatio := info.PriceData.ModelRatio
	completionRatio := info.PriceData.CompletionRatio
	groupRatio := info.PriceData.GroupRatioInfo.GroupRatio
	outputCost := math.Ceil(math.Max(modelRatio*completionRatio*groupRatio, 0))
	if outputCost < 1 {
		outputCost = 1
	}
	remain := max(info.StrictTokenRemainQuota, 0)
	affordable := int(math.Floor(float64(remain) / outputCost))
	affordable = min(affordable, strictQuotaMaxOutputTokens)
	requested := meta.MaxTokens
	if requested <= 0 || requested > affordable {
		requested = affordable
		if err := injectStrictMaxTokens(info.Request, requested); err != nil {
			return 0, err
		}
	}
	meta.MaxTokens = requested
	if info.PriceData.UsePrice || info.TieredBillingSnapshot != nil || modelRatio <= 0 {
		// 固定价 / tiered 表达式的预扣已由对应 price helper 算好，这里只限制上游输出。
		return baseQuota, nil
	}
	promptQuota := float64(info.GetStrictPromptTokens()) * multiplier * modelRatio * groupRatio
	outputQuota := float64(requested) * completionRatio * modelRatio * groupRatio
	quota, clamp := common.QuotaFromFloatChecked(promptQuota + outputQuota)
	if clamp != nil {
		return 0, clamp
	}
	info.QuotaClamp = clamp
	return max(quota, baseQuota), nil
}

// injectStrictMaxTokens 写回请求 DTO 的 max_tokens 家族字段；不支持的格式按已验证边界拒单。
func injectStrictMaxTokens(request any, limit int) error {
	if limit < 0 {
		return common.NewMessage("invalid strict token quota cap")
	}
	value := uint(limit)
	switch req := request.(type) {
	case *dto.GeneralOpenAIRequest:
		if req.MaxCompletionTokens != nil {
			req.MaxCompletionTokens = lo.ToPtr(value)
		} else {
			req.MaxTokens = lo.ToPtr(value)
		}
	case *dto.OpenAIResponsesRequest:
		req.MaxOutputTokens = lo.ToPtr(value)
	case *dto.ClaudeRequest:
		req.MaxTokens = lo.ToPtr(value)
	case *dto.GeminiChatRequest:
		req.GenerationConfig.MaxOutputTokens = lo.ToPtr(value)
	}
	return nil
}
