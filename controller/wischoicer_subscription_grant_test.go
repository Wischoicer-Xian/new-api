package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupSubGrantControllerDB(t *testing.T) (model.WischoicerIdentity, *model.User, *model.Token) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db, _ := setupWischoicerSsoCallbackTestDB(t)
	require.NoError(t, db.AutoMigrate(
		&model.SubscriptionPlan{},
		&model.UserSubscription{},
		&model.WischoicerGrantPlanAnchor{},
		&model.WischoicerSubscriptionGrant{},
	))
	cloudID := "p:stgfo:1122334455667788"
	tok, err := model.ProvisionWischoicer(cloudID, "stgfo_testctrl01", "strong-pass-12345", model.ManagedGroup, false)
	require.NoError(t, err)
	var u model.User
	require.NoError(t, model.DB.First(&u, tok.UserId).Error)
	require.NoError(t, model.DB.Model(&u).Updates(map[string]any{"quota": 250000, "used_quota": 50000}).Error)
	u.Quota = 250000
	u.UsedQuota = 50000
	id := model.WischoicerIdentity{CloudID: cloudID, UserID: u.Id, TokenID: tok.Id}
	return id, &u, tok
}

func TestWischoicerSubscriptionGrantHandlersAndManagedBalance(t *testing.T) {
	origToken := common.WischoicerSubscriptionGrantToken
	origNext := common.WischoicerSubscriptionGrantTokenNext
	origEnabled := common.WischoicerSubscriptionGrantEnabled
	common.WischoicerSubscriptionGrantToken = "0123456789abcdef0123456789abcdef-grant"
	common.WischoicerSubscriptionGrantTokenNext = ""
	common.WischoicerSubscriptionGrantEnabled = true
	t.Cleanup(func() {
		common.WischoicerSubscriptionGrantToken = origToken
		common.WischoicerSubscriptionGrantTokenNext = origNext
		common.WischoicerSubscriptionGrantEnabled = origEnabled
	})

	id, u, _ := setupSubGrantControllerDB(t)
	now := common.GetTimestamp()

	r := gin.New()
	g := r.Group("/api/internal/wischoicer/subscriptions/grants", middleware.WischoicerSubscriptionGrantAuth())
	g.POST("", PostWischoicerSubscriptionGrant)
	g.GET("/:productCode/:grantKey", GetWischoicerSubscriptionGrant)
	g.POST("/:productCode/:grantKey/void", PostWischoicerSubscriptionGrantVoid)
	r.GET("/api/internal/wischoicer/fees/:id/balance", func(c *gin.Context) {
		c.Set("id", u.Id)
		c.Set("balance", gin.H{"quota": u.Quota, "used_quota": u.UsedQuota})
		ManagedBalance(c)
	})

	// 1. 缺令牌 401
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/internal/wischoicer/subscriptions/grants", bytes.NewBufferString(`{}`))
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	// 2. 错 cloud_id 403
	badBody, _ := json.Marshal(map[string]any{
		"cloud_id":     "p:stgfo:deadbeefdeadbeef",
		"user_id":      id.UserID,
		"token_id":     id.TokenID,
		"product_code": "stgfo",
		"grant_key":    "k1",
		"amount_quota": 100000,
		"start_time":   now - 10,
		"end_time":     now + 3600,
	})
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/internal/wischoicer/subscriptions/grants", bytes.NewReader(badBody))
	req.Header.Set(middleware.HeaderWischoicerSubscriptionGrantToken, common.WischoicerSubscriptionGrantToken)
	r.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)

	// 3. 正常发放 200
	goodBody, _ := json.Marshal(map[string]any{
		"cloud_id":     id.CloudID,
		"user_id":      id.UserID,
		"token_id":     id.TokenID,
		"product_code": "stgfo",
		"grant_key":    "k1",
		"amount_quota": 1000000,
		"start_time":   now - 10,
		"end_time":     now + 3600,
		"reason":       "monthly pro",
	})
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/internal/wischoicer/subscriptions/grants", bytes.NewReader(goodBody))
	req.Header.Set(middleware.HeaderWischoicerSubscriptionGrantToken, common.WischoicerSubscriptionGrantToken)
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// 4. ManagedBalance 双账户透出
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/internal/wischoicer/fees/1/balance", nil)
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var balResp struct {
		Success bool `json:"success"`
		Data    struct {
			Quota          int64 `json:"quota"`
			UsedQuota      int64 `json:"used_quota"`
			TotalAvailable int64 `json:"total_available"`
			Wallet         struct {
				Remaining int64 `json:"remaining"`
				Used      int64 `json:"used"`
			} `json:"wallet"`
			Subscription struct {
				ActiveTotal     int64 `json:"active_total"`
				ActiveRemaining int64 `json:"active_remaining"`
			} `json:"subscription"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &balResp))
	assert.True(t, balResp.Success)
	assert.Equal(t, int64(250000), balResp.Data.Quota)
	assert.Equal(t, int64(50000), balResp.Data.UsedQuota)
	assert.Equal(t, int64(1250000), balResp.Data.TotalAvailable)
	assert.Equal(t, int64(250000), balResp.Data.Wallet.Remaining)
	assert.Equal(t, int64(1000000), balResp.Data.Subscription.ActiveTotal)
	assert.Equal(t, int64(1000000), balResp.Data.Subscription.ActiveRemaining)

	// 5. 作废
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/internal/wischoicer/subscriptions/grants/stgfo/k1/void", bytes.NewBufferString(`{"reason":"refund"}`))
	req.Header.Set(middleware.HeaderWischoicerSubscriptionGrantToken, common.WischoicerSubscriptionGrantToken)
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// 6. 作废后再查双账户，订阅余量归零但钱包不变
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/internal/wischoicer/fees/1/balance", nil)
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &balResp))
	assert.Equal(t, int64(250000), balResp.Data.TotalAvailable)
	assert.Equal(t, int64(0), balResp.Data.Subscription.ActiveRemaining)
}
