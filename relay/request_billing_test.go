package relay

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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
	"github.com/alicebob/miniredis/v2"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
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
	require.NoError(t, database.AutoMigrate(&model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.User{}, &model.Token{}, &model.TokenQuotaHold{}))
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
	require.NoError(t, database.AutoMigrate(&model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.User{}, &model.Token{}, &model.TokenQuotaHold{}, &model.UserSubscription{},
		&model.SubscriptionPlan{}, &model.SubscriptionPreConsumeRecord{}))
	require.NoError(t, model.PurgeSubscriptionPlanCache())
	previousRedis, previousBatch := common.RedisEnabled, common.BatchUpdateEnabled
	common.RedisEnabled, common.BatchUpdateEnabled = false, false
	previousCountToken := constant.CountToken
	t.Cleanup(func() {
		common.RedisEnabled, common.BatchUpdateEnabled = previousRedis, previousBatch
		constant.CountToken = previousCountToken
		require.NoError(t, model.PurgeSubscriptionPlanCache())
	})
	// 列别名（commonGroupCol 等）正常由 model.InitDB 初始化；报价读用户分组与设置要用到。
	model.InitCol()

	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	savedPrice, savedRatio, savedCompletion := ratio_setting.ModelPrice2JSONString(), ratio_setting.ModelRatio2JSONString(), ratio_setting.CompletionRatio2JSONString()
	savedGroupRatio := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(savedPrice))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatio))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(savedCompletion))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(savedGroupRatio))
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})
	// 信任额度旁路会让真实路径不预扣（FinalPreConsumedQuota 为 0）。要比的是估算出的预扣额，所以关掉它。
	quotaSetting := operation_setting.GetQuotaSetting()
	previousTrust, previousFreePreConsume := quotaSetting.TrustQuotaUSD, quotaSetting.EnableFreeModelPreConsume
	quotaSetting.TrustQuotaUSD = 0
	t.Cleanup(func() {
		quotaSetting.TrustQuotaUSD = previousTrust
		quotaSetting.EnableFreeModelPreConsume = previousFreePreConsume
	})

	// 三种计价：比率（输入 2、输出 2×3=6 个内部额度每 token）、按次（0.05 美元 = 25000）、
	// tiered 表达式（输入 1、输出 5 个内部额度每 token）；另一个 tiered 表达式按 len 分档，
	// 输出上限会改变档位与预扣额。
	// 表达式写进 JSON 配置，内部双引号按 JSON 转义。
	const tieredExpr = `tier(\"default\", p * 2 + c * 10)`
	const tieredLenExpr = `len <= 1000 ? tier(\"short\", p * 2) : tier(\"long\", p * 4)`
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": `{"parity-tiered":"tiered_expr","parity-tiered-len":"tiered_expr"}`,
		"billing_setting.billing_expr": `{"parity-tiered":"` + tieredExpr + `","parity-tiered-len":"` + tieredLenExpr + `"}`,
	}))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"parity-call":0.05}`))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"parity-ratio":2,"parity-gpt":2,"parity-claude":2,"parity-free":0}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"parity-ratio":3,"parity-gpt":3,"parity-claude":3,"parity-free":3}`))
	// vip 分组的倍率是 2：带 vip 分组的令牌在真实路径里按 vip 计价。
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":2}`))

	// remain 是子 Key 余额：over(n) 表示比输入预扣多 n，fixed(n) 表示固定值。refused 表示真实预扣与报价
	// 都必须拒绝，以及两边各报什么码：子 Key 付不起（连输入加一个输出 token 都付不起，或按次价高于余额），
	// 或者金额为 0 的付费请求撞上空钱包。
	type refusal struct{ quoteReason, realCode string }
	tokenRefused := refusal{service.QuoteReasonInsufficientTokenQuota, string(types.ErrorCodePreConsumeTokenQuotaFailed)}
	walletRefused := refusal{"insufficient_user_quota", string(types.ErrorCodeInsufficientUserQuota)}
	over := func(extra int) func(int) int {
		return func(base int) int { return base + extra }
	}
	fixed := func(quota int) func(int) int {
		return func(int) int { return quota }
	}
	fixedSub := func(remain int64) func(int) int64 {
		return func(int) int64 { return remain }
	}
	rich, tightened := fixed(1_000_000), over(2001)
	cases := []struct {
		name       string
		model      string
		countToken bool
		maxTokens  string
		strict     bool
		remain     func(inputBase int) int
		// wallet 是钱包余额，0 表示空钱包；tokenGroup 是令牌分组；freeModel 关掉「免费模型不预扣」的开关，
		// 让零倍率模型成为真实路径认定的免费模型。
		wallet     int
		tokenGroup string
		freeModel  bool
		refused    refusal
		// preference 是用户计费偏好，空表示 wallet_only。subscription 非 nil 时给用户种一张活跃订阅，
		// 剩余额度按它算；allowOverflow 是订阅耗尽后是否允许回退钱包。
		preference    string
		subscription  func(inputBase int) int64
		allowOverflow bool
		// walletEmpty 强制保留 0 钱包：默认 0 钱包只留给 refused 为 walletRefused 的用例，其余补成大额。
		walletEmpty bool
	}{
		{name: "ratio/unstrict/with max_tokens", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, remain: rich},
		{name: "ratio/unstrict/without max_tokens", model: "parity-ratio", countToken: true, remain: rich},
		{name: "ratio/strict/max_tokens within balance", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: rich},
		{name: "ratio/strict/max_tokens tightened", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":100000`, strict: true, remain: tightened},
		{name: "ratio/strict/default max_tokens injected", model: "parity-ratio", countToken: true, strict: true, remain: rich},
		{name: "ratio/strict/default max_tokens tightened", model: "parity-ratio", countToken: true, strict: true, remain: tightened},
		{name: "ratio/strict/explicit zero", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":0`, strict: true, remain: rich},
		{name: "ratio/strict/token estimation off", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, strict: true, remain: rich},
		{name: "ratio/strict/below input cost", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: over(-10), refused: tokenRefused},
		// 真实路径用原始模型名选分词器：GPT 系用 tiktoken，Claude 系用它自己的估算权重，都与未知模型的估算不同。
		{name: "ratio/strict/gpt family tokenizer", model: "parity-gpt", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: rich},
		{name: "ratio/unstrict/claude family tokenizer", model: "parity-claude", countToken: true, remain: rich},
		{name: "per_request/unstrict", model: "parity-call", countToken: true, maxTokens: `,"max_tokens":512`, remain: rich},
		{name: "per_request/strict", model: "parity-call", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: rich},
		{name: "per_request/strict/below price", model: "parity-call", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: fixed(20000), refused: tokenRefused},
		// 准入：金额为 0 的付费请求不是免费，真实预扣照样建计费会话，钱包要正余额。
		{name: "ratio/unstrict/token estimation off/wallet empty", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: rich, refused: walletRefused},
		{name: "ratio/unstrict/token estimation off/wallet positive", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: rich, wallet: 5},
		{name: "ratio/strict/explicit zero/wallet empty", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":0`, strict: true, remain: rich, refused: walletRefused},
		{name: "ratio/strict/explicit zero/wallet positive", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":0`, strict: true, remain: rich, wallet: 5},
		{name: "ratio/free model/wallet empty", model: "parity-free", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: fixed(0), freeModel: true},
		{name: "ratio/strict/token group vip", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: rich, tokenGroup: "vip"},
		// 钱包与子 Key 同时不够时报哪一个，照真实路径的先后：钱包分支先查钱包余额，所以都报钱包额度不足；
		// 钱包够了才预扣令牌。预扣额为 0 时钱包分支不碰令牌，子 Key 透支也照常放行。
		{name: "ratio/unstrict/below pre-consume", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, remain: over(-10), refused: tokenRefused},
		{name: "ratio/unstrict/below pre-consume/wallet empty", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, remain: over(-10), refused: walletRefused},
		{name: "per_request/strict/below price/wallet empty", model: "parity-call", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: fixed(20000), refused: walletRefused},
		{name: "ratio/unstrict/explicit zero/overdrawn sub key", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":0`, remain: fixed(-10), wallet: 5},
		{name: "tiered/unstrict", model: "parity-tiered", countToken: true, maxTokens: `,"max_tokens":512`, remain: rich},
		{name: "tiered/strict/max_tokens within balance", model: "parity-tiered", countToken: true, maxTokens: `,"max_tokens":512`, strict: true, remain: rich},
		{name: "tiered/strict/max_tokens tightened", model: "parity-tiered", countToken: false, maxTokens: `,"max_tokens":100000`, strict: true, remain: fixed(7500)},
		{name: "tiered/strict/default max_tokens tightened", model: "parity-tiered", countToken: false, strict: true, remain: fixed(7500)},
		{name: "tiered/strict/token estimation on", model: "parity-tiered", countToken: true, maxTokens: `,"max_tokens":100000`, strict: true, remain: over(5000)},
		// tiered 按 len 分档：输出上限把 Len = prompt + 输出上限 推过档位，预扣额随之上台阶；
		// 两路的金额与 includes_output_tokens 都要一致。
		{name: "tiered len/strict/max_tokens in short tier", model: "parity-tiered-len", countToken: true, maxTokens: `,"max_tokens":100`, strict: true, remain: rich},
		{name: "tiered len/strict/max_tokens crosses tier", model: "parity-tiered-len", countToken: true, maxTokens: `,"max_tokens":500`, strict: true, remain: rich},
		// 订阅出资：预扣额以真实路径为准。订阅预扣至少 1（subConsume = max(预扣额, 1)），
		// 金额为 0 的请求真实预扣也是 1，报价的 required_quota 同样是 1。
		{name: "subscription_first/positive amount/covered", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, remain: rich, preference: "subscription_first", subscription: fixedSub(1_000_000)},
		{name: "subscription_first/zero amount/covered", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: rich, preference: "subscription_first", subscription: fixedSub(1_000_000)},
		{name: "subscription_only/positive amount/covered", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, remain: rich, preference: "subscription_only", subscription: fixedSub(1_000_000)},
		{name: "wallet_first/zero amount/wallet positive", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: rich, wallet: 5, preference: "wallet_first", subscription: fixedSub(1_000_000)},
		{name: "wallet_first/zero amount/wallet empty, subscription covered", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: rich, preference: "wallet_first", subscription: fixedSub(1_000_000), walletEmpty: true},
		{name: "subscription_only/subscription empty/token sufficient", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: rich, preference: "subscription_only", subscription: fixedSub(0), refused: walletRefused},
		{name: "subscription_first/zero amount/subscription empty", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: rich, preference: "subscription_first", subscription: fixedSub(0), refused: walletRefused},
		// 订阅尝试先预扣令牌，至少 1（金额为 0 也是）；令牌不够时真实路径报令牌，不报订阅额度。
		{name: "subscription_first/zero amount/subscription empty/token cannot afford 1", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: fixed(0), preference: "subscription_first", subscription: fixedSub(0), refused: tokenRefused, walletEmpty: true},
		{name: "subscription_first/subscription exhausted/overflow not allowed/token insufficient", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, remain: fixed(0), preference: "subscription_first", subscription: fixedSub(0), refused: tokenRefused},
		// 订阅耗尽且允许钱包溢出：真实路径先试订阅（令牌按 max(预扣额,1) 预扣），令牌不够先报令牌；
		// 令牌够了才回退钱包，钱包不够报钱包额度。报价的先后与结果与之对齐。
		{name: "subscription_first/subscription exhausted/overflow/wallet empty/token insufficient", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: fixed(0), preference: "subscription_first", subscription: fixedSub(0), allowOverflow: true, refused: tokenRefused, walletEmpty: true},
		{name: "subscription_first/subscription exhausted/overflow/wallet empty/token sufficient", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: rich, preference: "subscription_first", subscription: fixedSub(0), allowOverflow: true, refused: walletRefused},
		{name: "subscription_first/subscription exhausted/overflow/wallet positive/zero amount/token cannot afford 1", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: fixed(0), wallet: 5, preference: "subscription_first", subscription: fixedSub(0), allowOverflow: true, refused: tokenRefused},
		{name: "subscription_first/subscription exhausted/overflow/wallet positive/zero amount/token sufficient", model: "parity-ratio", countToken: false, maxTokens: `,"max_tokens":512`, remain: over(1000), wallet: 5, preference: "subscription_first", subscription: fixedSub(0), allowOverflow: true},
		{name: "subscription_first/subscription exhausted/overflow/wallet insufficient/token insufficient", model: "parity-ratio", countToken: true, maxTokens: `,"max_tokens":512`, remain: fixed(0), wallet: 5, preference: "subscription_first", subscription: fixedSub(0), allowOverflow: true, refused: tokenRefused},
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
			wallet := tc.wallet
			if wallet == 0 && !tc.walletEmpty && tc.refused != walletRefused {
				wallet = 100_000_000
			}
			pref := tc.preference
			if pref == "" {
				pref = "wallet_only"
			}
			quotaSetting.EnableFreeModelPreConsume = !tc.freeModel
			usingGroup := "default"
			if tc.tokenGroup != "" {
				usingGroup = tc.tokenGroup
			}
			require.NoError(t, database.Create(&model.User{
				Id: userID, Username: fmt.Sprintf("parity-user-%d", userID), Role: common.RoleCommonUser,
				Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, Quota: wallet, AffCode: fmt.Sprintf("AFF%d", userID),
				Setting: `{"billing_preference":"` + pref + `"}`,
			}).Error)
			require.NoError(t, database.Create(&model.Token{
				Id: tokenID, UserId: userID, Key: fmt.Sprintf("parity-key-%d", tokenID), Status: common.TokenStatusEnabled,
				ExpiredTime: -1, RemainQuota: remain, StrictQuotaCap: tc.strict, Group: tc.tokenGroup,
			}).Error)
			if tc.subscription != nil {
				const subTotal int64 = 1_000_000
				planID, subID := 7500+i, 7600+i
				subRemain := tc.subscription(inputBase)
				now := model.GetDBTimestamp()
				require.NoError(t, database.Create(&model.SubscriptionPlan{
					Id: planID, Title: fmt.Sprintf("parity-plan-%d", planID), DurationUnit: model.SubscriptionDurationDay,
					DurationValue: 1, TotalAmount: subTotal, QuotaResetPeriod: model.SubscriptionResetNever,
					AllowWalletOverflow: common.GetPointer(tc.allowOverflow), Enabled: true,
				}).Error)
				require.NoError(t, database.Create(&model.UserSubscription{
					Id: subID, UserId: userID, PlanId: planID, AmountTotal: subTotal, AmountUsed: subTotal - subRemain,
					StartTime: now - 60, EndTime: now + 3600, Status: "active", AllowWalletOverflow: tc.allowOverflow,
				}).Error)
			}

			// 照鉴权与分发中间件写入的上下文键（middleware/auth.go SetupContextForToken、distributor）。
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("id", userID)
			c.Set(string(constant.ContextKeyUserGroup), "default")
			// 鉴权时令牌带分组就按令牌分组（middleware/auth.go：tokenGroup 非空则覆盖用户分组）。
			c.Set(string(constant.ContextKeyUsingGroup), usingGroup)
			c.Set(string(constant.ContextKeyTokenId), tokenID)
			c.Set(string(constant.ContextKeyTokenKey), fmt.Sprintf("parity-key-%d", tokenID))
			c.Set(string(constant.ContextKeyTokenUnlimited), false)
			c.Set(string(constant.ContextKeyTokenStrictQuotaCap), tc.strict)
			c.Set("token_quota", remain)
			common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: pref})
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
			if tc.refused != (refusal{}) {
				require.Equal(t, tc.refused.quoteReason, quote.Reason, quote.Message)
				assert.False(t, quote.CanStart)
			} else {
				require.Equal(t, "ok", quote.Reason, quote.Message)
			}
			assert.Equal(t, remain, remainQuota(), "报价不预占子 Key")
			assert.Equal(t, wallet, userQuota(), "报价不预扣钱包")

			// 再走真实预扣。
			apiErr := PrepareRequestBilling(c, info)
			if tc.refused != (refusal{}) {
				require.NotNil(t, apiErr, "真实预扣必须拒绝")
				assert.Equal(t, types.ErrorCode(tc.refused.realCode), apiErr.GetErrorCode())
				assert.Equal(t, remain, remainQuota(), "被拒的请求不预占")
				assert.Equal(t, wallet, userQuota(), "被拒的请求不预扣")
				return
			}
			require.Nil(t, apiErr)
			assert.Equal(t, "text", quote.QuoteKind)
			assert.Equal(t, info.GetStrictPromptTokens(), *quote.PromptTokens, "prompt token 数与真实估算一致")
			assert.Equal(t, info.FinalPreConsumedQuota, quote.RequiredQuota, "预扣额与真实预扣一致")
			assert.Equal(t, info.BillingSource, quote.FundingSource, "资金来源与真实预扣一致")
			assert.Equal(t, remain-info.FinalPreConsumedQuota, remainQuota(), "子 Key 实扣等于报价")
			wantWallet := wallet
			if info.BillingSource == service.BillingSourceWallet {
				wantWallet = wallet - info.FinalPreConsumedQuota
			}
			assert.Equal(t, wantWallet, userQuota(), "钱包实扣等于报价")
			if tc.strict {
				effective := *quote.DefaultMaxTokens
				if quote.MaxTokensSource == "request" {
					effective = requested
				}
				if tc.freeModel {
					// 免费模型不做受限收紧：真实预扣整段跳过，不改写输出上限；报价照实报请求值且不计输出。
					assert.Zero(t, info.StrictMaxOutputTokens)
					assert.Equal(t, requested, effective)
				} else {
					assert.Equal(t, info.StrictMaxOutputTokens, effective, "受限子 Key 生效的输出上限与真实预扣一致")
				}
				assert.Equal(t, strings.HasPrefix(tc.model, "parity-tiered"), quote.PricingMode == "tiered_expr", "报价报告的计价方式")
				assert.Equal(t, tc.model == "parity-call", quote.PricingMode == "per_request", "报价报告的计价方式")
				// 按次价、显式 0 与免费模型不计输出上限，其余受限用例都计。
				wantOutput := tc.model != "parity-call" && tc.maxTokens != `,"max_tokens":0` && !tc.freeModel
				require.NotNil(t, quote.IncludesOutputTokens)
				assert.Equal(t, wantOutput, *quote.IncludesOutputTokens, "预扣是否计入输出上限")
			}
		})
	}
}

// 批量更新模式下数据库余额落后于缓存：鉴权与预占用的是缓存里的权威余额。报价按它判断时，
// 与真实预扣的放行和拒绝一致；按数据库余额判断会放行真实预扣拒绝的请求。
func TestPrepareRequestBillingMatchesTextQuoteWhenTokenBalanceIsNotFlushed(t *testing.T) {
	require.NoError(t, i18n.Init())
	database := setupRelayChannelDB(t)
	require.NoError(t, database.AutoMigrate(&model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.User{}, &model.Token{}, &model.TokenQuotaHold{}, &model.UserSubscription{}))
	model.InitCol()
	previousRedis, previousBatch, previousCountToken := common.RedisEnabled, common.BatchUpdateEnabled, constant.CountToken
	savedRatio, savedCompletion := ratio_setting.ModelRatio2JSONString(), ratio_setting.CompletionRatio2JSONString()
	quotaSetting := operation_setting.GetQuotaSetting()
	previousTrust := quotaSetting.TrustQuotaUSD
	t.Cleanup(func() {
		common.RedisEnabled, common.BatchUpdateEnabled, constant.CountToken = previousRedis, previousBatch, previousCountToken
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(savedRatio))
		require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(savedCompletion))
		quotaSetting.TrustQuotaUSD = previousTrust
	})

	server := miniredis.RunT(t)
	previousClient := common.RDB
	common.RDB = redis.NewClient(&redis.Options{Addr: server.Addr(), MaxRetries: -1, DialTimeout: time.Second})
	t.Cleanup(func() {
		// 读路径上的 getter 会起协程回填缓存，等它们跑完再换回全局的 Redis 客户端。
		require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 5*time.Second, 5*time.Millisecond)
		_ = common.RDB.Close()
		common.RDB = previousClient
	})
	common.RedisEnabled, common.BatchUpdateEnabled = true, true
	constant.CountToken = true
	// 模型倍率 0.5：非受限请求的预扣 = prompt token × 0.5，期望值按真实估算公式手算。
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"parity-ratio":0.5}`))
	require.NoError(t, ratio_setting.UpdateCompletionRatioByJSONString(`{"parity-ratio":2}`))

	const userID, staleTokenID, freshTokenID = 7400, 7401, 7402
	const staleKey, freshKey = "parity-stale-key", "parity-fresh-key"
	const wallet, remain, reserved = 100_000_000, 70, 60
	body := `{"model":"parity-ratio","messages":[{"role":"user","content":"` + strings.Repeat("hello ", 60) + `world"}]}`
	request := &dto.GeneralOpenAIRequest{}
	require.NoError(t, common.Unmarshal([]byte(body), request))
	meta := request.GetTokenCountMeta()
	want := (tokenkit.Count("parity-ratio", meta.CombineText) + meta.MessagesCount*3 + 3) / 2
	require.Greater(t, want, remain-reserved, "预扣要超过缓存里扣剩下的余额")
	require.LessOrEqual(t, want, remain, "预扣要在没扣过的余额之内")

	require.NoError(t, database.Create(&model.User{
		Id: userID, Username: "parity-cache-user", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, Quota: wallet, AffCode: "AFF7400",
	}).Error)
	for id, key := range map[int]string{staleTokenID: staleKey, freshTokenID: freshKey} {
		require.NoError(t, database.Create(&model.Token{
			Id: id, UserId: userID, Key: key, Status: common.TokenStatusEnabled,
			ExpiredTime: -1, RemainQuota: remain, StrictQuotaCap: false,
		}).Error)
		_, err := model.GetTokenByKey(key, false) // 照鉴权的读路径把缓存热起来
		require.NoError(t, err)
	}
	// 真实预占 60：缓存立刻扣到 10，批量模式下数据库还是 70。
	reservedOK, err := model.TryReserveTokenQuota(staleTokenID, staleKey, reserved, false)
	require.NoError(t, err)
	require.True(t, reservedOK)
	cached, err := model.GetTokenByKey(staleKey, false)
	require.NoError(t, err)
	row, err := model.GetTokenByIds(staleTokenID, userID)
	require.NoError(t, err)
	require.Equal(t, remain-reserved, cached.RemainQuota, "缓存里是扣过之后的权威余额")
	require.Equal(t, remain, row.RemainQuota, "批量更新还没落库，数据库余额是旧的")
	t.Cleanup(func() { require.NoError(t, model.IncreaseTokenQuota(staleTokenID, staleKey, reserved)) })

	cases := []struct {
		name    string
		tokenID int
		key     string
		refused bool
	}{
		{name: "数据库 70、缓存 10：报价与真实预扣都拒绝", tokenID: staleTokenID, key: staleKey, refused: true},
		{name: "缓存 70：报价与真实预扣都放行且金额相等", tokenID: freshTokenID, key: freshKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 照鉴权与分发中间件写入的上下文键；token_quota 取鉴权读到的（缓存里的）余额。
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("id", userID)
			c.Set(string(constant.ContextKeyUserGroup), "default")
			c.Set(string(constant.ContextKeyUsingGroup), "default")
			c.Set(string(constant.ContextKeyTokenId), tc.tokenID)
			c.Set(string(constant.ContextKeyTokenKey), tc.key)
			c.Set(string(constant.ContextKeyTokenUnlimited), false)
			c.Set(string(constant.ContextKeyTokenStrictQuotaCap), false)
			token, err := model.GetTokenByKey(tc.key, false)
			require.NoError(t, err)
			c.Set("token_quota", token.RemainQuota)
			common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: "wallet_only"})
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "parity-ratio")
			request, err := helper.GetAndValidateRequest(c, types.RelayFormatOpenAI)
			require.NoError(t, err)
			info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, request, nil)
			require.NoError(t, err)

			// 先报价：只读，缓存余额不动。
			quote := service.ComputePreflightQuote(c, userID, service.QuoteInput{
				Headers: info.RequestHeaders, Text: []byte(body), SubKeyTokenId: tc.tokenID,
			})
			require.Equal(t, want, quote.RequiredQuota)
			cachedAfterQuote, err := model.GetTokenByKey(tc.key, false)
			require.NoError(t, err)
			assert.Equal(t, token.RemainQuota, cachedAfterQuote.RemainQuota, "报价不改缓存余额")

			// 再走真实预扣。
			apiErr := PrepareRequestBilling(c, info)
			if tc.refused {
				require.Equal(t, service.QuoteReasonInsufficientTokenQuota, quote.Reason, quote.Message)
				assert.False(t, quote.CanStart)
				require.NotNil(t, apiErr, "真实预扣必须拒绝")
				assert.Equal(t, types.ErrorCodePreConsumeTokenQuotaFailed, apiErr.GetErrorCode())
				return
			}
			require.Equal(t, "ok", quote.Reason, quote.Message)
			require.Nil(t, apiErr)
			assert.Equal(t, info.FinalPreConsumedQuota, quote.RequiredQuota, "预扣额与真实预扣一致")
			// 真实预扣在批量更新的队列里留了增量，加回去，免得带进后面的测试。
			require.NoError(t, model.IncreaseTokenQuota(tc.tokenID, tc.key, info.FinalPreConsumedQuota))
			require.NoError(t, model.IncreaseUserQuota(userID, info.FinalPreConsumedQuota, false))
		})
	}
}
