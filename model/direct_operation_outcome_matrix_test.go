//go:build asr8matrix

package model

import (
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

// 每次只使用父矩阵已核空的库和专用缓存。两个调用各自开启原单事务。
func testDirectReviewRace(t *testing.T) {
	cfg := asr8MatrixAccount(t, 200, 100, 100)
	asr8MatrixPrimeCache(t, cfg, 0)
	op := directOperationMatrixOrder(cfg)
	require.NoError(t, CreateDirectOperation(&op, 20, "wallet_only", 0))
	require.NoError(t, MarkDirectOperationSending(&op, cfg.ChannelID))
	require.NoError(t, AbortDirectOperation(&op))
	admin, charge := directReviewFixture(t, op)
	refund := charge
	refund.Action, refund.Actual, refund.EvidenceDigest = "release", 0, fmt.Sprintf("%064x", 8)
	resolve := func(d DirectReviewDecision) error { return ResolveReviewedDirectOperation(t.Context(), admin, d) }
	left, right := directOperationMatrixRace(func() error { return resolve(charge) }, func() error { return resolve(refund) })
	winner, loser, requests := charge, refund, 1
	if left != nil {
		left, right = right, left
		winner, loser, requests = refund, charge, 0
	}
	require.NoError(t, left)
	require.ErrorIs(t, right, ErrDirectOperationInvalid)
	require.NoError(t, resolve(winner))
	require.ErrorIs(t, resolve(loser), ErrDirectOperationInvalid)
	row := directOperationMatrixRead(t, op.RequestID)
	require.Equal(t, winner.Action, row.Disposition)
	require.Equal(t, winner.EvidenceDigest, row.ReviewEvidence)
	require.Equal(t, admin.UserID, row.ReviewActorID)
	require.Equal(t, winner.Actual, row.NetCharge())
	directOperationMatrixAssertFunds(t, cfg, 100-winner.Actual, 100-winner.Actual, winner.Actual, winner.Actual, requests)
	asr8MatrixAssertCache(t, cfg, 100-winner.Actual, 100-winner.Actual, winner.Actual)
}

func testDirectOperationRollover(t *testing.T) {
	for i, target := range []int{0, 12, 25} {
		t.Run(fmt.Sprint(target), func(t *testing.T) {
			cfg := asr8MatrixAccount(t, 210+i, 100, 100)
			asr8MatrixPrimeCache(t, cfg, 0)
			_, sub := seedDirectOperationSubscription(t, DB, cfg.OwnerID, 100, 0, true)
			op := directOperationMatrixOrder(cfg)
			require.NoError(t, CreateDirectOperation(&op, 20, "subscription_first", 0))
			require.Equal(t, sub.Id, op.SubscriptionID)
			_, err := AdminDeleteUserSubscription(sub.Id)
			require.ErrorIs(t, err, ErrDirectDeletionPending)
			if target > 0 {
				require.NoError(t, MarkDirectOperationSending(&op, cfg.ChannelID))
			}
			require.NoError(t, DB.Model(&sub).UpdateColumns(map[string]any{"last_reset_time": common.GetTimestamp(), "amount_used": 7}).Error)
			if target > 0 {
				require.NoError(t, FinishDirectOperation(&op, target, true))
			} else {
				require.NoError(t, AbortDirectOperation(&op))
			}
			require.NoError(t, DB.Take(&sub, sub.Id).Error)
			require.EqualValues(t, 7, sub.AmountUsed)
			row := directOperationMatrixRead(t, op.RequestID)
			require.Equal(t, min(target, 20), row.NetCharge())
			require.Equal(t, max(20-target, 0), row.ExpiredRelease)
			require.Equal(t, max(target-20, 0), row.Uncovered)
			balances := asr8MatrixReadOwner(t, cfg)
			require.Equal(t, 100, balances.user.Quota)
			require.Equal(t, min(target, 20), balances.user.UsedQuota)
			require.EqualValues(t, target, balances.channel.UsedQuota)
			require.Equal(t, target, balances.token.UsedQuota)
			asr8MatrixAssertCache(t, cfg, 100, 100-target, target)
			_, err = AdminDeleteUserSubscription(sub.Id)
			require.NoError(t, err)
		})
	}
}

func testDirectOperationHiddenUser(t *testing.T) {
	u := User{Id: 8399, Username: "ordinary-hidden-user", AffCode: "hidden8", Quota: 100, Status: common.UserStatusEnabled}
	token := Token{Id: 18399, UserId: u.Id, Key: "synthetic-hidden-for-matrix", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100, Hidden: true}
	require.NoError(t, DB.Create(&u).Error)
	require.NoError(t, DB.Create(&token).Error)
	direct, err := DirectQuotaForBilling(u.Id, token.Id)
	require.NoError(t, err)
	require.False(t, direct)

	// 不写入普通请求或转写原单，开户标记本身就必须足以发现映射丢失。
	cfg := asr8MatrixAccount(t, 225, 100, 100)
	require.NoError(t, DB.Where("user_id=?", cfg.OwnerID).Delete(&WischoicerIdentity{}).Error)
	// 不复用指向正式句柄的账户缓存，模拟首次使用的新进程。
	fresh := DB.WithContext(t.Context())
	_, err = directQuotaForAccount(fresh, cfg.OwnerID, cfg.TokenID)
	require.Error(t, err)
}

// 用真实关单事务和当前库验证封口、投递及硬删的顺序。每个阶段都从主库重读。
func testDirectOperationASRDelete(t *testing.T) {
	ctx := t.Context()
	require.NoError(t, DB.AutoMigrate(&UserAccessToken{}, &UserSession{}, &AuthFlow{}, &TwoFABackupCode{}, &TwoFA{},
		&PasskeyCredential{}, &ExternalIdentityClaim{}, &UserOAuthBinding{}))
	setDeletionLogging(t, true)
	cfg := asr8MatrixAccount(t, 232, 2200, 5000)
	asr8MatrixPrimeCache(t, cfg, 0)
	st, _ := asr8MatrixOpen(t, cfg)
	requireHardDeleteDeferred(t, cfg.OwnerID)
	_, err := asrActivateFixture(ctx, st)
	require.NoError(t, err)
	sent := map[string]int64{"host": 1600, "guest": 1600}
	require.NoError(t, st.Seal(ctx, sent, "STOPPED"))
	requireHardDeleteDeferred(t, cfg.OwnerID)
	require.NoError(t, st.Close(ctx, sent, "STOPPED"))
	requireHardDeleteDeferred(t, cfg.OwnerID)
	require.NoError(t, ProjectASRLogs(ctx, 200))
	receipt, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	require.Len(t, receipt.Streams, 2)
	for _, stream := range receipt.Streams {
		require.Zero(t, stream.Pending)
		require.EqualValues(t, asrTestQuotaPerSecond, stream.Charged)
		require.Equal(t, "sent_upper_bound", stream.BillingBasis)
		require.True(t, stream.NeedsReview)
	}
	_, err = HardDeleteUserById(cfg.OwnerID)
	require.NoError(t, err)
	var n int64
	require.NoError(t, DB.Unscoped().Model(&User{}).Where("id=?", cfg.OwnerID).Count(&n).Error)
	require.Zero(t, n)
}
