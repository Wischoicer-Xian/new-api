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
	db := openASRProjectionTestDB(t, &ASRGroup{}, &ASRStream{}, &ASRSegment{}, &User{}, &Token{}, &Channel{}, &WischoicerRechargeCredit{})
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
	owner := User{Username: "asr-test-owner", Quota: 978}
	require.NoError(t, db.Create(&owner).Error)
	token := Token{UserId: owner.Id, Key: "asr-test-token", ExpiredTime: -1, RemainQuota: 778, UsedQuota: 22}
	require.NoError(t, db.Create(&token).Error)
	g := seedASRRecoveryGroup(t, db, owner.Id, token.Id, "preparing")
	for _, source := range []string{"host", "guest"} {
		line := ASRStream{
			GroupID: g.ID, RequestID: "asr-" + common.NewRequestId(), Source: source,
			AuthorizedEnd: 1_600, UnitSamples: 1_600, QuotaPerSecond: 110, Reserved: 11, State: "open",
		}
		require.NoError(t, db.Create(&line).Error)
		part := ASRSegment{StreamID: line.ID, SegmentSeq: 1, FundingType: "wallet", AuthorizedEnd: 1_600, Reserved: 11, State: "open"}
		require.NoError(t, db.Create(&part).Error)
	}

	require.NoError(t, ReapASR(t.Context(), 1))
	receipt, err := GetASRReceipt(t.Context(), owner.Id, token.Id, g.ProductCode, g.GroupRequestID)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	require.Len(t, receipt.Streams, 2)
	for _, line := range receipt.Streams {
		assert.EqualValues(t, 11, line.Released)
		assert.Zero(t, line.Charged)
		assert.Zero(t, line.ConfirmedSamples)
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
}

func TestReapASRBacksOffFailedGroupAndContinues(t *testing.T) {
	db := setupASRRecoveryTest(t)
	owner := User{Username: "asr-test-owner"}
	require.NoError(t, db.Create(&owner).Error)
	const missingToken = 42
	bad := seedASRRecoveryGroup(t, db, owner.Id, missingToken, "pending")
	// 旧行升级时新增的恢复字段可以为空，仍须认领。
	require.NoError(t, db.Model(&bad).UpdateColumns(map[string]any{"recovery_after": nil, "recovery_attempts": nil}).Error)
	token := Token{UserId: owner.Id, Key: "asr-ok-test-token", ExpiredTime: -1}
	require.NoError(t, db.Create(&token).Error)
	good := seedASRRecoveryGroup(t, db, owner.Id, token.Id, "pending")

	// 一条坏记录填满限批时，下轮仍须推进后面的可结原单。
	require.ErrorIs(t, ReapASR(t.Context(), 1), gorm.ErrRecordNotFound)
	require.NoError(t, ReapASR(t.Context(), 1))
	receipt, err := GetASRReceipt(t.Context(), owner.Id, token.Id, good.ProductCode, good.GroupRequestID)
	require.NoError(t, err)
	assert.True(t, receipt.Final)

	// 修复确定故障，等价地推进退避时刻，不依赖测试机器的等待速度。
	require.NoError(t, db.Create(&Token{Id: missingToken, UserId: owner.Id, Key: "asr-repaired-test-token", ExpiredTime: -1}).Error)
	require.NoError(t, db.Model(&bad).Update("recovery_after", 1).Error)
	require.NoError(t, ReapASR(t.Context(), 1))
	receipt, err = GetASRReceipt(t.Context(), owner.Id, missingToken, bad.ProductCode, bad.GroupRequestID)
	require.NoError(t, err)
	assert.True(t, receipt.Final)
}

func TestReapASRLostSettlementReplyDoesNotRepeatMoneyMovements(t *testing.T) {
	db := setupASRRecoveryTest(t)
	owner := User{Username: "asr-test-owner", Quota: 967}
	require.NoError(t, db.Create(&owner).Error)
	token := Token{UserId: owner.Id, Key: "asr-test-token", ExpiredTime: -1, RemainQuota: 767, UsedQuota: 33}
	require.NoError(t, db.Create(&token).Error)
	channel := Channel{Name: "asr-test-channel"}
	require.NoError(t, db.Create(&channel).Error)
	g := seedASRRecoveryGroup(t, db, owner.Id, token.Id, "active")
	stream := ASRStream{
		GroupID: g.ID, RequestID: "asr-" + common.NewRequestId(), Source: "host", ChannelID: channel.Id,
		AuthorizedEnd: 4_800, DurableEnd: 1_600, UnitSamples: 1_600, QuotaPerSecond: 110,
		Reserved: 33, Charged: 11, State: "active",
	}
	require.NoError(t, db.Create(&stream).Error)
	require.NoError(t, db.Create(&ASRSegment{
		StreamID: stream.ID, SegmentSeq: 1, FundingType: "wallet",
		AuthorizedEnd: 4_800, ConfirmedEnd: 1_600, Reserved: 33, Charged: 11, State: "open",
	}).Error)

	wrapped, _ := loseASRTestCommitReply(t, db)
	DB = wrapped
	err := ReapASR(t.Context(), 1)
	DB = db
	require.ErrorIs(t, err, ErrSettlementCommitUnknown)
	receipt, err := GetASRReceipt(t.Context(), owner.Id, token.Id, g.ProductCode, stream.RequestID)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	require.Len(t, receipt.Streams, 1)
	assert.EqualValues(t, 1_600, receipt.Streams[0].ConfirmedSamples)
	assert.EqualValues(t, 11, receipt.Streams[0].Charged)
	assert.EqualValues(t, 22, receipt.Streams[0].Released)

	require.NoError(t, ReapASR(t.Context(), 1))
	replay, err := GetASRReceipt(t.Context(), owner.Id, token.Id, g.ProductCode, stream.RequestID)
	require.NoError(t, err)
	assert.Equal(t, receipt, replay)
	require.NoError(t, db.First(&owner, owner.Id).Error)
	require.NoError(t, db.First(&token, token.Id).Error)
	require.NoError(t, db.First(&channel, channel.Id).Error)
	assert.Equal(t, 989, owner.Quota)
	assert.Equal(t, 11, owner.UsedQuota)
	assert.Equal(t, 1, owner.RequestCount)
	assert.Equal(t, 789, token.RemainQuota)
	assert.Equal(t, 11, token.UsedQuota)
	assert.EqualValues(t, 11, channel.UsedQuota)
}
