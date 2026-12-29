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

// TestWischoicerIdentityLookupRoute 钉住 WIS-1085 U1 只读身份对账（§10.1）：
// 401 fail-closed 与 no-store；400 只认合法 cloud_id；404 仅表示无身份行；
// 200 平铺回显三元组与撤销状态（撤销后 key 为空串）；行存在未撤销但
// Resolve 不通过归 409，绝不冒充 404。
func TestWischoicerIdentityLookupRoute(t *testing.T) {
	setupRelayRouterTestDB(t)
	// 撤销链路要清 user_access_tokens，补齐该表（其余与既有身份路由测试一致）。
	require.NoError(t, model.DB.AutoMigrate(&model.WischoicerIdentity{}, &model.UserAccessToken{}))
	gin.SetMode(gin.TestMode)

	const secret = "wischoicer-identity-route-test-secret-32"
	t.Setenv("WISCHOICER_IDENTITY_TOKEN", secret)
	engine := gin.New()
	SetApiRouter(engine)

	lookupPath := "/api/internal/wischoicer/identity/lookup"
	postLookup := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, lookupPath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Wischoicer-Identity-Token", secret)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	// 鉴权 fail-closed：无 secret / 错 secret 一律 401，且带 no-store。
	for _, tc := range []struct {
		name, provided string
	}{
		{"missing secret", ""},
		{"wrong secret", "wrong-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, lookupPath, strings.NewReader(`{"cloud_id":"u:1234abcd1234abcd"}`))
			if tc.provided != "" {
				req.Header.Set("X-Wischoicer-Identity-Token", tc.provided)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		})
	}

	// 400：体不合法或 cloud_id 不是合法外部键。
	assert.Equal(t, http.StatusBadRequest, postLookup(`not json`).Code)
	assert.Equal(t, http.StatusBadRequest, postLookup(`{"cloud_id":"../evil"}`).Code)
	assert.Equal(t, http.StatusBadRequest, postLookup(`{}`).Code)

	// 404：该键没有身份行；读库正常时绝不把「不存在」变成 5xx。
	assert.Equal(t, http.StatusNotFound, postLookup(`{"cloud_id":"1234abcd1234abcd"}`).Code)

	// 200：经真实开户建立身份行后平铺回显，revoked=false 且 key 可用。
	const cloudID = "u:1234abcd1234abcd"
	identity, err := model.ProvisionWischoicer(cloudID, "lookup-owner", "lookup-password", "default", false)
	require.NoError(t, err)
	rec := postLookup(`{"cloud_id":"` + cloudID + `"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var found struct {
		CloudID   string `json:"cloud_id"`
		UserID    int    `json:"user_id"`
		TokenID   int    `json:"token_id"`
		Key       string `json:"key"`
		UserGroup string `json:"user_group"`
		Group     string `json:"group"`
		Revoked   bool   `json:"revoked"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &found))
	assert.Equal(t, cloudID, found.CloudID)
	assert.Equal(t, identity.UserId, found.UserID)
	assert.Equal(t, identity.Id, found.TokenID)
	assert.NotEmpty(t, found.Key)
	assert.Equal(t, "default", found.UserGroup)
	assert.Empty(t, found.Group)
	assert.False(t, found.Revoked)

	// 409：身份行存在且未撤销，但 Resolve 不通过（用户被停用）——不冒充 404。
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", found.UserID).
		Update("status", common.UserStatusDisabled).Error)
	assert.Equal(t, http.StatusConflict, postLookup(`{"cloud_id":"`+cloudID+`"}`).Code)

	// 撤销后仍 200，revoked=true 且 key 为空串（撤销身份不外发 Key）。
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", found.UserID).
		Update("status", common.UserStatusEnabled).Error)
	revokeBody, err := json.Marshal(map[string]any{
		"cloud_id": cloudID,
		"user_id":  found.UserID,
		"token_id": found.TokenID,
	})
	require.NoError(t, err)
	revokeReq := httptest.NewRequest(http.MethodPost, "/api/internal/wischoicer/identity/revoke", strings.NewReader(string(revokeBody)))
	revokeReq.Header.Set("Content-Type", "application/json")
	revokeReq.Header.Set("X-Wischoicer-Identity-Token", secret)
	revokeRec := httptest.NewRecorder()
	engine.ServeHTTP(revokeRec, revokeReq)
	require.Equal(t, http.StatusNoContent, revokeRec.Code, revokeRec.Body.String())

	revokedRec := postLookup(`{"cloud_id":"` + cloudID + `"}`)
	require.Equal(t, http.StatusOK, revokedRec.Code, revokedRec.Body.String())
	var revoked struct {
		Key     string `json:"key"`
		Revoked bool   `json:"revoked"`
	}
	require.NoError(t, common.Unmarshal(revokedRec.Body.Bytes(), &revoked))
	assert.True(t, revoked.Revoked)
	assert.Empty(t, revoked.Key)
}
