package model

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const quotaManagementCloudID = "p:lcqa:0123456789abcdef"

func newDirectQuotaChild(t *testing.T) Token {
	t.Helper()
	require.True(t, WaitForWischoicerCacheInflight(3*time.Second))
	useConcurrentSQLiteDB(t, "lcqa_quota_management", &User{}, &Token{}, &WischoicerIdentity{}, &DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{},
		&TokenQuotaAdjustment{}, &TokenQuotaHold{}, &WischoicerRechargeCredit{})
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	t.Setenv("WISCHOICER_DIRECT_QUOTA_PRODUCT_CODES", "lcqa")
	master, err := ProvisionWischoicer(quotaManagementCloudID, "lcqa-management", "Synthetic-Only!42", "", false)
	require.NoError(t, err)
	t.Setenv("WISCHOICER_DIRECT_QUOTA_PRODUCT_CODES", "")
	require.NoError(t, DB.Model(&User{}).Where("id = ?", master.UserId).Update("quota", 100).Error)
	child, err := EnsureToken(EnsureTokenRequest{UserID: master.UserId, Name: "lcqa-child"})
	require.NoError(t, err)
	require.True(t, child.Token.StrictQuotaCap)
	require.NotEqual(t, master.Id, child.Token.Id)
	return child.Token
}

// 不创建监听端口或网络连接，所有缓存请求都在进程内失败。
func useUnavailableQuotaCache(t *testing.T) {
	t.Helper()
	oldRedis, oldClient := common.RedisEnabled, common.RDB
	common.RedisEnabled = true
	common.RDB = redis.NewClient(&redis.Options{
		MaxRetries: -1,
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("quota test cache offline")
		},
	})
	t.Cleanup(func() {
		assert.NoError(t, common.RDB.Close())
		common.RedisEnabled, common.RDB = oldRedis, oldClient
	})
}

func TestDirectQuotaManagementStrictChild(t *testing.T) {
	token := newDirectQuotaChild(t)
	other := createReserveTestUser(t, 60)
	otherToken := createHoldTestToken(t, other.Id, "ordinary-quota-test", 22)
	useUnavailableQuotaCache(t)
	_, err := GetTokenForQuotaDecision(otherToken.Id, other.Id)
	require.ErrorIs(t, err, ErrTokenQuotaCacheUnavailable)
	_, err = AdjustTokenQuota(decreaseRequest(other.Id, otherToken.Id, 2, "ordinary:reduce"))
	require.Error(t, err)
	_, err = ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		UserID: other.Id, TokenID: otherToken.Id, HoldID: "ordinary:hold", Quota: 2, Source: TokenQuotaHoldSourceSync,
	})
	require.Error(t, err)
	assert.Equal(t, 22, getTokenFromDB(t, otherToken.Id).RemainQuota)
	_, err = GetTokenForQuotaDecision(token.Id, other.Id)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)

	add := AdjustTokenQuotaRequest{UserID: token.UserId, TokenID: token.Id, Delta: 22, MaxRemainQuota: 100, IdempotencyKey: "lcqa:add"}
	result, err := AdjustTokenQuota(add)
	require.NoError(t, err)
	require.Equal(t, 22, result.RemainQuota)
	hold := ReserveTokenQuotaHoldRequest{UserID: token.UserId, TokenID: token.Id, HoldID: "lcqa:hold", Quota: 14, Source: TokenQuotaHoldSourceTask}
	for _, target := range []int{14, 14, 20} {
		hold.Quota = target
		reserved, err := ReserveTokenQuotaHold(hold)
		require.NoError(t, err)
		require.True(t, reserved)
	}
	second := hold
	second.HoldID, second.Quota = "lcqa:second", 3
	reserved, err := ReserveTokenQuotaHold(second)
	require.NoError(t, err)
	assert.False(t, reserved)
	quote, err := GetTokenForQuotaDecision(token.Id, token.UserId)
	require.NoError(t, err)
	assert.Equal(t, 2, quote.RemainQuota)
	assert.Equal(t, 20, quote.UsedQuota)

	decrease := decreaseRequest(token.UserId, token.Id, 9, "lcqa:reduce")
	decrease.RejectIfInsufficient = true
	_, err = AdjustTokenQuota(decrease)
	require.ErrorIs(t, err, ErrTokenQuotaInsufficient)
	require.Zero(t, countTokenQuotaAdjustments(t, token.UserId, decrease.IdempotencyKey))
	decrease.RejectIfInsufficient = false
	result, err = AdjustTokenQuota(decrease)
	require.NoError(t, err)
	assert.Equal(t, -2, result.AppliedDelta)
	assert.Zero(t, result.RemainQuota)
	assert.Equal(t, common.TokenStatusEnabled, result.Status)
	assert.Equal(t, 20, getTokenFromDB(t, token.Id).UsedQuota)

	refund, changed, err := ShrinkTokenQuotaHold(hold.HoldID, 12)
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, 8, refund)
	replay, err := AdjustTokenQuota(decrease)
	require.NoError(t, err)
	assert.True(t, replay.Duplicate)
	assert.Equal(t, -2, replay.AppliedDelta)
	assert.Equal(t, 8, replay.RemainQuota)
	_, _, released, err := SettleTokenQuotaHold(hold.HoldID, 5, TokenQuotaHoldReleasedBySettle)
	require.NoError(t, err)
	require.True(t, released)
	_, released, err = ReleaseTokenQuotaHold(hold.HoldID, TokenQuotaHoldReleasedByRefund)
	require.NoError(t, err)
	assert.False(t, released)
	assert.Equal(t, 15, getTokenFromDB(t, token.Id).RemainQuota)
	assert.Equal(t, 5, getTokenFromDB(t, token.Id).UsedQuota)
	wallet, err := GetSettledUserQuota(token.UserId)
	require.NoError(t, err)
	assert.Equal(t, 100, wallet)
	pending, err := pendingBatchUpdateDelta(BatchUpdateTypeTokenQuota, token.Id)
	require.NoError(t, err)
	assert.Zero(t, pending)
}

func TestDirectQuotaManagementUnverifiedOwner(t *testing.T) {
	token := newDirectQuotaChild(t)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token.Id).Update("remain_quota", 22).Error)
	hold := ReserveTokenQuotaHoldRequest{UserID: token.UserId, TokenID: token.Id, HoldID: "lcqa:original", Quota: 12, Source: TokenQuotaHoldSourceSync}
	reserved, err := ReserveTokenQuotaHold(hold)
	require.NoError(t, err)
	require.True(t, reserved)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", token.UserId).Update("quota_write_mode", "unknown").Error)
	_, err = GetSettledUserQuota(token.UserId)
	require.Error(t, err)
	_, err = GetTokenForQuotaDecision(token.Id, token.UserId)
	require.Error(t, err)
	_, err = AdjustTokenQuota(decreaseRequest(token.UserId, token.Id, 1, "lcqa:blocked"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrTokenQuotaInsufficient)
	hold.Quota = 13
	reserved, err = ReserveTokenQuotaHold(hold)
	require.Error(t, err)
	assert.False(t, reserved)
	_, changed, err := ReleaseTokenQuotaHold(hold.HoldID, TokenQuotaHoldReleasedByRefund)
	require.Error(t, err)
	assert.False(t, changed)
	assert.Equal(t, 10, getTokenFromDB(t, token.Id).RemainQuota)

	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", token.UserId).
		Updates(map[string]any{"quota_write_mode": QuotaWriteDirect, "revoked_at": common.GetTimestamp()}).Error)
	require.NoError(t, DB.Delete(&token).Error)
	useUnavailableQuotaCache(t)
	refund, changed, err := ReleaseTokenQuotaHold(hold.HoldID, TokenQuotaHoldReleasedByRefund)
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, 12, refund)
	var deleted Token
	require.NoError(t, DB.Unscoped().First(&deleted, token.Id).Error)
	assert.True(t, deleted.DeletedAt.Valid)
	assert.Equal(t, 22, deleted.RemainQuota)
	assert.Zero(t, deleted.UsedQuota)
}

func TestDirectQuotaManagementMissedTokenWrite(t *testing.T) {
	token := newDirectQuotaChild(t)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", token.Id).Update("remain_quota", 22).Error)
	hold := ReserveTokenQuotaHoldRequest{UserID: token.UserId, TokenID: token.Id, HoldID: "lcqa:miss", Quota: 12, Source: TokenQuotaHoldSourceSync}
	reserved, err := ReserveTokenQuotaHold(hold)
	require.NoError(t, err)
	require.True(t, reserved)
	// 隔离 SQLite 库让 UPDATE 成功返回但未修改任何行。
	require.NoError(t, DB.Exec("CREATE TRIGGER skip_quota BEFORE UPDATE OF remain_quota ON tokens BEGIN SELECT RAISE(IGNORE); END").Error)
	hold.Quota = 13
	reserved, err = ReserveTokenQuotaHold(hold)
	assert.Error(t, err, "a failed write is not an insufficient balance")
	assert.False(t, reserved)
	decrease := decreaseRequest(token.UserId, token.Id, 2, "lcqa:miss")
	_, err = AdjustTokenQuota(decrease)
	assert.Error(t, err)
	assert.NotErrorIs(t, err, ErrSettlementCommitUnknown)
	assert.Zero(t, countTokenQuotaAdjustments(t, token.UserId, decrease.IdempotencyKey))
	_, changed, err := ReleaseTokenQuotaHold(hold.HoldID, TokenQuotaHoldReleasedByRefund)
	assert.Error(t, err)
	assert.NotErrorIs(t, err, ErrSettlementCommitUnknown)
	assert.False(t, changed)
	summary, err := GetTokenQuotaInFlight(token.UserId, token.Id)
	require.NoError(t, err)
	assert.Equal(t, 12, summary.InFlightQuota)
	assert.Equal(t, 10, getTokenFromDB(t, token.Id).RemainQuota)
}

func TestDirectQuotaManagementLostCommitReply(t *testing.T) {
	token := newDirectQuotaChild(t)
	original := DB
	defer func() { DB = original }()
	var lost error
	add := AdjustTokenQuotaRequest{UserID: token.UserId, TokenID: token.Id, Delta: 22, MaxRemainQuota: 100, IdempotencyKey: "lcqa:add"}
	DB, lost = loseASRTestCommitReply(t, original)
	_, err := AdjustTokenQuota(add)
	require.ErrorIs(t, err, lost)
	require.ErrorIs(t, err, ErrSettlementCommitUnknown)
	DB = original
	receipt, err := AdjustTokenQuota(add)
	require.NoError(t, err)
	require.True(t, receipt.Duplicate)
	assert.Equal(t, 22, receipt.RemainQuota)

	hold := ReserveTokenQuotaHoldRequest{UserID: token.UserId, TokenID: token.Id, HoldID: "lcqa:uncertain", Quota: 22, Source: TokenQuotaHoldSourceSync}
	DB, lost = loseASRTestCommitReply(t, original)
	reserved, err := ReserveTokenQuotaHold(hold)
	require.ErrorIs(t, err, lost)
	require.ErrorIs(t, err, ErrSettlementCommitUnknown)
	assert.False(t, reserved)
	DB = original
	inFlight, err := GetTokenQuotaInFlight(token.UserId, token.Id)
	require.NoError(t, err)
	require.Equal(t, 22, inFlight.InFlightQuota)
	assert.Zero(t, getTokenFromDB(t, token.Id).RemainQuota)

	DB, lost = loseASRTestCommitReply(t, original)
	_, _, err = ReleaseTokenQuotaHold(hold.HoldID, TokenQuotaHoldReleasedByRefund)
	require.ErrorIs(t, err, lost)
	require.ErrorIs(t, err, ErrSettlementCommitUnknown)
	DB = original
	_, changed, err := ReleaseTokenQuotaHold(hold.HoldID, TokenQuotaHoldReleasedByRefund)
	require.NoError(t, err)
	assert.False(t, changed)
	after := getTokenFromDB(t, token.Id)
	assert.Equal(t, 22, after.RemainQuota)
	assert.Zero(t, after.UsedQuota)
}

func TestDirectQuotaManagementWalletAndSubscription(t *testing.T) {
	token := newDirectQuotaChild(t)
	setupSubGrantTestTables(t)
	setWischoicerCapacity(t, 150)
	other := createReserveTestUser(t, 100)
	addNewRecord(BatchUpdateTypeUserQuota, other.Id, -30)
	addNewRecord(BatchUpdateTypeRequestCount, token.UserId, 1)
	order := ReserveExternalRechargeRequest{
		OrderNo: "lcqa:order", NewApiUserId: token.UserId, Quota: 50, AmountCents: 1, Currency: "CNY", PaymentProvider: "synthetic",
	}
	_, err := ReserveExternalRecharge(t.Context(), order)
	require.NoError(t, err)
	assert.ErrorIs(t, CreditUserQuota(token.UserId, 1), ErrWischoicerQuotaCapacityExceeded)
	require.NoError(t, ReleaseExternalRecharge(t.Context(), order.OrderNo, "cancelled"))
	order.OrderNo = "lcqa:paid"
	_, err = ReserveExternalRecharge(t.Context(), order)
	require.NoError(t, err)
	now := GetDBTimestamp()
	credit := CreditExternalRechargeRequest{
		OrderNo: order.OrderNo, NewApiUserId: token.UserId, Quota: order.Quota, AmountCents: order.AmountCents,
		Currency: order.Currency, PaymentProvider: order.PaymentProvider, TransactionId: "lcqa:payment", PaidAt: now,
	}
	t.Cleanup(func() { assert.True(t, WaitForWischoicerCacheInflight(3*time.Second)) })
	paid, err := CreditExternalRecharge(t.Context(), credit)
	require.NoError(t, err)
	require.True(t, paid.Credited)
	paid, err = CreditExternalRecharge(t.Context(), credit)
	require.NoError(t, err)
	assert.True(t, paid.Duplicate)
	require.Equal(t, 150, getUserQuotaFromDB(t, token.UserId))

	grantRequest := WischoicerSubscriptionGrantRequest{
		ProductCode: "lcqa", CloudId: quotaManagementCloudID, UserId: token.UserId,
		GrantKey: "lcqa:subscription", AmountQuota: 35, StartTime: now, EndTime: now + 3600,
	}
	grant, err := GrantWischoicerSubscription(t.Context(), grantRequest)
	require.NoError(t, err)
	require.NoError(t, PostConsumeSubscriptionQuota(grant.SubscriptionId, 12, nil))
	replay, err := GrantWischoicerSubscription(t.Context(), grantRequest)
	require.NoError(t, err)
	assert.True(t, replay.Duplicate)
	assert.Equal(t, grant.SubscriptionId, replay.SubscriptionId)
	assert.EqualValues(t, 12, replay.AmountUsed)
	snapshot, err := GetManagedSubscriptionBalanceSnapshot(t.Context(), token.UserId, now)
	require.NoError(t, err)
	require.Len(t, snapshot.Buckets, 1)
	assert.EqualValues(t, 23, snapshot.ActiveRemaining)
	assert.EqualValues(t, 12, snapshot.ActiveUsed)
	_, err = VoidWischoicerSubscriptionGrant(t.Context(), grant.ProductCode, grant.GrantKey, "cancelled")
	require.NoError(t, err)
	voided, err := VoidWischoicerSubscriptionGrant(t.Context(), grant.ProductCode, grant.GrantKey, "cancelled")
	require.NoError(t, err)
	assert.True(t, voided.AlreadyVoided)
	assert.EqualValues(t, 12, voided.AmountUsed)
	snapshot, err = GetManagedSubscriptionBalanceSnapshot(t.Context(), token.UserId, now)
	require.NoError(t, err)
	assert.Empty(t, snapshot.Buckets)
	for id, expected := range map[int]int{token.UserId: 150, other.Id: 70} {
		balance, err := GetSettledUserQuota(id)
		require.NoError(t, err)
		assert.Equal(t, expected, balance)
	}
	assert.Equal(t, 100, getUserQuotaFromDB(t, other.Id))
	require.NoError(t, batchUpdate())
	assert.Equal(t, 70, getUserQuotaFromDB(t, other.Id))
	assert.Equal(t, 150, getUserQuotaFromDB(t, token.UserId))
	require.NoError(t, DB.Delete(&User{}, token.UserId).Error)
	_, err = GetSettledUserQuota(token.UserId)
	require.Error(t, err, "missing wallet must not trigger a zero-balance reminder")
}
