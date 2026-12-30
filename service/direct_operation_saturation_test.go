package service

import (
	"math"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestDirectOperationUsageSaturationRecovery(t *testing.T) {
	_, decimalClamp := common.QuotaFromDecimalChecked(decimal.NewFromInt(9_000_000_001))
	_, roundClamp := common.QuotaRoundChecked(8_000_000_000.5)
	_, floatClamp := common.QuotaFromFloatChecked(math.Inf(1))
	for _, tc := range []struct {
		name         string
		clamp        *common.QuotaClamp
		subscription bool
	}{
		{name: "decimal", clamp: decimalClamp},
		{name: "round_separate_log", clamp: roundClamp, subscription: true},
		{name: "float_overflow", clamp: floatClamp},
		{name: "same_amount_without_clamp"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19701)
			if tc.subscription {
				info.UserSetting.BillingPreference = "subscription_only"
				seedSubscriptionPlanAndInstance(t, info.UserId, 20, 0, false, time.Hour)

				logDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
				require.NoError(t, err)
				pool, err := logDB.DB()
				require.NoError(t, err)
				pool.SetMaxOpenConns(1)
				t.Cleanup(func() { assert.NoError(t, pool.Close()) })
				require.NoError(t, logDB.AutoMigrate(&model.Log{}))
				model.LOG_DB = logDB
			}
			require.Nil(t, PreConsumeBilling(ctx, 8, info))
			require.NoError(t, MarkDirectSending(info))
			const actual = common.MaxQuota
			info.QuotaClamp = tc.clamp

			// 目标已提交，资金事务回滚。丢弃请求内的标记，仅从原单恢复结算及日志。
			failed := failSettlementTokenWrites(t, true)
			require.ErrorIs(t, info.Billing.Settle(actual), failed)
			info.QuotaClamp = nil
			require.NoError(t, model.DB.AutoMigrate(&model.DirectOperation{}))
			for range 2 {
				require.NoError(t, model.RecoverDirectOperations(t.Context(), 1))
			}
			op, err := model.LookupDirectOperation(info.UserId, info.TokenId, info.RequestId)
			require.NoError(t, err)
			require.NotNil(t, op)
			require.Equal(t, model.DirectSettled, op.State)
			at := op.UpdatedAt - time.Hour.Milliseconds()
			require.NoError(t, model.DB.Model(op).UpdateColumns(map[string]any{
				"created_at": at - 1000, "updated_at": at, "recovery_after": 0,
			}).Error)
			for range 2 {
				require.NoError(t, model.ProjectDirectOperationLogs(t.Context(), 1))
			}

			logs, err := model.GetBillingLogsByRequestID(info.RequestId)
			require.NoError(t, err)
			require.Len(t, logs, 1)
			var other struct {
				Admin struct {
					OperationID int64              `json:"direct_operation_id"`
					Saturation  *common.QuotaClamp `json:"quota_saturation"`
				} `json:"admin_info"`
			}
			require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
			assert.Equal(t, op.ID, other.Admin.OperationID)
			if tc.clamp == nil {
				assert.Nil(t, other.Admin.Saturation)
			} else {
				want := *tc.clamp
				if math.IsInf(want.Original, 1) {
					want.Original = math.MaxFloat64
				}
				assert.Equal(t, &want, other.Admin.Saturation)
			}
			assert.NotContains(t, logs[0].Other, "violation_fee")
			net, wallet := actual, 100-actual
			if tc.subscription {
				net, wallet = 20, 100
			}
			assert.Equal(t, net, logs[0].Quota)
			assert.Equal(t, wallet, getUserQuota(t, info.UserId))
			assert.Equal(t, actual, getTokenUsedQuota(t, info.TokenId))
			userLogs, err := model.GetLogByTokenId(info.TokenId)
			require.NoError(t, err)
			require.Len(t, userLogs, 1)
			assert.NotContains(t, userLogs[0].Other, "quota_saturation")
			assert.NotContains(t, userLogs[0].Other, "admin_info")
			if tc.clamp != nil {
				public, err := common.Marshal(op)
				require.NoError(t, err)
				assert.NotContains(t, string(public), tc.clamp.Op)
				assert.NotContains(t, string(public), "UsageOverflow")
			}
		})
	}
}

func TestDirectOperationUsageSaturationReplay(t *testing.T) {
	ctx, info := operationFixture(t, 19702)
	require.Nil(t, PreConsumeBilling(ctx, 8, info))
	require.NoError(t, MarkDirectSending(info))
	op := operationSession(info).operation
	actual, clamp := common.QuotaRoundChecked(5_000_000_000)
	require.NotNil(t, clamp)
	wrong := *clamp
	wrong.Op = "unknown"
	require.ErrorIs(t, model.FinishDirectOperationWithClamp(op, actual, true, &wrong), model.ErrDirectOperationInvalid)
	require.ErrorIs(t, model.FinishDirectOperationWithClamp(op, 12, true, clamp), model.ErrDirectOperationInvalid)
	info.QuotaClamp = clamp
	require.NoError(t, info.Billing.Settle(actual))
	require.NoError(t, model.FinishDirectOperationWithClamp(op, actual, true, clamp))
	require.ErrorIs(t, model.FinishDirectOperation(op, actual, true), model.ErrDirectOperationInvalid)
	wrong.Op = "QuotaFromDecimal"
	require.ErrorIs(t, model.FinishDirectOperationWithClamp(op, actual, true, &wrong), model.ErrDirectOperationInvalid)
	wrong = *clamp
	wrong.Original++
	require.ErrorIs(t, model.FinishDirectOperationWithClamp(op, actual, true, &wrong), model.ErrDirectOperationInvalid)

	// 日志库已存在同号、同净扣的记录，但缺少原单的封顶证据。只转待核，不重复投递。
	at := op.UpdatedAt - time.Hour.Milliseconds()
	require.NoError(t, model.DB.Model(op).UpdateColumns(map[string]any{
		"created_at": at - 1000, "updated_at": at, "log_state": "sending",
	}).Error)
	other := model.NewLogOther()
	other.SetAdmin("direct_operation_id", op.ID)
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Type: model.LogTypeConsume, RequestId: op.RequestID, UserId: op.UserID, TokenId: op.TokenID,
		CreatedAt: at / 1000, Quota: actual, Other: other.JSONString(),
	}).Error)
	require.ErrorContains(t, model.ProjectDirectOperationLogs(t.Context(), 1), "review")
	require.NoError(t, model.ProjectDirectOperationLogs(t.Context(), 1))
	logs, err := model.GetBillingLogsByRequestID(op.RequestID)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, 100-actual, getUserQuota(t, info.UserId))
	assert.Equal(t, actual, getTokenUsedQuota(t, info.TokenId))
}
