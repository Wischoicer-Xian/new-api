package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupASRRecoveryTest(t *testing.T) *gorm.DB {
	t.Helper()
	db := openASRProjectionTestDB(t, &ASRGroup{}, &ASRStream{}, &ASRSegment{}, &User{}, &Token{}, &Channel{}, &WischoicerIdentity{}, &WischoicerRechargeCredit{})
	original, originalLog := DB, LOG_DB
	mainType, logType := common.MainDatabaseType(), common.LogDatabaseType()
	batch, cache := common.BatchUpdateEnabled, common.RedisEnabled
	t.Cleanup(func() {
		DB, LOG_DB = original, originalLog
		common.SetDatabaseTypes(mainType, logType)
		common.BatchUpdateEnabled, common.RedisEnabled = batch, cache
	})
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.BatchUpdateEnabled, common.RedisEnabled = false, false
	return db
}

func seedASRRecoveryGroup(t *testing.T, db *gorm.DB, owner, token int, state string) ASRGroup {
	t.Helper()
	id := common.NewRequestId()
	g := ASRGroup{
		OwnerID: owner, TokenID: token, GroupRequestID: id, ProductCode: "lcqa",
		OperationID: id, RunID: id, Epoch: 1, State: state, Fence: "asr-test-fence",
		LeaseUntil: 1, Revision: 1,
	}
	require.NoError(t, db.Create(&g).Error)
	return g
}

func TestReapASRExpiredPreparingReleasesJointReservation(t *testing.T) {
	db := setupASRRecoveryTest(t)
	common.BatchUpdateEnabled = true
	owner := User{Username: "asr-test-owner", Quota: 780}
	require.NoError(t, db.Create(&owner).Error)
	token := Token{UserId: owner.Id, Key: "asr-test-token", ExpiredTime: -1, RemainQuota: 580, UsedQuota: 220, Status: common.TokenStatusDisabled}
	require.NoError(t, db.Create(&token).Error)
	require.NoError(t, db.Create(&WischoicerIdentity{
		CloudID: "p:lcqa:0123456789abcdef", UserID: owner.Id, TokenID: token.Id,
		QuotaWriteMode: QuotaWriteDirect, RevokedAt: 1,
	}).Error)
	g := seedASRRecoveryGroup(t, db, owner.Id, token.Id, "preparing")
	for _, source := range []string{"host", "guest"} {
		line := ASRStream{
			GroupID: g.ID, RequestID: "asr-" + common.NewRequestId(), Source: source,
			AuthorizedEnd: 16_000, UnitSamples: 1_600, QuotaPerSecond: 110, Reserved: 110, State: "preparing",
		}
		require.NoError(t, db.Create(&line).Error)
		part := ASRSegment{StreamID: line.ID, SegmentSeq: 1, FundingType: "wallet", AuthorizedEnd: 16_000, Reserved: 110, State: "open"}
		require.NoError(t, db.Create(&part).Error)
	}

	// 串产品的原单进入退避，不能动原账户的任何余额。
	require.NoError(t, db.Model(&g).Update("product_code", "other").Error)
	require.ErrorIs(t, ReapASR(t.Context(), 1), ErrASRRevoked)
	require.NoError(t, db.First(&owner, owner.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, 780, owner.Quota)
	assert.Equal(t, 580, token.RemainQuota)
	require.NoError(t, db.First(&g, g.ID).Error)
	assert.Equal(t, "preparing", g.State)
	require.NoError(t, db.Model(&g).Updates(map[string]any{"product_code": "lcqa", "recovery_after": 1}).Error)

	// 后台没有 HTTP 鉴权的缓存检查。缓存未就绪时不能崩溃或只提交一半退款。
	original := common.RDB
	t.Cleanup(func() { common.RDB = original })
	common.RedisEnabled, common.RDB = true, nil
	require.ErrorIs(t, ReapASR(t.Context(), 1), ErrASRUnavailable)
	common.RedisEnabled, common.RDB = false, original
	require.NoError(t, db.First(&owner, owner.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, 780, owner.Quota)
	assert.Equal(t, 580, token.RemainQuota)
	require.NoError(t, db.Model(&g).Update("recovery_after", 1).Error)

	require.NoError(t, ReapASR(t.Context(), 1))
	receipt, err := GetASRReceipt(t.Context(), owner.Id, token.Id, g.ProductCode, g.GroupRequestID)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	require.Len(t, receipt.Streams, 2)
	for _, line := range receipt.Streams {
		assert.EqualValues(t, 110, line.Released)
		assert.Zero(t, line.Charged)
		assert.Zero(t, line.ConfirmedSamples)
		assert.Zero(t, line.Pending)
		assert.False(t, line.NeedsReview)
	}

	require.NoError(t, ReapASR(t.Context(), 1))
	replay, err := GetASRReceipt(t.Context(), owner.Id, token.Id, g.ProductCode, g.GroupRequestID)
	require.NoError(t, err)
	assert.Equal(t, receipt, replay)
	require.NoError(t, db.First(&owner, owner.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	assert.Equal(t, 1_000, owner.Quota)
	assert.Zero(t, owner.UsedQuota)
	assert.Zero(t, owner.RequestCount)
	assert.Equal(t, 800, token.RemainQuota)
	assert.Zero(t, token.UsedQuota)
	assert.Equal(t, common.TokenStatusDisabled, token.Status)
}

func TestReapASRBacksOffFailedGroupAndContinues(t *testing.T) {
	db := setupASRRecoveryTest(t)
	owner := User{Username: "asr-test-owner"}
	require.NoError(t, db.Create(&owner).Error)
	other := User{Username: "asr-other-test-owner", AffCode: "asr-other"}
	require.NoError(t, db.Create(&other).Error)
	const missingToken = 42
	bad := seedASRRecoveryGroup(t, db, other.Id, missingToken, "pending")
	// 旧行升级时新增的恢复字段可以为空，仍须认领。
	require.NoError(t, db.Model(&bad).UpdateColumns(map[string]any{"recovery_after": nil, "recovery_attempts": nil}).Error)
	token := Token{UserId: owner.Id, Key: "asr-ok-test-token", ExpiredTime: -1}
	require.NoError(t, db.Create(&token).Error)
	require.NoError(t, db.Create(&[]WischoicerIdentity{
		{CloudID: "p:lcqa:0123456789abcdef", UserID: owner.Id, TokenID: token.Id, QuotaWriteMode: QuotaWriteDirect},
		{CloudID: "p:lcqa:fedcba9876543210", UserID: other.Id, TokenID: missingToken, QuotaWriteMode: QuotaWriteDirect},
	}).Error)
	good := seedASRRecoveryGroup(t, db, owner.Id, token.Id, "pending")

	// 一条坏记录填满限批时，下轮仍须推进后面的可结原单。
	require.ErrorIs(t, ReapASR(t.Context(), 1), gorm.ErrRecordNotFound)
	require.NoError(t, ReapASR(t.Context(), 1))
	receipt, err := GetASRReceipt(t.Context(), owner.Id, token.Id, good.ProductCode, good.GroupRequestID)
	require.NoError(t, err)
	assert.True(t, receipt.Final)

	// 修复确定故障，等价地推进退避时刻，不依赖测试机器的等待速度。
	require.NoError(t, db.Create(&Token{Id: missingToken, UserId: other.Id, Key: "asr-repaired-test-token", ExpiredTime: -1}).Error)
	require.NoError(t, db.Model(&bad).Update("recovery_after", 1).Error)
	require.NoError(t, ReapASR(t.Context(), 1))
	receipt, err = GetASRReceipt(t.Context(), other.Id, missingToken, bad.ProductCode, bad.GroupRequestID)
	require.NoError(t, err)
	assert.True(t, receipt.Final)
}

func TestReapASRLostSettlementReplyDoesNotRepeatMoneyMovements(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		seal                          bool
		tokenQuota, pending, released int
	}{
		{"active", false, 800, 110, 330},
		{"sealed", true, 800, 0, 440},
		// 许可只到第一秒末，未确认尾段已经被确认样本的整秒上界覆盖。
		{"active-within-paid-second", false, 110, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, in := asrFixture(t, 1000, tc.tokenQuota)
			cfg.AllowSingle = true
			in.Sources, in.SingleReason = []string{"host"}, "deviceFault"
			ctx := t.Context()
			st := NewASRStore(cfg)
			require.NoError(t, st.Begin(ctx))
			streams, err := st.Open(ctx, in)
			require.NoError(t, err)
			require.Len(t, streams, 1)
			_, err = asrActivateFixture(ctx, st)
			require.NoError(t, err)
			sent := map[string]int64{"host": 1600}
			require.NoError(t, st.Checkpoint(ctx, sent))
			if tc.seal {
				require.NoError(t, st.Seal(ctx, sent, "STOPPED"))
			}
			db := DB
			require.NoError(t, db.Model(&ASRGroup{}).Where("group_request_id=?", cfg.GroupRequestID).Update("lease_until", 1).Error)

			wrapped, _ := loseASRTestCommitReply(t, db)
			DB = wrapped
			err = ReapASR(ctx, 1)
			DB = db
			require.ErrorIs(t, err, ErrSettlementCommitUnknown)
			requestID := streams[0].RequestID
			receipt, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, requestID)
			require.NoError(t, err)
			require.Equal(t, tc.pending == 0, receipt.Final)
			require.Len(t, receipt.Streams, 1)
			assert.EqualValues(t, 1_600, receipt.Streams[0].ConfirmedSamples)
			assert.EqualValues(t, 110, receipt.Streams[0].Charged)
			assert.EqualValues(t, tc.released, receipt.Streams[0].Released)
			assert.EqualValues(t, tc.pending, receipt.Streams[0].Pending)
			assert.True(t, receipt.Streams[0].NeedsReview)

			require.NoError(t, ReapASR(ctx, 1))
			require.NoError(t, st.Close(ctx, nil, "STOPPED"))
			replay, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, requestID)
			require.NoError(t, err)
			assert.Equal(t, receipt, replay)
			var owner User
			var token Token
			var channel Channel
			require.NoError(t, db.First(&owner, cfg.OwnerID).Error)
			require.NoError(t, db.First(&token, cfg.TokenID).Error)
			require.NoError(t, db.First(&channel, cfg.ChannelID).Error)
			assert.Equal(t, 890-tc.pending, owner.Quota)
			assert.Equal(t, tc.tokenQuota-110-tc.pending, token.RemainQuota)
			assert.Equal(t, 110+tc.pending, token.UsedQuota)
			if tc.pending == 0 {
				assert.Equal(t, 110, owner.UsedQuota)
				assert.Equal(t, 1, owner.RequestCount)
				assert.EqualValues(t, 110, channel.UsedQuota)
			} else {
				assert.Equal(t, "review_hold", receipt.State)
				assert.Zero(t, owner.UsedQuota)
				assert.Zero(t, owner.RequestCount)
				assert.Zero(t, channel.UsedQuota)
			}
		})
	}
}
