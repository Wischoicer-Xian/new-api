package relay

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// strictPassthroughRequestBody 给受限子 Key 的透传请求体收紧 max_tokens 家族字段，
// 让原始字节流路径与改写 DTO 路径执行同一个输出上限；非受限 Key 原样透传。
func strictPassthroughRequestBody(c *gin.Context, info *relaycommon.RelayInfo, storage common.BodyStorage) (common.ReplayableBody, *types.NewAPIError) {
	if !info.TokenStrictQuotaCap || info.StrictMaxOutputTokens <= 0 {
		return common.NewReplayableBodyReader(storage), nil
	}
	body, err := storage.Bytes()
	if err != nil {
		return nil, types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	patched, err := relaycommon.PatchStrictPassthroughMaxTokens(body, info.RelayFormat, info.StrictMaxOutputTokens,
		dto.GetOpenAIChatCapabilities(info.UpstreamModelName, info.ReasoningEffort).UseMaxCompletionTokens)
	if err != nil {
		return nil, types.NewErrorWithStatusCode(err, types.ErrorCodeConvertRequestFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	return relaycommon.NewStaticReplayableBody(patched), nil
}
