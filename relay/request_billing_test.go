package relay

import (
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
