package service

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupAccountQuotaSettlement(t *testing.T) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	// 创建订阅时另取一条连接读取数据库时钟。
	pool.SetMaxOpenConns(2)
	t.Cleanup(func() { assert.NoError(t, pool.Close()) })
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.Channel{},
		&model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{},
		&model.WischoicerRechargeCredit{}, &model.SubscriptionOrder{}, &model.Log{}))
	previousDB, previousLogDB := model.DB, model.LOG_DB
	oldBatch, oldRedis := common.BatchUpdateEnabled, common.RedisEnabled
	model.DB, model.LOG_DB = db, db
	common.BatchUpdateEnabled, common.RedisEnabled = true, false
	t.Cleanup(func() {
		WaitQuotaNotifyTasks()
		assert.NoError(t, model.PurgeSubscriptionPlanCache())
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.BatchUpdateEnabled, common.RedisEnabled = oldBatch, oldRedis
	})
	require.NoError(t, model.PurgeSubscriptionPlanCache())
}

func seedAccountQuotaSettlement(t *testing.T, id, quota int, mode string) *relaycommon.RelayInfo {
	t.Helper()
	key := fmt.Sprintf("synthetic-account-quota-%d", id)
	require.NoError(t, model.DB.Create(&model.User{
		Id: id, Username: fmt.Sprintf("quota-test-%d", id), AffCode: fmt.Sprint(id),
		Quota: quota, Status: common.UserStatusEnabled,
	}).Error)
	seedToken(t, id, id, key, quota)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id=?", id).Update("expired_time", -1).Error)
	identity := model.WischoicerIdentity{
		CloudID: fmt.Sprintf("p:lcqa:%016x", id), UserID: id, TokenID: id, QuotaWriteMode: mode,
	}
	require.NoError(t, model.DB.Create(&identity).Error)
	info := &relaycommon.RelayInfo{
		RelayFormat: types.RelayFormatOpenAI, RelayMode: relayconstant.RelayModeChatCompletions, Request: &dto.GeneralOpenAIRequest{},
		OriginModelName: "fixture", RequestId: fmt.Sprintf("simulated-quota-%d", id), UserId: id, TokenId: id, TokenKey: key,
	}
	info.UserSetting.BillingPreference = "wallet_only"
	info.UserSetting.QuotaWarningEnabled = common.GetPointer(false)
	return info
}

func TestAccountQuotaSettlementWithBatchEnabled(t *testing.T) {
	setupAccountQuotaSettlement(t)
	inherit := seedAccountQuotaSettlement(t, 87102, 100, model.QuotaWriteInherit)

	t.Run("direct wallet and token share rollback and commit", func(t *testing.T) {
		direct := seedAccountQuotaSettlement(t, 87101, 100, model.QuotaWriteDirect)
		token := settlementToken(direct)
		t.Run("token update rolls back wallet", func(t *testing.T) {
			writeErr := failSettlementTokenWrites(t, false)
			require.ErrorIs(t, model.SettleWalletQuota(direct.UserId, 24, token), writeErr)
		})
		assert.Equal(t, 100, getUserQuota(t, direct.UserId))
		assert.Equal(t, 100, getTokenRemainQuota(t, direct.TokenId))

		require.NoError(t, model.SettleWalletQuota(direct.UserId, 24, token))
		require.NoError(t, model.SettleWalletQuota(direct.UserId, -4, token))
		assert.Equal(t, 80, getUserQuota(t, direct.UserId))
		assert.Equal(t, 80, getTokenRemainQuota(t, direct.TokenId))
		assert.Equal(t, 20, getTokenUsedQuota(t, direct.TokenId))
	})

	t.Run("subscription owner is checked without a session", func(t *testing.T) {
		direct := seedAccountQuotaSettlement(t, 87111, 100, model.QuotaWriteDirect)
		sub := seedSubscriptionPlanAndInstance(t, direct.UserId, 50, 40, false, time.Hour)
		_, err := model.SettleSubscriptionQuota(sub.Id, 20, settlementToken(inherit))
		require.Error(t, err)
		assert.EqualValues(t, 40, getSubscriptionUsed(t, sub.Id))
		balance, err := model.GetSettledUserQuota(inherit.UserId)
		require.NoError(t, err)
		assert.Equal(t, 100, balance)
		assert.Zero(t, getTokenUsedQuota(t, inherit.TokenId))
		require.ErrorIs(t, model.PostConsumeSubscriptionQuota(sub.Id, 11, settlementToken(direct)), model.ErrSubscriptionAllowanceExceeded)
		assert.EqualValues(t, 40, getSubscriptionUsed(t, sub.Id))
		assert.Equal(t, 100, getTokenRemainQuota(t, direct.TokenId))

		applied, err := model.SettleSubscriptionQuota(sub.Id, 20, settlementToken(direct))
		require.NoError(t, err)
		assert.EqualValues(t, 10, applied, "the subscription caps while the token records the full charge")
		assert.EqualValues(t, 50, getSubscriptionUsed(t, sub.Id))
		assert.Equal(t, 20, getTokenUsedQuota(t, direct.TokenId))

		require.NoError(t, model.PostConsumeUserSubscriptionDelta(sub.Id, -25))
		assert.EqualValues(t, 25, getSubscriptionUsed(t, sub.Id))
		assert.Equal(t, 80, getTokenRemainQuota(t, direct.TokenId))
		assert.Equal(t, 100, getUserQuota(t, direct.UserId))

		require.NoError(t, model.DB.Model(sub).Update("end_time", common.GetTimestamp()-1).Error)
		require.ErrorIs(t, model.PostConsumeSubscriptionQuota(sub.Id, 5, settlementToken(direct)), model.ErrNoActiveSubscription)
		assert.Equal(t, 80, getTokenRemainQuota(t, direct.TokenId))
		applied, err = model.SettleSubscriptionQuota(sub.Id, -5, settlementToken(direct))
		require.NoError(t, err)
		assert.EqualValues(t, -5, applied)
		assert.EqualValues(t, 20, getSubscriptionUsed(t, sub.Id))
		assert.Equal(t, 85, getTokenRemainQuota(t, direct.TokenId))
	})

	t.Run("inherit keeps pending wallet and token deltas", func(t *testing.T) {
		token := settlementToken(inherit)
		require.NoError(t, model.SettleWalletQuota(inherit.UserId, 24, token))
		t.Cleanup(func() {
			assert.NoError(t, model.SettleWalletQuota(inherit.UserId, -24, token))
		})
		assert.Equal(t, 100, getUserQuota(t, inherit.UserId))
		assert.Equal(t, 100, getTokenRemainQuota(t, inherit.TokenId))
		balance, err := model.GetSettledUserQuota(inherit.UserId)
		require.NoError(t, err)
		assert.Equal(t, 76, balance)
	})
}

func TestAccountQuotaSubscriptionRefundUsesOriginalRecord(t *testing.T) {
	setupAccountQuotaSettlement(t)
	info := seedAccountQuotaSettlement(t, 87103, 100, model.QuotaWriteDirect)
	sub := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 40, false, time.Hour)
	t.Run("lost reservation response resolves from the original row", func(t *testing.T) {
		hookSettlementCommit(t, nil, loseSettlementAcknowledgement)
		result, err := model.PreConsumeUserSubscription(info.RequestId, info.UserId, "", 0, 20)
		require.NoError(t, err)
		assert.Equal(t, sub.Id, result.UserSubscriptionId)
		assert.EqualValues(t, 20, result.PreConsumed)
	})
	assert.EqualValues(t, 60, getSubscriptionUsed(t, sub.Id))

	t.Run("lost refund response resolves from the original row", func(t *testing.T) {
		hookSettlementCommit(t, nil, loseSettlementAcknowledgement)
		require.NoError(t, model.RefundSubscriptionPreConsume(info.RequestId))
	})
	require.NoError(t, model.RefundSubscriptionPreConsume(info.RequestId))
	assert.EqualValues(t, 40, getSubscriptionUsed(t, sub.Id))

	other := seedAccountQuotaSettlement(t, 87104, 100, model.QuotaWriteInherit)
	badRecord := model.SubscriptionPreConsumeRecord{
		RequestId: other.RequestId, UserId: other.UserId, UserSubscriptionId: sub.Id, PreConsumed: 20, Status: "consumed",
	}
	require.NoError(t, model.DB.Create(&badRecord).Error)
	require.Error(t, model.RefundSubscriptionPreConsume(other.RequestId))
	assert.EqualValues(t, 40, getSubscriptionUsed(t, sub.Id))
}

func TestAccountQuotaAsyncRefundKeepsOriginalSubscription(t *testing.T) {
	setupAccountQuotaSettlement(t)
	info := seedAccountQuotaSettlement(t, 87112, 100, model.QuotaWriteDirect)
	info.UserSetting.BillingPreference = "subscription_only"
	sub := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 10, false, time.Hour)
	ctx := newBillingTestContext(t)
	ctx.Request.Header.Set(directOperationHeader, fmt.Sprintf("%064x", 1))
	require.Nil(t, PreConsumeBilling(ctx, 20, info))
	require.NoError(t, info.Billing.ReserveBeforeSubmit(35))
	assert.EqualValues(t, 45, getSubscriptionUsed(t, sub.Id))
	assert.Equal(t, 65, getTokenRemainQuota(t, info.TokenId))

	// 即使请求里不再有兼容字段，也要按最初的资金来源处理该笔预扣。
	info.SubscriptionId = 0
	info.Billing.Refund(ctx)
	info.Billing.Refund(ctx)
	require.NoError(t, WaitBillingRefunds(t.Context()))
	assert.EqualValues(t, 10, getSubscriptionUsed(t, sub.Id))
	assert.Equal(t, 100, getTokenRemainQuota(t, info.TokenId))
	assert.Zero(t, getTokenUsedQuota(t, info.TokenId))
}

func TestAccountQuotaUnknownModeBlocksSubscriptionOnlyChanges(t *testing.T) {
	setupAccountQuotaSettlement(t)
	info := seedAccountQuotaSettlement(t, 87113, 100, "unknown")
	sub := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 40, true, time.Hour)
	record := model.SubscriptionPreConsumeRecord{
		RequestId: info.RequestId, UserId: info.UserId, UserSubscriptionId: sub.Id, PreConsumed: 20, Status: "consumed",
	}
	require.NoError(t, model.DB.Create(&record).Error)
	require.Error(t, model.PostConsumeUserSubscriptionDelta(sub.Id, -10))
	_, err := model.SettleUserSubscriptionDelta(sub.Id, -10)
	require.Error(t, err)
	require.Error(t, model.RefundSubscriptionPreConsume(info.RequestId))
	assert.EqualValues(t, 40, getSubscriptionUsed(t, sub.Id))
	require.NoError(t, model.DB.Take(&record, record.Id).Error)
	assert.Equal(t, "consumed", record.Status)
	quote := resolveFundingReadOnly(info.UserId, "subscription_first", 10)
	assert.False(t, quote.canStart)
	assert.Equal(t, "internal_error", quote.reason)
}

func TestAccountQuotaSubscriptionPurchaseChecksOrderAfterLostCommit(t *testing.T) {
	setupAccountQuotaSettlement(t)
	oldUnit := common.QuotaPerUnit
	common.QuotaPerUnit = 100
	t.Cleanup(func() { common.QuotaPerUnit = oldUnit })
	info := seedAccountQuotaSettlement(t, 87110, 100, model.QuotaWriteDirect)
	plan := model.SubscriptionPlan{
		Title: "synthetic-plan", DurationUnit: model.SubscriptionDurationDay,
		DurationValue: 1, TotalAmount: 60, PriceAmount: 0.4, Enabled: true,
	}
	require.NoError(t, model.DB.Create(&plan).Error)
	t.Run("lose order commit acknowledgement", func(t *testing.T) {
		hookSettlementCommit(t, nil, loseSettlementAcknowledgement)
		require.NoError(t, model.PurchaseSubscriptionWithBalance(info.UserId, plan.Id))
	})
	count, err := model.CountUserSubscriptionsByPlan(info.UserId, plan.Id)
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
	assert.Equal(t, 60, getUserQuota(t, info.UserId))
	assert.Zero(t, getTokenUsedQuota(t, info.TokenId))
}

func TestAccountQuotaHighBalanceExposure(t *testing.T) {
	setupAccountQuotaSettlement(t)
	setting := operation_setting.GetQuotaSetting()
	oldTrust, oldUnit := setting.TrustQuotaUSD, common.QuotaPerUnit
	setting.TrustQuotaUSD, common.QuotaPerUnit = 1, 100
	t.Cleanup(func() { setting.TrustQuotaUSD, common.QuotaPerUnit = oldTrust, oldUnit })
	info := seedAccountQuotaSettlement(t, 87105, 200, model.QuotaWriteDirect)
	ctx := newBillingTestContext(t)
	ctx.Request.Header.Set(directOperationHeader, fmt.Sprintf("%064x", 1))
	ctx.Set("token_quota", 200)
	require.Nil(t, PreConsumeBilling(ctx, 50, info))
	assert.Zero(t, info.Billing.GetPreConsumedQuota())
	assert.Equal(t, 200, getUserQuota(t, info.UserId))
	assert.Equal(t, 200, getTokenRemainQuota(t, info.TokenId))

	// 模拟免预扣请求仍在进行时，另一笔业务先完成钱包和令牌预扣。
	ok, err := model.TryReserveUserQuota(info.UserId, 170)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = model.TryReserveTokenQuota(info.TokenId, info.TokenKey, 170, false)
	require.NoError(t, err)
	require.True(t, ok)

	require.NoError(t, MarkDirectSending(info))
	require.NoError(t, SettleBilling(ctx, info, 50))
	require.NoError(t, SettleBilling(ctx, info, 50))
	assert.Equal(t, -20, getUserQuota(t, info.UserId))
	assert.Equal(t, -20, getTokenRemainQuota(t, info.TokenId))
	assert.Equal(t, 220, getTokenUsedQuota(t, info.TokenId))
	ok, err = model.TryReserveUserQuota(info.UserId, 1)
	require.NoError(t, err)
	assert.False(t, ok)
}

func TestAccountQuotaUnknownCommitFencesFurtherWrites(t *testing.T) {
	setupAccountQuotaSettlement(t)
	ctx := newBillingTestContext(t)
	ctx.Request.Header.Set(directOperationHeader, fmt.Sprintf("%064x", 1))

	t.Run("单笔事务提交确认丢失时没有半边扣款", func(t *testing.T) {
		info := seedAccountQuotaSettlement(t, 87109, 100, model.QuotaWriteDirect)
		info.UserSetting.BillingPreference = "wallet_first"
		seedSubscriptionPlanAndInstance(t, info.UserId, 100, 0, false, time.Hour)
		info.ForcePreConsume = true
		t.Run("lose wallet commit acknowledgement", func(t *testing.T) {
			hookSettlementCommit(t, nil, loseSettlementAcknowledgement)
			apiErr := PreConsumeBilling(ctx, 22, info)
			require.ErrorIs(t, apiErr, model.ErrSettlementCommitUnknown)
			assert.Equal(t, types.ErrorCodeUpdateDataError, apiErr.GetErrorCode())
		})
		require.ErrorIs(t, PreConsumeBilling(ctx, 22, info), model.ErrSettlementCommitUnknown)
		assert.Equal(t, 78, getUserQuota(t, info.UserId))
		assert.Equal(t, 78, getTokenRemainQuota(t, info.TokenId))
		assert.Equal(t, 22, getTokenUsedQuota(t, info.TokenId))
	})

	t.Run("fallback settlement has no session", func(t *testing.T) {
		info := seedAccountQuotaSettlement(t, 87106, 100, model.QuotaWriteDirect)
		t.Run("commit then lose acknowledgement", func(t *testing.T) {
			hookSettlementCommit(t, nil, loseSettlementAcknowledgement)
			require.ErrorIs(t, PostConsumeQuota(info, 30, 0, false), model.ErrSettlementCommitUnknown)
		})
		require.ErrorIs(t, PostConsumeQuota(info, 30, 0, false), model.ErrSettlementCommitUnknown)
		assert.Equal(t, 70, getUserQuota(t, info.UserId))
		assert.Equal(t, 30, getTokenUsedQuota(t, info.TokenId))
	})

	t.Run("supplemental subscription reserve stays pending review", func(t *testing.T) {
		info := seedAccountQuotaSettlement(t, 87107, 100, model.QuotaWriteDirect)
		sub := seedSubscriptionPlanAndInstance(t, info.UserId, 100, 0, false, time.Hour)
		info.UserSetting.BillingPreference = "subscription_only"
		require.Nil(t, PreConsumeBilling(ctx, 20, info))
		t.Run("commit then lose acknowledgement", func(t *testing.T) {
			hookSettlementCommit(t, nil, loseSettlementAcknowledgement)
			err := info.Billing.ReserveBeforeSubmit(30)
			require.ErrorIs(t, err, model.ErrSettlementCommitUnknown)
			var apiErr *types.NewAPIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, types.ErrorCodeUpdateDataError, apiErr.GetErrorCode())
		})
		assert.ErrorIs(t, info.Billing.ReserveBeforeSubmit(30), model.ErrSettlementCommitUnknown)
		assert.ErrorIs(t, info.Billing.Settle(35), model.ErrSettlementCommitUnknown)
		assert.False(t, info.Billing.NeedsRefund())
		info.Billing.Refund(ctx)
		assert.EqualValues(t, 30, getSubscriptionUsed(t, sub.Id))
		assert.Equal(t, 30, getTokenUsedQuota(t, info.TokenId))
	})
}

func TestAccountQuotaLookupFailureIsTechnical(t *testing.T) {
	setupAccountQuotaSettlement(t)
	info := seedAccountQuotaSettlement(t, 87108, 100, model.QuotaWriteDirect)
	seedSubscriptionPlanAndInstance(t, info.UserId, 100, 0, true, time.Hour)
	const callback = "test_fail_account_wallet_read"
	queries := model.DB.Callback().Query()
	require.NoError(t, queries.Before("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" {
			tx.AddError(errors.New("wallet read unavailable"))
		}
	}))
	t.Cleanup(func() { assert.NoError(t, queries.Remove(callback)) })

	quote := resolveFundingReadOnly(info.UserId, "wallet_first", 30)
	assert.False(t, quote.canStart)
	assert.Equal(t, "internal_error", quote.reason)
	info.UserSetting.BillingPreference = "wallet_first"
	apiErr := PreConsumeBilling(newBillingTestContext(t), 30, info)
	require.NotNil(t, apiErr)
	assert.Equal(t, types.ErrorCodeQueryDataError, apiErr.GetErrorCode())
	assert.Zero(t, getTokenUsedQuota(t, info.TokenId))
}

func TestAccountQuotaTokenReservationFailureClassification(t *testing.T) {
	setupAccountQuotaSettlement(t)
	info := seedAccountQuotaSettlement(t, 87114, 100, model.QuotaWriteDirect)
	info.ForcePreConsume = true
	ctx := newBillingTestContext(t)
	ctx.Request.Header.Set(directOperationHeader, fmt.Sprintf("%064x", 1))
	t.Run("write failure", func(t *testing.T) {
		writeErr := failSettlementTokenWrites(t, true)
		apiErr := PreConsumeBilling(ctx, 22, info)
		require.ErrorIs(t, apiErr, writeErr)
		assert.Equal(t, types.ErrorCodeUpdateDataError, apiErr.GetErrorCode())
	})
	assert.Zero(t, getTokenUsedQuota(t, info.TokenId))
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", info.TokenId).Update("remain_quota", 15).Error)
	apiErr := PreConsumeBilling(ctx, 22, info)
	require.ErrorIs(t, apiErr, errTokenQuotaInsufficient)
	assert.Equal(t, types.ErrorCodePreConsumeTokenQuotaFailed, apiErr.GetErrorCode())
	assert.Equal(t, 100, getUserQuota(t, info.UserId))
	assert.Equal(t, 15, getTokenRemainQuota(t, info.TokenId))
}
