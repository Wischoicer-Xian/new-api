package service

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/requestpatch"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

const directResponsesInputRejected = "direct_responses_input_rejected"

// CaptureDirectResponsesInput 在入口插件替换原始正文前仅记录否决结果。是否适用仍由预扣会话决定。
func CaptureDirectResponsesInput(c *gin.Context) {
	if c.GetHeader(directOperationHeader) == "" || common.GetContextKeyBool(c, constant.ContextKeyTokenStrictQuotaCap) {
		return
	}
	if !immediateResponsesInput(c) {
		c.Set(directResponsesInputRejected, true)
	}
}

// SupportsDirectGeneration 只判断本次入口是否为普通即时生成，预扣时尚未确定最终渠道。
func SupportsDirectGeneration(c *gin.Context, info *relaycommon.RelayInfo) bool {
	if info == nil || info.TaskRelayInfo != nil || info.TokenStrictQuotaCap || info.IsPlayground ||
		info.IsChannelTest || info.ClientWs != nil || c == nil || c.Request == nil || c.Request.URL == nil ||
		c.Request.Method != http.MethodPost || c.GetBool("responses_websocket_call") {
		return false
	}
	switch request := info.Request.(type) {
	case *dto.GeneralOpenAIRequest:
		return request != nil && c.Request.URL.Path == "/v1/chat/completions" &&
			info.RelayFormat == types.RelayFormatOpenAI && info.RelayMode == relayconstant.RelayModeChatCompletions
	case *dto.OpenAIResponsesRequest:
		// Responses 的 DTO 不保留 background，但透传时原始请求仍会带上该字段。
		return request != nil && c.Request.URL.Path == "/v1/responses" && info.RelayFormat == types.RelayFormatOpenAIResponses &&
			info.RelayMode == relayconstant.RelayModeResponses && !c.GetBool(directResponsesInputRejected) && immediateResponsesInput(c)
	default:
		return false
	}
}

func immediateResponsesInput(c *gin.Context) bool {
	if c.Request.Body == nil {
		return false
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return false
	}
	raw, err := storage.Bytes()
	return err == nil && immediateResponsesBody(raw)
}

// 只允许缺省或唯一的布尔值 false。逐项读取解码后的顶层键，避免首个值掩盖后续同名键。
func immediateResponsesBody(raw []byte) bool {
	if !ojson.ValidBytes(raw) {
		return false
	}
	root := ojson.GetBytesNoCopy(raw, "@this")
	if !root.IsObject() {
		return false
	}
	seen, valid := false, true
	root.ForEach(func(key, value ojson.Result) bool {
		if strings.EqualFold(key.String(), "background") {
			valid = !seen && value.Type == ojson.False
			seen = true
		}
		return valid
	})
	return valid
}

// ErrDirectRouteUnsupported 表示本地渠道否决，尚未向上游提交请求。
var ErrDirectRouteUnsupported = errors.New("unsupported direct generation route")

func unsupportedDirectRoute() *types.NewAPIError {
	return types.NewErrorWithStatusCode(ErrDirectRouteUnsupported, types.ErrorCodeInvalidRequest,
		http.StatusBadRequest, types.ErrOptionWithSkipRetry())
}

// ValidateDirectRoute 只放行已验证由共享 HTTP 发送层执行一次生成的渠道。
// 不使用默认适配器回退，未知渠道及可自行上传、轮询、重试或建立长连接的渠道均拒绝。
func ValidateDirectRoute(info *relaycommon.RelayInfo, channelType int) *types.NewAPIError {
	if operationSession(info) == nil {
		return nil
	}
	switch channelType {
	case constant.ChannelTypeOpenAI, constant.ChannelTypeAli, constant.ChannelTypeDeepSeek:
		return nil
	default:
		return unsupportedDirectRoute()
	}
}

// ValidateDirectHTTP 在渠道转换、参数覆盖、签名完成后检查即将发送的字节，包含从 Chat 转为 Responses 的请求。
func ValidateDirectHTTP(info *relaycommon.RelayInfo, req *http.Request) *types.NewAPIError {
	if operationSession(info) == nil {
		return nil
	}
	if err := ValidateDirectRoute(info, info.GetChannelType()); err != nil {
		return err
	}
	if req == nil || req.Method != http.MethodPost || req.Body == nil || req.URL == nil || req.URL.Host == "" ||
		(req.URL.Scheme != "https" && req.URL.Scheme != "http") {
		return unsupportedDirectRoute()
	}
	if info.RelayMode == relayconstant.RelayModeChatCompletions && strings.HasSuffix(req.URL.Path, "/chat/completions") {
		return nil
	}
	if info.RelayMode != relayconstant.RelayModeResponses || !strings.HasSuffix(req.URL.Path, "/responses") {
		return unsupportedDirectRoute()
	}

	// 只校验实际正文，不能假定可重放副本与第一次发送的内容一致。
	limit := requestpatch.MaxBodyBytes()
	raw, err := io.ReadAll(io.LimitReader(req.Body, limit+1))
	if err != nil || int64(len(raw)) > limit || (req.ContentLength > 0 && req.ContentLength != int64(len(raw))) ||
		!immediateResponsesBody(raw) {
		return unsupportedDirectRoute()
	}
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(raw))
	return nil
}
