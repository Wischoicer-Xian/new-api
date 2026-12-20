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

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// ─── WIS-460 / #83 N1：预检报价的 HTTP 契约 ───
//
// 三组用例：
//  1. 图片路径逐字节不变：既有图片调用方的请求里本来就会带 promptTokens、maxTokens，文本报价只能由
//     text 成员触发。这里把「不带 text 的请求」在 N1 之前的状态码与响应体原文存成 golden。
//  2. 文本报价的字段与手算期望值；防漂移（与真实预扣逐项相等）在 relay/request_billing_test.go。
//  3. text 的上限、非法入参，以及报价只读。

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
		&model.User{}, &model.Token{}, &model.TokenQuotaHold{}, &model.UserSubscription{}, &model.Log{},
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

// 报价只读（C54）：不预占、不写日志、不扣费，钱包、子 Key、订阅与在途预占前后恒等。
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
	assert.Zero(t, logs, "报价不写日志")
	assert.Zero(t, holds, "报价不留在途预占")
}

// countingQuoteBody 统计入口实际从请求体读进来多少字节。
type countingQuoteBody struct {
	r    io.Reader
	read int64
}

func (b *countingQuoteBody) Read(p []byte) (int, error) {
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

// text 超限在读到上限时就回 413，不把后面的内容读完。
func TestQuotePreConsume_TextQuoteOverLimitIsRejectedBeforeReadingTheWholeBody(t *testing.T) {
	useQuoteRatioPricing(t)
	limit := service.TextQuoteMaxBytes
	body := `{"user_id":1001,"text":` + quoteTextWithPadding(limit) + `,"pad":"` + strings.Repeat("x", 8<<20) + `"}`
	require.Greater(t, len(body), 8<<20)

	recorder, counting := postQuoteCounting(t, body)

	require.Equal(t, http.StatusRequestEntityTooLarge, recorder.Code, recorder.Body.String())
	res := decodeQuoteResponse(t, recorder)
	assert.False(t, res.Success)
	assert.Equal(t, "request_body_too_large", res.Code)
	assert.Contains(t, res.Message, fmt.Sprint(limit))
	assert.Less(t, counting.read, int64(3*limit), "8 MiB 以上的请求体只读到 text 超限处附近")
	t.Logf("request body %d bytes, read %d bytes before rejecting", len(body), counting.read)
}

// text 成员的值正好等于上限时放行，多一个字节就 413；冒号后的空白不算在值里。
func TestQuotePreConsume_TextQuoteUpToLimitIsAccepted(t *testing.T) {
	db := useQuoteRatioPricing(t)
	withQuoteCountToken(t, true)
	seedQuoteSubKey(t, db, quoteTextSubKeyID, quoteTextUserID, 100000000, true)
	limit := service.TextQuoteMaxBytes
	const prefix, suffix = `{"model":"` + quoteTextModel + `","messages":[{"role":"user","content": "`, `"}]}`
	text := prefix + strings.Repeat("a", limit-len(prefix)-len(suffix)) + suffix
	require.Len(t, text, limit)

	recorder := postQuote(t, `{"user_id":1001,"text": `+text+`}`)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.Equal(t, "ok", decodeQuoteResponse(t, recorder).Data.Reason)

	recorder = postQuote(t, `{"user_id":1001,"text": `+text[:len(text)-4]+"a"+text[len(text)-4:]+`}`)
	assert.Equal(t, http.StatusRequestEntityTooLarge, recorder.Code)
	assert.Equal(t, "request_body_too_large", decodeQuoteResponse(t, recorder).Code)
}

// 流式扫描只认未转义的顶层键；别的写法读完后由精确校验兜底，一样回 413。
func TestQuotePreConsume_TextQuoteWithEscapedKeyIsStillRejectedOverLimit(t *testing.T) {
	useQuoteRatioPricing(t)
	body := `{"user_id":1001,"te\u0078t":` + quoteTextWithPadding(service.TextQuoteMaxBytes) + `}`

	recorder := postQuote(t, body)

	require.Equal(t, http.StatusRequestEntityTooLarge, recorder.Code, recorder.Body.String())
	assert.Equal(t, "request_body_too_large", decodeQuoteResponse(t, recorder).Code)
}

// 文本报价的入参非法时回 400 与稳定错误码。
func TestQuotePreConsume_TextQuoteInvalidInputReturnsBadRequest(t *testing.T) {
	overLimit := common.MaxQuota/2 + 1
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
		{"sub_key_token_id 为负", `{"user_id":1001,"text":{"prompt_tokens":640},"sub_key_token_id":-1}`},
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

// 流式扫描只在顶层读到 text 成员后计字节数，值本身多少字节就算多少；逐字节读与整段读结果一致。
func TestTextQuoteBodyLimiterCountsOnlyTopLevelTextValue(t *testing.T) {
	const limit = 10
	type chunk struct {
		name    string
		size    int
		bounded bool
	}
	cases := []struct {
		name     string
		body     string
		exceeded bool
	}{
		{name: "没有 text 成员", body: `{"prompt":"hello world"}`},
		{name: "嵌套对象里的 text", body: `{"body":{"text":"0123456789A"}}`},
		{name: "值字符串等于 text", body: `{"prompt":"text","x":"0123456789ABCDEF"}`},
		{name: "字符串里的转义写法", body: `{"prompt":"a \"text\": b","x":"0123456789ABCDEF"}`},
		{name: "text 的值正好等于上限", body: `{"text":"0123456"}`},
		{name: "冒号后的空白不算在值里", body: `{"text": "0123456"}`},
		{name: "值后面的成员不计", body: `{"text":"0123456","pad":"` + strings.Repeat("x", 4096) + `"}`},
		{name: "容器值正好等于上限", body: `{"text":[1,2,3456],"x":1}`},
		{name: "值为 null", body: `{"text":null}`},
		{name: "字符串值超过上限", body: `{"text":"0123456789A"}`, exceeded: true},
		{name: "值加空白后超过上限", body: `{"text": "012345678"}`, exceeded: true},
		{name: "数组值超过上限", body: `{"text":[1,2,34567],"x":1}`, exceeded: true},
		{name: "字符串里的括号与逗号不是值的结尾", body: `{"text":"a}b,012345"}`, exceeded: true},
		{name: "键名大小写与解码器一致", body: `{"TEXT":"0123456789A"}`, exceeded: true},
		{name: "键与冒号之间有空白", body: `{"Text" : "0123456789A"}`, exceeded: true},
		{name: "text 是最后一个成员", body: `{"a":1,"text":"0123456789A"}`, exceeded: true},
	}
	chunks := []chunk{{name: "整段读"}, {name: "每次读 1 字节", size: 1, bounded: true}, {name: "每次读 3 字节", size: 3, bounded: true}}

	for _, tc := range cases {
		for _, ch := range chunks {
			t.Run(tc.name+"/"+ch.name, func(t *testing.T) {
				var source io.Reader = strings.NewReader(tc.body)
				if ch.bounded {
					source = &chunkedReader{r: source, size: ch.size}
				}
				counting := &countingQuoteBody{r: source}
				limiter := &textQuoteBodyLimiter{r: counting, limit: limit}

				got, err := io.ReadAll(limiter)

				if tc.exceeded {
					require.ErrorIs(t, err, errTextQuoteBodyTooLarge)
					assert.Equal(t, tc.body[:len(got)], string(got), "出错前交出的字节必须与原文一致")
					if ch.bounded {
						// 底层最多读到超限字节所在的那一块，不再往后读。
						assert.LessOrEqual(t, counting.read, int64(len(got)+ch.size-1), "超限后不再把后面的内容读完")
					}
					_, err = limiter.Read(make([]byte, 1))
					assert.ErrorIs(t, err, errTextQuoteBodyTooLarge, "超限后继续读仍是同一个错误")
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tc.body, string(got))
				assert.False(t, limiter.exceeded)
			})
		}
	}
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
