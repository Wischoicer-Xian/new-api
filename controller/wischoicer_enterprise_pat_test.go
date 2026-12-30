package controller

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	sqlmysql "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// #31 受信内部接口：企业专用 Scoped PAT 的签发、轮换与撤销。
// 响应是平铺字段，失败只有状态码，与 identity 组其余接口一致。

const (
	enterprisePATIdentityToken = "wischoicer-enterprise-pat-internal-token-20261216"
	enterprisePATPath          = "/api/internal/wischoicer/identity/scoped-pat/"
)

// 合同第 3 节固定的范围，顺序固定；响应是 JSON 字符串数组。
var enterprisePATFixedScopes = []string{"api_key:read", "api_key:write", "api_key:reveal"}

// enterprisePATResponse 的指针字段用来区分「键不存在」与「值为零」：
// created=false 时合同要求不返回 access_token，rotate 不返回 created。
type enterprisePATResponse struct {
	CloudID       string   `json:"cloud_id"`
	UserID        int      `json:"user_id"`
	Purpose       string   `json:"purpose"`
	AccessTokenID int      `json:"access_token_id"`
	Scopes        []string `json:"scopes"`
	AccessToken   *string  `json:"access_token"`
	Created       *bool    `json:"created"`
	RevokedCount  *int     `json:"revoked_count"`
}

type enterprisePATEnv struct {
	db       *gorm.DB
	router   *gin.Engine
	identity model.WischoicerIdentity
	logs     *lockedBuffer
}

// lockedBuffer 收集服务端日志。SysLog / SysError 持读锁写入，并发用例下
// 多个 goroutine 会同时写，bytes.Buffer 不保证并发安全。
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// productionSQLiteDSN 让临时文件库带上与服务端 SQLITE_PATH 相同的并发参数
// （busy_timeout、WAL、BEGIN IMMEDIATE），并发用例才按生产方式串行。
func productionSQLiteDSN(path string) string {
	_, query, _ := strings.Cut(common.SQLitePath, "?")
	return path + "?" + query
}

// newEnterprisePATEnv 按生产路由接法挂内部接口、令牌原语与控制台令牌入口。
func newEnterprisePATEnv(t *testing.T, db *gorm.DB) *enterprisePATEnv {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedis, previousMaster := common.RedisEnabled, common.IsMasterNode
	previousWriter, previousErrorWriter := gin.DefaultWriter, gin.DefaultErrorWriter
	logs := &lockedBuffer{}
	model.DB, model.LOG_DB = db, db
	common.RedisEnabled, common.IsMasterNode = false, true
	gin.DefaultWriter, gin.DefaultErrorWriter = logs, logs
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled, common.IsMasterNode = previousRedis, previousMaster
		gin.DefaultWriter, gin.DefaultErrorWriter = previousWriter, previousErrorWriter
	})
	require.NoError(t, db.AutoMigrate(
		&model.User{}, &model.UserSession{}, &model.Log{}, &model.AuditLog{}, &model.CasbinRule{}, &model.AuthzRole{},
		&model.UserAccessToken{}, &model.Option{}, &model.AuthFlow{}, &model.TwoFA{}, &model.TwoFABackupCode{},
		&model.PasskeyCredential{}, &model.UserOAuthBinding{}, &model.Token{}, &model.TokenQuotaAdjustment{},
		&model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{},
	))
	require.NoError(t, model.EnsureLegacyAccessTokenRetireAt(time.Now().Unix()))
	require.NoError(t, authz.Init(db))

	cloudID := fmt.Sprintf("%016x", time.Now().UnixNano())
	systemToken, err := model.ProvisionWischoicer(cloudID, "enterprise-pat-owner", "enterprise-pat-password", model.ManagedGroup, false)
	require.NoError(t, err)
	t.Setenv("WISCHOICER_IDENTITY_TOKEN", enterprisePATIdentityToken)

	env := &enterprisePATEnv{db: db, logs: logs, identity: model.WischoicerIdentity{
		CloudID: cloudID, UserID: systemToken.UserId, TokenID: systemToken.Id,
	}}

	router := gin.New()
	router.Use(middleware.RequestId(), middleware.AccessTokenAudit())
	internal := router.Group("/api", middleware.NoStore(), middleware.WischoicerIdentityAuth())
	internal.POST("/internal/wischoicer/identity/scoped-pat/ensure", EnsureEnterprisePAT)
	internal.POST("/internal/wischoicer/identity/scoped-pat/rotate", RotateEnterprisePAT)
	internal.POST("/internal/wischoicer/identity/scoped-pat/revoke", RevokeEnterprisePAT)
	machine := router.Group("/api/token", middleware.UserAuth(), middleware.TokenOperationAudit())
	machine.POST("/ensure", EnsureToken)
	machine.POST("/:id/quota", AdjustTokenQuota)
	self := router.Group("/api/user", middleware.UserAuth())
	self.GET("/access_tokens", ListAccessTokens)
	self.POST("/access_tokens", CreateAccessToken)
	self.PATCH("/access_tokens/:id", UpdateAccessToken)
	self.DELETE("/access_tokens/:id", DeleteAccessToken)
	env.router = router
	return env
}

// openEnterprisePATFixtureDB 按 kind 打开一次性数据库：sqlite 是带生产并发参数的
// 临时文件库；mysql / postgres 取 TEST_MYSQL_DSN / TEST_POSTGRES_DSN 指向实例里的
// 隔离库，用于行锁并发验证，未配置时跳过。
func openEnterprisePATFixtureDB(t *testing.T, kind string) *gorm.DB {
	t.Helper()
	if kind == "mysql" || kind == "postgres" {
		env := "TEST_MYSQL_DSN"
		if kind == "postgres" {
			env = "TEST_POSTGRES_DSN"
		}
		dsn := os.Getenv(env)
		if dsn == "" {
			t.Skip(env + " is not configured")
		}
		db, _ := newAuditTestDatabase(t, kind, dsn)
		typeOf := common.DatabaseTypeMySQL
		if kind == "postgres" {
			typeOf = common.DatabaseTypePostgreSQL
		}
		previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
		common.SetDatabaseTypes(typeOf, typeOf)
		t.Cleanup(func() { common.SetDatabaseTypes(previousMain, previousLog) })
		return db
	}
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	db, err := gorm.Open(sqlite.Open(productionSQLiteDSN(filepath.Join(t.TempDir(), "enterprise-pat.db"))), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() { common.SetDatabaseTypes(previousMain, previousLog) })
	return db
}

func setupEnterprisePAT(t *testing.T, kind string) *enterprisePATEnv {
	t.Helper()
	return newEnterprisePATEnv(t, openEnterprisePATFixtureDB(t, kind))
}

func (env *enterprisePATEnv) body(extra ...string) string {
	body := fmt.Sprintf(`{"cloud_id":%q,"user_id":%d,"token_id":%d,"purpose":"enterprise_admin"}`,
		env.identity.CloudID, env.identity.UserID, env.identity.TokenID)
	for _, field := range extra {
		body = strings.TrimSuffix(body, "}") + "," + field + "}"
	}
	return body
}

func (env *enterprisePATEnv) scopedPat(action, token, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, enterprisePATPath+action, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("X-Wischoicer-Identity-Token", token)
	}
	response := httptest.NewRecorder()
	env.router.ServeHTTP(response, request)
	return response
}

// decodeEnterprisePAT 只核对成功响应的共同形状：200、no-store、无 success/data 信封。
func decodeEnterprisePAT(t *testing.T, response *httptest.ResponseRecorder) enterprisePATResponse {
	t.Helper()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	var envelope map[string]any
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &envelope))
	assert.NotContains(t, envelope, "success")
	assert.NotContains(t, envelope, "data")
	var body enterprisePATResponse
	require.NoError(t, common.Unmarshal(response.Body.Bytes(), &body))
	return body
}

func (env *enterprisePATEnv) dedicatedTokens(t *testing.T) []model.UserAccessToken {
	t.Helper()
	var tokens []model.UserAccessToken
	require.NoError(t, env.db.Where("user_id = ? AND purpose = ?", env.identity.UserID, model.EnterprisePATPurposeAdmin).Order("id").Find(&tokens).Error)
	return tokens
}

// dashboard 发起一次面板请求，返回状态码与响应体。proof 走独立请求头。
func (env *enterprisePATEnv) dashboard(method, path, credential, proof, body string) (int, string) {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", credential)
	request.Header.Set("Content-Type", "application/json")
	if proof != "" {
		request.Header.Set("X-Security-Proof", proof)
	}
	response := httptest.NewRecorder()
	env.router.ServeHTTP(response, request)
	return response.Code, response.Body.String()
}

// probe 用令牌原语 POST /api/token/ensure 探活，返回面板鉴权后的状态码。
// 该路由声明 api_key:write，处理函数还要求 api_key:reveal，正好是专用 PAT 的 grant。
// 生死必须断言精确状态码：活着 200，被撤销 401；403 说明 grant 不对，不能被当成失效放过。
func (env *enterprisePATEnv) probe(raw string) int {
	code, _ := env.dashboard(http.MethodPost, "/api/token/ensure", "Bearer "+raw, "", `{"name":"liveness-probe"}`)
	return code
}

// concurrentCalls 同时发起 count 次同一接口，返回解析后的响应。
func (env *enterprisePATEnv) concurrentCalls(t *testing.T, action string, count int) []enterprisePATResponse {
	t.Helper()
	body, token := env.body(), enterprisePATIdentityToken
	responses := make([]*httptest.ResponseRecorder, count)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			<-start
			responses[i] = env.scopedPat(action, token, body)
		})
	}
	close(start)
	wg.Wait()
	decoded := make([]enterprisePATResponse, count)
	for i, response := range responses {
		decoded[i] = decodeEnterprisePAT(t, response)
	}
	return decoded
}

// assertConcurrentEnsure 断言并发 ensure 只建一把、只返回一次明文，且大家拿到同一 ID。
func assertConcurrentEnsure(t *testing.T, env *enterprisePATEnv, results []enterprisePATResponse) {
	t.Helper()
	created, ids := 0, make([]int, 0, len(results))
	for _, result := range results {
		ids = append(ids, result.AccessTokenID)
		if result.Created != nil && *result.Created {
			created++
			require.NotNil(t, result.AccessToken, "the creator is handed the plaintext")
		} else {
			assert.NotNil(t, result.Created, "ensure always reports created")
			assert.Nil(t, result.AccessToken, "the plaintext appears once")
		}
	}
	assert.Equal(t, 1, created)
	assert.Len(t, slices.Compact(slices.Sorted(slices.Values(ids))), 1)
	assert.Len(t, env.dedicatedTokens(t), 1)
}

// assertConcurrentRotate 断言并发轮换后只有最后一把能用，且专用 PAT 仍只有一把。
func assertConcurrentRotate(t *testing.T, env *enterprisePATEnv, results []enterprisePATResponse) {
	t.Helper()
	live := 0
	for i, result := range results {
		require.NotNil(t, result.AccessToken, i)
		code := env.probe(*result.AccessToken)
		// 被换掉的令牌是已撤销（401），不是 scope 不足（403）。
		assert.Contains(t, []int{http.StatusOK, http.StatusUnauthorized}, code, i)
		if code == http.StatusOK {
			live++
		}
	}
	assert.Equal(t, 1, live)
	assert.Len(t, env.dedicatedTokens(t), 1)
}

func (env *enterprisePATEnv) auditContent(t *testing.T) string {
	t.Helper()
	var entries []model.AuditLog
	require.NoError(t, env.db.Find(&entries).Error)
	encoded, err := common.Marshal(entries)
	require.NoError(t, err)
	return string(encoded) + env.logs.String()
}

// 1. 首次签发：明文只出现一次，库里只有指纹，属性固定，再次 ensure 幂等。
// 标记列把专用 PAT 与用户自己的 PAT 区分开：已有多把个人 PAT 也不影响签发。
func TestEnterprisePATEnsureIssuesOnceAndIsIdempotent(t *testing.T) {
	env := setupEnterprisePAT(t, "sqlite")
	body := env.body()
	for range 2 {
		_, personal := createScopedAccessToken(t, env.identity.UserID, 0, "profile:read")
		assert.Nil(t, personal.Purpose, "a personal token carries no purpose")
	}
	issued := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, body))
	require.NotNil(t, issued.Created)
	assert.True(t, *issued.Created)
	assert.Equal(t, env.identity.CloudID, issued.CloudID)
	assert.Equal(t, env.identity.UserID, issued.UserID)
	assert.Equal(t, "enterprise_admin", issued.Purpose)
	assert.Equal(t, enterprisePATFixedScopes, issued.Scopes)
	assert.Nil(t, issued.RevokedCount)
	require.NotNil(t, issued.AccessToken, "the first response carries the plaintext")
	require.Regexp(t, `^nap_[A-Za-z0-9]{43}$`, *issued.AccessToken)

	all, err := model.ListUserAccessTokens(env.identity.UserID)
	require.NoError(t, err)
	assert.Len(t, all, 3, "the personal tokens are left alone")
	stored := env.dedicatedTokens(t)
	require.Len(t, stored, 1)
	assert.Equal(t, issued.AccessTokenID, stored[0].Id)
	assert.Equal(t, "知言云策企业专用令牌", stored[0].Name)
	assert.Equal(t, model.EnterprisePATPurposeAdmin, *stored[0].Purpose)
	assert.Equal(t, model.AccessTokenFingerprint(*issued.AccessToken), stored[0].TokenHash)
	assert.Equal(t, (*issued.AccessToken)[len(*issued.AccessToken)-4:], stored[0].TokenHint)
	assert.Equal(t, enterprisePATFixedScopes, stored[0].GetScopes())
	assert.Zero(t, stored[0].ExpiresAt)
	assert.Equal(t, http.StatusOK, env.probe(*issued.AccessToken))

	again := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, body))
	require.NotNil(t, again.Created)
	assert.False(t, *again.Created)
	assert.Equal(t, issued.AccessTokenID, again.AccessTokenID)
	assert.Nil(t, again.AccessToken, "created=false omits the plaintext")
	assert.Nil(t, again.RevokedCount)
	assert.Equal(t, enterprisePATFixedScopes, again.Scopes)
	assert.Len(t, env.dedicatedTokens(t), 1)

	// scopes 是「声明期望范围」，不是请求额外权限：缩窄、超范围、未知值都回 400。
	// 恰为合同三个 scope 的集合（顺序不限、可重复）才通过。
	declared := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken,
		env.body(`"scopes":["api_key:reveal","api_key:write","api_key:read","api_key:read"]`)))
	require.NotNil(t, declared.Created)
	assert.False(t, *declared.Created)
	assert.Equal(t, enterprisePATFixedScopes, declared.Scopes, "the response order is fixed")
	assert.Equal(t, issued.AccessTokenID, declared.AccessTokenID)
}

// 2. 非受信调用方、跨企业错配、超范围 scope、身份不可解析都拒绝且不签发。
func TestEnterprisePATRejectsUntrustedAndInvalidRequests(t *testing.T) {
	env := setupEnterprisePAT(t, "sqlite")
	body := env.body()

	for _, token := range []string{"", "not-the-configured-identity-token-000000"} {
		for _, action := range []string{"ensure", "rotate", "revoke"} {
			response := env.scopedPat(action, token, body)
			assert.Equal(t, http.StatusUnauthorized, response.Code, action)
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"), "401 must not be cached: "+action)
			assert.Empty(t, response.Body.String(), action)
		}
	}

	// 面板凭据换不来内部访问：个人 PAT、浏览器会话都不是受信调用方。
	personal, _ := createScopedAccessToken(t, env.identity.UserID, 0, "profile:read")
	_, browser := createAccessTokenTestSession(t, env.identity.UserID, "untrusted-session")
	for _, credential := range []string{"Bearer " + personal, browser} {
		for _, action := range []string{"ensure", "rotate", "revoke"} {
			code, responseBody := env.dashboard(http.MethodPost, enterprisePATPath+action, credential, "", body)
			assert.Equal(t, http.StatusUnauthorized, code, action)
			assert.Empty(t, responseBody, action)
		}
	}
	assert.Empty(t, env.dedicatedTokens(t))

	// 三元组不匹配：三个接口都一律 403，不区分「查不到」与「归属错」。
	mismatched := []string{
		strings.Replace(body, fmt.Sprintf(`"cloud_id":%q`, env.identity.CloudID), `"cloud_id":"0000000000000000"`, 1),
		strings.Replace(body, fmt.Sprintf(`"user_id":%d,`, env.identity.UserID), `"user_id":999999,`, 1),
		strings.Replace(body, fmt.Sprintf(`"token_id":%d,`, env.identity.TokenID), `"token_id":999999,`, 1),
	}
	for _, request := range mismatched {
		for _, action := range []string{"ensure", "rotate", "revoke"} {
			response := env.scopedPat(action, enterprisePATIdentityToken, request)
			assert.Equal(t, http.StatusForbidden, response.Code, action)
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"), "403 for "+action)
			assert.Empty(t, response.Body.String(), action)
		}
	}

	// 参数非法：JSON 坏、三元组格式不对、用途不支持、范围超出固定集合。
	invalid := map[string]string{
		"malformed json":      `{`,
		"cloud id not hex":    strings.Replace(body, env.identity.CloudID, "not-a-cloud-id", 1),
		"zero user id":        strings.Replace(body, fmt.Sprintf(`"user_id":%d,`, env.identity.UserID), `"user_id":0,`, 1),
		"zero token id":       strings.Replace(body, fmt.Sprintf(`"token_id":%d,`, env.identity.TokenID), `"token_id":0,`, 1),
		"empty purpose":       strings.Replace(body, `"enterprise_admin"`, `""`, 1),
		"unknown purpose":     strings.Replace(body, `"enterprise_admin"`, `"member_self_service"`, 1),
		"scope outside grant": env.body(`"scopes":["api_key:write","user:read"]`),
		"scope subset":        env.body(`"scopes":["api_key:read"]`),
		"scope empty":         env.body(`"scopes":[]`),
		"scope is a string":   env.body(`"scopes":"api_key:read api_key:write api_key:reveal"`),
	}
	for name, request := range invalid {
		for _, action := range []string{"ensure", "rotate", "revoke"} {
			response := env.scopedPat(action, enterprisePATIdentityToken, request)
			assert.Equal(t, http.StatusBadRequest, response.Code, name+" "+action)
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"), "400 for "+name+" "+action)
			assert.Empty(t, response.Body.String(), name)
		}
	}
	assert.Empty(t, env.dedicatedTokens(t))
}

// 身份已撤销、账号停用、系统令牌停用后不再签发（含重放旧三元组）。
func TestEnterprisePATRefusesIdentitiesThatNoLongerResolve(t *testing.T) {
	for name, breakIdentity := range map[string]func(t *testing.T, env *enterprisePATEnv){
		"revoked identity": func(t *testing.T, env *enterprisePATEnv) {
			require.NoError(t, env.db.Model(&model.WischoicerIdentity{}).Where("cloud_id = ?", env.identity.CloudID).Update("revoked_at", common.GetTimestamp()).Error)
		},
		"disabled user": func(t *testing.T, env *enterprisePATEnv) {
			require.NoError(t, env.db.Model(&model.User{}).Where("id = ?", env.identity.UserID).Update("status", common.UserStatusDisabled).Error)
		},
		"disabled system token": func(t *testing.T, env *enterprisePATEnv) {
			require.NoError(t, env.db.Model(&model.Token{}).Where("id = ?", env.identity.TokenID).Update("status", common.TokenStatusDisabled).Error)
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := setupEnterprisePAT(t, "sqlite")
			_, _, err := env.identity.Resolve(env.db)
			require.NoError(t, err, "the identity resolves before it is broken")
			breakIdentity(t, env)
			for _, action := range []string{"ensure", "rotate", "revoke"} {
				response := env.scopedPat(action, enterprisePATIdentityToken, env.body())
				assert.Equal(t, http.StatusForbidden, response.Code, action)
				assert.Empty(t, response.Body.String())
			}
			assert.Empty(t, env.dedicatedTokens(t))
		})
	}
}

// 3. 轮换后旧 PAT 立即失效、新 PAT 可用；撤销立即失效且重复撤销幂等。
func TestEnterprisePATRotateAndRevokeTakeEffectImmediately(t *testing.T) {
	env := setupEnterprisePAT(t, "sqlite")
	first := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	require.NotNil(t, first.AccessToken)
	require.Equal(t, http.StatusOK, env.probe(*first.AccessToken), "the first token works before rotation")

	rotated := decodeEnterprisePAT(t, env.scopedPat("rotate", enterprisePATIdentityToken, env.body()))
	assert.Nil(t, rotated.Created)
	assert.Nil(t, rotated.RevokedCount)
	assert.Equal(t, "enterprise_admin", rotated.Purpose)
	assert.Equal(t, enterprisePATFixedScopes, rotated.Scopes)
	require.NotNil(t, rotated.AccessToken, "rotation returns the new plaintext")
	assert.NotEqual(t, *first.AccessToken, *rotated.AccessToken)
	assert.NotEqual(t, first.AccessTokenID, rotated.AccessTokenID)
	assert.Equal(t, http.StatusUnauthorized, env.probe(*first.AccessToken), "the old token is dead immediately")
	assert.Equal(t, http.StatusOK, env.probe(*rotated.AccessToken))
	stored := env.dedicatedTokens(t)
	require.Len(t, stored, 1)
	assert.Equal(t, rotated.AccessTokenID, stored[0].Id)

	revoked := decodeEnterprisePAT(t, env.scopedPat("revoke", enterprisePATIdentityToken, env.body()))
	assert.Nil(t, revoked.Created)
	assert.Nil(t, revoked.AccessToken)
	require.NotNil(t, revoked.RevokedCount)
	assert.Equal(t, 1, *revoked.RevokedCount)
	assert.Equal(t, 0, revoked.AccessTokenID)
	assert.Empty(t, revoked.Scopes)
	assert.Equal(t, http.StatusUnauthorized, env.probe(*rotated.AccessToken), "revocation is immediate")
	assert.Empty(t, env.dedicatedTokens(t))

	again := decodeEnterprisePAT(t, env.scopedPat("revoke", enterprisePATIdentityToken, env.body()))
	require.NotNil(t, again.RevokedCount)
	assert.Equal(t, 0, *again.RevokedCount)
	assert.Equal(t, 0, again.AccessTokenID)

	// new-api 不记忆「主动撤销」意图：再次 ensure 会新建，跳过补发由 user 侧负责。
	reissued := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	require.NotNil(t, reissued.Created)
	assert.True(t, *reissued.Created)
	require.NotNil(t, reissued.AccessToken)
	assert.NotEqual(t, *rotated.AccessToken, *reissued.AccessToken)
	assert.NotEqual(t, rotated.AccessTokenID, reissued.AccessTokenID)
	assert.Equal(t, http.StatusOK, env.probe(*reissued.AccessToken))
}

// 4. 并发 ensure 只建一把。SQLite 靠单写模型串行；MySQL / PostgreSQL 走 FOR UPDATE，
// 需要 TEST_MYSQL_DSN / TEST_POSTGRES_DSN 指向一次性本机实例，未配置时跳过。
func TestEnterprisePATConcurrentEnsureMintsOneToken(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			env := setupEnterprisePAT(t, kind)
			logDatabaseVersion(t, env.db, kind)
			assertConcurrentEnsure(t, env, env.concurrentCalls(t, "ensure", 12))
		})
	}
}

// 5. 并发轮换后同一用途仍只有一把，且只有最后一次返回的明文有效。
func TestEnterprisePATConcurrentRotateLeavesOneLiveToken(t *testing.T) {
	for _, kind := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(kind, func(t *testing.T) {
			env := setupEnterprisePAT(t, kind)
			logDatabaseVersion(t, env.db, kind)
			decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
			assertConcurrentRotate(t, env, env.concurrentCalls(t, "rotate", 6))
		})
	}
}

func logDatabaseVersion(t *testing.T, db *gorm.DB, kind string) {
	t.Helper()
	query := "SELECT version()"
	if kind == "sqlite" {
		query = "SELECT sqlite_version()"
	}
	var version string
	require.NoError(t, db.Raw(query).Scan(&version).Error)
	t.Logf("%s version: %s", kind, version)
}

// 6. 审计沿用个人 PAT 的 action，只带指纹；服务端日志同样不含明文，但成功路径可见。
func TestEnterprisePATLeavesOnlyFingerprintsInAuditAndLogs(t *testing.T) {
	env := setupEnterprisePAT(t, "sqlite")
	issued := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	rotated := decodeEnterprisePAT(t, env.scopedPat("rotate", enterprisePATIdentityToken, env.body()))
	decodeEnterprisePAT(t, env.scopedPat("revoke", enterprisePATIdentityToken, env.body()))
	require.NotNil(t, issued.AccessToken)
	require.NotNil(t, rotated.AccessToken)
	firstRef, secondRef := model.AccessTokenFingerprint(*issued.AccessToken), model.AccessTokenFingerprint(*rotated.AccessToken)

	for _, secret := range []string{*issued.AccessToken, *rotated.AccessToken, enterprisePATIdentityToken} {
		assert.NotContains(t, env.auditContent(t), secret)
	}
	// 审计抓取不是空的，否则上面的 NotContains 会恒真。
	assert.NotEmpty(t, env.auditContent(t))

	// 轮换记一撤一发，撤销记一撤。
	var lifecycle []model.AuditLog
	require.NoError(t, env.db.Where("auth_method = ?", "wischoicer_identity").Order("id").Find(&lifecycle).Error)
	require.Len(t, lifecycle, 4)
	want := []struct{ action, ref string }{
		{"access_token.generate", firstRef},
		{"access_token.revoke", firstRef},
		{"access_token.generate", secondRef},
		{"access_token.revoke", secondRef},
	}
	for i, entry := range lifecycle {
		assert.Equal(t, want[i].action, entry.Action, i)
		assert.Equal(t, want[i].ref, entry.TokenRef, i)
		assert.Equal(t, model.AuditCategorySecurity, entry.Category, i)
		assert.Equal(t, env.identity.UserID, entry.UserId, i)
		assert.Equal(t, common.RoleCommonUser, entry.ActorRole, i)
		require.NotNil(t, entry.Other.Op, i)
		// AuditFields.UnmarshalJSON 把嵌套值保留成 json.RawMessage，按仓内现有
		// 审计测试的做法序列化后断言，而不是直接和字符串比。
		params, err := common.Marshal(entry.Other.Op.Params)
		require.NoError(t, err, i)
		assert.Contains(t, string(params), `"purpose":"enterprise_admin"`, i)
		assert.Contains(t, string(params), `"scopes":["api_key:read","api_key:write","api_key:reveal"]`, i)
	}
	for _, ref := range []string{firstRef, secondRef} {
		entries, total, err := model.GetAuditLogs(model.AuditLogFilter{UserId: env.identity.UserID, TokenRef: ref}, 0, 10, common.RoleAdminUser)
		require.NoError(t, err)
		assert.EqualValues(t, 2, total, "each generation is traceable by its fingerprint")
		assert.Len(t, entries, 2)
	}
}

// 7. 这把 PAT 属于主账号：控制台看得到、能改名、能删，但不能拿它去管理 PAT。
func TestEnterprisePATInTheConsole(t *testing.T) {
	env := setupEnterprisePAT(t, "sqlite")
	issued := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	require.NotNil(t, issued.AccessToken)
	raw := *issued.AccessToken
	tokenID := issued.AccessTokenID
	tokenPath := fmt.Sprintf("/api/user/access_tokens/%d", tokenID)
	session, browser := createAccessTokenTestSession(t, env.identity.UserID, "owner-console-session")

	// 个人签发入口的会话要求不变：PAT 不能列出、签发、改名或撤销 PAT。
	for _, endpoint := range []struct{ method, path, body string }{
		{"GET", "/api/user/access_tokens", ""},
		{"POST", "/api/user/access_tokens", `{"name":"minted","scopes":["profile:read"]}`},
		{"PATCH", tokenPath, `{"name":"x"}`},
		{"DELETE", tokenPath, ""},
	} {
		code, response := env.dashboard(endpoint.method, endpoint.path, "Bearer "+raw, "", endpoint.body)
		assert.Equal(t, http.StatusForbidden, code, endpoint.method+" "+endpoint.path)
		assert.Contains(t, response, `"code":"AUTH_SESSION_REQUIRED"`)
	}

	// 主账号在列表里看得到它，看不到明文，也看不到内部标记。
	code, response := env.dashboard(http.MethodGet, "/api/user/access_tokens", browser, "", "")
	require.Equal(t, http.StatusOK, code, response)
	assert.NotContains(t, response, raw)
	assert.NotContains(t, response, `"purpose"`)
	var listed accessTokenListResponse
	require.NoError(t, common.Unmarshal([]byte(response), &listed))
	require.Len(t, listed.Data.Items, 1)
	assert.Equal(t, "知言云策企业专用令牌", listed.Data.Items[0].Name)
	assert.Equal(t, model.AccessTokenFingerprint(raw), listed.Data.Items[0].TokenRef)
	assert.Equal(t, enterprisePATFixedScopes, listed.Data.Items[0].Scopes)

	// 改名只动名称，标记还在：ensure 仍认得它，不会另建一把。
	code, response = env.dashboard(http.MethodPatch, tokenPath, browser, "", `{"name":"renamed-by-owner"}`)
	require.Equal(t, http.StatusOK, code, response)
	renamed := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	require.NotNil(t, renamed.Created)
	assert.False(t, *renamed.Created, "the marker must not depend on the name")
	assert.Equal(t, tokenID, renamed.AccessTokenID)
	assert.Nil(t, renamed.AccessToken)
	stored := env.dedicatedTokens(t)
	require.Len(t, stored, 1)
	assert.Equal(t, "renamed-by-owner", stored[0].Name)

	// 主账号可以在控制台删掉它；之后 ensure 重新签发一把新的。
	proof := issueAccessTokenRevokeProof(t, session, service.AccessTokenRevokeContext{TokenID: tokenID})
	code, response = env.dashboard(http.MethodDelete, tokenPath, browser, proof, "")
	require.Equal(t, http.StatusOK, code, response)
	assert.Empty(t, env.dedicatedTokens(t))
	assert.Equal(t, http.StatusUnauthorized, env.probe(raw))
	reissued := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	require.NotNil(t, reissued.Created)
	assert.True(t, *reissued.Created)
	assert.NotEqual(t, tokenID, reissued.AccessTokenID)
}

// 8. 调用方说明的实证：这把 PAT 只带 Authorization 就能调令牌原语，不需要别的请求头。
// POST /api/token/ensure 返回成员子 Key 明文，处理函数要求 api_key:reveal。
func TestEnterprisePATAuthorizesMachineTokenPrimitives(t *testing.T) {
	env := setupEnterprisePAT(t, "sqlite")
	issued := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	require.NotNil(t, issued.AccessToken)
	raw := *issued.AccessToken

	for _, credential := range []string{"Bearer " + raw, raw} {
		code, response := env.dashboard(http.MethodPost, "/api/token/ensure", credential, "", `{"name":"member-key"}`)
		require.Equal(t, http.StatusOK, code, response)
		var ensured struct {
			Success bool `json:"success"`
			Data    struct {
				Id      int    `json:"id"`
				Key     string `json:"key"`
				Created bool   `json:"created"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal([]byte(response), &ensured))
		assert.True(t, ensured.Success)
		assert.True(t, strings.HasPrefix(ensured.Data.Key, "sk-"))
		code, response = env.dashboard(http.MethodPost, fmt.Sprintf("/api/token/%d/quota", ensured.Data.Id), credential, "", `{"delta":1,"idempotencyKey":"cycle:week-1"}`)
		require.Equal(t, http.StatusOK, code, response)
	}

	env.scopedPat("revoke", enterprisePATIdentityToken, env.body())
	code, response := env.dashboard(http.MethodPost, "/api/token/ensure", "Bearer "+raw, "", `{"name":"member-key"}`)
	assert.Equal(t, http.StatusUnauthorized, code)
	assert.Contains(t, response, `"code":"AUTH_UNAUTHORIZED"`)
}

// TestEnterprisePATInternalError 注入一个消息内联「密钥原文」的驱动错误，断言 500
// 是空响应体、带 no-store，且 DEBUG 开关两种状态下服务端日志都只保留脱敏后的
// 错误码，不出现明文 PAT、内部令牌或驱动错误原文。
func TestEnterprisePATInternalError(t *testing.T) {
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug=%v", debug), func(t *testing.T) {
			env := setupEnterprisePAT(t, "sqlite")
			previous := common.DebugEnabled
			common.DebugEnabled = debug
			t.Cleanup(func() { common.DebugEnabled = previous })
			const leak = "nap_SECRET_PAT_PLAINTEXT_inline_in_driver_error"
			const hook = "test:enterprise_pat_internal_error"
			require.NoError(t, env.db.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
				if tx.Statement.Table == "user_access_tokens" {
					tx.AddError(&sqlmysql.MySQLError{Number: 1062, Message: "Duplicate entry '" + leak + "' for key 'token_hash'"})
				}
			}))
			t.Cleanup(func() { _ = env.db.Callback().Query().Remove(hook) })

			for _, action := range []string{"ensure", "rotate", "revoke"} {
				response := env.scopedPat(action, enterprisePATIdentityToken, env.body())
				assert.Equal(t, http.StatusInternalServerError, response.Code, action)
				assert.Empty(t, response.Body.String(), action)
				assert.Equal(t, "no-store", response.Header().Get("Cache-Control"), action)
			}
			assert.NotContains(t, env.auditContent(t), leak)
			assert.NotContains(t, env.logs.String(), leak)
			assert.NotContains(t, env.logs.String(), enterprisePATIdentityToken)
			assert.Contains(t, env.logs.String(), "mysql error 1062", "the sanitized driver error code is still loggable")
		})
	}
}

// TestEnterprisePATIsolationAndIdempotentAudit 覆盖三处回归守卫：rotate/revoke
// 不得删同用户的个人 PAT、不得删其他用户的专用 PAT，重复 ensure 不得重复记
// access_token.generate 审计；scopes 空串时响应必须是 [] 而不是 null。
func TestEnterprisePATIsolationAndIdempotentAudit(t *testing.T) {
	env := setupEnterprisePAT(t, "sqlite")
	issued := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	require.NotNil(t, issued.AccessToken)
	_, personal := createScopedAccessToken(t, env.identity.UserID, 0, "profile:read")

	other := &model.User{Username: "pat-other-owner", Password: "placeholder", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, AffCode: "pat-other-aff"}
	require.NoError(t, env.db.Create(other).Error)
	otherPurpose := model.EnterprisePATPurposeAdmin
	otherToken := &model.UserAccessToken{UserId: other.Id, Name: "other-enterprise", TokenHash: "other-ent-hash",
		TokenHint: "othe", Purpose: &otherPurpose}
	require.NoError(t, otherToken.SetScopes(enterprisePATFixedScopes))
	require.NoError(t, model.CreateUserAccessToken(other.Id, otherToken, service.AccessTokenMaxPerUser))

	rotated := decodeEnterprisePAT(t, env.scopedPat("rotate", enterprisePATIdentityToken, env.body()))
	assert.NotEqual(t, issued.AccessTokenID, rotated.AccessTokenID)
	_, err := model.GetUserAccessToken(env.identity.UserID, personal.Id)
	require.NoError(t, err, "rotate must not delete a personal PAT of the same user")
	var otherStored model.UserAccessToken
	require.NoError(t, env.db.Where("id = ?", otherToken.Id).First(&otherStored).Error,
		"rotate must not delete another user's dedicated PAT")

	decodeEnterprisePAT(t, env.scopedPat("revoke", enterprisePATIdentityToken, env.body()))
	_, err = model.GetUserAccessToken(env.identity.UserID, personal.Id)
	require.NoError(t, err, "revoke must not delete a personal PAT of the same user")
	require.NoError(t, env.db.Where("id = ?", otherToken.Id).First(&otherStored).Error,
		"revoke must not delete another user's dedicated PAT")
	assert.Empty(t, env.dedicatedTokens(t))

	// 二次 ensure 只在首次创建时记一条 generate。
	decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	var generated int64
	require.NoError(t, env.db.Model(&model.AuditLog{}).
		Where("auth_method = ? AND action = ?", "wischoicer_identity", "access_token.generate").Count(&generated).Error)
	assert.EqualValues(t, 3, generated, "first ensure + rotate + reissue after revoke; repeat ensure adds none")

	// 库内 scopes 损坏/为空时，响应仍应是 [] 而不是 null。
	require.NoError(t, env.db.Model(&model.UserAccessToken{}).Where("purpose = ?", model.EnterprisePATPurposeAdmin).
		Update("scopes", "").Error)
	idempotent := decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	assert.Equal(t, []string{}, idempotent.Scopes)
	assert.Contains(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()).Body.String(), `"scopes":[]`)
}

// TestEnterprisePATDoesNotConsumePersonalLimit 覆盖 L7：企业专用 PAT 不占个人
// 20 把配额。主账号已有一把专用 PAT 时，仍可建满 20 把个人 PAT，第 21 把被拒。
func TestEnterprisePATDoesNotConsumePersonalLimit(t *testing.T) {
	env := setupEnterprisePAT(t, "sqlite")
	decodeEnterprisePAT(t, env.scopedPat("ensure", enterprisePATIdentityToken, env.body()))
	require.Len(t, env.dedicatedTokens(t), 1)
	for i := range service.AccessTokenMaxPerUser {
		_, created := createScopedAccessToken(t, env.identity.UserID, 0, "profile:read")
		require.NotNil(t, created, "personal PAT %d of %d", i+1, service.AccessTokenMaxPerUser)
	}
	var personal int64
	require.NoError(t, env.db.Model(&model.UserAccessToken{}).
		Where("user_id = ? AND purpose IS NULL", env.identity.UserID).Count(&personal).Error)
	assert.EqualValues(t, service.AccessTokenMaxPerUser, personal)
	suffix, err := common.GenerateRandomCharsKey(43)
	require.NoError(t, err)
	raw := model.AccessTokenPrefix + suffix
	extra := &model.UserAccessToken{Name: "over-limit", TokenHash: model.AccessTokenFingerprint(raw), TokenHint: model.AccessTokenHint(raw)}
	assert.ErrorIs(t, model.CreateUserAccessToken(env.identity.UserID, extra, service.AccessTokenMaxPerUser), model.ErrAccessTokenLimit)
	assert.Len(t, env.dedicatedTokens(t), 1, "the dedicated PAT is untouched")
}
