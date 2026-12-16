package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// PR-B 回归：受限子 Key 未传 max_tokens 时按剩余余额反推并注入上限；
// 已传的过大值被夹到可支付上限；普通 Key 的 DTO 完全不变。
func TestApplyStrictQuotaCap_InjectsAndClampsMaxTokens(t *testing.T) {
	price := hosttypes.PriceData{
		ModelRatio:      1,
		CompletionRatio: 2,
		GroupRatioInfo:  hosttypes.GroupRatioInfo{GroupRatio: 1},
	}
	const strictCap = 1000
	meta := &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer}
	request := &dto.GeneralOpenAIRequest{}
	info := &relaycommon.RelayInfo{
		Request: request, TokenStrictQuotaCap: true,
		PriceData: price, StrictTokenRemainQuota: strictCap,
	}
	quota, err := ApplyStrictQuotaCap(info, meta, price.QuotaToPreConsume)
	require.NoError(t, err)
	assert.Equal(t, 500, meta.MaxTokens, "余额 1000 / 每 token 2 = 500")
	require.NotNil(t, request.MaxTokens)
	assert.Equal(t, uint(500), *request.MaxTokens)
	assert.Equal(t, strictCap, quota, "预扣覆盖最大可能费用")

	request = &dto.GeneralOpenAIRequest{MaxTokens: lo.ToPtr(uint(900))}
	info = &relaycommon.RelayInfo{
		Request: request, TokenStrictQuotaCap: true,
		PriceData: price, StrictTokenRemainQuota: strictCap,
	}
	meta = &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer}
	_, err = ApplyStrictQuotaCap(info, meta, price.QuotaToPreConsume)
	require.NoError(t, err)
	assert.Equal(t, 500, meta.MaxTokens)
	assert.Equal(t, uint(500), *request.MaxTokens)

	plain := &dto.GeneralOpenAIRequest{}
	info = &relaycommon.RelayInfo{Request: plain, PriceData: price}
	_, err = ApplyStrictQuotaCap(info, meta, price.QuotaToPreConsume)
	require.NoError(t, err)
	assert.Nil(t, plain.MaxTokens, "非受限 Key 不注入上限")
}

// 倍率/分组倍率与 tiered 的口径都只按余额反推，不使用明文 Key。
func TestApplyStrictQuotaCap_UsesOutputCostAndPromptReserve(t *testing.T) {
	price := hosttypes.PriceData{
		ModelRatio:      2,
		CompletionRatio: 3,
		GroupRatioInfo:  hosttypes.GroupRatioInfo{GroupRatio: 2},
	}
	meta := &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer}
	request := &dto.ClaudeRequest{}
	info := &relaycommon.RelayInfo{
		Request: request, TokenStrictQuotaCap: true,
		PriceData: price, StrictTokenRemainQuota: 1200,
	}
	info.SetStrictPromptTokens(25)
	quota, err := ApplyStrictQuotaCap(info, meta, price.QuotaToPreConsume)
	require.NoError(t, err)
	// 每 token 输出成本 ceil(2*3*2)=12；反推 100 token，prompt 25*2*2=100，合计 1300 上限内。
	assert.Equal(t, 100, meta.MaxTokens)
	require.NotNil(t, request.MaxTokens)
	assert.Equal(t, uint(100), *request.MaxTokens)
	assert.Equal(t, common.QuotaFromFloat(float64(25)*2*2+float64(100)*3*2*2), quota)
}
