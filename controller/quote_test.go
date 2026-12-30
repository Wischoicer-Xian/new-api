package controller

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/alicebob/miniredis/v2"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// ─── WIS-460 / #83 N1：预检报价的 HTTP 契约 ───
//
// 四组用例：
//  1. 图片路径逐字节不变：既有图片调用方的请求里本来就会带 promptTokens、maxTokens，文本报价只能由
//     text 成员触发。这里把「不带 text 的请求」在 N1 之前的状态码与响应体原文存成 golden。
//  2. 文本报价的字段与手算期望值；防漂移（与真实预扣逐项相等）在 relay/request_billing_test.go。
//  3. text 的上限（按 JSON 语义扫描，并断言实际读取的字节数）、非法入参，以及报价只读。
//  4. 准入与真实预扣一致：金额为 0 的付费请求照样判资金；子 Key 余额以鉴权与预占使用的权威来源为准。

const quoteGoldenPath = "testdata/quote_image_characterization.json"

type quoteGoldenCase struct {
	Name    string `json:"name"`
	Request string `json:"request"`
	Status  int    `json:"status"`
	Body    string `json:"body"`
}

type quoteResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Code    string `json:"code"`
	Data    struct {
		CanStart             bool   `json:"can_start"`
		Reason               string `json:"reason"`
		RequiredQuota        int    `json:"required_quota"`
		CurrentQuota         int    `json:"current_quota"`
		RequiredDisplay      string `json:"required_display"`
		CurrentDisplay       string `json:"current_display"`
		Message              string `json:"message"`
		FundingSource        string `json:"funding_source"`
		QuoteKind            string `json:"quote_kind"`
		PromptTokens         *int   `json:"prompt_tokens"`
		PricingMode          string `json:"pricing_mode"`
		IncludesOutputTokens *bool  `json:"includes_output_tokens"`
		DefaultMaxTokens     *int   `json:"default_max_tokens"`
		MaxTokensSource      string `json:"max_tokens_source"`
	} `json:"data"`
}

// quoteTextModel 的计价：模型倍率 0.5、输出倍率 2、分组倍率 1、预扣倍率 1。
// 于是每个 prompt token 半个内部额度、每个输出 token 1 个内部额度，期望值可以直接手算。
const (
	quoteTextModel                = "quote-text-ratio"
	quoteTextCallModel            = "quote-text-call"
	quoteTextMessagesPrefix       = `{"model":"` + quoteTextModel + `","messages":[{"role":"system","content":"Rewrite the prompt."},{"role":"user","content":"a red scarf"}]`
	quoteTextWallet         int64 = 50_000_000
	quoteTextUserID               = 1001
	quoteTextSubKeyID             = 2001
)

func setupQuoteControllerTest(t *testing.T) *gorm.DB {
	t.Helper()

	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	previousRedis, previousBatch := common.RedisEnabled, common.BatchUpdateEnabled
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled, common.BatchUpdateEnabled = false, false

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	model.DB, model.LOG_DB = db, db
	// 列别名（commonGroupCol 等）正常由 model.InitDB 初始化；测试不走 InitDB，需显式初始化。
	model.InitCol()

	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMain, previousLog)
		common.RedisEnabled, common.BatchUpdateEnabled = previousRedis, previousBatch
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})

	require.NoError(t, db.AutoMigrate(
		&model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.User{}, &model.Token{}, &model.TokenQuotaHold{}, &model.UserSubscription{}, &model.Log{},
	))
	return db
}

func seedQuoteUser(t *testing.T, db *gorm.DB, id int, quota int) {
	t.Helper()
	require.NoError(t, db.Create(&model.User{
		Id: id, Username: fmt.Sprintf("quote-user-%d", id), Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, Quota: quota,
		AffCode: fmt.Sprintf("AFFQ%d", id),
	}).Error)
}

func seedQuoteSubKey(t *testing.T, db *gorm.DB, id, userId, remain int, strict bool) {
	t.Helper()
	require.NoError(t, db.Create(&model.Token{
		Id: id, UserId: userId, Key: fmt.Sprintf("quote-sub-key-%d", id), Name: "quote-sub-key",
		Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: remain, StrictQuotaCap: strict,
	}).Error)
}

// setQuotePricing 整表替换模型价格、模型倍率与输出倍率，测试结束后恢复原值。
func setQuotePricing(t *testing.T, price, ratio, completion string) {
	t.Helper()
	saved := []string{ratio_setting.ModelPrice2JSONString(), ratio_setting.ModelRatio2JSONString(), ratio_setting.CompletionRatio2JSONString()}
	t.Cleanup(func() {
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(saved[0]))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(saved[1]))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(saved[2]))
	})
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(price))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(ratio))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(completion))
}

// useQuoteRatioPricing 配上 quoteTextModel 的倍率计价，并种下企业主账号。
func useQuoteRatioPricing(t *testing.T) *gorm.DB {
	t.Helper()
	db := setupQuoteControllerTest(t)
	seedQuoteUser(t, db, quoteTextUserID, int(quoteTextWallet))
	setQuotePricing(t, `{}`, fmt.Sprintf(`{"%s":0.5}`, quoteTextModel), fmt.Sprintf(`{"%s":2}`, quoteTextModel))
	return db
}

func withQuoteCountToken(t *testing.T, enabled bool) {
	t.Helper()
	previous := constant.CountToken
	constant.CountToken = enabled
	t.Cleanup(func() { constant.CountToken = previous })
}

func postQuote(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/preflight-quote", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	QuotePreConsume(c)
	return recorder
}

func decodeQuoteResponse(t *testing.T, recorder *httptest.ResponseRecorder) quoteResponse {
	t.Helper()
	var res quoteResponse
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &res), recorder.Body.String())
	return res
}

// expectedTextQuotePromptTokens 按真实预扣的估算公式手算 prompt token：tokenizerModel 选分词器数合并文本，
// OpenAI 格式再加每条消息 3 个、每个工具 8 个与固定的 3 个。传空模型名得到的是不按模型选分词器的结果。
func expectedTextQuotePromptTokens(t *testing.T, tokenizerModel, text string) int {
	t.Helper()
	request := &dto.GeneralOpenAIRequest{}
	require.NoError(t, common.Unmarshal([]byte(text), request))
	meta := request.GetTokenCountMeta()
	return tokenkit.Count(tokenizerModel, meta.CombineText) + meta.ToolsCount*8 + meta.MessagesCount*3 + meta.NameCount*3 + 3
}

// quoteTextPromptBase 是共用请求体的输入预扣：模型倍率 0.5、预扣倍率与分组倍率都是 1。
func quoteTextPromptBase(t *testing.T) int {
	t.Helper()
	return expectedTextQuotePromptTokens(t, quoteTextModel, quoteTextMessagesPrefix+`}`) / 2
}

// quoteTextRequest 拼一个文本报价请求；textTail 接在 messages 之后（例如 max_tokens），
// requestTail 接在 text 成员之后（例如 token_strict_quota_cap、sub_key_token_id）。
func quoteTextRequest(textTail, requestTail string) string {
	return `{"user_id":` + fmt.Sprint(quoteTextUserID) + `,"text":` + quoteTextMessagesPrefix + textTail + `}` + requestTail + `}`
}

const quoteTextStrictTail = `,"token_strict_quota_cap":true,"sub_key_token_id":2001`

var quoteGoldenRequests = []struct{ name, body string }{
	{"legacy_fields", `{"user_id":1001,"model":"quote-golden-price","prompt":"a summer dress","size":"1024x1024","quality":"standard"}`},
	{"legacy_fields_with_prompt_tokens_and_max_tokens", `{"user_id":1001,"model":"quote-golden-price","prompt":"a summer dress","size":"1024x1024","quality":"standard","promptTokens":640,"maxTokens":512}`},
	{"body_and_headers", `{"user_id":1001,"body":{"model":"quote-golden-price","prompt":"a red scarf","size":"1024x1536","quality":"hd"},"headers":{"X-Request-Id":"preflight-golden"}}`},
	{"text_null", `{"user_id":1001,"model":"quote-golden-price","prompt":"a summer dress","size":"1024x1024","text":null,"promptTokens":640,"maxTokens":512}`},
	// 文本报价专用的两个开关字段：图片报价对它们保持 N1 之前的宽容，类型不对也不报错。
	// 这三条的响应录自 origin/develop @ 5fc9b6483，与 legacy_fields 逐字节相同。
	{"switch_fields_wrong_type_ignored", `{"user_id":1001,"model":"quote-golden-price","prompt":"a summer dress","size":"1024x1024","quality":"standard","token_strict_quota_cap":"yes","sub_key_token_id":"oops"}`},
	{"switch_fields_typed_ignored", `{"user_id":1001,"model":"quote-golden-price","prompt":"a summer dress","size":"1024x1024","quality":"standard","token_strict_quota_cap":true,"sub_key_token_id":2001}`},
	{"switch_fields_wrong_type_ignored_2", `{"user_id":1001,"model":"quote-golden-price","prompt":"a summer dress","size":"1024x1024","quality":"standard","token_strict_quota_cap":1,"sub_key_token_id":1.5}`},
	{"ratio_priced", `{"user_id":1001,"model":"quote-golden-ratio","prompt":"a summer dress","size":"1024x1024"}`},
	{"insufficient_user_quota", `{"user_id":1002,"model":"quote-golden-price","prompt":"a summer dress"}`},
	{"model_price_not_configured", `{"user_id":1001,"model":"quote-golden-unpriced","prompt":"a summer dress"}`},
	{"missing_user_id", `{"model":"quote-golden-price","prompt":"a summer dress"}`},
	{"malformed_json", `{"user_id":1001,"model":`},
}

func TestQuotePreConsume_ImageQuoteUnchangedWithoutText(t *testing.T) {
	db := setupQuoteControllerTest(t)
	seedQuoteUser(t, db, 1001, 500000)
	seedQuoteUser(t, db, 1002, 100)
	require.NoError(t, db.Create(&model.Token{Id: 2001, UserId: 1001, Key: "quote-golden-abc123", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 9999}).Error)
	require.NoError(t, db.Create(&model.UserSubscription{Id: 3001, UserId: 1001, AmountTotal: 100000, AmountUsed: 20000, Status: "active", StartTime: 1, EndTime: 4102444800}).Error)
	setQuotePricing(t, `{"quote-golden-price":0.05}`, `{"quote-golden-ratio":0.5}`, `{"quote-golden-ratio":2}`)

	var golden []quoteGoldenCase
	raw, err := os.ReadFile(quoteGoldenPath)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &golden))

	// golden 只能在图片契约有意变更时重录；N1 之前的基线见文件来源说明。
	update := os.Getenv("UPDATE_QUOTE_GOLDEN") == "1"
	if update {
		golden = golden[:0]
	} else {
		require.Len(t, golden, len(quoteGoldenRequests), "golden 用例数与请求清单不一致")
	}
	for i, tc := range quoteGoldenRequests {
		t.Run(tc.name, func(t *testing.T) {
			recorder := postQuote(t, tc.body)
			if update {
				golden = append(golden, quoteGoldenCase{Name: tc.name, Request: tc.body, Status: recorder.Code, Body: recorder.Body.String()})
				return
			}
			assert.Equal(t, tc.body, golden[i].Request, "请求原文变了就不是同一个 characterization")
			assert.Equal(t, golden[i].Status, recorder.Code)
			assert.JSONEq(t, golden[i].Body, recorder.Body.String(), "响应语义变了")
			assert.True(t, golden[i].Body == recorder.Body.String(), "响应必须逐字节不变\n want: %s\n  got: %s", golden[i].Body, recorder.Body.String())
		})
	}
	if update {
		out, err := json.MarshalIndent(golden, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(quoteGoldenPath, append(out, '\n'), 0o644))
	}
}

// 非受限 Key 按量计价：prompt token 由 NA 用真实预扣的估算器数出来，预扣不含输出上限。
func TestQuotePreConsume_TextQuoteCountsPromptTokensItselfAndSkipsOutput(t *testing.T) {
	useQuoteRatioPricing(t)
	withQuoteCountToken(t, true)

	text := quoteTextMessagesPrefix + `,"max_tokens":512}`
	recorder := postQuote(t, `{"user_id":1001,"text":`+text+`}`)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	tokens := expectedTextQuotePromptTokens(t, quoteTextModel, text)
	assert.Equal(t, "text", res.Data.QuoteKind)
	require.NotNil(t, res.Data.PromptTokens)
	assert.Equal(t, tokens, *res.Data.PromptTokens)
	assert.Equal(t, tokens/2, res.Data.RequiredQuota, "预扣 = prompt token × 0.5 × 1 × 1，不含输出")
	assert.Equal(t, "ratio", res.Data.PricingMode)
	require.NotNil(t, res.Data.IncludesOutputTokens)
	assert.False(t, *res.Data.IncludesOutputTokens)
	require.NotNil(t, res.Data.DefaultMaxTokens)
	assert.Equal(t, 0, *res.Data.DefaultMaxTokens, "非受限 Key 不注入输出上限")
	assert.Equal(t, "request", res.Data.MaxTokensSource)
	assert.Equal(t, "ok", res.Data.Reason)
	assert.True(t, res.Data.CanStart)
	assert.Equal(t, "wallet", res.Data.FundingSource)
	assert.Equal(t, int(quoteTextWallet), res.Data.CurrentQuota)
	assert.Equal(t, "额度充足，可以调用", res.Data.Message)

	recorder = postQuote(t, `{"user_id":1001,"text":`+quoteTextMessagesPrefix+`}}`)
	res = decodeQuoteResponse(t, recorder)
	assert.Equal(t, "", res.Data.MaxTokensSource, "非受限 Key 不带输出上限时没有来源")
	var raw map[string]map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &raw))
	assert.NotContains(t, raw["data"], "max_tokens_source")
	assert.Contains(t, raw["data"], "default_max_tokens", "文本报价里 0 也要显式输出")
}

// 分词器按模型选：真实路径用请求里的原始模型名，GPT 系走 tiktoken、Claude 系走自己的估算权重，
// 与未知模型的估算结果不同。入口请求的上下文里没有模型名，报价必须自己带上。
func TestQuotePreConsume_TextQuoteSelectsTokenizerByModel(t *testing.T) {
	for _, model := range []string{"quote-text-gpt-4o", "quote-text-claude-sonnet"} {
		t.Run(model, func(t *testing.T) {
			db := setupQuoteControllerTest(t)
			seedQuoteUser(t, db, quoteTextUserID, int(quoteTextWallet))
			setQuotePricing(t, `{}`, fmt.Sprintf(`{"%s":0.5}`, model), fmt.Sprintf(`{"%s":2}`, model))
			withQuoteCountToken(t, true)
			text := strings.ReplaceAll(quoteTextMessagesPrefix, quoteTextModel, model) + `}`
			body := `{"user_id":1001,"text":` + text + `}`
			expected := expectedTextQuotePromptTokens(t, model, text)
			require.NotEqual(t, expectedTextQuotePromptTokens(t, "", text), expected, "这个用例要能区分按模型选分词器与不选")

			recorder := postQuote(t, body)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			res := decodeQuoteResponse(t, recorder)
			require.NotNil(t, res.Data.PromptTokens)
			assert.Equal(t, expected, *res.Data.PromptTokens)
			assert.Equal(t, expected/2, res.Data.RequiredQuota)
		})
	}
}

// 受限子 Key：预扣计入输出上限，付不起的上限被夹到可支付上限，注入规则与真实预扣是同一份。
func TestQuotePreConsume_TextQuoteStrictSubKeyPricesOutputWithinBalance(t *testing.T) {
	defaultMaxTokens := model_setting.GetClaudeSettings().GetDefaultMaxTokens(quoteTextModel)

	type want struct {
		required, defaultMaxTokens int
		source                     string
		includesOutput             bool
	}
	cases := []struct {
		name        string
		textTail    string
		requestTail string
		// extraRemain 是子 Key 余额超出输入预扣的部分
		extraRemain int
		subKeyPays  bool
		want        want
	}{
		{
			name: "max_tokens 在余额内", textTail: `,"max_tokens":512`, requestTail: quoteTextStrictTail,
			extraRemain: 100000, subKeyPays: true,
			want: want{required: 512, defaultMaxTokens: defaultMaxTokens, source: "request", includesOutput: true},
		},
		{
			name: "max_tokens 超过余额被夹到可支付上限", textTail: `,"max_tokens":100000`, requestTail: quoteTextStrictTail,
			extraRemain: 300, subKeyPays: true,
			want: want{required: 300, defaultMaxTokens: 300, source: "affordable_bound", includesOutput: true},
		},
		{
			name: "不带 max_tokens 注入模型默认上限", textTail: "", requestTail: quoteTextStrictTail,
			extraRemain: 100000, subKeyPays: true,
			want: want{required: defaultMaxTokens, defaultMaxTokens: defaultMaxTokens, source: "model_setting", includesOutput: true},
		},
		{
			name: "不带 max_tokens 且默认上限付不起", textTail: "", requestTail: quoteTextStrictTail,
			extraRemain: 100, subKeyPays: true,
			want: want{required: 100, defaultMaxTokens: 100, source: "affordable_bound", includesOutput: true},
		},
		{
			name: "子 Key 自己是受限策略时不传开关也按受限报价", textTail: `,"max_tokens":512`, requestTail: `,"sub_key_token_id":2001`,
			extraRemain: 100000, subKeyPays: true,
			want: want{required: 512, defaultMaxTokens: defaultMaxTokens, source: "request", includesOutput: true},
		},
		{
			name: "显式 0 表示不产生输出，NA 不注入", textTail: `,"max_tokens":0`, requestTail: quoteTextStrictTail,
			extraRemain: 100000, subKeyPays: true,
			want: want{required: 0, defaultMaxTokens: 0, source: "request", includesOutput: false},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := useQuoteRatioPricing(t)
			withQuoteCountToken(t, true)
			base := quoteTextPromptBase(t)
			seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, base+tc.extraRemain, tc.subKeyPays)

			recorder := postQuote(t, quoteTextRequest(tc.textTail, tc.requestTail))

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			res := decodeQuoteResponse(t, recorder)
			assert.Equal(t, "text", res.Data.QuoteKind)
			assert.Equal(t, "ratio", res.Data.PricingMode)
			require.NotNil(t, res.Data.IncludesOutputTokens)
			assert.Equal(t, tc.want.includesOutput, *res.Data.IncludesOutputTokens)
			require.NotNil(t, res.Data.DefaultMaxTokens)
			assert.Equal(t, tc.want.defaultMaxTokens, *res.Data.DefaultMaxTokens)
			assert.Equal(t, tc.want.source, res.Data.MaxTokensSource)
			assert.Equal(t, base+tc.want.required, res.Data.RequiredQuota)
			assert.Equal(t, "ok", res.Data.Reason, res.Data.Message)
			assert.True(t, res.Data.CanStart)
		})
	}
}

// 模型没配默认输出上限时注入仓内常量；不知道是哪把子 Key 时不收紧，预扣按硬上界算。
func TestQuotePreConsume_TextQuoteStrictWithoutSubKeyFallsBackToBuiltinMaxTokens(t *testing.T) {
	useQuoteRatioPricing(t)
	withQuoteCountToken(t, true)
	claude := model_setting.GetClaudeSettings()
	previousDefault, hadDefault := claude.DefaultMaxTokens["default"]
	claude.DefaultMaxTokens["default"] = 0
	t.Cleanup(func() {
		if hadDefault {
			claude.DefaultMaxTokens["default"] = previousDefault
		} else {
			delete(claude.DefaultMaxTokens, "default")
		}
	})
	base := quoteTextPromptBase(t)
	builtin := common.MaxQuota / 2

	recorder := postQuote(t, quoteTextRequest("", `,"token_strict_quota_cap":true`))

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.Equal(t, "fallback", res.Data.MaxTokensSource)
	require.NotNil(t, res.Data.DefaultMaxTokens)
	assert.Equal(t, builtin, *res.Data.DefaultMaxTokens)
	assert.Equal(t, base+builtin, res.Data.RequiredQuota)
	assert.Equal(t, "insufficient_user_quota", res.Data.Reason, "按硬上界报出来的预扣远超钱包")

	recorder = postQuote(t, quoteTextRequest(`,"max_tokens":512`, `,"token_strict_quota_cap":true`))
	res = decodeQuoteResponse(t, recorder)
	assert.Equal(t, base+512, res.Data.RequiredQuota, "余额未知时不收紧请求给的输出上限")
	assert.Equal(t, "ok", res.Data.Reason, res.Data.Message)
}

// 按次计价：输出上限不进预扣；子 Key 余额不够时预判 insufficient_token_quota。
func TestQuotePreConsume_TextQuotePerRequestPriceChecksSubKeyBalance(t *testing.T) {
	db := setupQuoteControllerTest(t)
	seedQuoteUser(t, db, quoteTextUserID, int(quoteTextWallet))
	setQuotePricing(t, fmt.Sprintf(`{"%s":0.05}`, quoteTextCallModel), `{}`, `{}`)
	withQuoteCountToken(t, true)
	// 每次调用 0.05 美元 = 25000 内部额度。
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 25000, true)
	text := `{"model":"` + quoteTextCallModel + `","messages":[{"role":"user","content":"a red scarf"}],"max_tokens":512}`

	recorder := postQuote(t, `{"user_id":1001,"text":`+text+quoteTextStrictTail+`}`)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.Equal(t, "per_request", res.Data.PricingMode)
	require.NotNil(t, res.Data.IncludesOutputTokens)
	assert.False(t, *res.Data.IncludesOutputTokens)
	assert.Equal(t, 25000, res.Data.RequiredQuota)
	assert.Equal(t, "ok", res.Data.Reason, res.Data.Message)
	assert.Equal(t, "request", res.Data.MaxTokensSource)

	seedQuoteSubKey(t, db, 2002, quoteTextUserID, 20000, true)
	recorder = postQuote(t, `{"user_id":1001,"text":`+text+`,"token_strict_quota_cap":true,"sub_key_token_id":2002}`)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res = decodeQuoteResponse(t, recorder)
	assert.False(t, res.Data.CanStart)
	assert.Equal(t, "insufficient_token_quota", res.Data.Reason)
	assert.Equal(t, 25000, res.Data.RequiredQuota)
	assert.Equal(t, "", res.Data.FundingSource, "子 Key 不够时不去看钱包")
	assert.Equal(t, 0, res.Data.CurrentQuota)
	assert.Equal(t, "text", res.Data.QuoteKind, "预判额度不足时其余文本字段照常返回")
	assertLateTextQuoteShape(t, recorder.Body.Bytes(), "per_request", "request")
}

// 受限子 Key 连输入加一个输出 token 都付不起：真实预扣在这里拒绝，报价报 insufficient_token_quota。
func TestQuotePreConsume_TextQuoteStrictSubKeyBelowInputCostIsInsufficient(t *testing.T) {
	db := useQuoteRatioPricing(t)
	withQuoteCountToken(t, true)
	base := quoteTextPromptBase(t)
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, base-10, true)

	recorder := postQuote(t, quoteTextRequest(`,"max_tokens":512`, quoteTextStrictTail))

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.False(t, res.Data.CanStart)
	assert.Equal(t, "insufficient_token_quota", res.Data.Reason)
	assert.Equal(t, 0, res.Data.RequiredQuota)
	assert.Equal(t, "", res.Data.FundingSource)
	assert.Contains(t, res.Data.Message, "子 Key")
	assertEarlyTextQuoteShape(t, recorder.Body.Bytes())

	// 定价失败（模型没配计费规则）同样在定价完成前返回，只有 quote_kind。
	recorder = postQuote(t, `{"user_id":1001,"text":{"model":"quote-text-unpriced","prompt_tokens":600},"token_strict_quota_cap":true,"sub_key_token_id":2001}`)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res = decodeQuoteResponse(t, recorder)
	assert.False(t, res.Data.CanStart)
	assert.Equal(t, "model_price_not_configured", res.Data.Reason)
	assert.Equal(t, "text", res.Data.QuoteKind)
	assertEarlyTextQuoteShape(t, recorder.Body.Bytes())
}

// assertEarlyTextQuoteShape：定价没完成就返回的文本报价只有 quote_kind，5 个定价字段缺省（契约文档 §3.3）。
func assertEarlyTextQuoteShape(t *testing.T, body []byte) {
	t.Helper()
	var raw struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &raw))
	assert.Equal(t, "text", raw.Data["quote_kind"])
	for _, field := range []string{"prompt_tokens", "pricing_mode", "includes_output_tokens", "default_max_tokens", "max_tokens_source"} {
		assert.NotContains(t, raw.Data, field, "定价完成前不输出 %s", field)
	}
}

// assertLateTextQuoteShape：定价完成后的文本报价（含余额不足的 insufficient_token_quota）一定带齐 5 个字段。
func assertLateTextQuoteShape(t *testing.T, body []byte, pricingMode, maxTokensSource string) {
	t.Helper()
	var raw struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &raw))
	assert.Equal(t, "text", raw.Data["quote_kind"])
	for _, field := range []string{"prompt_tokens", "pricing_mode", "includes_output_tokens", "default_max_tokens", "max_tokens_source"} {
		assert.Contains(t, raw.Data, field, "定价完成后必须输出 %s", field)
	}
	assert.Equal(t, pricingMode, raw.Data["pricing_mode"])
	assert.Equal(t, maxTokensSource, raw.Data["max_tokens_source"])
}

// 免费模型不做受限收紧：真实预扣整段跳过，报价不注入输出上限，预扣额为 0。
// 这里用分组倍率为 0 造出免费模型，模型倍率本身仍大于 0，才能区分「免费所以不计输出」与「没有输出单价」。
func TestQuotePreConsume_TextQuoteFreeModelSkipsStrictCap(t *testing.T) {
	db := setupQuoteControllerTest(t)
	seedQuoteUser(t, db, quoteTextUserID, int(quoteTextWallet))
	setQuotePricing(t, `{}`, `{"quote-text-free":2}`, `{"quote-text-free":2}`)
	savedGroupRatio := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(savedGroupRatio)) })
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":0}`))
	withQuoteCountToken(t, true)
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 10, true)
	quotaSetting := operation_setting.GetQuotaSetting()
	previous := quotaSetting.EnableFreeModelPreConsume
	quotaSetting.EnableFreeModelPreConsume = false
	t.Cleanup(func() { quotaSetting.EnableFreeModelPreConsume = previous })

	recorder := postQuote(t, `{"user_id":1001,"text":{"model":"quote-text-free","messages":[{"role":"user","content":"a red scarf"}]}`+quoteTextStrictTail+`}`)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.Equal(t, "ok", res.Data.Reason, res.Data.Message)
	assert.Equal(t, 0, res.Data.RequiredQuota)
	require.NotNil(t, res.Data.IncludesOutputTokens)
	assert.False(t, *res.Data.IncludesOutputTokens)
	require.NotNil(t, res.Data.DefaultMaxTokens)
	assert.Equal(t, 0, *res.Data.DefaultMaxTokens, "免费模型不注入输出上限")
	assert.Equal(t, "", res.Data.MaxTokensSource)
}

// 不带 messages 时回退用调用方给的 prompt_tokens：公式不变，token 数不是 NA 数的。
func TestQuotePreConsume_TextQuoteWithoutMessagesUsesGivenPromptTokens(t *testing.T) {
	db := useQuoteRatioPricing(t)
	withQuoteCountToken(t, true)
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 100000, true)

	recorder := postQuote(t, `{"user_id":1001,"model":"`+quoteTextModel+`","text":{"prompt_tokens":640,"max_tokens":512}`+quoteTextStrictTail+`}`)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	require.NotNil(t, res.Data.PromptTokens)
	assert.Equal(t, 640, *res.Data.PromptTokens)
	assert.Equal(t, 640/2+512, res.Data.RequiredQuota)
	assert.Equal(t, "ok", res.Data.Reason, res.Data.Message)
}

// 请求 token 估算开关关闭时，真实预扣按 0 个 prompt token 算，报价也一样。
func TestQuotePreConsume_TextQuoteWithoutTokenEstimationChargesOutputOnly(t *testing.T) {
	db := useQuoteRatioPricing(t)
	withQuoteCountToken(t, false)
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 100000, true)

	recorder := postQuote(t, quoteTextRequest(`,"max_tokens":512`, quoteTextStrictTail))

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	require.NotNil(t, res.Data.PromptTokens)
	assert.Equal(t, 0, *res.Data.PromptTokens)
	assert.Equal(t, 512, res.Data.RequiredQuota)
	assert.Equal(t, "ok", res.Data.Reason, res.Data.Message)

	// 开关关闭时同样不接受媒体分段：真实路径此时也不去读它们。
	recorder = postQuote(t, `{"user_id":1001,"text":{"model":"`+quoteTextModel+`","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}}`)
	assert.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
	assert.Equal(t, "invalid_request", decodeQuoteResponse(t, recorder).Code)
}

// 报价只读（C54）：不预占、不写消费日志、不扣费，钱包、子 Key、订阅与在途预占前后恒等。
func TestQuotePreConsume_TextQuoteHasNoSideEffects(t *testing.T) {
	db := useQuoteRatioPricing(t)
	withQuoteCountToken(t, true)
	base := quoteTextPromptBase(t)
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, base+300, true)
	require.NoError(t, db.Create(&model.UserSubscription{Id: 3001, UserId: quoteTextUserID, AmountTotal: 100000, AmountUsed: 20000, Status: "active", StartTime: 1, EndTime: 4102444800}).Error)
	snapshot := func() [4]int64 {
		var user model.User
		var token model.Token
		var sub model.UserSubscription
		require.NoError(t, db.Select("quota", "used_quota", "request_count").First(&user, quoteTextUserID).Error)
		require.NoError(t, db.Select("remain_quota", "used_quota").First(&token, quoteTextSubKeyID).Error)
		require.NoError(t, db.Select("amount_used").First(&sub, 3001).Error)
		return [4]int64{int64(user.Quota), int64(token.RemainQuota), sub.AmountUsed, int64(user.UsedQuota)}
	}
	var logs, holds int64
	countRows := func() {
		require.NoError(t, db.Model(&model.Log{}).Count(&logs).Error)
		require.NoError(t, db.Model(&model.TokenQuotaHold{}).Count(&holds).Error)
	}
	before := snapshot()
	countRows()

	for _, tail := range []string{quoteTextStrictTail, `,"token_strict_quota_cap":true`} {
		recorder := postQuote(t, quoteTextRequest(`,"max_tokens":512`, tail))
		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		assert.Equal(t, "ok", decodeQuoteResponse(t, recorder).Data.Reason)
	}

	assert.Equal(t, before, snapshot(), "报价前后余额恒等")
	countRows()
	assert.Zero(t, logs, "报价不写消费日志")
	assert.Zero(t, holds, "报价不留在途预占")
}

// countingQuoteBody 统计入口实际从请求体读进来多少字节，以及单次最多要了多少。
type countingQuoteBody struct {
	r      io.Reader
	read   int64
	maxAsk int
	asks   int
}

func (b *countingQuoteBody) Read(p []byte) (int, error) {
	b.asks++
	b.maxAsk = max(b.maxAsk, len(p))
	n, err := b.r.Read(p)
	b.read += int64(n)
	return n, err
}

func (b *countingQuoteBody) Close() error { return nil }

func postQuoteCounting(t *testing.T, body string) (*httptest.ResponseRecorder, *countingQuoteBody) {
	t.Helper()
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/preflight-quote", nil)
	counting := &countingQuoteBody{r: strings.NewReader(body)}
	c.Request.Body, c.Request.ContentLength = counting, int64(-1)
	c.Request.Header.Set("Content-Type", "application/json")
	QuotePreConsume(c)
	return recorder, counting
}

// quoteTextWithPadding 生成一个 text 成员，content 里放 padBytes 个字符。
func quoteTextWithPadding(padBytes int) string {
	return `{"model":"` + quoteTextModel + `","messages":[{"role":"user","content":"` + strings.Repeat("a", padBytes) + `"}]}`
}

// text 的上限按 JSON 语义扫描：顶层键按解码规则还原，值到哪里为止按形状定，读进来多少字节有上限。
// 每个用例都断言实际读取的字节数，不能只看状态码。
func TestQuotePreConsume_TextQuoteLimitFollowsJsonSemantics(t *testing.T) {
	useQuoteRatioPricing(t)
	limit := int64(service.TextQuoteMaxBytes)
	pad := strings.Repeat("x", 8<<20)
	over := quoteTextWithPadding(int(limit))
	exact := quoteTextWithPadding(int(limit) - len(quoteTextWithPadding(0)))
	require.Len(t, exact, int(limit))
	tail := `,"pad":"` + pad + `"}`
	const head = `{"user_id":1001,`
	// bounded 是允许从请求体读进来的最大字节数；为 -1 表示不超限，要读完整个请求。
	type limitCase struct {
		name      string
		body      string
		want      int
		bounded   int64
		textQuote bool
	}
	cases := []limitCase{
		{"普通键超限后接 8 MiB 字段", head + `"text":` + over + tail, http.StatusRequestEntityTooLarge, int64(len(head)+len(`"text":`)) + limit + 1, true},
		{"转义键 te\\u0078t 超限后接 8 MiB 字段", head + `"te\u0078t":` + over + tail, http.StatusRequestEntityTooLarge, int64(len(head)+len(`"te\u0078t":`)) + limit + 1, true},
		{"四个字符全部转义的键超限后接 8 MiB 字段", head + `"\u0074\u0065\u0078\u0074":` + over + tail, http.StatusRequestEntityTooLarge, int64(len(head)+len(`"\u0074\u0065\u0078\u0074":`)) + limit + 1, true},
		{"值正好等于上限", head + `"text":` + exact + `}`, http.StatusOK, -1, true},
		{"值正好等于上限、后面跟换行", head + `"text":` + exact + "\n}", http.StatusOK, -1, true},
		{"值正好等于上限、后面跟空白与 8 MiB 字段", head + `"text": ` + exact + "\r\n\t, \"pad\":\"" + pad + `" }`, http.StatusOK, -1, true},
		{"形似的未知键 te\\nxt 带 8 MiB 字段，没有 text", head + `"te\nxt":"` + pad + `","model":"` + quoteTextModel + `"}`, http.StatusOK, -1, false},
		{"嵌套的 text 带 8 MiB 字段", head + `"x":{"text":"` + pad + `"},"text":` + quoteTextWithPadding(4) + `}`, http.StatusOK, -1, true},
	}
	// text 之前的非 text 字符串含常规 JSON 转义：扫描器按字符串语义走完转义，仍认得出顶层 text，
	// 超限时只读到边界附近（Go json.Marshal 把 < > & 写成 \u003c 这类转义，带换行的 header 也常见）。
	for _, esc := range []string{`\n`, `\t`, `\r`, `\b`, `\f`, `\u003c`, `\/`, `\"`, `\\`, `\ud83d\ude00`} {
		prefix := head + `"headers":{"X-Note":"a` + esc + `b"},"text":`
		cases = append(cases, limitCase{"text 之前的 headers 值含 " + esc + " 转义，超限后接 8 MiB 字段", prefix + over + tail, http.StatusRequestEntityTooLarge, int64(len(prefix)) + limit + 1, true})
	}
	// 顶层字符串值也在 text 之前带转义；超限的长转义串跨过 32 KiB 块边界。
	topPrefix := head + `"prompt":"a\nb","text":`
	cases = append(cases, limitCase{"text 之前的顶层字符串含 \\n 转义，超限后接 8 MiB 字段", topPrefix + over + tail, http.StatusRequestEntityTooLarge, int64(len(topPrefix)) + limit + 1, true})
	longEscapedPrefix := head + `"headers":{"X-Note":"` + strings.Repeat(`a\u003c`, 8<<10) + `"},"text":`
	cases = append(cases, limitCase{"text 之前的转义字符串跨 32 KiB 块边界，超限后接 8 MiB 字段", longEscapedPrefix + over + tail, http.StatusRequestEntityTooLarge, int64(len(longEscapedPrefix)) + limit + 1, true})
	// 不超限且 text 之前含转义串：照常识别为文本报价并读完整个请求。
	okBody := head + `"headers":{"X-Note":"line1\nline2","X-Tag":"a\u003c\/\"\\b"},"text":` + quoteTextWithPadding(4) + `}`
	cases = append(cases, limitCase{"text 之前含转义字符串、不超限，仍按文本报价", okBody, http.StatusOK, -1, true})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder, counting := postQuoteCounting(t, tc.body)

			require.Equal(t, tc.want, recorder.Code, recorder.Body.String())
			assert.LessOrEqual(t, counting.maxAsk, textQuoteReadChunk, "单次底层 Read 不超过一个块")
			res := decodeQuoteResponse(t, recorder)
			if tc.want == http.StatusRequestEntityTooLarge {
				assert.Equal(t, "request_body_too_large", res.Code)
				assert.Greater(t, counting.read, limit, "要读到超限的那个字节才拦")
				assert.LessOrEqual(t, counting.read, tc.bounded, "只读到 text 超限处，不预读它后面的内容")
			} else {
				assert.Equal(t, int64(len(tc.body)), counting.read, "不超限的请求体读完整个请求")
				assert.Equal(t, tc.textQuote, res.Data.QuoteKind == "text")
			}
			t.Logf("request body %d bytes, read %d bytes, status %d", len(tc.body), counting.read, recorder.Code)
		})
	}
}

// text 成员的值多一个字节就 413，响应是稳定的错误码与上限字节数。
func TestQuotePreConsume_TextQuoteOneByteOverLimitIsRejected(t *testing.T) {
	useQuoteRatioPricing(t)
	limit := service.TextQuoteMaxBytes
	const prefix, suffix = `{"model":"` + quoteTextModel + `","messages":[{"role":"user","content": "`, `"}]}`
	text := prefix + strings.Repeat("a", limit-len(prefix)-len(suffix)) + suffix
	require.Len(t, text, limit)

	recorder := postQuote(t, `{"user_id":1001,"text": `+text[:len(text)-4]+"a"+text[len(text)-4:]+`}`)

	require.Equal(t, http.StatusRequestEntityTooLarge, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.False(t, res.Success)
	assert.Equal(t, "request_body_too_large", res.Code)
	assert.Contains(t, res.Message, fmt.Sprint(limit))
}

// 文本报价的入参非法时回 400 与稳定错误码。
func TestQuotePreConsume_TextQuoteInvalidInputReturnsBadRequest(t *testing.T) {
	overLimit := common.MaxQuota/2 + 1
	const fallbackText = `{"user_id":1001,"model":"` + quoteTextModel + `","text":{"prompt_tokens":640}`
	cases := []struct{ name, body string }{
		{"text 不是对象", `{"user_id":1001,"text":"hello"}`},
		{"text 是数组", `{"user_id":1001,"text":[]}`},
		{"text 的字段类型不对", `{"user_id":1001,"text":{"model":123}}`},
		{"既没有 messages 也没有 prompt_tokens", `{"user_id":1001,"text":{"model":"` + quoteTextModel + `"}}`},
		{"messages 与 prompt_tokens 同时出现", `{"user_id":1001,"model":"` + quoteTextModel + `","text":{"prompt_tokens":640,"messages":[{"role":"user","content":"hi"}]}}`},
		{"prompt_tokens 为负", `{"user_id":1001,"model":"` + quoteTextModel + `","text":{"prompt_tokens":-1}}`},
		{"prompt_tokens 超出范围", `{"user_id":1001,"model":"` + quoteTextModel + `","text":{"prompt_tokens":` + fmt.Sprint(service.TextQuoteMaxBytes+1) + `}}`},
		{"缺少 model", `{"user_id":1001,"text":{"prompt_tokens":640}}`},
		{"text.model 与 model 不一致", `{"user_id":1001,"model":"` + quoteTextModel + `","text":{"model":"another-model","messages":[{"role":"user","content":"hi"}]}}`},
		{"max_tokens 超出上界", `{"user_id":1001,"text":{"model":"` + quoteTextModel + `","messages":[{"role":"user","content":"hi"}],"max_tokens":` + fmt.Sprint(overLimit) + `}}`},
		{"带图片的多模态消息", `{"user_id":1001,"text":{"model":"` + quoteTextModel + `","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}}`},
		{"sub_key_token_id 为负", fallbackText + `,"sub_key_token_id":-1}`},
		{"sub_key_token_id 是字符串", fallbackText + `,"sub_key_token_id":"2001"}`},
		{"sub_key_token_id 是小数", fallbackText + `,"sub_key_token_id":1.5}`},
		{"sub_key_token_id 是布尔值", fallbackText + `,"sub_key_token_id":true}`},
		{"token_strict_quota_cap 是字符串", fallbackText + `,"token_strict_quota_cap":"true"}`},
		{"token_strict_quota_cap 是数字", fallbackText + `,"token_strict_quota_cap":1}`},
		{"sub_key_token_id 属于别的用户", `{"user_id":1002,"text":{"model":"` + quoteTextModel + `","messages":[{"role":"user","content":"hi"}]},"token_strict_quota_cap":true,"sub_key_token_id":2001}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := useQuoteRatioPricing(t)
			withQuoteCountToken(t, true)
			seedQuoteUser(t, db, 1002, 1000)
			seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 1000, true)

			recorder := postQuote(t, tc.body)

			require.Equal(t, http.StatusBadRequest, recorder.Code, recorder.Body.String())
			res := decodeQuoteResponse(t, recorder)
			assert.False(t, res.Success)
			assert.Equal(t, "invalid_request", res.Code)
			assert.NotEmpty(t, res.Message)
		})
	}
}

// 两个开关字段显式写 null 等于没写，取默认值。
func TestQuotePreConsume_TextQuoteSwitchFieldsAcceptNull(t *testing.T) {
	useQuoteRatioPricing(t)

	recorder := postQuote(t, `{"user_id":1001,"model":"`+quoteTextModel+`","text":{"prompt_tokens":640},"token_strict_quota_cap":null,"sub_key_token_id":null}`)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.Equal(t, "ok", res.Data.Reason, res.Data.Message)
	assert.Equal(t, 640/2, res.Data.RequiredQuota, "默认不受限，预扣不含输出")
}

// tiered 表达式的 includes_output_tokens 按真实计价维度判定：受限子 Key 以 C = 输出上限、
// Len = prompt + 输出上限 求值，引用 c 或 len（含档位条件与未命中的分支）的表达式预扣额会随输出上限变化；
// 只看 p 的表达式不会，没有输出维度的按次叶子（不引用 c 与 len）也不会。
func TestQuotePreConsume_TextQuoteTieredIncludesOutputTokensByUsedVars(t *testing.T) {
	db := setupQuoteControllerTest(t)
	seedQuoteUser(t, db, quoteTextUserID, int(quoteTextWallet))
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 10_000_000, true)
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(saved)) })
	const (
		lenModel       = "quote-text-tiered-len"
		pModel         = "quote-text-tiered-p"
		cModel         = "quote-text-tiered-c"
		fixedLenModel  = "quote-text-tiered-fixed-len"
		fixedOnlyModel = "quote-text-tiered-fixed-only"
	)
	// 表达式写进 JSON 配置，内部双引号按 JSON 转义。
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": `{"` + lenModel + `":"tiered_expr","` + pModel + `":"tiered_expr","` + cModel + `":"tiered_expr","` + fixedLenModel + `":"tiered_expr","` + fixedOnlyModel + `":"tiered_expr"}`,
		"billing_setting.billing_expr": `{"` + lenModel + `":"len <= 1000 ? tier(\"short\", p * 2) : tier(\"long\", p * 4)",` +
			`"` + pModel + `":"tier(\"base\", p * 2)",` +
			`"` + cModel + `":"tier(\"base\", p * 2 + c * 10)",` +
			`"` + fixedLenModel + `":"len <= 1000 ? tier(\"short\", fixed(0.01)) : tier(\"long\", fixed(0.02))",` +
			`"` + fixedOnlyModel + `":"tier(\"request\", fixed(0.01))"}`,
	}))

	// prompt_tokens 600、分组倍率 1、QuotaPerUnit 500000：p * 2 每 token 1 个内部额度，c * 10 每 token 5 个，
	// fixed(0.01) 每次 5000 个。
	cases := []struct {
		name      string
		model     string
		maxTokens int
		strict    bool
		required  int
		includes  bool
	}{
		{"len 档位 short：max_tokens 100 落在 short", lenModel, 100, true, 600, true},
		{"len 档位 long：max_tokens 500 推过档位", lenModel, 500, true, 1200, true},
		{"非受限：表达式以 C=0 求值，不计输出", lenModel, 500, false, 600, false},
		{"只看 p、max_tokens 100", pModel, 100, true, 600, false},
		{"只看 p、max_tokens 500：预扣不随输出上限变化", pModel, 500, true, 600, false},
		{"引用 c：max_tokens 100", cModel, 100, true, 1100, true},
		{"按 len 分档的按次价：max_tokens 100 落在 short", fixedLenModel, 100, true, 5000, true},
		{"按 len 分档的按次价：max_tokens 500 推过档位", fixedLenModel, 500, true, 10000, true},
		{"按次价叶子、不引用 c 与 len：不计输出", fixedOnlyModel, 100, true, 5000, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requestTail := ""
			if tc.strict {
				requestTail = quoteTextStrictTail
			}
			text := `{"model":"` + tc.model + `","prompt_tokens":600,"max_tokens":` + fmt.Sprint(tc.maxTokens) + `}`
			body := `{"user_id":1001,"text":` + text + requestTail + `}`

			recorder := postQuote(t, body)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			res := decodeQuoteResponse(t, recorder)
			assert.Equal(t, "ok", res.Data.Reason, res.Data.Message)
			assert.Equal(t, "tiered_expr", res.Data.PricingMode)
			assert.Equal(t, tc.required, res.Data.RequiredQuota)
			require.NotNil(t, res.Data.IncludesOutputTokens)
			assert.Equal(t, tc.includes, *res.Data.IncludesOutputTokens)
		})
	}
}

// 金额为 0 的付费请求不是免费：真实预扣照样建计费会话并做准入，钱包要正余额、订阅至少预占 1。
// 只有真实预扣认定的免费模型（FreeModel）才整段跳过准入。订阅出资的预扣额按 subConsume = max(预扣额, 1) 报。
func TestQuotePreConsume_TextQuoteZeroAmountPaidModelStillChecksFunding(t *testing.T) {
	text := `{"model":"` + quoteTextModel + `","messages":[{"role":"user","content":"hello"}]`
	cases := []struct {
		name          string
		wallet        int
		textTail      string
		requestTail   string
		subKeyRemain  int
		subscription  int64 // 订阅剩余；小于 0 表示没有订阅
		allowOverflow bool  // 订阅耗尽后是否允许回退钱包
		wantReason    string
		wantCanStart  bool
		wantFunding   string
		wantRequired  int
	}{
		{"非受限、钱包为 0", 0, `}`, ``, 0, -1, false, "insufficient_user_quota", false, "wallet", 0},
		{"非受限、钱包有余额", 5, `}`, ``, 0, -1, false, "ok", true, "wallet", 0},
		{"显式零输出、钱包为 0", 0, `,"max_tokens":0}`, quoteTextStrictTail, 100, -1, false, "insufficient_user_quota", false, "wallet", 0},
		{"显式零输出、钱包有余额", 5, `,"max_tokens":0}`, quoteTextStrictTail, 100, -1, false, "ok", true, "wallet", 0},
		{"订阅剩余为 0，付不起至少要预占的 1", 0, `,"max_tokens":0}`, ``, 0, 0, false, "insufficient_user_quota", false, "subscription", 1},
		{"订阅够但子 Key 余额为 0，走订阅时令牌也要预占 1", 0, `,"max_tokens":0}`, quoteTextStrictTail, 0, 100, false, "insufficient_token_quota", false, "", 1},
		{"订阅与子 Key 都够", 0, `,"max_tokens":0}`, quoteTextStrictTail, 100, 100, false, "ok", true, "subscription", 1},
		// 订阅耗尽、允许钱包溢出：真实路径先试订阅，令牌按至少 1 先预扣；令牌不够报令牌，令牌够才回退钱包。
		{"订阅耗尽、允许钱包溢出、钱包为 0、子 Key 余额为 0：先报令牌", 0, `,"max_tokens":0}`, quoteTextStrictTail, 0, 0, true, "insufficient_token_quota", false, "", 1},
		{"订阅耗尽、允许钱包溢出、钱包为 0、子 Key 够：回退钱包不够", 0, `,"max_tokens":0}`, quoteTextStrictTail, 100, 0, true, "insufficient_user_quota", false, "wallet", 0},
		{"订阅耗尽、允许钱包溢出、钱包有余额、子 Key 够：回退钱包放行，预扣额为 0", 5, `,"max_tokens":0}`, quoteTextStrictTail, 100, 0, true, "ok", true, "wallet", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupQuoteControllerTest(t)
			seedQuoteUser(t, db, quoteTextUserID, tc.wallet)
			setQuotePricing(t, `{}`, fmt.Sprintf(`{"%s":0.5}`, quoteTextModel), fmt.Sprintf(`{"%s":2}`, quoteTextModel))
			// token 估算关闭时非受限请求的预扣额是 0；显式写 0 个输出 token 的受限请求也是 0。
			withQuoteCountToken(t, false)
			seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, tc.subKeyRemain, true)
			if tc.subscription >= 0 {
				require.NoError(t, db.Create(&model.UserSubscription{Id: 3001, UserId: quoteTextUserID, AmountTotal: 100, AmountUsed: 100 - tc.subscription, Status: "active", StartTime: 1, EndTime: 4102444800, AllowWalletOverflow: tc.allowOverflow}).Error)
			}

			// textTail 里带着 text 对象的收尾括号，后面只再补外层对象的那个。
			recorder := postQuote(t, `{"user_id":1001,"text":`+text+tc.textTail+tc.requestTail+`}`)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			res := decodeQuoteResponse(t, recorder)
			assert.Equal(t, "text", res.Data.QuoteKind)
			assert.Equal(t, tc.wantReason, res.Data.Reason, res.Data.Message)
			assert.Equal(t, tc.wantCanStart, res.Data.CanStart)
			assert.Equal(t, tc.wantFunding, res.Data.FundingSource)
			assert.Equal(t, tc.wantRequired, res.Data.RequiredQuota, "订阅出资的预扣额按 subConsume = max(预扣额, 1)")
			if tc.wantReason == "ok" && tc.wantFunding == "wallet" {
				assert.Equal(t, "额度充足，可以调用", res.Data.Message, "金额为 0 的付费请求不说自己免费")
			}
		})
	}

	t.Run("真正的免费模型、钱包为 0，直接放行", func(t *testing.T) {
		db := setupQuoteControllerTest(t)
		seedQuoteUser(t, db, quoteTextUserID, 0)
		setQuotePricing(t, `{}`, `{"quote-text-zero":0}`, `{"quote-text-zero":2}`)
		withQuoteCountToken(t, true)
		seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 0, true)
		quotaSetting := operation_setting.GetQuotaSetting()
		previous := quotaSetting.EnableFreeModelPreConsume
		quotaSetting.EnableFreeModelPreConsume = false
		t.Cleanup(func() { quotaSetting.EnableFreeModelPreConsume = previous })

		recorder := postQuote(t, `{"user_id":1001,"text":{"model":"quote-text-zero","messages":[{"role":"user","content":"hello"}]}`+quoteTextStrictTail+`}`)

		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		res := decodeQuoteResponse(t, recorder)
		assert.Equal(t, "ok", res.Data.Reason)
		assert.True(t, res.Data.CanStart)
		assert.Equal(t, "免费模型，可直接调用", res.Data.Message)
		assert.Equal(t, "", res.Data.FundingSource)
	})

	t.Run("同一个零倍率模型在开启免费模型预扣时不是免费模型，钱包为 0 要拒", func(t *testing.T) {
		db := setupQuoteControllerTest(t)
		seedQuoteUser(t, db, quoteTextUserID, 0)
		setQuotePricing(t, `{}`, `{"quote-text-zero":0}`, `{"quote-text-zero":2}`)
		withQuoteCountToken(t, true)

		recorder := postQuote(t, `{"user_id":1001,"text":{"model":"quote-text-zero","messages":[{"role":"user","content":"hello"}]}}`)

		require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
		res := decodeQuoteResponse(t, recorder)
		assert.Equal(t, "insufficient_user_quota", res.Data.Reason, res.Data.Message)
		assert.False(t, res.Data.CanStart)
	})
}

// useQuoteRedis 打开一个进程内的 Redis，让缓存成为令牌余额的权威来源；测试结束恢复原状。
func useQuoteRedis(t *testing.T, batch bool) *miniredis.Miniredis {
	t.Helper()
	server := miniredis.RunT(t)
	previousClient, previousRedis, previousBatch := common.RDB, common.RedisEnabled, common.BatchUpdateEnabled
	common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	common.RedisEnabled, common.BatchUpdateEnabled = true, batch
	t.Cleanup(func() {
		// 读路径上的 getter 会起协程回填缓存，等它们跑完再换回全局的 Redis 客户端。
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, 5*time.Millisecond)
		_ = common.RDB.Close()
		common.RDB, common.RedisEnabled, common.BatchUpdateEnabled = previousClient, previousRedis, previousBatch
	})
	return server
}

func quoteSubKey(id int) string {
	return fmt.Sprintf("quote-sub-key-%d", id)
}

// 批量更新模式下数据库余额落后于缓存：鉴权与预占用的是缓存里的权威余额，报价也按它判断。
// 数据库 70、缓存 10 时报价不得按 70 放行真实预占会拒绝的请求。
func TestQuotePreConsume_TextQuoteSubKeyBalanceFollowsAuthoritativeCache(t *testing.T) {
	db := useQuoteRatioPricing(t)
	useQuoteRedis(t, true)
	const staleBody = `{"user_id":1001,"model":"` + quoteTextModel + `","text":{"prompt_tokens":80}`
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 70, false)
	seedQuoteSubKey(t, db, 2002, quoteTextUserID, 70, false)
	for _, id := range []int{quoteTextSubKeyID, 2002} {
		_, err := model.GetTokenByKey(quoteSubKey(id), false) // 照鉴权的读路径把缓存热起来
		require.NoError(t, err)
	}
	// 真实预占 60：缓存立刻扣到 10，批量模式下数据库还是 70。
	reserved, err := model.TryReserveTokenQuota(quoteTextSubKeyID, quoteSubKey(quoteTextSubKeyID), 60, false)
	require.NoError(t, err)
	require.True(t, reserved)
	cached, err := model.GetTokenByKey(quoteSubKey(quoteTextSubKeyID), false)
	require.NoError(t, err)
	row, err := model.GetTokenByIds(quoteTextSubKeyID, quoteTextUserID)
	require.NoError(t, err)
	require.Equal(t, 10, cached.RemainQuota, "缓存里是扣过之后的权威余额")
	require.Equal(t, 70, row.RemainQuota, "批量更新还没落库，数据库余额是旧的")

	recorder := postQuote(t, staleBody+`,"sub_key_token_id":2001}`)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.Equal(t, 40, res.Data.RequiredQuota, "80 prompt tokens × 0.5")
	assert.False(t, res.Data.CanStart)
	assert.Equal(t, service.QuoteReasonInsufficientTokenQuota, res.Data.Reason, res.Data.Message)
	// 对照：真实预占同样拒绝。
	reserved, err = model.TryReserveTokenQuota(quoteTextSubKeyID, quoteSubKey(quoteTextSubKeyID), res.Data.RequiredQuota, false)
	require.NoError(t, err)
	assert.False(t, reserved, "真实预占拒绝，报价也必须拒绝")
	// 报价没有动余额。
	cached, err = model.GetTokenByKey(quoteSubKey(quoteTextSubKeyID), false)
	require.NoError(t, err)
	assert.Equal(t, 10, cached.RemainQuota, "报价不改缓存余额")

	recorder = postQuote(t, staleBody+`,"sub_key_token_id":2002}`)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res = decodeQuoteResponse(t, recorder)
	assert.Equal(t, "ok", res.Data.Reason, res.Data.Message, "缓存余额 70 付得起 40")
	assert.True(t, res.Data.CanStart)
	reserved, err = model.TryReserveTokenQuota(2002, quoteSubKey(2002), res.Data.RequiredQuota, false)
	require.NoError(t, err)
	assert.True(t, reserved, "真实预占成功，报价也放行")
	// 上面两次预占在批量更新的队列里各留了一笔增量，加回去，免得带进后面的测试。
	require.NoError(t, model.IncreaseTokenQuota(quoteTextSubKeyID, quoteSubKey(quoteTextSubKeyID), 60))
	require.NoError(t, model.IncreaseTokenQuota(2002, quoteSubKey(2002), 40))
}

// 缓存还没热起来时照真实读取路径水合：数据库 70、没有未落库的增量，水合出来的余额就是 70。
func TestQuotePreConsume_TextQuoteSubKeyColdCacheHydratesFromDatabase(t *testing.T) {
	db := useQuoteRatioPricing(t)
	useQuoteRedis(t, false)
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 70, false)

	recorder := postQuote(t, `{"user_id":1001,"model":"`+quoteTextModel+`","text":{"prompt_tokens":80},"sub_key_token_id":2001}`)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.Equal(t, "ok", res.Data.Reason, res.Data.Message)
	assert.Equal(t, "wallet", res.Data.FundingSource)
	assert.Equal(t, int(quoteTextWallet), res.Data.CurrentQuota, "钱包也按真实的读路径判定")
	// 缓存未命中时按读路径的既有行为回填：之后把数据库改成别的值，鉴权读到的仍是水合出来的 70。
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", quoteTextSubKeyID).Update("remain_quota", 1).Error)
	cached, err := model.GetTokenByKey(quoteSubKey(quoteTextSubKeyID), false)
	require.NoError(t, err)
	assert.Equal(t, 70, cached.RemainQuota, "真实鉴权读到的余额与报价用的一致")
	reserved, err := model.TryReserveTokenQuota(quoteTextSubKeyID, quoteSubKey(quoteTextSubKeyID), res.Data.RequiredQuota, false)
	require.NoError(t, err)
	require.False(t, reserved, "报价不预留额度，即时写账时须重新核对主库")
	current, err := model.GetTokenByKey(quoteSubKey(quoteTextSubKeyID), false)
	require.NoError(t, err)
	assert.Equal(t, cached.RemainQuota, current.RemainQuota, "退回本次缓存预占")
	assert.Equal(t, cached.UsedQuota, current.UsedQuota)
	var row model.Token
	require.NoError(t, db.First(&row, quoteTextSubKeyID).Error)
	assert.Equal(t, 1, row.RemainQuota, "主库不透支")
	assert.Equal(t, cached.UsedQuota, row.UsedQuota)
}

func TestQuotePreConsume_TextQuoteSubKeyColdCacheStillAffordable(t *testing.T) {
	db := useQuoteRatioPricing(t)
	useQuoteRedis(t, false)
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 70, false)
	recorder := postQuote(t, `{"user_id":1001,"model":"`+quoteTextModel+`","text":{"prompt_tokens":80},"sub_key_token_id":2001}`)
	require.Equal(t, http.StatusOK, recorder.Code)
	res := decodeQuoteResponse(t, recorder)
	require.True(t, res.Data.CanStart)
	require.Equal(t, 40, res.Data.RequiredQuota)
	reserved, err := model.TryReserveTokenQuota(quoteTextSubKeyID, quoteSubKey(quoteTextSubKeyID), res.Data.RequiredQuota, false)
	require.NoError(t, err)
	require.True(t, reserved)
	var row model.Token
	require.NoError(t, db.First(&row, quoteTextSubKeyID).Error)
	assert.Equal(t, 30, row.RemainQuota)
	cached, err := model.GetTokenByKey(quoteSubKey(quoteTextSubKeyID), false)
	require.NoError(t, err)
	assert.Equal(t, row.RemainQuota, cached.RemainQuota)
	assert.Equal(t, row.UsedQuota, cached.UsedQuota)
}

// 批量更新没落库、缓存又丢了：数据库余额是旧的，把已入队的增量补进快照再水合，不拿旧余额放行。
func TestQuotePreConsume_TextQuoteSubKeyColdCacheCountsPendingBatchDelta(t *testing.T) {
	db := useQuoteRatioPricing(t)
	server := useQuoteRedis(t, true)
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 70, false)
	_, err := model.GetTokenByKey(quoteSubKey(quoteTextSubKeyID), false)
	require.NoError(t, err)
	reserved, err := model.TryReserveTokenQuota(quoteTextSubKeyID, quoteSubKey(quoteTextSubKeyID), 60, false)
	require.NoError(t, err)
	require.True(t, reserved)
	t.Cleanup(func() {
		require.NoError(t, model.IncreaseTokenQuota(quoteTextSubKeyID, quoteSubKey(quoteTextSubKeyID), 60))
	})
	server.FlushAll() // 缓存丢了；数据库还是 70，那 60 只在批量更新的队列里

	recorder := postQuote(t, `{"user_id":1001,"model":"`+quoteTextModel+`","text":{"prompt_tokens":80},"sub_key_token_id":2001}`)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.Equal(t, service.QuoteReasonInsufficientTokenQuota, res.Data.Reason, res.Data.Message)
	assert.False(t, res.Data.CanStart)
	cached, err := model.GetTokenByKey(quoteSubKey(quoteTextSubKeyID), false)
	require.NoError(t, err)
	assert.Equal(t, 10, cached.RemainQuota, "水合出来的是补过未落库增量之后的余额")
}

// Redis 开着却读不到缓存时，数据库余额可能已经落后：按技术失败处理，不拿它猜。
func TestQuotePreConsume_TextQuoteSubKeyBalanceUnknownWhenRedisIsDown(t *testing.T) {
	db := useQuoteRatioPricing(t)
	server := useQuoteRedis(t, true)
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 70, false)
	_, err := model.GetTokenByKey(quoteSubKey(quoteTextSubKeyID), false)
	require.NoError(t, err)
	server.Close()

	recorder := postQuote(t, `{"user_id":1001,"model":"`+quoteTextModel+`","text":{"prompt_tokens":80},"sub_key_token_id":2001}`)

	require.Equal(t, http.StatusInternalServerError, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.Equal(t, "internal_error", res.Data.Reason, res.Data.Message)
	assert.False(t, res.Data.CanStart, "拿不到权威余额时不能放行")
}

// 令牌带分组时按令牌分组计价，与鉴权写进上下文的分组一致；auto 分组要到选渠道时才知道，按用户分组算。
func TestQuotePreConsume_TextQuoteSubKeyGroupPricing(t *testing.T) {
	cases := []struct {
		name       string
		tokenGroup string
		want       int
	}{
		{"令牌分组 vip 按 vip 的倍率", "vip", 80},
		{"令牌分组 auto 按用户分组的倍率", "auto", 120},
		{"令牌没有分组按用户分组的倍率", "", 120},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupQuoteControllerTest(t)
			seedQuoteUser(t, db, quoteTextUserID, int(quoteTextWallet))
			setQuotePricing(t, `{}`, fmt.Sprintf(`{"%s":0.5}`, quoteTextModel), fmt.Sprintf(`{"%s":2}`, quoteTextModel))
			// 用户分组 default 的倍率是 3，vip 的是 2，auto 没有配置。
			savedGroupRatio := ratio_setting.GroupRatio2JSONString()
			t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(savedGroupRatio)) })
			require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":3,"vip":2,"auto":1}`))
			require.NoError(t, db.Create(&model.Token{
				Id: quoteTextSubKeyID, UserId: quoteTextUserID, Key: quoteSubKey(quoteTextSubKeyID), Name: "quote-sub-key",
				Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 1000, Group: tc.tokenGroup,
			}).Error)

			recorder := postQuote(t, `{"user_id":1001,"model":"`+quoteTextModel+`","text":{"prompt_tokens":80},"sub_key_token_id":2001}`)

			require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
			res := decodeQuoteResponse(t, recorder)
			assert.Equal(t, "ok", res.Data.Reason, res.Data.Message)
			assert.Equal(t, tc.want, res.Data.RequiredQuota, "80 prompt tokens × 0.5 × 分组倍率")
		})
	}
}

// 流式扫描按 JSON 语义只数顶层 text 成员的值：键按解码规则还原，值到哪里为止按形状定。
// 逐字节读、小块读与整段读的结果一致，单次底层 Read 不超过一个块。
func TestTextQuoteBodyLimiterCountsOnlyTopLevelTextValue(t *testing.T) {
	const limit = 10
	type chunk struct {
		name    string
		size    int // 底层每次最多交出的字节数；0 表示不限
		bounded bool
	}
	cases := []struct {
		name     string
		body     string
		value    int64 // text 的值的字节数
		exceeded bool
	}{
		{name: "没有 text 成员", body: `{"prompt":"hello world"}`, value: 0},
		{name: "嵌套对象里的 text", body: `{"body":{"text":"0123456789A"}}`, value: 0},
		{name: "嵌套数组里的 text", body: `{"a":[1,{"text":"0123456789A"}]}`, value: 0},
		{name: "值字符串等于 text", body: `{"prompt":"text","x":"0123456789ABCDEF"}`, value: 0},
		{name: "字符串里的转义写法", body: `{"prompt":"a \"text\": b","x":"0123456789ABCDEF"}`, value: 0},
		{name: "形似的键 te\\nxt", body: `{"te\nxt":"0123456789A","x":1}`, value: 0},
		{name: "形似的键 te\\txt", body: `{"te\txt":"0123456789A"}`, value: 0},
		{name: "形似的键 te\\\\xt", body: `{"te\\xt":"0123456789A"}`, value: 0},
		{name: "形似的键 te\\u0079t", body: `{"te\u0079t":"0123456789A"}`, value: 0},
		{name: "代理项转义的键不是 text", body: `{"te\ud83d\ude00t":"0123456789A"}`, value: 0},
		{name: "顶层值不是键", body: `["text"]`, value: 0},
		{name: "字符串值正好等于上限", body: `{"text":"01234567"}`, value: 10},
		{name: "冒号后的空白不算", body: `{"text": "0123456"}`, value: 9},
		{name: "数组值正好等于上限", body: `{"text":[1,2,3456],"x":1}`, value: 10},
		{name: "值为 null", body: `{"text":null}`, value: 4},
		{name: "值为 false", body: `{"text":false,"x":1}`, value: 5},
		{name: "数字后面的空白不算", body: `{"text":512 }`, value: 3},
		{name: "值后面的成员不计", body: `{"text":"0123456","pad":"xxxx"}`, value: 9},
		{name: "对象值里面的空白算、值后面的不算", body: `{"text":{"a": "x"} ,"x":1}`, value: 10},
		{name: "字符串值超过上限", body: `{"text":"012345678"}`, value: 11, exceeded: true},
		{name: "数组值超过上限", body: `{"text":[1,2,34567],"x":1}`, value: 11, exceeded: true},
		{name: "带转义的字符串值按原文字节算", body: `{"text":"012345\n6"}`, value: 11, exceeded: true},
		{name: "对象里的字符串含收尾括号与转义引号", body: `{"text":{"a":"}]\\""}}`, value: 14, exceeded: true},
		{name: "转义键 te\\u0078t", body: `{"te\u0078t":"0123456789A"}`, value: 12, exceeded: true},
		{name: "四个字符全部转义的键", body: `{"\u0074\u0065\u0078\u0074":"0123456789A"}`, value: 12, exceeded: true},
		{name: "键名不分大小写", body: `{"TEXT":"0123456789A"}`, value: 12, exceeded: true},
		{name: "键与冒号之间有空白", body: `{"Text" : "0123456789A"}`, value: 12, exceeded: true},
		{name: "text 是最后一个成员", body: `{"a":1,"text":"0123456789A"}`, value: 12, exceeded: true},
		{name: "第二个 text 重新计数", body: `{"text":"0123456","text":"012345678"}`, value: 11, exceeded: true},
		// text 之前的非 text 字符串（顶层值、嵌套值、嵌套键、顶层转义键）含常规 JSON 转义：
		// 快速跳过路径不能把转义序列的其余字节跳过去，否则扫描器失步、认不出顶层 text。
		{name: "text 之前的字符串值含 \\n 转义", body: `{"x":"a\nb","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的字符串值含 \\t 转义", body: `{"x":"a\tb","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的字符串值含 \\r 转义", body: `{"x":"a\rb","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的字符串值含 \\b 转义", body: `{"x":"a\bb","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的字符串值含 \\f 转义", body: `{"x":"a\fb","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的字符串值含 \\u003c 转义", body: `{"x":"a\u003cb","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的字符串值含 \\/ 转义", body: `{"x":"a\/b","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的字符串值含 \\\" 转义", body: `{"x":"a\"b","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的字符串值含 \\\\ 转义", body: `{"x":"a\\b","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的字符串值含代理对转义", body: `{"x":"\ud83d\ude00","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的顶层字符串值含转义", body: `{"prompt":"a\nb\u003c","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的嵌套键与嵌套值含转义", body: `{"a":{"k\n1":"v\t2","w\u003c":"x\/y"},"text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的顶层键含转义", body: `{"a\nb":"x","text":"0123456789A"}`, exceeded: true},
		{name: "text 之前的转义字符串、值在上限内", body: `{"x":"a\nb\u003c\/\"\\","text":"0123456"}`, value: 9},
		{name: "text 之后的转义字符串不影响计数", body: `{"text":"0123456789A","z":"a\nb"}`, exceeded: true},
	}
	chunks := []chunk{{name: "整段读"}, {name: "每次读 1 字节", size: 1, bounded: true}, {name: "每次读 3 字节", size: 3, bounded: true}, {name: "每次读 7 字节", size: 7, bounded: true}}

	for _, tc := range cases {
		for _, ch := range chunks {
			t.Run(tc.name+"/"+ch.name, func(t *testing.T) {
				var source io.Reader = strings.NewReader(tc.body)
				// size 是这一种读法里底层最多多读的字节数。
				size := textQuoteReadChunk
				if ch.bounded {
					source = &chunkedReader{r: source, size: ch.size}
					size = ch.size
				}
				counting := &countingQuoteBody{r: source}
				limiter := &textQuoteBodyLimiter{r: counting, limit: limit}

				got, err := io.ReadAll(limiter)

				assert.LessOrEqual(t, counting.maxAsk, textQuoteReadChunk, "单次底层 Read 不超过一个块")
				if tc.exceeded {
					require.ErrorIs(t, err, errTextQuoteBodyTooLarge)
					assert.Equal(t, int64(limit+1), limiter.textRead, "数到超限的那个字节就停")
					assert.Equal(t, tc.body[:len(got)], string(got), "出错前交出的字节必须与原文一致")
					// 底层最多多读一块：还没进到 text 的值时按块预读，进去之后每块按剩余额度截断。
					assert.LessOrEqual(t, counting.read, int64(len(got)+size), "超限后不把后面的内容读完")
					_, err = limiter.Read(make([]byte, 1))
					assert.ErrorIs(t, err, errTextQuoteBodyTooLarge, "超限后继续读仍是同一个错误")
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.body, string(got))
				assert.Equal(t, tc.value, limiter.textRead, "text 的值按原文字节数")
				assert.False(t, limiter.exceeded)
			})
		}
	}
}

// 没有 text 的请求体不限长，但单次底层 Read 仍按块喂，不一次把整个请求体预读进来。
func TestTextQuoteBodyLimiterFeedsBigBodiesInChunks(t *testing.T) {
	body := `{"pad":"` + strings.Repeat("x", 200<<10) + `"}`
	counting := &countingQuoteBody{r: strings.NewReader(body)}
	limiter := &textQuoteBodyLimiter{r: counting, limit: 10}

	got, err := io.ReadAll(limiter)

	require.NoError(t, err)
	assert.Equal(t, body, string(got), "交给解码器的字节不变")
	assert.LessOrEqual(t, counting.maxAsk, textQuoteReadChunk)
	assert.GreaterOrEqual(t, counting.asks, len(body)/textQuoteReadChunk, "按块读，不是一次读完")
	assert.Zero(t, limiter.textRead)
}

// text 的值比上限长出好几个块时：进入值之后每次底层 Read 都按剩余额度截断，读到上限多一个字节就停，
// 不会把解码器要的那一大块预读进来。
func TestTextQuoteBodyLimiterStopsReadingOneBytePastTheLimit(t *testing.T) {
	limit := int64(40 << 10)
	const prefix = `{"user_id":1001,"text":`
	body := prefix + `{"pad":"` + strings.Repeat("a", 100<<10) + `"}}`
	counting := &countingQuoteBody{r: strings.NewReader(body)}
	limiter := &textQuoteBodyLimiter{r: counting, limit: limit}

	_, err := io.ReadAll(limiter)

	require.ErrorIs(t, err, errTextQuoteBodyTooLarge)
	assert.Equal(t, limit+1, limiter.textRead)
	assert.Equal(t, int64(len(prefix))+limit+1, counting.read, "只读到上限多一个字节")
	assert.LessOrEqual(t, counting.maxAsk, textQuoteReadChunk, "单次底层 Read 不超过一个块")
}

// chunkedReader 让底层每次最多交出 size 个字节，用来把键名、冒号与值的开头切在不同读之间。
type chunkedReader struct {
	r    io.Reader
	size int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(p) > r.size {
		p = p[:r.size]
	}
	return r.r.Read(p)
}
