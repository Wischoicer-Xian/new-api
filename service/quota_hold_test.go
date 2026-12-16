package service

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
	// 补扣到累计 100 是可支付的（余额 100），只补差额 20；
	// 再补到 120 超过余额，整笔拒绝且 hold 目标不变。
	info.FinalPreConsumedQuota = 80
	require.NoError(t, PreConsumeTokenQuota(info, 20))
	assert.Equal(t, 0, getTokenRemainQuota(t, strict.Id))
	info.FinalPreConsumedQuota = 100
	assert.Error(t, PreConsumeTokenQuota(info, 20))
	assert.Equal(t, 0, getTokenRemainQuota(t, strict.Id))

	quota, released, err := model.ReleaseTokenQuotaHold("req:strict-1", model.TokenQuotaHoldReleasedBySettle)
	require.NoError(t, err)
	assert.True(t, released)
	assert.Equal(t, 100, quota)
	assert.Equal(t, 100, getTokenRemainQuota(t, strict.Id))
	quota, released, err = model.ReleaseTokenQuotaHold("req:strict-1", model.TokenQuotaHoldReleasedByRefund)
	require.NoError(t, err)
	assert.False(t, released)
	assert.Zero(t, quota)

	plainInfo := &relaycommon.RelayInfo{UserId: 902, TokenId: plain.Id, TokenKey: plain.Key, RequestId: "req:plain-1"}
	require.NoError(t, PreConsumeTokenQuota(plainInfo, 50))
	assert.Equal(t, 50, getTokenRemainQuota(t, plain.Id))
	var count int64
	require.NoError(t, model.DB.Model(&model.TokenQuotaHold{}).Where("hold_id = ?", "req:plain-1").Count(&count).Error)
	assert.Zero(t, count, "非受限 Key 不落 hold")
}

// PR-B 回归：本地实跑「预扣 80、结算 130」不再打成负余额；差额退款只退不追。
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
	require.NoError(t, session.Settle(130))
	assert.Equal(t, 20, getTokenRemainQuota(t, token.Id), "结算 130 不得把余额打成 -30")
	var count int64
	require.NoError(t, model.DB.Model(&model.TokenQuotaHold{}).Where("hold_id = ? AND status = ?", "req:overrun-1", model.TokenQuotaHoldStatusReleased).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}
