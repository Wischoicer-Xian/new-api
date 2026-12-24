package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
