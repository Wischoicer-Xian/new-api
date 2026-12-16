package service

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// PR-B 回归：受限子 Key 未传 max_tokens 时按剩余余额扣掉输入预扣后反推并注入上限；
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
	quota, recompute, err := ApplyStrictQuotaCap(info, meta, price.QuotaToPreConsume)
	require.NoError(t, err)
	assert.False(t, recompute)
	assert.Equal(t, 500, meta.MaxTokens, "余额 1000 扣掉输入预扣 0，每 token 输出 2 → 500")
	require.NotNil(t, request.MaxTokens)
	assert.Equal(t, uint(500), *request.MaxTokens)
	assert.Equal(t, strictCap, quota, "预扣覆盖最大可能费用")

	request = &dto.GeneralOpenAIRequest{MaxTokens: lo.ToPtr(uint(900))}
	info = &relaycommon.RelayInfo{
		Request: request, TokenStrictQuotaCap: true,
		PriceData: price, StrictTokenRemainQuota: strictCap,
	}
	meta = &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer}
	_, _, err = ApplyStrictQuotaCap(info, meta, price.QuotaToPreConsume)
	require.NoError(t, err)
	assert.Equal(t, 500, meta.MaxTokens)
	assert.Equal(t, uint(500), *request.MaxTokens)

	plain := &dto.GeneralOpenAIRequest{}
	info = &relaycommon.RelayInfo{Request: plain, PriceData: price}
	_, _, err = ApplyStrictQuotaCap(info, meta, price.QuotaToPreConsume)
	require.NoError(t, err)
	assert.Nil(t, plain.MaxTokens, "非受限 Key 不注入上限")
}

// R1 回归（阻断 5）：标准倍率模型先从余额里扣掉输入预扣再反推输出上限，不再误拒合法请求。
func TestApplyStrictQuotaCap_SubtractsPromptQuotaBeforeBudget(t *testing.T) {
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
	promptQuota := int(float64(25) * 2 * 2) // 100
	quota, _, err := ApplyStrictQuotaCap(info, meta, promptQuota)
	require.NoError(t, err)
	// 每 token 输出成本 2*3*2=12；预算 1200-100=1100 → 反推 91 token，合计 100+91*12=1192 ≤ 1200。
	assert.Equal(t, 91, meta.MaxTokens)
	require.NotNil(t, request.MaxTokens)
	assert.Equal(t, uint(91), *request.MaxTokens)
	assert.Equal(t, 1192, quota)

	// 输入预扣已把余额吃满：连一个输出 token 都付不起时按 403 拒单。
	info.StrictTokenRemainQuota = 100
	_, _, err = ApplyStrictQuotaCap(info, meta, promptQuota)
	require.ErrorIs(t, err, ErrStrictTokenQuotaInsufficient)
}

// R1 回归（阻断 5）：tiered 表达式按冻结快照反推输出上限，并要求调用方按收紧后的上限重算预扣与快照。
func TestApplyStrictQuotaCap_TieredRecomputesWithinBudget(t *testing.T) {
	expr := flatExpr // tier("default", p * 2 + c * 10)，$ / 1M tokens
	info := makeRelayInfo(expr, 1, 1000, 0)
	info.TieredBillingSnapshot.PreConsumeMultiplier = 1
	info.TokenStrictQuotaCap = true
	info.SetStrictPromptTokens(1000)
	info.StrictTokenRemainQuota = 7500 // 输入 1000*2/1e6*500000=1000；输出单价 10/1e6*500000=5
	input := billingexpr.RequestInput{Headers: map[string]string{}}
	info.BillingRequestInput = &input
	meta := &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer}
	request := &dto.GeneralOpenAIRequest{}
	info.TaskRelayInfo = &relaycommon.TaskRelayInfo{PublicTaskID: "task_public_1"}
	info.Request = request

	_, recompute, err := ApplyStrictQuotaCap(info, meta, info.FinalPreConsumedQuota)
	require.NoError(t, err)
	assert.True(t, recompute, "tiered 预扣与快照必须按收紧后的上限重算")
	// 预算 7500：输入 1000 + 输出 5/token → 1300 token。
	assert.Equal(t, 1300, meta.MaxTokens)
	require.NotNil(t, request.MaxTokens)
	assert.Equal(t, uint(1300), *request.MaxTokens)
	refreshed, err := strictTieredQuota(info, meta.MaxTokens)
	require.NoError(t, err)
	assert.Equal(t, 7500, refreshed, "反推结果必须恰好落在余额内")

	// 客户端传的 max_tokens 超过余额可支付上限时收紧。
	request.MaxTokens = lo.ToPtr(uint(999999))
	info.TieredBillingSnapshot = makeSnapshot(expr, 1, 1000, 0)
	info.TieredBillingSnapshot.PreConsumeMultiplier = 1
	meta = &types.TokenCountMeta{MaxTokens: 999999}
	_, recompute, err = ApplyStrictQuotaCap(info, meta, info.FinalPreConsumedQuota)
	require.NoError(t, err)
	assert.True(t, recompute)
	assert.Equal(t, 1300, meta.MaxTokens)

	// 客户端传的 max_tokens 在预算内时保持原值，不重算。
	request.MaxTokens = lo.ToPtr(uint(100))
	info.TieredBillingSnapshot = makeSnapshot(expr, 1, 1000, 100)
	info.TieredBillingSnapshot.PreConsumeMultiplier = 1
	meta = &types.TokenCountMeta{MaxTokens: 100}
	_, recompute, err = ApplyStrictQuotaCap(info, meta, info.FinalPreConsumedQuota)
	require.NoError(t, err)
	assert.False(t, recompute)
	assert.Equal(t, 100, meta.MaxTokens)
}

// R1 回归（重要 6）：meta 缺失与不支持的请求格式必须显式拒绝；
// 双字段同时收紧；无输出 token 维度的格式预扣不变。
func TestApplyStrictQuotaCap_GuardsAndFormats(t *testing.T) {
	price := hosttypes.PriceData{
		ModelRatio:      1,
		CompletionRatio: 2,
		GroupRatioInfo:  hosttypes.GroupRatioInfo{GroupRatio: 1},
	}
	_, _, err := ApplyStrictQuotaCap(&relaycommon.RelayInfo{TokenStrictQuotaCap: true}, nil, 0)
	require.Error(t, err)

	unsupported := &dto.BaseRequest{}
	_, _, err = ApplyStrictQuotaCap(&relaycommon.RelayInfo{
		Request: unsupported, TokenStrictQuotaCap: true, PriceData: price,
	}, &types.TokenCountMeta{}, 0)
	require.ErrorIs(t, err, errStrictQuotaCapUnsupported)

	// 双字段同时收紧，避免只改其一留下未受限的输出。
	request := &dto.GeneralOpenAIRequest{MaxCompletionTokens: lo.ToPtr(uint(10)), MaxTokens: lo.ToPtr(uint(999999))}
	info := &relaycommon.RelayInfo{
		Request: request, TokenStrictQuotaCap: true,
		PriceData: price, StrictTokenRemainQuota: 1000,
	}
	meta := &types.TokenCountMeta{MaxTokens: 999999}
	_, _, err = ApplyStrictQuotaCap(info, meta, 0)
	require.NoError(t, err)
	require.NotNil(t, request.MaxTokens)
	require.NotNil(t, request.MaxCompletionTokens)
	assert.Equal(t, uint(500), *request.MaxTokens)
	assert.Equal(t, uint(10), *request.MaxCompletionTokens)

	// 无输出 token 维度的格式跳过注入与预算。
	image := &dto.ImageRequest{}
	info = &relaycommon.RelayInfo{Request: image, TokenStrictQuotaCap: true, PriceData: price}
	meta = &types.TokenCountMeta{MaxTokens: 1584}
	quota, recompute, err := ApplyStrictQuotaCap(info, meta, 7)
	require.NoError(t, err)
	assert.False(t, recompute)
	assert.Equal(t, 7, quota)
	assert.Equal(t, 1584, meta.MaxTokens)
}

// PR-B 回归：受限子 Key 预扣与 hold 原子绑定；同一 request_id 重放不双扣，
// 预扣失败完整回滚，结算 CAS 释放，普通 Key 走原路径不落 hold。
func TestPreConsumeTokenQuota_StrictCapHoldAndRelease(t *testing.T) {
	truncate(t)
	require.NoError(t, model.DB.AutoMigrate(&model.TokenQuotaHold{}))
	t.Cleanup(func() { model.DB.Exec("DELETE FROM token_quota_holds") })
	seedUser(t, 902, 10000)
	strict := &model.Token{UserId: 902, Key: "strict-hold-key", Status: common.TokenStatusEnabled, RemainQuota: 100, StrictQuotaCap: true}
	plain := &model.Token{UserId: 902, Key: "plain-hold-key", Status: common.TokenStatusEnabled, RemainQuota: 100}
	require.NoError(t, model.DB.Create(strict).Error)
	require.NoError(t, model.DB.Create(plain).Error)
	info := &relaycommon.RelayInfo{
		UserId: 902, TokenId: strict.Id, TokenKey: strict.Key,
		TokenStrictQuotaCap: true, RequestId: "req:strict-1",
	}
	require.NoError(t, PreConsumeTokenQuota(info, 80))
	assert.Equal(t, 20, getTokenRemainQuota(t, strict.Id))
	summary, err := model.GetTokenQuotaInFlight(902, strict.Id)
	require.NoError(t, err)
	assert.Equal(t, 80, summary.InFlightQuota)
	require.Len(t, summary.Items, 1)
	assert.Equal(t, "req:strict-1", summary.Items[0].HoldID)

	// 同 request_id 同额度重放：幂等，不改余额。
	require.NoError(t, PreConsumeTokenQuota(info, 80))
	assert.Equal(t, 20, getTokenRemainQuota(t, strict.Id))
	// 补扣到累计 100 是可支付的，只补差额 20；再补到 120 超过余额，整笔拒绝。
	info.FinalPreConsumedQuota = 80
	require.NoError(t, PreConsumeTokenQuota(info, 20))
	assert.Equal(t, 0, getTokenRemainQuota(t, strict.Id))
	info.FinalPreConsumedQuota = 100
	assert.Error(t, PreConsumeTokenQuota(info, 20))
	assert.Equal(t, 0, getTokenRemainQuota(t, strict.Id))

	holdQuota, released, err := model.ReleaseTokenQuotaHold("req:strict-1", model.TokenQuotaHoldReleasedBySettle)
	require.NoError(t, err)
	assert.True(t, released)
	assert.Equal(t, 100, holdQuota)
	assert.Equal(t, 100, getTokenRemainQuota(t, strict.Id))
	holdQuota, released, err = model.ReleaseTokenQuotaHold("req:strict-1", model.TokenQuotaHoldReleasedByRefund)
	require.NoError(t, err)
	assert.False(t, released)
	assert.Zero(t, holdQuota)

	plainInfo := &relaycommon.RelayInfo{UserId: 902, TokenId: plain.Id, TokenKey: plain.Key, RequestId: "req:plain-1"}
	require.NoError(t, PreConsumeTokenQuota(plainInfo, 50))
	assert.Equal(t, 50, getTokenRemainQuota(t, plain.Id))
	var count int64
	require.NoError(t, model.DB.Model(&model.TokenQuotaHold{}).Where("hold_id = ?", "req:plain-1").Count(&count).Error)
	assert.Zero(t, count, "非受限 Key 不落 hold")
}

// PR-B 回归：本地实跑「预扣 80、结算 130」不再打成负余额；结算继续走资金来源，
// 漏结的部分由 R1 阻断 1 的回归钉住。
func TestStrictQuotaCap_SettleAfterReserveDoesNotGoNegative(t *testing.T) {
	truncate(t)
	require.NoError(t, model.DB.AutoMigrate(&model.TokenQuotaHold{}))
	t.Cleanup(func() { model.DB.Exec("DELETE FROM token_quota_holds") })
	seedUser(t, 903, 10000)
	token := &model.Token{UserId: 903, Key: "strict-overrun-key", Status: common.TokenStatusEnabled, RemainQuota: 100, StrictQuotaCap: true}
	require.NoError(t, model.DB.Create(token).Error)
	info := &relaycommon.RelayInfo{
		UserId: 903, TokenId: token.Id, TokenKey: token.Key,
		TokenStrictQuotaCap: true, RequestId: "req:overrun-1",
	}
	session := &BillingSession{
		relayInfo: info,
		funding:   &WalletFunding{userId: 903},
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.Nil(t, session.preConsume(c, 80))
	assert.Equal(t, 20, getTokenRemainQuota(t, token.Id))
	userQuotaBefore, err := model.GetUserQuota(903, false)
	require.NoError(t, err)
	require.NoError(t, session.Settle(130))
	assert.Equal(t, 20, getTokenRemainQuota(t, token.Id), "结算 130 不得把余额打成 -30")
	userQuotaAfter, err := model.GetUserQuota(903, false)
	require.NoError(t, err)
	assert.Equal(t, userQuotaBefore, userQuotaAfter, "实际消费被封顶到预扣额，钱包不再补扣")
	var count int64
	require.NoError(t, model.DB.Model(&model.TokenQuotaHold{}).Where("hold_id = ? AND status = ?", "req:overrun-1", model.TokenQuotaHoldStatusReleased).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

// R1 回归（阻断 1）：受限子 Key 结算只留实际消费，资金来源不再漏退。
func TestStrictQuotaCap_SettleRefundsFundingDifference(t *testing.T) {
	truncate(t)
	require.NoError(t, model.DB.AutoMigrate(&model.TokenQuotaHold{}))
	t.Cleanup(func() { model.DB.Exec("DELETE FROM token_quota_holds") })
	seedUser(t, 904, 1000)
	token := &model.Token{UserId: 904, Key: "strict-funding-key", Status: common.TokenStatusEnabled, RemainQuota: 100, StrictQuotaCap: true}
	require.NoError(t, model.DB.Create(token).Error)
	info := &relaycommon.RelayInfo{
		UserId: 904, TokenId: token.Id, TokenKey: token.Key,
		TokenStrictQuotaCap: true, RequestId: "req:funding-1",
	}
	session := &BillingSession{
		relayInfo: info,
		funding:   &WalletFunding{userId: 904},
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.Nil(t, session.preConsume(c, 80))
	require.Equal(t, 920, getUserQuota64(t, 904))

	require.NoError(t, session.Settle(30))
	assert.Equal(t, 970, getUserQuota64(t, 904), "只扣实际消费 30，退回 50")
	assert.Equal(t, 70, getTokenRemainQuota(t, token.Id), "子 Key 退回未消费的 50（80 预扣已扣走，退回后 70）")
}

// R1 回归（阻断 1）：失败退款继续走资金来源，同时由 hold 全额退回子 Key，不再漏退钱包。
func TestStrictQuotaCap_RefundRestoresFundingAndToken(t *testing.T) {
	truncate(t)
	require.NoError(t, model.DB.AutoMigrate(&model.TokenQuotaHold{}))
	t.Cleanup(func() { model.DB.Exec("DELETE FROM token_quota_holds") })
	seedUser(t, 905, 1000)
	token := &model.Token{UserId: 905, Key: "strict-refund-key", Status: common.TokenStatusEnabled, RemainQuota: 100, StrictQuotaCap: true}
	require.NoError(t, model.DB.Create(token).Error)
	info := &relaycommon.RelayInfo{
		UserId: 905, TokenId: token.Id, TokenKey: token.Key,
		TokenStrictQuotaCap: true, RequestId: "req:refund-1",
	}
	session := &BillingSession{
		relayInfo: info,
		funding:   &WalletFunding{userId: 905},
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.Nil(t, session.preConsume(c, 80))
	require.Equal(t, 920, getUserQuota64(t, 905))

	session.Refund(c)
	assert.Eventually(t, func() bool { return getUserQuota64(t, 905) == 1000 }, 2*time.Second, 10*time.Millisecond, "钱包全额退回")
	assert.Equal(t, 100, getTokenRemainQuota(t, token.Id), "子 Key 由 hold 释放全额退回")
	assert.Equal(t, 100, getTokenRemainQuota(t, token.Id), "子 Key 由 hold 释放全额退回")
}

// R1 回归（阻断 3）：资金预扣失败必须释放 hold，不能留下幽灵在途被孤儿回收增发。
func TestStrictQuotaCap_FundingFailureReleasesHold(t *testing.T) {
	truncate(t)
	require.NoError(t, model.DB.AutoMigrate(&model.TokenQuotaHold{}))
	t.Cleanup(func() { model.DB.Exec("DELETE FROM token_quota_holds") })
	seedUser(t, 906, 10)
	token := &model.Token{UserId: 906, Key: "strict-funding-fail-key", Status: common.TokenStatusEnabled, RemainQuota: 100, StrictQuotaCap: true}
	require.NoError(t, model.DB.Create(token).Error)
	info := &relaycommon.RelayInfo{
		UserId: 906, TokenId: token.Id, TokenKey: token.Key,
		TokenStrictQuotaCap: true, RequestId: "req:fail-1",
	}
	session := &BillingSession{
		relayInfo: info,
		funding:   &WalletFunding{userId: 906},
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.NotNil(t, session.preConsume(c, 80))
	assert.Equal(t, 100, getTokenRemainQuota(t, token.Id), "令牌预扣已回滚")
	summary, err := model.GetTokenQuotaInFlight(906, token.Id)
	require.NoError(t, err)
	assert.Zero(t, summary.InFlightQuota, "hold 必须随预扣失败释放")
	assert.Zero(t, summary.ActiveCount)

	// 推进超时窗口后孤儿回收不得再退一次。
	count, err := model.ReclaimExpiredTokenQuotaHolds(1+model.TokenQuotaHoldTimeoutSeconds+1, 200)
	require.NoError(t, err)
	assert.Zero(t, count)
	assert.Equal(t, 100, getTokenRemainQuota(t, token.Id))
}

// R1 回归（阻断 1）：同一请求内钱包不足回退订阅时，已释放的 holdId 要能重新预占。
func TestStrictQuotaCap_FallbackFundingReopensHold(t *testing.T) {
	truncate(t)
	require.NoError(t, model.DB.AutoMigrate(&model.TokenQuotaHold{}, &model.UserSubscription{}))
	t.Cleanup(func() {
		model.DB.Exec("DELETE FROM token_quota_holds")
		model.DB.Exec("DELETE FROM user_subscriptions")
	})
	seedUser(t, 907, 10)
	token := &model.Token{UserId: 907, Key: "strict-reopen-key", Status: common.TokenStatusEnabled, RemainQuota: 100, StrictQuotaCap: true}
	require.NoError(t, model.DB.Create(token).Error)
	info := &relaycommon.RelayInfo{
		UserId: 907, TokenId: token.Id, TokenKey: token.Key,
		TokenStrictQuotaCap: true, RequestId: "req:reopen-1",
	}
	session := &BillingSession{
		relayInfo: info,
		funding:   &WalletFunding{userId: 907},
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.NotNil(t, session.preConsume(c, 80), "钱包余额不足被拒")
	assert.Equal(t, 100, getTokenRemainQuota(t, token.Id))

	// 第二次预扣（订阅回退路径）在同一个 holdId 上重新预占。
	info.StrictQuotaHoldID = ""
	require.NoError(t, PreConsumeTokenQuota(info, 80))
	summary, err := model.GetTokenQuotaInFlight(907, token.Id)
	require.NoError(t, err)
	assert.Equal(t, 80, summary.InFlightQuota)
	assert.Equal(t, 20, getTokenRemainQuota(t, token.Id))
}

// R1 回归（阻断 2）：提交阶段收敛预扣额但不释放 hold，任务执行期仍有在途记录。
func TestStrictQuotaCap_SubmitStageRetainsHold(t *testing.T) {
	truncate(t)
	require.NoError(t, model.DB.AutoMigrate(&model.TokenQuotaHold{}))
	t.Cleanup(func() { model.DB.Exec("DELETE FROM token_quota_holds") })
	seedUser(t, 908, 10000)
	token := &model.Token{UserId: 908, Key: "strict-retain-key", Status: common.TokenStatusEnabled, RemainQuota: 100, StrictQuotaCap: true}
	require.NoError(t, model.DB.Create(token).Error)
	info := &relaycommon.RelayInfo{
		UserId: 908, TokenId: token.Id, TokenKey: token.Key,
		TokenStrictQuotaCap: true, RequestId: "req:task-1",
	}
	session := &BillingSession{
		relayInfo: info,
		funding:   &WalletFunding{userId: 908},
	}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	require.Nil(t, session.preConsume(c, 80))
	info.RetainStrictQuotaHold = true
	require.NoError(t, session.Settle(50))
	summary, err := model.GetTokenQuotaInFlight(908, token.Id)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.ActiveCount, "提交阶段不释放 hold")
	require.Len(t, summary.Items, 1)
	assert.Equal(t, 50, summary.Items[0].Quota, "在途额度收敛到提交额")
	assert.Equal(t, 50, getTokenRemainQuota(t, token.Id))
	assert.Equal(t, 9950, getUserQuota64(t, 908), "钱包退回差额 30")
}

func getUserQuota64(t *testing.T, userID int) int {
	t.Helper()
	quota, err := model.GetUserQuota(userID, false)
	require.NoError(t, err)
	return quota
}
