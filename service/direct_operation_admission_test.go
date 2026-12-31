package service

import (
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectZeroReserveRechecksOriginalFunds(t *testing.T) {
	for _, tc := range []struct {
		name, preference string
		want             error
	}{
		{"钱包用尽不改用订阅", "wallet_first", model.ErrDirectOperationFunds},
		{"原订阅用尽不改用钱包或另一张订阅", "subscription_first", model.ErrDirectOperationFunds},
		{"有限令牌用尽", "wallet_only", model.ErrDirectOperationToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19401)
			info.UserSetting.BillingPreference = tc.preference
			sub := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 99, true, time.Hour)
			other := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 0, true, 2*time.Hour)
			require.Nil(t, PrepareFreeGeneration(ctx, info))
			require.Zero(t, info.FinalPreConsumedQuota)

			// 另一笔请求在登记与取得发送权之间占用最后的余额。
			wallet, token, used := 100, 100, 99
			switch tc.preference {
			case "wallet_first":
				ok, err := model.TryReserveUserQuota(info.UserId, wallet)
				require.NoError(t, err)
				require.True(t, ok)
				wallet = 0
			case "subscription_first":
				require.Equal(t, sub.Id, info.SubscriptionId)
				require.NoError(t, model.PostConsumeUserSubscriptionDelta(sub.Id, 1))
				used++
			case "wallet_only":
				ok, err := model.TryReserveTokenQuota(info.TokenId, info.TokenKey, token, false)
				require.NoError(t, err)
				require.True(t, ok)
				token = 0
			}
			require.ErrorIs(t, MarkDirectSending(info), tc.want)
			op, err := model.LookupDirectOperation(info.UserId, info.TokenId, info.RequestId)
			require.NoError(t, err)
			require.NotNil(t, op)
			require.Equal(t, model.DirectReserved, op.State)
			info.Billing.Refund(ctx)
			assert.Equal(t, ReceiptStateRefunded, operationReceiptFor(t, info).State)
			assert.Equal(t, wallet, getUserQuota(t, info.UserId))
			assert.Equal(t, token, getTokenRemainQuota(t, info.TokenId))
			assert.EqualValues(t, used, getSubscriptionUsed(t, sub.Id))
			assert.Zero(t, getSubscriptionUsed(t, other.Id))
		})
	}
}

func setupDirectQuotePrices(t *testing.T) {
	t.Helper()
	settings := operation_setting.GetQuotaSetting()
	oldTrust, oldUnit, oldPrices := settings.TrustQuotaUSD, common.QuotaPerUnit, ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		settings.TrustQuotaUSD, common.QuotaPerUnit = oldTrust, oldUnit
		assert.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrices))
	})
	settings.TrustQuotaUSD, common.QuotaPerUnit = 0.5, 100
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"fixture-free":0,"fixture-small":0.001,"fixture-paid":0.25,"fixture-large":0.75}`))
}

func TestDirectQuoteMatchesReservation(t *testing.T) {
	setupDirectQuotePrices(t)
	for _, tc := range []struct {
		name, mode, preference string
		estimate, reserved     int
		reset                  bool
	}{
		{"付费估算取整为零", model.QuotaWriteDirect, "subscription_only", 0, 0, false},
		{"继承账户仍预扣一单位", model.QuotaWriteInherit, "subscription_only", 0, 1, false},
		{"跨期后优先使用订阅", model.QuotaWriteDirect, "subscription_first", 25, 25, true},
		{"跨期零估价仍可用", model.QuotaWriteDirect, "subscription_only", 0, 0, true},
		{"高余额钱包免预扣", model.QuotaWriteDirect, "wallet_only", 25, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupAccountQuotaSettlement(t)
			ctx := newBillingTestContext(t)
			ctx.Request.Header.Set(directOperationHeader, strings.Repeat("a", 64))
			info := seedAccountQuotaSettlement(t, 19402, 100, tc.mode)
			info.UserSetting.BillingPreference = tc.preference
			require.NoError(t, model.UpdateUserSetting(info.UserId, info.UserSetting))
			sub := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 0, true, time.Hour)
			if tc.reset {
				now := model.GetDBTimestamp()
				require.NoError(t, model.DB.Model(&model.SubscriptionPlan{}).Where("id = ?", sub.PlanId).
					Updates(map[string]any{"quota_reset_period": model.SubscriptionResetCustom, "quota_reset_custom_seconds": 3600}).Error)
				sub.StartTime, sub.LastResetTime, sub.NextResetTime, sub.AmountUsed = now-7500, now-7500, now-3900, 100
				require.NoError(t, model.DB.Save(sub).Error)
				free := finishQuote(&QuoteResult{}, info.UserId, info.UserSetting, 0, true, "调用", nil)
				require.True(t, free.CanStart)
				assert.Equal(t, BillingSourceSubscription, free.FundingSource)
				assert.Zero(t, free.RequiredQuota)
			}
			info.OriginModelName = "fixture-paid"
			if tc.estimate == 0 {
				info.OriginModelName = "fixture-small"
			}
			result := ComputePreflightQuote(ctx, info.UserId, QuoteInput{
				Model: info.OriginModelName, Text: []byte(`{"prompt_tokens":1}`), SubKeyTokenId: info.TokenId,
			})
			require.True(t, result.CanStart, "%+v", result)
			var after model.UserSubscription
			require.NoError(t, model.DB.Take(&after, sub.Id).Error)
			assert.Equal(t, *sub, after)
			assert.Equal(t, 100, getUserQuota(t, info.UserId))
			assert.Equal(t, 100, getTokenRemainQuota(t, info.TokenId))
			var count int64
			require.NoError(t, model.DB.Model(&model.DirectOperation{}).Count(&count).Error)
			require.Zero(t, count)

			require.Nil(t, PreConsumeBilling(ctx, tc.estimate, info))
			require.Equal(t, tc.reserved, info.FinalPreConsumedQuota)
			assert.Equal(t, info.FinalPreConsumedQuota, result.RequiredQuota)
			assert.Equal(t, logger.FormatQuota(tc.reserved), result.RequiredDisplay)
			assert.Equal(t, info.BillingSource, result.FundingSource)
			assert.Equal(t, 100, result.CurrentQuota)
			if tc.preference != "wallet_only" {
				assert.Equal(t, sub.Id, info.SubscriptionId)
				assert.EqualValues(t, tc.reserved, getSubscriptionUsed(t, sub.Id))
			}
			require.NoError(t, MarkDirectSending(info))
		})
	}
}

func TestDirectQuoteStopsAtFirstCoveringSubscription(t *testing.T) {
	for _, tc := range []struct {
		name              string
		required, balance int
		wantError         bool
	}{
		{"首份刚好足额，忽略后续周期异常", 20, 20, false},
		{"首份不足，后续周期异常不能回退钱包", 20, 19, true},
		{"零估价首份剩一单位即可", 0, 1, false},
		{"零估价首份已耗尽，仍须检查后续套餐", 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19404)
			info.UserSetting.BillingPreference = "subscription_first"
			// 后到期的订阅先创建。其套餐不重置，但订阅却有逾期的重置时间。
			later := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 99, true, 2*time.Hour)
			first := seedSubscriptionPlanAndInstance(t, info.UserId, 100, int64(100-tc.balance), true, time.Hour)
			now := model.GetDBTimestamp()
			later.StartTime, later.LastResetTime, later.NextResetTime = now-300, now-300, now-1
			require.NoError(t, model.DB.Save(later).Error)

			q := resolveFundingReadOnly(info.UserId, info.UserSetting.BillingPreference, tc.required)
			assert.Equal(t, BillingSourceSubscription, q.source)
			assert.Equal(t, first.AmountUsed, getSubscriptionUsed(t, first.Id))
			assert.Equal(t, later.AmountUsed, getSubscriptionUsed(t, later.Id))
			apiErr := PreConsumeBilling(ctx, tc.required, info)
			if tc.wantError {
				require.ErrorIs(t, apiErr, model.ErrDirectOperationInvalid)
				assert.False(t, q.canStart)
				assert.Equal(t, "internal_error", q.reason)
				assert.Equal(t, first.AmountUsed, getSubscriptionUsed(t, first.Id))
				assert.Equal(t, 100, getTokenRemainQuota(t, info.TokenId))
			} else {
				require.Nil(t, apiErr)
				require.True(t, q.canStart, q.reason)
				assert.Equal(t, "ok", q.reason)
				assert.Equal(t, tc.balance, q.current)
				assert.Equal(t, first.Id, info.SubscriptionId)
				assert.Equal(t, first.AmountUsed+int64(tc.required), getSubscriptionUsed(t, first.Id))
			}
			assert.Equal(t, later.AmountUsed, getSubscriptionUsed(t, later.Id))
			assert.Equal(t, 100, getUserQuota(t, info.UserId))
		})
	}
}

func TestDirectQuoteSubscriptionOrderAtSameExpiry(t *testing.T) {
	ctx, info := operationFixture(t, 19405)
	info.UserSetting.BillingPreference = "subscription_only"
	short := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 99, false, time.Hour)
	chosen := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 70, false, 2*time.Hour)
	larger := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 0, false, 2*time.Hour)
	require.NoError(t, model.DB.Model(larger).UpdateColumn("end_time", chosen.EndTime).Error)

	q := resolveFundingReadOnly(info.UserId, info.UserSetting.BillingPreference, 20)
	require.Nil(t, PreConsumeBilling(ctx, 20, info))
	require.True(t, q.canStart, q.reason)
	assert.Equal(t, chosen.Id, info.SubscriptionId)
	assert.Equal(t, 30, q.current)
	assert.EqualValues(t, 99, getSubscriptionUsed(t, short.Id))
	assert.EqualValues(t, 90, getSubscriptionUsed(t, chosen.Id))
	assert.Zero(t, getSubscriptionUsed(t, larger.Id))
}

func TestDirectPaidQuoteRequiresAvailableQuota(t *testing.T) {
	setupDirectQuotePrices(t)
	for _, tc := range []struct {
		name, preference, reason string
		token, estimate          int
		want                     error
	}{
		{"零估价令牌用尽", "wallet_only", QuoteReasonInsufficientTokenQuota, 0, 0, model.ErrDirectOperationToken},
		{"零估价订阅用尽", "subscription_only", "insufficient_user_quota", 100, 0, model.ErrDirectOperationFunds},
		{"令牌不足不能回退免预扣钱包", "subscription_first", QuoteReasonInsufficientTokenQuota, 60, 75, model.ErrDirectOperationToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19403)
			info.UserSetting.BillingPreference = tc.preference
			require.NoError(t, model.UpdateUserSetting(info.UserId, info.UserSetting))
			require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", info.TokenId).UpdateColumn("remain_quota", tc.token).Error)
			sub := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 100, true, time.Hour)
			info.OriginModelName = "fixture-small"
			if tc.estimate > 0 {
				info.OriginModelName = "fixture-large"
			}
			result := ComputePreflightQuote(ctx, info.UserId, QuoteInput{
				Model: info.OriginModelName, Text: []byte(`{"prompt_tokens":1}`), SubKeyTokenId: info.TokenId,
			})
			require.False(t, result.CanStart)
			assert.Equal(t, tc.reason, result.Reason)
			assert.Equal(t, tc.estimate, result.RequiredQuota)
			assert.Equal(t, logger.FormatQuota(tc.estimate), result.RequiredDisplay)
			if tc.want == model.ErrDirectOperationFunds {
				assert.NotContains(t, result.Message, "需 "+logger.FormatQuota(0))
			}
			require.ErrorIs(t, PreConsumeBilling(ctx, tc.estimate, info), tc.want)
			assert.Equal(t, 100, getUserQuota(t, info.UserId))
			assert.Equal(t, tc.token, getTokenRemainQuota(t, info.TokenId))
			assert.EqualValues(t, 100, getSubscriptionUsed(t, sub.Id))
		})
	}
}
