package router

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// WIS #83 / #88：两条 root 管理端点的路由级鉴权。TestTaskSettlementReviewEndpoints 直接调用
// handler，这里经 SetApiRouter 的中间件链断言匿名 401、非 root 管理员 403、PAT scope 生效。
func TestTaskSettlementReviewRoutesRequireRootAndScope(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.UserAccessToken{}, &model.AuditLog{}, &model.TaskBillingLedger{}))
	engine := gin.New()
	SetApiRouter(engine)

	makeToken := func(t *testing.T, name string, role int, scope string) string {
		t.Helper()
		user := model.User{Username: name, AffCode: name, Role: role, Group: "default", Status: common.UserStatusEnabled}
		require.NoError(t, model.DB.Create(&user).Error)
		suffix, err := common.GenerateRandomCharsKey(43)
		require.NoError(t, err)
		raw := model.AccessTokenPrefix + suffix
		token := model.UserAccessToken{Name: name, TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
		require.NoError(t, token.SetScopes([]string{scope}))
		require.NoError(t, model.CreateUserAccessToken(user.Id, &token, service.AccessTokenMaxPerUser))
		return raw
	}
	rootRead := makeToken(t, "settlement-root-read", common.RoleRootUser, "ops:read")
	rootWrite := makeToken(t, "settlement-root-write", common.RoleRootUser, "ops:write")
	rootWrongScope := makeToken(t, "settlement-root-log", common.RoleRootUser, "log:read")
	adminWrite := makeToken(t, "settlement-admin-write", common.RoleAdminUser, "ops:write")

	ledgerID := strconv.FormatInt(987654321, 10)
	for _, tc := range []struct {
		name, method, target, body, bearer string
		want                               int
	}{
		{"list anonymous", http.MethodGet, "/api/task-settlement-reviews", "", "", http.StatusUnauthorized},
		{"list admin is not root", http.MethodGet, "/api/task-settlement-reviews", "", adminWrite, http.StatusForbidden},
		{"list without the ops:read scope", http.MethodGet, "/api/task-settlement-reviews", "", rootWrongScope, http.StatusForbidden},
		{"list with ops:read", http.MethodGet, "/api/task-settlement-reviews", "", rootRead, http.StatusOK},
		{"resolve anonymous", http.MethodPost, "/api/task-settlement-reviews/" + ledgerID + "/resolutions", `{"decision":"funds_handled","net_quota":0}`, "", http.StatusUnauthorized},
		{"resolve admin is not root", http.MethodPost, "/api/task-settlement-reviews/" + ledgerID + "/resolutions", `{"decision":"funds_handled","net_quota":0}`, adminWrite, http.StatusForbidden},
		{"resolve without the ops:write scope", http.MethodPost, "/api/task-settlement-reviews/" + ledgerID + "/resolutions", `{"decision":"funds_handled","net_quota":0}`, rootRead, http.StatusForbidden},
		{"resolve with ops:write passes auth", http.MethodPost, "/api/task-settlement-reviews/" + ledgerID + "/resolutions", `{"decision":"funds_handled","net_quota":0}`, rootWrite, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			if tc.bearer != "" {
				request.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			if tc.method == http.MethodPost {
				request.Header.Set("Content-Type", "application/json")
			}
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)
			assert.Equal(t, tc.want, recorder.Code, recorder.Body.String())
		})
	}
}
