package service

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/samber/lo"
)

// strictQuotaMaxOutputTokens 是反推输出上限的硬上界，沿用 max_tokens 家族的既有边界口径。
const strictQuotaMaxOutputTokens = common.MaxQuota / 2

// ErrStrictTokenQuotaInsufficient 表示受限子 Key 的余额付不起输入加一个输出 token。
var ErrStrictTokenQuotaInsufficient = errors.New("strict token quota cannot cover the request")

var errStrictQuotaCapUnsupported = errors.New("strict token quota cap does not support this request format")

// ApplyStrictQuotaCap 把受限子 Key 的单次调用收紧到余额可支付的输出上限，并折进预扣估算。
// 非受限 Key 原样返回 baseQuota。受限 Key 未传 max_tokens 时按剩余余额反推并注入
// （不超过仓内默认输出上限），已传的只收紧到可支付上限；按张、按时长、只按输入计费的格式
// 没有输出 token 维度，预扣不变。tiered 表达式的预扣与快照由调用方按收紧后的 meta.MaxTokens
// 重算，recompute 为 true 时返回的 quota 不作数。
func ApplyStrictQuotaCap(info *relaycommon.RelayInfo, meta *types.TokenCountMeta, baseQuota int) (quota int, recompute bool, err error) {
	if info == nil || !info.TokenStrictQuotaCap {
		return baseQuota, false, nil
	}
	if meta == nil {
		return 0, false, errors.New("strict token quota cap requires a token count meta")
	}
	known, hasOutput := strictQuotaOutputDimension(info.Request)
	if !known {
		return 0, false, errStrictQuotaCapUnsupported
	}
	if !hasOutput {
		return baseQuota, false, nil
	}

	// 客户端显式写 0 表示不产生输出（例如缓存预热）：保持原样，不注入上限。
	if strictQuotaExplicitZero(info.Request) {
		return baseQuota, false, nil
	}

	tiered := info.TieredBillingSnapshot != nil
	fixedPrice := !tiered && (info.PriceData.UsePrice || info.PriceData.ModelRatio <= 0)
	affordable := strictQuotaMaxOutputTokens
	outputCost := info.PriceData.CompletionRatio * info.PriceData.ModelRatio * info.PriceData.GroupRatioInfo.GroupRatio
	switch {
	case tiered:
		// 表达式费用已含输入，按整笔余额反推。
		affordable, err = strictTieredAffordableTokens(info, meta.MaxTokens)
		if err != nil {
			return 0, false, err
		}
	case fixedPrice:
		// 输出不按 token 计费，不按余额反推。
	case outputCost > 0:
		// 标准 token 倍率：先扣掉输入预扣，再按输出单价反推。
		budget := info.StrictTokenRemainQuota - baseQuota
		if float64(budget) < outputCost {
			return 0, false, ErrStrictTokenQuotaInsufficient
		}
		// 换算走 common 的带饱和转换：输出单价极小时结果不随 CPU 架构变化。
		affordable = min(affordable, common.QuotaFromFloat(float64(budget)/outputCost))
	}
	requested := meta.MaxTokens
	switch {
	case requested <= 0:
		requested = min(affordable, strictQuotaDefaultMaxTokens(info))
	case requested > affordable:
		requested = affordable
	}
	if requested < 1 {
		return 0, false, ErrStrictTokenQuotaInsufficient
	}
	if requested != meta.MaxTokens {
		if err := injectStrictMaxTokens(info.Request, requested); err != nil {
			return 0, false, err
		}
	}
	meta.MaxTokens = requested
	info.StrictMaxOutputTokens = requested

	switch {
	case tiered:
		if info.TieredBillingSnapshot.EstimatedCompletionTokens != requested {
			return baseQuota, true, nil
		}
		return baseQuota, false, nil
	case fixedPrice:
		return baseQuota, false, nil
	}
	quota, clamp := common.QuotaFromFloatChecked(float64(baseQuota) + float64(requested)*outputCost)
	if clamp != nil {
		return 0, false, clamp
	}
	return quota, false, nil
}

// strictQuotaOutputDimension 报告请求格式是否是受限子 Key 可处理的已知格式，以及它是否按输出 token 计费。
func strictQuotaOutputDimension(request any) (known, hasOutput bool) {
	switch request.(type) {
	case *dto.GeneralOpenAIRequest, *dto.OpenAIResponsesRequest, *dto.ClaudeRequest, *dto.GeminiChatRequest:
		return true, true
	case *dto.ImageRequest, *dto.AudioRequest, *dto.EmbeddingRequest, *dto.RerankRequest,
		*dto.GeminiEmbeddingRequest, *dto.GeminiBatchEmbeddingRequest, *dto.OpenAIResponsesCompactionRequest,
		*dto.AlphaSearchRequest, *dto.DeepSeekToolsRequest:
		return true, false
	}
	return false, false
}

// strictQuotaDefaultMaxTokens 是未传 max_tokens 时注入的默认输出上限，沿用仓内已有的
// claude.default_max_tokens（按模型可配，默认 8192）；配置为 0 或负数表示不设默认上限。
func strictQuotaDefaultMaxTokens(info *relaycommon.RelayInfo) int {
	if limit := model_setting.GetClaudeSettings().GetDefaultMaxTokens(info.OriginModelName); limit > 0 {
		return limit
	}
	return strictQuotaMaxOutputTokens
}

// strictTieredQuota 用冻结的 tiered 快照重估给定输出上限下的预扣额度，公式与提交时的 price helper 相同。
func strictTieredQuota(info *relaycommon.RelayInfo, completionTokens int) (int, error) {
	snapshot := info.TieredBillingSnapshot
	if snapshot == nil || info.BillingRequestInput == nil {
		return 0, errors.New("strict token quota cap requires a tiered billing snapshot")
	}
	promptTokens := info.GetStrictPromptTokens()
	rawCost, trace, err := billingexpr.RunExprByHashWithRequest(snapshot.ExprString, snapshot.ExprHash, billingexpr.TokenParams{
		P:   float64(promptTokens),
		C:   float64(completionTokens),
		Len: float64(promptTokens + completionTokens),
	}, *info.BillingRequestInput)
	if err != nil {
		return 0, err
	}
	_, quota, err := billingexpr.TokenPreConsumeQuota(rawCost, trace, snapshot.QuotaPerUnit, snapshot.PreConsumeMultiplier, snapshot.GroupRatio)
	return quota, err
}

// strictQuotaExplicitZero 判断请求是否显式写了 0 的输出上限（max_tokens 家族里没有任何正数）。
func strictQuotaExplicitZero(request any) bool {
	positive, explicit := false, false
	seen := func(value *uint) {
		if value == nil {
			return
		}
		if *value > 0 {
			positive = true
		} else {
			explicit = true
		}
	}
	switch req := request.(type) {
	case *dto.GeneralOpenAIRequest:
		seen(req.MaxTokens)
		seen(req.MaxCompletionTokens)
	case *dto.OpenAIResponsesRequest:
		seen(req.MaxOutputTokens)
	case *dto.ClaudeRequest:
		seen(req.MaxTokens)
		seen(req.MaxTokensToSample)
	case *dto.GeminiChatRequest:
		seen(req.GenerationConfig.MaxOutputTokens)
	}
	return explicit && !positive
}

// strictTieredAffordableTokens 在剩余余额内反推最大输出 token 数。表达式费用随输出只增不减，
// 二分查找；只保留确实落在预算内的取值，所以非单调表达式也不会放宽上限。
// 客户端已传上限且本身就在预算内时直接采用，省掉二分查找的表达式求值。
func strictTieredAffordableTokens(info *relaycommon.RelayInfo, requested int) (int, error) {
	budget := max(info.StrictTokenRemainQuota, 0)
	fits := func(tokens int) bool {
		quota, err := strictTieredQuota(info, tokens)
		return err == nil && quota <= budget
	}
	if requested > 0 && requested < strictQuotaMaxOutputTokens && fits(requested) {
		return requested, nil
	}
	if !fits(0) {
		return 0, nil
	}
	low, high := 0, strictQuotaMaxOutputTokens
	for low < high {
		mid := low + (high-low+1)/2
		if fits(mid) {
			low = mid
		} else {
			high = mid - 1
		}
	}
	return low, nil
}

// injectStrictMaxTokens 把输出上限写回请求 DTO 的 max_tokens 家族字段。
// 同一族里出现多个字段时一并收紧，避免只改其中一个而留下未受限的字段。
func injectStrictMaxTokens(request any, limit int) error {
	if limit <= 0 {
		return common.NewMessage("invalid strict token quota cap")
	}
	value := uint(limit)
	clamp := func(field **uint) {
		if *field != nil && **field > value {
			*field = lo.ToPtr(value)
		}
	}
	switch req := request.(type) {
	case *dto.GeneralOpenAIRequest:
		clamp(&req.MaxTokens)
		clamp(&req.MaxCompletionTokens)
		if req.MaxTokens == nil && req.MaxCompletionTokens == nil {
			req.MaxTokens = lo.ToPtr(value)
		}
	case *dto.OpenAIResponsesRequest:
		clamp(&req.MaxOutputTokens)
		if req.MaxOutputTokens == nil {
			req.MaxOutputTokens = lo.ToPtr(value)
		}
	case *dto.ClaudeRequest:
		clamp(&req.MaxTokens)
		clamp(&req.MaxTokensToSample)
		if req.MaxTokens == nil && req.MaxTokensToSample == nil {
			req.MaxTokens = lo.ToPtr(value)
		}
	case *dto.GeminiChatRequest:
		clamp(&req.GenerationConfig.MaxOutputTokens)
		if req.GenerationConfig.MaxOutputTokens == nil {
			req.GenerationConfig.MaxOutputTokens = lo.ToPtr(value)
		}
	default:
		return errStrictQuotaCapUnsupported
	}
	return nil
}
