package middleware

import (
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const (
	asrTestModel         = "qwen3-asr-flash-realtime"
	asrTestToken         = "testModelCredentialOnly"
	asrTestChannelKey    = "mock-channel-key"
	asrTestSessions      = "/internal/realtime-asr/sessions?model=" + asrTestModel
	asrTestReceipt       = "/internal/realtime-asr/receipts/mock-original"
	asrTestServiceHeader = "X-Wischoicer-ASR-Service"
)

// 只在独立内存库建鉴权所需的五张表，不接入缓存和实际渠道。
func seedRealtimeASR(t *testing.T) ASRPolicy {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, i18n.Init())
	oldDB, oldRedis, oldRDB, oldBatch := model.DB, common.RedisEnabled, common.RDB, common.BatchUpdateEnabled
	oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
	oldGroups, oldLanguage := ratio_setting.GroupRatio2JSONString(), common.DefaultLanguage
	model.DB, common.RedisEnabled, common.RDB, common.BatchUpdateEnabled = db, false, nil, false
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	model.InitCol()
	common.DefaultLanguage = i18n.LangZhCN
	t.Cleanup(func() {
		model.DB, common.RedisEnabled, common.RDB, common.BatchUpdateEnabled = oldDB, oldRedis, oldRDB, oldBatch
		common.SetDatabaseTypes(oldMain, oldLog)
		model.InitCol()
		common.DefaultLanguage = oldLanguage
		assert.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldGroups))
		assert.NoError(t, sqlDB.Close())
	})
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":1}`))
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.WischoicerIdentity{}, &model.Channel{}, &model.Ability{}))
	p := ASRPolicy{
		ServiceToken: strings.Repeat("mock", 8), ProductCode: "lcqa", Group: "default", Model: asrTestModel,
		OwnerID: 11, TokenID: 22, ChannelID: 33, AllowSingle: true, AllowLoopback: true,
		UpstreamURL: "wss://127.0.0.1:13678/api-ws/v1/realtime",
	}
	require.NoError(t, db.Create(&model.User{Id: p.OwnerID, Username: "mock-asr", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Group: p.Group}).Error)
	require.NoError(t, db.Create(&model.Token{
		Id: p.TokenID, UserId: p.OwnerID, Key: asrTestToken, Hidden: true, Status: common.TokenStatusEnabled,
		ExpiredTime: -1, RemainQuota: 1100, ModelLimitsEnabled: true, ModelLimits: p.Model,
	}).Error)
	require.NoError(t, db.Create(&model.WischoicerIdentity{
		CloudID: "p:lcqa:0123456789abcdef", UserID: p.OwnerID, TokenID: p.TokenID, UserGroup: p.Group,
		QuotaWriteMode: model.QuotaWriteDirect,
	}).Error)
	require.NoError(t, db.Create(&model.Channel{
		Id: p.ChannelID, Type: constant.ChannelTypeAli, Status: common.ChannelStatusEnabled, Key: asrTestChannelKey,
		BaseURL: common.GetPointer("https://127.0.0.1:13678"), Models: p.Model, Group: p.Group,
	}).Error)
	require.NoError(t, db.Create(&model.Ability{Group: p.Group, Model: p.Model, ChannelId: p.ChannelID, Enabled: true}).Error)
	return p
}

func realtimeASRRequest(p ASRPolicy, readOnly bool) *http.Request {
	path := asrTestSessions
	if readOnly {
		path = asrTestReceipt
	}
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("Authorization", "Bearer sk-"+asrTestToken)
	r.Header.Set(asrTestServiceHeader, p.ServiceToken)
	if !readOnly {
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Version", "13")
		r.Header.Set("Sec-WebSocket-Key", "MDEyMzQ1Njc4OWFiY2RlZg==")
		r.Header.Set("Sec-WebSocket-Protocol", "wischoicer.asr.v1")
	}
	return r
}

func runRealtimeASR(t *testing.T, p ASRPolicy, readOnly bool, r *http.Request) (*httptest.ResponseRecorder, *gin.Context) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = r
	if readOnly {
		c.AddParam("requestId", strings.TrimPrefix(r.URL.Path, "/internal/realtime-asr/receipts/"))
	}
	RealtimeASRAuth(p, readOnly)(c)
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	assert.Empty(t, c.Request.Header.Get(asrTestServiceHeader))
	assert.Empty(t, c.Request.Header.Get("Authorization"))
	if rec.Code >= 400 {
		assert.True(t, c.IsAborted())
		assert.Zero(t, CurrentASR(c))
		assert.NotContains(t, rec.Body.String(), asrTestToken)
		assert.NotContains(t, rec.Body.String(), asrTestChannelKey)
		assert.NotContains(t, rec.Body.String(), p.ServiceToken)
	} else {
		assert.False(t, c.IsAborted())
	}
	return rec, c
}

func TestRealtimeASRManagedSession(t *testing.T) {
	p := seedRealtimeASR(t)
	rec, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
	require.Equal(t, http.StatusOK, rec.Code)
	access := CurrentASR(c)
	assert.Equal(t, ASRAccess{
		OwnerID: p.OwnerID, TokenID: p.TokenID, ChannelID: p.ChannelID, ProductCode: p.ProductCode, Group: p.Group,
		Model: p.Model, URL: p.UpstreamURL, APIKey: asrTestChannelKey, AllowSingle: true,
	}, access)
	assert.Equal(t, p.OwnerID, c.GetInt("id"))
	assert.Equal(t, p.TokenID, c.GetInt("token_id"))
	assert.Equal(t, p.Group, common.GetContextKeyString(c, constant.ContextKeyUserGroup))
	assert.Equal(t, p.Group, common.GetContextKeyString(c, constant.ContextKeyUsingGroup))
	assert.Empty(t, c.GetString("token_key"))
	wire, err := common.Marshal(access)
	require.NoError(t, err)
	assert.NotContains(t, string(wire), asrTestChannelKey)
	rendered := fmt.Sprintf("%+v %#v", p, access)
	assert.NotContains(t, rendered, p.ServiceToken)
	assert.NotContains(t, rendered, asrTestChannelKey)
	fresh, err := ASRRoute(c.Request.Context(), p)
	require.NoError(t, err)
	assert.Equal(t, access, fresh)
}

func TestRealtimeASRRouteRequiresOriginalHandshake(t *testing.T) {
	p := seedRealtimeASR(t)
	rec, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
	require.Equal(t, http.StatusOK, rec.Code)

	bound := CurrentASR(c)
	assert.NotEmpty(t, bound.APIKey)
	got, err := ASRRoute(c.Request.Context(), p)
	require.NoError(t, err)
	assert.Equal(t, bound, got)

	got, err = ASRRoute(t.Context(), p)
	require.ErrorIs(t, err, model.ErrASRRevoked)
	assert.Zero(t, got)
}

func TestRealtimeASRRouteRequiresLiveHandshake(t *testing.T) {
	p := seedRealtimeASR(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rec, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false).WithContext(ctx))
	require.Equal(t, http.StatusOK, rec.Code)
	cancel()
	// 清理逻辑可以不受请求取消影响，但不能把留作结算的上下文重新用于送音。
	got, err := ASRRoute(context.WithoutCancel(c.Request.Context()), p)
	require.ErrorIs(t, err, model.ErrASRRevoked)
	assert.Zero(t, got)
}

func TestRealtimeASRRouteDoesNotReuseHandshakeAfterPeerChanges(t *testing.T) {
	p := seedRealtimeASR(t)
	p.DirectPeer = netip.MustParseAddr("127.0.0.1")
	rec, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
	require.Equal(t, http.StatusOK, rec.Code)

	p.DirectPeer = netip.MustParseAddr("127.0.0.2")
	got, err := ASRRoute(c.Request.Context(), p)
	require.ErrorIs(t, err, model.ErrASRRevoked)
	assert.Zero(t, got)
}

func TestRealtimeASRChangedPolicyRejectedBeforeLookup(t *testing.T) {
	p := seedRealtimeASR(t)
	rec, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
	require.Equal(t, http.StatusOK, rec.Code)
	model.DB = nil
	for _, change := range []func(*ASRPolicy){
		func(p *ASRPolicy) { p.TokenID++ },
		func(p *ASRPolicy) { p.ServiceToken = strings.Repeat("other", 8) },
		func(p *ASRPolicy) { p.ChannelID++ },
		func(p *ASRPolicy) { p.AllowSingle = false },
	} {
		changed := p
		change(&changed)
		got, err := ASRRoute(c.Request.Context(), changed)
		require.ErrorIs(t, err, model.ErrASRRevoked)
		assert.Zero(t, got)
	}
}

func TestRealtimeASRExhaustionDoesNotRevokeReceiptOrExistingGrant(t *testing.T) {
	p := seedRealtimeASR(t)
	_, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
	for _, status := range []int{common.TokenStatusEnabled, common.TokenStatusExhausted} {
		require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", p.TokenID).Updates(map[string]any{"remain_quota": 0, "status": status}).Error)
		rec, _ := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
		require.Equal(t, http.StatusForbidden, rec.Code)
		var body map[string]string
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "TOKEN_LIMIT", body["code"])
		_, err := ASRRoute(c.Request.Context(), p)
		require.NoError(t, err)
	}
	common.BatchUpdateEnabled = true
	_, err := ASRRoute(c.Request.Context(), p)
	require.NoError(t, err)
	require.NoError(t, model.DB.Migrator().DropTable(&model.Ability{}, &model.Channel{}))
	p.ChannelID, p.UpstreamURL = 0, ""
	rec, read := runRealtimeASR(t, p, true, realtimeASRRequest(p, true))
	require.Equal(t, http.StatusOK, rec.Code)
	a := CurrentASR(read)
	assert.Equal(t, p.OwnerID, a.OwnerID)
	assert.Equal(t, p.TokenID, a.TokenID)
	assert.Equal(t, p.ProductCode, a.ProductCode)
	assert.Empty(t, a.APIKey)
	assert.Empty(t, a.URL)
	var token model.Token
	require.NoError(t, model.DB.First(&token, p.TokenID).Error)
	assert.Equal(t, common.TokenStatusExhausted, token.Status)
	assert.Zero(t, token.RemainQuota)
}

func TestRealtimeASRWriteModeLimitsSessionsAndRenewal(t *testing.T) {
	p := seedRealtimeASR(t)
	t.Setenv("WISCHOICER_DIRECT_QUOTA_PRODUCT_CODES", "")
	identity := model.DB.Model(&model.WischoicerIdentity{}).Where("user_id = ?", p.OwnerID)
	for _, batch := range []bool{false, true} {
		common.BatchUpdateEnabled = batch
		require.NoError(t, identity.Update("quota_write_mode", model.QuotaWriteDirect).Error)
		rec, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
		require.Equal(t, http.StatusOK, rec.Code, "batch=%t", batch)
		for _, mode := range []string{model.QuotaWriteInherit, "unknown"} {
			require.NoError(t, identity.Update("quota_write_mode", mode).Error)
			rec, _ := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
			require.Equal(t, http.StatusForbidden, rec.Code, "batch=%t mode=%s", batch, mode)
			assert.Contains(t, rec.Body.String(), "ACCESS_REVOKED")
			access, err := ASRRoute(c.Request.Context(), p)
			require.ErrorIs(t, err, model.ErrASRRevoked)
			assert.Zero(t, access)
			rec, read := runRealtimeASR(t, p, true, realtimeASRRequest(p, true))
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Empty(t, CurrentASR(read).APIKey)
			_, err = ASRRoute(read.Request.Context(), p)
			assert.ErrorIs(t, err, model.ErrASRRevoked)
		}
	}
}

func TestRealtimeASRRejectsAmbiguousCredentialsAndHandshake(t *testing.T) {
	p := seedRealtimeASR(t)
	for _, tc := range []struct {
		name   string
		edit   func(r *http.Request)
		status int
	}{
		{"missing service", func(r *http.Request) { r.Header.Del(asrTestServiceHeader) }, 401},
		{"wrong service", func(r *http.Request) { r.Header.Set(asrTestServiceHeader, strings.Repeat("x", 32)) }, 401},
		{"repeated service", func(r *http.Request) { r.Header.Add(asrTestServiceHeader, p.ServiceToken) }, 401},
		{"wrong bearer", func(r *http.Request) { r.Header.Set("Authorization", "Bearer other") }, 401},
		{"unprefixed", func(r *http.Request) { r.Header.Set("Authorization", asrTestToken) }, 401},
		{"missing bearer", func(r *http.Request) { r.Header.Del("Authorization") }, 401},
		{"channel suffix", func(r *http.Request) { r.Header.Set("Authorization", "Bearer sk-"+asrTestToken+"-33") }, 401},
		{"two bearers", func(r *http.Request) { r.Header.Add("Authorization", "Bearer "+asrTestToken) }, 401},
		{"extra key", func(r *http.Request) { r.Header.Set("X-Api-Key", asrTestToken) }, 403},
		{"self-reported account", func(r *http.Request) { r.Header.Set("X-Wischoicer-Account-Id", "11") }, 403},
		{"cookie", func(r *http.Request) { r.Header.Set("Cookie", "test=1") }, 403},
		{"browser", func(r *http.Request) { r.Header.Set("Origin", "https://test.invalid") }, 403},
		{"empty origin", func(r *http.Request) { r.Header.Set("Origin", "") }, 403},
		{"query key", func(r *http.Request) { r.URL.RawQuery += "&key=" + asrTestToken }, 400},
		{"duplicate model", func(r *http.Request) { r.URL.RawQuery += "&model=" + p.Model }, 400},
		{"wrong model", func(r *http.Request) { r.URL.RawQuery = "model=other" }, 400},
		{"wrong method", func(r *http.Request) { r.Method = http.MethodPost }, 400},
		{"no upgrade", func(r *http.Request) { r.Header.Del("Upgrade") }, 400},
		{"bad challenge", func(r *http.Request) { r.Header.Set("Sec-WebSocket-Key", "invalid") }, 400},
		{"old protocol", func(r *http.Request) { r.Header.Set("Sec-WebSocket-Protocol", "realtime") }, 400},
		{"two protocols", func(r *http.Request) { r.Header.Add("Sec-WebSocket-Protocol", "wischoicer.asr.v1") }, 400},
		{"key in protocol", func(r *http.Request) {
			r.Header.Set("Sec-WebSocket-Protocol", "wischoicer.asr.v1, openai-insecure-api-key."+asrTestToken)
		}, 400},
		{"spoofed loopback", func(r *http.Request) { r.RemoteAddr = "192.0.2.1:5678"; r.Header.Set("X-Forwarded-For", "127.0.0.1") }, 403},
		{"not loopback", func(r *http.Request) { r.RemoteAddr = "10.0.0.1:5678" }, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := realtimeASRRequest(p, false)
			tc.edit(r)
			rec, c := runRealtimeASR(t, p, false, r)
			require.Equal(t, tc.status, rec.Code)
			var body map[string]string
			require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
			assert.Len(t, body, 2)
			assert.Equal(t, map[int]string{400: "请求无效", 401: "无权访问", 403: "无权访问"}[tc.status], body["message"])
			assert.Equal(t, map[int]string{400: "INVALID_ARGUMENT", 401: "UNAUTHORIZED", 403: "FORBIDDEN"}[tc.status], body["code"])
			assert.NotContains(t, c.Request.URL.RawQuery, asrTestToken)
		})
	}
}

func TestRealtimeASRManagedAccountChangesBlockOpenReadAndRenew(t *testing.T) {
	for _, tc := range []struct {
		name   string
		row    any
		change map[string]any
		status int
	}{
		{"revoked", &model.WischoicerIdentity{}, map[string]any{"revoked_at": 1}, 403},
		{"legacy", &model.WischoicerIdentity{}, map[string]any{"cloud_id": "0123456789abcdef"}, 403},
		{"different product", &model.WischoicerIdentity{}, map[string]any{"cloud_id": "p:other:0123456789abcdef"}, 403},
		{"bad hex", &model.WischoicerIdentity{}, map[string]any{"cloud_id": "p:lcqa:0123456789abcdeg"}, 403},
		{"different mapped token", &model.WischoicerIdentity{}, map[string]any{"token_id": 23}, 403},
		{"different mapped owner", &model.WischoicerIdentity{}, map[string]any{"user_id": 12}, 403},
		{"missing mapped group", &model.WischoicerIdentity{}, map[string]any{"user_group": ""}, 403},
		{"user disabled", &model.User{}, map[string]any{"status": common.UserStatusDisabled}, 403},
		{"admin", &model.User{}, map[string]any{"role": common.RoleAdminUser}, 403},
		{"moved group", &model.User{}, map[string]any{"group": "vip"}, 403},
		{"deleted user", &model.User{}, map[string]any{"deleted_at": time.Unix(123, 0)}, 403},
		{"wrong owner", &model.Token{}, map[string]any{"user_id": 12}, 401},
		{"deleted token", &model.Token{}, map[string]any{"deleted_at": time.Unix(123, 0)}, 401},
		{"disabled token", &model.Token{}, map[string]any{"status": common.TokenStatusDisabled}, 401},
		{"expired despite exhaustion", &model.Token{}, map[string]any{"expired_time": 1, "status": common.TokenStatusExhausted}, 401},
		{"expired status", &model.Token{}, map[string]any{"status": common.TokenStatusExpired}, 401},
		{"strict child", &model.Token{}, map[string]any{"strict_quota_cap": true}, 403},
		{"unmanaged key", &model.Token{}, map[string]any{"hidden": false}, 403},
		{"group override", &model.Token{}, map[string]any{"group": "vip"}, 403},
		{"disallowed model", &model.Token{}, map[string]any{"model_limits": "other"}, 403},
		{"disallowed peer", &model.Token{}, map[string]any{"allow_ips": "10.1.0.0/16"}, 403},
		{"bad IP rule", &model.Token{}, map[string]any{"allow_ips": ","}, 403},
		{"credential rotated", &model.Token{}, map[string]any{"key": "rotated"}, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := seedRealtimeASR(t)
			rec, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
			require.Equal(t, http.StatusOK, rec.Code)
			require.NoError(t, model.DB.Model(tc.row).Where("1=1").Updates(tc.change).Error)
			for _, readOnly := range []bool{false, true} {
				rec, _ := runRealtimeASR(t, p, readOnly, realtimeASRRequest(p, readOnly))
				require.Equal(t, tc.status, rec.Code, "readOnly=%t", readOnly)
				want := "ACCESS_REVOKED"
				if tc.status == http.StatusUnauthorized {
					want = "UNAUTHORIZED"
				} else if tc.name == "disallowed peer" || tc.name == "bad IP rule" {
					want = "FORBIDDEN"
				}
				var body map[string]string
				require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
				assert.Equal(t, want, body["code"], "readOnly=%t", readOnly)
			}
			a, err := ASRRoute(c.Request.Context(), p)
			require.ErrorIs(t, err, model.ErrASRRevoked)
			assert.Zero(t, a)
		})
	}
}

func TestRealtimeASRRejectsUnknownPolicyAndUnavailableDB(t *testing.T) {
	p := seedRealtimeASR(t)
	rec, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
	require.Equal(t, http.StatusOK, rec.Code)
	ctx := c.Request.Context()
	for _, edit := range []func(*ASRPolicy){
		func(s *ASRPolicy) { s.ServiceToken = strings.Repeat("s", 31) },
		func(s *ASRPolicy) { s.ProductCode = "TOOLONG" },
		func(s *ASRPolicy) { s.TokenID = 0 },
		func(s *ASRPolicy) { s.OwnerID = 0 },
		func(s *ASRPolicy) { s.Model = "other" },
		func(s *ASRPolicy) { s.Group = "auto" },
		func(s *ASRPolicy) { s.ChannelID = 0 },
		func(s *ASRPolicy) { s.UpstreamURL = "" },
	} {
		bad := p
		edit(&bad)
		rec, _ := runRealtimeASR(t, bad, false, realtimeASRRequest(bad, false))
		assert.GreaterOrEqual(t, rec.Code, 400)
		_, err := ASRRoute(ctx, bad)
		assert.Error(t, err)
	}
	common.BatchUpdateEnabled = true
	rec, _ = runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
	assert.Equal(t, 200, rec.Code)
	common.RedisEnabled = true // 配置了缓存但没有可用连接时仍拒绝新增。
	rec, _ = runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
	assert.Equal(t, 503, rec.Code)
	common.RedisEnabled = false
	require.NoError(t, model.DB.Migrator().DropTable(&model.WischoicerIdentity{}))
	for _, readOnly := range []bool{false, true} {
		rec, _ := runRealtimeASR(t, p, readOnly, realtimeASRRequest(p, readOnly))
		assert.Equal(t, 503, rec.Code)
		assert.Contains(t, rec.Body.String(), "UNAVAILABLE")
	}
	_, err := ASRRoute(ctx, p)
	require.ErrorIs(t, err, model.ErrASRUnavailable)
}

func TestRealtimeASRPrivateTLSAndTokenIP(t *testing.T) {
	p := seedRealtimeASR(t)
	p.AllowLoopback = false
	p.UpstreamURL = "wss://speech.example.invalid/api-ws/v1/realtime"
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", p.ChannelID).Updates(map[string]any{
		"base_url":      "https://speech.example.invalid/api-ws/",
		"model_mapping": fmt.Sprintf(`{"%s":"%s"}`, p.Model, p.Model),
	}).Error)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", p.TokenID).Updates(map[string]any{
		"allow_ips": "10.2.0.0/16\nfd00::1", "unlimited_quota": true, "remain_quota": 0,
	}).Error)
	for _, readOnly := range []bool{false, true} {
		for _, peer := range []string{"10.2.3.4:5000", "[fd00::1]:5000"} {
			r := realtimeASRRequest(p, readOnly)
			r.Header.Set("Authorization", "Bearer "+asrTestToken)
			r.RemoteAddr = peer
			r.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS13}
			rec, c := runRealtimeASR(t, p, readOnly, r)
			require.Equal(t, http.StatusOK, rec.Code)
			if !readOnly {
				a, err := ASRRoute(c.Request.Context(), p)
				require.NoError(t, err)
				assert.Equal(t, p.UpstreamURL, a.URL)
			}
		}
		for _, tc := range []struct {
			peer      string
			tls       bool
			forwarded string
		}{
			{"10.2.3.4:5000", false, ""},
			{"10.2.3.4:5000", false, "https"},
			{"10.3.0.1:5000", true, "10.2.3.4"},
			{"10.3.0.1:5000", true, ""},
			{"192.0.2.1:5000", true, ""},
			{"invalid", true, ""},
		} {
			r := realtimeASRRequest(p, readOnly)
			r.RemoteAddr = tc.peer
			if tc.tls {
				r.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS13}
			}
			if tc.forwarded != "" {
				r.Header.Set("X-Forwarded-For", tc.forwarded)
				r.Header.Set("X-Forwarded-Proto", "https")
			}
			rec, _ := runRealtimeASR(t, p, readOnly, r)
			assert.Equal(t, 403, rec.Code)
		}
	}
	_, err := ASRRoute(context.Background(), p)
	assert.ErrorIs(t, err, model.ErrASRRevoked, "没有原始对端时不猜测 IP 白名单")
}

func TestRealtimeASRRouteRechecksChannelWithoutTrustingCachedAccess(t *testing.T) {
	for _, tc := range []struct {
		name   string
		column string
		value  any
	}{
		{"disabled", "status", common.ChannelStatusManuallyDisabled},
		{"different group", "group", "vip"},
		{"different model", "models", "qwen3-asr-flash"},
		{"other host", "base_url", "https://127.0.0.2:13678"},
		{"other base path", "base_url", "https://127.0.0.1:13678/other"},
		{"missing base", "base_url", ""},
		{"no key", "key", ""},
		{"rotated key", "key", "replacement"},
		{"two lines", "key", "one\ntwo"},
		{"key CSV", "key", "one,two"},
		{"key array", "key", `["one"]`},
		{"multi-key mode", "channel_info", model.ChannelInfo{IsMultiKey: true}},
		{"unknown key mode", "channel_info", "{}"},
		{"null key mode", "channel_info", "null"},
		{"ambiguous key mode", "channel_info", `{"is_multi_key":true,"is_multi_key":false}`},
		{"stale key status", "channel_info", model.ChannelInfo{MultiKeyStatusList: map[int]int{0: 2}}},
		{"insecure TLS", "setting", `{"tls_insecure_skip_verify":true}`},
		{"proxy override", "setting", `{"proxy":"http://invalid.example"}`},
		{"unknown channel settings", "setting", "{"},
		{"malformed mapping", "model_mapping", "{"},
		{"null mapping", "model_mapping", "null"},
		{"remapped", "model_mapping", `{"qwen3-asr-flash-realtime":"other"}`},
		{"duplicate mapping", "model_mapping", `{"qwen3-asr-flash-realtime":"other","qwen3-asr-flash-realtime":"qwen3-asr-flash-realtime"}`},
		{"key override", "header_override", `{"Authorization":"other"}`},
		{"model override", "param_override", `{"model":"other"}`},
		{"ability revoked", "enabled", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := seedRealtimeASR(t)
			rec, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
			require.Equal(t, http.StatusOK, rec.Code)
			query := model.DB.Model(&model.Channel{}).Where("id = ?", p.ChannelID)
			if tc.column == "enabled" {
				query = model.DB.Model(&model.Ability{}).Where("channel_id = ?", p.ChannelID)
			}
			require.NoError(t, query.Update(tc.column, tc.value).Error)
			a, err := ASRRoute(c.Request.Context(), p)
			require.Error(t, err)
			assert.Zero(t, a)
			assert.NotContains(t, err.Error(), asrTestChannelKey)
			rec, read := runRealtimeASR(t, p, true, realtimeASRRequest(p, true))
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Empty(t, CurrentASR(read).APIKey)
			if tc.name != "rotated key" {
				rec, _ = runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
				assert.GreaterOrEqual(t, rec.Code, 400)
			}
		})
	}
}

func TestRealtimeASRRouteRejectsUnsafeMatchingURLs(t *testing.T) {
	p := seedRealtimeASR(t)
	for _, u := range []string{
		"ws://127.0.0.1:13678/v1/realtime",
		"wss://localhost:13678/v1/realtime",
		"wss://127.0.0.1.invalid:13678/v1/realtime",
		"wss://10.0.0.1:13678/v1/realtime",
		"wss://127.0.0.1:13678/v1/realtime?key=other",
		"wss://127.0.0.1:13678/v1/realtime?",
		"wss://127.0.0.1:13678/v1/realtime#",
		"wss://mock@127.0.0.1:13678/v1/realtime",
		"wss://127.0.0.1:13678/other",
		"wss://127.0.0.1:13678/../v1/realtime",
		"wss://127.0.0.1:13678/%2e%2e/v1/realtime",
		"wss://127.0.0.1:70000/v1/realtime",
		"http://127.0.0.1:13678/v1/realtime",
	} {
		p.UpstreamURL = u
		require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", p.ChannelID).Update("base_url", u).Error)
		rec, _ := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, u)
	}
	p.AllowLoopback = false
	for _, u := range []string{"ws://speech.example.invalid/v1/realtime", "wss://127.0.0.1/v1/realtime", "wss:///v1/realtime",
		"wss://bad..host/v1/realtime", "wss://[invalid]/v1/realtime", "wss://0.0.0.0/v1/realtime"} {
		p.UpstreamURL = u
		require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", p.ChannelID).Update("base_url", u).Error)
		_, err := ASRRoute(context.Background(), p)
		assert.Error(t, err, u)
	}
}

func TestRealtimeASRBadReceiptNumberRejectedBeforeLookup(t *testing.T) {
	p := seedRealtimeASR(t)
	model.DB = nil
	engine := gin.New()
	engine.GET("/internal/realtime-asr/receipts/:requestId", RealtimeASRAuth(p, true), func(c *gin.Context) { c.Status(http.StatusOK) })
	for _, id := range []string{"bad number", strings.Repeat("r", 129)} {
		r := realtimeASRRequest(p, true)
		r.URL.Path = "/internal/realtime-asr/receipts/" + id
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, r)

		require.Equal(t, http.StatusBadRequest, rec.Code)
		var body map[string]string
		require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "INVALID_ARGUMENT", body["code"])
	}
}

func TestRealtimeASRReceiptPagination(t *testing.T) {
	p := seedRealtimeASR(t)
	for _, query := range []string{"", "cursor=1&revision=2", "revision=9223372036854775807&cursor=9223372036854775807"} {
		r := realtimeASRRequest(p, true)
		r.URL.RawQuery = query
		rec, c := runRealtimeASR(t, p, true, r)
		require.Equal(t, 200, rec.Code, query)
		assert.Equal(t, query, c.Request.URL.RawQuery)
		assert.Empty(t, CurrentASR(c).APIKey)
		_, err := ASRRoute(c.Request.Context(), p)
		require.ErrorIs(t, err, model.ErrASRRevoked)
	}
	for _, query := range []string{
		"cursor=1", "revision=2", "cursor=0&revision=1", "cursor=2&revision=0", "cursor=-1&revision=2", "cursor=1&revision=%2B2",
		"cursor=1.0&revision=1", "cursor=1&revision=1e3", "cursor=&revision=1", "cursor=1&revision=9223372036854775808",
		"cursor=1&revision=2&revision=3", "cursor=1&cursor=2&revision=1", "cursor=1&other=2", "cursor=1&revision=2&key=mock",
		"cursor=1&revision=2&bad=%zz", "cursor=1&revision=2;other=1", "cursor=1&&revision=2", "model=" + p.Model,
	} {
		r := realtimeASRRequest(p, true)
		r.URL.RawQuery = query
		rec, _ := runRealtimeASR(t, p, true, r)
		assert.Equal(t, 400, rec.Code, query)
	}
}

func TestRealtimeASRReceiptRejectsUpgradeAndUnauthenticatedSources(t *testing.T) {
	p := seedRealtimeASR(t)
	for _, tc := range []struct {
		name, value string
		status      int
	}{
		{"Origin", "https://example.invalid", 403},
		{"X-Forwarded-For", "127.0.0.1", 403},
		{"Connection", "keep-alive, upgrade", 400},
		{"Sec-WebSocket-Protocol", "", 400},
		{"Sec-WebSocket-Key", "unused", 400},
	} {
		r := realtimeASRRequest(p, true)
		r.Header.Set(tc.name, tc.value)
		rec, _ := runRealtimeASR(t, p, true, r)
		assert.Equal(t, tc.status, rec.Code, tc.name)
	}
}

func TestRealtimeASRLanesOnlyOnSession(t *testing.T) {
	p := seedRealtimeASR(t)
	const header = "X-Wischoicer-ASR-Lanes"
	for _, tc := range []struct {
		values   []string
		expected string
	}{
		{nil, "2"}, {[]string{"1"}, "1"}, {[]string{"2"}, "2"},
		{[]string{""}, ""}, {[]string{"0"}, ""}, {[]string{"3"}, ""}, {[]string{"01"}, ""},
		{[]string{"1, 2"}, ""}, {[]string{"1", "1"}, ""}, {[]string{"2", "1"}, ""},
	} {
		r := realtimeASRRequest(p, false)
		for _, value := range tc.values {
			r.Header.Add(header, value)
		}
		rec, c := runRealtimeASR(t, p, false, r)
		if tc.expected == "" {
			assert.Equal(t, 400, rec.Code, tc.values)
			continue
		}
		require.Equal(t, 200, rec.Code, tc.values)
		assert.Equal(t, []string{tc.expected}, c.Request.Header.Values(header))
	}
	r := realtimeASRRequest(p, true)
	r.Header.Set(header, "2")
	rec, _ := runRealtimeASR(t, p, true, r)
	assert.Equal(t, 400, rec.Code)
}

func TestRealtimeASRRejectsDisabledSingleLaneBeforeLookup(t *testing.T) {
	p := seedRealtimeASR(t)
	p.AllowSingle = false
	model.DB = nil
	r := realtimeASRRequest(p, false)
	r.Header.Set(asrLanesHeader, "1")

	rec, _ := runRealtimeASR(t, p, false, r)
	require.Equal(t, http.StatusForbidden, rec.Code)
	var body map[string]string
	require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "FORBIDDEN", body["code"])
}

func TestRealtimeASRBearerUsesWholeCredential(t *testing.T) {
	p := seedRealtimeASR(t)
	// 独立服务令牌是可见的单值头，并不受 Bearer 的字符集限制。
	p.ServiceToken = strings.Repeat("mock!", 7)
	const key = "mock-key-with-several-parts"
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", p.TokenID).Update("key", key).Error)
	for _, value := range []string{key, "sk-" + key} {
		r := realtimeASRRequest(p, false)
		r.Header.Set("Authorization", "Bearer "+value)
		rec, _ := runRealtimeASR(t, p, false, r)
		assert.Equal(t, 200, rec.Code)
	}
	for _, value := range []string{"sk-", "sk-mock", "mock", "sk-sk-" + key, key + "-33", "sk-" + key + "-other", key + ", " + key, key + " "} {
		r := realtimeASRRequest(p, true)
		r.Header.Set("Authorization", "Bearer "+value)
		rec, _ := runRealtimeASR(t, p, true, r)
		assert.Equal(t, 401, rec.Code)
		assert.NotContains(t, rec.Body.String(), key)
	}
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", p.TokenID).Update("key", "sk-"+key).Error)
	r := realtimeASRRequest(p, true)
	r.Header.Set("Authorization", "Bearer sk-sk-"+key)
	rec, _ := runRealtimeASR(t, p, true, r)
	assert.Equal(t, 401, rec.Code)
}

func TestRealtimeASRLoopbackGorillaHandshake(t *testing.T) {
	p := seedRealtimeASR(t)
	upgrader := websocket.Upgrader{Subprotocols: []string{"wischoicer.asr.v1"}}
	auth := RealtimeASRAuth(p, false)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := gin.CreateTestContext(w)
		c.Request = r
		auth(c)
		if c.IsAborted() {
			return
		}
		if c.GetHeader("X-Wischoicer-ASR-Lanes") != "1" || c.GetHeader("Authorization") != "" || c.GetHeader(asrTestServiceHeader) != "" {
			c.AbortWithStatus(400)
			return
		}
		ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
		defer cancel()
		a, err := ASRRoute(ctx, p)
		if err != nil || a != CurrentASR(c) {
			c.AbortWithStatus(403)
			return
		}
		conn, err := upgrader.Upgrade(w, c.Request, nil)
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer server.Close()
	dialer := websocket.Dialer{
		Subprotocols: []string{"wischoicer.asr.v1"}, HandshakeTimeout: 3 * time.Second,
		TLSClientConfig: server.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
	}
	header := make(http.Header)
	header.Set(asrTestServiceHeader, p.ServiceToken)
	header.Set("Authorization", "Bearer sk-"+asrTestToken)
	header.Set("X-Wischoicer-ASR-Lanes", "1")
	conn, resp, err := dialer.DialContext(t.Context(), "wss"+strings.TrimPrefix(server.URL, "https")+asrTestSessions, header)
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
	assert.Equal(t, "wischoicer.asr.v1", conn.Subprotocol())
	assert.Empty(t, resp.Header.Get("Authorization"))
	assert.Empty(t, resp.Header.Get(asrTestServiceHeader))
}

func TestRealtimeASRRequiresNegotiatedTLSOnPrivateNetwork(t *testing.T) {
	p := seedRealtimeASR(t)
	p.AllowLoopback = false
	for _, state := range []*tls.ConnectionState{
		{HandshakeComplete: true, Version: tls.VersionTLS11},
		{HandshakeComplete: false, Version: tls.VersionTLS13},
	} {
		r := realtimeASRRequest(p, true)
		r.RemoteAddr = "10.0.0.9:3456"
		r.TLS = state
		rec, _ := runRealtimeASR(t, p, true, r)
		assert.Equal(t, 403, rec.Code)
	}
	r := realtimeASRRequest(p, true)
	r.RemoteAddr = "192.0.2.1:3456"
	r.TLS = &tls.ConnectionState{HandshakeComplete: true, Version: tls.VersionTLS13}
	rec, _ := runRealtimeASR(t, p, true, r)
	assert.Equal(t, 403, rec.Code)
}

func TestRealtimeASRUnknownTokenFlagsFailClosed(t *testing.T) {
	p := seedRealtimeASR(t)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", p.TokenID).Update("strict_quota_cap", nil).Error)
	rec, _ := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
	assert.GreaterOrEqual(t, rec.Code, 400)
}

func TestASRDirectPeerRequiresExactMatch(t *testing.T) {
	p := seedRealtimeASR(t)
	p.DirectPeer = netip.MustParseAddr("127.0.0.1")
	rec, _ := runRealtimeASR(t, p, true, realtimeASRRequest(p, true))
	require.Equal(t, http.StatusOK, rec.Code)
	for _, tc := range []struct{ allowed, remote, forwarded string }{
		{"127.0.0.1", "127.0.0.2:1234", ""},
		{"127.0.0.1", "127.0.0.1:1234", "127.0.0.1"},
		{"10.20.0.5", "127.0.0.1:1234", ""},
		{"203.0.113.1", "203.0.113.1:1234", ""},
	} {
		p.DirectPeer = netip.MustParseAddr(tc.allowed)
		r := realtimeASRRequest(p, true)
		r.RemoteAddr = tc.remote
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		rec, _ := runRealtimeASR(t, p, true, r)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	}
}

func TestRealtimeASRReceiptLimitIsSeparatePerNumber(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			p := seedRealtimeASR(t)
			if backend == "redis" {
				useRateLimitMiniRedis(t)
			}
			oldLimit, oldWindow := common.SearchRateLimitNum, common.SearchRateLimitDuration
			common.SearchRateLimitNum, common.SearchRateLimitDuration = 1, 60
			t.Cleanup(func() { common.SearchRateLimitNum, common.SearchRateLimitDuration = oldLimit, oldWindow })
			engine := gin.New()
			engine.GET("/internal/realtime-asr/receipts/:requestId", RealtimeASRAuth(p, true), RealtimeASRReceiptLimit(), func(c *gin.Context) { c.Status(http.StatusOK) })
			get := func(id string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				r := realtimeASRRequest(p, true)
				r.URL.Path = "/internal/realtime-asr/receipts/" + id
				engine.ServeHTTP(w, r)
				return w
			}
			a, b := common.NewRequestId(), common.NewRequestId()
			require.Equal(t, http.StatusOK, get(a).Code)
			denied := get(a)
			require.Equal(t, http.StatusTooManyRequests, denied.Code)
			assert.NotEmpty(t, denied.Header().Get("Retry-After"))
			var body map[string]string
			require.NoError(t, common.Unmarshal(denied.Body.Bytes(), &body))
			assert.Len(t, body, 2)
			assert.Equal(t, "RATE_LIMITED", body["code"])
			assert.Equal(t, "请求过于频繁", body["message"])
			assert.Equal(t, http.StatusOK, get(b).Code)
		})
	}
}

func setRealtimeASRModelLimits(t *testing.T, total, success int) {
	t.Helper()
	oldEnabled, oldWindow := setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes
	oldTotal, oldSuccess, oldGroup := setting.ModelRequestRateLimitCount, setting.ModelRequestRateLimitSuccessCount, setting.ModelRequestRateLimitGroup
	setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes = true, 1
	setting.ModelRequestRateLimitCount, setting.ModelRequestRateLimitSuccessCount = total, success
	setting.ModelRequestRateLimitGroup = nil
	t.Cleanup(func() {
		setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes = oldEnabled, oldWindow
		setting.ModelRequestRateLimitCount, setting.ModelRequestRateLimitSuccessCount = oldTotal, oldSuccess
		setting.ModelRequestRateLimitGroup = oldGroup
	})
}

func TestRealtimeASRConcurrentWeightedSuccessAdmission(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			p := seedRealtimeASR(t)
			setRealtimeASRModelLimits(t, 0, 2)
			if backend == "redis" {
				useRateLimitMiniRedis(t)
			}
			release := make(chan struct{})
			releaseFailure := sync.OnceFunc(func() { close(release) })
			entered := make(chan struct{}, 2)
			var workers sync.WaitGroup
			t.Cleanup(func() {
				releaseFailure()
				workers.Wait()
			})
			fail := true
			handler := func(c *gin.Context) {
				if fail && c.GetHeader(asrLanesHeader) == "2" {
					entered <- struct{}{}
					<-release
					c.Status(http.StatusSwitchingProtocols)
					return
				}
				MarkASRGrantPublished(c)
				c.Status(http.StatusSwitchingProtocols)
			}
			engine := func() *gin.Engine {
				r := gin.New()
				r.GET("/internal/realtime-asr/sessions", RealtimeASRAuth(p, false), RealtimeASRSessionLimit(), handler)
				return r
			}
			first := engine()
			second := first
			if backend == "redis" {
				second = engine() // 独立实例只通过本机模拟 Redis 协调。
			}
			request := func(r *gin.Engine, lanes string) int {
				w := httptest.NewRecorder()
				req := realtimeASRRequest(p, false)
				req.Header.Set(asrLanesHeader, lanes)
				r.ServeHTTP(w, req)
				return w.Code
			}
			start := make(chan struct{})
			replies := make(chan int, 2)
			for _, r := range []*gin.Engine{first, second} {
				workers.Go(func() {
					<-start
					replies <- request(r, "2")
				})
			}
			close(start)
			wait, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			for admitted := false; ; {
				select {
				case <-entered:
					require.False(t, admitted, "两个双路请求同时通过了两个名额")
					admitted = true
					continue
				case status := <-replies:
					require.Equal(t, http.StatusTooManyRequests, status)
				case <-wait.Done():
					require.NoError(t, wait.Err())
				}
				break
			}
			assert.Equal(t, http.StatusTooManyRequests, request(second, "1"), "在途双路已预留两个成功名额")
			releaseFailure()
			workers.Wait()
			assert.Equal(t, http.StatusSwitchingProtocols, <-replies)

			fail = false
			assert.Equal(t, http.StatusSwitchingProtocols, request(second, "2"), "升级后未发许可须释放整组成功名额")
			assert.Equal(t, http.StatusTooManyRequests, request(first, "1"), "成功的双路占两个名额")
		})
	}
}

func TestRealtimeASRRedisAbandonedAdmissionsExpire(t *testing.T) {
	p := seedRealtimeASR(t)
	setRealtimeASRModelLimits(t, 0, 2)
	cache, _ := useRateLimitMiniRedis(t)
	start := time.Unix(1_800_000_000, 0)
	cache.SetTime(start)

	engine := gin.New()
	engine.GET("/internal/realtime-asr/sessions", RealtimeASRAuth(p, false), RealtimeASRSessionLimit(), func(c *gin.Context) {
		// 模拟已准入后进程收尾时缓存失联。完成结果未知时不能立即放出名额。
		MarkASRGrantPublished(c)
		cache.SetError("ERR simulated disconnect")
		c.Status(http.StatusNoContent)
	})
	get := func() int {
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, realtimeASRRequest(p, false))
		cache.SetError("")
		return w.Code
	}
	require.Equal(t, http.StatusNoContent, get())
	assert.Equal(t, http.StatusTooManyRequests, get())
	cache.FastForward(5 * time.Minute)
	cache.SetTime(start.Add(5 * time.Minute))
	assert.Equal(t, http.StatusNoContent, get(), "失去持有者的成功名额不能永久占用")
}

func TestRealtimeASRFailedDualCountsTwoAttemptsNoSuccess(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			p := seedRealtimeASR(t)
			setRealtimeASRModelLimits(t, 1, 1)
			setting.ModelRequestRateLimitGroup = map[string][2]int{p.Group: {3, 2}}
			var advanceWindow func()
			if backend == "redis" {
				cache, _ := useRateLimitMiniRedis(t)
				start := time.Unix(1_800_000_000, 0)
				cache.SetTime(start)
				advanceWindow = func() { cache.SetTime(start.Add(time.Minute)) }
			}
			calls := 0
			engine := gin.New()
			engine.GET("/internal/realtime-asr/sessions", RealtimeASRAuth(p, false), RealtimeASRSessionLimit(), func(c *gin.Context) {
				calls++
				if calls == 1 {
					c.Status(http.StatusSwitchingProtocols)
					return
				}
				MarkASRGrantPublished(c)
				c.Status(http.StatusSwitchingProtocols)
			})
			get := func(lanes string) int {
				w := httptest.NewRecorder()
				r := realtimeASRRequest(p, false)
				r.Header.Set(asrLanesHeader, lanes)
				engine.ServeHTTP(w, r)
				return w.Code
			}
			require.Equal(t, http.StatusSwitchingProtocols, get("2"), "使用当前账户分组限额")
			assert.Equal(t, http.StatusTooManyRequests, get("2"), "失败双路仍计入总次数")
			assert.Equal(t, http.StatusSwitchingProtocols, get("1"), "被拒双路不能占掉最后一次，失败不能占成功名额")
			assert.Equal(t, http.StatusTooManyRequests, get("1"))
			assert.Equal(t, 2, calls)
			if advanceWindow != nil {
				advanceWindow()
				assert.Equal(t, http.StatusSwitchingProtocols, get("2"), "总量已补足且成功窗口已过")
			}
		})
	}
}

func TestRealtimeASRDedicatedChannel(t *testing.T) {
	const host = "example.cn-beijing.maas.aliyuncs.com"
	const route = `{"incoming_path":"/v1/realtime","upstream_path":"/api-ws/v1/realtime?model={model}","converter":"none"}`
	const settings = `{"allow_speed":false,"advanced_custom":{"advanced_routes":[` + route + `]}}`
	p := seedRealtimeASR(t)
	p.AllowLoopback = false
	p.DirectPeer = netip.MustParseAddr("127.0.0.1")
	p.UpstreamURL = "wss://" + host + "/api-ws/v1/realtime"
	ch := model.DB.Model(&model.Channel{}).Where("id = ?", p.ChannelID)
	require.NoError(t, ch.Updates(map[string]any{
		"type": constant.ChannelTypeAdvancedCustom, "base_url": "https://" + host, "settings": settings,
	}).Error)
	rec, c := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
	require.Equal(t, http.StatusOK, rec.Code)
	access, err := ASRRoute(c.Request.Context(), p)
	require.NoError(t, err)
	require.Equal(t, p.UpstreamURL, access.URL)
	require.Equal(t, p.ChannelID, access.ChannelID)
	for _, tc := range []struct{ name, field, bad, original string }{
		{"missing route", "settings", "{}", settings},
		{"unknown field", "settings", strings.Replace(settings, "allow_speed", "unknown", 1), settings},
		{"duplicate route", "settings", strings.Replace(settings, route, route+","+route, 1), settings},
		{"duplicate key", "settings", strings.Replace(settings, `"converter"`, `"auth":{},"auth":null,"converter"`, 1), settings},
		{"wrong input", "settings", strings.Replace(settings, "/v1/realtime", "/v1/*", 1), settings},
		{"extra query", "settings", strings.Replace(settings, "{model}", "{model}&x=1", 1), settings},
		{"alternate model", "settings", strings.Replace(settings, `"converter"`, `"models":["other"],"converter"`, 1), settings},
		{"custom auth", "settings", strings.Replace(settings, `"converter"`, `"auth":{"type":"none"},"converter"`, 1), settings},
		{"conversion", "settings", strings.Replace(settings, "none", "other", 1), settings},
		{"pass through", "settings", strings.Replace(settings, `"converter"`, `"pass_through_body_enabled":true,"converter"`, 1), settings},
		{"credentials", "header_override", `{"Authorization":"other"}`, ""},
		{"insecure", "setting", `{"tls_insecure_skip_verify":true}`, ""},
		{"other tenant", "base_url", "https://other.cn-beijing.maas.aliyuncs.com", "https://" + host},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, ch.Update(tc.field, tc.bad).Error)
			denied, err := ASRRoute(c.Request.Context(), p)
			require.Error(t, err)
			require.Zero(t, denied)
			rec, _ := runRealtimeASR(t, p, false, realtimeASRRequest(p, false))
			require.GreaterOrEqual(t, rec.Code, http.StatusBadRequest)
			rec, _ = runRealtimeASR(t, p, true, realtimeASRRequest(p, true))
			require.Equal(t, http.StatusOK, rec.Code)
			require.NoError(t, ch.Update(tc.field, tc.original).Error)
			_, err = ASRRoute(c.Request.Context(), p)
			require.NoError(t, err)
		})
	}
	// 即使服务策略和数据库同时填错也只接受指定区域的单级专属域名和唯一路径。
	for _, bad := range []string{host + ".example.org", host + ":443", "a." + host, "example.aliyuncs.com", "cn-beijing.maas.aliyuncs.com", host + "/alternate"} {
		q := p
		q.UpstreamURL = "wss://" + bad + "/api-ws/v1/realtime"
		assert.False(t, q.matchesDedicatedASR("https://"+bad, settings))
	}
	p.UpstreamURL = "wss://" + host + "/v1/realtime"
	assert.False(t, p.matchesDedicatedASR("https://"+host, settings))
}
