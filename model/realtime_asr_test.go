package model

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const asrTestQuotaPerSecond = 110

var _ asrlive.MeteredStore = (*ASRStore)(nil)

func asrFixture(t *testing.T, wallet, tokenQuota int) (ASRConfig, asrlive.Open) {
	t.Helper()
	truncateTables(t)
	require.NoError(t, DB.AutoMigrate(&WischoicerIdentity{}, &ASRGroup{}, &ASRStream{}, &ASRSegment{}))
	t.Cleanup(func() {
		for _, v := range []any{&ASRSegment{}, &ASRStream{}, &ASRGroup{}, &WischoicerIdentity{}} {
			DB.Where("1=1").Delete(v)
		}
	})
	user := createReserveTestUser(t, wallet)
	require.NoError(t, DB.Model(&user).Update("group", "asr").Error)
	token := Token{
		UserId: user.Id, Key: common.GetRandomString(40), Name: "asr-system", Hidden: true,
		Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: tokenQuota,
	}
	require.NoError(t, DB.Create(&token).Error)
	require.NoError(t, DB.Create(&WischoicerIdentity{
		CloudID: "p:lcqa:0123456789abcdef", UserID: user.Id, TokenID: token.Id, UserGroup: "asr",
		QuotaWriteMode: QuotaWriteDirect,
	}).Error)
	channel := Channel{Name: "test-asr", Status: common.ChannelStatusEnabled}
	require.NoError(t, DB.Create(&channel).Error)
	cfg := ASRConfig{OwnerID: user.Id, TokenID: token.Id, ChannelID: channel.Id, ProductCode: "lcqa", Group: "asr", GroupRequestID: common.NewRequestId(), Model: "qwen3-asr-flash-realtime", PriceVersion: "qa", Quote: asrTestQuote(asrTestQuotaPerSecond), QuotaPerSecond: asrTestQuotaPerSecond, UnitSamples: 1600}
	return cfg, asrlive.Open{OperationID: "begin-a", RunID: "show-a", Epoch: 1, Model: cfg.Model, Format: "pcm", SampleRate: 16000, Channels: 1, Sources: []string{"host", "guest"}}
}

func TestASRJointReserveAndClose(t *testing.T) {
	cfg, in := asrFixture(t, 1100, 2000)
	store := NewASRStore(cfg)
	ctx := context.Background()
	require.NoError(t, store.Begin(ctx))
	streams, err := store.Open(ctx, in)
	require.NoError(t, err)
	require.Len(t, streams, 2)
	require.NotEqual(t, streams[0].RequestID, streams[1].RequestID)
	g, err := asrActivateFixture(ctx, store)
	require.NoError(t, err)
	assert.Equal(t, int64(80000), g.Streams[0].ThroughSample)
	assert.True(t, g.ExpiresAt.After(time.Now()))
	repeated, err := store.Grant(ctx, 0, nil)
	require.NoError(t, err)
	assert.Equal(t, g, repeated)
	assert.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	require.ErrorIs(t, store.Checkpoint(ctx, map[string]int64{"host": 80001, "guest": 100}), ErrASRInvalid)
	require.NoError(t, store.Checkpoint(ctx, map[string]int64{"host": 16000, "guest": 8000}))
	held, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.Len(t, held.Streams, 2)
	for _, stream := range held.Streams {
		assert.EqualValues(t, 550, stream.Pending)
		assert.Zero(t, stream.Charged+stream.Released)
	}

	// 主路送出 1.5 秒，可信用量为 1 秒。结算不能按样本上界扣成 2 秒。
	sent := map[string]int64{"host": 24000, "guest": 8000}
	require.NoError(t, store.Seal(ctx, sent, "STOPPED"))
	require.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	meters := asrTestMeters(streams, map[string]int64{"host": 1, "guest": 1})
	require.NoError(t, store.CloseMetered(ctx, sent, "STOPPED", meters))
	require.NoError(t, store.Close(ctx, nil, "STOPPED"))
	assert.Equal(t, 880, getUserQuotaFromDB(t, cfg.OwnerID))
	assert.Equal(t, 1780, reloadToken(t, cfg.TokenID).RemainQuota)
	receipt, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	require.Len(t, receipt.Streams, 2)
	for _, stream := range receipt.Streams {
		assert.Equal(t, sent[stream.Source], stream.ConfirmedSamples)
		assert.Equal(t, "provider_duration", stream.BillingBasis)
		assert.EqualValues(t, 1, stream.BilledSeconds)
		assert.False(t, stream.NeedsReview)
		assert.EqualValues(t, 110, stream.Charged)
		assert.EqualValues(t, 440, stream.Released)
	}
	_, err = GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID+1, cfg.ProductCode, streams[0].RequestID)
	require.ErrorIs(t, err, ErrASRNotFound)
}

func TestASRSubscriptionBoundary(t *testing.T) {
	cfg, in := asrFixture(t, 2200, 5000)
	ctx := t.Context()
	now := time.Now().Unix()
	sub := UserSubscription{UserId: cfg.OwnerID, AmountTotal: 440, StartTime: now - 20, EndTime: now + 3600, Status: "active", AllowWalletOverflow: true}
	require.NoError(t, DB.Create(&sub).Error)
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	g, err := asrActivateFixture(ctx, st)
	require.NoError(t, err)
	assert.EqualValues(t, 32000, g.Streams[0].ThroughSample)
	assert.Equal(t, 2200, getUserQuotaFromDB(t, cfg.OwnerID))
	advanced := map[string]int64{"host": 16000, "guest": 16000}
	next, err := st.Grant(ctx, g.GrantSeq, advanced)
	require.NoError(t, err)
	assert.EqualValues(t, 96000, next.Streams[1].ThroughSample)
	assert.Equal(t, 1320, getUserQuotaFromDB(t, cfg.OwnerID))
	require.NoError(t, st.Checkpoint(ctx, map[string]int64{"host": 32000, "guest": 32000}))
	require.NoError(t, st.Close(ctx, map[string]int64{"host": 40000, "guest": 40000}, "STOPPED"))
	r, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	assert.Len(t, r.Segments, 4)
	assert.True(t, r.Final)
	assert.Equal(t, 1980, getUserQuotaFromDB(t, cfg.OwnerID))
	assert.Equal(t, 4340, reloadToken(t, cfg.TokenID).RemainQuota)
	require.NoError(t, DB.First(&sub, sub.Id).Error)
	assert.EqualValues(t, 440, sub.AmountUsed)
}

func TestASRGrantReplayRechecksSubscription(t *testing.T) {
	for _, tc := range []struct {
		name         string
		batch, renew bool
	}{
		{"非批量首次授权", false, false},
		{"非批量续用", false, true},
		{"批量首次授权", true, false},
		{"批量续用", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, in := asrFixture(t, 2200, 2200)
			old := common.BatchUpdateEnabled
			common.BatchUpdateEnabled = tc.batch
			t.Cleanup(func() { common.BatchUpdateEnabled = old })
			now := common.GetTimestamp()
			sub := UserSubscription{UserId: cfg.OwnerID, AmountTotal: 2200, StartTime: now - 60, EndTime: now + 3600, Status: "active", AllowWalletOverflow: true}
			require.NoError(t, DB.Create(&sub).Error)
			ctx := t.Context()
			st := NewASRStore(cfg)
			require.NoError(t, st.Begin(ctx))
			_, err := st.Open(ctx, in)
			require.NoError(t, err)
			grant, err := asrActivateFixture(ctx, st)
			require.NoError(t, err)
			var prev int64
			var sent map[string]int64
			charged := 0
			if tc.renew {
				prev = grant.GrantSeq
				sent = map[string]int64{"host": 16000, "guest": 16000}
				grant, err = st.Grant(ctx, prev, sent)
				require.NoError(t, err)
				charged = 220
			}

			// 有效重放必须返回同一许可，不能续期、重复预占或推进原单版本。
			before, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
			require.NoError(t, err)
			replay, err := st.Grant(ctx, prev, sent)
			require.NoError(t, err)
			assert.Equal(t, grant, replay)
			require.NoError(t, DB.Model(&sub).Update("status", "cancelled").Error)
			// 钱包仍充足，原订阅撤销后也不能凭相同请求重取送音许可。
			denied, err := st.Grant(ctx, prev, sent)
			require.ErrorIs(t, err, ErrASRRevoked)
			assert.Zero(t, denied)
			after, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			require.NoError(t, st.Close(ctx, sent, "STOPPED"))
			require.NoError(t, DB.First(&sub, sub.Id).Error)
			assert.EqualValues(t, charged, sub.AmountUsed)
			assert.Equal(t, 2200, getUserQuotaFromDB(t, cfg.OwnerID))
			assert.Equal(t, 2200-charged, reloadToken(t, cfg.TokenID).RemainQuota)
		})
	}
}

func TestASRRevocationAndRecovery(t *testing.T) {
	cfg, in := asrFixture(t, 0, 2000)
	ctx := t.Context()
	now := time.Now().Unix()
	sub := UserSubscription{UserId: cfg.OwnerID, AmountTotal: 2200, StartTime: now - 10, EndTime: now + 3600, Status: "active", AllowWalletOverflow: true}
	require.NoError(t, DB.Create(&sub).Error)
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	_, err = asrActivateFixture(ctx, st)
	require.NoError(t, err)
	sent := map[string]int64{"host": 16000, "guest": 16000}
	require.NoError(t, st.Checkpoint(ctx, sent))
	require.NoError(t, DB.Model(&sub).Update("status", "cancelled").Error)
	_, err = st.Grant(ctx, 1, sent)
	require.ErrorIs(t, err, ErrASRRevoked)
	require.NoError(t, DB.Model(&ASRGroup{}).Where("group_request_id=?", cfg.GroupRequestID).Update("lease_until", 1).Error)
	require.NoError(t, ReapASR(ctx, 10))
	require.NoError(t, ReapASR(ctx, 10))
	r, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	assert.False(t, r.Final)
	assert.Equal(t, "review_hold", r.State)
	require.Len(t, r.Streams, 2)
	for _, stream := range r.Streams {
		assert.EqualValues(t, 16000, stream.ConfirmedSamples)
		assert.EqualValues(t, 1, stream.BilledSeconds)
		assert.True(t, stream.NeedsReview)
		assert.EqualValues(t, 110, stream.Charged)
		assert.EqualValues(t, 110, stream.Pending)
		assert.EqualValues(t, 330, stream.Released)
	}
	assert.Equal(t, 1560, reloadToken(t, cfg.TokenID).RemainQuota)
	require.NoError(t, DB.First(&sub, sub.Id).Error)
	assert.EqualValues(t, 440, sub.AmountUsed)
	assert.Equal(t, "cancelled", sub.Status)
}

func TestASRCutAndRounding(t *testing.T) {
	cfg, in := asrFixture(t, 10000, 10000)
	ctx := t.Context()
	for i, n := range []int64{640, 960} {
		cfg.GroupRequestID = common.NewRequestId()
		in.Epoch = int64(i + 1)
		in.OperationID = common.NewRequestId()
		st := NewASRStore(cfg)
		require.NoError(t, st.Begin(ctx))
		_, err := st.Open(ctx, in)
		require.NoError(t, err)
		_, err = asrActivateFixture(ctx, st)
		require.NoError(t, err)
		require.NoError(t, st.Close(ctx, map[string]int64{"host": n, "guest": n}, "CUT"))
		r, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
		require.NoError(t, err)
		require.True(t, r.Final)
		require.Len(t, r.Streams, 2)
		for _, stream := range r.Streams {
			assert.Equal(t, n, stream.ConfirmedSamples)
			assert.EqualValues(t, 1, stream.BilledSeconds)
			assert.True(t, stream.NeedsReview)
			assert.EqualValues(t, 110, stream.Charged)
		}
	}
	assert.Equal(t, 9560, getUserQuotaFromDB(t, cfg.OwnerID))
	assert.Equal(t, 9560, reloadToken(t, cfg.TokenID).RemainQuota)
}

func TestASRDoesNotSpendForAnotherWorkload(t *testing.T) {
	cfg, in := asrFixture(t, 1540, 5000)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	ctx := t.Context()
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	g, err := asrActivateFixture(ctx, st)
	require.NoError(t, err)
	accepted, err := TryReserveUserQuota(cfg.OwnerID, 440)
	require.NoError(t, err)
	require.True(t, accepted)
	progress := map[string]int64{"host": 16000, "guest": 16000}
	require.NoError(t, st.Checkpoint(ctx, progress))
	_, err = st.Grant(ctx, g.GrantSeq, progress)
	require.ErrorIs(t, err, ErrASRCredits)
	// 已预留时段内仍可用。余额归零后续用失败不会预扣下一份。
	for i := int64(2); i <= 5; i++ {
		progress["host"], progress["guest"] = i*16000, i*16000
		require.NoError(t, st.Checkpoint(ctx, progress))
	}
	require.ErrorIs(t, st.Checkpoint(ctx, map[string]int64{"guest": 80001}), ErrASRInvalid)
	require.NoError(t, st.Close(ctx, progress, "CREDITS_EXHAUSTED"))
	assert.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	assert.Equal(t, 3900, reloadToken(t, cfg.TokenID).RemainQuota)
	require.NoError(t, IncreaseUserQuota(cfg.OwnerID, 440, true))
	_, err = st.Grant(ctx, g.GrantSeq, progress)
	require.ErrorIs(t, err, ErrASRRevoked)
	assert.Equal(t, 440, getUserQuotaFromDB(t, cfg.OwnerID))
}

func TestASRShortPeriodAndTokenGuard(t *testing.T) {
	for _, tt := range []struct {
		name           string
		period, wallet int
		allow          bool
		want           error
	}{
		{"one-leg-each", 110, 110, true, nil},
		{"no-split", 109, 111, true, ErrASRCredits},
		{"forbid-wallet", 110, 500, false, ErrASRCredits},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, in := asrFixture(t, tt.wallet, 220)
			ctx := t.Context()
			now := time.Now().Unix()
			sub := UserSubscription{UserId: cfg.OwnerID, AmountTotal: int64(tt.period), StartTime: now - 10, EndTime: now + 3600, Status: "active", AllowWalletOverflow: tt.allow}
			require.NoError(t, DB.Create(&sub).Error)
			st := NewASRStore(cfg)
			require.NoError(t, st.Begin(ctx))
			lines, err := st.Open(ctx, in)
			require.NoError(t, err)
			g, err := asrActivateFixture(ctx, st)
			require.ErrorIs(t, err, tt.want)
			if tt.want == nil {
				require.Len(t, g.Streams, 2)
				assert.EqualValues(t, 16000, g.Streams[0].ThroughSample)
				assert.EqualValues(t, 16000, g.Streams[1].ThroughSample)
				assert.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
				receipt, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, lines[0].RequestID)
				require.NoError(t, err)
				assert.Len(t, receipt.Streams, 1)
				assert.False(t, receipt.Final)
			}
			require.NoError(t, st.Close(ctx, nil, "STOPPED"))
			assert.Equal(t, tt.wallet, getUserQuotaFromDB(t, cfg.OwnerID))
			assert.Equal(t, 220, reloadToken(t, cfg.TokenID).RemainQuota)
			require.NoError(t, DB.First(&sub, sub.Id).Error)
			assert.Zero(t, sub.AmountUsed)
		})
	}
}

func TestASRDirectBatchStillDeniesOverlappingGrants(t *testing.T) {
	prev := common.BatchUpdateEnabled
	t.Cleanup(func() { common.BatchUpdateEnabled = prev })
	common.BatchUpdateEnabled = true
	t.Setenv("WISCHOICER_DIRECT_QUOTA_PRODUCT_CODES", "")
	cfg, in := asrFixture(t, 2200, 2000)
	ctx := t.Context()
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	cfg.GroupRequestID = common.NewRequestId()
	in.Epoch++
	in.OperationID = "second"
	other := NewASRStore(cfg)
	require.NoError(t, other.Begin(ctx))
	_, err = other.Open(ctx, in)
	require.ErrorIs(t, err, ErrASRConflict)
	require.NoError(t, st.Close(ctx, nil, "STOPPED"))
	_, err = other.Open(ctx, in)
	require.NoError(t, err)
	g, err := asrActivateFixture(ctx, other)
	require.NoError(t, err)
	assert.Equal(t, 1100, getUserQuotaFromDB(t, cfg.OwnerID))
	token := reloadToken(t, cfg.TokenID)
	assert.Equal(t, 900, token.RemainQuota)
	reserved, err := TryReserveTokenQuota(token.Id, token.Key, 1000, false)
	require.NoError(t, err)
	assert.False(t, reserved)
	next, err := other.Grant(ctx, g.GrantSeq, map[string]int64{"host": 16000, "guest": 16000})
	require.NoError(t, err)
	assert.Equal(t, g.GrantSeq+1, next.GrantSeq)
	assert.Greater(t, next.Streams[0].ThroughSample, g.Streams[0].ThroughSample)
	require.NoError(t, other.Close(ctx, nil, "STOPPED"))
	assert.Equal(t, 1980, getUserQuotaFromDB(t, cfg.OwnerID))
	assert.Equal(t, 1780, reloadToken(t, cfg.TokenID).RemainQuota)
}

func TestASRNewConsumptionRequiresDirectAccount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		batch bool
	}{{"batch disabled", false}, {"batch enabled", true}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, in := asrFixture(t, 220, 220)
			prev := common.BatchUpdateEnabled
			t.Cleanup(func() { common.BatchUpdateEnabled = prev })
			common.BatchUpdateEnabled = tc.batch
			ctx := t.Context()
			st := NewASRStore(cfg)
			setMode := func(mode string) {
				t.Helper()
				require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id=?", cfg.OwnerID).
					Update("quota_write_mode", mode).Error)
			}

			setMode(QuotaWriteInherit)
			require.ErrorIs(t, st.Begin(ctx), ErrASRRevoked)
			_, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
			require.ErrorIs(t, err, ErrASRNotFound)
			setMode(QuotaWriteDirect)
			require.NoError(t, st.Begin(ctx))

			setMode("unknown")
			lines, err := st.Open(ctx, in)
			require.ErrorIs(t, err, ErrASRRevoked)
			require.Empty(t, lines)
			setMode(QuotaWriteDirect)
			lines, err = st.Open(ctx, in)
			require.NoError(t, err)

			setMode(QuotaWriteInherit)
			require.ErrorIs(t, st.Prepare(ctx), ErrASRRevoked)
			assert.Equal(t, 220, getUserQuotaFromDB(t, cfg.OwnerID))
			assert.Equal(t, 220, reloadToken(t, cfg.TokenID).RemainQuota)
			setMode(QuotaWriteDirect)
			require.NoError(t, st.Prepare(ctx))
			assert.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
			assert.Zero(t, reloadToken(t, cfg.TokenID).RemainQuota)
			for _, line := range lines {
				require.NoError(t, st.BindSession(ctx, line.RequestID, "fixture-"+line.RequestID))
			}
			setMode(QuotaWriteInherit)
			_, err = st.Grant(ctx, 0, nil)
			require.ErrorIs(t, err, ErrASRRevoked)
			setMode(QuotaWriteDirect)
			g, err := st.Grant(ctx, 0, nil)
			require.NoError(t, err)
			setMode("unknown")
			for _, prev := range []int64{0, g.GrantSeq} {
				denied, err := st.Grant(ctx, prev, nil)
				require.ErrorIs(t, err, ErrASRRevoked)
				assert.Zero(t, denied)
			}
			require.NoError(t, st.Close(ctx, nil, "STOPPED"))
			require.NoError(t, st.Close(ctx, nil, "STOPPED"))
			assert.Equal(t, 220, getUserQuotaFromDB(t, cfg.OwnerID))
			assert.Equal(t, 220, reloadToken(t, cfg.TokenID).RemainQuota)
		})
	}
}

func TestASRDrainingSessionCannotSendOrHoldNextPair(t *testing.T) {
	cfg, in := asrFixture(t, 2200, 2200)
	ctx := t.Context()
	start := func(op string, epoch int64) (*ASRStore, error) {
		cfg.GroupRequestID = common.NewRequestId()
		st := NewASRStore(cfg)
		require.NoError(t, st.Begin(ctx))
		in.OperationID, in.Epoch = op, epoch
		_, err := st.Open(ctx, in)
		return st, err
	}
	first, err := start("first", 1)
	require.NoError(t, err)
	grant, err := asrActivateFixture(ctx, first)
	require.NoError(t, err)
	pos := map[string]int64{"host": 1600, "guest": 1600}
	require.NoError(t, first.Seal(ctx, pos, "STOPPED"))
	require.Equal(t, 1100, getUserQuotaFromDB(t, cfg.OwnerID))
	sealed, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, first.cfg.GroupRequestID)
	require.NoError(t, err)
	require.False(t, sealed.Final)
	require.Len(t, sealed.Streams, 2)
	for _, stream := range sealed.Streams {
		assert.EqualValues(t, 1600, stream.ConfirmedSamples)
		assert.EqualValues(t, 550, stream.Pending)
		assert.Zero(t, stream.Charged+stream.Released)
	}
	_, err = first.Grant(ctx, grant.GrantSeq, pos)
	require.ErrorIs(t, err, ErrASRRevoked)
	require.ErrorIs(t, first.Checkpoint(ctx, pos), ErrASRRevoked)
	second, err := start("second", 2)
	require.NoError(t, err)
	_, err = asrActivateFixture(ctx, second)
	require.NoError(t, err)
	require.NoError(t, second.Seal(ctx, pos, "STOPPED"))
	require.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	third, err := start("third", 3)
	require.ErrorIs(t, err, ErrASRConflict)
	require.NoError(t, first.Close(ctx, pos, "STOPPED"))
	_, err = third.Open(ctx, in)
	require.NoError(t, err)
	require.NoError(t, third.Close(ctx, nil, "STOPPED"))
	require.NoError(t, DB.Model(&ASRGroup{}).Where("group_request_id=?", second.cfg.GroupRequestID).Update("lease_until", 1).Error)
	require.NoError(t, ReapASR(ctx, 5))
	recovered, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, second.cfg.GroupRequestID)
	require.NoError(t, err)
	require.True(t, recovered.Final, "已封口的原单没有不确定的发送尾段")
	require.NoError(t, second.Close(ctx, pos, "STOPPED"))
	require.Equal(t, 1760, getUserQuotaFromDB(t, cfg.OwnerID))
	require.Equal(t, 1760, reloadToken(t, cfg.TokenID).RemainQuota)
}

func TestASRHourBoundaryKeepsSentSegmentsAndDoesNotRebill(t *testing.T) {
	cfg, in := asrFixture(t, 1100, 1100)
	ctx := t.Context()
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	refs, err := st.Open(ctx, in)
	require.NoError(t, err)
	_, err = asrActivateFixture(ctx, st)
	require.NoError(t, err)
	now, err := asrNow(DB)
	require.NoError(t, err)
	old := now/asrHour*asrHour - asrHour
	require.NoError(t, DB.Model(&ASRSegment{}).Where("hour_start>?", old).Update("hour_start", old).Error)
	// 旧时段 40 毫秒，另一条来源在整点后才发送。重复处理边界不能改总额或多计一份。
	end := map[string]int64{"host": 640, "guest": 0}
	require.NoError(t, st.BeginHour(ctx, end))
	require.NoError(t, st.BeginHour(ctx, end))
	require.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	held, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.Len(t, held.Streams, 2)
	for _, stream := range held.Streams {
		assert.EqualValues(t, 550, stream.Pending)
		assert.Zero(t, stream.Charged+stream.Released)
	}
	require.NoError(t, st.Close(ctx, map[string]int64{"host": 1600, "guest": 1600}, "STOPPED"))
	rec, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.True(t, rec.Final)
	require.Len(t, rec.Segments, 3)
	type hourlyUsage struct{ samples, charged, released int64 }
	byHour := map[string]hourlyUsage{}
	for _, p := range rec.Segments {
		usage := byHour[p.HourStart]
		usage.samples += p.ConfirmedEnd - p.StartSample
		usage.charged += p.Charged
		usage.released += p.Released
		byHour[p.HourStart] = usage
		require.Equal(t, p.Reserved, p.Released+p.Charged)
	}
	// 跨整点的一秒归入其首个样本所在的旧时段。
	require.Equal(t, map[string]hourlyUsage{
		asrUTCFromMillis(old).Format("2006-01-02T15:04:05Z"):           {samples: 640, charged: 110},
		asrUTCFromMillis(old + asrHour).Format("2006-01-02T15:04:05Z"): {samples: 2560, charged: 110, released: 880},
	}, byHour)
	one, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, refs[0].RequestID)
	require.NoError(t, err)
	require.Len(t, one.Segments, 2)
	require.Len(t, one.Streams, 1)
	require.EqualValues(t, 110, one.Streams[0].Charged)
	require.Equal(t, 880, getUserQuotaFromDB(t, cfg.OwnerID))
	require.Equal(t, 880, reloadToken(t, cfg.TokenID).RemainQuota)
}

func TestASRRefundDoesNotReEnableDeletedCredentialOrOverflowWallet(t *testing.T) {
	for _, mode := range []string{"deleted-token", "wallet-full"} {
		t.Run(mode, func(t *testing.T) {
			cfg, in := asrFixture(t, 1100, 1100)
			ctx := t.Context()
			st := NewASRStore(cfg)
			require.NoError(t, st.Begin(ctx))
			_, err := st.Open(ctx, in)
			require.NoError(t, err)
			_, err = asrActivateFixture(ctx, st)
			require.NoError(t, err)
			sent := map[string]int64{"host": 1600, "guest": 1600}
			require.NoError(t, st.Checkpoint(ctx, sent))
			if mode == "deleted-token" {
				require.NoError(t, DB.Delete(&Token{}, cfg.TokenID).Error)
			} else {
				require.NoError(t, DB.Model(&User{}).Where("id=?", cfg.OwnerID).Update("quota", common.MaxWalletQuota).Error)
				require.ErrorIs(t, st.Close(ctx, sent, "STOPPED"), ErrASRUnavailable)
				rec, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
				require.NoError(t, err)
				require.False(t, rec.Final)
				require.EqualValues(t, common.MaxWalletQuota, getUserQuotaFromDB(t, cfg.OwnerID))
				require.NoError(t, DB.Model(&User{}).Where("id=?", cfg.OwnerID).Update("quota", 0).Error)
			}
			require.NoError(t, st.Close(ctx, sent, "STOPPED"))
			require.NoError(t, st.Close(ctx, sent, "STOPPED"))
			require.Equal(t, 880, getUserQuotaFromDB(t, cfg.OwnerID))
			var token Token
			require.NoError(t, DB.Unscoped().First(&token, cfg.TokenID).Error)
			require.Equal(t, mode == "deleted-token", token.DeletedAt.Valid)
			require.Equal(t, 880, token.RemainQuota)
		})
	}
}

func TestASRSmallAdvanceIsNotExhaustion(t *testing.T) {
	cfg, in := asrFixture(t, 1320, 1320)
	st := NewASRStore(cfg)
	ctx := t.Context()
	require.NoError(t, st.Begin(ctx))
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	grant, err := asrActivateFixture(ctx, st)
	require.NoError(t, err)
	next, err := st.Grant(ctx, grant.GrantSeq, map[string]int64{"host": 800, "guest": 800})
	require.NoError(t, err)
	assert.Equal(t, grant.Streams, next.Streams)
	assert.Equal(t, grant.ExpiresAt, next.ExpiresAt)
	assert.Equal(t, 220, getUserQuotaFromDB(t, cfg.OwnerID))
	expanded, err := st.Grant(ctx, next.GrantSeq, map[string]int64{"host": 1600, "guest": 1600})
	require.NoError(t, err)
	require.Len(t, expanded.Streams, 2)
	for _, stream := range expanded.Streams {
		assert.EqualValues(t, 81600, stream.ThroughSample)
	}
	assert.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	assert.Zero(t, reloadToken(t, cfg.TokenID).RemainQuota)
	// 第六秒已经预留，其余许可可按 100 ms 继续增加，余额为零也无需再预留。
	sent := map[string]int64{"host": 3200, "guest": 3200}
	covered, err := st.Grant(ctx, expanded.GrantSeq, sent)
	require.NoError(t, err)
	require.Len(t, covered.Streams, 2)
	for _, stream := range covered.Streams {
		assert.EqualValues(t, 83200, stream.ThroughSample)
	}
	assert.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	assert.Zero(t, reloadToken(t, cfg.TokenID).RemainQuota)
	require.NoError(t, st.Close(ctx, sent, "STOPPED"))
	assert.Equal(t, 1100, getUserQuotaFromDB(t, cfg.OwnerID))
	assert.Equal(t, 1100, reloadToken(t, cfg.TokenID).RemainQuota)
}

func TestASRFundingChangesSettleWholeSecondsFromPeriodFirst(t *testing.T) {
	cfg, in := asrFixture(t, 202, 1000)
	cfg.QuotaPerSecond = 101
	cfg.Quote = asrTestQuote(101)
	cfg.UnitSamples = 8000
	now := time.Now().Unix()
	sub := UserSubscription{UserId: cfg.OwnerID, AmountTotal: 202, StartTime: now - 1, EndTime: now + 3600, Status: "active", AllowWalletOverflow: true}
	require.NoError(t, DB.Create(&sub).Error)
	st := NewASRStore(cfg)
	ctx := t.Context()
	require.NoError(t, st.Begin(ctx))
	refs, err := st.Open(ctx, in)
	require.NoError(t, err)
	initial, err := asrActivateFixture(ctx, st)
	require.NoError(t, err)
	require.EqualValues(t, 16000, initial.Streams[0].ThroughSample)
	// 续用时预留第二秒，第一秒由周期整付，第二秒由钱包整付。
	later, err := st.Grant(ctx, initial.GrantSeq, map[string]int64{"host": 6400, "guest": 6400})
	require.NoError(t, err)
	require.EqualValues(t, 32000, later.Streams[1].ThroughSample)
	require.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	require.Equal(t, 596, reloadToken(t, cfg.TokenID).RemainQuota)
	require.NoError(t, st.Checkpoint(ctx, map[string]int64{"host": 16000, "guest": 16000}))
	sent := map[string]int64{"host": 20000, "guest": 20000}
	// 只有主路收到可信累计秒。另一条路按已送 1.25 秒的上界结算。
	meters := asrTestMeters(refs, map[string]int64{"host": 1})
	require.NoError(t, st.CloseMetered(ctx, sent, "STOPPED", meters))
	for _, ref := range refs {
		rec, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, ref.RequestID)
		require.NoError(t, err)
		require.Len(t, rec.Segments, 2)
		require.Len(t, rec.Streams, 1)
		require.True(t, rec.Final)
		assert.Equal(t, "subscription", rec.Segments[0].FundingType)
		assert.EqualValues(t, 101, rec.Segments[0].Reserved)
		assert.EqualValues(t, 101, rec.Segments[0].Charged)
		assert.Equal(t, "wallet", rec.Segments[1].FundingType)
		assert.EqualValues(t, 101, rec.Segments[1].Reserved)
		if ref.Source == "host" {
			assert.False(t, rec.Streams[0].NeedsReview)
			assert.EqualValues(t, 101, rec.Segments[1].Released)
			assert.Zero(t, rec.Segments[1].Charged)
			assert.EqualValues(t, 101, rec.Streams[0].Charged)
		} else {
			assert.True(t, rec.Streams[0].NeedsReview)
			assert.Zero(t, rec.Segments[1].Released)
			assert.EqualValues(t, 101, rec.Segments[1].Charged)
			assert.EqualValues(t, 202, rec.Streams[0].Charged)
		}
	}
	require.NoError(t, DB.First(&sub, sub.Id).Error)
	assert.EqualValues(t, 202, sub.AmountUsed)
	assert.Equal(t, 101, getUserQuotaFromDB(t, cfg.OwnerID))
	assert.Equal(t, 697, reloadToken(t, cfg.TokenID).RemainQuota)
}

func TestASRPrepareReservesWithoutStartingPermit(t *testing.T) {
	cfg, in := asrFixture(t, 220, 220)
	st := NewASRStore(cfg)
	ctx := t.Context()
	require.NoError(t, st.Begin(ctx))
	refs, err := st.Open(ctx, in)
	require.NoError(t, err)
	_, err = st.Grant(ctx, 0, nil)
	require.ErrorIs(t, err, ErrASRRevoked)
	require.NoError(t, st.Prepare(ctx))
	require.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	require.ErrorIs(t, st.Checkpoint(ctx, map[string]int64{"host": 1}), ErrASRRevoked)
	require.NoError(t, st.BindSession(ctx, refs[0].RequestID, "qa-a"))
	_, err = st.Grant(ctx, 0, nil)
	require.ErrorIs(t, err, ErrASRRevoked)
	require.NoError(t, st.BindSession(ctx, refs[1].RequestID, "qa-b"))
	// 模拟准备已经消耗 800ms 的租期。首个发送时段仍应从本次复核时刻计算。
	require.NoError(t, DB.Model(&ASRGroup{}).Where("group_request_id=?", cfg.GroupRequestID).Update("created_at", time.Now().Add(-800*time.Millisecond).UnixMilli()).Error)
	before := time.Now().UTC().Truncate(time.Millisecond)
	g, err := st.Grant(ctx, 0, nil)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, g.ExpiresAt.Sub(before), 500*time.Millisecond)
	assert.EqualValues(t, 16000, g.Streams[0].ThroughSample)
	require.NoError(t, st.Close(ctx, nil, "STOPPED"))
	assert.Equal(t, 220, getUserQuotaFromDB(t, cfg.OwnerID))
}

func asrActivateFixture(ctx context.Context, st *ASRStore) (asrlive.Grant, error) {
	if err := st.Prepare(ctx); err != nil {
		return asrlive.Grant{}, err
	}
	c := st.cfg
	r, err := GetASRReceipt(ctx, c.OwnerID, c.TokenID, c.ProductCode, c.GroupRequestID)
	if err != nil {
		return asrlive.Grant{}, err
	}
	for _, ref := range r.Streams {
		if err := st.BindSession(ctx, ref.RequestID, "fixture-"+ref.RequestID); err != nil {
			return asrlive.Grant{}, err
		}
	}
	return st.Grant(ctx, 0, nil)
}

func asrTestMeters(streams []asrlive.Stream, seconds map[string]int64) map[string]asrlive.Meter {
	meters := make(map[string]asrlive.Meter, len(seconds))
	for _, stream := range streams {
		if n, ok := seconds[stream.Source]; ok {
			meters[stream.Source] = asrlive.Meter{RequestID: stream.RequestID, Seconds: n, Complete: true}
		}
	}
	return meters
}

func TestASRCheckpointRechecksHeldSubscriptionBeforeNextPacket(t *testing.T) {
	cfg, in := asrFixture(t, 2500, 4000)
	ctx := t.Context()
	now := time.Now().Unix()
	sub := UserSubscription{UserId: cfg.OwnerID, AmountTotal: 2200, StartTime: now - 10, EndTime: now + 600, Status: "active", AllowWalletOverflow: true}
	require.NoError(t, DB.Create(&sub).Error)
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	_, err = asrActivateFixture(ctx, st)
	require.NoError(t, err)
	require.NoError(t, DB.Model(&sub).Update("status", "cancelled").Error)
	// 截止撤销确认前已写出的 100 ms 仍需入账。不能补扣永久钱包。
	require.ErrorIs(t, st.Checkpoint(ctx, map[string]int64{"host": 1600, "guest": 1600}), ErrASRRevoked)
	r, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.Len(t, r.Streams, 2)
	for _, stream := range r.Streams {
		assert.EqualValues(t, 1600, stream.ConfirmedSamples)
		assert.EqualValues(t, 550, stream.Pending)
		assert.Zero(t, stream.Charged+stream.Released)
	}
	require.NoError(t, st.Close(ctx, nil, "ACCESS_REVOKED"))
	require.Equal(t, 2500, getUserQuotaFromDB(t, cfg.OwnerID))
	require.NoError(t, DB.First(&sub, sub.Id).Error)
	assert.EqualValues(t, 220, sub.AmountUsed)
}

func TestASRQuoteIsExplicitAndSelfConsistent(t *testing.T) {
	cfg, _ := asrFixture(t, 1000, 1000)
	require.True(t, cfg.Valid())
	cfg.Quote.ProviderMicrosPerSecond = 123
	require.False(t, cfg.Valid(), "价格和每秒额度不一致，不能开流")
	cfg.Quote = ASRQuote{}
	require.False(t, cfg.Valid(), "未核准计价口径时不能开流")
	cfg.Quote = asrTestQuote(110)
	cfg.Quote.Minimum = "per-connection"
	require.False(t, cfg.Valid(), "未审核按连接收费，不得静默切换")
}

func asrTestQuote(rate int64) ASRQuote {
	return ASRQuote{Region: "fixture", ProviderMicrosPerSecond: rate, MultiplierPPM: 1000000, QuotaNumerator: 1000000, QuotaDenominator: 1, Minimum: "none", Rounding: "cumulative-half-up", Unit: "audio-second"}
}

func TestASRIdentifiersStayDistinctOnCaseInsensitiveDatabase(t *testing.T) {
	db := openASRProjectionTestDB(t, &ASRGroup{})
	var in asrlive.Open
	// 在隔离 SQLite 夹具中复现 MySQL 引擎的大小写不敏感比较，保留真实索引定义。
	var ddl string
	require.NoError(t, db.Raw("SELECT sql FROM sqlite_master WHERE type='table' AND name='realtime_asr_groups'").Row().Scan(&ddl))
	ddl = strings.ReplaceAll(ddl, "text", "text COLLATE NOCASE")
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Migrator().DropTable(&ASRGroup{}))
		require.NoError(t, tx.Exec(ddl).Error)
		for _, idx := range []string{"uq_asr_op", "uq_asr_epoch"} {
			require.NoError(t, tx.Migrator().CreateIndex(&ASRGroup{}, idx))
		}
		for i := range 2 {
			in.OperationID = []string{"Call", "call"}[i]
			in.RunID = []string{"Room", "room"}[i]
			g := ASRGroup{OwnerID: 7, GroupRequestID: common.NewRequestId(), RunID: in.RunID, Epoch: 1, OperationID: in.OperationID, ProductCode: "lcqa"}
			if err := tx.Create(&g).Error; err != nil {
				return err
			}
		}
		return nil
	}))
}

func TestASRQuotaSaturationFailsBeforeDebiting(t *testing.T) {
	var clamp *common.QuotaClamp
	_, err := asrIntervalCost(0, 1<<61, 110)
	require.ErrorAs(t, err, &clamp)
	require.Equal(t, common.QuotaClampOverflow, clamp.Kind)
	cfg, in := asrFixture(t, 9_000_000_000, 9_000_000_000)
	in.Sources = []string{"host"}
	in.SingleReason = "deviceFault"
	cfg.AllowSingle = true
	cfg.QuotaPerSecond = common.MaxQuota/5 - 1
	cfg.Quote = asrTestQuote(cfg.QuotaPerSecond)
	st := NewASRStore(cfg)
	ctx := t.Context()
	require.NoError(t, st.Begin(ctx))
	_, err = st.Open(ctx, in)
	require.NoError(t, err)
	g, err := asrActivateFixture(ctx, st)
	require.NoError(t, err)
	held := getUserQuotaFromDB(t, cfg.OwnerID)
	sent := map[string]int64{"host": 16000}
	_, err = st.Grant(ctx, g.GrantSeq, sent)
	require.ErrorAs(t, err, &clamp)
	require.Equal(t, common.QuotaClampOverflow, clamp.Kind)
	require.ErrorIs(t, err, ErrASRUnavailable)
	require.NotErrorIs(t, err, ErrASRCredits)
	require.Equal(t, held, getUserQuotaFromDB(t, cfg.OwnerID))
	require.NoError(t, st.Close(ctx, sent, "STOPPED"))
	require.EqualValues(t, 9_000_000_000-cfg.QuotaPerSecond, getUserQuotaFromDB(t, cfg.OwnerID))
	oldLogDB, enabled, export := LOG_DB, common.LogConsumeEnabled, common.DataExportEnabled
	t.Cleanup(func() {
		LOG_DB, common.LogConsumeEnabled, common.DataExportEnabled = oldLogDB, enabled, export
	})
	LOG_DB, common.LogConsumeEnabled, common.DataExportEnabled = DB, true, false
	require.NoError(t, DB.AutoMigrate(&Log{}))
	require.NoError(t, ProjectASRLogs(ctx, 2))
	var row Log
	var stream ASRStream
	require.NoError(t, DB.First(&stream).Error)
	require.NoError(t, DB.Where("request_id=?", stream.RequestID).Take(&row).Error)
	require.EqualValues(t, cfg.QuotaPerSecond, row.Quota)
	var meta struct {
		Admin struct {
			Clamp *common.QuotaClamp `json:"quota_saturation"`
		} `json:"admin_info"`
	}
	require.NoError(t, common.UnmarshalJsonStr(row.Other, &meta))
	require.Equal(t, clamp, meta.Admin.Clamp)
	formatUserLogs([]*Log{&row}, 0)
	assert.NotContains(t, row.Other, "quota_saturation")
}

func TestASRFirstGrantStartsUsageHour(t *testing.T) {
	cfg, in := asrFixture(t, 2000, 2000)
	st := NewASRStore(cfg)
	ctx := t.Context()
	require.NoError(t, st.Begin(ctx))
	refs, err := st.Open(ctx, in)
	require.NoError(t, err)
	require.NoError(t, st.Prepare(ctx))
	for _, r := range refs {
		require.NoError(t, st.BindSession(ctx, r.RequestID, "fixture-"+r.RequestID))
	}
	// 模拟准备跨过整点，首份发送许可才是用量的起点。
	require.NoError(t, DB.Model(&ASRSegment{}).Where("state=?", "open").Update("hour_start", gorm.Expr("hour_start - ?", asrHour)).Error)
	_, err = st.Grant(ctx, 0, nil)
	require.NoError(t, err)
	var group ASRGroup
	require.NoError(t, DB.Where("group_request_id=?", cfg.GroupRequestID).Take(&group).Error)
	require.NoError(t, st.Close(ctx, map[string]int64{"host": 1600, "guest": 1600}, "STOPPED"))
	var parts []ASRSegment
	require.NoError(t, DB.Where("charged>0").Find(&parts).Error)
	require.Len(t, parts, 2)
	for _, part := range parts {
		assert.Equal(t, group.UpdatedAt/asrHour*asrHour, part.HourStart)
	}
}

func TestASRPrepareCommitUnknownDoesNotDoubleRefundCache(t *testing.T) {
	cfg, in := asrFixture(t, 220, 220)
	resetBatchUpdateTestState(t)
	common.BatchUpdateEnabled = true
	useUserCacheMiniRedis(t)
	ctx := t.Context()
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(ctx))
	_, err := st.Open(ctx, in)
	require.NoError(t, err)
	var owner User
	require.NoError(t, DB.First(&owner, cfg.OwnerID).Error)
	require.NoError(t, populateUserCache(owner))
	tk := getTokenFromDB(t, cfg.TokenID)
	_, err = cacheInitToken(tk)
	require.NoError(t, err)
	db := DB
	pool, err := db.DB()
	require.NoError(t, err)
	plain := db.WithContext(ctx)
	plain.Statement.ConnPool = pool
	DB, _ = loseASRTestCommitReply(t, plain)
	err = st.Prepare(ctx)
	DB = db
	require.ErrorIs(t, err, ErrSettlementCommitUnknown)
	require.Zero(t, getUserQuotaFromDB(t, cfg.OwnerID))
	require.NoError(t, st.Close(ctx, nil, "STOPPED"))
	require.Equal(t, 220, getUserQuotaFromDB(t, cfg.OwnerID))
	require.Equal(t, 220, getTokenFromDB(t, cfg.TokenID).RemainQuota)
	u, err := GetUserCache(cfg.OwnerID)
	require.NoError(t, err)
	assert.Equal(t, 220, u.Quota)
	token, err := GetTokenByKey(tk.Key, false)
	require.NoError(t, err)
	assert.Equal(t, 220, token.RemainQuota)
}

func TestASRInvalidationLeavesNewCountersAlone(t *testing.T) {
	resetBatchUpdateTestState(t)
	useUserCacheMiniRedis(t)
	ctx := t.Context()
	old := "old"
	a := asrAccount{
		user: User{Id: 42}, token: Token{Id: 11, Key: "test-token"},
		userGen: &old, tokenGen: old, walletDelta: 22, tokenDelta: 22,
	}
	wallet, token := getUserCacheKey(a.user.Id), getTokenCacheKey(a.token.Key)
	for _, key := range []string{wallet, token} {
		require.NoError(t, common.RDB.HSet(ctx, key, "QuotaGeneration", "fresh").Err())
	}
	a.invalidateCache()
	for _, key := range []string{wallet, token} {
		assert.Equal(t, "fresh", common.RDB.HGet(ctx, key, "QuotaGeneration").Val())
	}
	require.NoError(t, common.RDB.HSet(ctx, wallet, "QuotaGeneration", old, "BatchQuota", "1").Err())
	a.invalidateCache()
	assert.Equal(t, old, common.RDB.HGet(ctx, wallet, "QuotaGeneration").Val())
}

// 在普通请求确认归属、尚未取得 SQLite 唯一连接时，让转写抢先提交。
// GORM 的更新回调触发时，直接预扣的外层事务已经持有该连接。
type asrReservationPool struct {
	*sql.DB
	beforeBegin func() error
}

func (p *asrReservationPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	if before := p.beforeBegin; before != nil {
		p.beforeBegin = nil
		if err := before(); err != nil {
			return nil, err
		}
	}
	return p.DB.BeginTx(ctx, opts)
}

func TestASRAndOrdinaryReservationCannotSpendSameTokenQuota(t *testing.T) {
	for _, backend := range []string{"sqlite", "redis"} {
		t.Run(backend, func(t *testing.T) {
			cfg, in := asrFixture(t, 1100, 220)
			resetBatchUpdateTestState(t)
			common.BatchUpdateEnabled = true
			if backend == "redis" {
				useUserCacheMiniRedis(t)
			}
			st := NewASRStore(cfg)
			ctx := t.Context()
			require.NoError(t, st.Begin(ctx))
			_, err := st.Open(ctx, in)
			require.NoError(t, err)
			tk := getTokenFromDB(t, cfg.TokenID)
			if backend == "redis" {
				_, err = cacheInitToken(tk)
				require.NoError(t, err)
			}
			db := DB
			conn, err := db.DB()
			require.NoError(t, err)
			pool := &asrReservationPool{DB: conn, beforeBegin: func() error { return st.Prepare(ctx) }}
			DB = db.WithContext(ctx)
			DB.Statement.ConnPool = pool
			defer func() { DB = db }()
			reserved, err := TryReserveTokenQuota(tk.Id, tk.Key, 220, false)
			require.NoError(t, err)
			require.Nil(t, pool.beforeBegin, "普通预扣应进入主库事务并让转写先行")
			require.False(t, reserved)
			check := func(balance int) {
				t.Helper()
				token := getTokenFromDB(t, cfg.TokenID)
				assert.Equal(t, balance, token.RemainQuota)
				assert.Equal(t, 220-balance, token.UsedQuota)
				if backend == "redis" {
					cached, err := cacheGetTokenByKey(tk.Key)
					require.NoError(t, err)
					assert.Equal(t, balance, cached.RemainQuota)
					assert.Equal(t, 220-balance, cached.UsedQuota)
				}
			}
			check(0)
			require.NoError(t, st.Close(ctx, nil, "STOPPED"))
			check(220)
		})
	}
}

func TestASRPrepareDoesNotExtendExpiredSubscription(t *testing.T) {
	cfg, in := asrFixture(t, 2000, 2500)
	now := time.Now().Unix()
	sub := UserSubscription{UserId: cfg.OwnerID, AmountTotal: 220, StartTime: now - 10, EndTime: now + 1800, Status: "active", AllowWalletOverflow: true}
	require.NoError(t, DB.Create(&sub).Error)
	st := NewASRStore(cfg)
	ctx := t.Context()
	require.NoError(t, st.Begin(ctx))
	streams, err := st.Open(ctx, in)
	require.NoError(t, err)
	require.NoError(t, st.Prepare(ctx))
	require.EqualValues(t, 220, getSubscriptionResetSub(t, sub.Id).AmountUsed)
	require.Equal(t, 2000, getUserQuotaFromDB(t, cfg.OwnerID))
	for _, r := range streams {
		require.NoError(t, st.BindSession(ctx, r.RequestID, "fixture-"+r.RequestID))
	}
	require.NoError(t, DB.Model(&sub).Update("end_time", now-1).Error)
	_, err = st.Grant(ctx, 0, nil)
	require.ErrorIs(t, err, ErrASRRevoked)
	require.NoError(t, st.Close(ctx, nil, "ACCESS_REVOKED"))
	require.NoError(t, DB.First(&sub, sub.Id).Error)
	assert.Zero(t, sub.AmountUsed)
	assert.Equal(t, 2000, getUserQuotaFromDB(t, cfg.OwnerID))
	assert.Equal(t, 2500, reloadToken(t, cfg.TokenID).RemainQuota)
}

func TestASRAdminResetProtectsOnlyOutstandingHolds(t *testing.T) {
	cfg, in := asrFixture(t, 0, 1100)
	require.NoError(t, DB.AutoMigrate(&SubscriptionPreConsumeRecord{}))
	now := GetDBTimestamp()
	plan := SubscriptionPlan{Id: 9321, Title: "fixture", DurationUnit: SubscriptionDurationMonth, DurationValue: 1, TotalAmount: 220, QuotaResetPeriod: SubscriptionResetNever}
	seedSubscriptionResetPlan(t, &plan)
	sub := UserSubscription{UserId: cfg.OwnerID, PlanId: plan.Id, AmountTotal: 220, StartTime: now - 60, EndTime: now + 3600, Status: "active"}
	other := sub
	other.UserId, other.AmountUsed = cfg.OwnerID+1000, 45
	seedSubscriptionResetSub(t, &other)
	seedSubscriptionResetSub(t, &sub)
	st := NewASRStore(cfg)
	ctx := t.Context()
	require.NoError(t, st.Begin(ctx))
	streams, err := st.Open(ctx, in)
	require.NoError(t, err)
	require.NoError(t, st.Prepare(ctx))
	require.EqualValues(t, 220, getSubscriptionResetSub(t, sub.Id).AmountUsed)
	for _, advance := range []bool{false, true} {
		got, err := AdminResetUserSubscriptionsByPlan(cfg.OwnerID, plan.Id, advance)
		require.Nil(t, got)
		require.ErrorContains(t, err, "End the live transcription")
		all, err := AdminResetPlanSubscriptions(plan.Id, advance)
		require.Nil(t, all)
		require.ErrorContains(t, err, "End the live transcription")
		require.EqualValues(t, 220, getSubscriptionResetSub(t, sub.Id).AmountUsed)
		assert.EqualValues(t, 45, getSubscriptionResetSub(t, other.Id).AmountUsed)
	}
	// 同一套餐下其他人的独立重置不应受影响。
	_, err = AdminResetUserSubscriptionsByPlan(other.UserId, plan.Id, false)
	require.NoError(t, err)
	require.Zero(t, getSubscriptionResetSub(t, other.Id).AmountUsed)

	for _, stream := range streams {
		require.NoError(t, st.BindSession(ctx, stream.RequestID, "fixture-"+stream.RequestID))
	}
	_, err = st.Grant(ctx, 0, nil)
	require.NoError(t, err)
	require.NoError(t, st.Seal(ctx, nil, "STOPPED"))
	_, err = AdminResetUserSubscriptionsByPlan(cfg.OwnerID, plan.Id, false)
	require.ErrorContains(t, err, "End the live transcription")
	require.EqualValues(t, 220, getSubscriptionResetSub(t, sub.Id).AmountUsed)

	require.NoError(t, st.Close(ctx, nil, "STOPPED"))
	_, err = AdminResetUserSubscriptionsByPlan(cfg.OwnerID, plan.Id, false)
	require.NoError(t, err)
	_, err = PreConsumeUserSubscription(common.NewRequestId(), cfg.OwnerID, "example", 0, 220)
	require.NoError(t, err)
	require.NoError(t, st.Close(ctx, nil, "STOPPED"))
	require.EqualValues(t, 220, getSubscriptionResetSub(t, sub.Id).AmountUsed)
}
