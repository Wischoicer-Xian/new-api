package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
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

// TestManagedIdentityMigrationRoutes 钉住 WIS-1086（RFC v4）T10 迁移端点的
// 路由层契约：401 带 JSON 平铺错误体与 no-store（JSON 版鉴权中间件）；请求 /
// 响应 ID 走字符串域 camelCase；200 回显协议标识 T10_ATOMIC_V4；错误体只有
// code/message（+details），无 success 信封；dashboard 凭据一律被拒。
func TestManagedIdentityMigrationRoutes(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(
		&model.User{}, &model.Token{}, &model.WischoicerIdentity{},
		&model.WischoicerIdentityTransition{}, &model.UserSession{},
	))
	gin.SetMode(gin.TestMode)

	const secret = "migration-route-secret-0123456789abcdef-0123456789"
	t.Setenv("WISCHOICER_IDENTITY_TOKEN", secret)
	engine := gin.New()
	SetApiRouter(engine)

	const migrationPath = "/internal/wischoicer/managed-identities/aaa1234567890bbb/migration"

	// 鉴权 fail-closed：无 secret / 错 secret / dashboard 凭据一律 401 JSON，
	// 且带 no-store；错误体平铺 code/message。
	for _, tc := range []struct {
		name, header, value string
	}{
		{"missing secret", "", ""},
		{"wrong secret", "X-Wischoicer-Identity-Token", "wrong-secret"},
		{"dashboard credential", "Authorization", "Bearer dashboard-fixture"},
	} {
		t.Run("401 "+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, migrationPath, strings.NewReader(`{}`))
			if tc.header != "" {
				req.Header.Set(tc.header, tc.value)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			var body struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, "UNAUTHORIZED", body.Code)
		})
	}

	// 经真实开户建立身份行（T10 原始裸键、托管在企业分组）。
	identity, err := model.ProvisionWischoicer("aaa1234567890bbb", "migration-route", "migration-route-password", model.ManagedGroup, false)
	require.NoError(t, err)

	// 400：JSON 体不合法 / ID 非正整数字符串 / phase 与批准目标组不符。
	for _, tc := range []struct {
		name, body string
	}{
		{"bad json", `not json`},
		{"non-numeric ids", `{"operationId":"op-1","userId":"abc","tokenId":"1","phase":"PERSONAL","userGroup":"default"}`},
		{"group phase mismatch", `{"operationId":"op-1","userId":"` + strconv.Itoa(identity.UserId) + `","tokenId":"` + strconv.Itoa(identity.Id) + `","phase":"PERSONAL","userGroup":"vip"}`},
	} {
		t.Run("400 "+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPut, migrationPath, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Wischoicer-Identity-Token", secret)
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var body map[string]any
			require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, "INVALID_IDENTITY", body["code"])
			assert.NotContains(t, body, "success", "平铺错误体不得带 success 信封")
		})
	}

	// 200：PUT 幂等推进个人阶段，响应回显协议标识与字符串域三元组。
	putBody, err := json.Marshal(map[string]any{
		"operationId": "01800000-0000-7000-8000-000000000001",
		"userId":      strconv.Itoa(identity.UserId),
		"tokenId":     strconv.Itoa(identity.Id),
		"phase":       "PERSONAL",
		"userGroup":   "default",
	})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut, migrationPath, strings.NewReader(string(putBody)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Wischoicer-Identity-Token", secret)
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var putResult struct {
		Protocol    string `json:"protocol"`
		CloudID     string `json:"cloudId"`
		UserID      string `json:"userId"`
		TokenID     string `json:"tokenId"`
		Phase       string `json:"phase"`
		OperationID string `json:"operationId"`
		IsChanged   bool   `json:"isChanged"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &putResult))
	assert.Equal(t, "T10_ATOMIC_V4", putResult.Protocol)
	assert.Equal(t, "aaa1234567890bbb", putResult.CloudID)
	assert.Equal(t, strconv.Itoa(identity.UserId), putResult.UserID, "响应 ID 与请求同域（字符串）")
	assert.Equal(t, strconv.Itoa(identity.Id), putResult.TokenID)
	assert.Equal(t, "PERSONAL", putResult.Phase)
	assert.True(t, putResult.IsChanged)

	// GET：同路径只读对账，回显阶段与实际两表分组。
	getReq := httptest.NewRequest(http.MethodGet,
		migrationPath+"?userId="+strconv.Itoa(identity.UserId)+"&tokenId="+strconv.Itoa(identity.Id), nil)
	getReq.Header.Set("X-Wischoicer-Identity-Token", secret)
	getRec := httptest.NewRecorder()
	engine.ServeHTTP(getRec, getReq)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var getResult struct {
		Protocol    string `json:"protocol"`
		Phase       string `json:"phase"`
		OperationID string `json:"operationId"`
	}
	require.NoError(t, common.Unmarshal(getRec.Body.Bytes(), &getResult))
	assert.Equal(t, "T10_ATOMIC_V4", getResult.Protocol)
	assert.Equal(t, "PERSONAL", getResult.Phase)
	assert.Equal(t, "01800000-0000-7000-8000-000000000001", getResult.OperationID)

	// 404：三元组不符（未知 tokenId），错误体平铺。
	notFoundReq := httptest.NewRequest(http.MethodGet,
		migrationPath+"?userId="+strconv.Itoa(identity.UserId)+"&tokenId=999999", nil)
	notFoundReq.Header.Set("X-Wischoicer-Identity-Token", secret)
	notFoundRec := httptest.NewRecorder()
	engine.ServeHTTP(notFoundRec, notFoundReq)
	assert.Equal(t, http.StatusNotFound, notFoundRec.Code, notFoundRec.Body.String())
	var notFoundBody struct {
		Code string `json:"code"`
	}
	require.NoError(t, common.Unmarshal(notFoundRec.Body.Bytes(), &notFoundBody))
	assert.Equal(t, "IDENTITY_NOT_FOUND", notFoundBody.Code)
}

// TestManagedIdentityMigrationRouteContract 钉住 WIS-1086 PR-B 的完整
// 状态码/错误码契约（快照的机器可解析子集之外的码形由这里逐个断言）：
// 409 PINNED_TOKEN_GROUP（details[] 只含 tokenId/userGroup）、409
// IDENTITY_CONFLICT（不同操作覆盖）、409 STALE_PERSONAL_TRANSITION
// （企业终态后的个人请求，含曾成功旧操作重放）、200 重放 isChanged=false。
func TestManagedIdentityMigrationRouteContract(t *testing.T) {
	setupRelayRouterTestDB(t)
	// 企业推进的 detach 会清 user_access_tokens / OAuth 绑定 / 外部身份 /
	// Passkey / 2FA / 认证流，表缺一张都会让整笔回滚成 503。
	require.NoError(t, model.DB.AutoMigrate(
		&model.User{}, &model.Token{}, &model.WischoicerIdentity{},
		&model.WischoicerIdentityTransition{}, &model.UserSession{}, &model.UserAccessToken{},
		&model.UserOAuthBinding{}, &model.ExternalIdentityClaim{}, &model.PasskeyCredential{},
		&model.TwoFABackupCode{}, &model.TwoFA{}, &model.AuthFlow{},
	))
	gin.SetMode(gin.TestMode)

	const secret = "migration-contract-secret-0123456789abcdef-0123"
	t.Setenv("WISCHOICER_IDENTITY_TOKEN", secret)
	engine := gin.New()
	SetApiRouter(engine)

	identity, err := model.ProvisionWischoicer("bbb1234567890ccc", "migration-contract", "migration-contract-password", model.ManagedGroup, false)
	require.NoError(t, err)
	path := "/internal/wischoicer/managed-identities/bbb1234567890ccc/migration"
	doPut := func(body map[string]any) *httptest.ResponseRecorder {
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Wischoicer-Identity-Token", secret)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}
	bodyOf := func(op, phase, group string) map[string]any {
		return map[string]any{
			"operationId": op,
			"userId":      strconv.Itoa(identity.UserId),
			"tokenId":     strconv.Itoa(identity.Id),
			"phase":       phase,
			"userGroup":   group,
		}
	}

	// 409 PINNED_TOKEN_GROUP：可用自建 Key 钉在当前分组，details[] 只含
	// tokenId / userGroup，绝不含 Key。
	pinned := model.Token{UserId: identity.UserId, Key: "sk-contract-pin-" + strconv.Itoa(identity.UserId),
		Status: common.TokenStatusEnabled, Name: "contract-pin", UnlimitedQuota: true,
		ExpiredTime: -1, Group: model.ManagedGroup, CreatedTime: common.GetTimestamp(), AccessedTime: common.GetTimestamp()}
	require.NoError(t, model.DB.Create(&pinned).Error)
	rec := doPut(bodyOf("01800000-0000-7000-8000-0000000000c1", "PERSONAL", "default"))
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	var pinnedBody struct {
		Code    string `json:"code"`
		Details []struct {
			TokenID   int    `json:"tokenId"`
			UserGroup string `json:"userGroup"`
		} `json:"details"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &pinnedBody))
	assert.Equal(t, "PINNED_TOKEN_GROUP", pinnedBody.Code)
	require.Len(t, pinnedBody.Details, 1)
	assert.Equal(t, pinned.Id, pinnedBody.Details[0].TokenID)
	assert.Equal(t, model.ManagedGroup, pinnedBody.Details[0].UserGroup)

	// 解除钉住后同操作成功；重放 isChanged=false。
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", pinned.Id).
		Update("status", common.TokenStatusDisabled).Error)
	rec = doPut(bodyOf("01800000-0000-7000-8000-0000000000c1", "PERSONAL", "default"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = doPut(bodyOf("01800000-0000-7000-8000-0000000000c1", "PERSONAL", "default"))
	require.Equal(t, http.StatusOK, rec.Code)
	var replayResult struct {
		IsChanged bool `json:"isChanged"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &replayResult))
	assert.False(t, replayResult.IsChanged)

	// 409 IDENTITY_CONFLICT：PERSONAL 阶段上的不同操作不得覆盖。
	rec = doPut(bodyOf("01800000-0000-7000-8000-0000000000c2", "PERSONAL", "default"))
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	var conflictBody struct {
		Code string `json:"code"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &conflictBody))
	assert.Equal(t, "IDENTITY_CONFLICT", conflictBody.Code)

	// 200 原子推进企业阶段；其后个人请求（含曾成功旧操作重放）一律
	// 409 STALE_PERSONAL_TRANSITION。
	rec = doPut(bodyOf("01800000-0000-7000-8000-0000000000c3", "ENTERPRISE", model.ManagedGroup))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	for _, op := range []string{"01800000-0000-7000-8000-0000000000c4", "01800000-0000-7000-8000-0000000000c1"} {
		rec = doPut(bodyOf(op, "PERSONAL", "default"))
		require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
		var staleBody struct {
			Code string `json:"code"`
		}
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &staleBody))
		assert.Equal(t, "STALE_PERSONAL_TRANSITION", staleBody.Code)
	}
}
