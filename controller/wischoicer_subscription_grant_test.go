package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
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
		&model.WischoicerUsagePolicy{},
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

// TestWischoicerUsagePolicyAndWindowHandlersContract 钉住 #332 四个新端点的 HTTP 契约：
// 平铺 camelCase、状态码与错误码、三元组与产品归属、只增字段原样回读、窗口版本比较。
func TestWischoicerUsagePolicyAndWindowHandlersContract(t *testing.T) {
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

	id, _, _ := setupSubGrantControllerDB(t)
	now := common.GetTimestamp()

	r := gin.New()
	grants := r.Group("/api/internal/wischoicer/subscriptions/grants", middleware.WischoicerSubscriptionGrantAuth())
	grants.POST("", PostWischoicerSubscriptionGrant)
	grants.GET("/:productCode/:grantKey", GetWischoicerSubscriptionGrant)
	grants.POST("/:productCode/:grantKey/void", PostWischoicerSubscriptionGrantVoid)
	grants.PUT("/:productCode/:grantKey/window", PutWischoicerSubscriptionGrantWindow)
	policies := r.Group("/api/internal/wischoicer/usage-policies", middleware.WischoicerSubscriptionGrantAuth())
	policies.PUT("/:productCode", PutWischoicerUsagePolicy)
	policies.GET("/:productCode", GetWischoicerUsagePolicy)
	policies.GET("/:productCode/status", GetWischoicerUsagePolicyStatus(func(productCode string) bool {
		return productCode == "stgfo"
	}))

	call := func(method, path, body string, withToken bool) *httptest.ResponseRecorder {
		t.Helper()
		var reader *bytes.Buffer
		if body == "" {
			reader = bytes.NewBuffer(nil)
		} else {
			reader = bytes.NewBufferString(body)
		}
		req := httptest.NewRequest(method, path, reader)
		if withToken {
			req.Header.Set(middleware.HeaderWischoicerSubscriptionGrantToken, common.WischoicerSubscriptionGrantToken)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	flatBody := func(w *httptest.ResponseRecorder) map[string]any {
		t.Helper()
		var m map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &m), w.Body.String())
		return m
	}

	// 1. 鉴权：沿用发放的内部令牌，缺令牌 401。
	w := call(http.MethodPut, "/api/internal/wischoicer/usage-policies/stgfo", `{"version":1}`, false)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	w = call(http.MethodGet, "/api/internal/wischoicer/usage-policies/stgfo/status", "", false)
	assert.Equal(t, http.StatusUnauthorized, w.Code)

	// 2. 写入：无效 body、缺三元组、三元组与产品不符都是 4xx 且不写库。
	w = call(http.MethodPut, "/api/internal/wischoicer/usage-policies/stgfo", `{"version":`, true)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, "INVALID_ARGUMENT", flatBody(w)["code"])
	w = call(http.MethodPut, "/api/internal/wischoicer/usage-policies/stgfo", `{"version":2}`, true)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, "INVALID_ARGUMENT", flatBody(w)["code"])

	putPolicy := func(version int, cloudID, product, policy string) *httptest.ResponseRecorder {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"version": version, "cloudId": cloudID, "userId": id.UserID, "tokenId": id.TokenID, "policy": json.RawMessage(policy),
		})
		return call(http.MethodPut, "/api/internal/wischoicer/usage-policies/"+product, string(body), true)
	}
	// cloudId 是另一个产品 p:other 的键：Resolve 对得上账户也不得跨产品写入。
	w = putPolicy(2, "p:other:1122334455667788", "stgfo", `{"windows":[]}`)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Equal(t, "IDENTITY_MISMATCH", flatBody(w)["code"])
	// cloudId 不属于这个托管账户。
	w = putPolicy(2, "p:stgfo:deadbeefdeadbeef", "stgfo", `{"windows":[]}`)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Equal(t, "IDENTITY_MISMATCH", flatBody(w)["code"])
	// policy 不是对象。
	w = putPolicy(2, id.CloudID, "stgfo", `[1,2]`)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, "INVALID_ARGUMENT", flatBody(w)["code"])

	// 3. 首次写入：响应平铺 camelCase，无 success / data 信封，同时忽略未知顶层字段。
	policyV3 := `{"windows":[{"startTime":1798761600,"endTime":1830297600,"defaultPayRateBps":8000,"allowWalletOverflow":false}],"futureField":{"nested":1}}`
	w = call(http.MethodPut, "/api/internal/wischoicer/usage-policies/stgfo",
		`{"version":3,"cloudId":"`+id.CloudID+`","userId":`+strconv.Itoa(id.UserID)+`,"tokenId":`+strconv.Itoa(id.TokenID)+`,"policy":`+policyV3+`,"unknownTopLevel":true}`,
		true)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := flatBody(w)
	assert.Equal(t, map[string]any{"applied": true, "version": float64(3)}, body)

	// 同版本重推与旧版本：200、applied=false、回当前版本。
	w = putPolicy(3, id.CloudID, "stgfo", `{"windows":[]}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]any{"applied": false, "version": float64(3)}, flatBody(w))
	w = putPolicy(1, id.CloudID, "stgfo", `{"windows":[]}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]any{"applied": false, "version": float64(3)}, flatBody(w))

	// 4. 回读：原样带回三元组与版本，policy 内未知字段与键序原样返回。
	w = call(http.MethodGet, "/api/internal/wischoicer/usage-policies/stgfo?cloudId="+id.CloudID+"&userId="+strconv.Itoa(id.UserID)+"&tokenId="+strconv.Itoa(id.TokenID), "", true)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var got struct {
		CloudID string          `json:"cloudId"`
		UserID  int             `json:"userId"`
		TokenID int             `json:"tokenId"`
		Version int64           `json:"version"`
		Policy  json.RawMessage `json:"policy"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, id.CloudID, got.CloudID)
	assert.Equal(t, id.UserID, got.UserID)
	assert.Equal(t, id.TokenID, got.TokenID)
	assert.Equal(t, int64(3), got.Version)
	assert.JSONEq(t, policyV3, string(got.Policy))
	assert.Contains(t, string(got.Policy), `"futureField"`)
	// 平铺：没有 success / data 信封。
	assert.NotContains(t, flatBody(w), "success")
	assert.NotContains(t, flatBody(w), "data")

	// 回读缺参数 400；三元组不符 403；账户从未写入 404 USAGE_POLICY_NOT_FOUND。
	w = call(http.MethodGet, "/api/internal/wischoicer/usage-policies/stgfo?cloudId="+id.CloudID+"&userId="+strconv.Itoa(id.UserID), "", true)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, "INVALID_ARGUMENT", flatBody(w)["code"])
	w = call(http.MethodGet, "/api/internal/wischoicer/usage-policies/stgfo?cloudId=p:stgfo:deadbeefdeadbeef&userId="+strconv.Itoa(id.UserID)+"&tokenId="+strconv.Itoa(id.TokenID), "", true)
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Equal(t, "IDENTITY_MISMATCH", flatBody(w)["code"])
	w = call(http.MethodGet, "/api/internal/wischoicer/usage-policies/otherp?cloudId="+id.CloudID+"&userId="+strconv.Itoa(id.UserID)+"&tokenId="+strconv.Itoa(id.TokenID), "", true)
	assert.Equal(t, http.StatusForbidden, w.Code, "账户不属于路径里的产品")
	// 账户从未写入策略：三元组有效，404 USAGE_POLICY_NOT_FOUND。
	emptyTok, err := model.ProvisionWischoicer("p:stgfo:9988776655443322", "stgfo_testctrl02", "strong-pass-12345", model.ManagedGroup, false)
	require.NoError(t, err)
	w = call(http.MethodGet, "/api/internal/wischoicer/usage-policies/stgfo?cloudId=p:stgfo:9988776655443322&userId="+strconv.Itoa(emptyTok.UserId)+"&tokenId="+strconv.Itoa(emptyTok.Id), "", true)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, "USAGE_POLICY_NOT_FOUND", flatBody(w)["code"])

	// 5. status：只按产品读，只要内部令牌；billingEnabled 在扣费实现就绪前恒为 false；
	// realtimeAsrActive 由注入的入口状态回报。响应平铺 camelCase。
	w = call(http.MethodGet, "/api/internal/wischoicer/usage-policies/stgfo/status", "", true)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]any{"billingEnabled": false, "realtimeAsrActive": true}, flatBody(w))
	w = call(http.MethodGet, "/api/internal/wischoicer/usage-policies/otherp/status", "", true)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]any{"billingEnabled": false, "realtimeAsrActive": false}, flatBody(w))

	// 6. 窗口调整：先发放一个桶。
	grantBody, _ := json.Marshal(map[string]any{
		"cloud_id": id.CloudID, "user_id": id.UserID, "token_id": id.TokenID,
		"product_code": "stgfo", "grant_key": "k-window", "amount_quota": 900000,
		"start_time": now - 60, "end_time": now + 3600, "reason": "window contract",
	})
	w = call(http.MethodPost, "/api/internal/wischoicer/subscriptions/grants", string(grantBody), true)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	putWindow := func(grantKey, body string) *httptest.ResponseRecorder {
		t.Helper()
		return call(http.MethodPut, "/api/internal/wischoicer/subscriptions/grants/stgfo/"+grantKey+"/window", body, true)
	}
	// 非法入参 400、不存在 404。
	w = putWindow("k-window", `{"startTime":0,"endTime":1,"timelineVersion":2}`)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Equal(t, "INVALID_ARGUMENT", flatBody(w)["code"])
	w = putWindow("k-missing", `{"startTime":1,"endTime":2,"timelineVersion":2}`)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Equal(t, "GRANT_NOT_FOUND", flatBody(w)["code"])

	// 更大版本生效：200，平铺 {applied, timelineVersion}。
	w = putWindow("k-window", `{"startTime":`+strconv.FormatInt(now-60, 10)+`,"endTime":`+strconv.FormatInt(now+7200, 10)+`,"timelineVersion":2}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]any{"applied": true, "timelineVersion": float64(2)}, flatBody(w))
	assert.NotContains(t, flatBody(w), "success")

	// 同版本重试与旧版本：200、applied=false、回当前版本。
	w = putWindow("k-window", `{"startTime":`+strconv.FormatInt(now-60, 10)+`,"endTime":`+strconv.FormatInt(now+99999, 10)+`,"timelineVersion":2}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]any{"applied": false, "timelineVersion": float64(2)}, flatBody(w))
	w = putWindow("k-window", `{"startTime":`+strconv.FormatInt(now-60, 10)+`,"endTime":`+strconv.FormatInt(now+99999, 10)+`,"timelineVersion":1}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]any{"applied": false, "timelineVersion": float64(2)}, flatBody(w))

	// 存量回查响应只增 timelineVersion（仍是既有 success/data 外壳与 snake_case 存量字段），窗口是最后生效的那组值。
	w = call(http.MethodGet, "/api/internal/wischoicer/subscriptions/grants/stgfo/k-window", "", true)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var queried struct {
		Success bool `json:"success"`
		Data    struct {
			StartTime       int64 `json:"start_time"`
			EndTime         int64 `json:"end_time"`
			TimelineVersion int64 `json:"timelineVersion"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &queried))
	assert.True(t, queried.Success)
	assert.Equal(t, now-60, queried.Data.StartTime)
	assert.Equal(t, now+7200, queried.Data.EndTime)
	assert.Equal(t, int64(2), queried.Data.TimelineVersion)

	// 暂停收窄终点已成过去：仍然生效；停用窗口 endTime <= startTime 同样生效。
	w = putWindow("k-window", `{"startTime":`+strconv.FormatInt(now-60, 10)+`,"endTime":`+strconv.FormatInt(now-30, 10)+`,"timelineVersion":3}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]any{"applied": true, "timelineVersion": float64(3)}, flatBody(w))
	w = putWindow("k-window", `{"startTime":`+strconv.FormatInt(now+100, 10)+`,"endTime":`+strconv.FormatInt(now+100, 10)+`,"timelineVersion":4}`)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]any{"applied": true, "timelineVersion": float64(4)}, flatBody(w))
}
