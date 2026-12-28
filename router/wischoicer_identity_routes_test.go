package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManagedIdentityInternalRoutes 钉住 I6：真实 SetApiRouter 上无 secret /
// 错 secret 访问两条内部身份路由一律 fail-closed；带 secret 时校验
// password_prehashed 与 user_group 的请求绑定和响应回显落库值（I1/I3）。
func TestManagedIdentityInternalRoutes(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.WischoicerIdentity{}))
	gin.SetMode(gin.TestMode)

	const secret = "wischoicer-identity-route-test-secret-32"
	t.Setenv("WISCHOICER_IDENTITY_TOKEN", secret)
	engine := gin.New()
	SetApiRouter(engine)

	paths := []string{
		"/api/internal/wischoicer/identity",
		"/api/internal/wischoicer/identity/password",
	}
	for _, path := range paths {
		for _, tc := range []struct {
			name, provided string
			want           int
		}{
			{"missing secret", "", http.StatusUnauthorized},
			{"wrong secret", "wrong-secret", http.StatusUnauthorized},
		} {
			t.Run(path+" "+tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
				if tc.provided != "" {
					req.Header.Set("X-Wischoicer-Identity-Token", tc.provided)
				}
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				assert.Equal(t, tc.want, rec.Code, rec.Body.String())
				assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			})
		}
	}

	const cloudID = "u:1234abcd1234abcd"
	const username = "route-owner"
	const password = "route-password"
	body, err := json.Marshal(map[string]any{
		"cloud_id":           cloudID,
		"username":           username,
		"password":           password,
		"user_group":         "default",
		"password_prehashed": false,
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, paths[0], strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Wischoicer-Identity-Token", secret)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var created struct {
		CloudID   string `json:"cloud_id"`
		UserID    int    `json:"user_id"`
		TokenID   int    `json:"token_id"`
		Key       string `json:"key"`
		UserGroup string `json:"user_group"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &created))
	assert.Equal(t, cloudID, created.CloudID)
	assert.Equal(t, "default", created.UserGroup, "response echoes the persisted user_group")
	assert.Positive(t, created.UserID)
	assert.Positive(t, created.TokenID)
	assert.NotEmpty(t, created.Key)

	// 换分组幂等重试经真实路由返回 409，不能静默沿用旧分组并回显请求值。
	conflictBody, err := json.Marshal(map[string]any{
		"cloud_id":           cloudID,
		"username":           username,
		"password":           password,
		"user_group":         "vip",
		"password_prehashed": false,
	})
	require.NoError(t, err)
	conflictReq := httptest.NewRequest(http.MethodPost, paths[0], strings.NewReader(string(conflictBody)))
	conflictReq.Header.Set("Content-Type", "application/json")
	conflictReq.Header.Set("X-Wischoicer-Identity-Token", secret)
	conflictRec := httptest.NewRecorder()
	engine.ServeHTTP(conflictRec, conflictReq)
	assert.Equal(t, http.StatusConflict, conflictRec.Code, conflictRec.Body.String())

	// password 路由：预哈希标记打开时接受 BCrypt 哈希，关闭时按明文哈希。
	pwBody, err := json.Marshal(map[string]any{
		"cloud_id":           cloudID,
		"user_id":            created.UserID,
		"token_id":           created.TokenID,
		"password":           password,
		"password_prehashed": false,
	})
	require.NoError(t, err)
	pwReq := httptest.NewRequest(http.MethodPost, paths[1], strings.NewReader(string(pwBody)))
	pwReq.Header.Set("Content-Type", "application/json")
	pwReq.Header.Set("X-Wischoicer-Identity-Token", secret)
	pwRec := httptest.NewRecorder()
	engine.ServeHTTP(pwRec, pwReq)
	assert.Equal(t, http.StatusNoContent, pwRec.Code, pwRec.Body.String())
}
