package router

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ssoGateTestAuthorizeURL 是隔离用例里给 SsoStart 的跳转目标（与生产固定 path 同形；
// 测试直接置 common.WischoicerSsoAuthorizeURL，不经 boot 校验）。
const ssoGateTestAuthorizeURL = "https://sso.example.com/bff/gateway/user/sso/authorize"

// withSsoGateState 在测试期间钉住 boot 解析出的 SSO gate 变量：SetApiRouter 在注册时消费
// common.LegacySsoPatDisabled / common.WischoicerSsoEnabled，SsoStart 每请求读
// common.WischoicerSsoAuthorizeURL。env 三态解析本身由 common 包的
// TestInitWischoicerSsoConfig_GateTruthTable 覆盖，这里只钉注册分支与请求行为。
func withSsoGateState(t *testing.T, legacyDisabled, ssoEnabled bool) {
	t.Helper()
	originalLegacyDisabled := common.LegacySsoPatDisabled
	originalSsoEnabled := common.WischoicerSsoEnabled
	originalAuthorizeURL := common.WischoicerSsoAuthorizeURL
	originalSessionSecret := common.SessionSecret
	common.LegacySsoPatDisabled = legacyDisabled
	common.WischoicerSsoEnabled = ssoEnabled
	common.WischoicerSsoAuthorizeURL = ssoGateTestAuthorizeURL
	common.SessionSecret = "sso-gate-test-secret"
	t.Cleanup(func() {
		common.LegacySsoPatDisabled = originalLegacyDisabled
		common.WischoicerSsoEnabled = originalSsoEnabled
		common.WischoicerSsoAuthorizeURL = originalAuthorizeURL
		common.SessionSecret = originalSessionSecret
	})
}

// TestSsoLoginGateRegistrationStates 钉住 WIS-1060 验收第 2 条：开关在旧入口路由处真实
// 消费、true/false 两态行为各异。true 态任何可读正文一律 410+no-store（畸形 JSON 也 410，
// 不跳转、不写 Cookie）；false/未设置原样走旧链——同样的畸形 JSON 仍是 SsoLogin 的 400。
func TestSsoLoginGateRegistrationStates(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("legacy disabled registers rejection handler", func(t *testing.T) {
		withSsoGateState(t, true, false)
		setupRelayRouterTestDB(t)
		engine := gin.New()
		SetApiRouter(engine)

		for _, tc := range []struct {
			name        string
			body        string
			contentType string
		}{
			{"valid json body", `{"access_token":"pat-value","redirect":"/console"}`, "application/json"},
			{"malformed json body", `{"access_token":`, "application/json"},
			{"form post body", "access_token=pat-value", "application/x-www-form-urlencoded"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/sso/login", strings.NewReader(tc.body))
				req.Header.Set("Content-Type", tc.contentType)
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)

				assert.Equal(t, http.StatusGone, rec.Code, rec.Body.String())
				// RFC v1 契约的精确响应体：成功态 false + 固定 message，无任何附加字段。
				assert.JSONEq(t, `{"success":false,"message":"Legacy PAT login is disabled"}`, rec.Body.String(), rec.Body.String())
				assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
				assert.Empty(t, rec.Header().Get("Location"), "must not redirect")
				assert.Empty(t, rec.Header().Values("Set-Cookie"), "must not write cookies")
			})
		}
	})

	t.Run("legacy enabled keeps original chain", func(t *testing.T) {
		withSsoGateState(t, false, false)
		setupRelayRouterTestDB(t)
		engine := gin.New()
		SetApiRouter(engine)

		// 与 true 态同一畸形 JSON：旧链上绑定失败 → 400，证明注册的仍是旧处理器。
		req := httptest.NewRequest(http.MethodPost, "/api/sso/login", strings.NewReader(`{"access_token":`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "access_token is required")
		assert.NotEqual(t, http.StatusGone, rec.Code)
	})
}

// TestSsoLoginGoneBodyProtectionPriority 钉住真态的公共体积保护优先级：超限 413、
// 读流失败 400 先行（组级 AnonymousRequestBodyLimit），可读正文（含畸形 JSON）才 410。
func TestSsoLoginGoneBodyProtectionPriority(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withSsoGateState(t, true, false)
	setupRelayRouterTestDB(t)

	originalLimitKB := constant.AnonymousRequestBodyLimitKB
	constant.AnonymousRequestBodyLimitKB = 1 // 1 KiB
	t.Cleanup(func() { constant.AnonymousRequestBodyLimitKB = originalLimitKB })

	engine := gin.New()
	SetApiRouter(engine)

	// 超限正文：2 KiB > 1 KiB，体积保护先行拒绝，绝不落到 410 处理器。
	req := httptest.NewRequest(http.MethodPost, "/api/sso/login", strings.NewReader(strings.Repeat("a", 2<<10)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())

	// 读流失败：400（体积保护语义），不是 410。
	req = httptest.NewRequest(http.MethodPost, "/api/sso/login", iotest.ErrReader(errors.New("stream read failure")))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
}

// TestSsoLoginGoneDoesNotConsumeSharedSsoBucket 钉住限流隔离：同 IP 连续 31 次旧请求均
// 410 后，合法 v2 start 仍应 302（拒绝路径未消耗共享 SSO 桶额度）。两条路由共用
// SsoRateLimit 的 mark+ClientIP 桶（30 req/60s）——若拒绝处理器被错误挂上同一限流器，
// 第 31 次旧请求或紧随的 v2 start 会拿到 429。
func TestSsoLoginGoneDoesNotConsumeSharedSsoBucket(t *testing.T) {
	gin.SetMode(gin.TestMode)
	withSsoGateState(t, true, true)
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.AuthFlow{}))

	engine := gin.New()
	SetApiRouter(engine)

	body := `{"access_token":"pat-value","redirect":"/console"}`
	for i := 0; i < 31; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/sso/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusGone, rec.Code, "request %d: %s", i+1, rec.Body.String())
	}

	// 合法 v2 start：SSO 桶未被拒绝流量消耗，首请求即过限流并 302 到 authorize URL。
	req := httptest.NewRequest(http.MethodGet, "/api/sso/wischoicer/start", nil)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusFound, rec.Code, rec.Body.String())
	location := rec.Header().Get("Location")
	assert.Contains(t, location, ssoGateTestAuthorizeURL)
	assert.Contains(t, location, "flow_token=")
}
