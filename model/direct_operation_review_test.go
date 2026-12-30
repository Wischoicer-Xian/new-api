package model

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func directReviewFixture(t *testing.T, op DirectOperation) (AuthSessionIdentity, DirectReviewDecision) {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(&UserSession{}))
	actor := User{Username: fmt.Sprintf("review-%d", op.UserID), AffCode: fmt.Sprintf("r%d", op.UserID), Status: common.UserStatusEnabled, Role: common.RoleAdminUser, AuthVersion: 1}
	require.NoError(t, DB.Create(&actor).Error)
	identity := AuthSessionIdentity{UserID: actor.Id, UserAuthVersion: 1, SessionVersion: 1, SessionID: common.GetUUID()}
	session := UserSession{SID: identity.SessionID, UserID: actor.Id, UserAuthVersion: 1, Version: 1, Status: UserSessionStatusActive, ExpiresAt: time.Now().Add(time.Hour).Unix()}
	require.NoError(t, DB.Create(&session).Error)
	return identity, DirectReviewDecision{RequestID: op.RequestID, OperationID: op.OperationID, UserID: op.UserID, TokenID: op.TokenID, SystemTokenID: op.SystemTokenID,
		ChannelID: op.ChannelID, Model: op.Model, Funding: op.Funding, SubscriptionID: op.SubscriptionID, Period: op.Period, Reserved: op.Reserved,
		EvidenceDigest: fmt.Sprintf("%064x", op.UserID), Action: "charge", Actual: 11}
}

func TestDirectReviewAuthorityAndExactOriginal(t *testing.T) {
	op := directLogFixture(t, false)
	require.NoError(t, CreateDirectOperation(&op, 20, "wallet_only", 0))
	require.NoError(t, MarkDirectOperationSending(&op, 7))
	admin, d := directReviewFixture(t, op)
	run := func() error { return ResolveReviewedDirectOperation(t.Context(), admin, d) }
	require.ErrorIs(t, run(), ErrDirectOperationInvalid)
	require.NoError(t, AbortDirectOperation(&op))
	require.Equal(t, DirectReview, op.State)
	for _, attempt := range []func(*DirectOperation) error{
		func(r *DirectOperation) error { return FinishDirectOperation(r, 11, true) },
		func(r *DirectOperation) error { return FinishDirectOperation(r, 0, false) },
		func(r *DirectOperation) error { return ResolveDirectFailure(r, "not_sent", 0, nil) },
		func(r *DirectOperation) error { return ResolveDirectFailure(r, "waived", 0, nil) },
		func(r *DirectOperation) error { return ResolveDirectFailure(r, "policy_fee", 11, nil) },
	} {
		stale := op
		stale.State = DirectSending
		require.ErrorIs(t, attempt(&stale), ErrDirectOperationInvalid)
		var persisted DirectOperation
		require.NoError(t, DB.Take(&persisted, op.ID).Error)
		require.Equal(t, op, persisted)
	}
	for _, modify := range []func(*DirectReviewDecision){
		func(x *DirectReviewDecision) { x.RequestID += "x" }, func(x *DirectReviewDecision) { x.UserID++ },
		func(x *DirectReviewDecision) { x.SystemTokenID++ }, func(x *DirectReviewDecision) { x.TokenID++ },
		func(x *DirectReviewDecision) { x.Model += "x" }, func(x *DirectReviewDecision) { x.ChannelID++ },
		func(x *DirectReviewDecision) { x.Funding = "subscription" }, func(x *DirectReviewDecision) { x.Period++ },
		func(x *DirectReviewDecision) { x.SubscriptionID++ }, func(x *DirectReviewDecision) { x.Reserved++ },
		func(x *DirectReviewDecision) { x.OperationID = strings.Repeat("b", 64) },
		func(x *DirectReviewDecision) { x.EvidenceDigest = "" }, func(x *DirectReviewDecision) { x.EvidenceDigest = "raw input" },
		func(x *DirectReviewDecision) { x.Actual = common.MaxQuota + 1 }, func(x *DirectReviewDecision) { x.Actual = -1 },
		func(x *DirectReviewDecision) { x.Action = "release" }, func(x *DirectReviewDecision) { x.Action = "override" },
	} {
		wrong := d
		modify(&wrong)
		require.Error(t, ResolveReviewedDirectOperation(t.Context(), admin, wrong))
	}
	for _, bad := range []AuthSessionIdentity{{}, {UserID: op.UserID}, {UserID: admin.UserID, SessionID: "pat:1", UserAuthVersion: 1, SessionVersion: 1}} {
		require.Error(t, ResolveReviewedDirectOperation(t.Context(), bad, d))
	}
	require.NoError(t, DB.Model(&User{}).Where("id=?", admin.UserID).Update("role", common.RoleCommonUser).Error)
	require.Error(t, run())
	require.NoError(t, DB.Model(&User{}).Where("id=?", admin.UserID).Update("role", common.RoleAdminUser).Error)
	require.NoError(t, DB.Model(&UserSession{}).Where("sid=?", admin.SessionID).Update("status", UserSessionStatusRevoked).Error)
	require.Error(t, run())
	require.NoError(t, DB.Model(&UserSession{}).Where("sid=?", admin.SessionID).Update("status", UserSessionStatusActive).Error)
	assertDirectOperationBalances(t, DB, op, 80, 80, 20)
	require.NoError(t, run())
	require.NoError(t, run())
	require.ErrorIs(t, FinishDirectOperation(&op, 11, true), ErrDirectOperationInvalid)
	d.EvidenceDigest = strings.Repeat("c", 64)
	require.Error(t, run())
	d.Action, d.Actual = "release", 0
	require.Error(t, run())
	var stored DirectOperation
	require.NoError(t, DB.Take(&stored, op.ID).Error)
	require.Equal(t, DirectSettled, stored.State)
	require.Equal(t, admin.UserID, stored.ReviewActorID)
	require.Positive(t, stored.ReviewedAt)
	require.Equal(t, 11, stored.NetCharge())
	var wallet User
	require.NoError(t, DB.Take(&wallet, op.UserID).Error)
	require.Equal(t, 89, wallet.Quota)
	require.Equal(t, 11, wallet.UsedQuota)
	require.Equal(t, 1, wallet.RequestCount)
}

func TestDirectReviewRecoveryDoesNotApplyTwice(t *testing.T) {
	for _, release := range []bool{true, false} {
		t.Run(fmt.Sprint(release), func(t *testing.T) {
			op := directLogFixture(t, false)
			require.NoError(t, CreateDirectOperation(&op, 20, "wallet_only", 0))
			require.NoError(t, MarkDirectOperationSending(&op, 0))
			require.NoError(t, AbortDirectOperation(&op))
			admin, d := directReviewFixture(t, op)
			if release {
				d.Action, d.Actual = "release", 0
			}
			require.NoError(t, DB.Exec("CREATE TRIGGER break_review BEFORE UPDATE ON tokens BEGIN SELECT RAISE(ABORT,'fixture rollback'); END").Error)
			require.ErrorContains(t, ResolveReviewedDirectOperation(t.Context(), admin, d), "fixture rollback")
			assertDirectOperationBalances(t, DB, op, 80, 80, 20)
			require.NoError(t, DB.Exec("DROP TRIGGER break_review").Error)
			other := d
			other.Action, other.Actual = "charge", 55
			require.Error(t, ResolveReviewedDirectOperation(t.Context(), admin, other))
			for range 2 {
				require.NoError(t, RecoverDirectOperations(t.Context(), 20))
			}
			require.NoError(t, ResolveReviewedDirectOperation(t.Context(), admin, d))
			require.Error(t, ResolveReviewedDirectOperation(t.Context(), admin, other))
			require.Error(t, FinishDirectOperation(&op, 0, false))
			var row DirectOperation
			require.NoError(t, DB.Take(&row, op.ID).Error)
			if release {
				require.Equal(t, DirectRefunded, row.State)
			} else {
				require.Equal(t, DirectSettled, row.State)
			}
			require.Equal(t, d.Actual, row.NetCharge())
			require.Equal(t, d.EvidenceDigest, row.ReviewEvidence)
			var wallet User
			var token Token
			require.NoError(t, DB.Take(&wallet, op.UserID).Error)
			require.NoError(t, DB.Take(&token, op.TokenID).Error)
			require.Equal(t, 100-d.Actual, wallet.Quota)
			require.Equal(t, wallet.Quota, token.RemainQuota)
			require.Equal(t, d.Actual, token.UsedQuota)
		})
	}
}

func TestDirectOperationTemporaryHoldNeverReenablesRevokedToken(t *testing.T) {
	for _, disabled := range []bool{false, true} {
		t.Run(fmt.Sprint(disabled), func(t *testing.T) {
			op := directLogFixture(t, false)
			oldRedis := common.RedisEnabled
			common.RedisEnabled = false
			t.Cleanup(func() { common.RedisEnabled = oldRedis })
			require.NoError(t, CreateDirectOperation(&op, 100, "wallet_only", 0))
			var token Token
			require.NoError(t, DB.Take(&token, op.TokenID).Error)
			require.Zero(t, token.RemainQuota)
			_, err := ValidateUserToken(token.Key)
			require.ErrorIs(t, err, ErrTokenInvalid)
			require.NoError(t, DB.Take(&token, op.TokenID).Error)
			require.Equal(t, common.TokenStatusEnabled, token.Status)
			if disabled {
				require.NoError(t, DB.Model(&token).Update("status", common.TokenStatusDisabled).Error)
				require.ErrorIs(t, MarkDirectOperationSending(&op, 0), ErrDirectOperationInvalid)
			}
			require.NoError(t, AbortDirectOperation(&op))
			_, err = ValidateUserToken(token.Key)
			if disabled {
				require.ErrorIs(t, err, ErrTokenInvalid)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
