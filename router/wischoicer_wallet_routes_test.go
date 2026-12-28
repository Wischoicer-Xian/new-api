package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestWalletUnifiedRechargeRoute_GatedByFlag 钉住 #123 路由层门禁隔离：真实
// SetApiRouter 上，新链路充值路由仅在钱包 façade（Token A + 基址齐备）与新链路
// 开关同时开启时挂载；开关关时整条路由不存在（404 路由 miss，而非 401/403）。
// #244 起 legacy 六档建单路由另受 K 门控：U=0 不再自动恢复 legacy，只有显式兼容
// （K=1）才挂载，完整真值表见 TestWalletRechargeRoute_PostureTruthTable。handler 行为（纵深守卫、金额门禁、身份派生）由 controller/
// wischoicer_wallet_test.go 覆盖，此处不重复。
func TestWalletUnifiedRechargeRoute_GatedByFlag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origWallet, origUnified := common.WischoicerWalletRechargeEnabled, common.WischoicerUnifiedRechargeEnabled
	origLegacy := common.WischoicerLegacyOrderRoutesEnabled
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled = origWallet
		common.WischoicerUnifiedRechargeEnabled = origUnified
		common.WischoicerLegacyOrderRoutesEnabled = origLegacy
	})
	buildEngine := func() *gin.Engine {
		engine := gin.New()
		SetApiRouter(engine)
		return engine
	}
	probe := func(engine *gin.Engine, path string) int {
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"amountCents":23000}`)))
		return rec.Code
	}
	probeGet := func(engine *gin.Engine, path string) int {
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}

	// 默认（两闸全关）：unified 与 legacy 路由都不存在（fail-closed 404 路由 miss）。
	require.False(t, common.WischoicerWalletRechargeEnabled, "wallet façade default must be off")
	require.False(t, common.WischoicerUnifiedRechargeEnabled, "unified flag default must be off")
	engine := buildEngine()
	assert.Equal(t, http.StatusNotFound, probe(engine, "/api/wallet/unified-recharges"), "unified route must NOT exist when gates are off")
	assert.Equal(t, http.StatusNotFound, probe(engine, "/api/wallet/recharges"), "legacy route also absent without Token A/base URL (fail-closed)")

	// 钱包 façade 开、新链路开关关、K 默认关（#244 的只读停单姿态）：unified 路由
	// 不存在，legacy 建单路由也已撤下——U=0 不再自动恢复 legacy。
	common.WischoicerWalletRechargeEnabled = true
	common.WischoicerUnifiedRechargeEnabled = false
	common.WischoicerLegacyOrderRoutesEnabled = false
	engine = buildEngine()
	assert.Equal(t, http.StatusNotFound, probe(engine, "/api/wallet/unified-recharges"), "unified route must NOT mount while the flag is off")
	assert.Equal(t, http.StatusNotFound, probe(engine, "/api/wallet/recharges"), "#244: the legacy route stays retired unless K is explicitly on")

	// 显式兼容（K=1）：legacy 建单路由才恢复挂载（未登录 401 证明命中）。
	common.WischoicerLegacyOrderRoutesEnabled = true
	engine = buildEngine()
	assert.Equal(t, http.StatusUnauthorized, probe(engine, "/api/wallet/recharges"), "legacy six-tier recharge route mounts only in explicit compat")

	// 双闸全开 + 显式兼容：unified 路由挂载（未登录 401 证明命中路由，进入 UserAuth 链）。
	// #125 的查单与取码路由与建单同闸挂载；取码路由是 POST（换码副作用），
	// 未登录同样 401。
	common.WischoicerUnifiedRechargeEnabled = true
	engine = buildEngine()
	assert.Equal(t, http.StatusUnauthorized, probe(engine, "/api/wallet/unified-recharges"), "unified route must mount when both gates are on (401 without session)")
	assert.Equal(t, http.StatusUnauthorized, probeGet(engine, "/api/wallet/unified-recharges/2A7B9C00000000000000"), "#125 detail route must mount with the same gates")
	assert.Equal(t, http.StatusUnauthorized, probe(engine, "/api/wallet/unified-recharges/2A7B9C00000000000000/payment-attempts"), "#125 payment-attempt route must mount with the same gates")
	assert.Equal(t, http.StatusUnauthorized, probe(engine, "/api/wallet/recharges"), "legacy route follows K, not the unified flag")

	// 只开新链路开关、钱包 façade 关（Token A 缺失）：仍不挂载（fail-closed 组合门）。
	common.WischoicerWalletRechargeEnabled = false
	engine = buildEngine()
	assert.Equal(t, http.StatusNotFound, probe(engine, "/api/wallet/unified-recharges"), "flag alone without Token A/base URL must NOT mount the route")
	assert.Equal(t, http.StatusNotFound, probeGet(engine, "/api/wallet/unified-recharges/2A7B9C00000000000000"), "#125 detail route stays unmounted too")
	assert.Equal(t, http.StatusNotFound, probe(engine, "/api/wallet/unified-recharges/2A7B9C00000000000000/payment-attempts"), "#125 payment-attempt route stays unmounted too")
}

// TestWalletUnifiedRechargeRoute_RollbackValuesKeepRouteUnmounted 联合钉住配置解析
// 与路由挂载（#123 复审 I2 / A-4）：显式回滚值 "false"/"0"（及空/空白）经 common
// 解析器得到 false，此时即便钱包 façade 就绪，unified 路由也不挂载（404）。配置
// 测试钉解析值、本测试用同一解析函数钉挂载结果，两处口径同源。
func TestWalletUnifiedRechargeRoute_RollbackValuesKeepRouteUnmounted(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origWallet, origUnified := common.WischoicerWalletRechargeEnabled, common.WischoicerUnifiedRechargeEnabled
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled = origWallet
		common.WischoicerUnifiedRechargeEnabled = origUnified
	})
	for _, raw := range []string{"false", "0", "", "   "} {
		enabled, err := common.ParseWischoicerUnifiedRechargeEnabled(raw)
		require.NoError(t, err, "raw=%q", raw)
		require.False(t, enabled, "raw=%q", raw)
		common.WischoicerWalletRechargeEnabled = true
		common.WischoicerUnifiedRechargeEnabled = enabled
		engine := gin.New()
		SetApiRouter(engine)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/wallet/unified-recharges", strings.NewReader(`{"amountCents":23000}`)))
		assert.Equal(t, http.StatusNotFound, rec.Code, "raw=%q: explicit rollback value must keep the unified route unmounted", raw)
	}
}

// TestWalletUnifiedAttemptRoute_UserScopedRateLimit 钉住 #125 R1（m1/R02）：
// 取码路由的限流是按用户的独立 scope 桶（UserCriticalRateLimit("unified-recharge")，
// UserAuth 之后按 user id 计数），不是与登录共用的按 IP CT 桶，更不是没有。
// 同一用户连发到配置上限即 429；另一用户不受影响（按用户隔离）。去掉该中间件
// 的变异会让本用例（第 3 次请求必须 429、前两次必须到达 handler）变红。
func TestWalletUnifiedAttemptRoute_UserScopedRateLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// 认证与限流的全部全局状态：进测试保存、出测试恢复。
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevType := common.MainDatabaseType()
	prevRedis := common.RedisEnabled
	prevSecret := common.SessionSecret
	prevLimitEnable, prevLimitNum, prevLimitDur := common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration
	prevWallet, prevUnified := common.WischoicerWalletRechargeEnabled, common.WischoicerUnifiedRechargeEnabled

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wallet-ratelimit.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.AuditLog{}, &model.UserAccessToken{}, &model.Option{}, &model.WischoicerIdentity{}))
	model.DB, model.LOG_DB = db, db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.SessionSecret = "middleware-auth-test-secret"
	common.CriticalRateLimitEnable = true
	common.CriticalRateLimitNum = 2
	common.CriticalRateLimitDuration = 3600
	common.WischoicerWalletRechargeEnabled = true
	common.WischoicerUnifiedRechargeEnabled = true
	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetMainDatabaseType(prevType)
		common.RedisEnabled = prevRedis
		common.SessionSecret = prevSecret
		common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration = prevLimitEnable, prevLimitNum, prevLimitDur
		common.WischoicerWalletRechargeEnabled, common.WischoicerUnifiedRechargeEnabled = prevWallet, prevUnified
	})

	login := func(username string) string {
		user := model.User{Username: username, DisplayName: username, AffCode: username, Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AuthVersion: 1}
		require.NoError(t, model.DB.Create(&user).Error)
		session := &model.UserSession{
			SID:             username + "-session",
			UserID:          user.Id,
			Version:         1,
			UserAuthVersion: user.AuthVersion,
			Status:          model.UserSessionStatusActive,
			RefreshHash:     "refresh-hash",
			LoginMethod:     "password",
			LastActiveAt:    time.Now().Unix(),
			ExpiresAt:       time.Now().Unix() + 3600,
		}
		require.NoError(t, model.CreateUserSession(session))
		token, _, err := service.IssueAccessToken(service.AuthIdentity{
			UserID: user.Id, SessionID: session.SID, UserAuthVersion: session.UserAuthVersion, SessionVersion: session.Version,
		})
		require.NoError(t, err)
		return token
	}
	tokenA := login("rate-limit-user-a")
	tokenB := login("rate-limit-user-b")

	engine := gin.New()
	SetApiRouter(engine)
	const attemptPath = "/api/wallet/unified-recharges/2A7B9C00000000000000/payment-attempts"
	call := func(jwt string) int {
		req := httptest.NewRequest(http.MethodPost, attemptPath, nil)
		req.Header.Set("Authorization", "Bearer "+jwt)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec.Code
	}

	// 前 2 次（= CriticalRateLimitNum）穿限流器到达 handler：无自然人绑定 → 409。
	assert.Equal(t, http.StatusConflict, call(tokenA), "1st call must pass the limiter and reach the handler")
	assert.Equal(t, http.StatusConflict, call(tokenA), "2nd call must pass the limiter and reach the handler")
	// 第 3 次被 UC:unified-recharge 桶拒绝 429；去掉限流中间件的变异在此变红。
	assert.Equal(t, http.StatusTooManyRequests, call(tokenA), "3rd call must be rate limited per user")
	// 另一用户不受 A 的计数影响（按 user id 隔离）：503（空 billing 基址）证明
	// 穿过了限流器与归属闸门，进入下游调用。
	assert.NotEqual(t, http.StatusTooManyRequests, call(tokenB), "another user must have an independent bucket")
}

// TestWalletRechargeRoute_PostureTruthTable 钉住 #244 RFC v2 §3 的 W×U×K 真值表在真实
// SetApiRouter 上的结果。W = 钱包 façade（Token A + 基址）、U = 统一开关、K = 旧订单
// 入口开关。每一格同时断言两层证据：
//   - gin 的路由表里有没有该 method + pattern（撤路由的直接证据）；
//   - 实际请求的状态：已挂载的 UserAuth 路由未登录 401，未挂载 404。
//
// 401/403/400/ORDER_NOT_FOUND 都不能证明撤路由，所以只看 404 是不够的——两层必须同时成立。
func TestWalletRechargeRoute_PostureTruthTable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origWallet := common.WischoicerWalletRechargeEnabled
	origUnified := common.WischoicerUnifiedRechargeEnabled
	origLegacy := common.WischoicerLegacyOrderRoutesEnabled
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled = origWallet
		common.WischoicerUnifiedRechargeEnabled = origUnified
		common.WischoicerLegacyOrderRoutesEnabled = origLegacy
	})

	type entry struct {
		method, path string
		// mounted 由三个开关决定这条路由是否必须注册。
		mounted func(wallet, unified, legacy bool) bool
	}
	entries := []entry{
		// 旧三路随 W 且 K：只有显式兼容才注册，默认撤下。
		{"POST", "/api/wallet/recharges", func(wallet, _, legacy bool) bool { return wallet && legacy }},
		{"GET", "/api/wallet/recharges", func(wallet, _, legacy bool) bool { return wallet && legacy }},
		{"GET", "/api/wallet/recharges/:orderNo", func(wallet, _, legacy bool) bool { return wallet && legacy }},
		// 统一三路随 W 且 U：W=0 时整组钱包路由都不挂载，U 单独打开不生效。
		{"POST", "/api/wallet/unified-recharges", func(wallet, unified, _ bool) bool { return wallet && unified }},
		{"GET", "/api/wallet/unified-recharges/:orderNo", func(wallet, unified, _ bool) bool { return wallet && unified }},
		{"GET", "/api/wallet/recharges/promotion", func(wallet, _, _ bool) bool { return wallet }},
		{"GET", "/api/wallet/recharges/solvency", func(wallet, _, _ bool) bool { return wallet }},
		{"GET", "/api/wallet/recharges/config", func(wallet, _, _ bool) bool { return wallet }},
		{"GET", "/api/wallet/recharges/:orderNo/credit", func(wallet, _, _ bool) bool { return wallet }},
		{"GET", "/api/wallet/recharge-capabilities", func(wallet, _, _ bool) bool { return wallet }},
		{"GET", "/api/wallet/recharge-history", func(wallet, _, _ bool) bool { return wallet }},
		{"GET", "/api/wallet/recharge-history/:orderNo", func(wallet, _, _ bool) bool { return wallet }},
	}

	for _, wallet := range []bool{false, true} {
		for _, unified := range []bool{false, true} {
			for _, legacy := range []bool{false, true} {
				posture := common.ResolveWischoicerRechargePosture(wallet, unified, legacy)
				common.WischoicerWalletRechargeEnabled = wallet
				common.WischoicerUnifiedRechargeEnabled = unified
				common.WischoicerLegacyOrderRoutesEnabled = legacy
				engine := gin.New()
				SetApiRouter(engine)

				registered := map[string]bool{}
				for _, route := range engine.Routes() {
					registered[route.Method+" "+route.Path] = true
				}
				name := "W/U/K=" + map[bool]string{true: "1", false: "0"}[wallet] +
					map[bool]string{true: "1", false: "0"}[unified] + map[bool]string{true: "1", false: "0"}[legacy]

				for _, e := range entries {
					key := e.method + " " + e.path
					wantMounted := e.mounted(wallet, unified, legacy)
					assert.Equal(t, wantMounted, registered[key], "%s: route table %s", name, key)

					rec := httptest.NewRecorder()
					engine.ServeHTTP(rec, httptest.NewRequest(e.method, strings.ReplaceAll(e.path, ":orderNo", "2A7B9C00000000000000"), nil))
					wantStatus := http.StatusNotFound
					if wantMounted {
						wantStatus = http.StatusUnauthorized
					}
					assert.Equal(t, wantStatus, rec.Code, "%s: probe %s (mounted routes must stop at UserAuth)", name, key)
				}
				assert.Equal(t, wallet && unified, posture.UnifiedAvailable, "%s: capabilities.unifiedAvailable", name)
				assert.Equal(t, wallet && legacy, posture.LegacyAvailable, "%s: capabilities.legacyAvailable", name)
			}
		}
	}
}

// TestWalletRouteMiss_AnswersGenericNotFoundEnvelope 钉住浏览器区分「路由未挂载」与
// 「权威不存在」所依赖的线上形状（#244 评审 R2）。生产引擎上 /api 前缀的路由 miss 由
// SetWebRouter 的 NoRoute → controller.RelayNotFound 回答：OpenAI 风格的
// {error:{message,type,param,code}}，顶层只有 error 一个键——既没有旧包络的 success，
// 也没有统一扁平包络的顶层 code。钱包 handler 的权威不存在是 {success:false,message}
// （历史详情）或 {code:"NOT_FOUND",message}（统一详情）。浏览器只把这两种判为权威终态，
// 其余 404 一律按「服务不可用」保留恢复意图：任何一个钱包路由被撤下时，回答都不得
// 撞上权威形状，否则停单/故障期间存量意图会被当成「订单不存在」丢弃。
func TestWalletRouteMiss_AnswersGenericNotFoundEnvelope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origWallet, origUnified := common.WischoicerWalletRechargeEnabled, common.WischoicerUnifiedRechargeEnabled
	origLegacy := common.WischoicerLegacyOrderRoutesEnabled
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled = origWallet
		common.WischoicerUnifiedRechargeEnabled = origUnified
		common.WischoicerLegacyOrderRoutesEnabled = origLegacy
	})
	common.WischoicerWalletRechargeEnabled = false
	common.WischoicerUnifiedRechargeEnabled = false
	common.WischoicerLegacyOrderRoutesEnabled = false

	// 生产形态：API 路由与 web fallback（NoRoute）挂在同一个引擎上。
	engine := gin.New()
	SetApiRouter(engine)
	SetWebRouter(engine, WebAssets{IndexPage: []byte("dashboard")}, func(c *gin.Context) { c.Next() })

	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/wallet/unified-recharges/2A7B9C00000000000000"},
		{http.MethodGet, "/api/wallet/recharge-history/2A7B9C00000000000000"},
		{http.MethodGet, "/api/wallet/recharges/2A7B9C00000000000000"},
		{http.MethodPost, "/api/wallet/recharges"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"amountCents":23000}`)))
			require.Equal(t, http.StatusNotFound, rec.Code, "a withdrawn wallet route is a route miss")
			var body map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "the route miss answers JSON")
			assert.Len(t, body, 1)
			assert.Contains(t, body, "error")
			assert.NotContains(t, body, "success", "a route miss never carries the legacy handler envelope")
			assert.NotContains(t, body, "code", "a route miss never carries the unified flat NOT_FOUND code")
		})
	}
}
