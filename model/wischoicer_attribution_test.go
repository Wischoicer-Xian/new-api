package model

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// newAttributionContext builds a context the way TokenAuth leaves it: "id" is
// the owner of the API key paying for this request, "token_id" is that key, and
// RequestIdKey is the request-chain id the Warn line must carry.
func newAttributionContext(t *testing.T, ownerID int, requestID string, headers map[string]string) *gin.Context {
	t.Helper()
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	for k, v := range headers {
		c.Request.Header.Set(k, v)
	}
	if ownerID > 0 {
		c.Set("id", ownerID)
		c.Set("token_id", ownerID+1000)
	}
	c.Set(common.RequestIdKey, requestID)
	return c
}

// attributionHeaders returns a content-workstation internal-function request.
// An empty enterpriseID omits X-Wischoicer-Account-Id entirely.
func attributionHeaders(enterpriseID, appUserID string) map[string]string {
	h := map[string]string{
		common.HeaderWischoicerSourceService:    common.WischoicerSourceContentWorkstation,
		common.HeaderWischoicerInternalFunction: "true",
		common.HeaderWischoicerFeatureCode:      "image_creation",
		common.HeaderWischoicerBizTaskID:        "biz-1",
		common.HeaderWischoicerAppUserID:        appUserID,
	}
	if enterpriseID != "" {
		h[common.HeaderWischoicerAccountID] = enterpriseID
	}
	return h
}

func withHeader(base map[string]string, pairs ...string) map[string]string {
	h := make(map[string]string, len(base)+len(pairs)/2)
	for k, v := range base {
		h[k] = v
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		h[pairs[i]] = pairs[i+1]
	}
	return h
}

// captureWarnLines redirects the Warn writer (gin.DefaultErrorWriter) for the
// test so the rejection line's shape can be asserted.
func captureWarnLines(t *testing.T) *strings.Builder {
	t.Helper()
	var out strings.Builder
	common.LogWriterMu.Lock()
	previous := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &out
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = previous
		common.LogWriterMu.Unlock()
	})
	return &out
}

func useWischoicerAttributionIdentityTable(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(&WischoicerIdentity{}))
	t.Cleanup(func() { DB.Where("1 = 1").Delete(&WischoicerIdentity{}) })
}

func TestResolveWischoicerAttribution_EnterpriseHeaderWinsWithoutOwnerLookup(t *testing.T) {
	// 现网 CW 的唯一形态：两头都在。企业头优先，操作者保留，不查库（本用例不建身份表）。
	c := newAttributionContext(t, 0, "req-enterprise-wins", attributionHeaders("ent-0000000000000001", "member-000000000001"))

	a := ResolveWischoicerAttribution(c)
	require.NotNil(t, a)
	assert.Equal(t, "ent-0000000000000001", a.AccountID)
	assert.Equal(t, "member-000000000001", a.AppUserID)
	assert.True(t, a.IsAttributed())
}

func TestResolveWischoicerAttribution_NonAttributedRequestStaysNil(t *testing.T) {
	otherSource := map[string]string{
		common.HeaderWischoicerSourceService: "some-other-service",
		common.HeaderWischoicerBizTaskID:     "biz-1",
		common.HeaderWischoicerAppUserID:     "u-1",
	}
	internalOff := withHeader(attributionHeaders("", "u-1"), common.HeaderWischoicerInternalFunction, "false")
	noAppUser := withHeader(map[string]string{common.HeaderWischoicerBizTaskID: "biz-1"},
		common.HeaderWischoicerSourceService, common.WischoicerSourceContentWorkstation,
		common.HeaderWischoicerInternalFunction, "true")
	cases := []struct {
		name string
		h    map[string]string
	}{
		{"no attribution headers", nil},
		{"other source service", otherSource},
		{"internal function off", internalOff},
		{"missing app user id", noAppUser},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := captureWarnLines(t)
			assert.Nil(t, ResolveWischoicerAttribution(newAttributionContext(t, 7001, fmt.Sprintf("req-non-attributed-%d", i), tc.h)))
			assert.Empty(t, out.String(), "non-attribution requests never warn")
		})
	}
	assert.Nil(t, ResolveWischoicerAttribution(nil))
}

// TestResolveWischoicerAttribution_MissingEnterpriseHeaderIsTheCoreRegression
// covers rules 2 and 3: the fallback to app_user_id survives only for a
// confirmed managed primary account and is rejected everywhere else.
func TestResolveWischoicerAttribution_MissingEnterpriseHeaderIsTheCoreRegression(t *testing.T) {
	runWischoicerAttributionOwnerMatrix(t)
}

// runWischoicerAttributionOwnerMatrix runs the owner confirmation against
// whatever database DB points at: in-memory SQLite here, and a real MySQL /
// PostgreSQL in the integration-tagged sibling test.
func runWischoicerAttributionOwnerMatrix(t *testing.T) {
	t.Helper()
	useWischoicerAttributionIdentityTable(t)
	cases := []struct {
		name      string
		ownerID   int
		cloudID   string // managed identity row of the key owner; empty = no row
		revoked   bool
		blankEnt  bool // enterprise header present but whitespace-only
		appUserID string
		want      string // expected effective_account_id; empty = rejected
		reason    string
	}{
		{
			name: "primary account falls back", ownerID: 7101,
			cloudID: "abdef12345678901", appUserID: "abdef12345678901", want: "abdef12345678901",
		},
		{
			name: "cloud id compares case-insensitively and lands canonical", ownerID: 7102,
			cloudID: "abcdef123456789a", appUserID: "ABCDEF123456789A", want: "abcdef123456789a",
		},
		{
			// content-workstation 的现网写法：16-hex 登录 ID 被补零成 UUID。
			name: "padded uuid app user id confirms its 16-hex owner", ownerID: 7108,
			cloudID: "abdef12345678908", appUserID: "abdef123-4567-8908-0000-000000000000", want: "abdef12345678908",
		},
		{
			name: "real uuid never folds onto an owner cloud id", ownerID: 7109,
			cloudID: "550e8400e29b41d4", appUserID: "550e8400-e29b-41d4-a716-446655440000", reason: "owner_cloud_id_mismatch",
		},
		{
			name: "member on the owner's key is rejected", ownerID: 7103,
			cloudID: "abdef12345678903", appUserID: "abdef1234567member", reason: "owner_cloud_id_mismatch",
		},
		{
			name: "non-managed key is rejected", ownerID: 7104,
			appUserID: "abdef12345678904", reason: "managed_identity_missing",
		},
		{
			name: "key owner missing from context is rejected", ownerID: 0,
			appUserID: "abdef12345678905", reason: "token_owner_missing",
		},
		{
			name: "revoked managed identity is rejected", ownerID: 7106,
			cloudID: "abdef12345678906", appUserID: "abdef12345678906", revoked: true,
			reason: "managed_identity_revoked",
		},
		{
			name: "blank enterprise header counts as missing", ownerID: 7107,
			appUserID: "abdef12345678907", blankEnt: true, reason: "managed_identity_missing",
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.cloudID != "" {
				revokedAt := int64(0)
				if tc.revoked {
					revokedAt = 1
				}
				require.NoError(t, DB.Create(&WischoicerIdentity{
					CloudID: tc.cloudID, UserID: tc.ownerID, TokenID: tc.ownerID + 1000, RevokedAt: revokedAt,
				}).Error)
			}
			h := attributionHeaders("", tc.appUserID)
			if tc.blankEnt {
				h[common.HeaderWischoicerAccountID] = "   "
			}
			requestID := fmt.Sprintf("req-matrix-%d", i)
			tokenID := 0
			if tc.ownerID > 0 {
				tokenID = tc.ownerID + 1000
			}
			out := captureWarnLines(t)
			c := newAttributionContext(t, tc.ownerID, requestID, h)

			a := ResolveWischoicerAttribution(c)
			if tc.want == "" {
				assert.Nil(t, a, "an unconfirmed owner must not yield an attribution")
				line := out.String()
				assert.Contains(t, line, "wischoicer attribution rejected")
				assert.Contains(t, line, "reason="+tc.reason)
				assert.Contains(t, line, fmt.Sprintf("token_id=%d", tokenID))
				assert.Contains(t, line, "request_id="+requestID)
				assert.NotContains(t, line, tc.appUserID, "identity strings stay out of the log")
				return
			}
			require.NotNil(t, a)
			assert.Equal(t, tc.want, a.AccountID, "effective_account_id is the confirmed primary account")
			assert.Equal(t, tc.appUserID, a.AppUserID, "the operator is kept verbatim")
			assert.True(t, a.IsAttributed())
			assert.Empty(t, out.String(), "a confirmed primary account does not warn")
		})
	}
}

func TestResolveWischoicerAttribution_BlankCloudIDOrNormalizedOperatorIsRejected(t *testing.T) {
	useWischoicerAttributionIdentityTable(t)
	cases := []struct {
		name      string
		cloudID   string
		appUserID string
	}{
		// 手工脏行：空 cloud_id 不能与归一后为空的 operator 判为同一个主账号。
		{"blank cloud id with separators-only operator", "", "---"},
		{"blank cloud id with braced-only operator", "", "{}"},
		{"blank cloud id with real operator", "", "abdef12345678932"},
		{"non-blank cloud id with blank normalized operator", "abdef12345678932", "{}"},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := captureWarnLines(t)
			c := newAttributionContext(t, 7132, fmt.Sprintf("req-blank-owner-%d", i), attributionHeaders("", tc.appUserID))
			require.NoError(t, DB.Create(&WischoicerIdentity{
				CloudID: tc.cloudID, UserID: 7132, TokenID: 8132,
			}).Error)
			t.Cleanup(func() { DB.Where("user_id = ?", 7132).Delete(&WischoicerIdentity{}) })

			assert.Nil(t, ResolveWischoicerAttribution(c))
			assert.Contains(t, out.String(), "reason=owner_cloud_id_mismatch")
			assert.Empty(t, c.Request.Header.Get(common.HeaderWischoicerAccountID))
		})
	}
}

func TestResolveWischoicerAttribution_OwnerLookupErrorIsUnconfirmed(t *testing.T) {
	useWischoicerAttributionIdentityTable(t)
	require.NoError(t, DB.Create(&WischoicerIdentity{CloudID: "abdef12345678931", UserID: 7131, TokenID: 8131}).Error)
	// The identity row exists and matches: only the failing lookup may reject it.
	const hook = "test:fail_attribution_owner_lookup"
	require.NoError(t, DB.Callback().Query().Before("gorm:query").Register(hook, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*WischoicerIdentity); ok {
			tx.AddError(assert.AnError)
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove(hook)) })
	out := captureWarnLines(t)
	c := newAttributionContext(t, 7131, "req-lookup-error", attributionHeaders("", "abdef12345678931"))

	assert.Nil(t, ResolveWischoicerAttribution(c))
	assert.Contains(t, out.String(), "reason=managed_identity_lookup_error")
}

// TestRecordConsumeLog_AttributionFollowsOwnerConfirmation pins call site 1
// (model/log.go): the consume log is written either way — billing never depends
// on attribution — but other.wischoicer appears only for an allowed attribution.
func TestRecordConsumeLog_AttributionFollowsOwnerConfirmation(t *testing.T) {
	useWischoicerAttributionIdentityTable(t)
	require.NoError(t, DB.Create(&WischoicerIdentity{CloudID: "abdef12345678941", UserID: 7141, TokenID: 8141}).Error)
	cases := []struct {
		name        string
		userID      int
		enterprise  string
		appUserID   string
		wantAccount string
	}{
		{"enterprise header and operator differ", 7140, "ent-0000000000000041", "member-000000000041", "ent-0000000000000041"},
		{"primary account without enterprise header", 7141, "", "abdef12345678941", "abdef12345678941"},
		{"member without enterprise header is dropped", 7141, "", "abdef1234567member", ""},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requestID := fmt.Sprintf("req-consume-log-%d", i)
			c := newAttributionContext(t, tc.userID, requestID, attributionHeaders(tc.enterprise, tc.appUserID))

			RecordConsumeLog(c, tc.userID, RecordConsumeLogParams{
				ModelName: "gpt-image-1", Quota: 20, TokenId: tc.userID + 1000,
				Other: NewLogOther(), BillingStage: common.WischoicerStageRequest,
			})

			var log Log
			require.NoError(t, LOG_DB.First(&log, "request_id = ?", requestID).Error, "the consume log is still written")
			other, err := common.StrToMap(log.Other)
			require.NoError(t, err)
			w, ok := other["wischoicer"].(map[string]any)
			if tc.wantAccount == "" {
				assert.False(t, ok, "a rejected attribution must not be persisted: %v", other["wischoicer"])
				return
			}
			require.True(t, ok, "an allowed attribution must be persisted")
			assert.Equal(t, tc.wantAccount, w["account_id"])
			assert.Equal(t, tc.appUserID, w["app_user_id"])
		})
	}
}
