package service

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func configureViolationFee(t *testing.T, amount float64) {
	t.Helper()
	settings := model_setting.GetGrokSettings()
	old := *settings
	consume, export := common.LogConsumeEnabled, common.DataExportEnabled
	t.Cleanup(func() {
		*settings = old
		common.LogConsumeEnabled, common.DataExportEnabled = consume, export
	})
	common.LogConsumeEnabled, common.DataExportEnabled = true, false
	settings.ViolationDeductionEnabled = true
	settings.ViolationDeductionAmount = amount
}

func TestDirectOperationFailurePolicyDoesNotChargeTwice(t *testing.T) {
	for _, tc := range []struct {
		name          string
		sent          bool
		policy        bool
		state, reason string
		amount        int
	}{
		{"before-send", false, true, model.DirectRefunded, "", 0},
		{"handshake", true, true, model.DirectRefunded, "not_sent", 0},
		{"waiver", true, false, model.DirectRefunded, "waived", 0},
		{"ambiguous", true, false, model.DirectReview, "", 20},
		{"policy", true, true, model.DirectSettled, "policy_fee", 5},
		{"after-settlement", true, true, model.DirectSettled, "", 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19210)
			configureViolationFee(t, 5/common.QuotaPerUnit)
			info.StartTime = time.Now()
			info.PriceData.GroupRatioInfo.GroupRatio = 1
			info.ChannelMeta = &relaycommon.ChannelMeta{}
			require.Nil(t, PreConsumeBilling(ctx, 20, info))
			if tc.sent {
				require.NoError(t, MarkDirectSending(info))
			}
			switch tc.name {
			case "handshake":
				NoteDirectNoSend(info)
			case "waiver":
				NoteDirectWaiver(info)
			case "after-settlement":
				require.NoError(t, info.Billing.Settle(11))
			}
			apiErr := types.NewError(errors.New("synthetic upstream error"), types.ErrorCodeBadResponse)
			if tc.policy {
				apiErr = WrapAsViolationFeeGrokCSAM(apiErr)
			}
			for range 2 {
				require.True(t, HandleDirectFailure(ctx, info, apiErr))
				require.NoError(t, model.RecoverDirectOperations(t.Context(), 20))
			}
			op, err := model.LookupDirectOperation(info.UserId, info.TokenId, info.RequestId)
			require.NoError(t, err)
			require.NotNil(t, op)
			require.Equal(t, tc.state, op.State)
			require.Equal(t, tc.reason, op.Disposition)
			require.Equal(t, 100-tc.amount, getUserQuota(t, info.UserId))
			require.Equal(t, tc.amount, getTokenUsedQuota(t, info.TokenId))
			var n int64
			require.NoError(t, model.DB.Model(&model.Log{}).Where("request_id=? AND type=?", info.RequestId, model.LogTypeConsume).Count(&n).Error)
			if tc.name == "policy" {
				require.EqualValues(t, 1, n)
			} else {
				require.Zero(t, n)
			}
			if op.State == model.DirectReview {
				require.True(t, operationReceiptFor(t, info).NeedsReview)
			} else {
				require.Equal(t, tc.amount, *operationReceiptFor(t, info).NetChargedQuota)
			}
		})
	}
}

func TestViolationFeeConsumeAudit(t *testing.T) {
	for _, tc := range []struct {
		name          string
		mode          string
		amount, ratio float64
		quota         int
		original      float64
	}{
		{"direct-rounded", model.QuotaWriteDirect, 2.5 / common.QuotaPerUnit, 1, 3, 0},
		{"direct-overflow", model.QuotaWriteDirect, math.MaxFloat64, 2, common.MaxQuota, math.MaxFloat64},
		{"inherited-overflow", model.QuotaWriteInherit, 1e20, 1, common.MaxQuota, 1e20 * common.QuotaPerUnit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupAccountQuotaSettlement(t)
			common.BatchUpdateEnabled = false
			configureViolationFee(t, tc.amount)
			ctx := newBillingTestContext(t)
			info := seedAccountQuotaSettlement(t, 19214, 100, tc.mode)
			ctx.Set(common.RequestIdKey, info.RequestId)
			info.StartTime = time.Now()
			info.ChannelMeta = &relaycommon.ChannelMeta{}
			info.PriceData.GroupRatioInfo.GroupRatio = tc.ratio
			if tc.mode == model.QuotaWriteDirect {
				ctx.Request.Header.Set(directOperationHeader, fmt.Sprintf("%064x", info.UserId))
				require.Nil(t, PreConsumeBilling(ctx, 20, info))
				require.NoError(t, MarkDirectSending(info))
			}
			// 请求自己的标志不会被违规费消费日志覆盖或误用。
			requestClamp := &common.QuotaClamp{Op: "QuotaRound", Original: 1e10, Kind: common.QuotaClampOverflow, Clamped: common.MaxQuota}
			info.QuotaClamp = requestClamp
			const syntheticDetail = "fixture-upstream-private-value"
			apiErr := types.WithOpenAIError(types.OpenAIError{
				Message: CSAMViolationMarker + " " + syntheticDetail,
				Type:    syntheticDetail,
				Code:    syntheticDetail,
			}, http.StatusBadRequest)
			require.True(t, ChargeViolationFeeIfNeeded(ctx, info, apiErr))
			assert.Same(t, requestClamp, info.QuotaClamp)
			assert.Equal(t, 100-tc.quota, getUserQuota(t, info.UserId))
			assert.Equal(t, tc.quota, getTokenUsedQuota(t, info.TokenId))

			var entry model.Log
			require.NoError(t, model.LOG_DB.Where("request_id = ? AND type = ?", info.RequestId, model.LogTypeConsume).Take(&entry).Error)
			assert.Equal(t, tc.quota, entry.Quota)
			assert.NotContains(t, entry.Other, syntheticDetail)
			var other struct {
				FeeQuota int `json:"fee_quota"`
				Admin    struct {
					Saturation *common.QuotaClamp `json:"quota_saturation"`
				} `json:"admin_info"`
			}
			require.NoError(t, common.UnmarshalJsonStr(entry.Other, &other))
			assert.Equal(t, tc.quota, other.FeeQuota)
			if tc.original > 0 {
				require.NotNil(t, other.Admin.Saturation)
				assert.Equal(t, "QuotaFromDecimal", other.Admin.Saturation.Op)
				assert.Equal(t, common.QuotaClampOverflow, other.Admin.Saturation.Kind)
				assert.Equal(t, tc.original, other.Admin.Saturation.Original)
				assert.Equal(t, tc.quota, other.Admin.Saturation.Clamped)
			} else {
				assert.Nil(t, other.Admin.Saturation)
			}
			userLogs, err := model.GetLogByTokenId(info.TokenId)
			require.NoError(t, err)
			require.Len(t, userLogs, 1)
			assert.NotContains(t, userLogs[0].Other, "quota_saturation")
		})
	}
}

func TestDirectOperationFailureLogsAreRedacted(t *testing.T) {
	for _, tc := range []struct {
		name, reason, state, logState string
		wallet                        int
	}{
		{"settlement", "settlement_failed", model.DirectSending, "", 80},
		{"projection", "projection_failed", model.DirectSettled, "pending", 95},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19215)
			ctx.Set(common.RequestIdKey, info.RequestId)
			configureViolationFee(t, 5/common.QuotaPerUnit)
			info.StartTime = time.Now()
			info.ChannelMeta = &relaycommon.ChannelMeta{}
			info.PriceData.GroupRatioInfo.GroupRatio = 1
			require.Nil(t, PreConsumeBilling(ctx, 20, info))
			require.NoError(t, MarkDirectSending(info))
			op, err := model.LookupDirectOperation(info.UserId, info.TokenId, info.RequestId)
			require.NoError(t, err)
			require.NotNil(t, op)
			// 关闭测试库的驱动日志，观察应用自己的失败告警。
			model.DB = model.DB.Session(&gorm.Session{Logger: gormlogger.Discard})
			model.LOG_DB = model.DB
			const callback = "test:violation_fee_failure"
			const syntheticDetail = "fixture-private-database-value"
			hits := 0
			inject := func(tx *gorm.DB, table string) {
				if tx.Statement.Table == table {
					hits++
					_ = tx.AddError(errors.New(syntheticDetail))
				}
			}
			if tc.name == "settlement" {
				updates := model.DB.Callback().Update()
				require.NoError(t, updates.Before("gorm:update").Register(callback, func(tx *gorm.DB) {
					inject(tx, "direct_operations")
				}))
				t.Cleanup(func() { assert.NoError(t, updates.Remove(callback)) })
			} else {
				creates := model.LOG_DB.Callback().Create()
				require.NoError(t, creates.Before("gorm:create").Register(callback, func(tx *gorm.DB) {
					inject(tx, "logs")
				}))
				t.Cleanup(func() { assert.NoError(t, creates.Remove(callback)) })
			}
			logs := captureSysErrors(t)
			apiErr := WrapAsViolationFeeGrokCSAM(types.NewError(errors.New("fixture policy rejection"), types.ErrorCodeBadResponse))
			for range 2 {
				require.True(t, HandleDirectFailure(ctx, info, apiErr))
			}
			assert.Equal(t, 1, hits)
			assert.Contains(t, logs.String(), info.RequestId)
			assert.Contains(t, logs.String(), fmt.Sprintf("operation_id=%d reason=%s", op.ID, tc.reason))
			assert.NotContains(t, logs.String(), syntheticDetail)

			op, err = model.LookupDirectOperation(info.UserId, info.TokenId, info.RequestId)
			require.NoError(t, err)
			require.NotNil(t, op)
			assert.Equal(t, tc.state, op.State)
			assert.Equal(t, tc.logState, op.LogState)
			assert.Equal(t, tc.wallet, getUserQuota(t, info.UserId))
			var entries int64
			require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ?", info.RequestId).Count(&entries).Error)
			assert.Zero(t, entries)
		})
	}
}

func TestDirectOperationFreeModelWithBilledTool(t *testing.T) {
	ctx, info := operationFixture(t, 19211)
	sub := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 0, true, time.Hour)
	info.UserSetting.BillingPreference = "subscription_only"
	require.Nil(t, PrepareFreeGeneration(ctx, info))
	require.NotNil(t, info.Billing)
	require.Equal(t, 0, info.Billing.GetPreConsumedQuota())
	require.EqualValues(t, 0, getSubscriptionUsed(t, sub.Id))
	require.NoError(t, MarkDirectSending(info))
	for range 2 {
		require.NoError(t, info.Billing.Settle(5))
	}
	require.Equal(t, 5, getTokenUsedQuota(t, info.TokenId))
	require.Equal(t, 100, getUserQuota(t, info.UserId))
	require.EqualValues(t, 5, getSubscriptionUsed(t, sub.Id))
	copyInfo := *info
	copyInfo.RequestId = "free-replay"
	copyInfo.Billing = nil
	err := PrepareFreeGeneration(ctx, &copyInfo)
	require.ErrorIs(t, err, model.ErrDirectOperationDuplicate)
	require.Equal(t, http.StatusConflict, err.StatusCode)
	require.Nil(t, copyInfo.Billing)
	other := seedAccountQuotaSettlement(t, 19212, 100, model.QuotaWriteInherit)
	ctx.Request.Header.Del(directOperationHeader)
	require.Nil(t, PrepareFreeGeneration(ctx, other))
	require.Nil(t, other.Billing)
}

func TestDirectOperationExplicitRejectionReceipt(t *testing.T) {
	for _, funding := range []bool{true, false} {
		t.Run(fmt.Sprint(funding), func(t *testing.T) {
			ctx, info := operationFixture(t, 19213)
			if funding {
				require.NoError(t, model.DB.Model(&model.User{}).Where("id=?", info.UserId).Update("quota", 5).Error)
			} else {
				require.NoError(t, model.DB.Model(&model.Token{}).Where("id=?", info.TokenId).Update("remain_quota", 5).Error)
			}
			failure := PreConsumeBilling(ctx, 20, info)
			require.NotNil(t, failure)
			require.Equal(t, 403, failure.StatusCode)
			require.Nil(t, info.Billing)
			got := operationReceiptFor(t, info)
			require.True(t, got.Authoritative && got.Final && !got.NeedsReview)
			require.Equal(t, 0, *got.NetChargedQuota)
			require.Equal(t, 0, *got.RefundQuota)
			require.Equal(t, 0, getTokenUsedQuota(t, info.TokenId))
			if funding {
				require.Equal(t, 5, getUserQuota(t, info.UserId))
			} else {
				require.Equal(t, 100, getUserQuota(t, info.UserId))
			}
			next := *info
			next.RequestId = "other-transport"
			require.ErrorIs(t, PreConsumeBilling(ctx, 1, &next), model.ErrDirectOperationDuplicate)
			require.Equal(t, info.RequestId, ctx.Writer.Header().Get(directOriginalHeader))
			require.Nil(t, next.Billing)
		})
	}
}
