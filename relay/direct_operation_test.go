package relay_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// upstreamRoundTripFunc 让测试观察真实发送层交给传输层的请求，无须打开网络连接。
type upstreamRoundTripFunc func(*http.Request) (*http.Response, error)

func (f upstreamRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// 仅替换本测试使用的 HTTP 客户端的传输层，保留实际适配器、签名前处理和计费流程。
func captureOperationRequest(t *testing.T, settings dto.ChannelSettings, send upstreamRoundTripFunc) {
	t.Helper()
	client, err := service.GetHttpClientWithProxySettings("", settings)
	require.NoError(t, err)
	previous := client.Transport
	client.Transport = send
	t.Cleanup(func() { client.Transport = previous })
}

func TestDoRequest_StripsInternalHeadersAtTransport(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req, err := http.NewRequest(http.MethodPost, "https://provider.invalid/v1/chat/completions", strings.NewReader("{}"))
	require.NoError(t, err)
	// 适配器可能直接赋值，绕过 http.Header 对大小写的规范化。
	req.Header["x-wischoicer-operation-ID"] = []string{"synthetic-op"}
	req.Header.Set("X-Wischoicer-Original-Request-Id", "synthetic-request")
	req.Header.Set("X-Trace-Id", "synthetic-trace")
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{}}
	info.ChannelSetting.HTTPProtocol = dto.HTTPProtocolHTTP1
	calls := 0
	captureOperationRequest(t, info.ChannelSetting, func(out *http.Request) (*http.Response, error) {
		calls++
		assert.Equal(t, http.Header{"X-Trace-Id": {"synthetic-trace"}}, out.Header)
		require.NotNil(t, out.GetBody, "普通账户保留原有请求体回卷能力")
		assert.NoError(t, out.Body.Close())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})

	resp, err := channel.DoRequest(c, req, info)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, 1, calls)
}

func newOperationAccount(t *testing.T, mode string) (*gorm.DB, model.Token) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	previousDB, previousDialect, previousRedis := model.DB, common.MainDatabaseType(), common.RedisEnabled
	model.DB, common.RedisEnabled = db, false
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		model.DB, common.RedisEnabled = previousDB, previousRedis
		common.SetMainDatabaseType(previousDialect)
		assert.NoError(t, pool.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.WischoicerIdentity{},
		&model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.WischoicerRechargeCredit{}))

	account := model.User{Id: 1, Username: "synthetic", Status: common.UserStatusEnabled, Quota: 100}
	token := model.Token{Id: 2, UserId: account.Id, Key: "synthetic-token", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100}
	identity := model.WischoicerIdentity{CloudID: "p:lcqa:0000000000000001", UserID: account.Id, TokenID: token.Id, QuotaWriteMode: mode}
	// 即时账户使用开户时的托管系统令牌。仅测试额度不足与退款的用例保留有限额样本。
	if mode == model.QuotaWriteDirect {
		account.Role, account.Group = common.RoleCommonUser, model.ManagedGroup
		token.Hidden = true
		require.NoError(t, db.Create(&model.DirectQuotaAccount{UserID: account.Id}).Error)
	}
	require.NoError(t, db.Create(&account).Error)
	require.NoError(t, db.Create(&token).Error)
	require.NoError(t, db.Create(&identity).Error)
	if mode == model.QuotaWriteDirect {
		_, actual, err := identity.Resolve(db)
		require.NoError(t, err)
		require.True(t, actual.Hidden)
		require.Equal(t, token.Id, actual.Id)
	}
	return db, token
}

func TestAdaptor_RequiresDirectOperationBeforeSending(t *testing.T) {
	const chat = `{"model":"synthetic-model","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://fixture.invalid/synthetic.png"}}]}]}`
	const responses = `{"model":"synthetic-model","input":"synthetic prompt","stream":true,"background":false}`
	for _, tc := range []struct {
		name, upstream  string
		channelType     int
		stream, revoked bool
	}{
		{name: "OpenAI 图文", channelType: constant.ChannelTypeOpenAI, upstream: "/v1/chat/completions"},
		{name: "阿里图文", channelType: constant.ChannelTypeAli, upstream: "/compatible-mode/v1/chat/completions"},
		{name: "DeepSeek 图文", channelType: constant.ChannelTypeDeepSeek, upstream: "/v1/chat/completions"},
		{name: "OpenAI 流式", channelType: constant.ChannelTypeOpenAI, upstream: "/v1/responses", stream: true},
		{name: "阿里流式", channelType: constant.ChannelTypeAli, upstream: "/compatible-mode/v1/responses", stream: true},
		{name: "DeepSeek 流式", channelType: constant.ChannelTypeDeepSeek, upstream: "/responses", stream: true},
		{name: "预扣后撤销令牌", channelType: constant.ChannelTypeOpenAI, stream: true, revoked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, token := newOperationAccount(t, model.QuotaWriteDirect)
			require.NoError(t, db.Model(&token).Updates(map[string]any{"unlimited_quota": true, "remain_quota": 0}).Error)
			require.NoError(t, db.First(&token, token.Id).Error)
			require.True(t, token.UnlimitedQuota)
			require.Zero(t, token.RemainQuota)
			path, body, format := "/v1/chat/completions", chat, types.RelayFormatOpenAI
			if tc.stream {
				path, body, format = "/v1/responses", responses, types.RelayFormatOpenAIResponses
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			operationID := strings.Repeat("a", 64)
			c.Request.Header.Set("X-Wischoicer-Operation-Id", operationID)
			c.Request.Header.Set("X-Wischoicer-Original-Request-Id", "synthetic-original")
			c.Request.Header.Set("X-Trace-Id", "synthetic-trace")
			c.Request.Header.Set("Content-Type", "application/json")
			request, err := helper.GetAndValidateRequest(c, format)
			require.NoError(t, err)
			info := &relaycommon.RelayInfo{
				RequestId: "synthetic-adaptor", RequestURLPath: path, UserId: token.UserId, TokenId: token.Id, TokenKey: token.Key,
				OriginModelName: "synthetic-model", Request: request, RelayMode: relayconstant.Path2RelayMode(path), RelayFormat: format,
				IsStream: tc.stream, DisablePing: true, ChannelMeta: &relaycommon.ChannelMeta{
					ChannelId: 42, ChannelType: tc.channelType, ChannelBaseUrl: "https://provider.invalid",
					HeadersOverride: map[string]any{"*": ""},
				},
			}
			info.ChannelSetting.HTTPProtocol = dto.HTTPProtocolHTTP1
			info.UserSetting.BillingPreference = "wallet_only"
			require.Nil(t, service.PreConsumeBilling(c, 5, info))
			require.Nil(t, service.ValidateDirectRoute(info, tc.channelType))
			apiType, known := common.ChannelType2APIType(tc.channelType)
			require.True(t, known)
			adaptor := relay.GetAdaptor(apiType)
			require.NotNil(t, adaptor)
			adaptor.Init(info)

			// 在预扣之后撤销令牌，模拟发出前执行权失效。
			if tc.revoked {
				require.NoError(t, db.Model(&token).Update("status", common.TokenStatusDisabled).Error)
			}

			calls := 0
			captureOperationRequest(t, info.ChannelSetting, func(out *http.Request) (*http.Response, error) {
				calls++
				assert.Equal(t, tc.upstream, out.URL.Path)
				assert.Equal(t, "synthetic-trace", out.Header.Get("X-Trace-Id"))
				assert.Empty(t, out.Header.Values("X-Wischoicer-Operation-Id"))
				assert.Empty(t, out.Header.Values("X-Wischoicer-Original-Request-Id"))
				var operation model.DirectOperation
				require.NoError(t, db.Where("request_id = ?", info.RequestId).Take(&operation).Error)
				assert.Equal(t, model.DirectSending, operation.State)
				assert.Equal(t, info.ChannelId, operation.ChannelID)
				assert.Nil(t, out.GetBody, "发送权一旦取得就停止请求体重放")
				wire, err := io.ReadAll(out.Body)
				require.NoError(t, err)
				assert.Equal(t, body, string(wire))
				assert.NoError(t, out.Body.Close())
				if tc.stream {
					// 模拟已发出请求但未接到厂商响应的情况。
					return nil, io.ErrUnexpectedEOF
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})
			send := func() (any, error) {
				return adaptor.DoRequest(c, info, strings.NewReader(body))
			}

			if !tc.stream {
				// 本地构造失败不能消耗执行权，修正后仍可进行第一次实际发送。
				info.HeadersOverride["re:("] = ""
				_, err := send()
				require.Error(t, err)
				assert.False(t, service.DirectOperationStarted(info))
				assert.Zero(t, calls)
				delete(info.HeadersOverride, "re:(")
			}

			resp, err := send()
			var apiErr *types.NewAPIError
			if tc.revoked {
				require.Nil(t, resp)
				require.ErrorAs(t, err, &apiErr)
				assert.True(t, types.IsSkipRetryError(apiErr))
				var operation model.DirectOperation
				require.NoError(t, db.Where("request_id = ?", info.RequestId).Take(&operation).Error)
				assert.NotEqual(t, model.DirectSending, operation.State)
				assert.Zero(t, calls)
				return
			}
			if tc.stream {
				require.Nil(t, resp)
				require.ErrorAs(t, err, &apiErr)
				assert.Equal(t, types.ErrorCodeDoRequestFailed, apiErr.GetErrorCode())
			} else {
				require.NoError(t, err)
				require.NotNil(t, resp)
				response, ok := resp.(*http.Response)
				require.True(t, ok)
				assert.Equal(t, http.StatusOK, response.StatusCode)
				require.NoError(t, response.Body.Close())
			}
			assert.True(t, service.DirectOperationStarted(info))
			resp, err = send()
			require.Nil(t, resp)
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, http.StatusConflict, apiErr.StatusCode)
			assert.True(t, types.IsSkipRetryError(apiErr))
			assert.Equal(t, 1, calls)
		})
	}
}

func newDirectResponsesRequest(t *testing.T, token model.Token, settings dto.ChannelSettings, requestID string) (*gin.Context, *httptest.ResponseRecorder) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"synthetic-model","input":"synthetic prompt","stream":true}`))
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("X-Wischoicer-Operation-Id", strings.Repeat("e", 64))
	c.Request.Header.Set("X-Wischoicer-Original-Request-Id", "synthetic-original")
	c.Request.Header.Set("X-Trace-Id", "synthetic-trace")
	c.Set(common.RequestIdKey, requestID)
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "synthetic-model")
	common.SetContextKey(c, constant.ContextKeyUserId, token.UserId)
	common.SetContextKey(c, constant.ContextKeyTokenId, token.Id)
	common.SetContextKey(c, constant.ContextKeyTokenKey, token.Key)
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: "wallet_only", AcceptUnsetRatioModel: true})
	common.SetContextKey(c, constant.ContextKeyChannelId, 42)
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://provider.invalid")
	common.SetContextKey(c, constant.ContextKeyChannelSetting, settings)
	common.SetContextKey(c, constant.ContextKeyChannelHeaderOverride, map[string]any{"*": ""})
	common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"operations": []any{
		map[string]any{"mode": "copy_header", "from": "X-Wischoicer-Operation-Id", "to": "X-Copied"},
		map[string]any{"mode": "move_header", "from": "X-Wischoicer-Original-Request-Id", "to": "X-Moved"},
		map[string]any{"mode": "copy_header", "from": "X-Trace-Id", "to": "X-Copied-Trace"},
	}})
	return c, rec
}

func TestRelay_StopsAfterDirectOperationStarts(t *testing.T) {
	require.NoError(t, i18n.Init())
	db, token := newOperationAccount(t, model.QuotaWriteDirect)
	oldRetries, oldCount, oldLogs := common.RetryTimes, constant.CountToken, constant.ErrorLogEnabled
	common.RetryTimes, constant.CountToken, constant.ErrorLogEnabled = 2, false, false
	t.Cleanup(func() {
		common.RetryTimes, constant.CountToken, constant.ErrorLogEnabled = oldRetries, oldCount, oldLogs
	})

	settings := dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1}
	c, rec := newDirectResponsesRequest(t, token, settings, "synthetic-request")
	calls := 0
	captureOperationRequest(t, settings, func(out *http.Request) (*http.Response, error) {
		calls++
		defer out.Body.Close()
		assert.Empty(t, out.Header.Values("X-Wischoicer-Operation-Id"))
		assert.Empty(t, out.Header.Values("X-Wischoicer-Original-Request-Id"))
		assert.Empty(t, out.Header.Values("X-Copied"))
		assert.Empty(t, out.Header.Values("X-Moved"))
		assert.Equal(t, "synthetic-trace", out.Header.Get("X-Copied-Trace"))
		// 上游响应可重试状态，验证控制器不再选新渠道。
		return &http.Response{
			StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"error":{"message":"synthetic unavailable","type":"upstream_error"}}`)),
		}, nil
	})
	controller.Relay(c, types.RelayFormatOpenAIResponses)

	assert.Equal(t, 1, calls, rec.Body.String())
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	assert.Equal(t, 1, service.RequestPolicy(c).Attempts)
	events := service.RequestPolicy(c).Events()
	require.NotEmpty(t, events)
	assert.Equal(t, "stop", events[len(events)-1].Decision.Action)
	for _, event := range events {
		assert.NotEqual(t, "retry", event.Decision.Action)
	}
	var operation model.DirectOperation
	require.NoError(t, db.Where("request_id = ?", "synthetic-request").Take(&operation).Error)
	assert.Equal(t, model.DirectReview, operation.State)

	// 客户端以相同操作号重新入站时只能取得原请求号，不能把自报的原请求号留给厂商。
	replay, replayRec := newDirectResponsesRequest(t, token, settings, "synthetic-replay")
	controller.Relay(replay, types.RelayFormatOpenAIResponses)
	assert.Equal(t, http.StatusConflict, replayRec.Code, replayRec.Body.String())
	assert.Equal(t, "synthetic-request", replayRec.Header().Get("X-Wischoicer-Original-Request-Id"))
	assert.Zero(t, service.RequestPolicy(replay).Attempts)
	assert.Equal(t, 1, calls)
}

func TestDirectGeneration_RejectsUnverifiedEntrypoints(t *testing.T) {
	for _, tc := range []struct {
		path    string
		format  types.RelayFormat
		request dto.Request
	}{
		{"/v1/responses/compact", types.RelayFormatOpenAIResponsesCompaction, &dto.OpenAIResponsesCompactionRequest{}},
		{"/v1/messages", types.RelayFormatClaude, &dto.ClaudeRequest{}},
		{"/v1/completions", types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{}},
		{"/v1/embeddings", types.RelayFormatEmbedding, &dto.EmbeddingRequest{}},
		{"/v1/audio/transcriptions", types.RelayFormatOpenAIAudio, &dto.AudioRequest{}},
		{"/v1/realtime", types.RelayFormatOpenAIRealtime, &dto.BaseRequest{}},
		{"/v1beta/models/synthetic:generateContent", types.RelayFormatGemini, &dto.GeminiChatRequest{}},
		{"/v1/unknown", "", nil},
		{"/v1/responses/other", types.RelayFormatOpenAIResponses, &dto.OpenAIResponsesRequest{}},
		{"/v1/chat/completions", types.RelayFormatOpenAI, nil},
	} {
		t.Run(tc.path, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("{}"))
			info := &relaycommon.RelayInfo{
				Request: tc.request, RelayFormat: tc.format, RelayMode: relayconstant.Path2RelayMode(tc.path),
			}
			assert.False(t, service.SupportsDirectGeneration(c, info))
		})
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader("{}"))
	info := relaycommon.GenRelayInfoResponses(c, &dto.OpenAIResponsesRequest{})
	c.Set("responses_websocket_call", true)
	assert.False(t, service.SupportsDirectGeneration(c, info))
	c.Set("responses_websocket_call", false)
	c.Request.Method = http.MethodGet
	assert.False(t, service.SupportsDirectGeneration(c, info))
}

func TestDirectResponses_RejectsAmbiguousBackgroundBeforeReservation(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		allow        bool
	}{
		{"同步", `"background":false`, true},
		{"嵌套字段与生成方式无关", `"metadata":{"background":true}`, true},
		{"后台执行", `"background":true`, false},
		{"非法字符串", `"background":"false"`, false},
		{"空值", `"background":null`, false},
		{"先假后真", `"background":false,"background":true`, false},
		{"先真后假", `"background":true,"background":false`, false},
		{"重复同值", `"background":false,"background":false`, false},
		{"转义重复键", `"background":false,"back\u0067round":true`, false},
		{"大小写重复键", `"Background":true,"background":false`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			raw := `{"model":"synthetic-model","input":"synthetic",` + tc.fields + "}"
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Request.Header.Set("X-Wischoicer-Operation-Id", strings.Repeat("a", 64))
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			request, err := helper.GetAndValidateResponsesRequest(c)
			require.NoError(t, err)
			info := relaycommon.GenRelayInfoResponses(c, request)
			assert.Equal(t, tc.allow, service.SupportsDirectGeneration(c, info))
			service.CaptureDirectResponsesInput(c)
			// 入口插件即使重写成安全正文，也不能抹掉原始请求中相互矛盾的后台标识。
			common.CleanupBodyStorage(c)
			c.Request.Body = io.NopCloser(strings.NewReader(`{"model":"synthetic-model","input":"synthetic"}`))
			c.Request.ContentLength = -1
			assert.Equal(t, tc.allow, service.SupportsDirectGeneration(c, info))
		})
	}
}

func TestDirectResponses_PassthroughChecksOriginalBody(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, tc := range []struct {
		name, fields string
		wantCalls    int
	}{
		{"允许同步透传", `"background":false`, 1},
		{"拒绝后台透传", `"background":true`, 0},
		{"拒绝转义重复键透传", `"background":false,"back\u0067round":true`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, token := newOperationAccount(t, model.QuotaWriteDirect)
			settings := dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1, PassThroughBodyEnabled: true}
			c, rec := newDirectResponsesRequest(t, token, settings, "synthetic-passthrough")
			raw := `{"model":"synthetic-model","input":"synthetic","stream":true,` + tc.fields + "}"
			c.Request.Body = io.NopCloser(strings.NewReader(raw))
			c.Request.ContentLength = int64(len(raw))
			calls := 0
			captureOperationRequest(t, settings, func(out *http.Request) (*http.Response, error) {
				calls++
				defer out.Body.Close()
				wire, err := io.ReadAll(out.Body)
				require.NoError(t, err)
				assert.Equal(t, raw, string(wire))
				return nil, io.ErrUnexpectedEOF
			})
			controller.Relay(c, types.RelayFormatOpenAIResponses)
			assert.Equal(t, tc.wantCalls, calls, rec.Body.String())
			var operations int64
			require.NoError(t, db.Model(&model.DirectOperation{}).Count(&operations).Error)
			assert.EqualValues(t, tc.wantCalls, operations)
			if tc.wantCalls == 0 {
				assert.Equal(t, http.StatusBadRequest, rec.Code)
				assert.Zero(t, service.RequestPolicy(c).Attempts)
			}
		})
	}
}

func TestRelay_RejectsUnverifiedChannelsAndBackgroundOverridesBeforeSending(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, tc := range []struct {
		name        string
		channelType int
		override    bool
	}{
		{"未知渠道", 99999, false}, {"SDK", constant.ChannelTypeAws, false},
		{"讯飞长连接", constant.ChannelTypeXunfei, false}, {"插件", constant.ChannelTypeTaskPlugin, false},
		{"多阶段轮询", constant.ChannelTypeCoze, false}, {"先上传", constant.ChannelTypeDify, false},
		{"Replicate", constant.ChannelTypeReplicate, false}, {"自定义", constant.ChannelTypeAdvancedCustom, false},
		{"Azure", constant.ChannelTypeAzure, false}, {"OpenRouter", constant.ChannelTypeOpenRouter, false},
		{"Gemini", constant.ChannelTypeGemini, false}, {"Anthropic", constant.ChannelTypeAnthropic, false},
		{"参数覆盖打开后台", constant.ChannelTypeOpenAI, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, token := newOperationAccount(t, model.QuotaWriteDirect)
			settings := dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1}
			c, rec := newDirectResponsesRequest(t, token, settings, "synthetic-denied")
			common.SetContextKey(c, constant.ContextKeyChannelType, tc.channelType)
			if tc.override {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{
					"operations": []any{map[string]any{"mode": "set", "path": "background", "value": true}},
				})
			}
			calls := 0
			captureOperationRequest(t, settings, func(r *http.Request) (*http.Response, error) {
				calls++
				_ = r.Body.Close()
				return nil, io.ErrUnexpectedEOF
			})
			controller.Relay(c, types.RelayFormatOpenAIResponses)
			assert.Zero(t, calls)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, 1, service.RequestPolicy(c).Attempts)
			var op model.DirectOperation
			require.NoError(t, db.Where("request_id = ?", "synthetic-denied").Take(&op).Error)
			assert.Equal(t, model.DirectRefunded, op.State)
			assert.Zero(t, op.ChannelID)
		})
	}
}

func newReservedResponses(t *testing.T) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	_, token := newOperationAccount(t, model.QuotaWriteDirect)
	c, _ := newDirectResponsesRequest(t, token, dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1}, "synthetic-reserved")
	request, err := helper.GetAndValidateResponsesRequest(c)
	require.NoError(t, err)
	info := relaycommon.GenRelayInfoResponses(c, request)
	info.InitChannelMeta(c)
	require.Nil(t, service.PreConsumeBilling(c, 5, info))
	return c, info
}

func TestInheritedAccount_KeepsNonTargetGenerationRoutes(t *testing.T) {
	db, token := newOperationAccount(t, model.QuotaWriteInherit)
	// 继承账户归属检查需要确认没有直接账户和转写记录，只在本用例的内存库建空表。
	require.NoError(t, db.AutoMigrate(&model.DirectQuotaAccount{}, &model.ASRGroup{}))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	const body = `{"model":"synthetic-model","messages":[{"role":"user","content":"synthetic"}],"max_tokens":16}`
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	request, err := helper.GetAndValidateClaudeRequest(c)
	require.NoError(t, err)
	info := relaycommon.GenRelayInfoClaude(c, request)
	info.UserId, info.TokenId, info.TokenKey = token.UserId, token.Id, token.Key
	info.UserSetting.BillingPreference = "wallet_only"
	info.ChannelMeta = &relaycommon.ChannelMeta{
		ChannelId: 42, ChannelType: constant.ChannelTypeAnthropic, ChannelBaseUrl: "https://provider.invalid",
		ChannelSetting: dto.ChannelSettings{HTTPProtocol: dto.HTTPProtocolHTTP1},
	}
	require.False(t, service.SupportsDirectGeneration(c, info))
	require.Nil(t, service.PreConsumeBilling(c, 0, info))
	require.Nil(t, service.ValidateDirectRoute(info, info.ChannelType))
	calls := 0
	captureOperationRequest(t, info.ChannelSetting, func(out *http.Request) (*http.Response, error) {
		calls++
		defer out.Body.Close()
		assert.Equal(t, "/v1/messages", out.URL.Path)
		assert.NotNil(t, out.GetBody)
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	adaptor := relay.GetAdaptor(constant.APITypeAnthropic)
	adaptor.Init(info)
	for range 2 {
		resp, err := adaptor.DoRequest(c, info, strings.NewReader(body))
		require.NoError(t, err)
		require.NoError(t, resp.(*http.Response).Body.Close())
	}
	assert.Equal(t, 2, calls)
	assert.False(t, service.DirectOperationStarted(info))
	var count int64
	require.NoError(t, db.Model(&model.DirectOperation{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestDirectResponses_ChecksActualBodyBeforeSending(t *testing.T) {
	c, info := newReservedResponses(t)
	calls := 0
	captureOperationRequest(t, info.ChannelSetting, func(out *http.Request) (*http.Response, error) {
		calls++
		_ = out.Body.Close()
		return nil, io.ErrUnexpectedEOF
	})
	for _, raw := range []string{`{"background":true}`, `{"background":false,"background":true}`, `{"background":false}{}`} {
		req, err := http.NewRequest(http.MethodPost, "https://provider.invalid/v1/responses", strings.NewReader(raw))
		require.NoError(t, err)
		// 重放副本与实际正文不一致时，必须以本次真正要发送的正文为准。
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("{}")), nil }
		_, err = channel.DoRequest(c, req, info)
		require.ErrorIs(t, err, service.ErrDirectRouteUnsupported)
		assert.False(t, service.DirectOperationStarted(info))
	}
	assert.Zero(t, calls)
}

func TestDirectHTTP_RefundsOnlyProvenUnsentHandshake(t *testing.T) {
	for _, tc := range []struct {
		name     string
		simulate func(*httptrace.ClientTrace, error)
		readBody bool
		refund   bool
	}{
		{name: "首次握手失败", refund: true},
		{name: "仅有超时文本", simulate: func(*httptrace.ClientTrace, error) {}},
		{name: "复用过连接", simulate: func(trace *httptrace.ClientTrace, err error) {
			trace.GotConn(httptrace.GotConnInfo{Reused: true})
			trace.TLSHandshakeDone(tls.ConnectionState{}, err)
		}},
		{name: "部分写入", simulate: func(trace *httptrace.ClientTrace, err error) {
			trace.WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrShortWrite})
			trace.TLSHandshakeDone(tls.ConnectionState{}, err)
		}},
		{name: "传输层已读正文但没有写入回调", readBody: true, simulate: func(trace *httptrace.ClientTrace, err error) {
			trace.TLSHandshakeDone(tls.ConnectionState{}, err)
		}},
		{name: "已收到响应", simulate: func(trace *httptrace.ClientTrace, err error) {
			trace.GotFirstResponseByte()
			trace.TLSHandshakeDone(tls.ConnectionState{}, err)
		}},
		{name: "非本次报错", simulate: func(trace *httptrace.ClientTrace, _ error) {
			trace.TLSHandshakeDone(tls.ConnectionState{}, io.ErrUnexpectedEOF)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, info := newReservedResponses(t)
			captureOperationRequest(t, info.ChannelSetting, func(out *http.Request) (*http.Response, error) {
				if tc.simulate == nil {
					// 只用内存管道让标准库真实走到 TLS 握手，另一端在收到任何 HTTP 请求之前关闭。
					transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
						client, peer := net.Pipe()
						_ = peer.Close()
						return client, nil
					}}
					return transport.RoundTrip(out)
				}
				defer out.Body.Close()
				trace := httptrace.ContextClientTrace(out.Context())
				require.NotNil(t, trace)
				if tc.readBody {
					_, err := io.ReadFull(out.Body, make([]byte, 1))
					require.NoError(t, err)
				}
				err := errors.New("net/http: TLS handshake timeout")
				tc.simulate(trace, err)
				return nil, err
			})
			req, err := http.NewRequest(http.MethodPost, "https://provider.invalid/v1/responses", strings.NewReader(`{"input":"synthetic"}`))
			require.NoError(t, err)
			_, err = channel.DoRequest(c, req, info)
			require.Error(t, err)
			require.True(t, service.DirectOperationStarted(info))
			apiErr := types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
			relay.RefundFailedRequestBilling(c, info, apiErr)
			var op model.DirectOperation
			require.NoError(t, model.DB.Where("request_id = ?", info.RequestId).Take(&op).Error)
			var token model.Token
			require.NoError(t, model.DB.First(&token, info.TokenId).Error)
			if tc.refund {
				assert.Equal(t, model.DirectRefunded, op.State)
				assert.Equal(t, "not_sent", op.Disposition)
				assert.Equal(t, 100, token.RemainQuota)
			} else {
				assert.Equal(t, model.DirectReview, op.State)
				assert.Empty(t, op.Disposition)
				assert.Equal(t, 100-op.Reserved, token.RemainQuota)
			}
		})
	}
}
