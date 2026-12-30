//go:build asr8matrix

package model

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/clickhouse"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	asr8MatrixModel         = "qwen3-asr-flash-realtime"
	asr8MatrixUnitSamples   = 1600
	asr8MatrixSecondSamples = 16000
	asr8MatrixSecondQuota   = asrTestQuotaPerSecond
	asr8MatrixJointQuota    = 2 * asr8MatrixSecondQuota
	asr8MatrixSQLiteObjects = "SELECT COUNT(*) FROM sqlite_master"
)

// TestASR8DatabaseMatrix 仅用 ASR8_MATRIX_* 接线，且不启动应用。
// Fresh 用 ASR8_MATRIX_DSN 指向 asr8qa，Upgrade 用 ASR8_MATRIX_LEGACY_DSN 指向 asr8qa_legacy。
// 可用 -test.run='^TestASR8DatabaseMatrix$/^Fresh$' 单跑前者。
// 外部隔离库保留表和数据，复跑须换空库。SQLite 使用本轮专属临时文件。
func TestASR8DatabaseMatrix(t *testing.T) {
	dialect := common.DatabaseType(os.Getenv("ASR8_MATRIX_DATABASE"))
	switch dialect {
	case "":
		t.Skip("显式设置 ASR8_MATRIX_DATABASE=sqlite|mysql|postgres 后运行")
	case common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL:
	default:
		require.FailNow(t, "ASR8_MATRIX_DATABASE 仅支持 sqlite、mysql、postgres")
	}
	// 已开户账户只认持久映射。两个进程都不配置开户名单和转写监听。
	t.Setenv("WISCHOICER_DIRECT_QUOTA_PRODUCT_CODES", "")
	t.Setenv("WISCHOICER_REALTIME_ASR_CONFIG", "")

	t.Run("Isolation", func(t *testing.T) {
		db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
		require.NoError(t, err)
		pool, err := db.DB()
		require.NoError(t, err)
		pool.SetMaxOpenConns(1)
		t.Cleanup(func() { assert.NoError(t, pool.Close()) })
		const identify = "SELECT 'asr8qa', sqlite_version()"
		_, err = asr8MatrixCheckDB(t.Context(), db, "asr8qa_legacy", identify, asr8MatrixSQLiteObjects)
		require.Error(t, err, "连接到不同名字的空库也必须拒绝")
		_, err = asr8MatrixCheckDB(t.Context(), db, "asr8qa", identify, asr8MatrixSQLiteObjects)
		require.NoError(t, err)
		require.NoError(t, db.Exec("CREATE TABLE sqliteXhistory (id INTEGER PRIMARY KEY)").Error)
		require.NoError(t, db.Exec("INSERT INTO sqliteXhistory (id) VALUES (8)").Error)
		_, err = asr8MatrixCheckDB(t.Context(), db, "asr8qa", identify, asr8MatrixSQLiteObjects)
		require.Error(t, err, "任何既有用户表都应阻断迁移")
		var id int
		require.NoError(t, db.Raw("SELECT id FROM sqliteXhistory").Row().Scan(&id))
		assert.Equal(t, 8, id)
	})
	t.Run("Fresh", func(t *testing.T) {
		asr8MatrixUseDB(t, dialect, "ASR8_MATRIX_DSN", "asr8qa")
		asr8MatrixMigrate(t)
		indexes := asr8MatrixIndexSnapshot(t, &DirectQuotaAccount{}, &DirectOperation{})
		asr8MatrixMigrate(t)
		assert.ElementsMatch(t, indexes, asr8MatrixIndexSnapshot(t, &DirectQuotaAccount{}, &DirectOperation{}))
		asr8MatrixMigrateDependencies(t)
		// 两种队列模式共用新库，业务用例只使用已就绪的图片任务表。
		require.NoError(t, DB.AutoMigrate(&Task{}, &ImageTaskExecution{}, &TaskBillingLedger{}, &ChannelRevision{}))
		if dialect == common.DatabaseTypeMySQL {
			t.Run("V13_IdentityIndexes", testASR8IdentityIndexes)
		}

		t.Run("Direct", func(t *testing.T) {
			asr8MatrixBalanceCases(t, 0)
		})
		t.Run("ExactKeys", func(t *testing.T) {
			cfg := asr8MatrixAccount(t, 14, 1100, 1100)
			for _, suffix := range []string{"RunAB", "Runab"} {
				cfg.GroupRequestID = common.NewRequestId()
				st := NewASRStore(cfg)
				require.NoError(t, st.Begin(t.Context()))
				_, err := st.Open(t.Context(), asr8MatrixIntent(suffix))
				require.NoError(t, err)
				require.NoError(t, st.Close(t.Context(), nil, "STOPPED"))
			}
			asr8MatrixAssertRemaining(t, cfg, 1100, 1100)
		})
		t.Run("Concurrent", func(t *testing.T) {
			if dialect == common.DatabaseTypeSQLite {
				t.Skip("争抢用例要求 MySQL 或 PostgreSQL 的行锁和两个独立连接")
			}
			t.Run("TwoSessions", asr8MatrixConcurrentOpen)
			t.Run("ResetWhilePreparingAndClosing", asr8MatrixAdminReset)
			t.Run("Wallet", func(t *testing.T) {
				asr8MatrixRace(t, 3, asr8MatrixJointQuota, 2*asr8MatrixJointQuota, ErrASRCredits, ErrImageTaskWalletInsufficient)
			})
			t.Run("Token", func(t *testing.T) {
				asr8MatrixRace(t, 4, 2*asr8MatrixJointQuota, asr8MatrixJointQuota, ErrASRToken, ErrImageTaskTokenInvalid)
			})
		})
		t.Run("Redis", func(t *testing.T) {
			asr8MatrixUseRedis(t)
			asr8MatrixBalanceCases(t, 5)
			t.Run("Workers", func(t *testing.T) { asr8TestWorkers(t, dialect, 100) })
		})
		// 投递读取同一套已结主账，既要覆盖发音分路，也要排除未发音、拒绝、组号。
		t.Run("Projection", asr8MatrixProjection)
		t.Run("Workers", func(t *testing.T) {
			asr8TestWorkers(t, dialect, 20)
			if dialect != common.DatabaseTypeSQLite {
				asr8MatrixTimedWrites(t)
				asr8MatrixMixed(t)
			}
		})
	})
	t.Run("Upgrade", func(t *testing.T) {
		asr8MatrixUseDB(t, dialect, "ASR8_MATRIX_LEGACY_DSN", "asr8qa_legacy")
		// V13 仅重建共享服务上线前的映射表，不制造本产品的历史账户。
		asr8MatrixMigrateSharedTables(t, &asr8MatrixPriorIdentity{})
		require.False(t, DB.Migrator().HasColumn(&WischoicerIdentity{}, "QuotaWriteMode"))
		legacy := asr8MatrixManagedAccount(t, 0, 137, 211, "")
		require.NoError(t, DB.Exec("CREATE INDEX idx_asr8qa_legacy_channel ON channels (status, name)").Error)
		legacyRows := asr8MatrixReadOwner(t, legacy)
		require.Empty(t, legacyRows.identity.QuotaWriteMode)
		legacyRows.identity.QuotaWriteMode = QuotaWriteInherit
		legacySchema := asr8MatrixSchema(t)
		shared := asr8MatrixSharedModels(&WischoicerIdentity{})
		legacyIndexes := asr8MatrixIndexSnapshot(t, shared...)

		asr8MatrixMigrate(t)
		schema := asr8MatrixSchema(t)
		legacySchema["wischoicer_identities"] = append(legacySchema["wischoicer_identities"], "quota_write_mode")
		slices.Sort(legacySchema["wischoicer_identities"])
		for _, name := range []string{"direct_quota_accounts", "direct_operations", "realtime_asr_groups", "realtime_asr_streams", "realtime_asr_segments"} {
			require.NotContains(t, legacySchema, name)
			require.NotEmpty(t, schema[name])
			legacySchema[name] = schema[name]
		}
		require.Equal(t, legacySchema, schema, "共享表仅增加模式列，另建即时归属、即时原单和三张转写表")
		var markers int64
		require.NoError(t, DB.Model(&DirectQuotaAccount{}).Count(&markers).Error)
		require.Zero(t, markers, "不得为原有共享账户补写即时归属")
		require.Equal(t, legacyRows, asr8MatrixReadOwner(t, legacy))
		active := asr8MatrixBilling(t, 1)
		activeRows := asr8MatrixReadOwner(t, active)
		before := asr8MatrixReadLedger(t, active)
		require.Len(t, before.streams, 2)
		require.Len(t, before.segments, 2)
		require.NoError(t, DB.Exec("CREATE INDEX idx_asr8qa_history ON realtime_asr_streams (closed_at, id)").Error)
		indexes := asr8MatrixIndexSnapshot(t, &DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{}, &ASRStream{}, &ASRSegment{})
		asr8MatrixMigrate(t)
		require.Equal(t, schema, asr8MatrixSchema(t))
		// 用上一个共享服务模型再次启动并读写，模拟回退时忽略新增列。
		require.NoError(t, DB.AutoMigrate(&asr8MatrixPriorIdentity{}))
		var prior asr8MatrixPriorIdentity
		require.NoError(t, DB.Take(&prior, "user_id = ?", legacy.OwnerID).Error)
		assert.Equal(t, legacyRows.identity.CloudID, prior.CloudID)
		assert.Equal(t, legacy.TokenID, prior.TokenID)
		afterRollback := asr8MatrixManagedAccount(t, 2, 109, 119, "")
		require.Equal(t, QuotaWriteInherit, asr8MatrixReadOwner(t, afterRollback).identity.QuotaWriteMode)
		require.Equal(t, schema, asr8MatrixSchema(t))
		require.Equal(t, activeRows, asr8MatrixReadOwner(t, active))
		require.Error(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", legacy.OwnerID).
			UpdateColumn("quota_write_mode", nil).Error, "模式列不可写入 NULL")
		for _, row := range []asr8MatrixPriorIdentity{
			{CloudID: prior.CloudID, UserID: 8900, TokenID: 18900},
			{CloudID: "e:0000000000008900", UserID: prior.UserID, TokenID: 18900},
			{CloudID: "e:0000000000008900", UserID: 8900, TokenID: prior.TokenID},
		} {
			require.True(t, isWischoicerDuplicateKeyErr(DB.Create(&row).Error), "原有托管唯一约束必须保留")
		}

		// 仅夹具额外创建的两个历史索引要求保留原名。
		assert.True(t, DB.Migrator().HasIndex(&Channel{}, "idx_asr8qa_legacy_channel"))
		assert.True(t, DB.Migrator().HasIndex(&ASRStream{}, "idx_asr8qa_history"))
		assert.Equal(t, legacyRows, asr8MatrixReadOwner(t, legacy))
		assert.ElementsMatch(t, legacyIndexes, asr8MatrixIndexSnapshot(t, shared...))
		assert.Equal(t, before, asr8MatrixReadLedger(t, active))
		assert.ElementsMatch(t, indexes, asr8MatrixIndexSnapshot(t, &DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{}, &ASRStream{}, &ASRSegment{}))
		var accounts []DirectQuotaAccount
		require.NoError(t, DB.Find(&accounts).Error)
		require.Equal(t, []DirectQuotaAccount{{UserID: active.OwnerID}}, accounts, "重启和共享服务回退不得改变即时标记")
		for _, index := range []struct {
			model any
			name  string
		}{
			{&ASRGroup{}, "idx_asr_lease"}, {&ASRGroup{}, "idx_asr_owner"},
			{&ASRStream{}, "idx_asr_project"}, {&ASRSegment{}, "idx_asr_period"},
		} {
			assert.True(t, DB.Migrator().HasIndex(index.model, index.name), "缺少 %s", index.name)
		}

		// 每次只制造一项冲突，防止其他唯一键掩盖索引丢失。
		g, s, p := before.group, before.streams[0], before.segments[0]
		other := common.NewRequestId()
		for _, tc := range []struct {
			conflict string
			row      any
		}{
			{"即时账户", &DirectQuotaAccount{UserID: active.OwnerID}},
			{"组号", &ASRGroup{GroupRequestID: g.GroupRequestID, OwnerID: g.OwnerID, ProductCode: g.ProductCode, OperationID: "other", RunID: "other"}},
			{"操作号", &ASRGroup{GroupRequestID: other, OwnerID: g.OwnerID, ProductCode: g.ProductCode, OperationID: g.OperationID, RunID: "other"}},
			{"同场代次", &ASRGroup{GroupRequestID: other, OwnerID: g.OwnerID, ProductCode: g.ProductCode, OperationID: "other", RunID: g.RunID, Epoch: g.Epoch}},
			{"原单号", &ASRStream{GroupID: g.ID, Source: "other", RequestID: s.RequestID}},
			{"同组音源", &ASRStream{GroupID: g.ID, Source: s.Source, RequestID: "asr-" + other}},
			{"分段起点", &ASRSegment{StreamID: p.StreamID, StartSample: p.StartSample, SegmentSeq: p.SegmentSeq + 1}},
			{"分段序号", &ASRSegment{StreamID: p.StreamID, StartSample: p.AuthorizedEnd, SegmentSeq: p.SegmentSeq}},
		} {
			err := DB.Create(tc.row).Error
			require.True(t, isWischoicerDuplicateKeyErr(err), "%s 重复时应触发唯一约束，错误 %v", tc.conflict, err)
		}
		assert.Equal(t, before, asr8MatrixReadLedger(t, active))
	})
}

func asr8MatrixBalanceCases(t *testing.T, fixture int) {
	t.Helper()
	t.Run("SettleOnce", func(t *testing.T) {
		asr8MatrixBilling(t, fixture)
	})
	t.Run("WalletShort", func(t *testing.T) {
		asr8MatrixShort(t, fixture+1, asr8MatrixSecondQuota, asr8MatrixJointQuota, ErrASRCredits)
	})
	t.Run("TokenShort", func(t *testing.T) {
		asr8MatrixShort(t, fixture+2, asr8MatrixJointQuota, asr8MatrixSecondQuota, ErrASRToken)
	})
}

func asr8MatrixBilling(t *testing.T, fixture int) ASRConfig {
	t.Helper()
	// 余额恰好覆盖双路各一秒，发出不足一秒也按原单分别结算。
	const budget = asr8MatrixJointQuota
	cfg := asr8MatrixAccount(t, fixture, budget, budget)
	store, opened := asr8MatrixOpen(t, cfg)
	if common.RedisEnabled {
		asr8MatrixPrimeCache(t, cfg, 0)
	}
	ctx := t.Context()
	grant, err := asrActivateFixture(ctx, store)
	require.NoError(t, err)
	require.Positive(t, grant.GrantSeq)
	asr8MatrixAssertGrant(t, opened, grant, asr8MatrixSecondSamples)
	asr8MatrixAssertRemaining(t, cfg, 0, 0)

	again, err := store.Grant(ctx, 0, nil)
	require.NoError(t, err)
	assert.Equal(t, grant, again)
	asr8MatrixAssertRemaining(t, cfg, 0, 0)
	asr8MatrixSettle(t, cfg, store, opened, budget, budget)
	if common.RedisEnabled {
		user, err := cacheGetUserBase(cfg.OwnerID)
		require.NoError(t, err)
		token, err := cacheGetTokenByKey(asr8MatrixReadOwner(t, cfg).token.Key)
		require.NoError(t, err)
		assert.Equal(t, budget-asr8MatrixSecondQuota, user.Quota)
		assert.Equal(t, budget-asr8MatrixSecondQuota, token.RemainQuota)
		assert.Equal(t, asr8MatrixSecondQuota, token.UsedQuota)
	}
	return cfg
}

func asr8MatrixConcurrentOpen(t *testing.T) {
	cfg := asr8MatrixAccount(t, 9, asr8MatrixJointQuota, asr8MatrixJointQuota)
	other := cfg
	other.GroupRequestID = common.NewRequestId()
	stores := [2]*ASRStore{NewASRStore(cfg), NewASRStore(other)}
	var opened [2][]asrlive.Stream
	var open [2]func(context.Context) error
	for i, store := range stores {
		require.NoError(t, store.Begin(t.Context()))
		in := asr8MatrixIntent(fmt.Sprintf("attempt-%d", i))
		open[i] = func(ctx context.Context) (err error) {
			opened[i], err = store.Open(ctx, in)
			return err
		}
	}
	// 两个不同的操作号、场次和组号，只有原属主相同。
	left, right := asr8MatrixRaceTransactions(t, open[0], open[1])
	winner := 0
	if left != nil {
		require.ErrorIs(t, left, ErrASRConflict)
		require.NoError(t, right)
		cfg, winner = other, 1
	} else {
		require.ErrorIs(t, right, ErrASRConflict)
	}
	require.Empty(t, opened[1-winner])
	require.Len(t, opened[winner], 2)
	asr8MatrixAssertRemaining(t, cfg, asr8MatrixJointQuota, asr8MatrixJointQuota)
	grant, err := asrActivateFixture(t.Context(), stores[winner])
	require.NoError(t, err)
	asr8MatrixAssertGrant(t, opened[winner], grant, asr8MatrixSecondSamples)
	require.NoError(t, stores[1-winner].Close(t.Context(), nil, "STOPPED"))
	asr8MatrixAssertRemaining(t, cfg, 0, 0)
	asr8MatrixSettle(t, cfg, stores[winner], opened[winner], asr8MatrixJointQuota, asr8MatrixJointQuota)
}

func asr8MatrixShort(t *testing.T, fixture, wallet, token int, want error) {
	t.Helper()
	cfg := asr8MatrixAccount(t, fixture, wallet, token)
	store, _ := asr8MatrixOpen(t, cfg)
	if common.RedisEnabled {
		asr8MatrixPrimeCache(t, cfg, asr8MatrixJointQuota)
	}
	before := asr8MatrixReadOwner(t, cfg)
	grant, err := asrActivateFixture(t.Context(), store)
	require.ErrorIs(t, err, want)
	asr8MatrixAssertDenied(t, cfg, grant)
	require.NoError(t, store.Close(t.Context(), nil, "STOPPED"))
	assert.Equal(t, before, asr8MatrixReadOwner(t, cfg), "拒绝整组后不能扣款或释放不存在的预占")
}

func asr8MatrixRace(t *testing.T, fixture, wallet, token int, wantASR, wantOther error) {
	t.Helper()
	cfg := asr8MatrixAccount(t, fixture, wallet, token)
	store, opened := asr8MatrixOpen(t, cfg)

	// 同一虚构用户和令牌。一侧走 ASR，另一侧以普通任务的扣款原语争用，
	// 避免同账户开流互斥提前结束第二笔而绕过实际余额检查。
	var grant asrlive.Grant
	asrErr, otherErr := asr8MatrixRaceTransactions(t, func(ctx context.Context) (err error) {
		grant, err = asrActivateFixture(ctx, store)
		return err
	}, func(ctx context.Context) error {
		return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var user User
			if err := lockForUpdate(tx).Select("id").First(&user, cfg.OwnerID).Error; err != nil {
				return err
			}
			if err := deductWalletInAggregateTx(tx, cfg.OwnerID, asr8MatrixJointQuota); err != nil {
				return err
			}
			return deductLimitedTokenInTx(tx, cfg.TokenID, cfg.OwnerID, asr8MatrixJointQuota, common.GetTimestamp())
		})
	})
	if asrErr == nil {
		require.ErrorIs(t, otherErr, wantOther)
		asr8MatrixAssertGrant(t, opened, grant, asr8MatrixSecondSamples)
		asr8MatrixAssertRemaining(t, cfg, wallet-asr8MatrixJointQuota, token-asr8MatrixJointQuota)
		asr8MatrixSettle(t, cfg, store, opened, wallet, token)
		return
	}
	require.ErrorIs(t, asrErr, wantASR)
	require.NoError(t, otherErr)
	asr8MatrixAssertDenied(t, cfg, grant)
	asr8MatrixAssertRemaining(t, cfg, wallet-asr8MatrixJointQuota, token-asr8MatrixJointQuota)
	require.NoError(t, store.Close(t.Context(), nil, "STOPPED"))
	asr8MatrixAssertRemaining(t, cfg, wallet-asr8MatrixJointQuota, token-asr8MatrixJointQuota)
	assert.Equal(t, asr8MatrixJointQuota, asr8MatrixReadOwner(t, cfg).token.UsedQuota)
}

func asr8MatrixAssertGrant(t *testing.T, opened []asrlive.Stream, grant asrlive.Grant, end int64) {
	t.Helper()
	want := slices.Clone(opened)
	for i := range want {
		want[i].ThroughSample = end
	}
	assert.ElementsMatch(t, want, grant.Streams)
}

func asr8MatrixAssertDenied(t *testing.T, cfg ASRConfig, grant asrlive.Grant) {
	t.Helper()
	assert.Empty(t, grant.Streams)
	ledger := asr8MatrixReadLedger(t, cfg)
	assert.Empty(t, ledger.segments, "拒绝时不得留下单路资金段")
	require.Len(t, ledger.streams, 2)
	for _, stream := range ledger.streams {
		assert.Zero(t, stream.AuthorizedEnd)
		assert.Zero(t, stream.Reserved)
	}
}

func asr8MatrixSettle(t *testing.T, cfg ASRConfig, store *ASRStore, opened []asrlive.Stream, wallet, token int) {
	t.Helper()
	ctx := t.Context()
	// 主路只送出 100 ms，按一秒结算。未发音的另一路全额退款。
	reserved := int64(min(wallet, token) / 2)
	sent := map[string]int64{"host": asr8MatrixUnitSamples, "guest": 0}
	require.NoError(t, store.Checkpoint(ctx, sent))
	require.NoError(t, store.Checkpoint(ctx, sent))
	require.NoError(t, store.Close(ctx, sent, "STOPPED"))
	receipt, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	require.Len(t, receipt.Streams, 2)
	bySource := make(map[string]ASRReceiptStream, len(receipt.Streams))
	for _, stream := range receipt.Streams {
		bySource[stream.Source] = stream
	}
	for _, source := range opened {
		stream, ok := bySource[source.Source]
		require.True(t, ok, "回执缺少 %s", source.Source)
		assert.Equal(t, source.RequestID, stream.RequestID)
		assert.Equal(t, sent[source.Source], stream.ConfirmedSamples)
		assert.Equal(t, reserved, stream.Reserved)
		assert.Equal(t, reserved, stream.Charged+stream.Released)
		assert.Zero(t, stream.Uncovered)
		if source.Source == "host" {
			assert.EqualValues(t, asr8MatrixSecondQuota, stream.Charged)
			assert.Equal(t, reserved-asr8MatrixSecondQuota, stream.Released)
		} else {
			assert.Zero(t, stream.Charged)
			assert.Equal(t, reserved, stream.Released)
		}
	}

	before := asr8MatrixReadOwner(t, cfg)
	assert.Equal(t, wallet-asr8MatrixSecondQuota, before.user.Quota)
	assert.Equal(t, token-asr8MatrixSecondQuota, before.token.RemainQuota)
	assert.Equal(t, asr8MatrixSecondQuota, before.user.UsedQuota)
	assert.Equal(t, 1, before.user.RequestCount)
	assert.Equal(t, asr8MatrixSecondQuota, before.token.UsedQuota)
	assert.EqualValues(t, asr8MatrixSecondQuota, before.channel.UsedQuota)

	require.NoError(t, store.Close(ctx, nil, "STOPPED"))
	replay, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	assert.Equal(t, receipt, replay, "重复收尾不能增加版本或改变金额")
	assert.Equal(t, before, asr8MatrixReadOwner(t, cfg))
}

func asr8MatrixProjection(t *testing.T) {
	asr8MatrixUseLogDB(t)
	const budget = 2 * asr8MatrixJointQuota
	cfg := asr8MatrixAccount(t, 8, budget, budget)
	store, opened := asr8MatrixOpen(t, cfg)
	ctx := t.Context()
	grant, err := asrActivateFixture(ctx, store)
	require.NoError(t, err)
	require.Len(t, grant.Streams, 2)
	sent := map[string]int64{"host": asr8MatrixSecondSamples, "guest": asr8MatrixUnitSamples}
	require.NoError(t, store.Checkpoint(ctx, sent))
	sent["host"] += asr8MatrixUnitSamples
	meters := asrTestMeters(opened, map[string]int64{"host": 2, "guest": 1})
	require.NoError(t, store.CloseMetered(ctx, sent, "STOPPED", meters))
	before := asr8MatrixReadOwner(t, cfg)
	assert.Equal(t, budget-3*asr8MatrixSecondQuota, before.user.Quota)
	assert.Equal(t, budget-3*asr8MatrixSecondQuota, before.token.RemainQuota)
	receipt, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.True(t, receipt.Final, "主库先完成结清")

	type consumption struct {
		RequestID                  string
		UserID, TokenID, ChannelID int
		Quota                      int64
	}
	var want []consumption
	require.NoError(t, DB.Table("realtime_asr_streams AS s").
		Select("s.request_id, g.owner_id AS user_id, g.token_id, s.channel_id, s.charged AS quota").
		Joins("JOIN realtime_asr_groups AS g ON g.id = s.group_id").
		Where("s.state = ? AND s.durable_end > 0", "closed").Find(&want).Error)
	require.GreaterOrEqual(t, len(want), 2)
	for _, stream := range opened {
		charge := int64(asr8MatrixSecondQuota)
		if stream.Source == "host" {
			charge *= 2
		}
		require.Contains(t, want, consumption{stream.RequestID, cfg.OwnerID, cfg.TokenID, cfg.ChannelID, charge})
	}

	var count int64
	require.NoError(t, LOG_DB.Model(&Log{}).Count(&count).Error)
	require.Zero(t, count, "结账事务不直接写独立日志库")
	for attempt := range 3 {
		if attempt == 2 {
			// 模拟日志已经提交，但主库仍保留同一批待投递原单。
			res := DB.Model(&ASRStream{}).Where("request_id IN ?", []string{opened[0].RequestID, opened[1].RequestID}).
				Updates(map[string]any{"projection_state": "pending", "next_retry_at": 0})
			require.NoError(t, res.Error)
			require.EqualValues(t, 2, res.RowsAffected)
		}
		require.NoError(t, ProjectASRLogs(ctx, 200))
		var projected []consumption
		require.NoError(t, LOG_DB.Model(&Log{}).Where("type = ?", LogTypeConsume).
			Select("request_id", "quota", "user_id", "token_id", "channel_id").Find(&projected).Error)
		require.ElementsMatch(t, want, projected, "每个分路原单只投递一次消费日志")
		require.NoError(t, DB.Model(&ASRStream{}).Where("state = ? AND durable_end > 0 AND projection_state = ?", "closed", "projected").Count(&count).Error)
		require.EqualValues(t, len(want), count, "全部发音原单都应完成投递")
		var totals struct{ Calls, Quota int64 }
		require.NoError(t, DB.Model(&QuotaData{}).Select("SUM(count) AS calls, SUM(quota) AS quota").
			Where("user_id = ?", cfg.OwnerID).Scan(&totals).Error)
		assert.EqualValues(t, 2, totals.Calls, "按两张原单统计，重投不能增加调用数")
		assert.EqualValues(t, 3*asr8MatrixSecondQuota, totals.Quota)
	}
	require.NoError(t, DB.Model(&Log{}).Count(&count).Error)
	assert.Zero(t, count, "消费投递不能写入主库日志表")
	assert.Equal(t, before, asr8MatrixReadOwner(t, cfg), "日志重投不再扣款")
	after, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	assert.Equal(t, receipt, after)
}

func asr8MatrixUseLogDB(t *testing.T) {
	t.Helper()
	dialect := common.DatabaseType(os.Getenv("ASR8_MATRIX_LOG_DATABASE"))
	var driver gorm.Dialector
	switch dialect {
	case "":
		t.Skip("设置 ASR8_MATRIX_LOG_DATABASE=sqlite|clickhouse 启用独立日志库验证")
	case common.DatabaseTypeSQLite:
		driver = sqliteDialector{sqlite.Dialector{DSN: ":memory:"}}
	case common.DatabaseTypeClickHouse:
		u, err := url.Parse(os.Getenv("ASR8_MATRIX_CLICKHOUSE_DSN"))
		require.True(t, err == nil && u.Scheme == "clickhouse" && u.Path == "/asr8qa_logs" &&
			u.Hostname() != "" && !strings.ContainsAny(u.Hostname(), ",/"),
			"ASR8_MATRIX_CLICKHOUSE_DSN 须为指向独立空库 asr8qa_logs 的 clickhouse:// URL")
		u.RawQuery = url.Values{"dial_timeout": {"5s"}, "read_timeout": {"15s"}}.Encode()
		driver = clickHouseDialector{&clickhouse.Dialector{Config: &clickhouse.Config{DSN: u.String()}}}
	default:
		require.FailNow(t, "ASR8_MATRIX_LOG_DATABASE 仅支持 sqlite、clickhouse")
	}
	db, err := gorm.Open(driver, &gorm.Config{Logger: logger.Discard})
	require.True(t, err == nil, "无法打开独立 %s 日志库", dialect)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { assert.NoError(t, pool.Close()) })
	oldDB, oldType := LOG_DB, common.LogDatabaseType()
	LOG_DB = db
	common.SetLogDatabaseType(dialect)
	initCol()
	t.Cleanup(func() {
		LOG_DB = oldDB
		common.SetLogDatabaseType(oldType)
		initCol()
	})
	if dialect == common.DatabaseTypeClickHouse {
		asr8MatrixRequireEmptyDB(t, db, "asr8qa_logs", "SELECT currentDatabase(), version()",
			"SELECT COUNT(*) FROM system.tables WHERE database = currentDatabase()")
		t.Setenv("LOG_SQL_CLICKHOUSE_TTL_DAYS", "0")
		for range 2 {
			require.NoError(t, migrateClickHouseLogDB())
		}
		return
	}
	for range 2 {
		require.NoError(t, LOG_DB.AutoMigrate(&Log{}))
	}
}

func asr8MatrixUseDB(t *testing.T, dialect common.DatabaseType, dsnEnv, name string) {
	t.Helper()
	if dialect == common.DatabaseTypeSQLite {
		t.Setenv("ASR8_MATRIX_SQLITE_PATH", filepath.Join(t.TempDir(), name+".sqlite"))
	}
	asr8MatrixConnect(t, dialect, dsnEnv, name, "")
}

func asr8MatrixConnect(t *testing.T, dialect common.DatabaseType, dsnEnv, name, workerMarker string) {
	t.Helper()
	var driver gorm.Dialector
	var identify, objects string
	switch dialect {
	case common.DatabaseTypeSQLite:
		path := os.Getenv("ASR8_MATRIX_SQLITE_PATH")
		require.True(t, filepath.IsAbs(path) && filepath.Base(path) == name+".sqlite")
		options := url.Values{
			"mode": {"rwc"}, "_pragma": {"busy_timeout(5000)"}, "_txlock": {"immediate"},
		}
		if workerMarker != "" {
			options.Set("mode", "rw") // 子进程只接入已核空且有本次标记的临时库。
			info, err := os.Lstat(path)
			require.NoError(t, err)
			require.True(t, info.Mode().IsRegular())
		} else {
			options.Add("_pragma", "journal_mode(WAL)")
		}
		// 两个进程各持一条连接。SQLite 在 BEGIN 就排队，避免读后升级写锁造成 BUSY。
		dsn := url.URL{Scheme: "file", Path: path, RawQuery: options.Encode()}
		driver = sqliteDialector{sqlite.Dialector{DSN: dsn.String()}}
		identify = "SELECT '" + name + "', sqlite_version()"
		objects = asr8MatrixSQLiteObjects
	case common.DatabaseTypeMySQL:
		dsn := os.Getenv(dsnEnv)
		require.NotEmpty(t, dsn, "设置 %s 指向空的 %s 数据库", dsnEnv, name)
		cfg, err := mysqldriver.ParseDSN(dsn)
		require.True(t, err == nil && cfg.DBName == name && cfg.Net == "tcp",
			"%s 须为指向 %s 的 MySQL TCP DSN", dsnEnv, name)
		// 仅从显式 DSN 取测试端点和模拟账号，不继承额外会话参数。
		safe := mysqldriver.NewConfig()
		safe.Net, safe.Addr, safe.DBName = "tcp", cfg.Addr, name
		safe.User, safe.Passwd = cfg.User, cfg.Passwd
		safe.ParseTime, safe.Timeout, safe.ReadTimeout, safe.WriteTimeout = true, 5*time.Second, 15*time.Second, 15*time.Second
		driver = mysqlMigrationDialector{mysql.Dialector{Config: &mysql.Config{DSN: safe.FormatDSN()}}}
		identify = "SELECT DATABASE(), VERSION()"
		objects = `SELECT
			(SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE()) +
			(SELECT COUNT(*) FROM information_schema.routines WHERE routine_schema = DATABASE()) +
			(SELECT COUNT(*) FROM information_schema.events WHERE event_schema = DATABASE())`
	case common.DatabaseTypePostgreSQL:
		dsn := os.Getenv(dsnEnv)
		require.NotEmpty(t, dsn, "设置 %s 指向空的 %s 数据库", dsnEnv, name)
		u, err := url.Parse(dsn)
		require.True(t, err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") &&
			u.Path == "/"+name && u.Hostname() != "" && !strings.ContainsAny(u.Hostname(), ",/") &&
			u.User != nil && u.User.Username() != "", "%s 须为指向 %s 的 PostgreSQL URL", dsnEnv, name)
		// pgx 会尝试读默认服务和密码文件，矩阵只用显式配置。
		t.Setenv("PGSERVICE", "")
		pass, _ := u.User.Password()
		u.User = url.UserPassword(u.User.Username(), pass)
		u.RawQuery = url.Values{
			"sslmode": {"disable"}, "passfile": {os.DevNull}, "search_path": {"public"}, "connect_timeout": {"5"},
		}.Encode()
		driver = postgresMigrationDialector{postgres.Dialector{Config: &postgres.Config{
			DSN: u.String(), PreferSimpleProtocol: true,
		}}}
		identify = "SELECT current_database(), version()"
		objects = `SELECT COUNT(*) FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname NOT IN ('pg_catalog', 'pg_toast', 'information_schema')
			  AND n.nspname !~ '^pg_(toast_)?temp_'
			  AND c.relkind IN ('r', 'p', 'v', 'm', 'f', 'S')`
	}

	db, err := gorm.Open(driver, &gorm.Config{Logger: logger.Discard, PrepareStmt: dialect != common.DatabaseTypePostgreSQL})
	require.True(t, err == nil, "无法打开 %s 隔离库，请核对测试端点和数据库权限", dialect)
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, pool.Close()) })
	if dialect == common.DatabaseTypeSQLite {
		pool.SetMaxOpenConns(1)
	} else {
		pool.SetMaxOpenConns(2)
	}

	if workerMarker == "" {
		asr8MatrixRequireEmptyDB(t, db, name, identify, objects)
	} else {
		// 只允许子进程接入本次父进程刚核空、初始化并写入一次性标记的库。
		var actual, version string
		require.NoError(t, db.Raw(identify).Row().Scan(&actual, &version))
		require.Equal(t, "asr8qa", actual)
		var marker ASRGroup
		require.NoError(t, db.Where("group_request_id=? AND owner_id=? AND state=? AND product_code=?",
			workerMarker, os.Getenv("ASR8_MATRIX_WORKER_OWNER"), "pending", "lcqa").Take(&marker).Error)
		require.Equal(t, workerMarker, marker.GroupRequestID)
		require.True(t, marker.OwnerID >= 8000 && marker.OwnerID < 9000)
		require.Equal(t, marker.OwnerID+10000, marker.TokenID)
		direct, err := directQuotaForAccount(db, marker.OwnerID, marker.TokenID)
		require.NoError(t, err)
		require.True(t, direct)
	}
	if dialect == common.DatabaseTypePostgreSQL {
		var schema string
		require.NoError(t, db.Raw("SELECT current_schema()").Row().Scan(&schema))
		require.Equal(t, "public", schema)
	}
	if dialect == common.DatabaseTypeMySQL {
		var engine string
		require.NoError(t, db.Raw("SELECT @@default_storage_engine").Row().Scan(&engine))
		require.True(t, strings.EqualFold("InnoDB", engine), "并发用例需要 InnoDB 的事务和行锁")
	}

	oldDB, oldLogDB := DB, LOG_DB
	oldType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
	oldRedis, oldBatch, oldConsume := common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled
	oldExport := common.DataExportEnabled
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(dialect, dialect)
	common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = false, false, true
	common.DataExportEnabled = true
	initCol()
	t.Cleanup(func() {
		DB, LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldType, oldLogType)
		common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled = oldRedis, oldBatch, oldConsume
		common.DataExportEnabled = oldExport
		initCol()
	})
}

func asr8MatrixRequireEmptyDB(t *testing.T, db *gorm.DB, name, identify, objects string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	version, err := asr8MatrixCheckDB(ctx, db, name, identify, objects)
	require.NoError(t, err)
	t.Logf("%s 数据库版本 %s", name, version)
}

func asr8MatrixCheckDB(ctx context.Context, db *gorm.DB, name, identify, objects string) (string, error) {
	var actual, version string
	if err := db.WithContext(ctx).Raw(identify).Row().Scan(&actual, &version); err != nil {
		return "", err
	}
	if actual != name {
		return "", fmt.Errorf("连接未选中隔离库 %s", name)
	}
	var count int64
	if err := db.WithContext(ctx).Raw(objects).Row().Scan(&count); err != nil {
		return "", err
	}
	if count != 0 {
		return "", fmt.Errorf("%s 必须是空的隔离库，测试不会清理原有对象", name)
	}
	return version, nil
}

// 仅在已经核实为空的隔离库中构造同名错误索引。每次都先确认拒绝，
// 再移除测试索引，让主库自动迁移重新建立准确的唯一约束。
func testASR8IdentityIndexes(t *testing.T) {
	const name = "idx_wischoicer_identities_user_id"
	for _, definition := range []string{
		"CREATE INDEX idx_wischoicer_identities_user_id ON wischoicer_identities(user_id)",
		"CREATE UNIQUE INDEX idx_wischoicer_identities_user_id ON wischoicer_identities(user_id,token_id)",
		"CREATE UNIQUE INDEX idx_wischoicer_identities_user_id ON wischoicer_identities(token_id)",
	} {
		require.NoError(t, DB.Migrator().DropIndex(&WischoicerIdentity{}, name))
		require.NoError(t, DB.Exec(definition).Error)
		require.ErrorContains(t, DB.AutoMigrate(&WischoicerIdentity{}), "unexpected managed identity index definition")
		require.True(t, DB.Migrator().HasIndex(&WischoicerIdentity{}, name))
		require.NoError(t, DB.Migrator().DropIndex(&WischoicerIdentity{}, name))
		require.NoError(t, DB.AutoMigrate(&WischoicerIdentity{}))
		require.True(t, DB.Migrator().HasIndex(&WischoicerIdentity{}, name))
		require.NoError(t, DB.AutoMigrate(&WischoicerIdentity{}))
	}
}

func asr8MatrixMigrate(t *testing.T) {
	t.Helper()
	require.NoError(t, migrateWischoicerIdentityCompat(DB))
	require.NoError(t, DB.AutoMigrate(&DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{}, &ASRStream{}, &ASRSegment{}, &WischoicerIdentity{}))
	require.True(t, DB.Migrator().HasColumn(&WischoicerIdentity{}, "QuotaWriteMode"))
	for _, table := range []string{"direct_quota_accounts", "direct_operations", "realtime_asr_groups", "realtime_asr_streams", "realtime_asr_segments"} {
		require.True(t, DB.Migrator().HasTable(table), "缺少 %s", table)
	}
	for _, index := range []string{"uq_direct_op", "uq_direct_request", "idx_direct_due", "idx_direct_period", "idx_direct_log"} {
		require.True(t, DB.Migrator().HasIndex(&DirectOperation{}, index), "缺少 %s", index)
	}
}

func asr8MatrixMigrateDependencies(t *testing.T) {
	t.Helper()
	asr8MatrixMigrateSharedTables(t, &WischoicerIdentity{})
}

func asr8MatrixMigrateSharedTables(t *testing.T, mapping any) {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(asr8MatrixSharedModels(mapping)...))
}

func asr8MatrixSharedModels(mapping any) []any {
	return []any{
		&User{}, &Token{}, mapping, &Channel{}, &SubscriptionPlan{}, &TokenQuotaHold{},
		&UserSubscription{}, &WischoicerRechargeCredit{}, &Log{}, &QuotaData{},
	}
}

// 共享库在新增 quota_write_mode 之前的映射结构。
type asr8MatrixPriorIdentity struct {
	CloudID   string `gorm:"type:varchar(64);primaryKey"`
	UserID    int    `gorm:"not null;uniqueIndex"`
	TokenID   int    `gorm:"not null;uniqueIndex"`
	UserGroup string `gorm:"type:varchar(64)"`
	CreatedAt int64
	RevokedAt int64 `gorm:"not null;default:0"`
}

func (asr8MatrixPriorIdentity) TableName() string { return "wischoicer_identities" }

func asr8MatrixSchema(t *testing.T) map[string][]string {
	t.Helper()
	tables, err := DB.Migrator().GetTables()
	require.NoError(t, err)
	schema := make(map[string][]string, len(tables))
	for _, table := range tables {
		columns, err := DB.Migrator().ColumnTypes(table)
		require.NoError(t, err)
		for _, column := range columns {
			schema[table] = append(schema[table], column.Name())
		}
		slices.Sort(schema[table])
	}
	return schema
}

func asr8MatrixAccount(t *testing.T, fixture, wallet, limit int) ASRConfig {
	t.Helper()
	return asr8MatrixManagedAccount(t, fixture, wallet, limit, QuotaWriteDirect)
}

func asr8MatrixManagedAccount(t *testing.T, fixture, wallet, limit int, mode string) ASRConfig {
	t.Helper()
	id := 8000 + fixture
	label := fmt.Sprintf("asr8qa-%d", id)
	user := User{Id: id, Username: label, AffCode: label, Group: "asr", Quota: wallet, Status: common.UserStatusEnabled, Role: common.RoleCommonUser, AuthVersion: 1}
	token := Token{
		Id: id + 10000, UserId: id, Key: label, Name: label, Hidden: true,
		Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: limit,
	}
	channel := Channel{Id: id + 20000, Name: label, Group: "asr", Models: asr8MatrixModel, Status: common.ChannelStatusEnabled}
	// 对照组使用共享服务的企业映射，展示分组与直接户完全相同。
	subject := fmt.Sprintf("%016x", 0x0123456789abcdef+int64(fixture))
	identity := WischoicerIdentity{
		CloudID: "e:" + subject, QuotaWriteMode: mode,
		UserID: user.Id, TokenID: token.Id, UserGroup: "asr",
	}
	if mode == QuotaWriteDirect {
		identity.CloudID = "p:lcqa:" + subject
	}
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		for _, row := range []any{&user, &token, &channel} {
			if err := tx.Create(row).Error; err != nil {
				return err
			}
		}
		if mode == "" {
			return tx.Create(&asr8MatrixPriorIdentity{
				CloudID: identity.CloudID, UserID: user.Id, TokenID: token.Id, UserGroup: user.Group,
			}).Error
		}
		if err := tx.Create(&identity).Error; err != nil {
			return err
		}
		if mode == QuotaWriteDirect {
			return tx.Create(&DirectQuotaAccount{UserID: user.Id}).Error
		}
		return nil
	}))
	if mode != "" {
		var saved WischoicerIdentity
		require.NoError(t, DB.Take(&saved, "user_id = ?", user.Id).Error)
		require.Equal(t, mode, saved.QuotaWriteMode)
		require.Equal(t, mode == QuotaWriteDirect, saved.UsesDirectQuota())
		_, _, err := saved.Resolve(DB)
		require.NoError(t, err)
		direct, err := directQuotaForAccount(DB, user.Id, token.Id)
		require.NoError(t, err)
		require.Equal(t, mode == QuotaWriteDirect, direct)
	}
	return ASRConfig{
		OwnerID: user.Id, TokenID: token.Id, ChannelID: channel.Id, GroupRequestID: common.NewRequestId(),
		ProductCode: "lcqa", Group: "asr", Model: asr8MatrixModel, PriceVersion: "asr8qa",
		Quote: asrTestQuote(asr8MatrixSecondQuota), QuotaPerSecond: asr8MatrixSecondQuota, UnitSamples: asr8MatrixUnitSamples,
	}
}

func asr8MatrixIntent(id string) asrlive.Open {
	return asrlive.Open{
		OperationID: "op-" + id, RunID: "run-" + id, Epoch: 1, Sources: []string{"host", "guest"},
		Model: asr8MatrixModel, Format: "pcm", SampleRate: 16000, Channels: 1,
	}
}

func asr8MatrixOpen(t *testing.T, cfg ASRConfig) (*ASRStore, []asrlive.Stream) {
	t.Helper()
	store := NewASRStore(cfg)
	require.NoError(t, store.Begin(t.Context()))
	opened, err := store.Open(t.Context(), asr8MatrixIntent("asr8qa"))
	require.NoError(t, err)
	require.Len(t, opened, 2)
	assert.NotEmpty(t, opened[0].RequestID)
	assert.NotEmpty(t, opened[1].RequestID)
	assert.NotEqual(t, opened[0].RequestID, opened[1].RequestID)
	assert.ElementsMatch(t, []string{"host", "guest"}, []string{opened[0].Source, opened[1].Source})
	return store, opened
}

type asr8MatrixOwner struct {
	user     User
	token    Token
	channel  Channel
	identity WischoicerIdentity
}

func asr8MatrixReadOwner(t *testing.T, cfg ASRConfig) (rows asr8MatrixOwner) {
	t.Helper()
	require.NoError(t, DB.First(&rows.user, cfg.OwnerID).Error)
	require.NoError(t, DB.First(&rows.token, cfg.TokenID).Error)
	require.NoError(t, DB.First(&rows.channel, cfg.ChannelID).Error)
	require.NoError(t, DB.Take(&rows.identity, "user_id = ?", cfg.OwnerID).Error)
	return rows
}

func asr8MatrixAssertRemaining(t *testing.T, cfg ASRConfig, wallet, token int) {
	t.Helper()
	rows := asr8MatrixReadOwner(t, cfg)
	assert.Equal(t, wallet, rows.user.Quota)
	assert.Equal(t, token, rows.token.RemainQuota)
}

type asr8MatrixLedger struct {
	group    ASRGroup
	streams  []ASRStream
	segments []ASRSegment
}

func asr8MatrixReadLedger(t *testing.T, cfg ASRConfig) (ledger asr8MatrixLedger) {
	t.Helper()
	require.NoError(t, DB.Take(&ledger.group, "group_request_id = ?", cfg.GroupRequestID).Error)
	require.NoError(t, DB.Where("group_id = ?", ledger.group.ID).Order("id").Find(&ledger.streams).Error)
	streams := DB.Model(&ASRStream{}).Select("id").Where("group_id = ?", ledger.group.ID)
	require.NoError(t, DB.Where("stream_id IN (?)", streams).Order("id").Find(&ledger.segments).Error)
	return ledger
}

type asr8MatrixIndex struct {
	table   string
	columns []string
	unique  bool
}

func asr8MatrixIndexSnapshot(t *testing.T, models ...any) []asr8MatrixIndex {
	t.Helper()
	var snapshot []asr8MatrixIndex
	for _, model := range models {
		indexes, err := DB.Migrator().GetIndexes(model)
		require.NoError(t, err)
		for _, index := range indexes {
			unique, _ := index.Unique()
			columns := index.Columns()
			// PostgreSQL 驱动按属性集合返回列，无序，约束另以真实冲突写入验证。
			if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
				slices.Sort(columns)
			}
			snapshot = append(snapshot, asr8MatrixIndex{table: index.Table(), columns: columns, unique: unique})
		}
	}
	return snapshot
}

func asr8MatrixUseRedis(t *testing.T) {
	t.Helper()
	asr8MatrixConnectRedis(t, "")
}

func asr8MatrixConnectRedis(t *testing.T, marker string) {
	t.Helper()
	addr := os.Getenv("ASR8_MATRIX_REDIS_ADDR")
	external := addr != ""
	if external {
		host, port, err := net.SplitHostPort(addr)
		require.True(t, err == nil && host != "" && port != "", "ASR8_MATRIX_REDIS_ADDR 须为独立 Redis 的 host:port")
	} else {
		addr = miniredis.RunT(t).Addr()
		t.Log("Redis 使用本机 miniredis")
	}
	client := redis.NewClient(&redis.Options{Addr: addr, DialTimeout: 3 * time.Second})
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if marker != "" {
		value, err := client.Get(ctx, "asr8qa:worker:"+marker).Result()
		require.NoError(t, err)
		require.Equal(t, marker, value, "子进程只能接入父进程已验证的专用 Redis")
	} else if external {
		info, err := client.Info(ctx, "keyspace").Result()
		require.NoError(t, err)
		require.Equal(t, "# Keyspace", strings.TrimSpace(info), "Redis 必须是专用空实例")
		info, err = client.Info(ctx, "server").Result()
		require.NoError(t, err)
		for line := range strings.SplitSeq(info, "\n") {
			if version, ok := strings.CutPrefix(line, "redis_version:"); ok {
				t.Logf("Redis 版本 %s", strings.TrimSpace(version))
				break
			}
		}
	}
	// 测试进程默认各自随机生成缓存签名材料。仅为合成数据指定同一个测试值。
	oldRedis, oldClient, oldKey := common.RedisEnabled, common.RDB, common.CryptoSecret
	oldFrequency := common.SyncFrequency
	common.SyncFrequency = 60
	common.CryptoSecret = "asr8qa-shared-synthetic-cache"
	common.RedisEnabled, common.RDB = true, client
	t.Cleanup(func() {
		common.RedisEnabled, common.RDB = oldRedis, oldClient
		common.SyncFrequency = oldFrequency
		common.CryptoSecret = oldKey
	})
}

func asr8MatrixPrimeCache(t *testing.T, cfg ASRConfig, staleDelta int) {
	t.Helper()
	rows := asr8MatrixReadOwner(t, cfg)
	rows.user.Quota += staleDelta
	rows.token.RemainQuota += staleDelta
	require.NoError(t, populateUserCache(rows.user))
	initialized, err := cacheInitToken(rows.token)
	require.NoError(t, err)
	require.Equal(t, 1, initialized)
	user, err := cacheGetUserBase(cfg.OwnerID)
	require.NoError(t, err)
	token, err := cacheGetTokenByKey(rows.token.Key)
	require.NoError(t, err)
	require.True(t, token.Hidden, "托管令牌从缓存读回时必须保留隐藏标记")
	require.Empty(t, token.Group)
	assert.Equal(t, rows.user.Quota, user.Quota)
	assert.Equal(t, rows.token.RemainQuota, token.RemainQuota)
}

type asr8MatrixContenderKey struct{}

type asr8MatrixContender struct {
	seen bool
}

func asr8MatrixRaceTransactions(t *testing.T, left, right func(context.Context) error) (error, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const callback = "asr8qa:concurrent_connections"
	reached := make(chan int64, 2)
	proceed := make(chan struct{})
	backend := "SELECT CONNECTION_ID()"
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		backend = "SELECT pg_backend_pid()"
	}
	queries := DB.Callback().Query()
	require.NoError(t, queries.Before("gorm:query").Register(callback, func(db *gorm.DB) {
		contender, _ := db.Statement.Context.Value(asr8MatrixContenderKey{}).(*asr8MatrixContender)
		tx, ok := db.Statement.ConnPool.(gorm.Tx)
		if contender == nil || contender.seen || !ok {
			return
		}
		contender.seen = true
		var id int64
		if err := tx.QueryRowContext(ctx, backend).Scan(&id); err != nil {
			db.AddError(err)
			return
		}
		reached <- id
		select {
		case <-proceed:
		case <-ctx.Done():
			db.AddError(ctx.Err())
		}
	}))
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
		assert.NoError(t, queries.Remove(callback))
	}()

	type result struct {
		slot int
		err  error
	}
	finished := make(chan result, 2)
	for slot, fn := range []func(context.Context) error{left, right} {
		wg.Go(func() {
			child := context.WithValue(ctx, asr8MatrixContenderKey{}, &asr8MatrixContender{})
			finished <- result{slot, fn(child)}
		})
	}
	var ids [2]int64
	for i := range ids {
		select {
		case ids[i] = <-reached:
		case early := <-finished:
			require.FailNowf(t, "事务提前返回", "事务 %d 未到达并发读屏障即返回，错误 %v", early.slot, early.err)
		case <-ctx.Done():
			require.FailNow(t, "等待两条数据库连接进入并发事务超时")
		}
	}
	require.NotEqual(t, ids[0], ids[1], "两个事务必须占用不同数据库连接")
	t.Logf("并发事务连接 %d 和 %d", ids[0], ids[1])
	close(proceed)
	var results [2]error
	for range results {
		select {
		case v := <-finished:
			results[v.slot] = v.err
		case <-ctx.Done():
			require.FailNow(t, "等待并发事务结束超时")
		}
	}
	return results[0], results[1]
}

func asr8MatrixTimedWrites(t *testing.T) {
	const n = 100
	cfg := asr8MatrixAccount(t, 11, 100000, 100000)
	st, _ := asr8MatrixOpen(t, cfg)
	ctx := t.Context()
	grant, err := asrActivateFixture(ctx, st)
	require.NoError(t, err)
	latencies := make([]time.Duration, 0, n)
	var sent map[string]int64
	for i := int64(1); i <= n; i++ {
		sent = map[string]int64{"host": i * 12800, "guest": i * 12800}
		start := time.Now()
		if i%2 == 0 {
			grant, err = st.Grant(ctx, grant.GrantSeq, sent)
		} else {
			err = st.Checkpoint(ctx, sent)
		}
		require.NoError(t, err)
		latencies = append(latencies, time.Since(start))
	}
	require.NoError(t, st.Close(ctx, sent, "STOPPED"))
	asr8MatrixAssertRemaining(t, cfg, 82400, 82400)
	slices.Sort(latencies)
	t.Logf("100 serial accounting transactions (50 checkpoints, 50 renewals), p50=%s p95=%s max=%s", latencies[49], latencies[94], latencies[99])
}

// 比较同一个账户上，存量普通预扣在转写前、转写写账中和结束后的等待时间。
// 只计本机私网数据库调用；没有实际模型、HTTP 或生产吞吐结论。
func asr8MatrixMixed(t *testing.T) {
	const n = 100
	cfg := asr8MatrixAccount(t, 12, 100000, 100000)
	ctx := t.Context()
	type sample struct {
		elapsed time.Duration
		err     error
	}
	ordinary := func() sample {
		start := time.Now()
		ok, err := TryReserveUserQuota(cfg.OwnerID, 1)
		if err == nil && !ok {
			err = ErrASRCredits
		}
		return sample{time.Since(start), err}
	}
	measure := func(name string, st *ASRStore) {
		elapsed := make([]time.Duration, 0, n)
		var pool []sample
		if st == nil {
			for range n {
				pool = append(pool, ordinary())
			}
		} else {
			var err error
			g, err := asrActivateFixture(ctx, st)
			require.NoError(t, err)
			var sent map[string]int64
			for i := int64(1); i <= n; i++ {
				result := make(chan sample, 1)
				go func() { result <- ordinary() }()
				sent = map[string]int64{"host": i * 12800, "guest": i * 12800}
				if i%2 == 0 {
					g, err = st.Grant(ctx, g.GrantSeq, sent)
				} else {
					err = st.Checkpoint(ctx, sent)
				}
				pool = append(pool, <-result)
				require.NoError(t, err)
			}
			require.NoError(t, st.Close(ctx, sent, "STOPPED"))
		}
		for _, r := range pool {
			require.NoError(t, r.err)
			elapsed = append(elapsed, r.elapsed)
		}
		slices.Sort(elapsed)
		t.Logf("legacy wallet %s ok=%d p50=%s p95=%s p99=%s max=%s", name, n, elapsed[49], elapsed[94], elapsed[98], elapsed[99])
	}
	measure("before", nil)
	st, _ := asr8MatrixOpen(t, cfg)
	measure("competing", st)
	measure("after", nil)
	asr8MatrixAssertRemaining(t, cfg, 82100, 82400)

	// 时段切换前已预占的余额在来源不变时仍能结清。
	cfg = asr8MatrixAccount(t, 13, 1100, 1100)
	st, _ = asr8MatrixOpen(t, cfg)
	_, err := asrActivateFixture(ctx, st)
	require.NoError(t, err)
	var g ASRGroup
	require.NoError(t, DB.Where("group_request_id=?", cfg.GroupRequestID).Take(&g).Error)
	require.NoError(t, DB.Model(&ASRSegment{}).Where("stream_id IN (?)", DB.Model(&ASRStream{}).Select("id").Where("group_id=?", g.ID)).Update("hour_start", g.CreatedAt/asrHour*asrHour-asrHour).Error)
	require.NoError(t, st.BeginHour(ctx, map[string]int64{"host": 640, "guest": 0}))
	require.NoError(t, st.Close(ctx, map[string]int64{"host": 1600, "guest": 1600}, "STOPPED"))
	asr8MatrixAssertRemaining(t, cfg, 880, 880)
}

func asr8MatrixAdminReset(t *testing.T) {
	cfg := asr8MatrixAccount(t, 15, 0, 1100)
	st, _ := asr8MatrixOpen(t, cfg)
	now := GetDBTimestamp()
	plan := SubscriptionPlan{Id: 9322, Title: "asr8qa", DurationUnit: SubscriptionDurationMonth, DurationValue: 1, TotalAmount: asr8MatrixJointQuota, QuotaResetPeriod: SubscriptionResetNever}
	require.NoError(t, DB.Create(&plan).Error)
	sub := UserSubscription{UserId: cfg.OwnerID, PlanId: plan.Id, AmountTotal: asr8MatrixJointQuota, StartTime: now - 60, EndTime: now + 3600, Status: "active"}
	require.NoError(t, DB.Create(&sub).Error)
	reset := func(ctx context.Context) error {
		return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			// 先读取套餐以复现 MySQL 可重复读下可能存在的旧快照。
			var p SubscriptionPlan
			if err := tx.First(&p, plan.Id).Error; err != nil {
				return err
			}
			_, err := adminResetUserSubscriptionsByPlanTx(tx, cfg.OwnerID, &p, now, false)
			return err
		})
	}
	// 并发先重置再预占，或先预占再拒绝重置。两种顺序都应保留双路各一秒。
	reserveErr, resetErr := asr8MatrixRaceTransactions(t, st.Prepare, reset)
	require.NoError(t, reserveErr)
	if resetErr != nil {
		require.ErrorContains(t, resetErr, "End the live transcription")
	}
	require.EqualValues(t, asr8MatrixJointQuota, getSubscriptionResetSub(t, sub.Id).AmountUsed)
	require.ErrorContains(t, reset(t.Context()), "End the live transcription")
	require.EqualValues(t, asr8MatrixJointQuota, getSubscriptionResetSub(t, sub.Id).AmountUsed)
	closeErr, resetErr := asr8MatrixRaceTransactions(t, func(ctx context.Context) error { return st.Close(ctx, nil, "STOPPED") }, reset)
	require.NoError(t, closeErr)
	if resetErr != nil {
		require.ErrorContains(t, resetErr, "End the live transcription")
	}
	require.Zero(t, getSubscriptionResetSub(t, sub.Id).AmountUsed)
	require.NoError(t, reset(t.Context()))
	asr8MatrixAssertRemaining(t, cfg, 0, 1100)
}
