package router

import (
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
// 开关同时开启时挂载；开关关时整条路由不存在（404 路由 miss，而非 401/403），
// legacy 六档建单路由的挂载不受影响——这就是「开关回退即恢复 legacy」的路由层
// 语义。handler 行为（纵深守卫、金额门禁、身份派生）由 controller/
// wischoicer_wallet_test.go 覆盖，此处不重复。
func TestWalletUnifiedRechargeRoute_GatedByFlag(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origWallet, origUnified := common.WischoicerWalletRechargeEnabled, common.WischoicerUnifiedRechargeEnabled
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled = origWallet
		common.WischoicerUnifiedRechargeEnabled = origUnified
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

	// 钱包 façade 开、新链路开关关（= 回退 legacy 的运行形态）：legacy 建单路由
	// 挂载（未登录 401 证明命中），unified 路由仍不存在。
	common.WischoicerWalletRechargeEnabled = true
	common.WischoicerUnifiedRechargeEnabled = false
	engine = buildEngine()
	assert.Equal(t, http.StatusNotFound, probe(engine, "/api/wallet/unified-recharges"), "unified route must NOT mount while the flag is off")
	assert.Equal(t, http.StatusUnauthorized, probe(engine, "/api/wallet/recharges"), "legacy six-tier recharge route must stay mounted (401 without session)")

	// 双闸全开：unified 路由挂载（未登录 401 证明命中路由，进入 UserAuth 链）。
	// #125 的查单与取码路由与建单同闸挂载；取码路由是 POST（换码副作用），
	// 未登录同样 401。
	common.WischoicerUnifiedRechargeEnabled = true
	engine = buildEngine()
	assert.Equal(t, http.StatusUnauthorized, probe(engine, "/api/wallet/unified-recharges"), "unified route must mount when both gates are on (401 without session)")
	assert.Equal(t, http.StatusUnauthorized, probeGet(engine, "/api/wallet/unified-recharges/2A7B9C00000000000000"), "#125 detail route must mount with the same gates")
	assert.Equal(t, http.StatusUnauthorized, probe(engine, "/api/wallet/unified-recharges/2A7B9C00000000000000/payment-attempts"), "#125 payment-attempt route must mount with the same gates")
	assert.Equal(t, http.StatusUnauthorized, probe(engine, "/api/wallet/recharges"), "legacy route unaffected by the unified flag")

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
