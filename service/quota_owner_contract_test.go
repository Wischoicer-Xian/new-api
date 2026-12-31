package service

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 报价契约（wischoicer-workspace #360）。按资金域收敛归属判定时，即时与继承账户经
// ComputePreflightQuote 可观察的报价字段逐项不变：required_quota、required_display、
// funding_source、current_display、can_start 与准入原因。期望值按 QuotaPerUnit=100、
// 信任额度 0.5 USD 与各自单价直接写出，不复用被测代码的格式化。
func TestQuotaOwnerContractQuoteFields(t *testing.T) {
	for _, tc := range []struct {
		kind, name, mode, model, preference string
		balance                             int
		want                                QuoteResult
	}{
		{"text", "直接账户付费估价高余额免预扣", model.QuotaWriteDirect, "fixture-paid", "wallet_only", 100,
			QuoteResult{CanStart: true, Reason: "ok", RequiredDisplay: "＄0.000000", CurrentDisplay: "＄1.000000", FundingSource: BillingSourceWallet}},
		{"text", "直接账户付费估价余额不足", model.QuotaWriteDirect, "fixture-paid", "wallet_only", 20,
			QuoteResult{Reason: "insufficient_user_quota", RequiredQuota: 25, RequiredDisplay: "＄0.250000", CurrentDisplay: "＄0.200000", FundingSource: BillingSourceWallet}},
		{"text", "直接账户付费估价订阅足额", model.QuotaWriteDirect, "fixture-paid", "subscription_only", 100,
			QuoteResult{CanStart: true, Reason: "ok", RequiredQuota: 25, RequiredDisplay: "＄0.250000", CurrentDisplay: "＄1.000000", FundingSource: BillingSourceSubscription}},
		{"text", "继承账户付费估价", model.QuotaWriteInherit, "fixture-paid", "wallet_only", 100,
			QuoteResult{CanStart: true, Reason: "ok", RequiredQuota: 25, RequiredDisplay: "＄0.250000", CurrentDisplay: "＄1.000000", FundingSource: BillingSourceWallet}},
		{"text", "直接账户免费模型零余额子 Key 用尽", model.QuotaWriteDirect, "fixture-free", "wallet_only", 0,
			QuoteResult{Reason: "insufficient_token_quota", RequiredDisplay: "＄0.000000"}},
		{"text", "直接账户免费模型有余额", model.QuotaWriteDirect, "fixture-free", "wallet_only", 100,
			QuoteResult{CanStart: true, Reason: "ok", RequiredDisplay: "＄0.000000", CurrentDisplay: "＄1.000000", FundingSource: BillingSourceWallet}},
		{"text", "继承账户免费模型零余额", model.QuotaWriteInherit, "fixture-free", "wallet_only", 0,
			QuoteResult{CanStart: true, Reason: "ok", RequiredDisplay: "＄0.000000", CurrentDisplay: "—"}},
		{"image", "直接账户付费估价余额不足", model.QuotaWriteDirect, "fixture-paid", "wallet_only", 20,
			QuoteResult{Reason: "insufficient_user_quota", RequiredQuota: 25, RequiredDisplay: "＄0.250000", CurrentDisplay: "＄0.200000", FundingSource: BillingSourceWallet}},
		{"image", "直接账户免费模型零余额", model.QuotaWriteDirect, "fixture-free", "wallet_only", 0,
			QuoteResult{Reason: "insufficient_user_quota", RequiredDisplay: "＄0.000000", CurrentDisplay: "＄0.000000", FundingSource: BillingSourceWallet}},
		{"image", "直接账户免费模型有余额", model.QuotaWriteDirect, "fixture-free", "wallet_only", 100,
			QuoteResult{CanStart: true, Reason: "ok", RequiredDisplay: "＄0.000000", CurrentDisplay: "＄1.000000", FundingSource: BillingSourceWallet}},
		{"image", "继承账户免费模型零余额", model.QuotaWriteInherit, "fixture-free", "wallet_only", 0,
			QuoteResult{CanStart: true, Reason: "ok", RequiredDisplay: "＄0.000000", CurrentDisplay: "—"}},
	} {
		t.Run(tc.kind+"/"+tc.name, func(t *testing.T) {
			setupAccountQuotaSettlement(t)
			setupDirectQuotePrices(t)
			settings := operation_setting.GetQuotaSetting()
			oldFree := settings.EnableFreeModelPreConsume
			settings.EnableFreeModelPreConsume = false
			t.Cleanup(func() { settings.EnableFreeModelPreConsume = oldFree })

			info := seedAccountQuotaSettlement(t, 19601, tc.balance, tc.mode)
			info.UserSetting.BillingPreference = tc.preference
			require.NoError(t, model.UpdateUserSetting(info.UserId, info.UserSetting))
			if tc.preference == "subscription_only" {
				seedSubscriptionPlanAndInstance(t, info.UserId, 100, 0, true, time.Hour)
			}
			in := QuoteInput{Model: tc.model}
			if tc.kind == "text" {
				in.Text, in.SubKeyTokenId = []byte(`{"prompt_tokens":1}`), info.TokenId
			} else {
				in.Body = []byte(`{"model":"` + tc.model + `","prompt":"a summer dress"}`)
			}

			res := ComputePreflightQuote(newBillingTestContext(t), info.UserId, in)
			assert.Equal(t, tc.want.CanStart, res.CanStart)
			assert.Equal(t, tc.want.Reason, res.Reason)
			assert.Equal(t, tc.want.RequiredQuota, res.RequiredQuota)
			assert.Equal(t, tc.want.RequiredDisplay, res.RequiredDisplay)
			assert.Equal(t, tc.want.FundingSource, res.FundingSource)
			assert.Equal(t, tc.want.CurrentDisplay, res.CurrentDisplay)
			assert.Equal(t, tc.balance, getUserQuota(t, info.UserId), "报价纯读，不改余额")
		})
	}
}
