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

// TestWalletUnifiedRoute_MountsWithWalletFacadeOnly 钉住 C-RBR-003：钱包 façade
// （common.WischoicerWalletRechargeEnabled）是唯一挂载条件——开启时统一充值三端点
// 与只读端点一律挂载，旧四端点（POST/GET /recharges、GET /recharges/:orderNo、
// GET /recharges/promotion）一律不注册（404 路由 miss）；关闭时整组钱包路由不挂载。
func TestWalletUnifiedRoute_MountsWithWalletFacadeOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origWallet := common.WischoicerWalletRechargeEnabled
	t.Cleanup(func() { common.WischoicerWalletRechargeEnabled = origWallet })

	type routeProbe struct {
		method, path string
	}
	unified := []routeProbe{
		{http.MethodPost, "/api/wallet/unified-recharges"},
		{http.MethodGet, "/api/wallet/unified-recharges/2A7B9C00000000000000"},
		{http.MethodPost, "/api/wallet/unified-recharges/2A7B9C00000000000000/payment-attempts"},
	}
	retired := []routeProbe{
		{http.MethodPost, "/api/wallet/recharges"},
		{http.MethodGet, "/api/wallet/recharges"},
		{http.MethodGet, "/api/wallet/recharges/2A7B9C00000000000000"},
		{http.MethodGet, "/api/wallet/recharges/promotion"},
	}
	keptReadOnly := []routeProbe{
		{http.MethodGet, "/api/wallet/recharge-capabilities"},
		{http.MethodGet, "/api/wallet/recharge-history"},
		{http.MethodGet, "/api/wallet/recharge-history/2A7B9C00000000000000"},
		{http.MethodGet, "/api/wallet/recharges/config"},
		{http.MethodGet, "/api/wallet/recharges/solvency"},
		{http.MethodGet, "/api/wallet/recharges/2A7B9C00000000000000/credit"},
	}

	probe := func(engine *gin.Engine, r routeProbe) int {
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, httptest.NewRequest(r.method, r.path, strings.NewReader(`{"amountCents":23000}`)))
		return rec.Code
	}

	for _, wallet := range []bool{false, true} {
		common.WischoicerWalletRechargeEnabled = wallet
		engine := gin.New()
		SetApiRouter(engine)
		registered := map[string]bool{}
		for _, route := range engine.Routes() {
			registered[route.Method+" "+route.Path] = true
		}

		for _, r := range retired {
			// 已撤端点不允许以「别的方法模式撞路径」之外的形式存在：直接核对具体路径未注册。
			assert.Equal(t, http.StatusNotFound, probe(engine, r), "retired route %s %s must answer 404 (wallet=%t)", r.method, r.path, wallet)
		}
		// 旧 :orderNo 参数路由不得再注册（否则 GET /recharges/promotion 会被它接住）。
		assert.False(t, registered["GET /api/wallet/recharges/:orderNo"], "legacy :orderNo route must not be registered (wallet=%t)", wallet)
		assert.False(t, registered["GET /api/wallet/recharges/promotion"], "promotion route must not be registered (wallet=%t)", wallet)
		assert.False(t, registered["POST /api/wallet/recharges"], "legacy create must not be registered (wallet=%t)", wallet)

		for _, r := range append(append([]routeProbe{}, unified...), keptReadOnly...) {
			want := http.StatusNotFound
			if wallet {
				want = http.StatusUnauthorized // 未登录 401 证明路由存在且挂在 UserAuth 链后
			}
			assert.Equal(t, want, probe(engine, r), "probe %s %s (wallet=%t)", r.method, r.path, wallet)
		}
	}
}

// TestWalletRouteMiss_AnswersGenericNotFoundEnvelope 钉住浏览器区分「路由未挂载」与
// 「权威不存在」所依赖的线上形状（#244 评审 R2）：生产引擎上 /api 前缀的路由 miss
// 由 SetWebRouter 的 NoRoute → controller.RelayNotFound 回答 {error:{...}}——既不
// 带 {success:false}，也不带顶层 code:"NOT_FOUND"。钱包 façade 开启时已退场的旧四
// 端点必须是这种「路由未挂载」包络，绝不触发旧 handler 的权威不存在形状。
func TestWalletRouteMiss_AnswersGenericNotFoundEnvelope(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origWallet := common.WischoicerWalletRechargeEnabled
	t.Cleanup(func() { common.WischoicerWalletRechargeEnabled = origWallet })

	for _, wallet := range []bool{false, true} {
		common.WischoicerWalletRechargeEnabled = wallet
		engine := gin.New()
		SetApiRouter(engine)
		SetWebRouter(engine, WebAssets{IndexPage: []byte("dashboard")}, func(c *gin.Context) { c.Next() })

		// façade 关：全部钱包路由都是路由 miss；façade 开：只有已退场的旧四端点仍是 miss。
		probes := []struct{ method, path string }{
			{http.MethodGet, "/api/wallet/recharges/2A7B9C00000000000000"},
			{http.MethodPost, "/api/wallet/recharges"},
			{http.MethodGet, "/api/wallet/recharges"},
			{http.MethodGet, "/api/wallet/recharges/promotion"},
		}
		if !wallet {
			probes = append(probes,
				struct{ method, path string }{http.MethodGet, "/api/wallet/unified-recharges/2A7B9C00000000000000"},
				struct{ method, path string }{http.MethodGet, "/api/wallet/recharge-history/2A7B9C00000000000000"},
			)
		}
		for _, tc := range probes {
			t.Run(tc.method+" "+tc.path+" wallet="+map[bool]string{true: "on", false: "off"}[wallet], func(t *testing.T) {
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"amountCents":23000}`)))
				require.Equal(t, http.StatusNotFound, rec.Code, "route miss answers 404 (wallet=%t)", wallet)
				var body map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), "the route miss answers JSON")
				assert.Len(t, body, 1)
				assert.Contains(t, body, "error")
				assert.NotContains(t, body, "success", "a route miss never carries the legacy handler envelope")
				assert.NotContains(t, body, "code", "a route miss never carries the unified flat NOT_FOUND code")
			})
		}
	}
}

// TestWalletUnifiedAttemptRoute_UserScopedRateLimit 钉住 #125 R1（m1/R02）：
// 取码路由的限流是按用户的独立 scope 桶（UserCriticalRateLimit("unified-recharge")，
// UserAuth 之后按 user id 计数），不是与登录共用的按 IP CT 桶，更不是没有。
func TestWalletUnifiedAttemptRoute_UserScopedRateLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	// 认证与限流的全部全局状态：进测试保存、出测试恢复。
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevType := common.MainDatabaseType()
	prevRedis := common.RedisEnabled
	prevSecret := common.SessionSecret
	prevLimitEnable, prevLimitNum, prevLimitDur := common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration
	prevWallet := common.WischoicerWalletRechargeEnabled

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
	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetMainDatabaseType(prevType)
		common.RedisEnabled = prevRedis
		common.SessionSecret = prevSecret
		common.CriticalRateLimitEnable, common.CriticalRateLimitNum, common.CriticalRateLimitDuration = prevLimitEnable, prevLimitNum, prevLimitDur
		common.WischoicerWalletRechargeEnabled = prevWallet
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
	assert.NotEqual(t, http.StatusTooManyRequests, call(tokenB), "another user must have an independent bucket")
}

// TestWalletInternalCreditEndpoints_RouterAuthBoundary 硬边界探针（C-RBR-003）：
// 内部入账四端点经真实 SetApiRouter 挂载在 Token B（WischoicerBillingInternalEnabled）
// 之后，并与旧链退场互不影响——无 Token B 时整组 404；Token B 开启时缺 token / 错
// token 一律 401 UNAUTHORIZED；正确 Token B 在真实 SQLite 上跑通 NAQuotaChannel 在途
// 调用的完整生命周期：预留 → 回查 PENDING → 幂等重复预留 → 入账 → 回查 SUCCESS
// → 已入账不可释放；另一单预留后释放成功。
func TestWalletInternalCreditEndpoints_RouterAuthBoundary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevType := common.MainDatabaseType()
	prevRedis := common.RedisEnabled
	origEnabled, origToken, origNext := common.WischoicerBillingInternalEnabled, common.WischoicerBillingInternalServiceToken, common.WischoicerBillingInternalServiceTokenNext
	origRateLimit := common.CriticalRateLimitEnable
	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetMainDatabaseType(prevType)
		common.RedisEnabled = prevRedis
		common.WischoicerBillingInternalEnabled = origEnabled
		common.WischoicerBillingInternalServiceToken = origToken
		common.WischoicerBillingInternalServiceTokenNext = origNext
		common.CriticalRateLimitEnable = origRateLimit
	})

	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "wallet-internal-credit.db")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.WischoicerRechargeCredit{}, &model.AuditLog{}))
	model.DB, model.LOG_DB = db, db
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.CriticalRateLimitEnable = false
	user := model.User{Username: "na-quota-user", DisplayName: "na-quota-user", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Quota: 0}
	require.NoError(t, db.Create(&user).Error)

	type probe struct {
		method, path, body string
	}
	probes := []probe{
		{http.MethodPut, "/api/internal/wischoicer/recharge-reservations/ROUTE-PROBE-1", `{"newApiUserId":1,"quota":500,"amountCents":100,"currency":"CNY","paymentProvider":"wechat"}`},
		{http.MethodPost, "/api/internal/wischoicer/recharge-reservations/ROUTE-PROBE-1/release", `{"reason":"closed"}`},
		{http.MethodPost, "/api/internal/wischoicer/recharge-credits", `{"orderNo":"ROUTE-PROBE-1","newApiUserId":1,"quota":500,"amountCents":100,"currency":"CNY","paymentProvider":"wechat","transactionId":"wx-1","paidAt":1700000000}`},
		{http.MethodGet, "/api/internal/wischoicer/recharge-credits/ROUTE-PROBE-1", ""},
	}
	call := func(engine *gin.Engine, p probe, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(p.method, p.path, strings.NewReader(p.body))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("X-Internal-Service-Token", token)
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	common.WischoicerBillingInternalEnabled = false
	engine := gin.New()
	SetApiRouter(engine)
	for _, p := range probes {
		rec := call(engine, p, "")
		assert.Equal(t, http.StatusNotFound, rec.Code, "Token B off: %s %s must not be mounted", p.method, p.path)
	}

	common.WischoicerBillingInternalEnabled = true
	common.WischoicerBillingInternalServiceToken = "token-b-current-secret"
	common.WischoicerBillingInternalServiceTokenNext = ""
	engine = gin.New()
	SetApiRouter(engine)

	for _, p := range probes {
		for _, token := range []string{"", "wrong-token"} {
			rec := call(engine, p, token)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "missing/wrong Token B must be 401 on %s %s", p.method, p.path)
			assert.Contains(t, rec.Body.String(), "UNAUTHORIZED")
		}
	}
	const orderA = "/api/internal/wischoicer/recharge-reservations/ROUTE-PROBE-A"
	reserveA := probe{http.MethodPut, orderA, `{"newApiUserId":1,"quota":500,"amountCents":100,"currency":"CNY","paymentProvider":"wechat"}`}
	creditA := probe{http.MethodPost, "/api/internal/wischoicer/recharge-credits", `{"orderNo":"ROUTE-PROBE-A","newApiUserId":1,"quota":500,"amountCents":100,"currency":"CNY","paymentProvider":"wechat","transactionId":"wx-1","paidAt":1700000000}`}
	getA := probe{http.MethodGet, "/api/internal/wischoicer/recharge-credits/ROUTE-PROBE-A", ""}
	releaseA := probe{http.MethodPost, orderA + "/release", `{"reason":"closed"}`}
	orderB := "/api/internal/wischoicer/recharge-reservations/ROUTE-PROBE-B"
	reserveB := probe{http.MethodPut, orderB, `{"newApiUserId":1,"quota":200,"amountCents":40,"currency":"CNY","paymentProvider":"wechat"}`}
	releaseB := probe{http.MethodPost, orderB + "/release", `{"reason":"closed"}`}
	getB := probe{http.MethodGet, "/api/internal/wischoicer/recharge-credits/ROUTE-PROBE-B", ""}

	// 1) 预留 → 2) 同单重复预留幂等 → 3) 回查 RESERVED。
	rec := call(engine, reserveA, "token-b-current-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"success":true,"data":{"reserved":true,"duplicate":false}}`, rec.Body.String())
	rec = call(engine, reserveA, "token-b-current-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"success":true,"data":{"reserved":true,"duplicate":true}}`, rec.Body.String())
	rec = call(engine, getA, "token-b-current-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"RESERVED"`)

	// 4) 入账 → 用户 quota 真实增加 → 5) 回查 SUCCESS 并带微信单号。
	rec = call(engine, creditA, "token-b-current-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"success":true,"data":{"credited":true,"duplicate":false,"orderNo":"ROUTE-PROBE-A"}}`, rec.Body.String())
	var reloaded model.User
	require.NoError(t, db.First(&reloaded, user.Id).Error)
	assert.Equal(t, 500, reloaded.Quota, "credit must land on the real user row")
	rec = call(engine, getA, "token-b-current-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"SUCCESS"`)
	assert.Contains(t, rec.Body.String(), `"transactionId":"wx-1"`)
	// 6) 已入账不可释放（资金已入账）：409，且 quota 不变。
	rec = call(engine, releaseA, "token-b-current-secret")
	assert.Equal(t, http.StatusConflict, rec.Code, "a SUCCESS credit must not be released: %s", rec.Body.String())
	require.NoError(t, db.First(&reloaded, user.Id).Error)
	assert.Equal(t, 500, reloaded.Quota)

	// 7) 另一单预留后释放：200 released，回查 RELEASED。
	rec = call(engine, reserveB, "token-b-current-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = call(engine, releaseB, "token-b-current-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{"success":true,"data":{"released":true}}`, rec.Body.String())
	rec = call(engine, getB, "token-b-current-secret")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"status":"RELEASED"`)
}
