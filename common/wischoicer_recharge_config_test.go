package common

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsWischoicerRechargeAmountAllowed_NormalTiers(t *testing.T) {
	// 默认无测试白名单。
	for _, amt := range []int64{1000, 2000, 5000, 10000, 20000, 50000} {
		assert.True(t, IsWischoicerRechargeAmountAllowed(amt, 9999), "tier %d allowed", amt)
	}
	for _, amt := range []int64{100, 999, 2001, 4999, 5001, 0, -1, 500000} {
		assert.False(t, IsWischoicerRechargeAmountAllowed(amt, 9999), "non-tier %d rejected", amt)
	}
}

func TestWischoicerRechargeQuotaPerCny_ExplicitConfigOrQuotaPerUnit(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)
	quotaPerUnit := QuotaPerUnit
	t.Cleanup(func() { QuotaPerUnit = quotaPerUnit })

	WischoicerRechargeQuotaPerCny, QuotaPerUnit = 0, 500000
	assert.Equal(t, int64(500000), WischoicerRechargeQuotaPerCnyNow(), "unconfigured falls back to QuotaPerUnit")

	WischoicerRechargeQuotaPerCny = 400000
	assert.Equal(t, int64(400000), WischoicerRechargeQuotaPerCnyNow(), "explicit config wins")

	WischoicerRechargeQuotaPerCny, QuotaPerUnit = 0, 500000.5
	assert.Equal(t, int64(0), WischoicerRechargeQuotaPerCnyNow(), "a fractional rate cannot be converted")

	t.Setenv(EnvWischoicerRechargeQuotaPerCny, "400000")
	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, int64(400000), WischoicerRechargeQuotaPerCny)

	// 未配置时重新初始化必须回到 0，而不是沿用上一次解析出的值。
	t.Setenv(EnvWischoicerRechargeQuotaPerCny, "")
	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, int64(0), WischoicerRechargeQuotaPerCny)

	t.Setenv(EnvWischoicerRechargeQuotaPerCny, "0")
	assert.Error(t, initWischoicerRechargeConfig(), "non-positive rate must fail closed")
}

func TestIsWischoicerRechargeAmountAllowed_TestAmountOnlyForWhitelist(t *testing.T) {
	original := WischoicerRechargeTestUserIDs
	WischoicerRechargeTestUserIDs = map[int]struct{}{7: {}}
	t.Cleanup(func() { WischoicerRechargeTestUserIDs = original })

	assert.True(t, IsWischoicerRechargeAmountAllowed(WischoicerRechargeTestAmountCents, 7), "whitelist user can use ¥1 test path")
	assert.False(t, IsWischoicerRechargeAmountAllowed(WischoicerRechargeTestAmountCents, 8), "non-whitelist user cannot use ¥1")
}

func TestInitWischoicerRechargeConfig_TokenBPrimaryPreferredOverAlias(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	// primary 与 alias 指向同一 secret： tolerated（过渡期等值 alias 不算冲突），以 primary 为准。
	require.NoError(t, os.Setenv(EnvBillingToNewApiServiceToken, "primary-B"))
	require.NoError(t, os.Setenv(EnvWischoicerBillingInternalToken, "primary-B"))
	t.Cleanup(func() {
		_ = os.Unsetenv(EnvBillingToNewApiServiceToken)
		_ = os.Unsetenv(EnvWischoicerBillingInternalToken)
	})

	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, "primary-B", WischoicerBillingInternalServiceToken, "primary direction-semantic name is authoritative")
	assert.True(t, WischoicerBillingInternalEnabled)
}

func TestInitWischoicerRechargeConfig_TokenBAliasFallbackStillWorks(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	require.NoError(t, os.Unsetenv(EnvBillingToNewApiServiceToken))
	require.NoError(t, os.Setenv(EnvWischoicerBillingInternalToken, "alias-B"))
	t.Cleanup(func() { _ = os.Unsetenv(EnvWischoicerBillingInternalToken) })

	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, "alias-B", WischoicerBillingInternalServiceToken, "transitional alias still resolves Token B")
	assert.True(t, WischoicerBillingInternalEnabled)
}

func TestInitWischoicerRechargeConfig_TokenBConflictBetweenPrimaryAndAliasFails(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	require.NoError(t, os.Setenv(EnvBillingToNewApiServiceToken, "primary-B"))
	require.NoError(t, os.Setenv(EnvWischoicerBillingInternalToken, "different-B"))
	t.Cleanup(func() {
		_ = os.Unsetenv(EnvBillingToNewApiServiceToken)
		_ = os.Unsetenv(EnvWischoicerBillingInternalToken)
	})

	err := initWischoicerRechargeConfig()
	require.Error(t, err, "primary and alias pointing at different secrets must fail-fast (no two-way reuse)")
}

func TestInitWischoicerRechargeConfig_TokenBEmptyFailClosed(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	require.NoError(t, os.Unsetenv(EnvBillingToNewApiServiceToken))
	require.NoError(t, os.Unsetenv(EnvWischoicerBillingInternalToken))

	require.NoError(t, initWischoicerRechargeConfig())
	assert.False(t, WischoicerBillingInternalEnabled, "Token B empty => credit routes NOT mounted (fail-closed)")
}

func TestInitWischoicerRechargeConfig_WalletEnabledRequiresTokenAAndBaseURL(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	// 两者齐备 → 钱包挂载（测试环境同机 loopback 明文，符合 P1-1b 拓扑）。
	require.NoError(t, os.Setenv(EnvNewApiToBillingServiceToken, "token-A"))
	require.NoError(t, os.Setenv(EnvWischoicerBillingBaseURL, "http://127.0.0.1:8080"))
	t.Cleanup(func() {
		_ = os.Unsetenv(EnvNewApiToBillingServiceToken)
		_ = os.Unsetenv(EnvWischoicerBillingBaseURL)
	})
	require.NoError(t, initWischoicerRechargeConfig())
	assert.True(t, WischoicerWalletRechargeEnabled, "Token A + base URL => wallet mounted")

	// 缺 Token A → fail-closed。
	require.NoError(t, os.Unsetenv(EnvNewApiToBillingServiceToken))
	require.NoError(t, initWischoicerRechargeConfig())
	assert.False(t, WischoicerWalletRechargeEnabled, "missing Token A => wallet NOT mounted")
}

func TestInitWischoicerRechargeConfig_WalletRejectsInvalidBaseURL(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	require.NoError(t, os.Setenv(EnvNewApiToBillingServiceToken, "token-A"))
	require.NoError(t, os.Setenv(EnvWischoicerBillingBaseURL, "ftp://bad-scheme"))
	t.Cleanup(func() {
		_ = os.Unsetenv(EnvNewApiToBillingServiceToken)
		_ = os.Unsetenv(EnvWischoicerBillingBaseURL)
	})

	err := initWischoicerRechargeConfig()
	require.Error(t, err, "non-http(s) base URL must fail-fast, not silently mount wallet")
}

func TestParseWischoicerRechargeTestUserIDs(t *testing.T) {
	assert.Empty(t, parseWischoicerRechargeTestUserIDs(""))
	assert.Empty(t, parseWischoicerRechargeTestUserIDs("   "))
	// 合法：1,2,3,7；abc/-5 被跳过（非致命）。
	m := parseWischoicerRechargeTestUserIDs("1, 2 ,3,abc,-5, 7")
	_, has1 := m[1]
	_, has2 := m[2]
	_, has3 := m[3]
	_, has7 := m[7]
	assert.True(t, has1 && has2 && has3 && has7, "valid ids parsed")
	assert.NotContains(t, m, 0, "non-numeric / non-positive entries skipped, not fatal")
	assert.Len(t, m, 4)
}

// snapshotWischoicerConfig 保存受测全局，返回恢复函数。config 在 InitEnv 一次性读取、
// 测试中需要反复 initWischoicerRechargeConfig，必须隔离彼此与进程默认值。
func snapshotWischoicerConfig(t *testing.T) func() {
	t.Helper()
	origTokenB := WischoicerBillingInternalServiceToken
	origTokenBNext := WischoicerBillingInternalServiceTokenNext
	origEnabled := WischoicerBillingInternalEnabled
	origTokenA := NewApiToBillingServiceToken
	origTokenANext := NewApiToBillingServiceTokenNext
	origBaseURL := WischoicerBillingBaseURL
	origWallet := WischoicerWalletRechargeEnabled
	origTest := WischoicerRechargeTestUserIDs
	origQuotaPerCny := WischoicerRechargeQuotaPerCny
	origUnifiedSku := WischoicerUnifiedRechargeSkuID
	origWalletReadToken := WischoicerBillingWalletReadToken
	origWalletRead := WischoicerWalletReadEnabled
	return func() {
		WischoicerBillingInternalServiceToken = origTokenB
		WischoicerBillingInternalServiceTokenNext = origTokenBNext
		WischoicerBillingInternalEnabled = origEnabled
		NewApiToBillingServiceToken = origTokenA
		NewApiToBillingServiceTokenNext = origTokenANext
		WischoicerBillingBaseURL = origBaseURL
		WischoicerWalletRechargeEnabled = origWallet
		WischoicerRechargeTestUserIDs = origTest
		WischoicerRechargeQuotaPerCny = origQuotaPerCny
		WischoicerUnifiedRechargeSkuID = origUnifiedSku
		WischoicerBillingWalletReadToken = origWalletReadToken
		WischoicerWalletReadEnabled = origWalletRead
	}
}

// A方案（WIS-547 R3 拍板，sidecar-only）：应用层只允许 loopback baseURL（http 或 https）。
func TestValidateWischoicerBillingBaseURL_LoopbackAllowed(t *testing.T) {
	for _, u := range []string{
		"http://127.0.0.1:8080", "http://localhost:8080", "http://[::1]:8080",
		"http://127.1.2.3", "http://127.0.0.1", "http://127.255.255.255",
		"https://127.0.0.1", "https://localhost", "https://[::1]:8080",
	} {
		assert.NoError(t, validateWischoicerBillingBaseURL(u), "%s should be allowed (loopback)", u)
	}
}

// 非 loopback 一律 fail-closed——不论 http 还是 https（A方案：跨机交给 sidecar，应用不直连）。
func TestValidateWischoicerBillingBaseURL_NonLoopbackBannedAnyScheme(t *testing.T) {
	for _, u := range []string{
		"http://10.0.0.5:8080", "http://192.168.1.1", "http://billing.svc:8080", "http://billing.internal",
		"https://10.0.0.5", "https://billing.svc:443", "https://billing.internal",
	} {
		assert.Error(t, validateWischoicerBillingBaseURL(u), "%s should be rejected (non-loopback, any scheme)", u)
	}
}

// P1-1 回归（R2 复审）：禁止用字符串前缀判 loopback——以 "127." 开头的外部域名必须被拒。
func TestValidateWischoicerBillingBaseURL_LoopbackPrefixBypassRejected(t *testing.T) {
	for _, u := range []string{
		"http://127.evil.example:8080", "http://127.0.0.1.evil.example:8080",
		"http://127.evil.example", "https://127.0.0.1.evil.example",
	} {
		assert.Error(t, validateWischoicerBillingBaseURL(u), "%s must be rejected (prefix bypass)", u)
	}
}

// 非 loopback（含 https）必须 fail-closed：启动报错 + 钱包不挂载（A方案收紧，非放宽）。
func TestInitWischoicerRechargeConfig_WalletFailClosedOnNonLoopback(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	require.NoError(t, os.Setenv(EnvNewApiToBillingServiceToken, "token-A"))
	t.Cleanup(func() {
		_ = os.Unsetenv(EnvNewApiToBillingServiceToken)
		_ = os.Unsetenv(EnvWischoicerBillingBaseURL)
	})

	for _, baseURL := range []string{"http://10.0.0.5:8080", "https://billing.svc:443"} {
		require.NoError(t, os.Setenv(EnvWischoicerBillingBaseURL, baseURL))
		err := initWischoicerRechargeConfig()
		require.Error(t, err, "non-loopback %s must fail-closed at startup (A方案)", baseURL)
		assert.False(t, WischoicerWalletRechargeEnabled, "wallet must NOT mount on non-loopback base URL")
	}
}

// Token B next 槽：current 为权威，next 可空。
func TestInitWischoicerRechargeConfig_TokenBNextSlot(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	require.NoError(t, os.Setenv(EnvBillingToNewApiServiceToken, "cur"))
	require.NoError(t, os.Setenv(EnvBillingToNewApiServiceTokenNext, "nxt"))
	t.Cleanup(func() {
		_ = os.Unsetenv(EnvBillingToNewApiServiceToken)
		_ = os.Unsetenv(EnvBillingToNewApiServiceTokenNext)
	})

	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, "cur", WischoicerBillingInternalServiceToken)
	assert.Equal(t, "nxt", WischoicerBillingInternalServiceTokenNext)
	assert.True(t, WischoicerBillingInternalEnabled)

	// 只有 next、current 为空 → fail-closed 不挂载（current 权威）。
	require.NoError(t, os.Unsetenv(EnvBillingToNewApiServiceToken))
	require.NoError(t, initWischoicerRechargeConfig())
	assert.False(t, WischoicerBillingInternalEnabled, "current empty but next set must NOT mount")
}

// Token A（new-api → billing 发送端）next 槽：current 为权威，next 可空。发送端始终发
// current；next 是轮换暂存槽。与 Token B current/next 规则一致（WIS-547 无损轮换）。
func TestInitWischoicerRechargeConfig_TokenANextSlot(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	require.NoError(t, os.Setenv(EnvNewApiToBillingServiceToken, "cur-A"))
	require.NoError(t, os.Setenv(EnvNewApiToBillingServiceTokenNext, "nxt-A"))
	require.NoError(t, os.Setenv(EnvWischoicerBillingBaseURL, "http://127.0.0.1:8080"))
	t.Cleanup(func() {
		_ = os.Unsetenv(EnvNewApiToBillingServiceToken)
		_ = os.Unsetenv(EnvNewApiToBillingServiceTokenNext)
		_ = os.Unsetenv(EnvWischoicerBillingBaseURL)
	})

	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, "cur-A", NewApiToBillingServiceToken)
	assert.Equal(t, "nxt-A", NewApiToBillingServiceTokenNext)
	assert.True(t, WischoicerWalletRechargeEnabled, "current + baseURL => wallet mounted (next is staged, not required)")

	// next 未配置（未轮换）→ 仅 current，仍挂载。
	require.NoError(t, os.Unsetenv(EnvNewApiToBillingServiceTokenNext))
	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, "", NewApiToBillingServiceTokenNext, "next empty when unset")
	assert.True(t, WischoicerWalletRechargeEnabled, "current alone still mounts wallet")

	// 只有 next、current 为空 → fail-closed 不挂载（current 权威，避免只配半边）。
	require.NoError(t, os.Unsetenv(EnvNewApiToBillingServiceToken))
	require.NoError(t, os.Setenv(EnvNewApiToBillingServiceTokenNext, "nxt-A"))
	require.NoError(t, initWischoicerRechargeConfig())
	assert.False(t, WischoicerWalletRechargeEnabled, "current empty but next set must NOT mount wallet")
}

// TestWischoicerMaxUserQuota_CapLocked（R2 P1-1）：WISCHOICER_MAX_USER_QUOTA 必须锁在
// (0, wischoicerMaxUserQuotaCap]——默认 = cap；等于上限通过；上限+1 / <=0 fail-fast。
// env 不得突破 ¥1M cap（若产品要放宽须另取 Jirui 点头，不能由实现自行放行）。
func TestWischoicerMaxUserQuota_CapLocked(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)
	origQuota := WischoicerMaxUserQuota
	t.Cleanup(func() { WischoicerMaxUserQuota = origQuota })
	t.Cleanup(func() { _ = os.Unsetenv(EnvWischoicerMaxUserQuota) })

	cases := []struct {
		name    string
		value   string // "" = unset
		wantErr bool
	}{
		{"unset defaults to cap", "", false},
		{"equal cap accepted", strconv.FormatInt(wischoicerMaxUserQuotaCap, 10), false},
		{"cap+1 rejected", strconv.FormatInt(wischoicerMaxUserQuotaCap+1, 10), true},
		{"zero rejected", "0", true},
		{"negative rejected", "-1", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.value == "" {
				require.NoError(t, os.Unsetenv(EnvWischoicerMaxUserQuota))
			} else {
				require.NoError(t, os.Setenv(EnvWischoicerMaxUserQuota, tc.value))
			}
			WischoicerMaxUserQuota = 0
			err := initWischoicerRechargeConfig()
			if tc.wantErr {
				require.Error(t, err, "%s: want fail-fast", tc.name)
				return
			}
			require.NoError(t, err, "%s: unexpected err", tc.name)
			assert.Equal(t, wischoicerMaxUserQuotaCap, WischoicerMaxUserQuota, "%s: want cap", tc.name)
		})
	}
}

// TestIsUnifiedRechargeQuantityAllowed_IntegerYuanBoundaries 钉住 #123 新链路金额边界：
// 任意整数元 1..100000（amountCents % 100 == 0 且 100 <= amountCents <= 10000000）。
// 非整元（如 ¥0.5 / ¥10.5）、0、负数、超 ¥100000 一律拒绝——这是服务端权威门禁，
// 绕过前端构造的越界金额必须在这里被拦住，绝不进入六档 legacy 判定。
func TestIsUnifiedRechargeQuantityAllowed_IntegerYuanBoundaries(t *testing.T) {
	// 规格边界常量（#116 §F.2 / Q14=A：1..100000 整数元 = 100..10,000,000 分）。
	// 直接钉住导出常量本身：上界 +1 分在「整元输入域」内是等价变异（100 分步长
	// 使 10,000,001 与 10,000,000 无法被输入用例区分），必须断言常量值才能防漂移。
	require.Equal(t, int64(100), UnifiedRechargeMinAmountCents)
	require.Equal(t, int64(10_000_000), UnifiedRechargeMaxAmountCents)

	cases := []struct {
		name        string
		amountCents int64
		want        bool
	}{
		{"min ¥1", 100, true},
		{"¥230 (quantity=230 spec case)", 23000, true},
		{"max ¥100000", 10000000, true},
		{"¥2", 200, true},
		{"zero rejected", 0, false},
		{"¥0.5 (50 cents) rejected", 50, false},
		{"¥10.5 (1050 cents) rejected", 1050, false},
		{"¥99.9 (9990 cents) rejected", 9990, false},
		{"below min positive (99 cents) rejected", 99, false},
		{"above max by one cent rejected", 10000001, false},
		{"¥100001 (whole yuan above max) rejected", 10000100, false},
		{"¥100000.1 rejected", 10000010, false},
		{"negative rejected", -100, false},
		{"large negative rejected", -10000000, false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, IsUnifiedRechargeQuantityAllowed(tc.amountCents),
			"%s: amountCents=%d", tc.name, tc.amountCents)
	}
}

// TestIsUnifiedRechargeAmountAllowed_UnchangedByUnifiedPath 回归保护：新链路旁路函数
// 加入后，legacy 六档门禁的签名与既有行为必须逐字节不变（¥3000 非档位普通用户仍拒）。
func TestIsUnifiedRechargeAmountAllowed_UnchangedByUnifiedPath(t *testing.T) {
	assert.False(t, IsWischoicerRechargeAmountAllowed(3000, 9999), "¥30 non-tier stays rejected on legacy path")
	assert.True(t, IsWischoicerRechargeAmountAllowed(10000, 9999), "¥100 tier still allowed on legacy path")
}

// TestInitWischoicerRechargeConfig_UnifiedSkuConfig 钉住统一链路常驻后的 SKU 配置：
// SKU 与旧开关无关——非空 SKU 始终 TrimSpace 并在启动期校验形态（>64 字符、含空白
// 或控制字符 fail-fast）；空 SKU 不 fail-fast（handler fail-closed 503）。
func TestInitWischoicerRechargeConfig_UnifiedSkuConfig(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	require.NoError(t, os.Unsetenv(EnvWischoicerUnifiedRechargeSkuID))
	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, "", WischoicerUnifiedRechargeSkuID, "unset sku id stays empty (handler fail-closed 503)")

	t.Setenv(EnvWischoicerUnifiedRechargeSkuID, "   ")
	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, "", WischoicerUnifiedRechargeSkuID, "whitespace-only sku id trims to empty")

	t.Setenv(EnvWischoicerUnifiedRechargeSkuID, "  sku-quota-topup  ")
	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, "sku-quota-topup", WischoicerUnifiedRechargeSkuID, "sku id is TrimSpace-d")

	for _, bad := range []string{
		strings.Repeat("s", 65),
		"sku with space",
		"sku-\n-newline",
		"sku-\ttab",
	} {
		t.Setenv(EnvWischoicerUnifiedRechargeSkuID, bad)
		assert.Error(t, initWischoicerRechargeConfig(), "bad sku %q must fail-fast with unified always on", bad)
	}
	t.Setenv(EnvWischoicerUnifiedRechargeSkuID, strings.Repeat("s", 64))
	require.NoError(t, initWischoicerRechargeConfig(), "64-char sku id is the allowed boundary")
	assert.Len(t, WischoicerUnifiedRechargeSkuID, 64)
}

// warnCapture 收集 SysWarn 写入错误流的启动告警；写方（SysWarn）持 LogWriterMu.RLock，
// 读方取写锁，保证读到的是完整行。
type warnCapture struct{ buf bytes.Buffer }

func captureWarnStream(t *testing.T) *warnCapture {
	t.Helper()
	capture := &warnCapture{}
	LogWriterMu.Lock()
	original := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = capture
	LogWriterMu.Unlock()
	t.Cleanup(func() {
		LogWriterMu.Lock()
		gin.DefaultErrorWriter = original
		LogWriterMu.Unlock()
	})
	return capture
}

func (c *warnCapture) Write(p []byte) (int, error) { return c.buf.Write(p) }

func (c *warnCapture) lines() []string {
	LogWriterMu.Lock()
	defer LogWriterMu.Unlock()
	trimmed := strings.TrimSuffix(c.buf.String(), " \n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, " \n")
}

// TestInitWischoicerRechargeConfig_RetiredOrderSwitchesAreInert 钉住 C-RBR-003：
// WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED 与 WISCHOICER_UNIFIED_RECHARGE_ENABLED 已退场——残留
// 配置（含 "true"、"false"、"0" 与任意垃圾串）既不阻断启动、也不改变钱包 façade
// 或统一链路挂载（只由 W = Token A + 合法基址决定），且不产生任何相关 WARN。
func TestInitWischoicerRechargeConfig_RetiredOrderSwitchesAreInert(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	t.Setenv(EnvNewApiToBillingServiceToken, "token-A")
	t.Setenv(EnvWischoicerBillingBaseURL, "http://127.0.0.1:8080")
	t.Setenv(EnvWischoicerBillingWalletReadToken, "wallet-read")
	t.Setenv(EnvWischoicerUnifiedRechargeSkuID, "sku-quota-topup")
	t.Setenv("WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED", "false")
	for _, pair := range [][2]string{
		{"true", "not-a-bool"},
		{"false", "false"},
		{"1", "0"},
	} {
		t.Setenv("WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED", pair[0])
		t.Setenv("WISCHOICER_UNIFIED_RECHARGE_ENABLED", pair[1])
		capture := captureWarnStream(t)
		require.NoError(t, initWischoicerRechargeConfig(), "retired switches must never fail startup")
		assert.True(t, WischoicerWalletRechargeEnabled)
		for _, line := range capture.lines() {
			assert.NotContains(t, line, "WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED")
			assert.NotContains(t, line, "WISCHOICER_UNIFIED_RECHARGE_ENABLED")
			assert.NotContains(t, line, "wischoicer recharge posture:")
		}
	}

	// façade 未就绪（基址缺失）仍 fail-closed 不挂载钱包，与旧开关取值无关。
	t.Setenv("WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED", "true")
	t.Setenv("WISCHOICER_UNIFIED_RECHARGE_ENABLED", "true")
	t.Setenv(EnvWischoicerBillingBaseURL, "")
	require.NoError(t, initWischoicerRechargeConfig())
	assert.False(t, WischoicerWalletRechargeEnabled)
}

// TestInitWischoicerRechargeConfig_WalletReadSendingSlot 钉住钱包只读发送槽（#244）：
// 缺失、façade 未挂载、或与本进程任何其他凭据同值 ⇒ 不可用（不发请求、历史与
// credit 归属校验答 503），且不 fail-fast；独占时可用；取值原样读取不 trim。
func TestInitWischoicerRechargeConfig_WalletReadSendingSlot(t *testing.T) {
	save := snapshotWischoicerConfig(t)
	t.Cleanup(save)

	// 够长以满足订阅发放令牌「至少 32 字节」的既有启动校验，才能走到同值判定。
	sharedSlot := "shared-slot-" + strings.Repeat("x", 32)

	t.Setenv(EnvNewApiToBillingServiceToken, "token-A")
	t.Setenv(EnvWischoicerBillingBaseURL, "http://127.0.0.1:8080")

	// 发送槽缺失：façade 已挂载，但只读历史不可用。
	require.NoError(t, os.Unsetenv(EnvWischoicerBillingWalletReadToken))
	require.NoError(t, initWischoicerRechargeConfig())
	assert.True(t, WischoicerWalletRechargeEnabled, "façade only needs Token A + base URL")
	assert.False(t, WischoicerWalletReadEnabled, "missing sending slot keeps the read chain unusable")

	// 独占发送槽：可用，且原样读取（不 trim）。
	t.Setenv(EnvWischoicerBillingWalletReadToken, "wallet-read")
	require.NoError(t, initWischoicerRechargeConfig())
	assert.True(t, WischoicerWalletReadEnabled)
	assert.Equal(t, "wallet-read", WischoicerBillingWalletReadToken)
	t.Setenv(EnvWischoicerBillingWalletReadToken, " wallet-read ")
	require.NoError(t, initWischoicerRechargeConfig())
	assert.Equal(t, " wallet-read ", WischoicerBillingWalletReadToken, "the slot is read verbatim, like the billing side")

	// 与任何其他凭据同值：不可用，报告的凭据族不含值本身。
	for _, tc := range []struct{ env, family string }{
		{EnvNewApiToBillingServiceToken, "NEWAPI_TO_BILLING_SERVICE_TOKEN"},
		{EnvNewApiToBillingServiceTokenNext, "NEWAPI_TO_BILLING_SERVICE_TOKEN_NEXT"},
		{EnvBillingToNewApiServiceToken, "BILLING_TO_NEWAPI_SERVICE_TOKEN"},
		{EnvBillingToNewApiServiceTokenNext, "BILLING_TO_NEWAPI_SERVICE_TOKEN_NEXT"},
		{EnvWischoicerSsoServiceToken, "WISCHOICER_SSO_SERVICE_TOKEN"},
		{EnvWischoicerFeeReadTokenNext, "WISCHOICER_FEE_READ_TOKEN_NEXT"},
		{EnvWischoicerSubscriptionGrantToken, "WISCHOICER_SUBSCRIPTION_GRANT_TOKEN"},
	} {
		t.Setenv(tc.env, sharedSlot)
		t.Setenv(EnvWischoicerBillingWalletReadToken, sharedSlot)
		require.NoError(t, initWischoicerRechargeConfig(), "%s: a shared slot must not block startup", tc.env)
		assert.False(t, WischoicerWalletReadEnabled, "%s: a shared slot must disable the read chain", tc.env)
		assert.Equal(t, tc.family, walletReadTokenConflict(sharedSlot))
		require.NoError(t, os.Unsetenv(tc.env))
	}

	// 空的其他凭据槽不构成冲突（未配置不是共享）。
	assert.Empty(t, walletReadTokenConflict("wallet-read"))

	// façade 未挂载（基址缺失）：发送槽配置了也没有可用的 billing 地址。
	t.Setenv(EnvWischoicerBillingWalletReadToken, "wallet-read")
	t.Setenv(EnvWischoicerBillingBaseURL, "")
	require.NoError(t, initWischoicerRechargeConfig())
	assert.False(t, WischoicerWalletRechargeEnabled)
	assert.False(t, WischoicerWalletReadEnabled, "no validated base URL means the read chain cannot be used")
}
