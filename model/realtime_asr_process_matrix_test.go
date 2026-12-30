//go:build asr8matrix

package model

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 两个模型进程各自持有连接池、缓存客户端和批量队列。管道只传合成账户编号、
// 测试报价与同步信号，子进程从同一个主库读取实际的托管关系和令牌。
type asr8MatrixCommand struct {
	Op      string
	Account ASRConfig
	Other   ASRConfig
	Amount  int
}

type asr8MatrixReport struct {
	Event            string
	PID              int
	Token, Wallet    bool
	Pending, Writing map[string]int
}

func asr8MatrixQueue() asr8MatrixReport {
	batchUpdateMu.Lock()
	defer batchUpdateMu.Unlock()
	funds := func(store map[batchRow]batchDelta) map[string]int {
		var deltas map[string]int
		for row, delta := range store {
			if delta.quota == 0 || row.kind != BatchUpdateTypeUserQuota && row.kind != BatchUpdateTypeTokenQuota {
				continue
			}
			if deltas == nil {
				deltas = make(map[string]int)
			}
			deltas[fmt.Sprintf("%d/%d", row.kind, row.id)] = delta.quota
		}
		return deltas
	}
	return asr8MatrixReport{PID: os.Getpid(), Pending: funds(batchUpdateStores), Writing: funds(writingBatch)}
}

func asr8MatrixAssertQueue(t *testing.T, report asr8MatrixReport, cfg ASRConfig, pending, writing int) {
	t.Helper()
	expected := func(delta int) map[string]int {
		if delta == 0 {
			return nil
		}
		return map[string]int{
			fmt.Sprintf("%d/%d", BatchUpdateTypeUserQuota, cfg.OwnerID):  delta,
			fmt.Sprintf("%d/%d", BatchUpdateTypeTokenQuota, cfg.TokenID): delta,
		}
	}
	require.Equal(t, expected(pending), report.Pending, "进程 %d 待刷资金", report.PID)
	require.Equal(t, expected(writing), report.Writing, "进程 %d 正在写入的资金", report.PID)
}

const asr8MatrixSignal = "asr8qa-worker "

// TestASR8MatrixWorker 只接受通过空库检查的父进程创建的一次性标记。
// 子进程不启动监听或后台定时任务，不继承应用环境。
func TestASR8MatrixWorker(t *testing.T) {
	marker := os.Getenv("ASR8_MATRIX_WORKER")
	if marker == "" {
		t.Skip("由矩阵父进程创建")
	}
	dialect := common.DatabaseType(os.Getenv("ASR8_MATRIX_DATABASE"))
	require.Contains(t, []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL}, dialect)
	asr8MatrixConnect(t, dialect, "ASR8_MATRIX_DSN", "asr8qa", marker)
	if os.Getenv("ASR8_MATRIX_REDIS_ADDR") != "" {
		asr8MatrixConnectRedis(t, marker)
	}
	batch, err := strconv.ParseBool(os.Getenv("ASR8_MATRIX_BATCH"))
	require.NoError(t, err)
	common.BatchUpdateEnabled = batch
	input := bufio.NewScanner(os.Stdin)
	reply := func(event string, token, wallet bool) {
		r := asr8MatrixQueue()
		r.Event, r.Token, r.Wallet = event, token, wallet
		data, err := common.Marshal(r)
		require.NoError(t, err)
		_, err = fmt.Println(asr8MatrixSignal + string(data))
		require.NoError(t, err)
	}
	barrier := func(event string) {
		reply(event, false, false)
		require.True(t, input.Scan(), "父进程未释放 %s", event)
		require.Equal(t, "continue", input.Text())
	}
	ctx := t.Context()
	var active *ASRStore
	reply("ready", false, false)
	for input.Scan() {
		var step asr8MatrixCommand
		require.NoError(t, common.Unmarshal(input.Bytes(), &step))
		cfg := step.Account
		var token, wallet bool
		switch step.Op {
		case "mode":
			asr8MatrixCheckMode(t, cfg, step.Other)
		case "blocked":
			// 子进程尚未见过这个账户，且它还没有任何消费原单。
			direct, err := DirectQuotaForBilling(cfg.OwnerID, cfg.TokenID)
			require.ErrorIs(t, err, errQuotaWriteMode)
			require.False(t, direct)
			require.ErrorIs(t, SettleWalletQuota(cfg.OwnerID, 3, nil), errQuotaWriteMode)
		case "reserve":
			var tk Token
			require.NoError(t, DB.Take(&tk, "id = ? AND user_id = ?", cfg.TokenID, cfg.OwnerID).Error)
			barrier("armed")
			// 与普通请求相同的先令牌、后钱包；只补偿确实成功的那一步。
			token, err = TryReserveTokenQuota(tk.Id, tk.Key, step.Amount, tk.UnlimitedQuota)
			require.NoError(t, err)
			if token {
				wallet, err = TryReserveUserQuota(cfg.OwnerID, step.Amount)
				require.NoError(t, err)
				if !wallet {
					require.NoError(t, IncreaseTokenQuota(tk.Id, tk.Key, step.Amount))
				}
			}
		case "checkpoint":
			active, _ = asr8MatrixOpen(t, cfg)
			grant, err := asrActivateFixture(ctx, active)
			require.NoError(t, err)
			require.Len(t, grant.Streams, 2)
			require.NoError(t, active.Checkpoint(ctx, map[string]int64{"host": 16000, "guest": 16000}))
		case "close":
			require.NotNil(t, active)
			require.Equal(t, cfg.GroupRequestID, active.cfg.GroupRequestID)
			require.NoError(t, active.Close(ctx, nil, "STOPPED"))
		case "reap":
			require.NoError(t, ReapASR(ctx, 50))
		case "project":
			require.NoError(t, ProjectASRLogs(ctx, 200))
		case "release":
			amount, released, err := ReleaseTokenQuotaHold(cfg.GroupRequestID, TokenQuotaHoldReleasedByRefund)
			require.NoError(t, err)
			require.True(t, released)
			require.Equal(t, step.Amount, amount)
		case "flush":
			// 队列已分离，在第一笔 SQL 写入前让另一个进程核对主库和缓存。
			const hook = "asr8qa:flush_in_progress"
			updates := DB.Callback().Update()
			paused := false
			require.NoError(t, updates.Before("gorm:update").Register(hook, func(*gorm.DB) {
				if !paused {
					paused = true
					barrier("writing")
				}
			}))
			retryErr, commitErr := flushBatch(ctx)
			require.NoError(t, updates.Remove(hook))
			require.NoError(t, errors.Join(retryErr, commitErr))
			require.True(t, paused, "必须有待写的资金行")
		case "drain":
			require.NoError(t, drainBatch(ctx))
		case "stop":
			require.NoError(t, drainBatch(ctx))
			reply("stopped", false, false)
			return
		default:
			require.FailNow(t, "未知矩阵步骤")
		}
		reply(step.Op, token, wallet)
	}
	require.NoError(t, input.Err())
	require.FailNow(t, "父进程未正常结束矩阵")
}

type asr8MatrixProcess struct {
	cmd    *exec.Cmd
	input  io.WriteCloser
	output *bufio.Scanner
}

func asr8MatrixStartWorker(t *testing.T, dialect common.DatabaseType, cfg ASRConfig) *asr8MatrixProcess {
	t.Helper()
	st := NewASRStore(cfg)
	require.NoError(t, st.Begin(t.Context()))
	binary, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestASR8MatrixWorker$", "-test.timeout=85s")
	cmd.Env = []string{
		"ASR8_MATRIX_DATABASE=" + string(dialect), "ASR8_MATRIX_WORKER=" + cfg.GroupRequestID,
		"ASR8_MATRIX_WORKER_OWNER=" + strconv.Itoa(cfg.OwnerID), "ASR8_MATRIX_BATCH=" + strconv.FormatBool(common.BatchUpdateEnabled),
		"GOMAXPROCS=2",
	}
	if dialect == common.DatabaseTypeSQLite {
		cmd.Env = append(cmd.Env, "ASR8_MATRIX_SQLITE_PATH="+os.Getenv("ASR8_MATRIX_SQLITE_PATH"))
	} else {
		cmd.Env = append(cmd.Env, "ASR8_MATRIX_DSN="+os.Getenv("ASR8_MATRIX_DSN"))
	}
	if common.RedisEnabled {
		ok, err := common.RDB.SetNX(ctx, "asr8qa:worker:"+cfg.GroupRequestID, cfg.GroupRequestID, 2*time.Minute).Result()
		require.NoError(t, err)
		require.True(t, ok)
		cmd.Env = append(cmd.Env, "ASR8_MATRIX_REDIS_ADDR="+common.RDB.Options().Addr)
	}
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = cmd.Stdout
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	p := &asr8MatrixProcess{cmd: cmd, input: input, output: bufio.NewScanner(output)}
	ready := p.receive(t, "ready")
	require.NotEqual(t, os.Getpid(), ready.PID)
	asr8MatrixAssertQueue(t, ready, cfg, 0, 0)
	require.NoError(t, st.Close(t.Context(), nil, "STOPPED"))
	t.Logf("两个独立进程 %d、%d，批量=%t，Redis=%t", os.Getpid(), ready.PID, common.BatchUpdateEnabled, common.RedisEnabled)
	return p
}

func (p *asr8MatrixProcess) send(t *testing.T, step asr8MatrixCommand) {
	t.Helper()
	data, err := common.Marshal(step)
	require.NoError(t, err)
	_, err = fmt.Fprintln(p.input, string(data))
	require.NoError(t, err)
}

func (p *asr8MatrixProcess) proceed(t *testing.T) {
	t.Helper()
	_, err := fmt.Fprintln(p.input, "continue")
	require.NoError(t, err)
}

func (p *asr8MatrixProcess) receive(t *testing.T, event string) asr8MatrixReport {
	t.Helper()
	for p.output.Scan() {
		line := p.output.Text()
		payload, ok := strings.CutPrefix(line, asr8MatrixSignal)
		if !ok {
			t.Logf("子进程 %s", line)
			continue
		}
		var r asr8MatrixReport
		require.NoError(t, common.UnmarshalJsonStr(payload, &r))
		require.Equal(t, p.cmd.Process.Pid, r.PID)
		require.Equal(t, event, r.Event)
		return r
	}
	require.NoError(t, p.output.Err())
	require.FailNowf(t, "子进程提前退出", "等待 %s", event)
	return asr8MatrixReport{}
}

func (p *asr8MatrixProcess) run(t *testing.T, step asr8MatrixCommand) asr8MatrixReport {
	t.Helper()
	p.send(t, step)
	return p.receive(t, step.Op)
}

func (p *asr8MatrixProcess) stop(t *testing.T) {
	t.Helper()
	p.send(t, asr8MatrixCommand{Op: "stop"})
	asr8MatrixAssertQueue(t, p.receive(t, "stopped"), ASRConfig{}, 0, 0)
	require.NoError(t, p.input.Close())
	for p.output.Scan() {
		t.Logf("子进程 %s", p.output.Text())
	}
	require.NoError(t, p.output.Err())
	require.NoError(t, p.cmd.Wait())
}

func asr8TestWorkers(t *testing.T, dialect common.DatabaseType, base int) {
	t.Helper()
	for i, batch := range []bool{false, true} {
		t.Run([]string{"BatchOff", "BatchOn"}[i], func(t *testing.T) {
			oldBatch := common.BatchUpdateEnabled
			common.BatchUpdateEnabled = batch
			t.Cleanup(func() { common.BatchUpdateEnabled = oldBatch })
			asr8MatrixAssertQueue(t, asr8MatrixQueue(), ASRConfig{}, 0, 0)
			marker := asr8MatrixAccount(t, base+i, 100, 100)
			p := asr8MatrixStartWorker(t, dialect, marker)
			t.Run("V02_Modes", func(t *testing.T) {
				asr8MatrixModes(t, p, base+2+i*2)
			})
			if !batch {
				p.stop(t)
				return
			}
			for j, order := range []string{"OrdinaryFirst", "ASRFirst", "Simultaneous"} {
				t.Run("V03_Wallet/"+order, func(t *testing.T) {
					asr8MatrixCompete(t, p, base+6+j, order, false)
				})
				t.Run("V04_Token/"+order, func(t *testing.T) {
					asr8MatrixCompete(t, p, base+9+j, order, true)
				})
			}
			t.Run("V04_UnlimitedAndStrict", func(t *testing.T) {
				asr8MatrixTokenPolicies(t, p, base+12)
			})
			t.Run("V10_SharedBusiness", func(t *testing.T) {
				asr8MatrixSharedBusiness(t, p, base+20)
			})
			t.Run("V11_LostCommitReply", func(t *testing.T) {
				asr8MatrixUnknownCommit(t, p, base+13)
			})
			if common.RedisEnabled {
				for j, heat := range []string{"Cold", "Hot"} {
					t.Run("V10_V11_SharedRedis/"+heat, func(t *testing.T) {
						asr8MatrixSharedRedis(t, p, base+14+j*2, heat == "Hot")
					})
				}
			}
			t.Run("V08_CloseDuringRecovery", func(t *testing.T) {
				asr8MatrixRecover(t, p, base+18, false)
			})
			t.Run("V08_ProcessExit", func(t *testing.T) {
				asr8MatrixRecover(t, p, base+19, true)
			})
			if p.cmd.ProcessState == nil && !t.Failed() {
				p.stop(t)
			}
		})
	}
}

func asr8MatrixCheckMode(t *testing.T, direct, other ASRConfig) {
	t.Helper()
	ctx := t.Context()
	missing := direct
	missing.GroupRequestID, missing.Quote = common.NewRequestId(), ASRQuote{}
	require.ErrorIs(t, NewASRStore(missing).Begin(ctx), ErrASRInvalid)
	require.ErrorIs(t, NewASRStore(other).Begin(ctx), ErrASRRevoked)
	var count int64
	require.NoError(t, DB.Model(&ASRGroup{}).Where("group_request_id IN ?", []string{missing.GroupRequestID, other.GroupRequestID}).Count(&count).Error)
	require.Zero(t, count, "映射不能代替转写配置，其他业务不能借用入口")

	// 同一个直接户在两个实例分别打开有效组，使用不同的原号和场次。
	direct.GroupRequestID = common.NewRequestId()
	st := NewASRStore(direct)
	require.NoError(t, st.Begin(ctx))
	opened, err := st.Open(ctx, asr8MatrixIntent(direct.GroupRequestID))
	require.NoError(t, err)
	require.Len(t, opened, 2)
	require.NoError(t, st.Prepare(ctx))
	require.NoError(t, st.Close(ctx, nil, "STOPPED"))
	for _, cfg := range []ASRConfig{direct, other} {
		tk := asr8MatrixReadOwner(t, cfg).token
		require.NoError(t, SettleWalletQuota(cfg.OwnerID, 3, &SettlementToken{ID: tk.Id, Key: tk.Key}))
	}
}

func asr8MatrixModes(t *testing.T, p *asr8MatrixProcess, fixture int) {
	t.Helper()
	const directBudget = asr8MatrixJointQuota + 100
	direct := asr8MatrixAccount(t, fixture, directBudget, directBudget)
	other := asr8MatrixManagedAccount(t, fixture+1, 100, 100, QuotaWriteInherit)
	// 先模拟首笔前映射降级，再恢复原映射；阻断不能污染另一个进程的归属缓存。
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", direct.OwnerID).UpdateColumn("quota_write_mode", QuotaWriteInherit).Error)
	asr8MatrixAssertQueue(t, p.run(t, asr8MatrixCommand{Op: "blocked", Account: direct}), direct, 0, 0)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", direct.OwnerID).UpdateColumn("quota_write_mode", QuotaWriteDirect).Error)
	if common.RedisEnabled {
		asr8MatrixPrimeCache(t, direct, 0)
		asr8MatrixPrimeCache(t, other, 0)
	}
	asr8MatrixCheckMode(t, direct, other)
	child := p.run(t, asr8MatrixCommand{Op: "mode", Account: direct, Other: other})
	wantDelta := 0
	if common.BatchUpdateEnabled {
		wantDelta = -3
	}
	asr8MatrixAssertQueue(t, child, other, wantDelta, 0)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), other, wantDelta, 0)
	asr8MatrixAssertRemaining(t, direct, directBudget-6, directBudget-6)
	asr8MatrixAssertRemaining(t, other, 94-2*wantDelta, 94-2*wantDelta)
	asr8MatrixAssertCache(t, direct, directBudget-6, directBudget-6, 6)
	asr8MatrixAssertCache(t, other, 94, 94, 6)
	if common.BatchUpdateEnabled {
		p.send(t, asr8MatrixCommand{Op: "flush"})
		asr8MatrixAssertQueue(t, p.receive(t, "writing"), other, 0, -3)
		asr8MatrixAssertQueue(t, asr8MatrixQueue(), other, -3, 0)
		asr8MatrixAssertRemaining(t, other, 100, 100)
		p.proceed(t)
		asr8MatrixAssertQueue(t, p.receive(t, "flush"), other, 0, 0)
	} else {
		asr8MatrixAssertQueue(t, p.run(t, asr8MatrixCommand{Op: "drain"}), other, 0, 0)
	}
	asr8MatrixAssertRemaining(t, other, 94-wantDelta, 94-wantDelta)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), other, wantDelta, 0)
	require.NoError(t, drainBatch(t.Context()))
	asr8MatrixAssertRemaining(t, other, 94, 94)
	asr8MatrixAssertRemaining(t, direct, directBudget-6, directBudget-6)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), other, 0, 0)
}

func asr8MatrixAssertCache(t *testing.T, cfg ASRConfig, wallet, remaining, used int) {
	t.Helper()
	if !common.RedisEnabled {
		return
	}
	user, err := cacheGetUserBase(cfg.OwnerID)
	require.NoError(t, err)
	token, err := cacheGetTokenByKey(asr8MatrixReadOwner(t, cfg).token.Key)
	require.NoError(t, err)
	require.Equal(t, cfg.TokenID, token.Id)
	require.True(t, token.Hidden)
	require.Empty(t, token.Group)
	require.Equal(t, wallet, user.Quota)
	require.Equal(t, remaining, token.RemainQuota)
	require.Equal(t, used, token.UsedQuota)
}

func asr8MatrixCompete(t *testing.T, p *asr8MatrixProcess, fixture int, order string, finite bool) {
	t.Helper()
	wallet, limit, request := 100, 200, 60
	if finite {
		wallet, limit, request = 2*asr8MatrixJointQuota, asr8MatrixJointQuota, asr8MatrixJointQuota
	}
	cfg := asr8MatrixAccount(t, fixture, wallet, limit)
	if !finite {
		// 每路每秒 6，五秒联合上限 60，剩 40 时只能双路各预留 3 秒。
		cfg.QuotaPerSecond, cfg.Quote = 6, asrTestQuote(6)
	}
	if common.RedisEnabled {
		asr8MatrixPrimeCache(t, cfg, 0)
	}
	st, opened := asr8MatrixOpen(t, cfg)
	ctx := t.Context()
	p.send(t, asr8MatrixCommand{Op: "reserve", Account: cfg, Amount: request})
	asr8MatrixAssertQueue(t, p.receive(t, "armed"), cfg, 0, 0)
	var ordinary asr8MatrixReport
	var grant asrlive.Grant
	var asrErr error
	switch order {
	case "OrdinaryFirst":
		p.proceed(t)
		ordinary = p.receive(t, "reserve")
		require.True(t, ordinary.Wallet)
		asr8MatrixAssertRemaining(t, cfg, wallet-request, limit-request)
		grant, asrErr = asrActivateFixture(ctx, st)
	case "ASRFirst":
		grant, asrErr = asrActivateFixture(ctx, st)
		require.NoError(t, asrErr)
		asr8MatrixAssertRemaining(t, cfg, wallet-request, limit-request)
		p.proceed(t)
		ordinary = p.receive(t, "reserve")
		require.False(t, ordinary.Wallet)
	case "Simultaneous":
		// 两边均已进入资金请求，等 ASR 事务即将读取钱包才释放普通预扣。
		// SQLite 的 BEGIN IMMEDIATE 已持有写锁，绝不能在这里等待对方提交。
		const hook = "asr8qa:competing_reservations"
		queries := DB.Callback().Query()
		started := false
		require.NoError(t, queries.Before("gorm:query").Register(hook, func(tx *gorm.DB) {
			if !started && tx.Statement.Table == "users" {
				started = true
				p.proceed(t)
			}
		}))
		grant, asrErr = asrActivateFixture(ctx, st)
		require.NoError(t, queries.Remove(hook))
		require.True(t, started)
		ordinary = p.receive(t, "reserve")
	default:
		require.FailNow(t, "未指定竞争顺序")
	}

	ordinaryHeld, asrHeld, end := 0, request, int64(80000)
	if ordinary.Wallet {
		ordinaryHeld = request
		asrHeld, end = 36, 3*asr8MatrixSecondSamples
	}
	if finite {
		require.Equal(t, ordinary.Token, ordinary.Wallet, "令牌失败不得再扣钱包")
		end = asr8MatrixSecondSamples
		if ordinary.Wallet {
			asrHeld = 0
			require.ErrorIs(t, asrErr, ErrASRToken)
			asr8MatrixAssertDenied(t, cfg, grant)
		}
	} else {
		require.True(t, ordinary.Token, "钱包不足时应只补偿成功的令牌预扣")
	}
	if asrHeld > 0 {
		require.NoError(t, asrErr)
		asr8MatrixAssertGrant(t, opened, grant, end)
		ledger := asr8MatrixReadLedger(t, cfg)
		require.Len(t, ledger.streams, 2)
		require.Len(t, ledger.segments, 2)
		for _, part := range ledger.segments {
			require.Equal(t, end, part.AuthorizedEnd)
			require.EqualValues(t, asrHeld/2, part.Reserved)
			require.Equal(t, "wallet", part.FundingType)
			require.Zero(t, part.Charged+part.Released+part.Uncovered)
		}
	}
	total := ordinaryHeld + asrHeld
	require.LessOrEqual(t, total, min(wallet, limit))
	asr8MatrixAssertRemaining(t, cfg, wallet-total, limit-total)
	require.Equal(t, total, asr8MatrixReadOwner(t, cfg).token.UsedQuota)
	asr8MatrixAssertCache(t, cfg, wallet-total, limit-total, total)
	asr8MatrixAssertQueue(t, ordinary, cfg, 0, 0)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), cfg, 0, 0)

	// 两路均未送音。重复关单后，普通预扣仍在，只有赢家可以原额退回。
	for range 2 {
		require.NoError(t, st.Close(ctx, nil, "STOPPED"))
	}
	asr8MatrixAssertRemaining(t, cfg, wallet-ordinaryHeld, limit-ordinaryHeld)
	ledger := asr8MatrixReadLedger(t, cfg)
	for _, part := range ledger.segments {
		require.Equal(t, part.Reserved, part.Released)
		require.Zero(t, part.Charged+part.Uncovered)
	}
	if ordinaryHeld != 0 {
		tk := asr8MatrixReadOwner(t, cfg).token
		require.NoError(t, SettleWalletQuota(cfg.OwnerID, -ordinaryHeld, &SettlementToken{ID: tk.Id, Key: tk.Key}))
	}
	asr8MatrixAssertRemaining(t, cfg, wallet, limit)
	require.Zero(t, asr8MatrixReadOwner(t, cfg).token.UsedQuota)
	asr8MatrixAssertCache(t, cfg, wallet, limit, 0)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), cfg, 0, 0)
	t.Logf("普通预扣 %d，双路联合预留 %d，零帧收尾与退款后钱包 %d，令牌 %d", ordinaryHeld, asrHeld, wallet, limit)
}

func asr8MatrixTokenPolicies(t *testing.T, p *asr8MatrixProcess, fixture int) {
	t.Helper()
	const ordinary = 22
	cfg := asr8MatrixAccount(t, fixture, ordinary+asr8MatrixJointQuota, 0)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", cfg.TokenID).Update("unlimited_quota", true).Error)
	if common.RedisEnabled {
		asr8MatrixPrimeCache(t, cfg, 0)
	}
	sub := Token{Id: cfg.TokenID + 10000, UserId: cfg.OwnerID, Key: fmt.Sprintf("asr8qa-child-%d", cfg.OwnerID),
		Name: "asr8qa-child", ExpiredTime: -1, StrictQuotaCap: true, RemainQuota: 22, Status: common.TokenStatusEnabled}
	require.NoError(t, DB.Create(&sub).Error)
	direct, err := directQuotaForAccount(DB, cfg.OwnerID, sub.Id)
	require.NoError(t, err)
	require.True(t, direct)
	invalid := cfg
	invalid.TokenID = sub.Id
	require.ErrorIs(t, NewASRStore(invalid).Begin(t.Context()), ErrASRRevoked)
	hold := ReserveTokenQuotaHoldRequest{
		HoldID: cfg.GroupRequestID, UserID: cfg.OwnerID, TokenID: sub.Id, Quota: 22,
		Source: TokenQuotaHoldSourceTask, RequestID: "asr8qa-" + cfg.GroupRequestID,
	}
	for range 2 {
		reserved, err := ReserveTokenQuotaHold(hold)
		require.NoError(t, err)
		require.True(t, reserved)
	}
	inFlight, err := GetTokenQuotaInFlight(cfg.OwnerID, sub.Id)
	require.NoError(t, err)
	require.EqualValues(t, 1, inFlight.ActiveCount)
	require.Equal(t, 22, inFlight.InFlightQuota)
	require.Zero(t, getTokenFromDB(t, sub.Id).RemainQuota)
	p.send(t, asr8MatrixCommand{Op: "reserve", Account: cfg, Amount: ordinary})
	p.receive(t, "armed")
	p.proceed(t)
	r := p.receive(t, "reserve")
	require.True(t, r.Token && r.Wallet)
	asr8MatrixAssertQueue(t, r, cfg, 0, 0)
	asr8MatrixAssertRemaining(t, cfg, asr8MatrixJointQuota, -ordinary)
	st, opened := asr8MatrixOpen(t, cfg)
	grant, err := asrActivateFixture(t.Context(), st)
	require.NoError(t, err)
	asr8MatrixAssertGrant(t, opened, grant, asr8MatrixSecondSamples)
	asr8MatrixAssertRemaining(t, cfg, 0, -ordinary-asr8MatrixJointQuota)
	require.Equal(t, ordinary+asr8MatrixJointQuota, asr8MatrixReadOwner(t, cfg).token.UsedQuota)
	require.NoError(t, st.Close(t.Context(), map[string]int64{"host": asr8MatrixUnitSamples, "guest": 0}, "STOPPED"))
	asr8MatrixAssertRemaining(t, cfg, asr8MatrixSecondQuota, -ordinary-asr8MatrixSecondQuota)
	asr8MatrixAssertCache(t, cfg, asr8MatrixSecondQuota, -ordinary-asr8MatrixSecondQuota, ordinary+asr8MatrixSecondQuota)
	r = p.run(t, asr8MatrixCommand{Op: "release", Account: cfg, Amount: 22})
	asr8MatrixAssertQueue(t, r, cfg, 0, 0)
	quota, released, err := ReleaseTokenQuotaHold(hold.HoldID, TokenQuotaHoldReleasedByRefund)
	require.NoError(t, err)
	require.False(t, released)
	require.Zero(t, quota)
	inFlight, err = GetTokenQuotaInFlight(cfg.OwnerID, sub.Id)
	require.NoError(t, err)
	require.Zero(t, inFlight.ActiveCount)
	require.Zero(t, inFlight.InFlightQuota)
	after := getTokenFromDB(t, sub.Id)
	require.Equal(t, 22, after.RemainQuota)
	require.Zero(t, after.UsedQuota)
	asr8MatrixAssertRemaining(t, cfg, asr8MatrixSecondQuota, -ordinary-asr8MatrixSecondQuota)
	tk := asr8MatrixReadOwner(t, cfg).token
	require.NoError(t, SettleWalletQuota(cfg.OwnerID, -ordinary, &SettlementToken{ID: tk.Id, Key: tk.Key}))
	asr8MatrixAssertRemaining(t, cfg, ordinary+asr8MatrixSecondQuota, -asr8MatrixSecondQuota)
	require.Equal(t, asr8MatrixSecondQuota, asr8MatrixReadOwner(t, cfg).token.UsedQuota)
	asr8MatrixAssertCache(t, cfg, ordinary+asr8MatrixSecondQuota, -asr8MatrixSecondQuota, asr8MatrixSecondQuota)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), cfg, 0, 0)
}

func asr8MatrixUnknownCommit(t *testing.T, p *asr8MatrixProcess, fixture int) {
	t.Helper()
	cfg := asr8MatrixAccount(t, fixture, asr8MatrixJointQuota, asr8MatrixJointQuota)
	st, _ := asr8MatrixOpen(t, cfg)
	if common.RedisEnabled {
		asr8MatrixPrimeCache(t, cfg, 0)
	}

	ctx := t.Context()
	// 分段已写入事务，钱包 UPDATE 失败。必须整体回滚，且不能转入批量队列。
	const hook = "asr8qa:wallet_write_timeout"
	updates := DB.Callback().Update()
	require.NoError(t, updates.Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" {
			tx.AddError(context.DeadlineExceeded)
		}
	}))
	denied, err := asrActivateFixture(ctx, st)
	require.NoError(t, updates.Remove(hook))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	asr8MatrixAssertDenied(t, cfg, denied)
	asr8MatrixAssertRemaining(t, cfg, asr8MatrixJointQuota, asr8MatrixJointQuota)
	asr8MatrixAssertCache(t, cfg, asr8MatrixJointQuota, asr8MatrixJointQuota, 0)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), cfg, 0, 0)

	// 同一组确认回滚后才重试。这次 COMMIT 成功，但调用方收不到确认。
	db := DB
	pool, err := db.DB()
	require.NoError(t, err)
	plain := db.WithContext(ctx)
	plain.Statement.ConnPool = pool
	DB, _ = loseASRTestCommitReply(t, plain)
	err = st.Prepare(ctx)
	DB = db
	require.ErrorIs(t, err, ErrSettlementCommitUnknown)
	asr8MatrixAssertRemaining(t, cfg, 0, 0)
	ledger := asr8MatrixReadLedger(t, cfg)
	require.Equal(t, "preparing", ledger.group.State)
	require.Len(t, ledger.segments, 2)
	for _, part := range ledger.segments {
		require.EqualValues(t, asr8MatrixSecondQuota, part.Reserved)
		require.Zero(t, part.Charged+part.Released)
	}
	// 已停止新增权限的账户，原单仍必须可按凭据归属回收。
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("user_id = ?", cfg.OwnerID).
		UpdateColumn("revoked_at", common.GetTimestamp()).Error)
	another := cfg
	another.GroupRequestID = common.NewRequestId()
	require.ErrorIs(t, NewASRStore(another).Begin(ctx), ErrASRRevoked)
	require.NoError(t, DB.Model(&ASRGroup{}).Where("id = ?", ledger.group.ID).UpdateColumn("lease_until", 1).Error)
	for range 2 {
		asr8MatrixAssertQueue(t, p.run(t, asr8MatrixCommand{Op: "reap"}), cfg, 0, 0)
	}
	recovered := asr8MatrixReadLedger(t, cfg)
	require.Equal(t, "closed", recovered.group.State)
	require.Equal(t, "LEASE_EXPIRED", recovered.group.StopReason)
	asr8MatrixAssertRemaining(t, cfg, asr8MatrixJointQuota, asr8MatrixJointQuota)
	require.NoError(t, st.Close(ctx, nil, "STOPPED"))
	require.Equal(t, recovered, asr8MatrixReadLedger(t, cfg))
	asr8MatrixAssertRemaining(t, cfg, asr8MatrixJointQuota, asr8MatrixJointQuota)
	receipt, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	require.Len(t, receipt.Streams, 2)
	for _, line := range receipt.Streams {
		require.EqualValues(t, asr8MatrixSecondQuota, line.Released)
		require.Zero(t, line.Charged+line.Pending+line.Uncovered)
	}
	if common.RedisEnabled {
		user, err := GetUserCache(cfg.OwnerID)
		require.NoError(t, err)
		require.Equal(t, asr8MatrixJointQuota, user.Quota)
		tk, err := GetTokenByKey(asr8MatrixReadOwner(t, cfg).token.Key, false)
		require.NoError(t, err)
		require.Equal(t, asr8MatrixJointQuota, tk.RemainQuota)
		asr8MatrixAssertCache(t, cfg, asr8MatrixJointQuota, asr8MatrixJointQuota, 0)
	}
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), cfg, 0, 0)
}

func asr8MatrixSharedBusiness(t *testing.T, p *asr8MatrixProcess, fixture int) {
	t.Helper()
	ctx := t.Context()
	// 沿用图片任务的合成报价和本地执行表，不启动处理器或投递上游。
	oldCap := constant.MaxImageTasksPerUser
	constant.MaxImageTasksPerUser = constant.DefaultMaxImageTasksPerUser
	t.Cleanup(func() { constant.MaxImageTasksPerUser = oldCap })
	direct := asr8MatrixAccount(t, fixture, 1100, 1100)
	enterprise := asr8MatrixManagedAccount(t, fixture+1, 100, 100, QuotaWriteInherit)
	imageOwner, imageToken := direct.OwnerID+2, direct.TokenID+2
	seedCriticalFundOwner(t, imageOwner, imageToken, common.TokenStatusEnabled, -1, 100, false)
	if common.RedisEnabled {
		asr8MatrixPrimeCache(t, direct, 0)
	}
	now := common.GetTimestamp()
	sub := UserSubscription{UserId: enterprise.OwnerID, AmountTotal: 30, AmountUsed: 10,
		StartTime: now - 60, EndTime: now + 3600, Status: "active"}
	require.NoError(t, DB.Create(&sub).Error)
	child := Token{Id: enterprise.TokenID + 10000, UserId: enterprise.OwnerID, Key: fmt.Sprintf("asr8qa-job-%d", enterprise.OwnerID),
		Name: "asr8qa-job", ExpiredTime: -1, StrictQuotaCap: true, RemainQuota: 22, Status: common.TokenStatusEnabled}
	require.NoError(t, DB.Create(&child).Error)

	p.send(t, asr8MatrixCommand{Op: "checkpoint", Account: direct})
	price := criticalFundPrice(t, true)
	out, err := reserveCriticalFundCase(imageOwner, imageToken, "asr8qa-image", price)
	require.NoError(t, err)
	require.False(t, out.Replayed)
	require.Equal(t, FundingSourceWallet, out.FundingSource)
	require.Equal(t, 42, out.AppliedReserveQuota)
	asr8MatrixAssertQueue(t, p.receive(t, "checkpoint"), direct, 0, 0)
	asr8MatrixAssertRemaining(t, direct, 0, 0)
	replay, err := reserveCriticalFundCase(imageOwner, imageToken, "asr8qa-image", price)
	require.NoError(t, err)
	require.True(t, replay.Replayed)
	require.Equal(t, out.Execution.ID, replay.Execution.ID)
	require.Equal(t, 58, getUserQuotaFromDB(t, imageOwner))
	require.Equal(t, 58, getTokenFromDB(t, imageToken).RemainQuota)

	// 企业订阅独立结算，严格子令牌的异步任务失败后由另一实例释放。
	require.NoError(t, PostConsumeUserSubscriptionDelta(sub.Id, 12))
	require.ErrorIs(t, PostConsumeUserSubscriptionDelta(sub.Id, 9), ErrSubscriptionAllowanceExceeded)
	require.NoError(t, PostConsumeUserSubscriptionDelta(sub.Id, -4))
	require.EqualValues(t, 18, getSubscriptionResetSub(t, sub.Id).AmountUsed)
	ok, err := ReserveTokenQuotaHold(ReserveTokenQuotaHoldRequest{
		HoldID: enterprise.GroupRequestID, UserID: enterprise.OwnerID, TokenID: child.Id,
		Quota: 22, Source: TokenQuotaHoldSourceTask, RequestID: "job-" + enterprise.GroupRequestID,
	})
	require.NoError(t, err)
	require.True(t, ok)
	require.Zero(t, getTokenFromDB(t, child.Id).RemainQuota)
	asr8MatrixAssertQueue(t, p.run(t, asr8MatrixCommand{Op: "release", Account: enterprise, Amount: 22}), enterprise, 0, 0)
	require.Equal(t, 22, getTokenFromDB(t, child.Id).RemainQuota)
	require.Zero(t, getTokenFromDB(t, child.Id).UsedQuota)

	// 仅执行充值预约与入账事务。合成订单重复确认只能增加一次钱包额度。
	order := ReserveExternalRechargeRequest{OrderNo: fmt.Sprintf("asr8qa-%d", enterprise.OwnerID), NewApiUserId: enterprise.OwnerID,
		Quota: 13, AmountCents: 1, Currency: "CNY", PaymentProvider: "fixture"}
	reserved, err := ReserveExternalRecharge(ctx, order)
	require.NoError(t, err)
	require.True(t, reserved.Reserved && !reserved.Duplicate)
	asr8MatrixAssertRemaining(t, enterprise, 100, 100)
	credit := CreditExternalRechargeRequest{OrderNo: order.OrderNo, NewApiUserId: order.NewApiUserId,
		Quota: order.Quota, AmountCents: order.AmountCents, Currency: order.Currency, PaymentProvider: order.PaymentProvider,
		TransactionId: "fixture-" + order.OrderNo, PaidAt: now}
	for attempt := range 2 {
		var result *CreditExternalRechargeResult
		require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
			var err error
			result, err = ConsumeReservedQuotaTx(ctx, tx, credit)
			return err
		}))
		require.Equal(t, attempt == 0, result.Credited)
		require.Equal(t, attempt == 1, result.Duplicate)
	}
	asr8MatrixAssertRemaining(t, enterprise, 113, 100)

	won, claimed, err := TryClaimImageTaskExecution(ImageTaskLeaseClaim{
		ExecutionID: out.Execution.ID, Owner: "asr8qa", Now: now, LeaseUntil: now + 30,
	})
	require.NoError(t, err)
	require.True(t, won)
	finalize := ImageTaskFinalizeCommand{ExecutionID: claimed.ID, FromState: ImageTaskStateQueued, ToState: ImageTaskStateFailed,
		LeaseOwner: claimed.LeaseOwner, LeaseGeneration: claimed.LeaseGeneration, Now: now, SettleAmount: -42}
	for attempt := range 2 {
		won, err := FinalizeImageTask(ctx, finalize)
		require.NoError(t, err)
		require.Equal(t, attempt == 0, won)
	}
	require.Equal(t, 100, getUserQuotaFromDB(t, imageOwner))
	require.Equal(t, 100, getTokenFromDB(t, imageToken).RemainQuota)
	require.Zero(t, getTokenFromDB(t, imageToken).UsedQuota)
	asr8MatrixAssertRemaining(t, direct, 0, 0)
	asr8MatrixAssertCache(t, direct, 0, 0, 1100)
	asr8MatrixAssertQueue(t, p.run(t, asr8MatrixCommand{Op: "close", Account: direct}), direct, 0, 0)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), direct, 0, 0)
	asr8MatrixAssertRemaining(t, direct, 880, 880)
	asr8MatrixAssertCache(t, direct, 880, 880, 220)
}

func asr8MatrixSharedRedis(t *testing.T, p *asr8MatrixProcess, fixture int, hot bool) {
	t.Helper()
	ctx := t.Context()
	direct := asr8MatrixAccount(t, fixture, 1122, 1122)
	other := asr8MatrixManagedAccount(t, fixture+1, 100, 100, QuotaWriteInherit)
	asr8MatrixPrimeCache(t, direct, 0)
	if hot {
		asr8MatrixPrimeCache(t, other, 0)
	}
	st, opened := asr8MatrixOpen(t, direct)
	p.send(t, asr8MatrixCommand{Op: "reserve", Account: other, Amount: 60})
	p.receive(t, "armed")
	p.proceed(t)
	grant, err := asrActivateFixture(ctx, st)
	require.NoError(t, err)
	asr8MatrixAssertGrant(t, opened, grant, 80000)
	child := p.receive(t, "reserve")
	require.True(t, child.Token && child.Wallet)
	asr8MatrixAssertQueue(t, child, other, -60, 0)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), other, 0, 0)
	asr8MatrixAssertRemaining(t, other, 100, 100)
	asr8MatrixAssertCache(t, other, 40, 40, 60)
	asr8MatrixAssertRemaining(t, direct, 22, 22)
	asr8MatrixAssertCache(t, direct, 22, 22, 1100)

	// 另一进程仍有 60 待刷，自己的缓存客户端断开。直接账户已提交的 22
	// 不得因 Redis 恢复后仍看到旧快照而再次预占，其他账户的哈希仍应保留。
	tk := asr8MatrixReadOwner(t, direct).token
	live := common.RDB
	offline := redis.NewClient(&redis.Options{Addr: live.Options().Addr})
	require.NoError(t, offline.Close())
	common.RDB = offline
	err = SettleWalletQuota(direct.OwnerID, 22, &SettlementToken{ID: tk.Id, Key: tk.Key})
	common.RDB = live
	require.NoError(t, err)
	asr8MatrixAssertRemaining(t, direct, 0, 0)
	asr8MatrixAssertCache(t, direct, 22, 22, 1100)
	for _, reserve := range []func() (bool, error){
		func() (bool, error) { return TryReserveUserQuota(direct.OwnerID, 1) },
		func() (bool, error) { return TryReserveTokenQuota(tk.Id, tk.Key, 1, false) },
	} {
		ok, err := reserve()
		require.NoError(t, err)
		require.False(t, ok)
	}
	available, err := GetUserQuota(direct.OwnerID, false)
	require.NoError(t, err)
	require.Zero(t, available)
	token, err := GetTokenByKey(tk.Key, false)
	require.NoError(t, err)
	require.Zero(t, token.RemainQuota)
	sent := map[string]int64{"host": 16000, "guest": 16000}
	denied, err := st.Grant(ctx, grant.GrantSeq, sent)
	require.ErrorIs(t, err, ErrASRCredits)
	require.Empty(t, denied.Streams)
	require.Equal(t, grant.GrantSeq, asr8MatrixReadLedger(t, direct).group.GrantSeq)
	asr8MatrixAssertCache(t, other, 40, 40, 60)

	// 单独推进这两个合成缓存的过期点，冷读后只能发布主库当前计数。
	for _, key := range []string{getUserCacheKey(direct.OwnerID), getTokenCacheKey(tk.Key)} {
		expired, err := live.Expire(ctx, key, 0).Result()
		require.NoError(t, err)
		require.True(t, expired)
	}
	_, err = GetUserCache(direct.OwnerID)
	require.NoError(t, err)
	_, err = GetTokenByKey(tk.Key, false)
	require.NoError(t, err)
	asr8MatrixAssertCache(t, direct, 0, 0, 1122)
	require.NoError(t, st.Close(ctx, sent, "STOPPED"))
	asr8MatrixAssertRemaining(t, direct, 880, 880)
	asr8MatrixAssertCache(t, direct, 880, 880, 242)
	UpdateUserUsedQuotaAndRequestCount(direct.OwnerID, 22)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), direct, 0, 0)

	// 甲已把 60 从待刷队列分离，乙仍能按共享缓存拒绝超额请求、接收结算
	// 及部分退款。此时两个进程各有独立的未入库资金。
	p.send(t, asr8MatrixCommand{Op: "flush"})
	asr8MatrixAssertQueue(t, p.receive(t, "writing"), other, 0, -60)
	asr8MatrixAssertRemaining(t, other, 100, 100)
	otherToken := asr8MatrixReadOwner(t, other).token
	ok, err := TryReserveUserQuota(other.OwnerID, 41)
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = TryReserveTokenQuota(otherToken.Id, otherToken.Key, 41, false)
	require.NoError(t, err)
	require.False(t, ok)
	for _, delta := range []int{9, -4} {
		require.NoError(t, SettleWalletQuota(other.OwnerID, delta, &SettlementToken{ID: otherToken.Id, Key: otherToken.Key}))
	}
	UpdateUserUsedQuotaAndRequestCount(other.OwnerID, 65)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), other, -5, 0)
	asr8MatrixAssertCache(t, other, 35, 35, 65)
	p.proceed(t)
	asr8MatrixAssertQueue(t, p.receive(t, "flush"), other, 0, 0)
	asr8MatrixAssertRemaining(t, other, 40, 40)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), other, -5, 0)
	asr8MatrixAssertCache(t, other, 35, 35, 65)
	// 使用实际关停入口排清本进程，不等待下一次定时写账。
	stop := InitBatchUpdater()
	shutdown, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	require.NoError(t, stop(shutdown))
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), other, 0, 0)
	asr8MatrixAssertRemaining(t, other, 35, 35)
	otherRows := asr8MatrixReadOwner(t, other)
	require.Equal(t, 65, otherRows.token.UsedQuota)
	require.Equal(t, 65, otherRows.user.UsedQuota)
	require.Equal(t, 1, otherRows.user.RequestCount)
	asr8MatrixAssertCache(t, other, 35, 35, 65)
	asr8MatrixAssertRemaining(t, direct, 880, 880)
	asr8MatrixAssertCache(t, direct, 880, 880, 242)
	directRows := asr8MatrixReadOwner(t, direct)
	require.Equal(t, 242, directRows.user.UsedQuota)
	require.Equal(t, 3, directRows.user.RequestCount)
}

func asr8MatrixRecover(t *testing.T, p *asr8MatrixProcess, fixture int, crash bool) {
	t.Helper()
	ctx := t.Context()
	const fullHold = 5 * asr8MatrixJointQuota
	const budget = 2 * fullHold
	cfg := asr8MatrixAccount(t, fixture, budget, budget)
	if common.RedisEnabled {
		asr8MatrixPrimeCache(t, cfg, 0)
	}
	// 子进程从建单到确认一秒样本，下一次进度尚未报告。
	asr8MatrixAssertQueue(t, p.run(t, asr8MatrixCommand{Op: "checkpoint", Account: cfg}), cfg, 0, 0)
	before := asr8MatrixReadLedger(t, cfg)
	require.Equal(t, "active", before.group.State)
	require.Len(t, before.streams, 2)
	for _, line := range before.streams {
		require.EqualValues(t, 16000, line.DurableEnd)
		require.EqualValues(t, 550, line.Reserved)
		require.Zero(t, line.Charged+line.Released)
	}
	asr8MatrixAssertRemaining(t, cfg, budget-fullHold, budget-fullHold)
	asr8MatrixAssertCache(t, cfg, budget-fullHold, budget-fullHold, fullHold)
	other := cfg
	other.GroupRequestID = common.NewRequestId()
	second := NewASRStore(other)
	require.NoError(t, second.Begin(ctx))
	_, err := second.Open(ctx, asr8MatrixIntent("other"))
	require.ErrorIs(t, err, ErrASRConflict)
	if crash {
		require.NoError(t, p.cmd.Process.Kill())
		require.Error(t, p.cmd.Wait())
	}
	require.NoError(t, ReapASR(ctx, 50))
	require.Equal(t, before, asr8MatrixReadLedger(t, cfg), "租约未到期时不得抢占")
	asr8MatrixAssertRemaining(t, cfg, budget-fullHold, budget-fullHold)
	require.NoError(t, DB.Model(&ASRGroup{}).Where("id = ?", before.group.ID).UpdateColumn("lease_until", 1).Error)
	if crash {
		require.NoError(t, ReapASR(ctx, 50))
	} else {
		// 回收已认领尚未结账，原进程按原代次关单。不能靠随机调度碰撞。
		const hook = "asr8qa:reaper_claimed"
		updates := DB.Callback().Update()
		claimed := false
		require.NoError(t, updates.After("gorm:update").Register(hook, func(tx *gorm.DB) {
			if !claimed && tx.Statement.Table == "realtime_asr_groups" && tx.RowsAffected == 1 {
				claimed = true
				asr8MatrixAssertQueue(t, p.run(t, asr8MatrixCommand{Op: "close", Account: cfg}), cfg, 0, 0)
			}
		}))
		err = ReapASR(ctx, 50)
		require.NoError(t, updates.Remove(hook))
		require.NoError(t, err)
		require.True(t, claimed)
	}
	require.NoError(t, ReapASR(ctx, 50))
	ledger := asr8MatrixReadLedger(t, cfg)
	pendingPerStream := 0
	if crash {
		pendingPerStream = asr8MatrixSecondQuota
		require.Equal(t, "review_hold", ledger.group.State)
		require.Equal(t, "LEASE_EXPIRED", ledger.group.StopReason)
	} else {
		require.Equal(t, "closed", ledger.group.State)
		require.Equal(t, "STOPPED", ledger.group.StopReason)
	}
	rec, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, cfg.GroupRequestID)
	require.NoError(t, err)
	require.Equal(t, !crash, rec.Final)
	require.Len(t, rec.Streams, 2)
	for _, line := range rec.Streams {
		one, err := GetASRReceipt(ctx, cfg.OwnerID, cfg.TokenID, cfg.ProductCode, line.RequestID)
		require.NoError(t, err)
		require.Equal(t, rec.Final, one.Final)
		require.Equal(t, []ASRReceiptStream{line}, one.Streams)
		require.EqualValues(t, 16000, line.ConfirmedSamples)
		require.EqualValues(t, 1, line.BilledSeconds)
		require.EqualValues(t, asr8MatrixSecondQuota, line.Charged)
		require.EqualValues(t, fullHold/2, line.Reserved)
		require.Equal(t, line.Reserved, line.Charged+line.Released+line.Pending)
		require.Zero(t, line.Uncovered)
		require.True(t, line.NeedsReview)
		require.EqualValues(t, pendingPerStream, line.Pending, "只有活动进程退出时才保留未确认的一秒")
		require.EqualValues(t, fullHold/2-asr8MatrixSecondQuota-pendingPerStream, line.Released)
	}
	require.Len(t, ledger.segments, 2)
	for _, part := range ledger.segments {
		require.EqualValues(t, fullHold/2, part.Reserved)
		require.EqualValues(t, asr8MatrixSecondQuota, part.Charged)
		require.EqualValues(t, fullHold/2-asr8MatrixSecondQuota-pendingPerStream, part.Released)
		require.Zero(t, part.Uncovered)
		if crash {
			require.Equal(t, "open", part.State)
			require.Zero(t, part.SettledAt)
		} else {
			require.Equal(t, "closed", part.State)
		}
	}
	held := asr8MatrixJointQuota + 2*pendingPerStream
	balance := budget - held
	asr8MatrixAssertRemaining(t, cfg, balance, balance)
	asr8MatrixAssertCache(t, cfg, balance, balance, held)
	// 错误代次和迟到的进度不能覆盖已结位置。原代次重复关单必须幂等。
	wrong := NewASRStore(cfg)
	require.ErrorIs(t, wrong.Close(ctx, nil, "STOPPED"), ErrASRConflict)
	old := &ASRStore{cfg: cfg, fence: before.group.Fence}
	require.ErrorIs(t, old.Checkpoint(ctx, map[string]int64{"host": 32000, "guest": 32000}), ErrASRRevoked)
	require.NoError(t, old.Close(ctx, nil, "STOPPED"))
	require.Equal(t, ledger, asr8MatrixReadLedger(t, cfg))
	owner := asr8MatrixReadOwner(t, cfg)
	require.Equal(t, held, owner.token.UsedQuota)
	if crash {
		require.Zero(t, owner.user.UsedQuota)
		require.Zero(t, owner.user.RequestCount)
		require.Zero(t, owner.channel.UsedQuota)
	} else {
		require.Equal(t, asr8MatrixJointQuota, owner.user.UsedQuota)
		require.Equal(t, 2, owner.user.RequestCount)
		require.EqualValues(t, asr8MatrixJointQuota, owner.channel.UsedQuota)
	}
	_, err = second.Open(ctx, asr8MatrixIntent("other"))
	require.NoError(t, err)
	_, err = asrActivateFixture(ctx, second)
	require.NoError(t, err)
	require.NoError(t, second.Seal(ctx, nil, "STOPPED"))
	require.NoError(t, second.Close(ctx, nil, "STOPPED"))
	asr8MatrixAssertRemaining(t, cfg, balance, balance)
	asr8MatrixAssertQueue(t, asr8MatrixQueue(), cfg, 0, 0)
	if crash && !common.RedisEnabled {
		// 待核尾段不可作为最终原单投递，重复回收与投递都不动余额。
		require.NoError(t, ProjectASRLogs(ctx, 200))
		var count int64
		require.NoError(t, LOG_DB.Model(&Log{}).Where("user_id = ?", cfg.OwnerID).Count(&count).Error)
		require.Zero(t, count)
	} else if !common.RedisEnabled {
		// Redis 分支的分路由随后的独立日志库矩阵统一核对。此处验证同库重投。
		// 同库日志写入超时令投递事务回滚，已结主账保持原值。
		const hook = "asr8qa:log_write_timeout"
		creates := LOG_DB.Callback().Create()
		require.NoError(t, creates.Before("gorm:create").Register(hook, func(tx *gorm.DB) {
			if log, ok := tx.Statement.Dest.(*Log); ok && log.UserId == cfg.OwnerID {
				tx.AddError(context.DeadlineExceeded)
			}
		}))
		err = ProjectASRLogs(ctx, 200)
		require.NoError(t, creates.Remove(hook))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, owner.user.Quota, asr8MatrixReadOwner(t, cfg).user.Quota)
		for _, line := range asr8MatrixReadLedger(t, cfg).streams {
			require.Equal(t, "pending", line.ProjectionState)
			require.Equal(t, 1, line.RetryCount)
			require.Positive(t, line.NextRetryAt)
		}
		var count int64
		require.NoError(t, LOG_DB.Model(&Log{}).Where("user_id = ?", cfg.OwnerID).Count(&count).Error)
		require.Zero(t, count)
		require.NoError(t, DB.Model(&ASRStream{}).Where("group_id = ?", ledger.group.ID).
			UpdateColumn("next_retry_at", 0).Error)
		asr8MatrixAssertQueue(t, p.run(t, asr8MatrixCommand{Op: "project"}), cfg, 0, 0)
		require.NoError(t, LOG_DB.Model(&Log{}).Where("user_id = ? AND type = ?", cfg.OwnerID, LogTypeConsume).Count(&count).Error)
		require.EqualValues(t, 2, count, "子进程接手后须已投递两张原单")
		for range 2 {
			require.NoError(t, ProjectASRLogs(ctx, 200))
		}
		var logs []Log
		require.NoError(t, LOG_DB.Where("user_id = ? AND type = ?", cfg.OwnerID, LogTypeConsume).Find(&logs).Error)
		require.Len(t, logs, 2)
		assert.ElementsMatch(t, []string{rec.Streams[0].RequestID, rec.Streams[1].RequestID}, []string{logs[0].RequestId, logs[1].RequestId})
		for _, log := range logs {
			assert.Equal(t, 110, log.Quota)
		}
		var totals struct{ Calls, Quota int64 }
		require.NoError(t, DB.Model(&QuotaData{}).Select("SUM(count) AS calls, SUM(quota) AS quota").
			Where("user_id = ?", cfg.OwnerID).Scan(&totals).Error)
		assert.EqualValues(t, 2, totals.Calls)
		assert.EqualValues(t, 220, totals.Quota)
	}
	asr8MatrixAssertRemaining(t, cfg, balance, balance)
	t.Logf("进程退出=%t，两路各确认 16000 样本，实扣 %d，待核 %d，释放 %d", crash, asr8MatrixJointQuota, 2*pendingPerStream, fullHold-held)
}
