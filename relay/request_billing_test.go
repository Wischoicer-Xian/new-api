package relay

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stream the upstream ends without a single event is refunded only on a
// channel that does not charge such failures, and it is logged even with
// error logs off.
func TestWaiveEmptyStreamFailure(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.Log{}, &model.User{}))
	previousLogDB, previousRedis := model.LOG_DB, common.RedisEnabled
	previousErrorLog, previousTimeout := constant.ErrorLogEnabled, constant.StreamingTimeout
	model.LOG_DB, common.RedisEnabled = database, false
	constant.ErrorLogEnabled, constant.StreamingTimeout = false, 30
	t.Cleanup(func() {
		model.LOG_DB, common.RedisEnabled = previousLogDB, previousRedis
		constant.ErrorLogEnabled, constant.StreamingTimeout = previousErrorLog, previousTimeout
	})

	stream := func(body string, noCharge bool) (*gin.Context, *relaycommon.RelayInfo) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := &relaycommon.RelayInfo{IsStream: true, DisablePing: true, ChannelMeta: &relaycommon.ChannelMeta{}}
		info.ChannelSetting.NoChargeEmptyFailure = noCharge
		helper.StreamScannerHandler(c, &http.Response{Body: io.NopCloser(strings.NewReader(body))}, info, func(string, *helper.StreamResult) {})
		return c, info
	}

	t.Run("no-charge channel fails with the upstream message and logs it", func(t *testing.T) {
		c, info := stream(`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`+"\n", true)

		apiErr := WaiveEmptyStreamFailure(c, info)

		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
		assert.Equal(t, types.ErrorCodeEmptyResponse, apiErr.GetErrorCode())
		assert.Contains(t, apiErr.Error(), "Overloaded")
		assert.False(t, types.IsSkipRetryError(apiErr), "nothing reached the client, so another channel may answer")
		service.RecordRelayErrorLog(c, 1, apiErr, info)
		var log model.Log
		require.NoError(t, database.Where("type = ?", model.LogTypeError).Last(&log).Error)
		var other map[string]any
		require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
		assert.Equal(t, true, other["empty_failure"])
	})

	t.Run("charging channel settles as before with the log marked", func(t *testing.T) {
		c, info := stream("", false)

		assert.Nil(t, WaiveEmptyStreamFailure(c, info))
		other := service.GenerateTextOtherInfo(c, info, 1, 1, 1, 0, 0, 0, 1).Snapshot()
		assert.Equal(t, true, other["empty_failure"])
		assert.Equal(t, "error", other["stream_status"].(map[string]any)["status"])
	})

	t.Run("stream with an event is charged", func(t *testing.T) {
		c, info := stream("data: {\"type\":\"message_start\"}\n", true)

		assert.Nil(t, WaiveEmptyStreamFailure(c, info))
	})

	t.Run("final chunk already sent to the client stops retries", func(t *testing.T) {
		c, info := stream("", true)
		helper.Done(c)

		apiErr := WaiveEmptyStreamFailure(c, info)

		require.NotNil(t, apiErr)
		assert.True(t, types.IsSkipRetryError(apiErr))
	})
}

// R1 回归（阻断 5）：受限子 Key 调用 tiered 表达式模型且未传 max_tokens 时，
// 整条计费入口按余额反推输出上限、注入 DTO，并按收紧后的上限重算预扣与快照。
func TestPrepareRequestBillingStrictCapTieredModelStaysWithinBalance(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.User{}, &model.Token{}, &model.TokenQuotaHold{}))
	previousRedis, previousCountToken := common.RedisEnabled, constant.CountToken
	common.RedisEnabled, constant.CountToken = false, false
	t.Cleanup(func() {
		common.RedisEnabled, constant.CountToken = previousRedis, previousCountToken
	})

	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(saved)) })
	// 输入单价 2、输出单价 10（$/1M tokens）；请求 token 估算关闭时输入为 0，输出每 token 5 个内部额度单位。
	// 表达式写进 JSON 配置，内部双引号按 JSON 转义。
	const expr = `tier(\"default\", p * 2 + c * 10)`
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": `{"strict-tiered-model":"tiered_expr"}`,
		"billing_setting.billing_expr": `{"strict-tiered-model":"` + expr + `"}`,
	}))
	var configured string
	require.NoError(t, common.UnmarshalJsonStr(`"`+expr+`"`, &configured))
	assert.Equal(t, `tier("default", p * 2 + c * 10)`, configured)

	const userID, remain = 7101, 7500
	require.NoError(t, database.Create(&model.User{
		Id: userID, Username: "strict-tiered-user", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, Quota: 1_000_000, AffCode: "AFF7101",
	}).Error)
	require.NoError(t, database.Create(&model.Token{
		Id: 7101, UserId: userID, Key: "strict-tiered-key", Status: common.TokenStatusEnabled, ExpiredTime: -1,
		RemainQuota: remain, StrictQuotaCap: true,
	}).Error)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set("group", "default")
	request := &dto.GeneralOpenAIRequest{Model: "strict-tiered-model", Messages: []dto.Message{{Role: "user", Content: "hello"}}}
	info := &relaycommon.RelayInfo{
		OriginModelName: "strict-tiered-model", UserGroup: "default", UsingGroup: "default",
		UserId: userID, TokenId: 7101, TokenKey: "strict-tiered-key",
		TokenStrictQuotaCap: true, StrictTokenRemainQuota: remain, RequestId: "req:strict-tiered-1",
		UserSetting: dto.UserSetting{BillingPreference: "wallet_only"},
	}
	info.Request = request

	if apiErr := PrepareRequestBilling(c, info); apiErr != nil {
		require.FailNow(t, "PrepareRequestBilling failed", apiErr.Error())
	}

	require.NotNil(t, request.MaxTokens)
	assert.Equal(t, uint(1500), *request.MaxTokens, "7500 余额按输出单价 5 反推 1500 token")
	assert.Equal(t, 1500, info.StrictMaxOutputTokens)
	require.NotNil(t, info.TieredBillingSnapshot)
	assert.Equal(t, 1500, info.TieredBillingSnapshot.EstimatedCompletionTokens, "快照按收紧后的上限重算")
	assert.Equal(t, 7500, info.PriceData.QuotaToPreConsume, "重算后的预扣恰好覆盖最大可能费用")
	assert.LessOrEqual(t, info.PriceData.QuotaToPreConsume, remain)
	var tokenRemain int
	require.NoError(t, database.Model(&model.Token{}).Where("id = ?", 7101).Select("remain_quota").Scan(&tokenRemain).Error)
	assert.Equal(t, remain-info.PriceData.QuotaToPreConsume, tokenRemain, "子 Key 实际预扣与重算后的估算一致")
	summary, err := model.GetTokenQuotaInFlight(userID, 7101)
	require.NoError(t, err)
	assert.Equal(t, info.PriceData.QuotaToPreConsume, summary.InFlightQuota)
}

// #83 N1 防漂移：同一份 chat 请求体分别走真实的 PrepareRequestBilling 与只读报价
// （service.ComputePreflightQuote 的文本分支），预扣额与 prompt token 数必须相等，受限子 Key
// 最终生效的输出上限也必须相等。覆盖比率、按次、tiered 表达式 × 受限、非受限，以及 token 估算开关的开与关。
// 报价先于真实预扣执行，它读到的余额与真实路径随后看到的一样。
func TestPrepareRequestBillingMatchesTextQuote(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.User{}, &model.Token{}, &model.TokenQuotaHold{}, &model.UserSubscription{}))
	previousRedis, previousBatch := common.RedisEnabled, common.BatchUpdateEnabled
	common.RedisEnabled, common.BatchUpdateEnabled = false, false
	previousCountToken := constant.CountToken
	t.Cleanup(func() {
		common.RedisEnabled, common.BatchUpdateEnabled = previousRedis, previousBatch
		constant.CountToken = previousCountToken
	})
	// 列别名（commonGroupCol 等）正常由 model.InitDB 初始化；报价读用户分组与设置要用到。
	model.InitCol()

	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	savedPrice, savedRatio, savedCompletion := ratio_setting.ModelPrice2JSONString(), ratio_setting.ModelRatio2JSONString(), ratio_setting.CompletionRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrice))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatio))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(savedCompletion))
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})
	// 信任额度旁路会让真实路径不预扣（FinalPreConsumedQuota 为 0）。要比的是估算出的预扣额，所以关掉它。
	quotaSetting := operation_setting.GetQuotaSetting()
	previousTrust := quotaSetting.TrustQuotaUSD
	quotaSetting.TrustQuotaUSD = 0
	t.Cleanup(func() { quotaSetting.TrustQuotaUSD = previousTrust })

	// 三种计价：比率（输入 2、输出 2×3=6 个内部额度每 token）、按次（0.05 美元 = 25000）、
	// tiered 表达式（输入 1、输出 5 个内部额度每 token）。
	// 表达式写进 JSON 配置，内部双引号按 JSON 转义。
	const tieredExpr = `tier(\"default\", p * 2 + c * 10)`
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": `{"parity-tiered":"tiered_expr"}`,
		"billing_setting.billing_expr": `{"parity-tiered":"` + tieredExpr + `"}`,
	}))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"parity-call":0.05}`))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"parity-ratio":2,"parity-gpt":2,"parity-claude":2}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"parity-ratio":3,"parity-gpt":3,"parity-claude":3}`))

	// remain 是子 Key 余额：over(n) 表示比输入预扣多 n，fixed(n) 表示固定值。refused 表示真实预扣与报价
	// 都必须拒绝：连输入加一个输出 token 都付不起，或者按次价高于余额。
	over := func(extra int) func(int) int {
		return func(base int) int { return base + extra }
	}
	fixed := func(quota int) func(int) int {
		return func(int) int { return quota }
	}
	rich, tightened := fixed(1_000_000), over(2001)
	cases := []struct {
		name       string
		model      string
		countToken bool
		maxTokens  string
		strict     bool
		remain     func(inputBase int) int
		refused    bool
	}{
		{name: "ratio/unstrict/with max_tokens", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, remain: rich},
		{name: "ratio/unstrict/without max_tokens", model: "parity-ratio", countToken: true, remain: rich},
		{name: "ratio/strict/max_tokens within balance", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: rich},
		{name: "ratio/strict/max_tokens tightened", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":100000`, strict: true, remain: tightened},
		{name: "ratio/strict/default max_tokens injected", model: "parity-ratio", countToken: true, strict: true, remain: rich},
		{name: "ratio/strict/default max_tokens tightened", model: "parity-ratio", countToken: true, strict: true, remain: tightened},
		{name: "ratio/strict/explicit zero", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":0`, strict: true, remain: rich},
		{name: "ratio/strict/token estimation off", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, strict: true, remain: rich},
		{name: "ratio/strict/below input cost", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: over(-10), refused: true},
		// 真实路径用原始模型名选分词器：GPT 系用 tiktoken，Claude 系用它自己的估算权重，都与未知模型的估算不同。
		{name: "ratio/strict/gpt family tokenizer", model: "parity-gpt", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: rich},
		{name: "ratio/unstrict/claude family tokenizer", model: "parity-claude", countToken: true, remain: rich},
		{name: "per_request/unstrict", model: "parity-call", countToken: true, maxTokens: `,"max_tokens":512`, remain: rich},
		{name: "per_request/strict", model: "parity-call", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: rich},
		{name: "per_request/strict/below price", model: "parity-call", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: fixed(20000), refused: true},
		{name: "tiered/unstrict", model: "parity-tiered", countToken: true, maxTokens: `,"max_tokens":512`, remain: rich},
		{name: "tiered/strict/max_tokens within balance", model: "parity-tiered", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: rich},
		{name: "tiered/strict/max_tokens tightened", model: "parity-tiered", countToken: false, maxTokens: `,"max_tokens":100000`, strict: true, remain: fixed(7500)},
		{name: "tiered/strict/default max_tokens tightened", model: "parity-tiered", countToken: false, strict: true, remain: fixed(7500)},
		{name: "tiered/strict/token estimation on", model: "parity-tiered", countToken: true, maxTokens: `,"max_tokens":100000`, strict: true, remain: over(5000)},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			constant.CountToken = tc.countToken
			userID, tokenID := 7200+i, 7200+i
			body := `{"model":"` + tc.model + `","messages":[{"role":"system","content":"You rewrite image prompts."},{"role":"user","content":"a red scarf on a winter street"}]` + tc.maxTokens + `}`
			inputBase := 0
			if tc.countToken && tc.model != "parity-call" {
				// 输入预扣按真实估算公式手算：比率模型 2/token，tiered 表达式 1/token。
				request := &dto.GeneralOpenAIRequest{}
				require.NoError(t, common.Unmarshal([]byte(body), request))
				meta := request.GetTokenCountMeta()
				inputTokens := tokenkit.Count(tc.model, meta.CombineText) + meta.ToolsCount*8 + meta.MessagesCount*3 + meta.NameCount*3 + 3
				// 比率模型 2/token；tiered 表达式 1/token。
				inputBase = inputTokens
				if !strings.HasPrefix(tc.model, "parity-tiered") {
					inputBase = inputTokens * 2
				}
			}
			remain := tc.remain(inputBase)
			require.NoError(t, database.Create(&model.User{
				Id: userID, Username: fmt.Sprintf("parity-user-%d", userID), Role: common.RoleCommonUser,
				Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, Quota: 100_000_000, AffCode: fmt.Sprintf("AFF%d", userID),
			}).Error)
			require.NoError(t, database.Create(&model.Token{
				Id: tokenID, UserId: userID, Key: fmt.Sprintf("parity-key-%d", tokenID), Status: common.TokenStatusEnabled,
				ExpiredTime: -1, RemainQuota: remain, StrictQuotaCap: tc.strict,
			}).Error)

			// 照鉴权与分发中间件写入的上下文键（middleware/auth.go SetupContextForToken、distributor）。
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("id", userID)
			c.Set(string(constant.ContextKeyUserGroup), "default")
			c.Set(string(constant.ContextKeyUsingGroup), "default")
			c.Set(string(constant.ContextKeyTokenId), tokenID)
			c.Set(string(constant.ContextKeyTokenKey), fmt.Sprintf("parity-key-%d", tokenID))
			c.Set(string(constant.ContextKeyTokenUnlimited), false)
			c.Set(string(constant.ContextKeyTokenStrictQuotaCap), tc.strict)
			c.Set("token_quota", remain)
			common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: "wallet_only"})
			common.SetContextKey(c, constant.ContextKeyOriginalModel, tc.model)

			request, err := helper.GetAndValidateRequest(c, types.RelayFormatOpenAI)
			require.NoError(t, err)
			info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, request, nil)
			require.NoError(t, err)
			requested := request.GetTokenCountMeta().MaxTokens
			remainQuota := func() int {
				var token model.Token
				require.NoError(t, database.Select("remain_quota").First(&token, tokenID).Error)
				return token.RemainQuota
			}
			userQuota := func() int {
				var user model.User
				require.NoError(t, database.Select("quota").First(&user, userID).Error)
				return user.Quota
			}

			// 先报价：只读，余额与真实路径随后看到的一样。
			quote := service.ComputePreflightQuote(c, userID, service.QuoteInput{
				Headers: info.RequestHeaders, Text: []byte(body),
				TokenStrictQuotaCap: tc.strict, SubKeyTokenId: tokenID,
			})
			if tc.refused {
				require.Equal(t, service.QuoteReasonInsufficientTokenQuota, quote.Reason, quote.Message)
			} else {
				require.Equal(t, "ok", quote.Reason, quote.Message)
			}
			assert.Equal(t, remain, remainQuota(), "报价不预占子 Key")
			assert.Equal(t, 100_000_000, userQuota(), "报价不预扣钱包")

			// 再走真实预扣。
			apiErr := PrepareRequestBilling(c, info)
			if tc.refused {
				require.NotNil(t, apiErr, "真实预扣必须拒绝")
				assert.Equal(t, types.ErrorCodePreConsumeTokenQuotaFailed, apiErr.GetErrorCode())
				assert.Equal(t, remain, remainQuota(), "被拒的请求不预占")
				assert.Equal(t, 100_000_000, userQuota(), "被拒的请求不预扣")
				return
			}
			require.Nil(t, apiErr)
			assert.Equal(t, "text", quote.QuoteKind)
			assert.Equal(t, info.GetStrictPromptTokens(), *quote.PromptTokens, "prompt token 数与真实估算一致")
			assert.Equal(t, info.FinalPreConsumedQuota, quote.RequiredQuota, "预扣额与真实预扣一致")
			assert.Equal(t, remain-info.FinalPreConsumedQuota, remainQuota(), "子 Key 实扣等于报价")
			assert.Equal(t, 100_000_000-info.FinalPreConsumedQuota, userQuota(), "钱包实扣等于报价")
			if tc.strict {
				effective := *quote.DefaultMaxTokens
				if quote.MaxTokensSource == "request" {
					effective = requested
				}
				assert.Equal(t, info.StrictMaxOutputTokens, effective, "受限子 Key 生效的输出上限与真实预扣一致")
				assert.Equal(t, tc.model == "parity-tiered", quote.PricingMode == "tiered_expr", "报价报告的计价方式")
				assert.Equal(t, tc.model == "parity-call", quote.PricingMode == "per_request", "报价报告的计价方式")
				// 按次价与显式 0 不计输出上限，其余受限用例都计。
				wantOutput := tc.model != "parity-call" && tc.maxTokens != `,"max_tokens":0`
				require.NotNil(t, quote.IncludesOutputTokens)
				assert.Equal(t, wantOutput, *quote.IncludesOutputTokens, "预扣是否计入输出上限")
			}
		})
	}
}
