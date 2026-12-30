package model

import (
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/stretchr/testify/require"
)

func TestASRDurationScopeAndFallback(t *testing.T) {
	const id = "asr-dummy"
	for _, tc := range []struct {
		name    string
		samples int64
		value   asrlive.Meter
		basis   string
		seconds int64
		review  bool
	}{
		{"last-final", 128000, asrlive.Meter{RequestID: id, Seconds: 2, Complete: true}, "provider_duration", 2, false},
		{"no-frames", 0, asrlive.Meter{}, "zero_frames", 0, false},
		{"silence", 128000, asrlive.Meter{}, "sent_upper_bound", 8, true},
		{"one-sample", 1, asrlive.Meter{}, "sent_upper_bound", 1, true},
		{"other-lane", 32001, asrlive.Meter{RequestID: "asr-other", Seconds: 1, Complete: true}, "sent_upper_bound", 3, true},
		{"invalid", 32001, asrlive.Meter{RequestID: id, Seconds: 1, Complete: true, OutOfRange: true}, "sent_upper_bound", 3, true},
		{"over-sent", 32001, asrlive.Meter{RequestID: id, Seconds: 4, Complete: true}, "sent_upper_bound", 3, true},
		{"unfinished", 32001, asrlive.Meter{RequestID: id, Seconds: 1}, "sent_upper_bound", 3, true},
		{"empty", 32001, asrlive.Meter{RequestID: id, Complete: true}, "sent_upper_bound", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := ASRStream{RequestID: id, QuotaPerSecond: 110, DurableEnd: tc.samples, AuthorizedEnd: tc.samples}
			require.NoError(t, r.measure(tc.value, false))
			require.Equal(t, tc.basis, r.BillingBasis)
			require.Equal(t, tc.seconds, r.BilledSeconds)
			require.Equal(t, tc.review, r.NeedsReview)
		})
	}
}

func TestASRFreezeOnlyUnprovenTailAndReviewOnce(t *testing.T) {
	cfg, in := asrFixture(t, 2200, 2200)
	ctx := t.Context()
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	refs, err := st.Open(ctx, in)
	require.NoError(t, err)
	_, err = asrActivateFixture(ctx, st)
	require.NoError(t, err)
	require.NoError(t, st.Checkpoint(ctx, map[string]int64{"host": asrHz, "guest": asrHz}))
	require.NoError(t, DB.Model(&ASRGroup{}).Where("group_request_id=?", cfg.GroupRequestID).Update("lease_until", 1).Error)
	for range 2 {
		require.NoError(t, ReapASR(ctx, 2))
	}
	receipt := func() ASRReceipt {
		r, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
		require.NoError(t, err)
		return r
	}
	r := receipt()
	require.False(t, r.Final)
	require.Equal(t, asrReviewHold, r.State)
	for _, item := range r.Streams {
		require.EqualValues(t, 110, item.Pending)
		require.EqualValues(t, 110, item.Charged)
		require.EqualValues(t, 330, item.Released)
	}
	require.Equal(t, 1760, getUserQuotaFromDB(t, cfg.OwnerID))
	admin, _ := directReviewFixture(t, DirectOperation{UserID: cfg.OwnerID})
	d := ASRReviewDecision{GroupRequestID: cfg.GroupRequestID, RequestID: refs[0].RequestID, OwnerID: cfg.OwnerID, TokenID: cfg.TokenID,
		EvidenceDigest: strings.Repeat("d", 64), ConfirmedSamples: asrHz, PossibleSamples: 2 * asrHz, SentSamples: asrHz}
	run := func(d ASRReviewDecision) error { return ResolveReviewedASRStream(ctx, admin, d) }
	require.Error(t, ResolveReviewedASRStream(ctx, AuthSessionIdentity{UserID: cfg.OwnerID}, d))
	token := admin
	token.SessionID = "pat:8"
	require.Error(t, ResolveReviewedASRStream(ctx, token, d))
	for _, alter := range []func(*ASRReviewDecision){
		func(d *ASRReviewDecision) { d.TokenID++ }, func(d *ASRReviewDecision) { d.OwnerID++ },
		func(d *ASRReviewDecision) { d.RequestID += "a" }, func(d *ASRReviewDecision) { d.GroupRequestID += "b" },
		func(d *ASRReviewDecision) { d.EvidenceDigest = "" }, func(d *ASRReviewDecision) { d.ConfirmedSamples-- },
		func(d *ASRReviewDecision) { d.PossibleSamples-- }, func(d *ASRReviewDecision) { d.SentSamples-- },
		func(d *ASRReviewDecision) { d.SentSamples = d.PossibleSamples + 1 },
	} {
		wrong := d
		alter(&wrong)
		require.Error(t, run(wrong))
	}
	require.Equal(t, r, receipt())
	require.NoError(t, run(d))
	require.Equal(t, 1870, getUserQuotaFromDB(t, cfg.OwnerID))
	after := receipt()
	require.False(t, after.Final)
	require.NoError(t, run(d))
	require.Equal(t, after, receipt())
	d.SentSamples++
	require.ErrorIs(t, run(d), ErrASRConflict)
	d.RequestID = refs[1].RequestID
	require.NoError(t, run(d))
	require.NoError(t, run(d))
	require.NoError(t, ReapASR(ctx, 2))
	require.NoError(t, st.Close(ctx, nil, "STOPPED"))
	final := receipt()
	require.True(t, final.Final)
	require.EqualValues(t, 330, final.Streams[0].Charged+final.Streams[1].Charged)
	require.Equal(t, 1870, getUserQuotaFromDB(t, cfg.OwnerID))
	require.Equal(t, 1870, reloadToken(t, cfg.TokenID).RemainQuota)
	var owner User
	require.NoError(t, DB.First(&owner, cfg.OwnerID).Error)
	require.EqualValues(t, 330, owner.UsedQuota)
	require.EqualValues(t, 2, owner.RequestCount)
	require.NoError(t, DB.Model(&UserSession{}).Where("sid=?", admin.SessionID).UpdateColumn("revoked_at", time.Now().Unix()).Error)
	require.Error(t, run(d))
}

func TestASRReviewRespectsOriginalPeriodAndZeroProof(t *testing.T) {
	cfg, in := asrFixture(t, 0, 1100)
	now := time.Now().Unix()
	sub := UserSubscription{UserId: cfg.OwnerID, AmountTotal: 1100, StartTime: now - 20, EndTime: now + 300, Status: "active", LastResetTime: now - 20}
	require.NoError(t, DB.Create(&sub).Error)
	ctx := t.Context()
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	refs, err := st.Open(ctx, in)
	require.NoError(t, err)
	_, err = asrActivateFixture(ctx, st)
	require.NoError(t, err)
	require.NoError(t, DB.Model(&ASRGroup{}).Where("group_request_id=?", cfg.GroupRequestID).Update("lease_until", 1).Error)
	require.NoError(t, ReapASR(ctx, 2))
	require.NoError(t, DB.First(&sub, sub.Id).Error)
	require.EqualValues(t, 220, sub.AmountUsed)
	admin, _ := directReviewFixture(t, DirectOperation{UserID: cfg.OwnerID})
	d := ASRReviewDecision{GroupRequestID: cfg.GroupRequestID, RequestID: refs[0].RequestID, OwnerID: cfg.OwnerID, TokenID: cfg.TokenID, EvidenceDigest: strings.Repeat("f", 64), PossibleSamples: asrHz}
	require.NoError(t, DB.Model(&sub).UpdateColumn("last_reset_time", now).Error)
	require.Error(t, ResolveReviewedASRStream(ctx, admin, d))
	require.NoError(t, DB.First(&sub, sub.Id).Error)
	require.EqualValues(t, 220, sub.AmountUsed)
	require.NoError(t, DB.Model(&sub).UpdateColumn("last_reset_time", now-20).Error)
	for _, ref := range refs {
		d.RequestID = ref.RequestID
		require.NoError(t, ResolveReviewedASRStream(ctx, admin, d))
	}
	require.NoError(t, DB.First(&sub, sub.Id).Error)
	require.Zero(t, sub.AmountUsed)
	require.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	require.Equal(t, 1100, reloadToken(t, cfg.TokenID).RemainQuota)
}

func TestASRAbandonAfterUnexpectedSessionExit(t *testing.T) {
	for _, state := range []string{"preparing", "active", "draining"} {
		t.Run(state, func(t *testing.T) {
			cfg, in := asrFixture(t, 1100, 1100)
			ctx := t.Context()
			st := NewASRStore(cfg)
			require.NoError(t, st.Begin(ctx))
			_, err := st.Open(ctx, in)
			require.NoError(t, err)
			if state == "preparing" {
				require.NoError(t, st.Prepare(ctx))
			} else {
				_, err = asrActivateFixture(ctx, st)
				require.NoError(t, err)
			}
			if state == "draining" {
				require.NoError(t, st.Seal(ctx, map[string]int64{"host": 1600, "guest": 1600}, "STOPPED"))
			}
			for range 2 {
				require.NoError(t, st.Abandon(ctx))
			}
			r, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
			require.NoError(t, err)
			require.Len(t, r.Streams, 2)
			for _, line := range r.Streams {
				switch state {
				case "preparing":
					require.True(t, r.Final)
					require.Equal(t, "zero_frames", line.BillingBasis)
					require.EqualValues(t, 550, line.Released)
				case "active":
					require.False(t, r.Final)
					require.Equal(t, asrReviewHold, line.BillingBasis)
					require.Zero(t, line.Charged)
					require.EqualValues(t, 110, line.Pending)
					require.EqualValues(t, 440, line.Released)
				case "draining":
					require.True(t, r.Final)
					require.EqualValues(t, 110, line.Charged)
					require.Zero(t, line.Pending)
					require.EqualValues(t, 440, line.Released)
				}
			}
		})
	}
}
