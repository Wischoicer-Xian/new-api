package router

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// accessTokenExemptRoutes are /api routes that never reach dashboard
// authentication, so a personal access token has no rule to satisfy there.
var accessTokenExemptRoutes = []string{
	// Anonymous pages and setup.
	"GET /api/setup",
	"POST /api/setup",
	"GET /api/status",
	"GET /api/uptime/status",
	"GET /api/notice",
	"GET /api/user-agreement",
	"GET /api/privacy-policy",
	"GET /api/about",
	"GET /api/home_page_content",
	"GET /api/ratio_config",
	"GET /api/user/groups",

	// Anonymous account entry points.
	"GET /api/verification",
	"GET /api/reset_password",
	"POST /api/user/reset",
	"POST /api/user/register",
	"GET /api/user/login/encryption-key",
	"POST /api/user/login",
	"POST /api/user/login/2fa",
	"POST /api/user/login/verify",
	"POST /api/user/login/passkey/begin",
	"POST /api/user/login/passkey/finish",
	"POST /api/user/passkey/login/begin",
	"POST /api/user/passkey/login/finish",
	"GET /api/oauth/wechat",
	"GET /api/oauth/telegram/login",
	"GET /api/oauth/telegram/bind/:flow_token",

	// Browser session cookie endpoints.
	"POST /api/user/auth/refresh",
	"POST /api/user/auth/logout",

	// 仅独立服务令牌可访问，拒绝个人令牌和控制台会话。
	"POST /api/internal/wischoicer/identity/lookup",
	"POST /api/internal/wischoicer/identity",
	"POST /api/internal/wischoicer/identity/recover",
	"POST /api/internal/wischoicer/identity/revoke",
	"POST /api/internal/wischoicer/identity/password",
	"POST /api/internal/wischoicer/identity/enterprise-detach",
	"POST /api/internal/wischoicer/identity/scoped-pat/ensure",
	"POST /api/internal/wischoicer/identity/scoped-pat/rotate",
	"POST /api/internal/wischoicer/identity/scoped-pat/revoke",
	"GET /api/internal/wischoicer/fees/:id/balance",
	"GET /api/internal/wischoicer/fees/:id/summary",
	"GET /api/internal/wischoicer/fees/:id/tasks",
	"GET /api/internal/wischoicer/fees/:id/details",
	"GET /api/internal/wischoicer/fees/:id/analytics",
	"POST /api/internal/wischoicer/subscriptions/grants",
	"GET /api/internal/wischoicer/subscriptions/grants/:productCode/:grantKey",
	"POST /api/internal/wischoicer/subscriptions/grants/:productCode/:grantKey/void",
	"PUT /api/internal/wischoicer/subscriptions/grants/:productCode/:grantKey/window",
	"PUT /api/internal/wischoicer/usage-policies/:productCode",
	"GET /api/internal/wischoicer/usage-policies/:productCode",
	"GET /api/internal/wischoicer/usage-policies/:productCode/status",

	// Payment callbacks.
	"POST /api/stripe/webhook",
	"POST /api/creem/webhook",
	"POST /api/waffo/webhook",
	"POST /api/waffo-pancake/webhook/:env",
	"GET /api/user/epay/notify",
	"POST /api/user/epay/notify",
	"GET /api/subscription/epay/notify",
	"POST /api/subscription/epay/notify",
	"GET /api/subscription/epay/return",
	"POST /api/subscription/epay/return",

	// API key authentication (TokenAuthReadOnly).
	"GET /api/usage/token/",
	"GET /api/log/token",
}

// accessTokenHelperRoutes are declared through handlePermissionRoute outside
// channelPermissionRoutes.
var accessTokenHelperRoutes = map[string]authz.Permission{
	"GET /api/task_plugin_options": authz.TaskPluginBind,
	"GET /api/audit":               authz.AuditRead,
}

func newAccessTokenScopeTestEngine(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	// 钱包 façade 按 Token A 配置条件挂载；这里强制挂上，它的 PAT 规则才会被下面的覆盖断言到。
	walletRechargeEnabled := common.WischoicerWalletRechargeEnabled
	common.WischoicerWalletRechargeEnabled = true
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled = walletRechargeEnabled
	})
	subGrantEnabled := common.WischoicerSubscriptionGrantEnabled
	common.WischoicerSubscriptionGrantEnabled = true
	t.Cleanup(func() { common.WischoicerSubscriptionGrantEnabled = subGrantEnabled })
	// A permission route that is also in the static table panics here.
	require.NotPanics(t, func() {
		SetApiRouter(engine)
		SetDashboardRouter(engine)
		SetRelayRouter(engine)
		SetTaskPluginProtocolRouter(engine)
		SetVideoRouter(engine)
		SetTaskRouter(engine)
	})
	return engine
}

func TestAccessTokenRouteRulesCoverEveryDashboardRoute(t *testing.T) {
	engine := newAccessTokenScopeTestEngine(t)
	exempt := map[string]bool{}
	for _, key := range accessTokenExemptRoutes {
		exempt[key] = true
	}
	registered := map[string]bool{}
	panel := map[string]bool{}
	for _, route := range engine.Routes() {
		if !strings.HasPrefix(route.Path, "/api/") && !strings.HasPrefix(route.Path, "/pg/") {
			continue
		}
		key := route.Method + " " + route.Path
		registered[key] = true
		if !exempt[key] {
			panel[key] = true
		}
	}
	for _, key := range accessTokenExemptRoutes {
		assert.True(t, registered[key], "exempt route %s is no longer registered", key)
	}

	declared := map[string]int{}
	for _, key := range middleware.AccessTokenRouteRuleKeys() {
		declared[key]++
	}
	for key := range panel {
		assert.Equal(t, 1, declared[key], "panel route %s must be declared exactly once", key)
	}
	for key := range declared {
		assert.True(t, panel[key], "declared route %s is not a registered panel route", key)
	}

	permissionRoutes := map[string]authz.Permission{}
	for _, route := range channelPermissionRoutes {
		permissionRoutes[route.method+" "+joinPaths("/api/channel", route.path)] = route.permission
	}
	for key, permission := range accessTokenHelperRoutes {
		permissionRoutes[key] = permission
	}
	for key, permission := range permissionRoutes {
		rule, ok := middleware.AccessTokenRouteRule(key)
		require.True(t, ok, key)
		assert.Equal(t, "scope", rule.Kind(), key)
		assert.Equal(t, service.AccessTokenScopeOf(permission), rule.Scope(), key)
	}
}

func TestDashboardPerfMetricsRequiresAdminReadAccess(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserAccessToken{}, &model.AuditLog{}, &model.PerfMetric{}))
	engine := gin.New()
	SetApiRouter(engine)
	for _, tc := range []struct {
		name, scope string
		role, want  int
	}{
		{"guest", "", 0, http.StatusUnauthorized},
		{"member", "log:read", common.RoleCommonUser, http.StatusForbidden},
		{"admin-profile", "profile:read", common.RoleAdminUser, http.StatusForbidden},
		{"admin-log", "log:read", common.RoleAdminUser, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/data/perf-metrics/summary", nil)
			if tc.role != 0 {
				user := model.User{Username: tc.name, AffCode: tc.name, Role: tc.role, Group: "default", Status: common.UserStatusEnabled}
				require.NoError(t, model.DB.Create(&user).Error)
				suffix, err := common.GenerateRandomCharsKey(43)
				require.NoError(t, err)
				raw := model.AccessTokenPrefix + suffix
				token := model.UserAccessToken{Name: tc.name, TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
				require.NoError(t, token.SetScopes([]string{tc.scope}))
				require.NoError(t, model.CreateUserAccessToken(user.Id, &token, service.AccessTokenMaxPerUser))
				req.Header.Set("Authorization", "Bearer "+raw)
			}
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, req)
			assert.Equal(t, tc.want, recorder.Code)
			assert.Contains(t, recorder.Header().Get("Cache-Control"), "no-store")
		})
	}
}

func TestAccessTokenCatalogCoversEveryPermission(t *testing.T) {
	catalog := service.AccessTokenCatalog(1, common.RoleRootUser)
	scopes := map[string]bool{}
	resources := map[string]int{}
	for _, group := range catalog {
		for _, resource := range group.Resources {
			resources[resource.Resource]++
			for _, action := range resource.Actions {
				scopes[resource.Resource+":"+action.Action] = true
			}
		}
	}
	for _, permission := range authz.AllPermissions() {
		assert.True(t, scopes[service.AccessTokenScopeOf(permission)], "root catalog lacks %s", service.AccessTokenScopeOf(permission))
	}
	for resource, count := range resources {
		assert.Equal(t, 1, count, "resource %s appears in more than one catalog entry", resource)
	}
}

func TestAccessTokenVerificationScopesAreAllListed(t *testing.T) {
	files, err := filepath.Glob("../service/*.go")
	require.NoError(t, err)
	fileSet := token.NewFileSet()
	var scopes []string
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fileSet, file, nil, 0)
		require.NoError(t, err)
		for _, declaration := range parsed.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok || general.Tok != token.CONST {
				continue
			}
			for _, spec := range general.Specs {
				value := spec.(*ast.ValueSpec)
				for i, name := range value.Names {
					if !strings.HasPrefix(name.Name, "VerificationScope") || i >= len(value.Values) {
						continue
					}
					literal, ok := value.Values[i].(*ast.BasicLit)
					require.True(t, ok, name.Name)
					scope, err := strconv.Unquote(literal.Value)
					require.NoError(t, err)
					scopes = append(scopes, scope)
				}
			}
		}
	}
	require.NotEmpty(t, scopes)
	for _, scope := range scopes {
		_, listed := service.AccessTokenVerificationScope(scope)
		assert.True(t, listed, "verification scope %s has no access token rule", scope)
	}
}

// 机器调用方（Scoped PAT）用的钱包与令牌原语：规则少一条，持令牌的调用方就是 403，
// 规则写松一条，就是把充值或建 Key 的权限交给了不该有的令牌。
func TestAccessTokenRouteRules_WischoicerMachineRoutes(t *testing.T) {
	want := map[string]string{
		"GET /api/wallet/recharges/config":          "wallet:read",
		"GET /api/wallet/recharges/solvency":        "wallet:read",
		"GET /api/wallet/recharges/:orderNo/credit": "wallet:read",
		// #244 只读能力与充值历史：取代旧列表/旧详情的机器只读路径，按 wallet:read 显式登记。
		"GET /api/wallet/recharge-capabilities":     "wallet:read",
		"GET /api/wallet/recharge-history":          "wallet:read",
		"GET /api/wallet/recharge-history/:orderNo": "wallet:read",
		"POST /api/token/ensure":                    "api_key:write",
		"POST /api/token/:id/quota":                 "api_key:write",
		// #26 PR-A：减额走既有调额端点（api_key:write），净消费只读原语是 api_key:read。
		"GET /api/token/:id/usage-summary": "api_key:read",
	}
	for key, scope := range want {
		rule, declared := middleware.AccessTokenRouteRule(key)
		require.True(t, declared, "%s must be declared", key)
		assert.Equal(t, scope, rule.Scope(), key)
	}
	// 统一收银台三端点只走浏览器会话：任何访问令牌（含 legacy）一律拒绝，绝不因
	// 未声明而放行。
	for _, key := range []string{
		"POST /api/wallet/unified-recharges",
		"GET /api/wallet/unified-recharges/:orderNo",
		"POST /api/wallet/unified-recharges/:orderNo/payment-attempts",
	} {
		rule, declared := middleware.AccessTokenRouteRule(key)
		require.True(t, declared, "%s must be declared", key)
		assert.Equal(t, "session", rule.Kind(), key)
	}
}

func TestManagedRoutesRejectDashboardCredentials(t *testing.T) {
	t.Setenv("WISCHOICER_IDENTITY_TOKEN", strings.Repeat("x", 48))
	origSubGrant := common.WischoicerSubscriptionGrantEnabled
	origSubToken := common.WischoicerSubscriptionGrantToken
	common.WischoicerSubscriptionGrantToken = strings.Repeat("g", 48)
	common.WischoicerSubscriptionGrantEnabled = true
	t.Cleanup(func() {
		common.WischoicerSubscriptionGrantToken = origSubToken
		common.WischoicerSubscriptionGrantEnabled = origSubGrant
	})
	r := newAccessTokenScopeTestEngine(t)
	for _, route := range accessTokenExemptRoutes {
		if !strings.Contains(route, "/internal/wischoicer/") {
			continue
		}
		method, path, _ := strings.Cut(route, " ")
		req := httptest.NewRequest(method, strings.Replace(path, ":id", "1", 1), nil)
		req.Header.Set("Authorization", "Bearer dashboard-fixture")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		assert.Equal(t, 401, w.Code, route)
		if strings.Contains(route, "/scoped-pat/") {
			assert.Equal(t, "no-store", w.Header().Get("Cache-Control"), route)
		}
	}
}

// #26 PR-A：减额与净消费原语经真实 UserAuth() 链鉴权。减额复用既有调额端点，
// 只认 api_key:write；净消费只认 api_key:read 且响应禁止缓存；两个 scope 不互相放行。
// 个人签发入口的会话要求不变：持 PAT 列出个人访问令牌仍被拒。
func TestTokenQuotaPrimitivesRequireMatchingScopeOnRealAuthChain(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserAccessToken{}, &model.AuditLog{}, &model.Option{},
		&model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.TokenQuotaAdjustment{}, &model.Log{}))
	require.NoError(t, model.EnsureLegacyAccessTokenRetireAt(time.Now().Unix()))
	engine := gin.New()
	SetApiRouter(engine)

	user := model.User{Username: "quota-route-user", AffCode: "quota-route-user", Role: common.RoleCommonUser,
		Group: "default", Status: common.UserStatusEnabled}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "quota-route-key-000000000000000000000001", Name: "member",
		Status: common.TokenStatusEnabled, RemainQuota: 100, ExpiredTime: -1}
	require.NoError(t, model.DB.Create(&token).Error)
	const start = int64(1_750_000_000)
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		UserId: user.Id, TokenId: token.Id, Type: model.LogTypeConsume, Quota: 40, CreatedAt: start}).Error)
	scoped := func(scopes ...string) string {
		suffix, err := common.GenerateRandomCharsKey(43)
		require.NoError(t, err)
		raw := model.AccessTokenPrefix + suffix
		pat := model.UserAccessToken{Name: scopes[0], TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
		require.NoError(t, pat.SetScopes(scopes))
		require.NoError(t, model.CreateUserAccessToken(user.Id, &pat, service.AccessTokenMaxPerUser))
		return raw
	}
	reader, writer := scoped("api_key:read"), scoped("api_key:write")
	call := func(method, path, credential, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+credential)
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, req)
		return recorder
	}
	summaryPath := fmt.Sprintf("/api/token/%d/usage-summary?startTimestamp=%d&endTimestamp=%d", token.Id, start, start+3600)
	decreasePath := fmt.Sprintf("/api/token/%d/quota", token.Id)

	response := call(http.MethodGet, summaryPath, reader, "")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(t, response.Header().Get("Cache-Control"), "no-store")
	assert.Contains(t, response.Body.String(), `"netConsumedQuota":40`)
	assert.NotContains(t, response.Body.String(), "quota-route-key")

	response = call(http.MethodGet, summaryPath, writer, "")
	assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), `"code":"ACCESS_TOKEN_SCOPE_DENIED"`)

	response = call(http.MethodPost, decreasePath, writer, `{"delta":-30,"idempotencyKey":"route:DEC-1","period":"2026-W51"}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), `"appliedDelta":-30`)
	assert.Contains(t, response.Body.String(), `"remainQuota":70`)

	response = call(http.MethodPost, decreasePath, reader, `{"delta":-30,"idempotencyKey":"route:DEC-2"}`)
	assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), `"code":"ACCESS_TOKEN_SCOPE_DENIED"`)

	response = call(http.MethodGet, "/api/user/access_tokens", writer, "")
	assert.Equal(t, http.StatusForbidden, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), `"code":"AUTH_SESSION_REQUIRED"`)

	var audit model.AuditLog
	require.NoError(t, model.LOG_DB.Where("action = ?", "token.quota_adjust").Order("id desc").First(&audit).Error)
	assert.True(t, audit.Success)
	params, err := common.Marshal(audit.Other.Op.Params)
	require.NoError(t, err)
	assert.Contains(t, string(params), `"delta":-30`)
	assert.Contains(t, string(params), `"period":"2026-W51"`)
	assert.Contains(t, string(params), `"idempotency_key":"route:DEC-1"`)
	assert.NotContains(t, string(params), "quota-route-key")
}

func TestDashboardPOSTAliases(t *testing.T) {
	engine := newAccessTokenScopeTestEngine(t)
	handlers := make(map[string]string)
	for _, route := range engine.Routes() {
		handlers[route.Method+" "+route.Path] = route.Handler
	}
	samplePath := strings.NewReplacer(
		":id", "42", ":provider_id", "7", ":sid", "session", ":binding_type", "email",
		":node_name", "node-a", ":key", "example", ":version", "1.0.0",
	)
	for _, tc := range []struct{ original, postPath string }{
		{"DELETE /api/user/sessions/:sid", "/api/user/sessions/:sid/revoke"},
		{"DELETE /api/user/self", "/api/user/self/close"},
		{"PATCH /api/user/access_tokens/:id", "/api/user/access_tokens/:id/update"},
		{"DELETE /api/user/access_tokens/:id", "/api/user/access_tokens/:id/delete"},
		{"DELETE /api/user/access_tokens/legacy", "/api/user/access_tokens/legacy/revoke"},
		{"DELETE /api/user/passkey", "/api/user/passkey/remove"},
		{"DELETE /api/user/oauth/bindings/:provider_id", "/api/user/oauth/bindings/:provider_id/unbind"},
		{"DELETE /api/user/:id/oauth/bindings/:provider_id", "/api/user/:id/oauth/bindings/:provider_id/unbind"},
		{"DELETE /api/user/:id/bindings/:binding_type", "/api/user/:id/bindings/:binding_type/clear"},
		{"DELETE /api/user/:id", "/api/user/:id/delete"},
		{"DELETE /api/user/:id/reset_passkey", "/api/user/:id/reset_passkey"},
		{"DELETE /api/user/:id/2fa", "/api/user/:id/2fa/disable"},
		{"PATCH /api/subscription/admin/plans/:id", "/api/subscription/admin/plans/:id/status"},
		{"DELETE /api/subscription/admin/user_subscriptions/:id", "/api/subscription/admin/user_subscriptions/:id/delete"},
		{"PATCH /api/option/request_policy", "/api/option/request_policy"},
		{"PATCH /api/option/model_pricing", "/api/option/model_pricing"},
		{"DELETE /api/option/channel_affinity_cache", "/api/option/channel_affinity_cache/clear"},
		{"DELETE /api/custom-oauth-provider/:id", "/api/custom-oauth-provider/:id/delete"},
		{"DELETE /api/performance/disk_cache", "/api/performance/disk_cache/clear"},
		{"DELETE /api/performance/logs", "/api/performance/logs/clear"},
		{"DELETE /api/plugin/task/:key/versions/:version", "/api/plugin/task/:key/versions/:version/delete"},
		{"DELETE /api/token/:id", "/api/token/:id/delete"},
		{"DELETE /api/redemption/invalid", "/api/redemption/invalid/clear"},
		{"DELETE /api/redemption/:id", "/api/redemption/:id/delete"},
		{"DELETE /api/system-task/history", "/api/system-task/history/clear"},
		{"DELETE /api/system-info/stale-instances", "/api/system-info/stale-instances/clear"},
		{"DELETE /api/system-info/instances/:node_name", "/api/system-info/instances/:node_name/delete"},
		{"DELETE /api/prefill_group/:id", "/api/prefill_group/:id/delete"},
		{"DELETE /api/vendors/:id", "/api/vendors/:id/delete"},
		{"DELETE /api/models/:id", "/api/models/:id/delete"},
		{"DELETE /api/deployments/:id", "/api/deployments/:id/delete"},
		{"DELETE /api/channel/disabled", "/api/channel/disabled/clear"},
		{"DELETE /api/channel/:id", "/api/channel/:id/actions/delete"},
		{"DELETE /api/channel/ollama/delete", "/api/channel/ollama/delete"},
	} {
		t.Run(tc.original, func(t *testing.T) {
			post := "POST " + tc.postPath
			require.NotEmpty(t, handlers[tc.original])
			require.Equal(t, handlers[tc.original], handlers[post])
			originalRule, ok := middleware.AccessTokenRouteRule(tc.original)
			require.True(t, ok)
			postRule, ok := middleware.AccessTokenRouteRule(post)
			require.True(t, ok)
			assert.Equal(t, originalRule, postRule)

			for _, request := range []string{tc.original, post} {
				method, path, _ := strings.Cut(request, " ")
				req := httptest.NewRequest(method, samplePath.Replace(path), nil)
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("Origin", "https://other.example")
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				assert.Equal(t, http.StatusUnauthorized, rec.Code, request)
			}
		})
	}
}

func TestDashboardPOSTAuthorizationAndAudit(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserAccessToken{}, &model.AuditLog{}, &model.Option{}))
	engine := gin.New()
	SetApiRouter(engine)
	user := model.User{Username: "post-user", AffCode: "post", Role: common.RoleRootUser, Group: "default", Status: common.UserStatusEnabled}
	require.NoError(t, model.DB.Create(&user).Error)
	raw := model.AccessTokenPrefix + strings.Repeat("a", 43)
	token := model.UserAccessToken{Name: "dashboard", TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
	require.NoError(t, token.SetScopes([]string{"api_key:write", "account_security:write", "ops:write", "option:write"}))
	require.NoError(t, model.CreateUserAccessToken(user.Id, &token, service.AccessTokenMaxPerUser))

	for _, tc := range []struct{ path, code string }{
		{"/api/models/42/delete", "ACCESS_TOKEN_SCOPE_DENIED"},
		{"/api/channel/42/actions/delete", "ACCESS_TOKEN_SCOPE_DENIED"},
		{"/api/user/access_tokens/1/update", "AUTH_SESSION_REQUIRED"},
		{"/api/user/access_tokens/1/delete", "AUTH_SESSION_REQUIRED"},
		{"/api/user/self/close", "SECURITY_PROOF_REQUIRED"},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code, tc.path)
		assert.Contains(t, rec.Body.String(), tc.code)
	}

	// A stale pricing change has the same conflict contract over both methods.
	const stale = `{"changes":[{"model_name":"example","expected_version":"outdated","pricing":{}}]}`
	for _, method := range []string{http.MethodPatch, http.MethodPost} {
		req := httptest.NewRequest(method, "/api/option/model_pricing", strings.NewReader(stale))
		req.Header.Set("Authorization", "Bearer "+raw)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusConflict, rec.Code, method)
		assert.JSONEq(t, `{"success":false,"message":"model pricing changed; reload before saving: example"}`, rec.Body.String())
	}

	key := model.Token{UserId: user.Id, Name: "test", Key: "dashboard-test-key"}
	require.NoError(t, model.DB.Create(&key).Error)
	for _, tc := range []struct {
		path, action string
		success      bool
	}{
		{"/api/token/" + strconv.Itoa(key.Id) + "/delete", "token.delete", true},
		{"/api/performance/logs/clear?mode=invalid", "performance.clear_logs", false},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, tc.path)
		var entries []model.AuditLog
		require.NoError(t, model.LOG_DB.Where("action = ?", tc.action).Find(&entries).Error)
		require.Len(t, entries, 1)
		assert.Equal(t, http.MethodPost, entries[0].Method)
		assert.Equal(t, tc.success, entries[0].Success)
	}
	var count int64
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", key.Id).Count(&count).Error)
	assert.Zero(t, count)
}
