//go:build integration

// This file is compiled ONLY with `go test -tags integration ./...`. The
// default `go test ./...` (and `go build ./...`) never compiles it, so the
// testcontainers-go dependency does not affect local dev or the existing
// pr-check gate.
//
// Why this exists (第九轮 codex review P1-3 "资金正确性 CI/E2E 仍无一次真实绿色执行证据"):
// the wischoicer feature's money-critical invariants — reserve/release/credit
// idempotency, per-user quota capacity row lock, Epay atomic credit, int32
// hard-cap rollback — are exercised on in-memory SQLite by model/*_test.go.
// SQLite serializes every connection on a single write lock, so SELECT ... FOR
// UPDATE is a no-op (lockForUpdate skips the clause entirely), InnoDB record
// locks never engage, and the int column has no 32-bit boundary. SQLite green-lit
// the dual-prepay / capacity-oversell / overflow paths that the review flagged.
// setupWischoicerIntegrationDB lifts those scenarios onto real MySQL/PostgreSQL
// so FOR UPDATE, row locks, unique indexes and the int32 column width are
// actually exercised.
//
// Fail-closed (R9 P1-3): any container/connection failure is fatal (t.Fatalf),
// never skipped — a green `go test -tags integration ./model/...` must prove
// the DB semantics ran, not mask an unavailable Docker daemon as a pass. CI
// invokes the tag explicitly via .github/workflows/integration.yml.
package model

import (
	"context"
	"os"
	"testing"
	"time"

	"fmt"
	"net/url"

	"github.com/QuantumNous/new-api/common"
	mysqldriver "github.com/go-sql-driver/mysql"

	tcmysql "github.com/testcontainers/testcontainers-go/modules/mysql"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	gormmysql "gorm.io/driver/mysql"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	// wisIntegrationMySQLImage matches the InnoDB semantics (FOR UPDATE, record
	// locks, error 1213 deadlock retry, strict int out-of-range) the integration
	// suite exists to prove.
	wisIntegrationMySQLImage    = "mysql:8.0"
	wisIntegrationPostgresImage = "postgres:16-alpine"

	// wisIntegrationStartup gives testcontainers enough room to pull the image on
	// a cold CI cache before the wait-strategy declares the container ready.
	wisIntegrationStartup = 3 * time.Minute
)

// setupWischoicerIntegrationDB starts a disposable MySQL or PostgreSQL
// testcontainer, migrates the tables the wischoicer feature touches, points the
// package-global DB at it, and switches common.MainDatabaseType so lockForUpdate emits real FOR UPDATE and
// UsingMainDatabase(SQLite) returns false. Cleanup restores the prior (SQLite)
// DB and type so non-integration tests are unaffected, then terminates the
// container.
//
// The existing TestMain (task_cas_test.go) opens an in-memory SQLite DB and
// remains active for the whole test binary; each integration test overrides the
// global for its own lifetime. Tests in this file must NOT call t.Parallel — DB
// is a process-wide global and concurrent swaps would clobber each other. Go
// runs tests sequentially within a package by default, which is sufficient.
func setupWischoicerIntegrationDB(t *testing.T) {
	t.Helper()
	startCtx, cancel := context.WithTimeout(context.Background(), wisIntegrationStartup)
	defer cancel()

	database := os.Getenv("WIS_INTEGRATION_DATABASE")
	if database == "" {
		database = string(common.DatabaseTypeMySQL)
	}
	var (
		dialector    gorm.Dialector
		db           *gorm.DB
		databaseType common.DatabaseType
		terminate    func(context.Context) error
	)
	// 外部数据库：本机没有 Docker 时，用 WIS_INTEGRATION_MYSQL_DSN / WIS_INTEGRATION_POSTGRES_DSN
	// 指向一个 MySQL / PostgreSQL 实例，跑同一套集成测试。DSN 只用来连到实例，夹具在里面
	// 另建一个随机命名的库或 schema，并且只清理自己建的那一个——DSN 所指库里的既有数据不会被碰。
	switch database {
	case string(common.DatabaseTypeMySQL):
		databaseType = common.DatabaseTypeMySQL
		if dsn := os.Getenv("WIS_INTEGRATION_MYSQL_DSN"); dsn != "" {
			db = openExternalMySQLWischoicerIntegrationDB(t, dsn)
			break
		}
		container, err := tcmysql.Run(startCtx, wisIntegrationMySQLImage, tcmysql.WithDatabase("newapi_test"))
		if err != nil {
			t.Fatalf("mysql testcontainer unavailable (integration gate is fail-closed): %v", err)
		}
		dsn, err := container.ConnectionString(startCtx, "parseTime=true", "loc=UTC")
		if err != nil {
			t.Fatalf("mysql testcontainer connection string: %v", err)
		}
		// 与正式启动相同，重复建表时核对托管表真实的唯一索引。
		dialector = mysqlMigrationDialector{gormmysql.Dialector{Config: &gormmysql.Config{DSN: dsn}}}
		terminate = func(ctx context.Context) error { return container.Terminate(ctx) }
	case string(common.DatabaseTypePostgreSQL):
		databaseType = common.DatabaseTypePostgreSQL
		if dsn := os.Getenv("WIS_INTEGRATION_POSTGRES_DSN"); dsn != "" {
			db = openExternalPostgresWischoicerIntegrationDB(t, dsn)
			break
		}
		container, err := tcpostgres.Run(startCtx, wisIntegrationPostgresImage,
			tcpostgres.WithDatabase("newapi_test"),
			tcpostgres.WithUsername("newapi"),
			tcpostgres.WithPassword("newapi_test"),
			// PostgreSQL initializes a temporary cluster and restarts once before
			// it is ready for client connections. Run does not install a wait
			// strategy by default, so opening GORM immediately can race that
			// restart and fail with connection reset by peer. The module's basic
			// strategy waits for both readiness log entries and the mapped port.
			tcpostgres.BasicWaitStrategies(),
		)
		if err != nil {
			t.Fatalf("postgres testcontainer unavailable (integration gate is fail-closed): %v", err)
		}
		dsn, err := container.ConnectionString(startCtx, "sslmode=disable")
		if err != nil {
			t.Fatalf("postgres testcontainer connection string: %v", err)
		}
		dialector = gormpostgres.Open(dsn)
		terminate = func(ctx context.Context) error { return container.Terminate(ctx) }
	default:
		t.Fatalf("unsupported WIS_INTEGRATION_DATABASE=%q; want mysql or postgres", database)
	}

	if db == nil {
		opened, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		if err != nil {
			t.Fatalf("open %s gorm: %v", database, err)
		}
		db = opened
	}

	// Migrate only the tables the wischoicer capacity/credit/Epay paths touch.
	// AutoMigrate respects each model's gorm tags (type:int for the 32-bit quota
	// column, uniqueIndex on order_no / trade_no / external_transaction_id).
	if err := db.AutoMigrate(wischoicerIntegrationModels...); err != nil {
		t.Fatalf("auto-migrate %s schema: %v", database, err)
	}

	prevDB, prevLogDB := DB, LOG_DB
	prevType := common.MainDatabaseType()
	prevLogType := common.LogDatabaseType()
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(databaseType, databaseType)
	// 库型切换后刷新保留字列的方言引号（commonGroupCol / commonKeyCol——
	// SQLite 初始化成反引号，PostgreSQL 里是语法错误），清理时一并恢复。
	initCol()

	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevType, prevLogType)
		initCol()
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
		// Terminate with a fresh context: the startup ctx above is already
		// cancelled, and container shutdown must not be bounded by it.
		if terminate == nil {
			return
		}
		termCtx, termCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer termCancel()
		_ = terminate(termCtx)
	})
}

func openGormSilently(dialector gorm.Dialector) (*gorm.DB, error) {
	return gorm.Open(dialector, &gorm.Config{Logger: logger.Discard})
}

// openExternalMySQLWischoicerIntegrationDB 在 DSN 所指的 MySQL 实例上新建一个一次性测试库，
// 返回指向它的连接。账号需要建库权限，拿不到就判失败。建库成功后立刻登记清理，之后的任何
// 失败都会把这个库删掉。
func openExternalMySQLWischoicerIntegrationDB(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	cfg, err := mysqldriver.ParseDSN(dsn)
	if err != nil {
		t.Fatalf("parse WIS_INTEGRATION_MYSQL_DSN: %v", err)
	}
	cfg.DBName = ""
	admin, err := openGormSilently(gormmysql.Open(cfg.FormatDSN()))
	if err != nil {
		t.Fatalf("connect to the MySQL instance given by WIS_INTEGRATION_MYSQL_DSN: %v", err)
	}
	t.Cleanup(func() { closeSilently(admin) })
	name := fmt.Sprintf("wis_it_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE DATABASE `" + name + "`").Error; err != nil {
		t.Fatalf("create an isolated test database on the MySQL instance (the account needs CREATE): %v", err)
	}
	t.Cleanup(func() {
		if err := admin.Exec("DROP DATABASE `" + name + "`").Error; err != nil {
			t.Errorf("drop the isolated test database %s: %v", name, err)
		}
	})
	cfg.DBName = name
	db, err := openGormSilently(mysqlMigrationDialector{gormmysql.Dialector{Config: &gormmysql.Config{DSN: cfg.FormatDSN()}}})
	if err != nil {
		t.Fatalf("open the isolated test database on MySQL: %v", err)
	}
	t.Cleanup(func() { closeSilently(db) })
	return db
}

// openExternalPostgresWischoicerIntegrationDB 在 DSN 所指的 PostgreSQL 库里新建一个一次性
// schema，并让测试连接的 search_path 只指向它。账号需要在该库建 schema 的权限。
// 只接受 URL 形式的 DSN：search_path 是在解析后的 URL 上整体替换的，DSN 里原有的
// search_path 不会盖过它（pgx 对重复参数取第一个值，直接往字符串后面接是错的）。
func openExternalPostgresWischoicerIntegrationDB(t *testing.T, dsn string) *gorm.DB {
	t.Helper()
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		// 不回显解析错误：url.Parse 的错误文本可能带着原始连接串（含凭据）。
		t.Fatalf("WIS_INTEGRATION_POSTGRES_DSN must be a postgres:// or postgresql:// URL; " +
			"keyword/value DSNs are not supported for external integration runs and a malformed URL is not echoed")
	}
	admin, err := openGormSilently(gormpostgres.Open(dsn))
	if err != nil {
		t.Fatalf("connect to the PostgreSQL instance given by WIS_INTEGRATION_POSTGRES_DSN: %v", err)
	}
	t.Cleanup(func() { closeSilently(admin) })
	name := fmt.Sprintf("wis_it_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE SCHEMA " + name).Error; err != nil {
		t.Fatalf("create an isolated test schema on the PostgreSQL database (the account needs CREATE): %v", err)
	}
	t.Cleanup(func() {
		if err := admin.Exec("DROP SCHEMA " + name + " CASCADE").Error; err != nil {
			t.Errorf("drop the isolated test schema %s: %v", name, err)
		}
	})
	query := parsed.Query()
	query.Set("search_path", name)
	parsed.RawQuery = query.Encode()
	db, err := openGormSilently(gormpostgres.Open(parsed.String()))
	if err != nil {
		t.Fatalf("open the isolated test schema on PostgreSQL: %v", err)
	}
	t.Cleanup(func() { closeSilently(db) })
	// 在碰任何表之前先确认连接确实落在刚建的 schema 里，否则宁可判失败也不往原 schema 里写。
	var current string
	if err := db.Raw("SELECT current_schema()").Scan(&current).Error; err != nil {
		t.Fatalf("resolve current_schema() on the isolated PostgreSQL connection: %v", err)
	}
	if current != name {
		t.Fatalf("the isolated PostgreSQL connection resolved to schema %q, want %q", current, name)
	}
	return db
}

func closeSilently(db *gorm.DB) {
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
}

// wischoicerIntegrationModels 是集成夹具在每个数据库上建的表。
// Token, UserSubscription, SubscriptionPlan back the §5.5/§5.6 image-task billing
// aggregate funding matrix: token deduction + funding source choice requires these
// tables on every database. The default subscription_first path queries
// user_subscriptions, so the integration DB must migrate these for the concurrency matrix.
// TokenQuotaAdjustment 是令牌幂等调额流水，TokenQuotaHold 是在途预占，随 Token 一起建。
var wischoicerIntegrationModels = []any{
	&WischoicerIdentity{}, &WischoicerIdentityTransition{}, &WischoicerWalletConsent{}, &DirectQuotaAccount{}, &DirectOperation{}, &ASRGroup{},
	&User{},
	&TopUp{},
	&WischoicerRechargeCredit{},
	&EpayPaymentAnomaly{},
	&Channel{},
	&ImageTaskExecution{},
	&TaskBillingLedger{},
	&ChannelRevision{},
	&Task{},
	&Token{},
	&TokenQuotaAdjustment{},
	&TokenQuotaHold{},
	&Log{},
	&UserSubscription{},
	&SubscriptionPlan{},
}
