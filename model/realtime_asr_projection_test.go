package model

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const asrProjectionTestCloseAt int64 = 1_800_003_601_123

func openASRProjectionTestDB(t *testing.T, models ...any) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	require.NoError(t, db.AutoMigrate(models...))
	return db
}

func setupASRProjectionTest(t *testing.T) (*gorm.DB, ASRGroup) {
	t.Helper()
	db := openASRProjectionTestDB(t, &ASRGroup{}, &ASRStream{}, &ASRSegment{}, &User{}, &Token{}, &Log{}, &QuotaData{})
	oldDB, oldLogDB := DB, LOG_DB
	oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	oldConsume, oldExport, oldNode := common.LogConsumeEnabled, common.DataExportEnabled, common.NodeName
	t.Cleanup(func() {
		DB, LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMainType, oldLogType)
		common.LogConsumeEnabled, common.DataExportEnabled, common.NodeName = oldConsume, oldExport, oldNode
	})
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.LogConsumeEnabled, common.DataExportEnabled, common.NodeName = true, true, "asr-test-node"

	owner := User{Username: "asr-test-owner", Quota: 1_000, UsedQuota: 330, RequestCount: 2}
	require.NoError(t, db.Select("Username", "Password", "Quota", "UsedQuota", "RequestCount").Create(&owner).Error)
	token := Token{UserId: owner.Id, Name: "asr-test-token", Hidden: true, RemainQuota: 500, UsedQuota: 330}
	require.NoError(t, db.Select("UserId", "Name", "Hidden", "RemainQuota", "UsedQuota").Create(&token).Error)
	// 被轮换的令牌仍应保护模型名。
	require.NoError(t, db.Delete(&token).Error)
	group := ASRGroup{
		GroupRequestID: common.NewRequestId(), OwnerID: owner.Id, TokenID: token.Id,
		ProductCode: "lcqa", State: "closed", ClosedAt: asrProjectionTestCloseAt,
	}
	require.NoError(t, db.Create(&group).Error)
	return db, group
}

func seedASRProjectionStream(t *testing.T, db *gorm.DB, group ASRGroup, source string, samples, charge int64) ASRStream {
	t.Helper()
	stream := ASRStream{
		GroupID: group.ID, RequestID: "asr-" + common.NewRequestId(), Source: source,
		Model: "qwen3-asr-flash-realtime", UpstreamModel: "asr-test-mapped-model", GroupName: "asr", ChannelID: 5,
		UpstreamID: "asr-test-upstream-" + source, State: "closed", ProjectionState: "pending",
		CreatedAt: asrProjectionTestCloseAt - 1_000, ClosedAt: asrProjectionTestCloseAt,
		QuotaPerSecond: asrTestQuotaPerSecond, UnitSamples: 1_600, PriceVersion: "qa",
		BillingBasis: "provider_duration", BilledSeconds: charge / asrTestQuotaPerSecond,
		DurableEnd: samples, AuthorizedEnd: 48_000, Reserved: 330, Charged: charge, Released: 330 - charge,
	}
	if samples == 0 {
		stream.BillingBasis = "zero_frames"
	}
	stream.ProjectionKey = stream.RequestID + "#request"
	require.NoError(t, db.Create(&stream).Error)
	if samples > 0 {
		require.NoError(t, db.Create(&ASRSegment{
			StreamID: stream.ID, SegmentSeq: 1, State: "closed", HourStart: stream.ClosedAt / asrHour * asrHour,
			AuthorizedEnd: stream.AuthorizedEnd, ConfirmedEnd: samples,
			Reserved: stream.Reserved, Charged: charge, Released: stream.Released,
		}).Error)
	}
	return stream
}

func TestProjectASRLogsTerminalStreamsOnce(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	var version string
	require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
	t.Log("SQLite", version)
	host := seedASRProjectionStream(t, db, group, "host", 17_600, 220)
	guest := seedASRProjectionStream(t, db, group, "guest", 1_600, 110)
	guest.BillingBasis, guest.NeedsReview = "sent_upper_bound", true
	require.NoError(t, db.Model(&guest).Select("billing_basis", "needs_review").Updates(&guest).Error)
	otherGroup := ASRGroup{GroupRequestID: common.NewRequestId(), OperationID: "other", RunID: "other", OwnerID: group.OwnerID, TokenID: group.TokenID}
	require.NoError(t, db.Create(&otherGroup).Error)
	empty := seedASRProjectionStream(t, db, otherGroup, "host", 0, 0)
	active := seedASRProjectionStream(t, db, otherGroup, "guest", 1_600, 110)
	require.NoError(t, db.Model(&active).Update("state", "active").Error)

	snapshot, err := common.Marshal(common.WischoicerAttribution{
		SchemaVersion: common.WischoicerSchemaVersion, SourceService: common.WischoicerSourceContentWorkstation,
		InternalFunction: true, FeatureCode: "reference_copy", BizTaskID: "local-asr-task",
		AccountID: "0123456789abcdef", AppUserID: "abcdef0123456789",
	})
	require.NoError(t, err)
	require.NoError(t, db.Model(&host).Update("attribution", string(snapshot)).Error)
	require.NoError(t, db.Model(&guest).Update("attribution", "invalid snapshot").Error)

	const closeSecond = asrProjectionTestCloseAt / 1000
	hour := closeSecond - closeSecond%3600
	require.NoError(t, db.Create(&QuotaData{
		UserID: group.OwnerID, Username: "asr-test-owner", TokenID: group.TokenID, ChannelID: host.ChannelID,
		ModelName: common.MaskedSystemModelAlias, UseGroup: "asr", NodeName: common.NodeName,
		CreatedAt: hour, Count: 3, Quota: 100, TokenUsed: 50,
	}).Error)

	require.NoError(t, ProjectASRLogs(t.Context(), 1))
	var count int64
	require.NoError(t, db.Model(&Log{}).Count(&count).Error)
	assert.EqualValues(t, 1, count)
	require.NoError(t, ProjectASRLogs(t.Context(), 20))
	require.NoError(t, ProjectASRLogs(t.Context(), 20))

	var logs []Log
	require.NoError(t, db.Order("id").Find(&logs).Error)
	require.Len(t, logs, 2)
	for i, stream := range []ASRStream{host, guest} {
		log := logs[i]
		assert.Equal(t, stream.RequestID, log.RequestId)
		assert.Equal(t, stream.UpstreamID, log.UpstreamRequestId)
		assert.Equal(t, LogTypeConsume, log.Type)
		assert.EqualValues(t, stream.Charged, log.Quota)
		assert.EqualValues(t, closeSecond, log.CreatedAt)
		assert.Equal(t, group.OwnerID, log.UserId)
		assert.Equal(t, group.TokenID, log.TokenId)
		assert.Equal(t, "asr-test-token", log.TokenName)
		assert.Equal(t, common.MaskedSystemModelAlias, log.ModelName)
		assert.True(t, log.IsStream)
		other, err := common.StrToMap(log.Other)
		require.NoError(t, err)
		assert.Equal(t, stream.UpstreamModel, other["upstream_model_name"])
		admin, ok := other["admin_info"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, stream.BillingBasis, admin["asr_billing_basis"])
		assert.EqualValues(t, stream.BilledSeconds, admin["asr_billed_seconds"])
		assert.EqualValues(t, stream.QuotaPerSecond, admin["asr_quota_per_second"])
		assert.Equal(t, stream.NeedsReview, admin["asr_needs_review"])
		assert.Equal(t, stream.PriceVersion, admin["asr_price_version"])
		if i == 0 {
			attr, ok := other["wischoicer"].(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "local-asr-task", attr["biz_task_id"])
			assert.Equal(t, common.WischoicerStageRequest, attr["billing_stage"])
		} else {
			assert.NotContains(t, other, "wischoicer")
		}
		formatUserLogs([]*Log{&log}, 0)
		assert.NotContains(t, log.Other, stream.UpstreamModel)
		assert.NotContains(t, log.Other, group.GroupRequestID)
		assert.NotContains(t, log.Other, "asr_billing_basis")
		assert.NotContains(t, log.Other, "asr_billed_seconds")
	}
	var stats []QuotaData
	require.NoError(t, db.Find(&stats).Error)
	require.Len(t, stats, 1)
	assert.Equal(t, 5, stats[0].Count)
	assert.Equal(t, 430, stats[0].Quota)
	assert.Equal(t, 50, stats[0].TokenUsed)
	require.NoError(t, db.First(&empty, empty.ID).Error)
	assert.NotEqual(t, "pending", empty.ProjectionState)
	require.NoError(t, db.First(&active, active.ID).Error)
	assert.Equal(t, "pending", active.ProjectionState)

	var owner User
	require.NoError(t, db.Select("quota", "used_quota", "request_count").First(&owner, group.OwnerID).Error)
	assert.Equal(t, 1_000, owner.Quota)
	assert.Equal(t, 330, owner.UsedQuota)
	assert.Equal(t, 2, owner.RequestCount)
	var token Token
	require.NoError(t, db.Unscoped().Select("remain_quota", "used_quota").First(&token, group.TokenID).Error)
	assert.Equal(t, 500, token.RemainQuota)
	assert.Equal(t, 330, token.UsedQuota)
}

func TestProjectASRLogsExportUsesSettledHours(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	stream := seedASRProjectionStream(t, db, group, "host", 17_600, 220)
	hour := asrProjectionTestCloseAt / asrHour * asrHour
	require.NoError(t, db.Model(&stream).Update("created_at", hour-100).Error)
	require.NoError(t, db.Model(&ASRSegment{}).Where("stream_id = ?", stream.ID).Updates(map[string]any{
		"hour_start": hour - asrHour, "charged": 110, "reserved": 110, "released": 0,
		"authorized_end": 16_000, "confirmed_end": 16_000,
	}).Error)
	require.NoError(t, db.Create(&ASRSegment{
		StreamID: stream.ID, SegmentSeq: 2, State: "closed", HourStart: hour,
		StartSample: 16_000, ConfirmedEnd: 17_600, AuthorizedEnd: 48_000,
		Reserved: 220, Charged: 110, Released: 110,
	}).Error)

	require.NoError(t, ProjectASRLogs(t.Context(), 1))
	require.NoError(t, ProjectASRLogs(t.Context(), 1))
	logs, err := GetBillingLogsByRequestID(stream.RequestID)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, 220, logs[0].Quota)
	var stats []QuotaData
	require.NoError(t, db.Order("created_at").Find(&stats).Error)
	require.Len(t, stats, 2)
	assert.EqualValues(t, (hour-asrHour)/1000, stats[0].CreatedAt)
	assert.Equal(t, 110, stats[0].Quota)
	assert.Zero(t, stats[0].Count)
	assert.EqualValues(t, hour/1000, stats[1].CreatedAt)
	assert.Equal(t, 110, stats[1].Quota)
	assert.Equal(t, 1, stats[1].Count)
}

func TestProjectASRLogsStatsFailureRollsBackAndCanRetry(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	stream := seedASRProjectionStream(t, db, group, "host", 17_600, 220)
	require.NoError(t, db.Exec("CREATE TRIGGER reject_asr_stats BEFORE INSERT ON quota_data BEGIN SELECT RAISE(ABORT, 'simulated export failure'); END").Error)
	require.ErrorContains(t, ProjectASRLogs(t.Context(), 1), "simulated export failure")
	logs, err := GetBillingLogsByRequestID(stream.RequestID)
	require.NoError(t, err)
	assert.Empty(t, logs)
	require.NoError(t, db.First(&stream, stream.ID).Error)
	assert.Equal(t, "pending", stream.ProjectionState)
	assert.Equal(t, 1, stream.RetryCount)
	assert.Positive(t, stream.NextRetryAt)
	assert.EqualValues(t, 220, stream.Charged)
	assert.EqualValues(t, 110, stream.Released)

	require.NoError(t, db.Exec("DROP TRIGGER reject_asr_stats").Error)
	require.NoError(t, db.Model(&stream).Update("next_retry_at", 0).Error)
	require.NoError(t, ProjectASRLogs(t.Context(), 1))
	require.NoError(t, ProjectASRLogs(t.Context(), 1))
	logs, err = GetBillingLogsByRequestID(stream.RequestID)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, 220, logs[0].Quota)
	var stats QuotaData
	require.NoError(t, db.First(&stats).Error)
	assert.Equal(t, 1, stats.Count)
	assert.Equal(t, 220, stats.Quota)
}

func loseASRTestCommitReply(t *testing.T, db *gorm.DB) (*gorm.DB, error) {
	t.Helper()
	lostReply := errors.New("simulated loss of commit reply")
	wrapped := db.Session(&gorm.Session{Context: t.Context()})
	wrapped.Statement.ConnPool = &batchCommitPool{
		ConnPool: db.Statement.ConnPool,
		nextCommit: func(tx *sql.Tx) error {
			if err := tx.Commit(); err != nil {
				return err
			}
			return lostReply
		},
	}
	return wrapped, lostReply
}

func TestProjectASRLogsLostCommitReplyDoesNotDuplicate(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	stream := seedASRProjectionStream(t, db, group, "host", 17_600, 220)
	wrapped, lostReply := loseASRTestCommitReply(t, db)
	DB, LOG_DB = wrapped, wrapped
	require.ErrorIs(t, ProjectASRLogs(t.Context(), 1), lostReply)
	DB, LOG_DB = db, db

	require.NoError(t, db.First(&stream, stream.ID).Error)
	assert.NotEqual(t, "pending", stream.ProjectionState)
	assert.Zero(t, stream.RetryCount)
	// 即使待投递标记再次出现，也必须先按原号核对既有摘要。
	require.NoError(t, db.Model(&stream).Update("projection_state", "pending").Error)
	require.NoError(t, ProjectASRLogs(t.Context(), 1))
	logs, err := GetBillingLogsByRequestID(stream.RequestID)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	var stats []QuotaData
	require.NoError(t, db.Find(&stats).Error)
	require.Len(t, stats, 1)
	assert.Equal(t, 1, stats[0].Count)
	assert.Equal(t, 220, stats[0].Quota)
}

func TestProjectASRLogsConflictingOriginalRequest(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	stream := seedASRProjectionStream(t, db, group, "host", 17_600, 220)
	require.NoError(t, db.Create(&Log{RequestId: stream.RequestID, Type: LogTypeConsume,
		UserId: group.OwnerID, TokenId: group.TokenID, Quota: 99}).Error)

	require.ErrorContains(t, ProjectASRLogs(t.Context(), 1), "conflict")
	logs, err := GetBillingLogsByRequestID(stream.RequestID)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, 99, logs[0].Quota)
	var count int64
	require.NoError(t, db.Model(&QuotaData{}).Count(&count).Error)
	assert.Zero(t, count)
	require.NoError(t, db.First(&stream, stream.ID).Error)
	assert.Equal(t, "pending", stream.ProjectionState)
	assert.EqualValues(t, 220, stream.Charged)
}

func TestProjectASRLogsInvalidChargeDoesNotBlockOtherStream(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	invalid := seedASRProjectionStream(t, db, group, "host", 1_600, 110)
	require.NoError(t, db.Model(&invalid).Updates(map[string]any{
		"reserved": int64(common.MaxQuota) + 1, "charged": int64(common.MaxQuota) + 1, "released": 0,
	}).Error)
	// 有音频但实扣为零，仍按独立调用投递。
	valid := seedASRProjectionStream(t, db, group, "guest", 1, 0)
	require.NoError(t, db.Unscoped().Model(&Token{}).Where("id = ?", group.TokenID).Update("hidden", false).Error)
	common.DataExportEnabled = false
	require.ErrorContains(t, ProjectASRLogs(t.Context(), 2), "invalid ASR settlement")
	var logs []Log
	require.NoError(t, db.Find(&logs).Error)
	require.Len(t, logs, 1)
	assert.Equal(t, valid.RequestID, logs[0].RequestId)
	assert.Equal(t, valid.Model, logs[0].ModelName)
	assert.Zero(t, logs[0].Quota)
	var count int64
	require.NoError(t, db.Model(&QuotaData{}).Count(&count).Error)
	assert.Zero(t, count)
	require.NoError(t, db.First(&invalid, invalid.ID).Error)
	assert.Equal(t, "pending", invalid.ProjectionState)
	assert.Equal(t, int64(common.MaxQuota)+1, invalid.Charged)
}

func TestProjectASRLogsUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config func(*testing.T)
		err    string
	}{
		{"disabled", func(_ *testing.T) { common.LogConsumeEnabled = false }, "consume logs are disabled"},
		{"missing", func(_ *testing.T) { LOG_DB = nil }, "log database is unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, group := setupASRProjectionTest(t)
			stream := seedASRProjectionStream(t, db, group, "host", 17_600, 220)
			tc.config(t)
			require.ErrorContains(t, ProjectASRLogs(t.Context(), 1), tc.err)
			require.NoError(t, db.First(&stream, stream.ID).Error)
			assert.Equal(t, "pending", stream.ProjectionState)
			assert.EqualValues(t, 220, stream.Charged)
			var count int64
			require.NoError(t, db.Model(&Log{}).Count(&count).Error)
			assert.Zero(t, count)
			require.NoError(t, db.Model(&QuotaData{}).Count(&count).Error)
			assert.Zero(t, count)
		})
	}
}

func TestProjectASRLogsSeparateDatabase(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeClickHouse} {
		t.Run(string(dialect), func(t *testing.T) {
			db, group := setupASRProjectionTest(t)
			// 两个独立 SQLite 内存库。切换库类型只检查分支，真实 ClickHouse 由矩阵覆盖。
			LOG_DB = openASRProjectionTestDB(t, &Log{})
			common.SetLogDatabaseType(dialect)
			host := seedASRProjectionStream(t, db, group, "host", 1_600, 110)
			guest := seedASRProjectionStream(t, db, group, "guest", 1_600, 110)
			for range 2 {
				require.NoError(t, ProjectASRLogs(t.Context(), 16))
			}
			var logs []Log
			require.NoError(t, LOG_DB.Order("id").Find(&logs).Error)
			require.Len(t, logs, 2)
			for i, stream := range []ASRStream{host, guest} {
				assert.Equal(t, stream.RequestID, logs[i].RequestId)
				assert.Equal(t, group.TokenID, logs[i].TokenId)
				assert.Equal(t, group.OwnerID, logs[i].UserId)
				assert.Equal(t, stream.ChannelID, logs[i].ChannelId)
				assert.EqualValues(t, stream.Charged, logs[i].Quota)
			}
			var count int64
			require.NoError(t, db.Model(&Log{}).Count(&count).Error)
			assert.Zero(t, count)
			var stats []QuotaData
			require.NoError(t, db.Find(&stats).Error)
			require.Len(t, stats, 1)
			assert.Equal(t, 2, stats[0].Count)
			assert.Equal(t, 220, stats[0].Quota)
			assert.Equal(t, common.MaskedSystemModelAlias, stats[0].ModelName)
		})
	}
}

func TestProjectASRLogsSeparateLostCommitReply(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	stream := seedASRProjectionStream(t, db, group, "host", 1_600, 110)
	logDB := openASRProjectionTestDB(t, &Log{})
	wrapped, lostReply := loseASRTestCommitReply(t, logDB)
	LOG_DB = wrapped
	require.ErrorIs(t, ProjectASRLogs(t.Context(), 1), lostReply)
	require.NoError(t, db.First(&stream, stream.ID).Error)
	assert.Equal(t, "sending", stream.ProjectionState)
	LOG_DB = logDB
	require.NoError(t, db.Model(&stream).Update("next_retry_at", 0).Error)
	require.NoError(t, ProjectASRLogs(t.Context(), 1))
	require.NoError(t, ProjectASRLogs(t.Context(), 1))
	logs, err := GetBillingLogsByRequestID(stream.RequestID)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	var stats []QuotaData
	require.NoError(t, db.Find(&stats).Error)
	require.Len(t, stats, 1)
	assert.Equal(t, 1, stats[0].Count)
	assert.Equal(t, 110, stats[0].Quota)
}

func TestProjectASRLogsConcurrentWorkersDuringSeparateWrite(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	LOG_DB = openASRProjectionTestDB(t, &Log{})
	stream := seedASRProjectionStream(t, db, group, "host", 1_600, 110)
	// 第一实例已提交 sending，尚未开始日志库事务。第二实例应跳过本轮已认领的原单。
	waiting, resume := make(chan struct{}), make(chan struct{})
	var paused atomic.Bool
	require.NoError(t, LOG_DB.Callback().Create().Before("gorm:begin_transaction").Register("asr_test:pause", func(*gorm.DB) {
		if paused.CompareAndSwap(false, true) {
			close(waiting)
			<-resume
		}
	}))
	first := make(chan error, 1)
	go func() { first <- ProjectASRLogs(t.Context(), 1) }()
	select {
	case err := <-first:
		require.FailNow(t, "未进入独立日志库写入", "err=%v", err)
	case <-waiting:
	}
	second := ProjectASRLogs(t.Context(), 1)
	close(resume)
	require.NoError(t, <-first)
	require.NoError(t, second)
	logs, err := GetBillingLogsByRequestID(stream.RequestID)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	var stats []QuotaData
	require.NoError(t, db.Find(&stats).Error)
	require.Len(t, stats, 1)
	assert.Equal(t, 1, stats[0].Count)
	assert.Equal(t, 110, stats[0].Quota)
}

func TestProjectASRLogsSeparateUnconfirmedNeverResends(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	LOG_DB = openASRProjectionTestDB(t, &Log{})
	stream := seedASRProjectionStream(t, db, group, "host", 1_600, 110)
	require.NoError(t, LOG_DB.Exec("CREATE TRIGGER reject_asr_log BEFORE INSERT ON logs BEGIN SELECT RAISE(ABORT, 'simulated write error'); END").Error)
	require.ErrorContains(t, ProjectASRLogs(t.Context(), 1), "simulated write error")
	require.NoError(t, LOG_DB.Exec("DROP TRIGGER reject_asr_log").Error)
	require.NoError(t, db.Model(&stream).Update("next_retry_at", 0).Error)
	require.ErrorContains(t, ProjectASRLogs(t.Context(), 1), "unconfirmed")
	require.NoError(t, db.First(&stream, stream.ID).Error)
	assert.Equal(t, "sending", stream.ProjectionState)
	assert.EqualValues(t, 110, stream.Charged)
	logs, err := GetBillingLogsByRequestID(stream.RequestID)
	require.NoError(t, err)
	assert.Empty(t, logs)
	var count int64
	require.NoError(t, db.Model(&QuotaData{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestProjectASRLogsSeparateExportRecoveryRequiresOneMatchingLog(t *testing.T) {
	for _, scenario := range []string{"recover", "duplicate", "wrong settlement time"} {
		t.Run(scenario, func(t *testing.T) {
			db, group := setupASRProjectionTest(t)
			LOG_DB = openASRProjectionTestDB(t, &Log{})
			stream := seedASRProjectionStream(t, db, group, "host", 1_600, 110)
			require.NoError(t, db.Exec("CREATE TRIGGER reject_asr_stats BEFORE INSERT ON quota_data BEGIN SELECT RAISE(ABORT, 'simulated export failure'); END").Error)
			require.ErrorContains(t, ProjectASRLogs(t.Context(), 1), "simulated export failure")
			require.NoError(t, db.Exec("DROP TRIGGER reject_asr_stats").Error)
			require.NoError(t, db.First(&stream, stream.ID).Error)
			require.Equal(t, "sending", stream.ProjectionState)
			logs, err := GetBillingLogsByRequestID(stream.RequestID)
			require.NoError(t, err)
			require.Len(t, logs, 1)
			switch scenario {
			case "duplicate":
				logs[0].Id = 0
				require.NoError(t, createLog(logs[0]))
			case "wrong settlement time":
				require.NoError(t, LOG_DB.Model(logs[0]).Update("created_at", 123).Error)
			}
			require.NoError(t, db.Model(&stream).Update("next_retry_at", 0).Error)
			err = ProjectASRLogs(t.Context(), 1)
			var stats []QuotaData
			require.NoError(t, db.Find(&stats).Error)
			if scenario == "recover" {
				require.NoError(t, err)
				require.Len(t, stats, 1)
				assert.Equal(t, 1, stats[0].Count)
				assert.Equal(t, 110, stats[0].Quota)
			} else {
				require.ErrorContains(t, err, "conflict")
				assert.Empty(t, stats)
			}
			logs, err = GetBillingLogsByRequestID(stream.RequestID)
			require.NoError(t, err)
			if scenario == "duplicate" {
				assert.Len(t, logs, 2)
			} else {
				assert.Len(t, logs, 1)
			}
		})
	}
}

func TestProjectASRLogsAuditsOutOfRangeChargeWithoutPublishing(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	stream := seedASRProjectionStream(t, db, group, "host", 1_600, 110)
	const charge int64 = 9_007_199_254_740_993
	require.NoError(t, db.Model(&stream).Updates(map[string]any{
		"reserved": charge, "charged": charge, "released": 0,
	}).Error)

	err := ProjectASRLogs(t.Context(), 1)
	var clamp *common.QuotaClamp
	require.ErrorAs(t, err, &clamp)
	assert.Equal(t, common.QuotaClampOverflow, clamp.Kind)
	assert.ErrorContains(t, err, stream.RequestID)
	assert.ErrorContains(t, err, "9007199254740993")

	logs, err := GetBillingLogsByRequestID(stream.RequestID)
	require.NoError(t, err)
	assert.Empty(t, logs)
	var count int64
	require.NoError(t, db.Model(&QuotaData{}).Count(&count).Error)
	assert.Zero(t, count)
	receipt, err := GetASRReceipt(t.Context(), group.OwnerID, group.TokenID, group.ProductCode, stream.RequestID)
	require.NoError(t, err)
	require.Len(t, receipt.Streams, 1)
	assert.Equal(t, charge, receipt.Streams[0].Charged)
}

func TestProjectASRLogsCanceledLookupDoesNotStarveLaterOriginal(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	LOG_DB = openASRProjectionTestDB(t, &Log{})
	first := seedASRProjectionStream(t, db, group, "host", 1_600, 110)
	later := seedASRProjectionStream(t, db, group, "guest", 1_600, 110)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, LOG_DB.Callback().Query().Before("gorm:query").Register("asr_test:cancel_lookup", func(*gorm.DB) {
		cancel()
	}))

	require.ErrorIs(t, ProjectASRLogs(ctx, 1), context.Canceled)
	require.NoError(t, ProjectASRLogs(t.Context(), 1))
	logs, err := GetBillingLogsByRequestID(later.RequestID)
	require.NoError(t, err)
	require.Len(t, logs, 1)
	assert.Equal(t, 110, logs[0].Quota)
	logs, err = GetBillingLogsByRequestID(first.RequestID)
	require.NoError(t, err)
	assert.Empty(t, logs)
}

func TestProjectASRLogsCanceledBeforeSeparateWriteDoesNotPublish(t *testing.T) {
	db, group := setupASRProjectionTest(t)
	LOG_DB = openASRProjectionTestDB(t, &Log{})
	stream := seedASRProjectionStream(t, db, group, "host", 1_600, 110)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, LOG_DB.Callback().Create().Before("gorm:begin_transaction").Register("asr_test:cancel_write", func(*gorm.DB) {
		cancel()
	}))

	require.ErrorIs(t, ProjectASRLogs(ctx, 1), context.Canceled)
	logs, err := GetBillingLogsByRequestID(stream.RequestID)
	require.NoError(t, err)
	assert.Empty(t, logs)
	require.NoError(t, db.First(&stream, stream.ID).Error)
	assert.Equal(t, "sending", stream.ProjectionState)
	assert.EqualValues(t, 110, stream.Charged)
}

func TestProjectASRLogsRequiresOriginalStreamIdentity(t *testing.T) {
	for _, change := range []string{"nonstream request", "foreign projection key"} {
		t.Run(change, func(t *testing.T) {
			db, group := setupASRProjectionTest(t)
			stream := seedASRProjectionStream(t, db, group, "host", 1_600, 110)
			switch change {
			case "nonstream request":
				stream.RequestID = "test-handshake-group"
				stream.ProjectionKey = stream.RequestID + "#request"
			case "foreign projection key":
				stream.ProjectionKey = "asr-another-original#request"
			}
			require.NoError(t, db.Model(&stream).Updates(map[string]any{
				"request_id": stream.RequestID, "projection_key": stream.ProjectionKey,
			}).Error)

			require.ErrorContains(t, ProjectASRLogs(t.Context(), 1), "original request")
			logs, err := GetBillingLogsByRequestID(stream.RequestID)
			require.NoError(t, err)
			assert.Empty(t, logs)
		})
	}
}
