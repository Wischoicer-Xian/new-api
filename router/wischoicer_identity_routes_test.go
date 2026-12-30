package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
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
		Protocol      string `json:"protocol"`
		CloudID       string `json:"cloudId"`
		UserID        string `json:"userId"`
		TokenID       string `json:"tokenId"`
		Phase         string `json:"phase"`
		OperationID   string `json:"operationId"`
		IdentityGroup string `json:"identityGroup"`
		IsChanged     bool   `json:"isChanged"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &putResult))
	assert.Equal(t, "T10_ATOMIC_V4", putResult.Protocol)
	assert.Equal(t, "aaa1234567890bbb", putResult.CloudID)
	assert.Equal(t, strconv.Itoa(identity.UserId), putResult.UserID, "响应 ID 与请求同域（字符串）")
	assert.Equal(t, strconv.Itoa(identity.Id), putResult.TokenID)
	assert.Equal(t, "PERSONAL", putResult.Phase)
	assert.Equal(t, "default", putResult.IdentityGroup, "identityGroup 回身份表实际落库分组")
	assert.True(t, putResult.IsChanged)

	// GET：同路径只读对账，回显阶段与实际两表分组。
	getReq := httptest.NewRequest(http.MethodGet,
		migrationPath+"?userId="+strconv.Itoa(identity.UserId)+"&tokenId="+strconv.Itoa(identity.Id), nil)
	getReq.Header.Set("X-Wischoicer-Identity-Token", secret)
	getRec := httptest.NewRecorder()
	engine.ServeHTTP(getRec, getReq)
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	var getResult struct {
		Protocol      string `json:"protocol"`
		Phase         string `json:"phase"`
		OperationID   string `json:"operationId"`
		TargetGroup   string `json:"targetGroup"`
		IdentityGroup string `json:"identityGroup"`
	}
	require.NoError(t, common.Unmarshal(getRec.Body.Bytes(), &getResult))
	assert.Equal(t, "T10_ATOMIC_V4", getResult.Protocol)
	assert.Equal(t, "PERSONAL", getResult.Phase)
	assert.Equal(t, "01800000-0000-7000-8000-000000000001", getResult.OperationID)
	assert.Equal(t, "default", getResult.TargetGroup)
	assert.Equal(t, "default", getResult.IdentityGroup, "GET 回身份表实际分组")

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
			TokenID   string `json:"tokenId"`
			UserGroup string `json:"userGroup"`
		} `json:"details"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &pinnedBody))
	assert.Equal(t, "PINNED_TOKEN_GROUP", pinnedBody.Code)
	require.Len(t, pinnedBody.Details, 1)
	assert.Equal(t, strconv.Itoa(pinned.Id), pinnedBody.Details[0].TokenID, "details tokenId 与端点其余 ID 同域（字符串）")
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

	// GET 的 identityGroup 回身份表实际落库值：两表被外部改动后 targetGroup
	// 仍是操作目标（知言云策），identityGroup 回真实分组。
	require.NoError(t, model.DB.Model(&model.WischoicerIdentity{}).
		Where("cloud_id = ?", "bbb1234567890ccc").Update("user_group", "vip").Error)
	driftReq := httptest.NewRequest(http.MethodGet,
		path+"?userId="+strconv.Itoa(identity.UserId)+"&tokenId="+strconv.Itoa(identity.Id), nil)
	driftReq.Header.Set("X-Wischoicer-Identity-Token", secret)
	driftRec := httptest.NewRecorder()
	engine.ServeHTTP(driftRec, driftReq)
	require.Equal(t, http.StatusOK, driftRec.Code, driftRec.Body.String())
	var driftResult struct {
		TargetGroup   string `json:"targetGroup"`
		IdentityGroup string `json:"identityGroup"`
	}
	require.NoError(t, common.Unmarshal(driftRec.Body.Bytes(), &driftResult))
	assert.Equal(t, model.ManagedGroup, driftResult.TargetGroup, "targetGroup 是操作目标")
	assert.Equal(t, "vip", driftResult.IdentityGroup, "identityGroup 是身份表实际分组")
}

// TestManagedIdentityMigrationCachePendingRoute503 钉住提交后缓存发布未确认
// 的路由层形态（RFC v3 PR-B 保留条款，与模型层
// TestManagedIdentityMigrationPublishFailureStillRevokesSessions 对偶）：
// 库内已变、发布未确认 → 503 SERVICE_UNAVAILABLE 平铺 JSON（no-store）；
// 同操作重放补发布（保持失败 → 仍 503）；链路恢复后重放幂等收敛 200。
func TestManagedIdentityMigrationCachePendingRoute503(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(
		&model.User{}, &model.Token{}, &model.WischoicerIdentity{},
		&model.WischoicerIdentityTransition{}, &model.UserSession{},
	))
	gin.SetMode(gin.TestMode)

	const secret = "Mh7A4Ms3J4tg9NM48UGpJhcr1iFwd9GLCuluJMqycL6Eq8sY"
	t.Setenv("WISCHOICER_IDENTITY_TOKEN", secret)
	engine := gin.New()
	SetApiRouter(engine)

	identity, err := model.ProvisionWischoicer("ccc1234567890bbb", "migration-cache503", "migration-cache503-password", model.ManagedGroup, false)
	require.NoError(t, err)
	path := "/internal/wischoicer/managed-identities/ccc1234567890bbb/migration"

	// 事务内 auth_version 栅栏由 miniredis 真实执行，仅用户认证缓存发布被
	// 强制失败：库内已提交、缓存发布未确认。
	hook := forceMigrationCacheFailure(t, "user:")

	doPut := func() *httptest.ResponseRecorder {
		payload, err := json.Marshal(map[string]any{
			"operationId": "01800000-0000-7000-8000-0000000000d1",
			"userId":      strconv.Itoa(identity.UserId),
			"tokenId":     strconv.Itoa(identity.Id),
			"phase":       "PERSONAL",
			"userGroup":   "default",
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Wischoicer-Identity-Token", secret)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}

	for _, round := range []string{"first put", "replay republish"} {
		t.Run(round, func(t *testing.T) {
			rec := doPut()
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			var body map[string]any
			require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, "SERVICE_UNAVAILABLE", body["code"])
			assert.NotContains(t, body, "success", "平铺错误体不得带 success 信封")
		})
	}
	assert.EqualValues(t, 2, hook.attempts.Load(), "重放补发布：发布被再次尝试")

	// 503 时库内已提交（分组已变）；链路恢复后同操作重放补发布成功 → 200 幂等确认。
	var stored model.User
	require.NoError(t, model.DB.First(&stored, identity.UserId).Error)
	assert.Equal(t, "default", stored.Group, "503 时库内已变")
	hook.enabled.Store(false)
	rec := doPut()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var recovered struct {
		IsChanged     bool   `json:"isChanged"`
		IdentityGroup string `json:"identityGroup"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &recovered))
	assert.False(t, recovered.IsChanged)
	assert.Equal(t, "default", recovered.IdentityGroup)
}

// TestManagedIdentityMigrationEnterpriseReplayRetriesTokenCacheRoute 钉住二审
// P1 的路由层形态：企业操作重放不重做剥离，但令牌缓存失效按已确认的企业阶段
// 补做。令牌缓存失效持续失败时，首次转换与之后的每次重放都是 503
// SERVICE_UNAVAILABLE（不得报成功让调用方放行本地转池），恢复后才 200 且
// isChanged=false；期间不重复剥离、不升版。
func TestManagedIdentityMigrationEnterpriseReplayRetriesTokenCacheRoute(t *testing.T) {
	setupRelayRouterTestDB(t)
	// 企业剥离会清 user_access_tokens / OAuth 绑定 / 外部身份 / Passkey /
	// 2FA / 认证流，表缺一张都会让整笔回滚成 503。
	require.NoError(t, model.DB.AutoMigrate(
		&model.User{}, &model.Token{}, &model.WischoicerIdentity{},
		&model.WischoicerIdentityTransition{}, &model.UserSession{}, &model.UserAccessToken{},
		&model.UserOAuthBinding{}, &model.ExternalIdentityClaim{}, &model.PasskeyCredential{},
		&model.TwoFABackupCode{}, &model.TwoFA{}, &model.AuthFlow{},
	))
	gin.SetMode(gin.TestMode)

	const secret = "0FMcMSJoOI4ldxm6807WuFQ0HhXBXwrwPNEb7A30qEI6iY8G"
	t.Setenv("WISCHOICER_IDENTITY_TOKEN", secret)
	engine := gin.New()
	SetApiRouter(engine)

	identity, err := model.ProvisionWischoicer("ccc1234567890ddd", "mig-tokencache", "mig-tokencache-password", model.ManagedGroup, false)
	require.NoError(t, err)
	path := "/internal/wischoicer/managed-identities/ccc1234567890ddd/migration"

	// 仅令牌缓存失效失败；事务内栅栏与用户认证缓存发布由 miniredis 真实执行。
	hook := forceMigrationCacheFailure(t, "token:")
	doPut := func() *httptest.ResponseRecorder {
		payload, err := json.Marshal(map[string]any{
			"operationId": "01800000-0000-7000-8000-0000000000e1",
			"userId":      strconv.Itoa(identity.UserId),
			"tokenId":     strconv.Itoa(identity.Id),
			"phase":       "ENTERPRISE",
			"userGroup":   model.ManagedGroup,
		})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPut, path, strings.NewReader(string(payload)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Wischoicer-Identity-Token", secret)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}
	expectPending := func(round string) {
		before := hook.attempts.Load()
		rec := doPut()
		require.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s: %s", round, rec.Body.String())
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		var body map[string]any
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "SERVICE_UNAVAILABLE", body["code"], round)
		assert.Greater(t, hook.attempts.Load(), before, "%s: 令牌缓存失效被再次尝试", round)
	}

	expectPending("首次企业转换")
	var committed model.User
	require.NoError(t, model.DB.First(&committed, identity.UserId).Error)
	require.Equal(t, "ent_ccc1234567890ddd", committed.Username, "首次转换的剥离已提交")
	for round := 1; round <= 2; round++ {
		expectPending(fmt.Sprintf("第 %d 次重放", round))
		var after model.User
		require.NoError(t, model.DB.First(&after, identity.UserId).Error)
		assert.Equal(t, committed.AuthVersion, after.AuthVersion, "重放不重复升版")
		assert.Equal(t, committed.Username, after.Username, "重放不重复剥离")
	}

	// 链路恢复：同操作重放补做令牌缓存失效后才 200，isChanged=false。
	hook.enabled.Store(false)
	rec := doPut()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var recovered struct {
		Phase         string `json:"phase"`
		IsChanged     bool   `json:"isChanged"`
		IdentityGroup string `json:"identityGroup"`
	}
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &recovered))
	assert.Equal(t, "ENTERPRISE", recovered.Phase)
	assert.False(t, recovered.IsChanged)
	assert.Equal(t, model.ManagedGroup, recovered.IdentityGroup)
	var after model.User
	require.NoError(t, model.DB.First(&after, identity.UserId).Error)
	assert.Equal(t, committed.AuthVersion, after.AuthVersion, "恢复后的重放不升版")
}

// migrationCacheFailureHook 让「任一字符串参数以 keyPrefix 开头」的 Redis 命令
// 直接失败并短路，其余命令照常执行："user:" 只命中 writeUserCache 的用户认证
// 缓存发布（Eval 首键 user:<id>），"token:" 只命中令牌缓存失效；事务内的
// auth_version 栅栏键以 auth: 开头，不受影响。与 model 包同口径（跨测试包
// 无法共享）。
type migrationCacheFailureHook struct {
	keyPrefix string
	enabled   atomic.Bool
	attempts  atomic.Int32
}

func (hook *migrationCacheFailureHook) BeforeProcess(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
	if !hook.enabled.Load() {
		return ctx, nil
	}
	for _, arg := range cmd.Args() {
		if value, ok := arg.(string); ok && strings.HasPrefix(value, hook.keyPrefix) {
			hook.attempts.Add(1)
			return ctx, fmt.Errorf("test: forced redis failure for %q keys", hook.keyPrefix)
		}
	}
	return ctx, nil
}

func (*migrationCacheFailureHook) AfterProcess(context.Context, redis.Cmder) error {
	return nil
}

func (*migrationCacheFailureHook) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (*migrationCacheFailureHook) AfterProcessPipeline(context.Context, []redis.Cmder) error {
	return nil
}

// forceMigrationCacheFailure 用 miniredis 承接 Redis 命令（事务内栅栏等
// 真实执行），再挂 migrationCacheFailureHook 让命中 keyPrefix 的命令失败，
// 强制「库内已提交、某条缓存链路未确认」形态；enabled 置 false 即模拟链路恢复。
func forceMigrationCacheFailure(t *testing.T, keyPrefix string) *migrationCacheFailureHook {
	t.Helper()
	server := miniredis.RunT(t)
	previousEnabled, previousRDB := common.RedisEnabled, common.RDB
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	hook := &migrationCacheFailureHook{keyPrefix: keyPrefix}
	hook.enabled.Store(true)
	client.AddHook(hook)
	t.Cleanup(func() {
		_ = client.Close()
		common.RedisEnabled, common.RDB = previousEnabled, previousRDB
	})
	common.RedisEnabled, common.RDB = true, client
	return hook
}
