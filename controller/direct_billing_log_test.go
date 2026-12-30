package controller

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func TestDirectBillingLogRedaction(t *testing.T) {
	db := setupQuoteControllerTest(t).Session(&gorm.Session{Logger: gormlogger.Discard})
	model.DB, model.LOG_DB = db, db
	const uid = 16601
	seedQuoteUser(t, db, uid, 100)
	seedQuoteSubKey(t, db, uid, uid, 100, false)
	require.NoError(t, db.Create(&model.WischoicerIdentity{
		UserID: uid, TokenID: uid, CloudID: fmt.Sprintf("p:lcqa:%016x", uid), QuotaWriteMode: model.QuotaWriteDirect,
	}).Error)
	var logs bytes.Buffer
	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logs
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})
	newRequest := func(id string) (*gin.Context, *relaycommon.RelayInfo) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Request.Header.Set("X-Wischoicer-Operation-Id", strings.Repeat("a", 64))
		c.Set(common.RequestIdKey, id)
		info := &relaycommon.RelayInfo{
			UserId: uid, TokenId: uid, RequestId: id, OriginModelName: "fixture", StartTime: time.Now(),
			RelayFormat: types.RelayFormatOpenAI, RelayMode: relayconstant.RelayModeChatCompletions,
			Request: &dto.GeneralOpenAIRequest{}, ChannelMeta: &relaycommon.ChannelMeta{},
		}
		info.UserSetting.BillingPreference = "wallet_only"
		info.PriceData.ModelRatio, info.PriceData.GroupRatioInfo.GroupRatio = 1, 1
		return c, info
	}
	c, info := newRequest("fixture-initial")
	require.Nil(t, service.PreConsumeBilling(c, 20, info))
	require.NoError(t, service.MarkDirectSending(info))

	// 重复预扣没有会话，仍应识别为预期拒绝，并保留原有响应。
	retry, next := newRequest("fixture-replay")
	denied := service.PreConsumeBilling(retry, 20, next)
	require.ErrorIs(t, denied, model.ErrDirectOperationDuplicate)
	logRelayFailure(retry, denied)
	assert.Equal(t, http.StatusConflict, denied.StatusCode)
	assert.Nil(t, next.Billing)
	assert.Contains(t, logs.String(), "fixture-replay")
	assert.Contains(t, logs.String(), "reason=duplicate_operation")
	assert.NotContains(t, logs.String(), "[ERR]")

	// 驱动原文不能经渠道日志、最终日志或管理员审计外泄。
	const detail = "fixture-private-driver-value"
	err := types.NewError(fmt.Errorf("%w: %s", model.ErrSettlementCommitUnknown, detail), types.ErrorCodeUpdateDataError)
	processChannelError(c, types.ChannelError{}, err, info)
	logRelayFailure(c, err)
	assert.ErrorIs(t, err, model.ErrSettlementCommitUnknown)
	assert.Contains(t, logs.String(), "reason=commit_unknown")
	assert.NotContains(t, logs.String(), detail)
	require.NoError(t, db.Exec("CREATE TRIGGER fail_fixture_settle BEFORE UPDATE ON direct_operations BEGIN SELECT RAISE(ABORT, 'fixture-private-driver-value'); END").Error)
	service.PostTextConsumeQuota(c, info, &dto.Usage{PromptTokens: 8, TotalTokens: 8}, nil)
	params, ok := common.GetContextKeyType[*model.RecordConsumeLogParams](c, constant.ContextKeyConsumeLog)
	require.True(t, ok)
	require.NotNil(t, params.Other)
	admin := params.Other.Snapshot()["admin_info"].(map[string]any)
	assert.Equal(t, map[string]any{
		"expected_quota": 8, "pre_consumed_quota": 20, "commit_unknown": false, "reason": "settlement_failed",
	}, admin["settlement_failure"])
	assert.NotContains(t, params.Other.JSONString(), detail)
	assert.Contains(t, logs.String(), "reason=settlement_failed")
	assert.NotContains(t, logs.String(), detail)
	op, lookupErr := model.LookupDirectOperation(uid, uid, info.RequestId)
	require.NoError(t, lookupErr)
	require.NotNil(t, op)
	assert.Equal(t, model.DirectSending, op.State)
	assert.Contains(t, logs.String(), fmt.Sprintf("operation_id=%d", op.ID))

	// 只有同名请求头的其他产品仍采用原有日志。
	other, _ := newRequest("fixture-other")
	logRelayFailure(other, types.NewError(errors.New("fixture-other-message"), types.ErrorCodeUpdateDataError))
	assert.Contains(t, logs.String(), "fixture-other-message")
}
