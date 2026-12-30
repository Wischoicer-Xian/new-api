//go:build asr8matrix

package model

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
	"gorm.io/gorm/migrator"
)

const (
	directOperationMatrixDB     = "asr8qa"
	directOperationMatrixModel  = "matrix-answer"
	directOperationMatrixExit   = 74
	directOperationMatrixHold   = 60
	directOperationMatrixActual = 23
	directOperationMatrixBudget = 120
)

// TestASR8DirectOperationMatrix 使用 ASR8_MATRIX_DATABASE 和 ASR8_MATRIX_DSN。
// MySQL、PostgreSQL 每轮使用单独的空 asr8qa 库。SQLite 使用独立临时文件。
// ASR8_MATRIX_REDIS_ADDR 可指定本机专用空 Redis。默认使用 miniredis。
// 只有 ASR8_OPERATION_LOAD=1 才运行约 20 秒的混合负载。
func TestASR8DirectOperationMatrix(t *testing.T) {
	dialect := common.DatabaseType(os.Getenv("ASR8_MATRIX_DATABASE"))
	if dialect == "" {
		t.Skip("显式设置 ASR8_MATRIX_DATABASE=sqlite|mysql|postgres 后运行")
	}
	directOperationMatrixRequireLocalDB(t, dialect)
	t.Setenv("WISCHOICER_DIRECT_QUOTA_PRODUCT_CODES", "")
	t.Setenv("WISCHOICER_REALTIME_ASR_CONFIG", "")
	asr8MatrixUseDB(t, dialect, "ASR8_MATRIX_DSN", directOperationMatrixDB)
	asr8MatrixMigrate(t)
	asr8MatrixMigrateDependencies(t)
	for range 2 {
		require.NoError(t, DB.AutoMigrate(&DirectOperation{}))
	}

	t.Run("RequestIndex_RestoresUniquenessAfterRestart", testDirectOperationRequestIndex)
	t.Run("ProcessExit_RecoversCommittedStatesOnce", func(t *testing.T) {
		testDirectOperationProcessExit(t, dialect, 0)
	})
	t.Run("ConcurrentDuplicate_OnlyOneReservation", testDirectOperationDuplicate)
	t.Run("AnswerAndASR_OnlyOneJointReservation", func(t *testing.T) {
		testDirectOperationCompetesWithASR(t, 20)
	})
	t.Run("Redis", func(t *testing.T) {
		directOperationMatrixUseRedis(t, "")
		oldBatch := common.BatchUpdateEnabled
		common.BatchUpdateEnabled = true
		t.Cleanup(func() { common.BatchUpdateEnabled = oldBatch })
		t.Run("ProcessExit_RecoversCommittedStatesOnce", func(t *testing.T) {
			testDirectOperationProcessExit(t, dialect, 40)
		})
		t.Run("AnswerAndASR_OnlyOneJointReservation", func(t *testing.T) {
			testDirectOperationCompetesWithASR(t, 50)
		})
		t.Run("StaleCache_CannotFundReservation", testDirectOperationStaleCache)
		t.Run("AccountIsolation_OnlyInheritedAccountUsesBatch", testDirectOperationAccountIsolation)
		t.Run("MixedLoad", testDirectOperationMixedLoad)
		t.Run("CompetingReview_OnlyOneOutcome", testDirectReviewRace)
		t.Run("SubscriptionChange_DoesNotMoveMoney", testDirectOperationRollover)
		t.Run("HiddenUser_NotDirect", testDirectOperationHiddenUser)
		t.Run("HardDelete_RequiresFinalReceiptAndLogs", testDirectOperationASRDelete)
	})
}

// 离线时用同一 SQLite 测试库的真实索引元数据模拟 MySQL 目录返回值。
// 仅替换目录查询，检查字段和拒绝异常仍由生产迁移器执行。
type directOperationSQLiteCatalog struct{ gorm.ConnPool }

func (c directOperationSQLiteCatalog) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "information_schema.statistics") {
		query = `SELECT p.name AS column_name, 1 - i."unique" AS non_unique, i.partial AS partial
			FROM pragma_index_list(?) AS i JOIN pragma_index_info(i.name) AS p
			WHERE i.name = ? ORDER BY p.seqno`
	}
	return c.ConnPool.QueryContext(ctx, query, args...)
}

func migrateDirectOperationMatrixIndex(t *testing.T) error {
	t.Helper()
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		db := DB.WithContext(t.Context())
		db.Statement.ConnPool = directOperationSQLiteCatalog{db.Statement.ConnPool}
		stmt := &gorm.Statement{DB: db}
		require.NoError(t, stmt.Parse(&DirectOperation{}))
		field := stmt.Schema.LookUpField("RequestID")
		require.NotNil(t, field)
		if err := (mysqlMigrationDialector{}).Migrator(db).MigrateColumnUnique(&DirectOperation{}, field, migrator.ColumnType{}); err != nil {
			return err
		}
	}
	return DB.AutoMigrate(&DirectOperation{})
}

// 在本轮核空的同一个库里保留一笔原单，验证索引异常不会被重启静默放行。
func testDirectOperationRequestIndex(t *testing.T) {
	const name = "uq_direct_request"
	row := DirectOperation{UserID: 51, TokenID: 52, OperationID: "fixture-first", RequestID: "fixture-request-index", State: DirectSettled}
	require.NoError(t, DB.Create(&row).Error)
	// PostgreSQL 沿用原生迁移，只验证缺失索引的重建。
	definitions := []string{""}
	if common.UsingMainDatabase(common.DatabaseTypeMySQL) || common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		definitions = []string{
			"CREATE INDEX uq_direct_request ON direct_operations(request_id)",
			"CREATE UNIQUE INDEX uq_direct_request ON direct_operations(request_id, token_id)",
			"CREATE UNIQUE INDEX uq_direct_request ON direct_operations(funding)",
		}
		if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
			definitions = append(definitions, "CREATE UNIQUE INDEX uq_direct_request ON direct_operations(request_id(16))")
		} else {
			// SQLite 没有前缀索引，仅用条件索引模拟目录中的部分索引标记。
			definitions = append(definitions, "CREATE UNIQUE INDEX uq_direct_request ON direct_operations(request_id) WHERE request_id <> ''")
		}
	}
	for _, definition := range definitions {
		require.NoError(t, DB.Migrator().DropIndex(&DirectOperation{}, name))
		if definition != "" {
			require.NoError(t, DB.Exec(definition).Error)
			require.ErrorContains(t, migrateDirectOperationMatrixIndex(t), "unexpected direct operation index definition: "+name, definition)
			require.True(t, DB.Migrator().HasIndex(&DirectOperation{}, name), "拒绝后必须保留错误索引供核查")
			require.NoError(t, DB.Migrator().DropIndex(&DirectOperation{}, name))
		}
		for range 2 {
			require.NoError(t, migrateDirectOperationMatrixIndex(t))
			require.True(t, DB.Migrator().HasIndex(&DirectOperation{}, name))
		}
		require.Equal(t, row, directOperationMatrixRead(t, row.RequestID))
		// 用户和操作号都不同，只让请求号冲突，避免复合唯一键掩盖问题。
		duplicate := DirectOperation{UserID: 53, TokenID: 54, OperationID: "fixture-other", RequestID: row.RequestID, State: DirectSettled}
		err := DB.Create(&duplicate).Error
		require.True(t, isWischoicerDuplicateKeyErr(err), "重建后同请求号必须被拒绝，实际错误为 %v", err)
	}
}

func directOperationMatrixRequireLocalDB(t *testing.T, dialect common.DatabaseType) {
	t.Helper()
	dsn := os.Getenv("ASR8_MATRIX_DSN")
	switch dialect {
	case common.DatabaseTypeSQLite:
		return
	case common.DatabaseTypeMySQL:
		cfg, err := mysqldriver.ParseDSN(dsn)
		require.True(t, err == nil && cfg.Net == "tcp" && cfg.DBName == directOperationMatrixDB &&
			directOperationMatrixLoopback(cfg.Addr), "MySQL 仅接受指向空 asr8qa 的本机测试 DSN")
	case common.DatabaseTypePostgreSQL:
		u, err := url.Parse(dsn)
		require.True(t, err == nil && (u.Scheme == "postgres" || u.Scheme == "postgresql") &&
			u.Path == "/"+directOperationMatrixDB && u.User != nil && u.User.Username() != "" &&
			directOperationMatrixLoopback(u.Host), "PostgreSQL 仅接受指向空 asr8qa 的本机测试 URL")
		// 避免驱动从调用进程的 PostgreSQL 环境补取密码或服务文件。
		t.Setenv("PGPASSWORD", "")
		t.Setenv("PGSERVICE", "")
	default:
		require.FailNow(t, "ASR8_MATRIX_DATABASE 仅支持 sqlite、mysql、postgres")
	}
}

func directOperationMatrixLoopback(addr string) bool {
	endpoint, err := netip.ParseAddrPort(addr)
	return err == nil && endpoint.Port() != 0 && endpoint.Addr().IsLoopback()
}

func directOperationMatrixUseRedis(t *testing.T, marker string) {
	t.Helper()
	addr := os.Getenv("ASR8_MATRIX_REDIS_ADDR")
	if addr == "" {
		require.Empty(t, marker, "恢复进程必须接入父进程的 Redis")
		addr = miniredis.RunT(t).Addr()
		t.Log("Redis 使用本机 miniredis")
	}
	require.True(t, directOperationMatrixLoopback(addr), "Redis 仅允许本机测试端口")
	client := redis.NewClient(&redis.Options{Addr: addr, DialTimeout: 3 * time.Second})
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// 仅为虚构缓存生成本轮共享种子。子进程核对一次性标记后使用同一份种子。
	seed := rand.Text()
	if marker != "" {
		value, err := client.Get(ctx, "asr8qa:operation-worker:"+marker).Result()
		require.NoError(t, err)
		require.Equal(t, marker, value)
		seed = os.Getenv("ASR8_OPERATION_CACHE_SEED")
		require.NotEmpty(t, seed)
	} else if os.Getenv("ASR8_MATRIX_REDIS_ADDR") != "" {
		keyspace, err := client.Info(ctx, "keyspace").Result()
		require.NoError(t, err)
		require.Equal(t, "# Keyspace", strings.TrimSpace(keyspace), "Redis 必须是本轮专用空实例")
		info, err := client.Info(ctx, "server").Result()
		require.NoError(t, err)
		for line := range strings.SplitSeq(info, "\n") {
			if version, ok := strings.CutPrefix(line, "redis_version:"); ok {
				t.Logf("Redis 版本 %s", strings.TrimSpace(version))
				break
			}
		}
	}

	oldEnabled, oldClient := common.RedisEnabled, common.RDB
	oldSeed, oldFrequency := common.CryptoSecret, common.SyncFrequency
	common.RedisEnabled, common.RDB = true, client
	common.CryptoSecret, common.SyncFrequency = seed, 120
	t.Cleanup(func() {
		common.RedisEnabled, common.RDB = oldEnabled, oldClient
		common.CryptoSecret, common.SyncFrequency = oldSeed, oldFrequency
	})
}

func directOperationMatrixOrder(cfg ASRConfig) DirectOperation {
	requestID := common.NewRequestId()
	return DirectOperation{
		UserID: cfg.OwnerID, TokenID: cfg.TokenID, RequestID: requestID,
		OperationID: fmt.Sprintf("%x", sha256.Sum256([]byte(requestID))), Model: directOperationMatrixModel,
	}
}

func directOperationMatrixRead(t *testing.T, requestID string) DirectOperation {
	t.Helper()
	var row DirectOperation
	require.NoError(t, DB.WithContext(t.Context()).Take(&row, "request_id = ?", requestID).Error)
	return row
}

func directOperationMatrixAssertFunds(t *testing.T, cfg ASRConfig, wallet, remaining, tokenUsed, billed, requests int) {
	t.Helper()
	account := asr8MatrixReadOwner(t, cfg)
	assert.Equal(t, wallet, account.user.Quota, "账户 %d 钱包", cfg.OwnerID)
	assert.Equal(t, remaining, account.token.RemainQuota, "账户 %d 令牌余额", cfg.OwnerID)
	assert.Equal(t, tokenUsed, account.token.UsedQuota, "账户 %d 令牌净用量含在途预占", cfg.OwnerID)
	assert.Equal(t, billed, account.user.UsedQuota, "账户 %d 已结用量", cfg.OwnerID)
	assert.Equal(t, requests, account.user.RequestCount, "账户 %d 已结请求数", cfg.OwnerID)
	assert.EqualValues(t, billed, account.channel.UsedQuota, "渠道 %d 用量", cfg.ChannelID)
}

type directOperationMatrixCommand struct {
	Stage     string
	Operation DirectOperation
	ChannelID int
}

// TestASR8DirectOperationWorker 只由验证过空库的矩阵父进程启动。
// 父进程与各子进程共享测试库，执行状态和资金以各自重新读到的主库为准。
func TestASR8DirectOperationWorker(t *testing.T) {
	marker := os.Getenv("ASR8_OPERATION_MATRIX_WORKER")
	if marker == "" {
		t.Skip("由矩阵父进程启动")
	}
	dialect := common.DatabaseType(os.Getenv("ASR8_MATRIX_DATABASE"))
	directOperationMatrixRequireLocalDB(t, dialect)
	asr8MatrixConnect(t, dialect, "ASR8_MATRIX_DSN", directOperationMatrixDB, marker)
	if os.Getenv("ASR8_MATRIX_REDIS_ADDR") != "" {
		directOperationMatrixUseRedis(t, marker)
		common.BatchUpdateEnabled = true
	}

	input := bufio.NewScanner(os.Stdin)
	reply := func(event string) {
		data, err := common.Marshal(asr8MatrixReport{Event: event, PID: os.Getpid()})
		require.NoError(t, err)
		_, err = fmt.Println(asr8MatrixSignal + string(data))
		require.NoError(t, err)
	}

	reply("ready")
	require.True(t, input.Scan(), "未收到矩阵步骤")
	var step directOperationMatrixCommand
	require.NoError(t, common.Unmarshal(input.Bytes(), &step))
	op := step.Operation
	if step.Stage == "recover" {
		// 两个进程先各自从主库查到同一笔逾期单，再同时竞争状态迁移。
		// 屏障不落在资金事务内，以免人为阻塞对方取得同一行锁。
		selected := false
		const callback = "asr8qa:direct_operation_selected"
		queries := DB.Callback().Query()
		require.NoError(t, queries.After("gorm:query").Register(callback, func(tx *gorm.DB) {
			rows, ok := tx.Statement.Dest.(*[]DirectOperation)
			if !ok || selected || !slices.ContainsFunc(*rows, func(row DirectOperation) bool {
				return row.RequestID == op.RequestID
			}) {
				return
			}
			selected = true
			reply("selected")
			if !input.Scan() || input.Text() != "continue" {
				tx.AddError(errors.New("未收到恢复屏障信号"))
			}
		}))
		err := RecoverDirectOperations(t.Context(), 50)
		require.NoError(t, queries.Remove(callback))
		require.NoError(t, err)
		require.True(t, selected, "恢复进程没有选中共同的逾期订单")
		reply("recovered")
		return
	}

	if step.Stage == "after-wallet" || step.Stage == "after-token" {
		// 在事务内余额刚写完、令牌刚写完两个窗口分别强退，不能靠应用层 defer 退款。
		table := DB.NamingStrategy.TableName("User")
		if step.Stage == "after-token" {
			table = DB.NamingStrategy.TableName("Token")
		}
		require.NoError(t, DB.Callback().Update().After("gorm:update").Register("asr8qa:exit_before_commit", func(tx *gorm.DB) {
			if tx.Statement.Table == table && tx.Error == nil && tx.RowsAffected == 1 {
				os.Exit(directOperationMatrixExit)
			}
		}))
		require.NoError(t, CreateDirectOperation(&op, directOperationMatrixHold, "wallet_only", 0))
		require.FailNow(t, "未触发资金事务中的退出点")
	}
	require.Contains(t, []string{DirectReserved, DirectSending, DirectSettling, DirectSettled}, step.Stage)
	require.NoError(t, CreateDirectOperation(&op, directOperationMatrixHold, "wallet_only", 0))
	if step.Stage != DirectReserved {
		require.NoError(t, MarkDirectOperationSending(&op, step.ChannelID))
	}
	if step.Stage == DirectSettling {
		// 第二个结算事务读到 settling 时，用量意图已提交，余额尚未结清。
		// 此处直接退出，数据库会释放连接及第二个事务持有的锁。
		require.NoError(t, DB.Callback().Query().After("gorm:query").Register("asr8qa:exit_after_settlement_intent", func(tx *gorm.DB) {
			row, ok := tx.Statement.Dest.(*DirectOperation)
			if ok && tx.Error == nil && row.ID == op.ID && row.State == DirectSettling {
				os.Exit(directOperationMatrixExit)
			}
		}))
		require.NoError(t, FinishDirectOperation(&op, directOperationMatrixActual, true))
		require.FailNow(t, "未在结算意图提交后的阶段退出")
	}
	if step.Stage == DirectSettled {
		require.NoError(t, FinishDirectOperation(&op, directOperationMatrixActual, true))
	}
	os.Exit(directOperationMatrixExit)
}

func directOperationMatrixStartWorker(t *testing.T, dialect common.DatabaseType, marker ASRConfig, step directOperationMatrixCommand) *asr8MatrixProcess {
	t.Helper()
	binary, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestASR8DirectOperationWorker$", "-test.timeout=30s")
	// 不继承父进程的应用环境，只传隔离库接线和本轮的合成标记。
	cmd.Env = []string{
		"ASR8_MATRIX_DATABASE=" + string(dialect),
		"ASR8_OPERATION_MATRIX_WORKER=" + marker.GroupRequestID,
		"ASR8_MATRIX_WORKER_OWNER=" + strconv.Itoa(marker.OwnerID),
		"GOMAXPROCS=2",
	}
	if dialect == common.DatabaseTypeSQLite {
		cmd.Env = append(cmd.Env, "ASR8_MATRIX_SQLITE_PATH="+os.Getenv("ASR8_MATRIX_SQLITE_PATH"))
	} else {
		cmd.Env = append(cmd.Env, "ASR8_MATRIX_DSN="+os.Getenv("ASR8_MATRIX_DSN"))
	}
	if common.RedisEnabled {
		require.NoError(t, common.RDB.Set(ctx, "asr8qa:operation-worker:"+marker.GroupRequestID, marker.GroupRequestID, 3*time.Minute).Err())
		cmd.Env = append(cmd.Env, "ASR8_MATRIX_REDIS_ADDR="+common.RDB.Options().Addr,
			"ASR8_OPERATION_CACHE_SEED="+common.CryptoSecret)
	}
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = cmd.Stdout
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = in.Close()
			_ = cmd.Wait()
		}
	})
	p := &asr8MatrixProcess{cmd: cmd, input: in, output: bufio.NewScanner(out)}
	require.NotEqual(t, os.Getpid(), p.receive(t, "ready").PID)
	data, err := common.Marshal(step)
	require.NoError(t, err)
	_, err = fmt.Fprintln(in, string(data))
	require.NoError(t, err)
	return p
}

func directOperationMatrixWait(t *testing.T, p *asr8MatrixProcess, exitCode int) {
	t.Helper()
	require.NoError(t, p.input.Close())
	for p.output.Scan() {
		t.Log(p.output.Text())
	}
	require.NoError(t, p.output.Err())
	err := p.cmd.Wait()
	if exitCode == 0 {
		require.NoError(t, err)
		return
	}
	var exited *exec.ExitError
	require.ErrorAs(t, err, &exited)
	require.Equal(t, exitCode, exited.ExitCode(), "子进程必须在指定持久阶段主动退出")
}

func testDirectOperationProcessExit(t *testing.T, dialect common.DatabaseType, base int) {
	t.Helper()
	ctx := t.Context()
	marker := asr8MatrixAccount(t, base, directOperationMatrixBudget, directOperationMatrixBudget)
	mark := NewASRStore(marker)
	require.NoError(t, mark.Begin(ctx))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		assert.NoError(t, mark.Close(ctx, nil, "STOPPED"))
	})

	for i, stage := range []string{"after-wallet", "after-token"} {
		cfg := asr8MatrixAccount(t, base+6+i, directOperationMatrixBudget, directOperationMatrixBudget)
		if common.RedisEnabled {
			asr8MatrixPrimeCache(t, cfg, 0)
		}
		op := directOperationMatrixOrder(cfg)
		step := directOperationMatrixCommand{Stage: stage, Operation: op, ChannelID: cfg.ChannelID}
		directOperationMatrixWait(t, directOperationMatrixStartWorker(t, dialect, marker, step), directOperationMatrixExit)
		require.ErrorIs(t, DB.Take(&DirectOperation{}, "request_id=?", op.RequestID).Error, gorm.ErrRecordNotFound)
		directOperationMatrixAssertFunds(t, cfg, directOperationMatrixBudget, directOperationMatrixBudget, 0, 0, 0)
		asr8MatrixAssertCache(t, cfg, directOperationMatrixBudget, directOperationMatrixBudget, 0)
	}
	cases := []struct {
		before, after, requestID string
		cfg                      ASRConfig
		original                 DirectOperation
	}{
		{before: DirectReserved, after: DirectRefunded},
		{before: DirectSending, after: DirectReview},
		{before: DirectSettling, after: DirectSettled},
		{before: DirectSettled, after: DirectSettled},
	}
	for i := range cases {
		tc := &cases[i]
		tc.cfg = asr8MatrixAccount(t, base+i+1, directOperationMatrixBudget, directOperationMatrixBudget)
		if common.RedisEnabled {
			asr8MatrixPrimeCache(t, tc.cfg, 0)
		}
		op := directOperationMatrixOrder(tc.cfg)
		tc.requestID = op.RequestID
		step := directOperationMatrixCommand{Stage: tc.before, Operation: op, ChannelID: tc.cfg.ChannelID}
		worker := directOperationMatrixStartWorker(t, dialect, marker, step)
		directOperationMatrixWait(t, worker, directOperationMatrixExit)

		row := directOperationMatrixRead(t, tc.requestID)
		tc.original = row
		require.Equal(t, tc.before, row.State)
		require.Positive(t, row.ID)
		require.NotEmpty(t, row.Fence)
		assert.Equal(t, tc.cfg.OwnerID, row.UserID)
		assert.Equal(t, tc.cfg.TokenID, row.TokenID)
		assert.Equal(t, tc.cfg.TokenID, row.SystemTokenID)
		assert.Equal(t, directOperationMatrixHold, row.Reserved)
		held, billed, requests := directOperationMatrixHold, 0, 0
		if tc.before == DirectSettled {
			held, billed, requests = directOperationMatrixActual, directOperationMatrixActual, 1
		}
		if tc.before == DirectSettling {
			require.Equal(t, directOperationMatrixActual, row.Charged)
			require.True(t, row.Billable)
		}
		directOperationMatrixAssertFunds(t, tc.cfg, directOperationMatrixBudget-held, directOperationMatrixBudget-held, held, billed, requests)
		asr8MatrixAssertCache(t, tc.cfg, directOperationMatrixBudget-held, directOperationMatrixBudget-held, held)

		if tc.before == DirectReserved || tc.before == DirectSending {
			// 进程已经退出，尚未到期的执行权仍不能被回收方接手。
			require.NoError(t, RecoverDirectOperations(ctx, 50))
			require.Equal(t, row, directOperationMatrixRead(t, tc.requestID))
		}
	}
	for _, tc := range cases {
		if tc.before == DirectReserved || tc.before == DirectSending {
			directOperationMatrixExpire(t, tc.original.ID)
		}
	}
	stale := cases[0].original
	require.ErrorIs(t, MarkDirectOperationSending(&stale, cases[0].cfg.ChannelID), ErrDirectOperationInvalid)

	// 外部进程已退出。让孤单首次退款在原归属核验处失败，再恢复同一条测试映射。
	// 失败后的退避不能续租，其他进程随后仍可正常完成这笔退款。
	target := DB.Model(&WischoicerIdentity{}).Where("user_id=?", stale.UserID)
	require.NoError(t, target.Session(&gorm.Session{}).UpdateColumn("token_id", stale.TokenID+999999).Error)
	require.ErrorIs(t, RecoverDirectOperations(ctx, 1), ErrDirectOperationInvalid)
	require.NoError(t, target.Session(&gorm.Session{}).UpdateColumn("token_id", stale.TokenID).Error)
	failed := directOperationMatrixRead(t, stale.RequestID)
	require.Equal(t, DirectReserved, failed.State)
	require.EqualValues(t, 1, failed.LeaseUntil)
	require.Greater(t, failed.RecoveryAfter, failed.LeaseUntil)
	require.ErrorIs(t, MarkDirectOperationSending(&stale, cases[0].cfg.ChannelID), ErrDirectOperationInvalid)
	require.ErrorIs(t, IncreaseDirectOperation(&stale, stale.Reserved+1), ErrDirectOperationInvalid)
	require.NoError(t, DB.Model(&DirectOperation{}).Where("id=?", stale.ID).UpdateColumn("recovery_after", 0).Error)

	step := directOperationMatrixCommand{Stage: "recover", Operation: DirectOperation{RequestID: cases[0].requestID}}
	first := directOperationMatrixStartWorker(t, dialect, marker, step)
	second := directOperationMatrixStartWorker(t, dialect, marker, step)
	first.receive(t, "selected")
	second.receive(t, "selected")
	require.NotEqual(t, first.cmd.Process.Pid, second.cmd.Process.Pid)
	t.Logf("独立恢复进程 %d 和 %d 已读到同一笔逾期订单", first.cmd.Process.Pid, second.cmd.Process.Pid)
	first.proceed(t)
	second.proceed(t)
	first.receive(t, "recovered")
	second.receive(t, "recovered")
	directOperationMatrixWait(t, first, 0)
	directOperationMatrixWait(t, second, 0)

	// 第三次回收也不能改动已结、已退或待核的资金和计数。
	for _, tc := range cases {
		row := directOperationMatrixRead(t, tc.requestID)
		require.Equal(t, tc.after, row.State, "进程退出阶段 %s", tc.before)
		if tc.before == DirectSettled {
			assert.Equal(t, tc.original, row, "已结原单不能因回收而改写")
		}
		held, billed, requests := 0, 0, 0
		switch row.State {
		case DirectSettled:
			held, billed, requests = directOperationMatrixActual, directOperationMatrixActual, 1
			assert.Equal(t, billed, row.Charged)
		case DirectReview:
			held = directOperationMatrixHold
			assert.Zero(t, row.Charged)
			assert.Equal(t, tc.cfg.ChannelID, row.ChannelID)
		}
		require.NoError(t, RecoverDirectOperations(ctx, 50))
		require.Equal(t, row, directOperationMatrixRead(t, tc.requestID))
		directOperationMatrixAssertFunds(t, tc.cfg, directOperationMatrixBudget-held, directOperationMatrixBudget-held, held, billed, requests)
		asr8MatrixAssertCache(t, tc.cfg, directOperationMatrixBudget-held, directOperationMatrixBudget-held, held)
	}

	// 结清后也可能来不及写日志。前移合成时钟后并发补记，不能补出第二笔消费。
	for _, tc := range cases {
		row := directOperationMatrixRead(t, tc.requestID)
		at := row.UpdatedAt - 2*time.Minute.Milliseconds()
		require.NoError(t, DB.Model(&row).UpdateColumns(map[string]any{"created_at": at - 500, "updated_at": at, "recovery_after": 0}).Error)
	}
	project := func() error { return ProjectDirectOperationLogs(ctx, 50) }
	left, right := directOperationMatrixRace(project, project)
	require.NoError(t, left)
	require.NoError(t, right)
	require.NoError(t, project())
	for _, tc := range cases {
		logs, err := GetBillingLogsByRequestID(tc.requestID)
		require.NoError(t, err)
		if tc.after != DirectSettled {
			require.Empty(t, logs)
			continue
		}
		require.Len(t, logs, 1)
		require.Equal(t, directOperationMatrixActual, logs[0].Quota)
		require.Equal(t, tc.cfg.OwnerID, logs[0].UserId)
		require.Equal(t, tc.cfg.TokenID, logs[0].TokenId)
		directOperationMatrixAssertFunds(t, tc.cfg, directOperationMatrixBudget-directOperationMatrixActual, directOperationMatrixBudget-directOperationMatrixActual, directOperationMatrixActual, directOperationMatrixActual, 1)
	}
}

func directOperationMatrixExpire(t *testing.T, id int64) {
	t.Helper()
	result := DB.WithContext(t.Context()).Model(&DirectOperation{}).Where("id = ?", id).UpdateColumn("lease_until", 1)
	require.NoError(t, result.Error)
	require.EqualValues(t, 1, result.RowsAffected)
}

func directOperationMatrixRace(left, right func() error) (error, error) {
	start := make(chan struct{})
	ready := make(chan struct{}, 2)
	var result [2]error
	var wg sync.WaitGroup
	for i, fn := range []func() error{left, right} {
		wg.Go(func() {
			ready <- struct{}{}
			<-start
			result[i] = fn()
		})
	}
	<-ready
	<-ready
	close(start)
	wg.Wait()
	return result[0], result[1]
}

func testDirectOperationDuplicate(t *testing.T) {
	cfg := asr8MatrixAccount(t, 10, 200, 190)
	a, b := directOperationMatrixOrder(cfg), directOperationMatrixOrder(cfg)
	b.OperationID = a.OperationID
	aErr, bErr := directOperationMatrixRace(
		func() error { return CreateDirectOperation(&a, 60, "wallet_only", 0) },
		func() error { return CreateDirectOperation(&b, 60, "wallet_only", 0) },
	)
	if aErr != nil {
		a, b, aErr, bErr = b, a, bErr, aErr
	}
	require.NoError(t, aErr)
	require.ErrorIs(t, bErr, ErrDirectOperationDuplicate)
	require.Positive(t, a.ID)
	assert.NotEmpty(t, a.Fence)
	assert.Zero(t, b.ID)
	assert.Empty(t, b.Fence)
	assert.Equal(t, a.RequestID, b.RequestID, "重复操作只能取得原单号")
	var count int64
	require.NoError(t, DB.Model(&DirectOperation{}).Where("user_id = ? AND operation_id = ?", cfg.OwnerID, a.OperationID).Count(&count).Error)
	require.EqualValues(t, 1, count)
	directOperationMatrixAssertFunds(t, cfg, 140, 130, 60, 0, 0)
	require.NoError(t, MarkDirectOperationSending(&a, cfg.ChannelID))
	require.NoError(t, FinishDirectOperation(&a, 23, true))
	require.NoError(t, FinishDirectOperation(&a, 23, true))
	retry := directOperationMatrixOrder(cfg)
	retry.OperationID = a.OperationID
	require.ErrorIs(t, CreateDirectOperation(&retry, 60, "wallet_only", 0), ErrDirectOperationDuplicate)
	require.Equal(t, a.RequestID, retry.RequestID)
	require.Equal(t, DirectSettled, directOperationMatrixRead(t, a.RequestID).State)
	directOperationMatrixAssertFunds(t, cfg, 177, 167, 23, 23, 1)
}

func testDirectOperationCompetesWithASR(t *testing.T, base int) {
	t.Helper()
	const joint = 220
	for i, tc := range []struct {
		name              string
		wallet, token     int
		answerErr, asrErr error
	}{
		{"Wallet", joint, 2 * joint, ErrDirectOperationFunds, ErrASRCredits},
		{"Token", 2 * joint, joint, ErrDirectOperationToken, ErrASRToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := asr8MatrixAccount(t, base+i, tc.wallet, tc.token)
			// 一秒是本例的联合最小计量单位。两项请求都需要完整的最后一份余额。
			cfg.UnitSamples = 16000
			if common.RedisEnabled {
				asr8MatrixPrimeCache(t, cfg, 0)
			}
			st, _ := asr8MatrixOpen(t, cfg)
			op := directOperationMatrixOrder(cfg)
			answerErr, asrErr := directOperationMatrixRace(
				func() error { return CreateDirectOperation(&op, joint, "wallet_only", 0) },
				func() error { return st.Prepare(t.Context()) },
			)
			if answerErr == nil {
				require.ErrorIs(t, asrErr, tc.asrErr)
				require.Equal(t, joint, op.Reserved)
				ledger := asr8MatrixReadLedger(t, cfg)
				require.Empty(t, ledger.segments, "联合预占失败时不得留下已占资金的分段")
				for _, line := range ledger.streams {
					require.Zero(t, line.Reserved, "联合预占失败时两路均不得占款")
				}
			} else {
				require.ErrorIs(t, answerErr, tc.answerErr)
				require.NoError(t, asrErr)
				ledger := asr8MatrixReadLedger(t, cfg)
				require.Len(t, ledger.streams, 2)
				for _, line := range ledger.streams {
					require.EqualValues(t, joint/2, line.Reserved)
				}
				require.Equal(t, DirectRejected, directOperationMatrixRead(t, op.RequestID).State)
			}
			directOperationMatrixAssertFunds(t, cfg, tc.wallet-joint, tc.token-joint, joint, 0, 0)
			asr8MatrixAssertCache(t, cfg, tc.wallet-joint, tc.token-joint, joint)

			// 赢家原额释放后，刚才失败的一方能预占同一份资金。
			if answerErr == nil {
				require.NoError(t, AbortDirectOperation(&op))
				require.NoError(t, AbortDirectOperation(&op))
				require.Equal(t, DirectRefunded, directOperationMatrixRead(t, op.RequestID).State)
				require.NoError(t, st.Prepare(t.Context()))
				retry := directOperationMatrixOrder(cfg)
				require.ErrorIs(t, CreateDirectOperation(&retry, joint, "wallet_only", 0), tc.answerErr)
				directOperationMatrixAssertFunds(t, cfg, tc.wallet-joint, tc.token-joint, joint, 0, 0)
				require.NoError(t, st.Close(t.Context(), nil, "STOPPED"))
			} else {
				require.NoError(t, st.Close(t.Context(), nil, "STOPPED"))
				rejected := directOperationMatrixRead(t, op.RequestID)
				again := rejected
				again.RequestID = common.NewRequestId()
				require.ErrorIs(t, CreateDirectOperation(&again, joint, "wallet_only", 0), ErrDirectOperationDuplicate)
				require.Equal(t, rejected.RequestID, again.RequestID)
				op = directOperationMatrixOrder(cfg)
				require.NoError(t, CreateDirectOperation(&op, joint, "wallet_only", 0))
				directOperationMatrixAssertFunds(t, cfg, tc.wallet-joint, tc.token-joint, joint, 0, 0)
				require.NoError(t, AbortDirectOperation(&op))
			}
			directOperationMatrixAssertFunds(t, cfg, tc.wallet, tc.token, 0, 0, 0)
			asr8MatrixAssertCache(t, cfg, tc.wallet, tc.token, 0)
		})
	}
}

func testDirectOperationStaleCache(t *testing.T) {
	for i, tc := range []struct {
		name          string
		wallet, token int
		want          error
	}{
		{"Wallet", 20, 100, ErrDirectOperationFunds},
		{"Token", 100, 20, ErrDirectOperationToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := asr8MatrixAccount(t, 60+i, tc.wallet, tc.token)
			asr8MatrixPrimeCache(t, cfg, 100)
			op := directOperationMatrixOrder(cfg)
			require.ErrorIs(t, CreateDirectOperation(&op, 21, "wallet_only", 0), tc.want)
			require.Equal(t, DirectRejected, directOperationMatrixRead(t, op.RequestID).State)
			directOperationMatrixAssertFunds(t, cfg, tc.wallet, tc.token, 0, 0, 0)
		})
	}
}

func testDirectOperationAccountIsolation(t *testing.T) {
	a := asr8MatrixAccount(t, 70, 200, 210)
	b := asr8MatrixAccount(t, 71, 300, 310)
	other := asr8MatrixManagedAccount(t, 72, 400, 430, QuotaWriteInherit)
	asr8MatrixPrimeCache(t, a, 0)
	asr8MatrixPrimeCache(t, other, 0)

	one, two := directOperationMatrixOrder(a), directOperationMatrixOrder(b)
	two.OperationID = one.OperationID
	wrong := directOperationMatrixOrder(a)
	wrong.TokenID = b.TokenID
	require.Error(t, CreateDirectOperation(&wrong, 40, "wallet_only", 0), "不能划用其他账户令牌")
	inherited := directOperationMatrixOrder(other)
	require.ErrorIs(t, CreateDirectOperation(&inherited, 40, "wallet_only", 0), ErrDirectOperationInvalid)
	for _, rejected := range []DirectOperation{wrong, inherited} {
		require.ErrorIs(t, DB.Take(&DirectOperation{}, "request_id = ?", rejected.RequestID).Error, gorm.ErrRecordNotFound)
	}

	require.NoError(t, CreateDirectOperation(&one, 40, "wallet_only", 0))
	child := Token{
		Id: a.TokenID + 10000, UserId: a.OwnerID, Key: rand.Text(), Name: "asr8qa-alternate",
		Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 190,
	}
	require.NoError(t, DB.Create(&child).Error)
	crossToken := directOperationMatrixOrder(a)
	crossToken.TokenID, crossToken.OperationID = child.Id, one.OperationID
	require.ErrorIs(t, CreateDirectOperation(&crossToken, 40, "wallet_only", 0), ErrDirectOperationInvalid)
	assert.Empty(t, crossToken.Fence)
	assert.NotEqual(t, one.RequestID, crossToken.RequestID)
	require.NoError(t, DB.First(&child, child.Id).Error)
	assert.Equal(t, 190, child.RemainQuota)
	assert.Zero(t, child.UsedQuota)
	directOperationMatrixAssertFunds(t, a, 160, 170, 40, 0, 0)

	// 同操作号在另一账户可独立结算，并覆盖无预热缓存的正常主库写入。
	require.NoError(t, CreateDirectOperation(&two, 50, "wallet_only", 0))
	require.NoError(t, MarkDirectOperationSending(&two, b.ChannelID))
	require.NoError(t, FinishDirectOperation(&two, 19, true))
	require.NoError(t, MarkDirectOperationSending(&one, a.ChannelID))
	require.NoError(t, AbortDirectOperation(&one))
	require.Equal(t, DirectReview, directOperationMatrixRead(t, one.RequestID).State)
	directOperationMatrixAssertFunds(t, a, 160, 170, 40, 0, 0)
	require.ErrorIs(t, FinishDirectOperation(&one, 11, true), ErrDirectOperationInvalid)
	admin, decision := directReviewFixture(t, one)
	require.NoError(t, ResolveReviewedDirectOperation(t.Context(), admin, decision))

	otherKey := asr8MatrixReadOwner(t, other).token.Key
	require.NoError(t, directOperationMatrixLegacyCharge(other, otherKey, 7))
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), other, -7, 0)
	directOperationMatrixAssertFunds(t, other, 400, 430, 0, 0, 0)
	asr8MatrixAssertCache(t, other, 393, 423, 7)

	// 直写两户的资金、令牌和统计应在刷队列前就已落库。刷新后只改变存量账户。
	directOperationMatrixAssertFunds(t, a, 189, 199, 11, 11, 1)
	directOperationMatrixAssertFunds(t, b, 281, 291, 19, 19, 1)
	require.NoError(t, drainBatch(t.Context()))
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), other, 0, 0)
	directOperationMatrixAssertFunds(t, a, 189, 199, 11, 11, 1)
	directOperationMatrixAssertFunds(t, b, 281, 291, 19, 19, 1)
	directOperationMatrixAssertFunds(t, other, 393, 423, 7, 7, 1)
	asr8MatrixAssertCache(t, a, 189, 199, 11)
	_, err := GetUserCache(b.OwnerID)
	require.NoError(t, err)
	_, err = GetTokenByKey(asr8MatrixReadOwner(t, b).token.Key, false)
	require.NoError(t, err)
	asr8MatrixAssertCache(t, b, 281, 291, 19)
	asr8MatrixAssertCache(t, other, 393, 423, 7)
}

func directOperationMatrixLegacyCharge(cfg ASRConfig, tokenKey string, quota int) error {
	// 模拟共享网关仍在使用的先令牌后钱包两步预扣及批量统计。
	ok, err := TryReserveTokenQuota(cfg.TokenID, tokenKey, quota, false)
	if err != nil || !ok {
		return fmt.Errorf("存量账户 %d 令牌预扣失败，预扣成功=%t，错误=%v", cfg.OwnerID, ok, err)
	}
	ok, err = TryReserveUserQuota(cfg.OwnerID, quota)
	if err != nil || !ok {
		releaseErr := IncreaseTokenQuota(cfg.TokenID, tokenKey, quota)
		return errors.Join(fmt.Errorf("存量账户 %d 钱包预扣失败，预扣成功=%t，错误=%v", cfg.OwnerID, ok, err), releaseErr)
	}
	UpdateUserUsedQuotaAndRequestCount(cfg.OwnerID, quota)
	UpdateChannelUsedQuota(cfg.ChannelID, quota)
	return nil
}

type directOperationMatrixTiming struct {
	elapsed time.Duration
	failed  bool
}

type directOperationMatrixMetrics struct {
	mu      sync.Mutex
	samples map[string][]directOperationMatrixTiming
}

func (m *directOperationMatrixMetrics) measure(kind string, call func() error) error {
	start := time.Now()
	err := call()
	sample := directOperationMatrixTiming{elapsed: time.Since(start), failed: err != nil}
	m.mu.Lock()
	m.samples[kind] = append(m.samples[kind], sample)
	m.mu.Unlock()
	if err != nil {
		return fmt.Errorf("%s: %w", kind, err)
	}
	return nil
}

func (m *directOperationMatrixMetrics) report(t *testing.T, kind string, planned int) {
	t.Helper()
	var elapsed []time.Duration
	var failures int
	for _, sample := range m.samples[kind] {
		elapsed = append(elapsed, sample.elapsed)
		if sample.failed {
			failures++
		}
	}
	assert.Len(t, elapsed, planned, "%s 实际调用次数", kind)
	assert.Zero(t, failures, "%s 失败次数", kind)
	if len(elapsed) == 0 {
		t.Logf("%s 计划=%d 成功=0 失败=0，无延迟样本", kind, planned)
		return
	}
	slices.Sort(elapsed)
	percentile := func(p int) time.Duration {
		return elapsed[(p*len(elapsed)+99)/100-1]
	}
	t.Logf("%s 计划=%d 成功=%d 失败=%d P50=%s P95=%s P99=%s", kind, planned,
		len(elapsed)-failures, failures, percentile(50), percentile(95), percentile(99))
}

func directOperationMatrixWaitUntil(ctx context.Context, at time.Time) error {
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func testDirectOperationMixedLoad(t *testing.T) {
	if os.Getenv("ASR8_OPERATION_LOAD") != "1" {
		t.Skip("设置 ASR8_OPERATION_LOAD=1 才运行混合负载")
	}
	const (
		duration    = 20 * time.Second
		tick        = 400 * time.Millisecond
		checkpoint  = 800 * time.Millisecond
		renew       = 2 * time.Second
		answerEvery = 10 * time.Second
		legacyEvery = 50 * time.Millisecond
		roomCount   = 8
		legacyCount = 4
		poolLimit   = 14
		budget      = 20000
		legacyRate  = 3
	)
	pool, err := DB.DB()
	require.NoError(t, err)
	if !common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		// 本矩阵新建的池上限为 2，空闲上限沿用 database/sql 默认的 2。
		// 保留突发并发期间创建的连接，避免每轮续用都重新建连。
		originalLimit := pool.Stats().MaxOpenConnections
		pool.SetMaxOpenConns(poolLimit)
		pool.SetMaxIdleConns(poolLimit)
		t.Cleanup(func() {
			pool.SetMaxIdleConns(2)
			pool.SetMaxOpenConns(originalLimit)
		})
	}
	type room struct {
		cfg       ASRConfig
		store     *ASRStore
		grantSeq  int64
		abandoned DirectOperation
	}
	var rooms [roomCount]room
	for i := range rooms {
		cfg := asr8MatrixAccount(t, 100+i, budget, budget)
		asr8MatrixPrimeCache(t, cfg, 0)
		store, _ := asr8MatrixOpen(t, cfg)
		abandoned := directOperationMatrixOrder(cfg)
		require.NoError(t, CreateDirectOperation(&abandoned, directOperationMatrixHold, "wallet_only", 0))
		rooms[i] = room{cfg: cfg, store: store, abandoned: abandoned}
	}
	var legacy [legacyCount]struct {
		cfg ASRConfig
		key string
	}
	for i := range legacy {
		cfg := asr8MatrixManagedAccount(t, 120+i, budget, budget, QuotaWriteInherit)
		asr8MatrixPrimeCache(t, cfg, 0)
		legacy[i].cfg, legacy[i].key = cfg, asr8MatrixReadOwner(t, cfg).token.Key
	}

	// 额外留下一组已确认 100ms 的双路原单，确保维护阶段实际回收 ASR 账。
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	orphan := asr8MatrixAccount(t, 130, budget, budget)
	asr8MatrixPrimeCache(t, orphan, 0)
	st, _ := asr8MatrixOpen(t, orphan)
	_, err = asrActivateFixture(ctx, st)
	require.NoError(t, err)
	require.NoError(t, st.Checkpoint(ctx, map[string]int64{"host": 1600, "guest": 1600}))
	require.NoError(t, DB.Model(&ASRGroup{}).Where("group_request_id=?", orphan.GroupRequestID).UpdateColumn("lease_until", 1).Error)

	activate, activateCtx := errgroup.WithContext(ctx)
	for i := range rooms {
		r := &rooms[i]
		activate.Go(func() error {
			grant, err := asrActivateFixture(activateCtx, r.store)
			r.grantSeq = grant.GrantSeq
			return err
		})
	}
	require.NoError(t, activate.Wait())
	// 只统计本轮负载期间的连接池等待，排除建表、开户、开流及最终查账。
	beforeLoad := pool.Stats()
	at := time.Now()
	m := directOperationMatrixMetrics{samples: make(map[string][]directOperationMatrixTiming)}
	load, runCtx := errgroup.WithContext(ctx)
	for _, r := range rooms {
		load.Go(func() error {
			// 同一组内续用和检查点顺序执行。两路累计位置每 400ms 前进 6400 样本。
			var sent map[string]int64
			for i := range int(duration / tick) {
				offset := time.Duration(i+1) * tick
				if offset%checkpoint != 0 && offset%renew != 0 {
					continue
				}
				if err := directOperationMatrixWaitUntil(runCtx, at.Add(offset)); err != nil {
					return err
				}
				pos := int64(i+1) * 6400
				sent = map[string]int64{"host": pos, "guest": pos}
				if offset%checkpoint == 0 {
					if err := m.measure("asr_checkpoint", func() error { return r.store.Checkpoint(runCtx, sent) }); err != nil {
						return err
					}
				}
				if offset%renew == 0 {
					err := m.measure("asr_renew", func() error {
						grant, err := r.store.Grant(runCtx, r.grantSeq, sent)
						if err != nil {
							return err
						}
						if len(grant.Streams) != 2 || grant.GrantSeq != r.grantSeq+1 {
							return errors.New("双路续用未推进新的许可")
						}
						r.grantSeq = grant.GrantSeq
						return nil
					})
					if err != nil {
						return err
					}
				}
			}
			return m.measure("asr_close", func() error { return r.store.Close(runCtx, sent, "STOPPED") })
		})
		load.Go(func() error {
			for i := range int(duration / answerEvery) {
				if err := directOperationMatrixWaitUntil(runCtx, at.Add(time.Duration(i+1)*answerEvery)); err != nil {
					return err
				}
				err := m.measure("answer_total", func() error {
					op := directOperationMatrixOrder(r.cfg)
					if err := m.measure("answer_reserve", func() error {
						return CreateDirectOperation(&op, directOperationMatrixHold, "wallet_only", 0)
					}); err != nil {
						return err
					}
					if err := MarkDirectOperationSending(&op, r.cfg.ChannelID); err != nil {
						return fmt.Errorf("answer_sending: %w", err)
					}
					return m.measure("answer_settle", func() error {
						return FinishDirectOperation(&op, directOperationMatrixActual, true)
					})
				})
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
	load.Go(func() error {
		for i := range int(duration / legacyEvery) {
			if err := directOperationMatrixWaitUntil(runCtx, at.Add(time.Duration(i+1)*legacyEvery)); err != nil {
				return err
			}
			account := legacy[i%len(legacy)]
			if err := m.measure("legacy_request", func() error {
				return directOperationMatrixLegacyCharge(account.cfg, account.key, legacyRate)
			}); err != nil {
				return err
			}
		}
		return nil
	})
	load.Go(func() error {
		for i := range int(duration / time.Second) {
			if err := directOperationMatrixWaitUntil(runCtx, at.Add(time.Duration(i+1)*time.Second)); err != nil {
				return err
			}
			if i < len(rooms) {
				// 缩短预置单据的租约，让每轮过期案例在指定时点出现。
				r := DB.WithContext(runCtx).Model(&DirectOperation{}).Where("id=?", rooms[i].abandoned.ID).UpdateColumn("lease_until", 1)
				if r.Error != nil {
					return r.Error
				}
				if r.RowsAffected != 1 {
					return errors.New("未能推进虚构放弃单的到期时间")
				}
			}
			if err := m.measure("answer_recover", func() error { return RecoverDirectOperations(runCtx, 50) }); err != nil {
				return err
			}
			if err := m.measure("asr_recover", func() error { return ReapASR(runCtx, 50) }); err != nil {
				return err
			}
		}
		return nil
	})
	load.Go(func() error {
		for i := range int(duration / time.Second) {
			if err := directOperationMatrixWaitUntil(runCtx, at.Add(time.Duration(i+1)*time.Second)); err != nil {
				return err
			}
			if err := m.measure("batch_flush", func() error { return errors.Join(flushBatch(runCtx)) }); err != nil {
				return err
			}
		}
		return nil
	})
	loadErr := load.Wait()
	loadElapsed := time.Since(at)
	afterLoad := pool.Stats()
	// 停止生产后再排空共享队列，避免影响其他测试。排空用独立的限时上下文。
	drainCtx, stopDrain := context.WithTimeout(context.Background(), 10*time.Second)
	drainErr := m.measure("batch_drain", func() error { return drainBatch(drainCtx) })
	stopDrain()
	totalElapsed := time.Since(at)
	afterDrain := pool.Stats()
	t.Logf("资金层混合负载 场次=%d 音源=%d 计划时长=%s 实际时长=%s 含排空总时长=%s",
		roomCount, 2*roomCount, duration, loadElapsed, totalElapsed)
	t.Logf("负载连接池 上限=%d 结束时打开=%d 空闲=%d 等待次数=%d 累计等待=%s 排空等待次数=%d 排空累计等待=%s",
		afterLoad.MaxOpenConnections, afterLoad.OpenConnections, afterLoad.Idle,
		afterLoad.WaitCount-beforeLoad.WaitCount, afterLoad.WaitDuration-beforeLoad.WaitDuration,
		afterDrain.WaitCount-afterLoad.WaitCount, afterDrain.WaitDuration-afterLoad.WaitDuration)
	for _, kind := range []struct {
		name  string
		count int
	}{
		{"asr_checkpoint", roomCount * int(duration/checkpoint)},
		{"asr_renew", roomCount * int(duration/renew)},
		{"asr_close", roomCount},
		{"answer_total", roomCount * int(duration/answerEvery)},
		{"answer_reserve", roomCount * int(duration/answerEvery)},
		{"answer_settle", roomCount * int(duration/answerEvery)},
		{"legacy_request", int(duration / legacyEvery)},
		{"answer_recover", int(duration / time.Second)},
		{"asr_recover", int(duration / time.Second)},
		{"batch_flush", int(duration / time.Second)},
		{"batch_drain", 1},
	} {
		m.report(t, kind.name, kind.count)
	}
	require.NoError(t, errors.Join(loadErr, drainErr))

	const (
		asrSpent       = 2 * 110 * int(duration/time.Second)
		answersPerRoom = int(duration / answerEvery)
		roomSpent      = asrSpent + answersPerRoom*directOperationMatrixActual
		legacyRequests = int(duration/legacyEvery) / legacyCount
		legacySpent    = legacyRequests * legacyRate
	)
	for _, r := range rooms {
		directOperationMatrixAssertFunds(t, r.cfg, budget-roomSpent, budget-roomSpent, roomSpent, roomSpent, 2+answersPerRoom)
		asr8MatrixAssertCache(t, r.cfg, budget-roomSpent, budget-roomSpent, roomSpent)
		require.Equal(t, DirectRefunded, directOperationMatrixRead(t, r.abandoned.RequestID).State)
		var answers int64
		require.NoError(t, DB.Model(&DirectOperation{}).Where("user_id=? AND state=?", r.cfg.OwnerID, DirectSettled).Count(&answers).Error)
		require.EqualValues(t, answersPerRoom, answers)
	}
	for _, account := range legacy {
		directOperationMatrixAssertFunds(t, account.cfg, budget-legacySpent, budget-legacySpent, legacySpent, legacySpent, legacyRequests)
		asr8MatrixAssertCache(t, account.cfg, budget-legacySpent, budget-legacySpent, legacySpent)
		asr8MatrixAssertQueue(t, asr8MatrixQueue(), account.cfg, 0, 0)
	}
	checkMixedLoadASRRecovery(t, orphan, budget)
	if t.Failed() {
		return
	}
	t.Logf("资金核对通过 已结回答=%d 已退回答=%d 已回收转写组=1 存量请求=%d", roomCount*answersPerRoom,
		roomCount, legacyCount*legacyRequests)
}

// 两路各有 100 毫秒的实发证据，确认下一检查点前退出。先核对原单与冻结，
// 再用不同的证据分别释放、结清。账户已结统计只在相应分路终结时增加一次。
func checkMixedLoadASRRecovery(t *testing.T, cfg ASRConfig, budget int) {
	t.Helper()
	ctx := t.Context()
	rate := int(cfg.QuotaPerSecond)
	const sent int64 = 1600
	read := func() ASRReceipt {
		r, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
		require.NoError(t, err)
		require.Len(t, r.Streams, 2)
		return r
	}
	funds := func(used, billed, calls int) {
		directOperationMatrixAssertFunds(t, cfg, budget-used, budget-used, used, billed, calls)
		asr8MatrixAssertCache(t, cfg, budget-used, budget-used, used)
	}
	before := read()
	require.False(t, before.Final)
	require.Equal(t, asrReviewHold, before.State)
	require.Equal(t, "LEASE_EXPIRED", asr8MatrixReadLedger(t, cfg).group.StopReason)
	for _, line := range before.Streams {
		require.Equal(t, asrReviewHold, line.BillingBasis)
		require.True(t, line.NeedsReview)
		require.Equal(t, sent, line.ConfirmedSamples)
		require.EqualValues(t, 5*rate, line.Reserved)
		require.EqualValues(t, rate, line.Charged)
		require.EqualValues(t, rate, line.Pending)
		require.EqualValues(t, 3*rate, line.Released)
		require.Zero(t, line.Uncovered)
	}
	funds(4*rate, 0, 0)
	admin, _ := directReviewFixture(t, DirectOperation{UserID: cfg.OwnerID})
	for i, line := range before.Streams {
		approved := sent
		if i == 1 {
			approved = asrHz + 1
		}
		proof := sha256.Sum256([]byte(fmt.Sprintf("fixture/%s/%d", line.RequestID, approved)))
		decision := ASRReviewDecision{OwnerID: cfg.OwnerID, TokenID: cfg.TokenID, GroupRequestID: cfg.GroupRequestID,
			RequestID: line.RequestID, ConfirmedSamples: sent, PossibleSamples: sent + asrHz, SentSamples: approved, EvidenceDigest: fmt.Sprintf("%x", proof)}
		require.NoError(t, ResolveReviewedASRStream(ctx, admin, decision))
		result := read()
		done := result.Streams[i]
		require.Equal(t, line.RequestID, done.RequestID)
		require.Equal(t, approved, done.ConfirmedSamples)
		require.Zero(t, done.Pending)
		require.Zero(t, done.Uncovered)
		require.EqualValues(t, (i+1)*rate, done.Charged)
		require.EqualValues(t, (4-i)*rate, done.Released)
		require.Equal(t, i == 1, result.Final)
		if i == 0 {
			require.Equal(t, before.Streams[1], result.Streams[1])
		} else {
			require.Equal(t, "closed", result.State)
		}
		require.NoError(t, ResolveReviewedASRStream(ctx, admin, decision))
		decision.SentSamples++
		require.ErrorIs(t, ResolveReviewedASRStream(ctx, admin, decision), ErrASRConflict)
		require.NoError(t, ReapASR(ctx, 10))
		require.Equal(t, result, read())
		funds(3*rate, (1+2*i)*rate, 1+i)
	}
}
