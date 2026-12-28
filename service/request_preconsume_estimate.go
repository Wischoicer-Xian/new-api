package service

import (
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/pricing"
	"github.com/QuantumNous/new-api/relaykit/types"
	hosttypes "github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
)

// EstimateRequestPreConsume 按现行计费规则给一次请求定价，并把受限子 Key 的输出上限折进预扣额。
// 它只估算、不预占：真实预扣（relay.PrepareRequestBilling）与只读报价（ComputePreflightQuote 的
// 文本分支）都调它，两条路径因此共用同一份「定价 + 受限收紧」逻辑（#83 N1）。
//
// 免费模型不做受限收紧，返回的 quota 是 0。tiered 表达式在输出上限被收紧后按同一公式重算预扣。
// 错误原样返回：ErrStrictTokenQuotaInsufficient 表示受限子 Key 付不起输入加一个输出 token，
// 其余是定价或收紧失败。
func EstimateRequestPreConsume(c *gin.Context, info *relaycommon.RelayInfo, promptTokens int, meta *types.TokenCountMeta) (hosttypes.PriceData, int, error) {
	priceData, err := pricing.ModelPriceHelper(c, info, promptTokens, meta)
	if err != nil {
		return hosttypes.PriceData{}, 0, err
	}
	if priceData.FreeModel {
		return priceData, priceData.QuotaToPreConsume, nil
	}
	quota, recompute, err := ApplyStrictQuotaCap(info, meta, priceData.QuotaToPreConsume)
	if err != nil {
		return hosttypes.PriceData{}, 0, err
	}
	if recompute {
		// tiered 表达式：按收紧后的输出上限重算预扣与快照，公式与首次估算完全一致。
		priceData, err = pricing.ModelPriceHelper(c, info, promptTokens, meta)
		if err != nil {
			return hosttypes.PriceData{}, 0, err
		}
		quota = priceData.QuotaToPreConsume
	}
	return priceData, quota, nil
}
