package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// mockBillingClient 记录 façade 下发的请求，返回预设订单/错误，用于隔离 billing（E2E 依赖 S3）。
type mockBillingClient struct {
	lastCreateReq  *service.BillingCreateOrderRequest
	lastGetOrderNo string
	lastGetUser    int
	lastListUser   int
	lastListLimit  int
	lastListCursor string
	promotionCalls int
	order          *service.BillingRechargeOrder
	listResult     *service.BillingListResult
	promotion      *service.BillingRechargePromotion
	err            error
	promotionErr   error
}

func (m *mockBillingClient) CreateRechargeOrder(ctx context.Context, req service.BillingCreateOrderRequest) (*service.BillingRechargeOrder, error) {
	m.lastCreateReq = &req
	return m.order, m.err
}
func (m *mockBillingClient) GetRechargeOrder(ctx context.Context, orderNo string, newApiUserID int) (*service.BillingRechargeOrder, error) {
	m.lastGetOrderNo = orderNo
	m.lastGetUser = newApiUserID
	return m.order, m.err
}
func (m *mockBillingClient) ListRechargeOrders(ctx context.Context, newApiUserID int, cursor string, limit int) (*service.BillingListResult, error) {
	m.lastListUser = newApiUserID
	m.lastListLimit = limit
	m.lastListCursor = cursor
	return m.listResult, m.err
}
func (m *mockBillingClient) GetRechargePromotion(ctx context.Context) (*service.BillingRechargePromotion, error) {
	m.promotionCalls++
	return m.promotion, m.promotionErr
}

func injectMockBillingClient(t *testing.T, m service.WischoicerBillingClient) {
	t.Helper()
	// #244 起旧建单/列表/详情 handler 另有第二道闸（钱包 façade 已挂载且 K=1 兼容
	// 模式，见 requireLegacyOrderRoutes）；旧入口用例全部经本函数注入 mock，这里一并
	// 打开两个开关。闸本身的负例见 TestWalletLegacyOrderHandlers_GatedBySwitch。
	origWallet, origLegacy := common.WischoicerWalletRechargeEnabled, common.WischoicerLegacyOrderRoutesEnabled
	common.WischoicerWalletRechargeEnabled, common.WischoicerLegacyOrderRoutesEnabled = true, true
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled, common.WischoicerLegacyOrderRoutesEnabled = origWallet, origLegacy
	})
	// 注入与恢复都走写锁：与生产惰性初始化共用同一把锁，不留并发读写口子。
	wischoicerBillingClientMu.Lock()
	original := wischoicerBillingClientInstance
	wischoicerBillingClientInstance = m
	wischoicerBillingClientMu.Unlock()
	t.Cleanup(func() {
		wischoicerBillingClientMu.Lock()
		wischoicerBillingClientInstance = original
		wischoicerBillingClientMu.Unlock()
	})
}

// TestWalletBillingClient_ConcurrentGetterIsRaceFree 回归 WIS-550 R3：并发首次调用
// getWischoicerBillingClient 必须只创建一个实例、无数据竞争（go test -race 必须通过）。
// 原实现对包级 interface 做无同步惰性初始化，64 并发即触发 :36 读 / :39 写竞争。
func TestWalletBillingClient_ConcurrentGetterIsRaceFree(t *testing.T) {
	// 从 nil 开始，强制走惰性初始化路径（正是原 bug 命中的并发读写处）。
	injectMockBillingClient(t, nil)

	const n = 64
	results := make([]service.WischoicerBillingClient, n)
	var wg sync.WaitGroup
	wg.Add(n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		i := i
		go func() {
			defer wg.Done()
			<-start
			results[i] = getWischoicerBillingClient()
		}()
	}
	close(start)
	wg.Wait()

	// 所有并发调用者观察到同一个非 nil 实例（只初始化一次）。
	require.NotNil(t, results[0])
	for i := 1; i < n; i++ {
		require.Same(t, results[0], results[i], "goroutine %d observed a different client", i)
	}
}

func callCreate(t *testing.T, userID int, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", userID)
	c.Request = httptest.NewRequest("POST", "/api/wallet/recharges", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	CreateWischoicerWalletRecharge(c)
	return w
}

// 核心安全断言：newApiUserID 只来自 UserAuth context，body 里的伪造 newApiUserId 被忽略。
func TestWalletCreate_NewApiUserIDOnlyFromContext_BodyForgedIDIgnored(t *testing.T) {
	mock := &mockBillingClient{order: &service.BillingRechargeOrder{
		OrderNo: "ORD1", AmountCents: 5000, Currency: "CNY", Status: "PENDING", CodeURL: "weixin://x",
	}}
	injectMockBillingClient(t, mock)

	// body 伪造 newApiUserId=999 与 user_id=999；真实 context 用户是 42。
	w := callCreate(t, 42, `{"amountCents":5000,"newApiUserId":999,"user_id":999,"clientRequestId":"crid-1"}`)
	require.Equal(t, 200, w.Code, w.Body.String())

	// 下游收到的是 context 的 42，不是 body 的 999。
	require.NotNil(t, mock.lastCreateReq)
	assert.Equal(t, 42, mock.lastCreateReq.NewApiUserID, "newApiUserID must come from UserAuth context, never body")
	assert.Equal(t, "crid-1", mock.lastCreateReq.ClientRequestID)
}

// 安全投影：响应只含安全字段，绝不含 quota/内部 code/token。
func TestWalletCreate_ProjectsOnlySafeFields(t *testing.T) {
	mock := &mockBillingClient{order: &service.BillingRechargeOrder{
		OrderNo: "ORD1", AmountCents: 5000, Currency: "CNY", Status: "PENDING", CodeURL: "weixin://x", ExpireTime: 1700000000, PaidTime: 1700000500,
		PayAmountCents: 4500, DiscountBasisPoints: 9000,
	}}
	injectMockBillingClient(t, mock)

	w := callCreate(t, 42, `{"amountCents":5000}`)
	require.Equal(t, 200, w.Code, w.Body.String())

	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			OrderNo             string `json:"orderNo"`
			AmountCents         int64  `json:"amountCents"`
			Currency            string `json:"currency"`
			Status              string `json:"status"`
			CodeURL             string `json:"codeUrl"`
			ExpireTime          int64  `json:"expireTime"`
			PaidTime            int64  `json:"paidTime"`
			PayAmountCents      uint64 `json:"payAmountCents"`
			DiscountBasisPoints uint32 `json:"discountBasisPoints"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.True(t, resp.Success)
	assert.Equal(t, "ORD1", resp.Data.OrderNo)
	assert.Equal(t, int64(5000), resp.Data.AmountCents)
	assert.Equal(t, "weixin://x", resp.Data.CodeURL)
	// paidTime 按契约 §1 透传给浏览器（支付时间）。
	assert.Equal(t, int64(1700000500), resp.Data.PaidTime)
	// 实付金额与折扣基点仍是人民币口径，随订单视图一起投影。
	assert.Equal(t, uint64(4500), resp.Data.PayAmountCents)
	assert.Equal(t, uint32(9000), resp.Data.DiscountBasisPoints)

	// 绝不出现 quota / token / 服务名 / 内部错误码。
	lower := strings.ToLower(w.Body.String())
	assert.NotContains(t, lower, "quota")
	assert.NotContains(t, lower, "token")
	assert.NotContains(t, lower, "billing")
}

// 金额档位服务端门禁：¥10/20/50/100/200/500 对普通用户开放；越界金额（¥30/¥500000）被拒。
func TestWalletCreate_AmountTierEnforced_NormalUser(t *testing.T) {
	mock := &mockBillingClient{order: &service.BillingRechargeOrder{OrderNo: "ORD", AmountCents: 0, Currency: "CNY", Status: "PENDING"}}
	injectMockBillingClient(t, mock)
	// 默认无测试白名单。

	allowed := []int64{1000, 2000, 5000, 10000, 20000, 50000}
	for _, amt := range allowed {
		w := callCreate(t, 42, `{"amountCents":`+strconv.FormatInt(amt, 10)+`}`)
		assert.Equal(t, 200, w.Code, "amount %d should be allowed", amt)
	}

	rejected := []int64{100, 3000, 4999, 50001, 2001, 500000}
	for _, amt := range rejected {
		mock.lastCreateReq = nil
		w := callCreate(t, 42, `{"amountCents":`+strconv.FormatInt(amt, 10)+`}`)
		assert.Equal(t, 400, w.Code, "amount %d should be rejected", amt)
		assert.Nil(t, mock.lastCreateReq, "rejected amount must not reach billing")
	}
}

// ¥1（amountCents=100）仅服务端白名单测试用户可达；普通用户被拒。
func TestWalletCreate_AmountTier_TestAmountOnlyForWhitelist(t *testing.T) {
	original := common.WischoicerRechargeTestUserIDs
	common.WischoicerRechargeTestUserIDs = map[int]struct{}{7: {}}
	t.Cleanup(func() { common.WischoicerRechargeTestUserIDs = original })

	mock := &mockBillingClient{order: &service.BillingRechargeOrder{OrderNo: "ORD", AmountCents: 100, Currency: "CNY", Status: "PENDING"}}
	injectMockBillingClient(t, mock)

	// 普通用户 42 请求 ¥1 → 拒绝。
	w := callCreate(t, 42, `{"amountCents":100}`)
	assert.Equal(t, 400, w.Code)
	assert.Nil(t, mock.lastCreateReq)

	// 白名单用户 7 请求 ¥1 → 放行。
	w = callCreate(t, 7, `{"amountCents":100}`)
	assert.Equal(t, 200, w.Code)
	require.NotNil(t, mock.lastCreateReq)
	assert.Equal(t, 7, mock.lastCreateReq.NewApiUserID)
	assert.Equal(t, int64(100), mock.lastCreateReq.AmountCents)
}

// clientRequestId 缺省时由 façade 生成；浏览器重试复用同一值。
func TestWalletCreate_ClientRequestIDGeneratedWhenAbsent(t *testing.T) {
	mock := &mockBillingClient{order: &service.BillingRechargeOrder{OrderNo: "ORD", AmountCents: 5000, Currency: "CNY", Status: "PENDING"}}
	injectMockBillingClient(t, mock)

	w := callCreate(t, 42, `{"amountCents":5000}`)
	require.Equal(t, 200, w.Code)
	require.NotNil(t, mock.lastCreateReq)
	assert.NotEmpty(t, mock.lastCreateReq.ClientRequestID)
	assert.LessOrEqual(t, len(mock.lastCreateReq.ClientRequestID), 64)
}

// 错误映射：billing 内部错误码 → 用户文案 + 粗粒度 HTTP；绝不透传 code。
func TestWalletCreate_ErrorMapping_NeverLeaksCode(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
	}{
		{"conflict", &service.BillingRechargeError{HTTPStatus: 409, Code: service.BillingErrOrderConflict}, 409},
		{"quota", &service.BillingRechargeError{HTTPStatus: 409, Code: service.BillingErrQuotaCapacityExceeded}, 409},
		{"user_unavailable", &service.BillingRechargeError{HTTPStatus: 409, Code: service.BillingErrCreditUserUnavailable}, 403},
		{"not_found", &service.BillingRechargeError{HTTPStatus: 404, Code: service.BillingErrOrderNotFound}, 404},
		{"unauthorized_maps_to_503", &service.BillingRechargeError{HTTPStatus: 401, Code: service.BillingErrUnauthorized}, 503},
		{"transport_retryable_maps_to_503", &service.BillingRechargeError{HTTPStatus: 0, Retryable: true}, 503},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mockBillingClient{err: tc.err}
			injectMockBillingClient(t, mock)
			w := callCreate(t, 42, `{"amountCents":5000}`)
			assert.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			// 响应体绝不包含任何 billing 稳定错误码或 "code" 字段值。
			body := w.Body.String()
			assert.NotContains(t, body, "ORDER_CONFLICT")
			assert.NotContains(t, body, "QUOTA_CAPACITY_EXCEEDED")
			assert.NotContains(t, body, "UNAUTHORIZED")
			assert.NotContains(t, body, "CREDIT_USER_UNAVAILABLE")
			// 成功包络只有 success/message，没有透传的 code 字段。
			var resp map[string]interface{}
			require.NoError(t, json.Unmarshal([]byte(body), &resp))
			_, hasCode := resp["code"]
			assert.False(t, hasCode, "browser response must not carry billing code field")
		})
	}
}

func TestWalletGet_NewApiUserIDFromContext(t *testing.T) {
	mock := &mockBillingClient{order: &service.BillingRechargeOrder{OrderNo: "ORD9", AmountCents: 5000, Currency: "CNY", Status: "PAID"}}
	injectMockBillingClient(t, mock)

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", 42)
	c.Params = gin.Params{{Key: "orderNo", Value: "ORD9"}}
	c.Request = httptest.NewRequest("GET", "/api/wallet/recharges/ORD9", nil)
	GetWischoicerWalletRecharge(c)

	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, "ORD9", mock.lastGetOrderNo)
	assert.Equal(t, 42, mock.lastGetUser, "GET ownership filter must use context userID")
}

func TestWalletList_PassesOwnerAndLimit(t *testing.T) {
	mock := &mockBillingClient{listResult: &service.BillingListResult{
		Items: []service.BillingRechargeOrder{{OrderNo: "ORD1", AmountCents: 5000, Currency: "CNY", Status: "PAID"}},
	}}
	injectMockBillingClient(t, mock)

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", 42)
	c.Request = httptest.NewRequest("GET", "/api/wallet/recharges?limit=5&cursor=abc", nil)
	ListWischoicerWalletRecharges(c)

	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, 42, mock.lastListUser)
	assert.Equal(t, 5, mock.lastListLimit)
	// #99：游标原样透传给 billing（按订单号精确匹配，不被 façade 改写或解码）。
	assert.Equal(t, "abc", mock.lastListCursor)

	var resp struct {
		Data struct {
			Items      []map[string]interface{} `json:"items"`
			NextCursor string                   `json:"nextCursor"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data.Items, 1)
	// 列表项同样只投影安全字段。
	assert.NotContains(t, strings.ToLower(w.Body.String()), "quota")
}

// ---------------------------------------------------------------------------
// 只读活动配置 handler 契约：安全字段投影、fail-closed、身份只来自上下文
// ---------------------------------------------------------------------------

func callPromotion(t *testing.T, userID int, query string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", userID)
	c.Request = httptest.NewRequest("GET", "/api/wallet/recharges/promotion"+query, nil)
	GetWischoicerWalletRechargePromotion(c)
	return w
}

func TestWalletPromotion_ProjectsOnlySafeFields(t *testing.T) {
	injectMockBillingClient(t, &mockBillingClient{promotion: &service.BillingRechargePromotion{
		CampaignName: "九折活动", DiscountBasisPoints: 9000, StartAt: 1700000000, EndAt: 1700086400, Active: true,
	}})

	w := callPromotion(t, 42, "?newApiUserId=999")
	require.Equal(t, 200, w.Code, w.Body.String())
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Currency            string `json:"currency"`
			CampaignName        string `json:"campaignName"`
			DiscountBasisPoints uint32 `json:"discountBasisPoints"`
			StartAt             int64  `json:"startAt"`
			EndAt               int64  `json:"endAt"`
			Active              bool   `json:"active"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.True(t, resp.Success)
	assert.Equal(t, "CNY", resp.Data.Currency)
	assert.Equal(t, "九折活动", resp.Data.CampaignName)
	assert.Equal(t, uint32(9000), resp.Data.DiscountBasisPoints)
	assert.Equal(t, int64(1700000000), resp.Data.StartAt)
	assert.Equal(t, int64(1700086400), resp.Data.EndAt)
	assert.True(t, resp.Data.Active)

	// 精确投影：除上述字段外不允许任何额外 key（含 quota / code / 服务名 / token）。
	var envelope struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &envelope))
	assert.Len(t, envelope.Data, 6)
	lower := strings.ToLower(w.Body.String())
	for _, unsafe := range []string{"quota", "token", "billing", "999", "code"} {
		assert.NotContains(t, lower, unsafe)
	}
}

func TestWalletPromotion_NoPromotionIsFullPrice(t *testing.T) {
	injectMockBillingClient(t, &mockBillingClient{promotion: &service.BillingRechargePromotion{DiscountBasisPoints: 10000}})

	w := callPromotion(t, 42, "")
	require.Equal(t, 200, w.Code, w.Body.String())
	var resp struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Contains(t, resp.Data, "discountBasisPoints")
	assert.Equal(t, "10000", string(resp.Data["discountBasisPoints"]))
	assert.NotContains(t, resp.Data, "campaignName")
	assert.Equal(t, "false", string(resp.Data["active"]))
}

// fail-closed：billing 不可达 / Token A 失败 / 配置读取失败都不返回默认折扣或 0 折扣。
func TestWalletPromotion_FailClosedOnBillingErrors(t *testing.T) {
	cases := []struct {
		name string
		mock *mockBillingClient
	}{
		{"transport", &mockBillingClient{promotionErr: &service.BillingRechargeError{HTTPStatus: 0, Retryable: true}}},
		{"token_a_unauthorized", &mockBillingClient{promotionErr: &service.BillingRechargeError{HTTPStatus: 401, Code: service.BillingErrUnauthorized}}},
		{"config_unavailable", &mockBillingClient{promotionErr: &service.BillingRechargeError{HTTPStatus: 503, Code: service.BillingErrPromotionUnavailable}}},
		{"unexpected_error", &mockBillingClient{promotionErr: fmt.Errorf("upstream secret detail")}},
		{"nil_promotion", &mockBillingClient{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			injectMockBillingClient(t, tc.mock)
			w := callPromotion(t, 42, "")
			require.Equal(t, 503, w.Code, w.Body.String())
			var resp map[string]interface{}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, false, resp["success"])
			assert.Contains(t, w.Body.String(), "价格暂不可用")
			// 无 code 字段、无内部错误码、无默认/0 折扣、无服务名或 token。
			assert.NotContains(t, w.Body.String(), "discountBasisPoints")
			_, hasCode := resp["code"]
			assert.False(t, hasCode)
			lower := strings.ToLower(w.Body.String())
			for _, unsafe := range []string{"quota", "token", "billing", "promotion_unavailable", "unauthorized", "upstream secret"} {
				assert.NotContains(t, lower, unsafe)
			}
		})
	}
}

// 身份只来自 UserAuth context：缺 id 时下游根本不被调用。
func TestWalletPromotion_IdentityOnlyFromContext(t *testing.T) {
	m := &mockBillingClient{promotion: &service.BillingRechargePromotion{DiscountBasisPoints: 10000}}
	injectMockBillingClient(t, m)

	w := callPromotion(t, 0, "?newApiUserId=999")
	require.Equal(t, 401, w.Code, w.Body.String())
	assert.Equal(t, 0, m.promotionCalls, "unauthenticated request must not reach billing")
}

// ---------------------------------------------------------------------------
// 机器调用方端点：config / solvency / credit（钱包）与 ensure / :id/quota（令牌）
// ---------------------------------------------------------------------------

// setupWalletMachineTestDB 立文件 SQLite（users + tokens + 调额流水 + 充值凭据）与用户 42 / 43，
// 并把主库类型切到 SQLite，cleanup 恢复。
func setupWalletMachineTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMainType, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis := common.RedisEnabled
	dbFile := filepath.Join(t.TempDir(), "wallet-machine.db")
	db, err := gorm.Open(sqlite.Open(dbFile), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.User{}, &model.Token{}, &model.TokenQuotaAdjustment{}, &model.TokenQuotaHold{}, &model.WischoicerRechargeCredit{}))
	db.Exec("PRAGMA busy_timeout = 5000")
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	for _, id := range []int{42, 43} {
		require.NoError(t, db.Create(&model.User{
			Id: id, Username: "machine-user-" + strconv.Itoa(id), Role: common.RoleCommonUser,
			Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, Quota: 100, AffCode: "AFF" + strconv.Itoa(id),
		}).Error)
	}
	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMainType, prevLogType)
		common.RedisEnabled = prevRedis
	})
	return db
}

type walletMachineCaller struct {
	userID int
	// pat 为 false 模拟浏览器会话；为 true 模拟持 scopes 的 Scoped PAT。
	pat    bool
	scopes []string
	params map[string]string
}

func callWalletMachine(t *testing.T, caller walletMachineCaller, method, target, body string, handler gin.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	w, _ := callWalletMachineContext(t, caller, method, target, body, handler)
	return w
}

func callWalletMachineContext(t *testing.T, caller walletMachineCaller, method, target, body string, handler gin.HandlerFunc) (*httptest.ResponseRecorder, *gin.Context) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, target, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	for key, value := range caller.params {
		c.Params = append(c.Params, gin.Param{Key: key, Value: value})
	}
	c.Set("id", caller.userID)
	if caller.pat {
		c.Set("use_access_token", true)
		scopes := caller.scopes
		if scopes == nil {
			scopes = []string{}
		}
		c.Set("access_token_scopes", scopes)
	}
	handler(c)
	return w, c
}

func decodeWalletBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	return body
}

var machineCaller = walletMachineCaller{userID: 42, pat: true, params: map[string]string{"orderNo": "ORD-42", "id": "1"}}

// 返回 quota 的钱包端点只面向访问令牌：浏览器会话一律 403，且不回显任何额度。
func TestWalletMachineEndpoints_RejectBrowserSession(t *testing.T) {
	setupWalletMachineTestDB(t)
	injectMockBillingClient(t, &mockBillingClient{})
	injectMockWalletReadClient(t, &mockWalletReadClient{})

	session := machineCaller
	session.pat = false
	for name, call := range map[string]struct {
		method, target string
		handler        gin.HandlerFunc
	}{
		"config":   {"GET", "/api/wallet/recharges/config", GetWischoicerWalletRechargeConfig},
		"solvency": {"GET", "/api/wallet/recharges/solvency", GetWischoicerWalletSolvency},
		"credit":   {"GET", "/api/wallet/recharges/ORD-42/credit", GetWischoicerWalletRechargeCredit},
	} {
		w := callWalletMachine(t, session, call.method, call.target, "", call.handler)
		require.Equal(t, http.StatusForbidden, w.Code, "%s: %s", name, w.Body.String())
		body := decodeWalletBody(t, w)
		assert.Equal(t, false, body["success"], name)
		assert.Equal(t, "ACCESS_TOKEN_REQUIRED", body["code"], name)
		assert.NotContains(t, body, "data", name)
	}
}

// 折算口径：没有任何已入账凭据时按 QuotaPerUnit 给出；最近一笔凭据对不上就拒绝。
func TestWalletRechargeConfig_ReturnsRateOrFailsClosed(t *testing.T) {
	db := setupWalletMachineTestDB(t)
	quotaPerUnit, configured := common.QuotaPerUnit, common.WischoicerRechargeQuotaPerCny
	t.Cleanup(func() { common.QuotaPerUnit, common.WischoicerRechargeQuotaPerCny = quotaPerUnit, configured })
	common.QuotaPerUnit, common.WischoicerRechargeQuotaPerCny = 500000, 0

	w := callWalletMachine(t, machineCaller, "GET", "/api/wallet/recharges/config", "", GetWischoicerWalletRechargeConfig)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := decodeWalletBody(t, w)
	data := body["data"].(map[string]any)
	assert.Equal(t, float64(42), data["userId"], "the caller learns which account its token belongs to")
	assert.Equal(t, "CNY", data["currency"])
	assert.Equal(t, float64(500000), data["quotaPerCny"])
	assert.Equal(t, []any{float64(1000), float64(2000), float64(5000), float64(10000), float64(20000), float64(50000)},
		data["allowedAmountCents"])

	// billing 实际按 400000 入账：配置口径已经漂移，必须拒绝而不是按错的汇率折算。
	require.NoError(t, db.Create(&model.WischoicerRechargeCredit{
		OrderNo: "ORD-DRIFT", NewAPIUserId: 43, Quota: 4_000_000, AmountCents: 1000, Currency: "CNY",
		PaymentProvider: "wischoicer_wechat", Status: model.WischoicerCreditStatusSuccess,
	}).Error)
	w = callWalletMachine(t, machineCaller, "GET", "/api/wallet/recharges/config", "", GetWischoicerWalletRechargeConfig)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	body = decodeWalletBody(t, w)
	assert.Equal(t, "RECHARGE_PRICING_UNAVAILABLE", body["code"])
	assert.NotContains(t, body, "data")
}

// 入账事实：归属先过 billing 钱包只读历史链的详情查单（#244）；creditedQuota 取自
// 凭据，未入账为 0。
func TestWalletRechargeCredit_ReportsCreditedQuotaForOwnedOrdersOnly(t *testing.T) {
	db := setupWalletMachineTestDB(t)
	mock := &mockWalletReadClient{order: &service.BillingRechargeOrder{OrderNo: "ORD-42", AmountCents: 1000, Currency: "CNY", Status: "SUCCESS"}}
	injectMockWalletReadClient(t, mock)
	// #244：归属校验不再经过旧 Token A 查单——那条链随旧入口撤下。旧 client 一旦被
	// 调用就会让下面的用例失败。
	legacy := &mockBillingClient{err: errors.New("the retired Token A order query must not be reached")}
	injectMockBillingClient(t, legacy)
	setWalletReadSwitches(t, true, true)

	// 订单存在但还没有凭据（或仍在预留）：PENDING / 0。
	w := callWalletMachine(t, machineCaller, "GET", "/api/wallet/recharges/ORD-42/credit", "", GetWischoicerWalletRechargeCredit)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	data := decodeWalletBody(t, w)["data"].(map[string]any)
	assert.Equal(t, "PENDING", data["status"])
	assert.Equal(t, float64(0), data["creditedQuota"])
	assert.Equal(t, 42, mock.lastGetUser, "ownership is checked against the caller")

	require.NoError(t, db.Create(&model.WischoicerRechargeCredit{
		OrderNo: "ORD-42", NewAPIUserId: 42, Quota: 5_000_000, AmountCents: 1000, Currency: "CNY",
		PaymentProvider: "wischoicer_wechat", Status: model.WischoicerCreditStatusSuccess, PaidTime: 1700000500,
	}).Error)
	w = callWalletMachine(t, machineCaller, "GET", "/api/wallet/recharges/ORD-42/credit", "", GetWischoicerWalletRechargeCredit)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	data = decodeWalletBody(t, w)["data"].(map[string]any)
	assert.Equal(t, "SUCCESS", data["status"])
	assert.Equal(t, float64(5_000_000), data["creditedQuota"])
	assert.Equal(t, float64(1000), data["amountCents"])
	assert.Equal(t, float64(1700000500), data["paidTime"])

	// 凭据归属与调用方不一致：即使 billing 查单放行也按不存在处理，不泄露额度。
	require.NoError(t, db.Model(&model.WischoicerRechargeCredit{}).Where("order_no = ?", "ORD-42").
		Update("new_api_user_id", 43).Error)
	w = callWalletMachine(t, machineCaller, "GET", "/api/wallet/recharges/ORD-42/credit", "", GetWischoicerWalletRechargeCredit)
	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, "ORDER_NOT_FOUND", decodeWalletBody(t, w)["code"], "a foreign credit reads as the order not existing")
	assert.NotContains(t, strings.ToLower(w.Body.String()), "quota")
	require.NoError(t, db.Model(&model.WischoicerRechargeCredit{}).Where("order_no = ?", "ORD-42").
		Update("new_api_user_id", 42).Error)
	mock.order = &service.BillingRechargeOrder{OrderNo: "ORD-42", AmountCents: 1000, Currency: "CNY", Status: "SUCCESS"}

	// billing 判定订单不属于调用方：404 ORDER_NOT_FOUND，不泄露凭据是否存在。
	mock.order = nil
	for name, billingErr := range map[string]struct {
		err    *service.BillingRechargeError
		status int
		code   string
	}{
		"order owned by someone else": {&service.BillingRechargeError{HTTPStatus: http.StatusNotFound, Code: service.BillingErrOrderNotFound}, http.StatusNotFound, "ORDER_NOT_FOUND"},
		"billing unreachable":         {&service.BillingRechargeError{HTTPStatus: 0, Retryable: true}, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
		"billing rejected its token":  {&service.BillingRechargeError{HTTPStatus: http.StatusUnauthorized, Code: service.BillingErrUnauthorized}, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
		"invalid order number":        {&service.BillingRechargeError{HTTPStatus: http.StatusBadRequest, Code: service.BillingErrInvalidArgument}, http.StatusBadRequest, "INVALID_ARGUMENT"},
		// 只读查单不会出现这两个码；即便 billing 答了，也按未确认归属处理（503），不透传。
		"conflicting order":            {&service.BillingRechargeError{HTTPStatus: http.StatusConflict, Code: service.BillingErrOrderConflict}, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
		"account unavailable upstream": {&service.BillingRechargeError{HTTPStatus: http.StatusForbidden, Code: service.BillingErrCreditUserUnavailable}, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
		// #244：billing 的钱包读链在那一侧被禁用（发送槽缺失或冲突）——这里同样 503。
		"wallet read chain disabled upstream": {&service.BillingRechargeError{HTTPStatus: http.StatusServiceUnavailable, Code: "WALLET_READ_UNAVAILABLE", Retryable: true}, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
		"wallet history out of cursor secret": {&service.BillingRechargeError{HTTPStatus: http.StatusServiceUnavailable, Code: "ORDER_QUERY_UNAVAILABLE", Retryable: true}, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
		// billing client 对重定向与无法解码的成功包络给出的就是空错误码，不能原样透传成空 code。
		"billing redirected": {&service.BillingRechargeError{HTTPStatus: http.StatusFound}, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
		// HTTP 状态可重试时以它为准，不被响应体里捎带的业务码带进终态分支。
		"retryable status carrying a business code": {&service.BillingRechargeError{HTTPStatus: http.StatusServiceUnavailable, Code: service.BillingErrOrderNotFound, Retryable: true}, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
		"billing returned an undecodable body":      {&service.BillingRechargeError{HTTPStatus: http.StatusOK}, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
		"billing returned an unregistered code":     {&service.BillingRechargeError{HTTPStatus: http.StatusBadRequest, Code: "SOME_NEW_CODE"}, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE"},
	} {
		mock.err = billingErr.err
		w := callWalletMachine(t, machineCaller, "GET", "/api/wallet/recharges/ORD-42/credit", "", GetWischoicerWalletRechargeCredit)
		require.Equal(t, billingErr.status, w.Code, "%s: %s", name, w.Body.String())
		body := decodeWalletBody(t, w)
		assert.Equal(t, billingErr.code, body["code"], name)
		assert.NotContains(t, body, "data", name)
		assert.NotContains(t, strings.ToLower(w.Body.String()), "quota", name)
	}
	assert.Nil(t, legacy.lastCreateReq, "the credit endpoint must not use the retired Token A client")
	assert.Empty(t, legacy.lastGetOrderNo, "the credit endpoint must not use the retired Token A client")
	assert.Equal(t, 0, legacy.lastListUser, "the credit endpoint must not use the retired Token A client")
	assert.Zero(t, legacy.promotionCalls, "the credit endpoint must not use the retired Token A client")
}

// 兑付视图读不到用户时按不存在回应，带稳定 code。
func TestWalletSolvency_ReportsMissingUser(t *testing.T) {
	db := setupWalletMachineTestDB(t)
	require.NoError(t, db.Unscoped().Where("id = ?", 43).Delete(&model.User{}).Error)
	other := machineCaller
	other.userID = 43
	w := callWalletMachine(t, other, "GET", "/api/wallet/recharges/solvency", "", GetWischoicerWalletSolvency)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.Equal(t, "USER_NOT_FOUND", decodeWalletBody(t, w)["code"])
}

// 兑付视图：账号余额、有限额令牌正余额合计与负余额数量。
func TestWalletSolvency_ReturnsAccountView(t *testing.T) {
	db := setupWalletMachineTestDB(t)
	for _, token := range []model.Token{
		{UserId: 42, Name: "a", Key: "solvency-a-0000000000000000000000001", Status: common.TokenStatusEnabled, RemainQuota: 30},
		{UserId: 42, Name: "b", Key: "solvency-b-0000000000000000000000002", Status: common.TokenStatusEnabled, RemainQuota: -5},
		{UserId: 42, Name: "c", Key: "solvency-c-0000000000000000000000003", Status: common.TokenStatusEnabled, RemainQuota: 999, UnlimitedQuota: true},
		{UserId: 43, Name: "d", Key: "solvency-d-0000000000000000000000004", Status: common.TokenStatusEnabled, RemainQuota: 700},
	} {
		require.NoError(t, db.Create(&token).Error)
	}

	w := callWalletMachine(t, machineCaller, "GET", "/api/wallet/recharges/solvency", "", GetWischoicerWalletSolvency)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	data := decodeWalletBody(t, w)["data"].(map[string]any)
	assert.Equal(t, float64(100), data["userQuota"])
	assert.Equal(t, float64(30), data["positiveTokenQuotaSum"])
	assert.Equal(t, float64(1), data["negativeTokenCount"])
}

// 原子建 Key：Scoped PAT 除了路由声明的 api_key:write 还必须持有 api_key:reveal；
// 响应带明文 key，重复调用返回同一把。
func TestEnsureToken_ReturnsKeyOnlyWithRevealScope(t *testing.T) {
	setupWalletMachineTestDB(t)

	withoutReveal := machineCaller
	withoutReveal.scopes = []string{"api_key:write"}
	body := `{"name":"studio-a1b2c3d4-u-42","modelLimitsEnabled":true,"modelLimits":"deepseek-v4-flash-0731"}`
	w := callWalletMachine(t, withoutReveal, "POST", "/api/token/ensure", body, EnsureToken)
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	assert.Equal(t, "ACCESS_TOKEN_SCOPE_DENIED", decodeWalletBody(t, w)["code"])

	withReveal := machineCaller
	withReveal.scopes = []string{"api_key:write", "api_key:reveal"}
	w = callWalletMachine(t, withReveal, "POST", "/api/token/ensure", body, EnsureToken)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	data := decodeWalletBody(t, w)["data"].(map[string]any)
	assert.Equal(t, true, data["created"])
	assert.Equal(t, float64(42), data["userId"])
	assert.Equal(t, "studio-a1b2c3d4-u-42", data["name"])
	key := data["key"].(string)
	require.True(t, strings.HasPrefix(key, "sk-"), "the response carries a ready-to-use API key")
	assert.Len(t, key, 3+48)
	assert.Equal(t, float64(0), data["remainQuota"])
	assert.NotContains(t, w.Body.String(), "remain_quota", "machine endpoints speak camelCase")

	w = callWalletMachine(t, withReveal, "POST", "/api/token/ensure", body, EnsureToken)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	data = decodeWalletBody(t, w)["data"].(map[string]any)
	assert.Equal(t, false, data["created"])
	assert.Equal(t, key, data["key"])

	for name, bad := range map[string]string{
		"unlimited":        `{"name":"x","unlimitedQuota":true}`,
		"quota query":      `{"name":"x","allowUserQuotaQuery":true}`,
		"missing name":     `{"modelLimitsEnabled":true}`,
		"not an object":    `[]`,
		"conflicting name": `{"name":"studio-a1b2c3d4-u-42","modelLimitsEnabled":true,"modelLimits":"other-model"}`,
	} {
		w := callWalletMachine(t, withReveal, "POST", "/api/token/ensure", bad, EnsureToken)
		assert.NotEqual(t, http.StatusOK, w.Code, name)
		assert.Equal(t, false, decodeWalletBody(t, w)["success"], name)
	}
	// 浏览器会话不受 scope 限制，可以照常建自己的令牌。
	session := machineCaller
	session.pat = false
	w = callWalletMachine(t, session, "POST", "/api/token/ensure", `{"name":"from-session","modelLimitsEnabled":true,"modelLimits":"m"}`, EnsureToken)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// 幂等调额端点：成功、重放、不存在、同键异参与非法参数的状态码和稳定 code。
func TestAdjustTokenQuotaEndpoint_MapsStableCodes(t *testing.T) {
	db := setupWalletMachineTestDB(t)
	var own, other model.Token
	for _, token := range []*model.Token{
		{UserId: 42, Name: "own", Key: "adjust-own-00000000000000000000000001", Status: common.TokenStatusExhausted, RemainQuota: 0},
		{UserId: 43, Name: "other", Key: "adjust-other-000000000000000000000002", Status: common.TokenStatusEnabled, RemainQuota: 0},
	} {
		require.NoError(t, db.Create(token).Error)
	}
	require.NoError(t, db.Where("name = ?", "own").First(&own).Error)
	require.NoError(t, db.Where("name = ?", "other").First(&other).Error)
	caller := machineCaller
	caller.params = map[string]string{"id": strconv.Itoa(own.Id)}
	cases := []struct {
		name   string
		params map[string]string
		body   string
		status int
		code   string
	}{
		{"bad token id", map[string]string{"id": "abc"}, `{"delta":1,"idempotencyKey":"k"}`, http.StatusBadRequest, "INVALID_ARGUMENT"},
		{"foreign token", map[string]string{"id": strconv.Itoa(other.Id)}, `{"delta":1,"idempotencyKey":"k:1"}`, http.StatusNotFound, "TOKEN_NOT_FOUND"},
		{"unknown token", map[string]string{"id": "999999"}, `{"delta":1,"idempotencyKey":"k:2"}`, http.StatusNotFound, "TOKEN_NOT_FOUND"},
		{"zero delta", nil, `{"delta":0,"idempotencyKey":"k:3"}`, http.StatusBadRequest, "INVALID_ARGUMENT"},
		{"bad key", nil, `{"delta":1,"idempotencyKey":"has space"}`, http.StatusBadRequest, "INVALID_ARGUMENT"},
		{"missing cap guard", nil, `{"delta":1}`, http.StatusBadRequest, "INVALID_ARGUMENT"},
	}
	for _, tc := range cases {
		current := caller
		if tc.params != nil {
			current.params = tc.params
		}
		w := callWalletMachine(t, current, "POST", "/api/token/"+current.params["id"]+"/quota", tc.body, AdjustTokenQuota)
		require.Equal(t, tc.status, w.Code, "%s: %s", tc.name, w.Body.String())
		assert.Equal(t, tc.code, decodeWalletBody(t, w)["code"], tc.name)
	}

	disabled := model.Token{UserId: 42, Name: "disabled", Key: strings.Repeat("d", 40), Status: common.TokenStatusDisabled}
	require.NoError(t, db.Create(&disabled).Error)
	disabledCaller := caller
	disabledCaller.params = map[string]string{"id": strconv.Itoa(disabled.Id)}
	w := callWalletMachine(t, disabledCaller, "POST", "/api/token/"+strconv.Itoa(disabled.Id)+"/quota", `{"delta":5,"idempotencyKey":"recharge:ORD-D"}`, AdjustTokenQuota)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "TOKEN_UNAVAILABLE", decodeWalletBody(t, w)["code"], "quota must not go into a token the owner cannot use")
	var storedDisabled model.Token
	require.NoError(t, db.Where("name = ?", "disabled").First(&storedDisabled).Error)
	assert.Equal(t, 0, storedDisabled.RemainQuota)

	adjust := `{"delta":5000000,"idempotencyKey":"recharge:ORD-1"}`
	w = callWalletMachine(t, caller, "POST", "/api/token/"+strconv.Itoa(own.Id)+"/quota", adjust, AdjustTokenQuota)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	data := decodeWalletBody(t, w)["data"].(map[string]any)
	assert.Equal(t, false, data["duplicate"])
	assert.Equal(t, float64(5_000_000), data["remainQuota"])
	assert.Equal(t, float64(common.TokenStatusEnabled), data["status"])

	w = callWalletMachine(t, caller, "POST", "/api/token/"+strconv.Itoa(own.Id)+"/quota", adjust, AdjustTokenQuota)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, true, decodeWalletBody(t, w)["data"].(map[string]any)["duplicate"])

	w = callWalletMachine(t, caller, "POST", "/api/token/"+strconv.Itoa(own.Id)+"/quota", `{"delta":1,"idempotencyKey":"recharge:ORD-1"}`, AdjustTokenQuota)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "QUOTA_ADJUSTMENT_CONFLICT", decodeWalletBody(t, w)["code"])

	var stored model.Token
	require.NoError(t, db.Where("name = ?", "own").First(&stored).Error)
	assert.Equal(t, 5_000_000, stored.RemainQuota)
}

// 审计参数只记令牌 id、名称与结果，绝不出现明文 key（ASVS 5.0.0 16.2.5）。
func TestEnsureTokenAndQuotaAdjust_AuditParamsNeverContainKey(t *testing.T) {
	setupWalletMachineTestDB(t)
	reveal := machineCaller
	reveal.scopes = []string{"api_key:write", "api_key:reveal"}
	ensureBody := `{"name":"audited","modelLimitsEnabled":true,"modelLimits":"m"}`
	w, c := callWalletMachineContext(t, reveal, "POST", "/api/token/ensure", ensureBody, EnsureToken)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	data := decodeWalletBody(t, w)["data"].(map[string]any)
	key := data["key"].(string)
	params, ok := common.GetContextKeyType[model.AuditFields](c, constant.ContextKeyTokenAuditParams)
	require.True(t, ok, "token operations must leave audit params")
	assert.Equal(t, 1, params["id"])
	assert.Equal(t, "audited", params["name"])
	assert.Equal(t, true, params["created"])
	for name, value := range params {
		assert.NotContains(t, fmt.Sprint(value), key, "audit param %q must not carry the key", name)
		assert.NotContains(t, fmt.Sprint(value), strings.TrimPrefix(key, "sk-"), "audit param %q must not carry the raw key", name)
	}
	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyTokenAuditSucceeded))

	caller := machineCaller
	caller.params = map[string]string{"id": "1"}
	_, c = callWalletMachineContext(t, caller, "POST", "/api/token/1/quota", `{"delta":5,"idempotencyKey":"recharge:ORD-A"}`, AdjustTokenQuota)
	params, ok = common.GetContextKeyType[model.AuditFields](c, constant.ContextKeyTokenAuditParams)
	require.True(t, ok)
	assert.Equal(t, 5, params["delta"])
	assert.Equal(t, "recharge:ORD-A", params["idempotency_key"])
	assert.Equal(t, false, params["duplicate"])
	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyTokenAuditSucceeded))
}

// ---------------------------------------------------------------------------
// #26 PR-A 端点：幂等减额与按 token 查区间净消费
// ---------------------------------------------------------------------------

// 减额端点复用加额端点的信封与错误码，如实返回「请求量」「实际扣减量」「剩余额度」；
// clampToZero 省略时按实际可扣减额结算，clampToZero=false 要求扣满，不足返回 409。
func TestDecreaseTokenQuotaEndpoint_ClampsRejectsAndReplays(t *testing.T) {
	db := setupWalletMachineTestDB(t)
	var own, sibling, other model.Token
	for _, token := range []*model.Token{
		{UserId: 42, Name: "decrease-own", Key: "{{SECRET_9vdx1k7p}}", Status: common.TokenStatusEnabled, RemainQuota: 100},
		{UserId: 42, Name: "decrease-sibling", Key: "{{SECRET_51ak9jfx}}", Status: common.TokenStatusEnabled, RemainQuota: 100},
		{UserId: 43, Name: "decrease-other", Key: "{{SECRET_r7bgv2ce}}", Status: common.TokenStatusEnabled, RemainQuota: 100},
	} {
		require.NoError(t, db.Create(token).Error)
	}
	for name, target := range map[string]*model.Token{"decrease-own": &own, "decrease-sibling": &sibling, "decrease-other": &other} {
		require.NoError(t, db.Where("name = ?", name).First(target).Error)
	}
	caller := machineCaller
	caller.params = map[string]string{"id": strconv.Itoa(own.Id)}
	call := func(body string, params map[string]string) *httptest.ResponseRecorder {
		current := caller
		if params != nil {
			current.params = params
		}
		return callWalletMachine(t, current, "POST", "/api/token/"+current.params["id"]+"/quota", body, AdjustTokenQuota)
	}

	w := call(`{"delta":-300,"idempotencyKey":"quota:DEC-1","period":"2026-W51"}`, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	data := decodeWalletBody(t, w)["data"].(map[string]any)
	assert.Equal(t, float64(own.Id), data["tokenId"])
	assert.Equal(t, float64(-300), data["delta"])
	assert.Equal(t, float64(-100), data["appliedDelta"])
	assert.Equal(t, float64(0), data["remainQuota"])
	assert.Equal(t, float64(common.TokenStatusEnabled), data["status"], "a decrease never rewrites the token's status")
	assert.Equal(t, false, data["duplicate"])
	assert.NotContains(t, w.Body.String(), "sk-")

	// 重放返回同一笔实际扣减量，不再扣。
	w = call(`{"delta":-300,"idempotencyKey":"quota:DEC-1","period":"2026-W51"}`, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	data = decodeWalletBody(t, w)["data"].(map[string]any)
	assert.Equal(t, true, data["duplicate"])
	assert.Equal(t, float64(-100), data["appliedDelta"])
	assert.Equal(t, float64(0), data["remainQuota"])

	// 先补额度再测「不足即拒」：余额保持 50，同一把键随后可以成功扣满。
	_, err := model.AdjustTokenQuota(model.AdjustTokenQuotaRequest{
		UserID: 42, TokenID: own.Id, Delta: 50, IdempotencyKey: "quota:DEC-TOPUP", MaxRemainQuota: 1 << 40})
	require.NoError(t, err)
	w = call(`{"delta":-100,"idempotencyKey":"quota:DEC-2","clampToZero":false}`, nil)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "QUOTA_INSUFFICIENT", decodeWalletBody(t, w)["code"])
	var stored model.Token
	require.NoError(t, db.Where("id = ?", own.Id).First(&stored).Error)
	assert.Equal(t, 50, stored.RemainQuota)
	w = call(`{"delta":-50,"idempotencyKey":"quota:DEC-2","clampToZero":false}`, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, float64(-50), decodeWalletBody(t, w)["data"].(map[string]any)["appliedDelta"])

	for name, tc := range map[string]struct {
		params map[string]string
		body   string
		status int
		code   string
	}{
		"clampToZero false on add": {nil, `{"delta":1,"idempotencyKey":"k:b","clampToZero":false}`, http.StatusBadRequest, "INVALID_ARGUMENT"},
		"bad period":               {nil, `{"delta":-1,"idempotencyKey":"k:c","period":"2026 W51"}`, http.StatusBadRequest, "INVALID_ARGUMENT"},
		"period too long":          {nil, `{"delta":-1,"idempotencyKey":"k:d","period":"` + strings.Repeat("p", 65) + `"}`, http.StatusBadRequest, "INVALID_ARGUMENT"},
		"zero delta":               {nil, `{"delta":0,"idempotencyKey":"k:e"}`, http.StatusBadRequest, "INVALID_ARGUMENT"},
		"someone else's token":     {map[string]string{"id": strconv.Itoa(other.Id)}, `{"delta":-300,"idempotencyKey":"quota:DEC-1"}`, http.StatusNotFound, "TOKEN_NOT_FOUND"},
		"same key other token":     {map[string]string{"id": strconv.Itoa(sibling.Id)}, `{"delta":-300,"idempotencyKey":"quota:DEC-1"}`, http.StatusConflict, "QUOTA_ADJUSTMENT_CONFLICT"},
		"same key other amount":    {nil, `{"delta":-200,"idempotencyKey":"quota:DEC-1"}`, http.StatusConflict, "QUOTA_ADJUSTMENT_CONFLICT"},
	} {
		w := call(tc.body, tc.params)
		require.Equal(t, tc.status, w.Code, "%s: %s", name, w.Body.String())
		assert.Equal(t, tc.code, decodeWalletBody(t, w)["code"], name)
	}
	// 冲突与越权都没有动别人的余额。
	for _, name := range []string{"decrease-sibling", "decrease-other"} {
		var untouched model.Token
		require.NoError(t, db.Where("name = ?", name).First(&untouched).Error)
		assert.Equal(t, 100, untouched.RemainQuota, name)
	}
}

// 减额的审计参数带全字段、结构化日志不带明文 Key；scope 不足被拒。
func TestDecreaseTokenQuotaEndpoint_AuditAndStructuredLog(t *testing.T) {
	db := setupWalletMachineTestDB(t)
	require.NoError(t, db.Create(&model.Token{
		UserId: 42, Name: "decrease-audit", Key: "{{SECRET_c4nqz9bf}}", Status: common.TokenStatusEnabled, RemainQuota: 100,
	}).Error)
	caller := machineCaller
	caller.params = map[string]string{"id": "1"}
	capture := &bytes.Buffer{}
	common.LogWriterMu.Lock()
	original := gin.DefaultWriter
	gin.DefaultWriter = capture
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultWriter = original
		common.LogWriterMu.Unlock()
	})

	w, c := callWalletMachineContext(t, caller, "POST", "/api/token/1/quota",
		`{"delta":-30,"idempotencyKey":"quota:AUDIT","period":"2026-W51"}`, AdjustTokenQuota)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	params, ok := common.GetContextKeyType[model.AuditFields](c, constant.ContextKeyTokenAuditParams)
	require.True(t, ok)
	assert.Equal(t, 1, params["id"])
	assert.Equal(t, -30, params["delta"])
	assert.Equal(t, "quota:AUDIT", params["idempotency_key"])
	assert.Equal(t, "2026-W51", params["period"])
	assert.Equal(t, -30, params["applied_delta"])
	assert.Equal(t, 70, params["remain_quota"])
	assert.Equal(t, false, params["duplicate"])
	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyTokenAuditSucceeded))
	for name, value := range params {
		assert.NotContains(t, fmt.Sprint(value), "{{SECRET_c4nqz9bf}}", "audit param %q", name)
	}
	line := capture.String()
	assert.Contains(t, line, "token quota adjustment: ")
	assert.Contains(t, line, "token_id=1")
	assert.Contains(t, line, "user_id=42")
	assert.Contains(t, line, "delta=-30")
	assert.Contains(t, line, "applied_delta=-30")
	assert.Contains(t, line, "idempotency_key=quota:AUDIT")
	assert.Contains(t, line, "period=2026-W51")
	assert.NotContains(t, line, "{{SECRET_c4nqz9bf}}")

}

// 净消费查询：平铺信封、camelCase、区间上限与参数校验、停用/软删后仍可查、跨用户被拒。
func TestGetTokenUsageSummary_ReturnsNetConsumptionOnlyForOwnToken(t *testing.T) {
	db := setupWalletMachineTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}))
	var own, other model.Token
	for _, token := range []*model.Token{
		{UserId: 42, Name: "usage-own", Key: "{{SECRET_ht8bwp2m}}", Status: common.TokenStatusEnabled},
		{UserId: 43, Name: "usage-other", Key: "{{SECRET_vk3nd9se}}", Status: common.TokenStatusEnabled},
	} {
		require.NoError(t, db.Create(token).Error)
	}
	require.NoError(t, db.Where("name = ?", "usage-own").First(&own).Error)
	require.NoError(t, db.Where("name = ?", "usage-other").First(&other).Error)
	const start = 1_750_000_000
	for _, log := range []*model.Log{
		{UserId: 42, TokenId: own.Id, Type: model.LogTypeConsume, Quota: 100, CreatedAt: start},
		{UserId: 42, TokenId: own.Id, Type: model.LogTypeConsume, Quota: 50, CreatedAt: start + 100},
		{UserId: 42, TokenId: own.Id, Type: model.LogTypeRefund, Quota: 30, CreatedAt: start + 200},
		{UserId: 42, TokenId: own.Id, Type: model.LogTypeConsume, Quota: 999, CreatedAt: start + 8*24*60*60},
		{UserId: 43, TokenId: other.Id, Type: model.LogTypeConsume, Quota: 700, CreatedAt: start + 300},
	} {
		require.NoError(t, db.Create(log).Error)
	}
	caller := machineCaller
	caller.params = map[string]string{"id": strconv.Itoa(own.Id)}

	w := callWalletMachine(t, caller, "GET",
		fmt.Sprintf("/api/token/%d/usage-summary?startTimestamp=%d&endTimestamp=%d", own.Id, start, start+7*24*60*60),
		"", GetTokenUsageSummary)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := decodeWalletBody(t, w)
	assert.NotContains(t, body, "success")
	assert.NotContains(t, body, "data")
	assert.Equal(t, float64(own.Id), body["tokenId"])
	assert.Equal(t, float64(150), body["grossConsumedQuota"])
	assert.Equal(t, float64(30), body["refundedQuota"])
	assert.Equal(t, float64(120), body["netConsumedQuota"])
	assert.Equal(t, float64(2), body["requestCount"])
	assert.Equal(t, float64(1), body["refundCount"])
	assert.NotContains(t, w.Body.String(), "{{SECRET_ht8bwp2m}}")

	// 停用 + 软删后仍可查，数字不变。
	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", own.Id).Update("status", common.TokenStatusDisabled).Error)
	require.NoError(t, db.Delete(&own).Error)
	w = callWalletMachine(t, caller, "GET",
		fmt.Sprintf("/api/token/%d/usage-summary?startTimestamp=%d&endTimestamp=%d", own.Id, start, start+7*24*60*60),
		"", GetTokenUsageSummary)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, float64(120), decodeWalletBody(t, w)["netConsumedQuota"])

	// 参数与归属：他人令牌 / 越权调用者 / 区间上限 / 非法时间戳 / 非法 id。
	foreign := caller
	foreign.params = map[string]string{"id": strconv.Itoa(other.Id)}
	foreignUser := caller
	foreignUser.userID = 43
	goodRange := fmt.Sprintf("?startTimestamp=%d&endTimestamp=%d", start, start+7*24*60*60)
	for name, tc := range map[string]struct {
		caller walletMachineCaller
		query  string
		status int
		code   string
	}{
		"foreign token":       {foreign, goodRange, http.StatusNotFound, "TOKEN_NOT_FOUND"},
		"other user's view":   {foreignUser, goodRange, http.StatusNotFound, "TOKEN_NOT_FOUND"},
		"missing range":       {caller, "", http.StatusBadRequest, "INVALID_ARGUMENT"},
		"start after end":     {caller, fmt.Sprintf("?startTimestamp=%d&endTimestamp=%d", start+100, start), http.StatusBadRequest, "INVALID_ARGUMENT"},
		"window over 92 days": {caller, fmt.Sprintf("?startTimestamp=%d&endTimestamp=%d", start, start+93*24*60*60), http.StatusBadRequest, "INVALID_ARGUMENT"},
		"bad timestamp":       {caller, "?startTimestamp=abc&endTimestamp=1750000100", http.StatusBadRequest, "INVALID_ARGUMENT"},
	} {
		target := fmt.Sprintf("/api/token/%s/usage-summary%s", tc.caller.params["id"], tc.query)
		w := callWalletMachine(t, tc.caller, "GET", target, "", GetTokenUsageSummary)
		require.Equal(t, tc.status, w.Code, "%s: %s", name, w.Body.String())
		body := decodeWalletBody(t, w)
		assert.Equal(t, tc.code, body["code"], name)
		assert.NotContains(t, body, "success", "%s: new endpoints use the flat error body", name)
	}
	badID := caller
	badID.params = map[string]string{"id": "abc"}
	w = callWalletMachine(t, badID, "GET", "/api/token/abc/usage-summary?startTimestamp=1750000000&endTimestamp=1750000100", "", GetTokenUsageSummary)
	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Equal(t, "INVALID_ARGUMENT", decodeWalletBody(t, w)["code"])

	enabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = enabled })
	w = callWalletMachine(t, caller, "GET",
		fmt.Sprintf("/api/token/%d/usage-summary?startTimestamp=%d&endTimestamp=%d", own.Id, start, start+7*24*60*60),
		"", GetTokenUsageSummary)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	assert.Equal(t, "USAGE_LOGS_DISABLED", decodeWalletBody(t, w)["code"])
}

// 在途预占只读查询：平铺信封、camelCase、停用/软删仍可查、越权被拒、无明文 Key。
func TestGetTokenInFlight_ReturnsOnlyOwnActiveHolds(t *testing.T) {
	db := setupWalletMachineTestDB(t)
	own := model.Token{UserId: 42, Name: "hold-own", Key: "{{SECRET_p9pml54x}}", Status: common.TokenStatusEnabled}
	other := model.Token{UserId: 43, Name: "hold-other", Key: "{{SECRET_zv9cdwbd}}", Status: common.TokenStatusEnabled}
	require.NoError(t, db.Create(&own).Error)
	require.NoError(t, db.Create(&other).Error)
	for _, hold := range []*model.TokenQuotaHold{
		{HoldID: "hold:one", UserId: 42, TokenId: own.Id, Quota: 30, Source: model.TokenQuotaHoldSourceSync, Status: model.TokenQuotaHoldStatusActive, ReservedAt: 100},
		{HoldID: "hold:two", UserId: 42, TokenId: own.Id, Quota: 20, Source: model.TokenQuotaHoldSourceTask, Status: model.TokenQuotaHoldStatusActive, ReservedAt: 101},
		{HoldID: "hold:done", UserId: 42, TokenId: own.Id, Quota: 999, Source: model.TokenQuotaHoldSourceSync, Status: model.TokenQuotaHoldStatusReleased, ReservedAt: 99, ReleasedAt: 102, ReleasedBy: model.TokenQuotaHoldReleasedBySettle},
		{HoldID: "hold:foreign", UserId: 43, TokenId: other.Id, Quota: 700, Source: model.TokenQuotaHoldSourceSync, Status: model.TokenQuotaHoldStatusActive, ReservedAt: 100},
	} {
		require.NoError(t, db.Create(hold).Error)
	}
	caller := machineCaller
	caller.params = map[string]string{"id": strconv.Itoa(own.Id)}
	w := callWalletMachine(t, caller, "GET", fmt.Sprintf("/api/token/%d/in-flight", own.Id), "", GetTokenInFlight)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	body := decodeWalletBody(t, w)
	assert.NotContains(t, body, "success")
	assert.NotContains(t, body, "data")
	assert.Equal(t, float64(own.Id), body["tokenId"])
	assert.Equal(t, float64(50), body["inFlightQuota"])
	assert.Equal(t, float64(2), body["activeCount"])
	items, ok := body["items"].([]any)
	require.True(t, ok)
	require.Len(t, items, 2)
	first, ok := items[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "hold:one", first["holdId"])
	assert.Equal(t, model.TokenQuotaHoldSourceSync, first["source"])
	assert.Equal(t, float64(30), first["quota"])
	assert.Equal(t, float64(100), first["reservedAt"])
	assert.Equal(t, model.TokenQuotaHoldStatusActive, first["status"])
	assert.NotContains(t, w.Body.String(), "{{SECRET_p9pml54x}}")

	require.NoError(t, db.Model(&model.Token{}).Where("id = ?", own.Id).Update("status", common.TokenStatusDisabled).Error)
	require.NoError(t, db.Delete(&own).Error)
	w = callWalletMachine(t, caller, "GET", fmt.Sprintf("/api/token/%d/in-flight", own.Id), "", GetTokenInFlight)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, float64(50), decodeWalletBody(t, w)["inFlightQuota"])

	foreign := caller
	foreign.params = map[string]string{"id": strconv.Itoa(other.Id)}
	foreignUser := caller
	foreignUser.userID = 43
	badID := caller
	badID.params = map[string]string{"id": "abc"}
	for name, tc := range map[string]struct {
		caller walletMachineCaller
		status int
		code   string
	}{
		"foreign token":     {foreign, http.StatusNotFound, "TOKEN_NOT_FOUND"},
		"other user's view": {foreignUser, http.StatusNotFound, "TOKEN_NOT_FOUND"},
		"bad id":            {badID, http.StatusBadRequest, "INVALID_ARGUMENT"},
	} {
		w := callWalletMachine(t, tc.caller, "GET", "/api/token/"+tc.caller.params["id"]+"/in-flight", "", GetTokenInFlight)
		require.Equal(t, tc.status, w.Code, "%s: %s", name, w.Body.String())
		assert.Equal(t, tc.code, decodeWalletBody(t, w)["code"], name)
	}
	w = callWalletMachine(t, walletMachineCaller{}, "GET", "/api/token/1/in-flight", "", GetTokenInFlight)
	assert.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
}

// #99：充值记录跨产品只读互通。façade 把 billing 的真实 createTime 投影给浏览器，
// 工作台完成的充值与未支付关闭单都有时间；混合列表不标来源、不带 quota/内部字段，
// 另一产品发起的在途单没有可续付二维码，本端在途单保留 codeUrl/expireTime 续付能力。
func TestWalletList_MixedLinksProjectCreateTimeNoSourceNoCrossQR(t *testing.T) {
	mock := &mockBillingClient{listResult: &service.BillingListResult{
		Items: []service.BillingRechargeOrder{
			// 本端（API 平台）在途单：保留二维码续付。
			{OrderNo: "API-PEND", AmountCents: 5000, Currency: "CNY", Status: "PENDING_PAYMENT", CodeURL: "weixin://live", ExpireTime: 1700000900, CreateTime: 1700000000, PayAmountCents: 4500, DiscountBasisPoints: 9000},
			// 工作台完成的充值（已支付）：有真实创建/支付时间，无二维码。
			{OrderNo: "WB-PAID", AmountCents: 10000, Currency: "CNY", Status: "SUCCESS", PaidTime: 1700000500, CreateTime: 1700000100},
			// 未支付关闭单：没有 paidTime/expireTime，仍必须有真实创建时间。
			{OrderNo: "WB-CLOSED", AmountCents: 5000, Currency: "CNY", Status: "CLOSED", CreateTime: 1700000200},
		},
		NextCursor: "WB-CLOSED",
	}}
	injectMockBillingClient(t, mock)

	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", 42)
	c.Request = httptest.NewRequest("GET", "/api/wallet/recharges?cursor=01JG%2F%3D&limit=20", nil)
	ListWischoicerWalletRecharges(c)

	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, "01JG/=", mock.lastListCursor, "cursor must reach billing verbatim")
	assert.Equal(t, 20, mock.lastListLimit)

	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Items      []map[string]any `json:"items"`
			NextCursor string           `json:"nextCursor"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Data.Items, 3)
	assert.Equal(t, "WB-CLOSED", resp.Data.NextCursor)
	byNo := map[string]map[string]any{}
	for _, it := range resp.Data.Items {
		byNo[it["orderNo"].(string)] = it
	}
	assert.Equal(t, float64(1700000000), byNo["API-PEND"]["createTime"])
	assert.Equal(t, "weixin://live", byNo["API-PEND"]["codeUrl"])
	assert.Equal(t, float64(1700000100), byNo["WB-PAID"]["createTime"])
	assert.Equal(t, float64(1700000500), byNo["WB-PAID"]["paidTime"])
	assert.Equal(t, float64(1700000200), byNo["WB-CLOSED"]["createTime"])
	for no, it := range byNo {
		if no != "API-PEND" {
			assert.Nil(t, it["codeUrl"], "%s must not carry a resumable QR in API history", no)
			assert.Nil(t, it["expireTime"], "%s must not carry a QR window in API history", no)
		}
		for _, unsafe := range []string{"quota", "source", "userId", "newApiUserId", "user_id", "serviceName", "token", "paymentStatus", "creditStatus"} {
			assert.NotContains(t, it, unsafe, "%s leaked %q", no, unsafe)
		}
	}
	lower := strings.ToLower(w.Body.String())
	for _, unsafe := range []string{"quota", "source", "来源", "newapiuserid", "servicetoken", "paymentstatus"} {
		assert.NotContains(t, lower, unsafe)
	}
	assert.Equal(t, float64(4500), byNo["API-PEND"]["payAmountCents"])
}

// ---------------------------------------------------------------------------
// 统一收银台新链路 façade（#123）：POST /api/wallet/unified-recharges
//
// 门禁隔离纪律：新链路只由服务端开关（common.WischoicerUnifiedRechargeEnabled）
// 放行，金额边界按任意整数元 1..100000（common.IsUnifiedRechargeQuantityAllowed）
// 服务端权威校验；浏览器 body 绝无任何可切换链路或绕过门禁的标志。开关默认
// false 时旧六档链路行为逐字节不变，新端点不存在（fail-closed）。
// ---------------------------------------------------------------------------

// mockUnifiedBillingClient 记录新链路 façade 下发的请求，返回预设订单/错误。
type mockUnifiedBillingClient struct {
	lastCreateReq  *service.BillingUnifiedCreateOrderRequest
	lastSkuCalls   int
	lastDetailReq  string
	lastAttemptReq string
	detail         *service.BillingUnifiedOrderDetail
	attempt        *service.BillingUnifiedPaymentAttempt
	attemptCalls   int
	order          *service.BillingUnifiedOrder
	skus           *service.BillingUnifiedSkuPage
	err            error
	detailErr      error
	attemptErr     error
}

func (m *mockUnifiedBillingClient) CreateUnifiedOrder(ctx context.Context, req service.BillingUnifiedCreateOrderRequest) (*service.BillingUnifiedOrder, error) {
	m.lastCreateReq = &req
	return m.order, m.err
}

func (m *mockUnifiedBillingClient) GetUnifiedOrder(ctx context.Context, orderNo string) (*service.BillingUnifiedOrderDetail, error) {
	m.lastDetailReq = orderNo
	if m.detailErr != nil {
		return nil, m.detailErr
	}
	return m.detail, nil
}

func (m *mockUnifiedBillingClient) CreateUnifiedPaymentAttempt(ctx context.Context, orderNo string) (*service.BillingUnifiedPaymentAttempt, error) {
	m.lastAttemptReq = orderNo
	m.attemptCalls++
	if m.attemptErr != nil {
		return nil, m.attemptErr
	}
	return m.attempt, nil
}

func (m *mockUnifiedBillingClient) ListUnifiedSkus(ctx context.Context) (*service.BillingUnifiedSkuPage, error) {
	m.lastSkuCalls++
	return m.skus, nil
}

func injectMockUnifiedBillingClient(t *testing.T, m service.WischoicerUnifiedBillingClient) {
	t.Helper()
	wischoicerUnifiedBillingClientMu.Lock()
	original := wischoicerUnifiedBillingClientInstance
	wischoicerUnifiedBillingClientInstance = m
	wischoicerUnifiedBillingClientMu.Unlock()
	t.Cleanup(func() {
		wischoicerUnifiedBillingClientMu.Lock()
		wischoicerUnifiedBillingClientInstance = original
		wischoicerUnifiedBillingClientMu.Unlock()
	})
}

// setupUnifiedIdentityDB 立文件 SQLite 主库并建 wischoicer_identities 绑定（#123
// 复审 B2：owner.id 必须由本地 user_id 经该表解析为统一账号自然人 ID）：
//   - 用户 42 → u:7777777777777777（复合外部键，剥 u: 得自然人 ID 7777777777777777）；
//   - 用户 43 → 0222222222222222（旧 16 位纯 hex cloud_id，兼容原样）；
//   - 用户 44 无绑定；45 → e:...（企业键）；46 → 已撤销；47 → p:token:...（产品键）。
func setupUnifiedIdentityDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMainType, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis := common.RedisEnabled
	dbFile := filepath.Join(t.TempDir(), "wallet-unified.db")
	db, err := gorm.Open(sqlite.Open(dbFile), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.WischoicerIdentity{}))
	db.Exec("PRAGMA busy_timeout = 5000")
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	rows := []model.WischoicerIdentity{
		{CloudID: "u:7777777777777777", UserID: 42, TokenID: 1},
		{CloudID: "0222222222222222", UserID: 43, TokenID: 2},
		{CloudID: "e:3333333333333333", UserID: 45, TokenID: 3},
		{CloudID: "u:4444444444444444", UserID: 46, TokenID: 4, RevokedAt: 1700000000},
		{CloudID: "p:token:5555555555555555", UserID: 47, TokenID: 5},
	}
	for i := range rows {
		require.NoError(t, db.Create(&rows[i]).Error)
	}
	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMainType, prevLogType)
		common.RedisEnabled = prevRedis
	})
	return db
}

// enableUnifiedRecharge 模拟新链路完整就绪形态（钱包 façade 开 + 新链路开关开 +
// 策略 SKU 配置 + 身份映射库），测试结束恢复。handler 纵深守卫与路由挂载双闸
// 同构，所以 façade 开关也要一并置真。
func enableUnifiedRecharge(t *testing.T, skuID string) {
	t.Helper()
	origWallet := common.WischoicerWalletRechargeEnabled
	origEnabled := common.WischoicerUnifiedRechargeEnabled
	origSku := common.WischoicerUnifiedRechargeSkuID
	common.WischoicerWalletRechargeEnabled = true
	common.WischoicerUnifiedRechargeEnabled = true
	common.WischoicerUnifiedRechargeSkuID = skuID
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled = origWallet
		common.WischoicerUnifiedRechargeEnabled = origEnabled
		common.WischoicerUnifiedRechargeSkuID = origSku
	})
	setupUnifiedIdentityDB(t)
}

func callCreateUnified(t *testing.T, userID int, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", userID)
	c.Request = httptest.NewRequest("POST", "/api/wallet/unified-recharges", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	CreateWischoicerWalletUnifiedRecharge(c)
	return w
}

// 开关默认 false：新端点 fail-closed（404），下游零调用；同一时刻旧链路六档门禁
// 照常拦截非档位金额（¥30）——这就是「关闭开关回退 legacy」的完整语义。
func TestWalletUnifiedCreate_FlagDisabledFailsClosed(t *testing.T) {
	require.False(t, common.WischoicerUnifiedRechargeEnabled, "default must be off")
	mock := &mockUnifiedBillingClient{order: &service.BillingUnifiedOrder{OrderNo: "U1"}}
	mockLegacy := &mockBillingClient{order: &service.BillingRechargeOrder{OrderNo: "L1"}}
	injectMockUnifiedBillingClient(t, mock)
	injectMockBillingClient(t, mockLegacy)

	w := callCreateUnified(t, 42, `{"amountCents":23000}`)
	require.Equal(t, 404, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"code":"NOT_FOUND"`, "flat WAC error body with stable code")
	assert.Nil(t, mock.lastCreateReq, "disabled flag must never reach billing")

	// legacy 六档门禁不受新链路任何代码路径影响：¥30（非档位）仍被旧 handler 拒。
	wLegacy := callCreate(t, 42, `{"amountCents":3000}`)
	assert.Equal(t, 400, wLegacy.Code, "legacy six-tier gate must keep rejecting non-tier amounts")
	assert.Nil(t, mockLegacy.lastCreateReq)
}

// handler 纵深防御：即便被误挂载，开关关闭时 handler 自身也拒绝（路由层开关之外
// 的第二道闸）。
func TestWalletUnifiedCreate_HandlerGuardRejectsWhenFlagOff(t *testing.T) {
	mock := &mockUnifiedBillingClient{}
	injectMockUnifiedBillingClient(t, mock)
	w := callCreateUnified(t, 42, `{"amountCents":23000}`)
	assert.Equal(t, 404, w.Code)
	assert.Nil(t, mock.lastCreateReq)
}

// 新链路放行任意整数元 1..100000：¥1、¥230（quantity=230 规格用例）、¥30000、
// 上界 ¥100000 全部建单成功（201 + 平铺资源对象）；非整元（¥123.45）、¥0.5、0、
// 负数、超上界（含整元 ¥100001=10000100 分）一律 400 且绝不触达下游。金额换算
// quantity = amountCents/100 由服务端完成。
func TestWalletUnifiedCreate_ArbitraryIntegerYuanPasses(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{}
	injectMockUnifiedBillingClient(t, mock)

	allowed := []struct {
		amountCents int64
		quantity    int64
	}{
		{100, 1},           // ¥1（legacy 六档外的新能力）
		{23000, 230},       // ¥230 规格用例
		{30000, 300},       // ¥300（legacy 六档外）
		{10000000, 100000}, // 上界 ¥100000
	}
	for _, tc := range allowed {
		mock.order = &service.BillingUnifiedOrder{OrderNo: "U-OK", SkuID: "sku-quota-topup", Quantity: uint32(tc.quantity), Currency: "CNY", AmountCents: uint64(tc.amountCents), PayAmountCents: uint64(tc.amountCents), PaymentStatus: "UNPAID", AggregateStatus: "PENDING_PAY"}
		w := callCreateUnified(t, 42, `{"amountCents":`+strconv.FormatInt(tc.amountCents, 10)+`}`)
		require.Equal(t, 201, w.Code, "amount %d should pass unified gate", tc.amountCents)
		// WAC-302 平铺成功响应：201 直接返回订单资源对象，无 success/data 信封。
		assert.Contains(t, w.Body.String(), `"orderNo":"U-OK"`, "flat resource object body")
		assert.NotContains(t, w.Body.String(), `"success"`, "new endpoint must not use the legacy envelope")
		require.NotNil(t, mock.lastCreateReq, "amount %d must reach billing", tc.amountCents)
		assert.Equal(t, tc.quantity, mock.lastCreateReq.Quantity, "quantity must be amountCents/100")
		assert.Equal(t, "7777777777777777", mock.lastCreateReq.Owner.ID, "owner.id is the natural person ID")
		assert.Equal(t, "7777777777777777", mock.lastCreateReq.OperatorUserID, "operatorUserId is the natural person ID")
		mock.lastCreateReq = nil
	}

	// 含整元超上界 ¥100001=10000100 分（#123 复审 A-5：钉住上界而非仅靠 %100 拒）。
	rejected := []int64{0, 50, 1050, 12345, 9990, -100, 10000001, 10000100, 10000010}
	for _, amt := range rejected {
		w := callCreateUnified(t, 42, `{"amountCents":`+strconv.FormatInt(amt, 10)+`}`)
		assert.Equal(t, 400, w.Code, "amount %d must be rejected", amt)
		assert.Contains(t, w.Body.String(), `"code":"INVALID_ARGUMENT"`, "flat error body with stable code")
		assert.Nil(t, mock.lastCreateReq, "rejected amount %d must not reach billing", amt)
	}
}

// 身份与策略全部服务端派生：SkuID 来自服务端配置（body 里的 skuId 被忽略）、
// owner 恒为 {USER, 统一账号自然人 ID}（由 context user_id 经 wischoicer_identities
// 解析，绝不是本地 id 42）、operatorUserId 同一自然人 ID、sourceOrderId 与
// clientRequestId 同值（幂等键一致重试）、body 伪造 newApiUserId/user_id 绝不影响归属。
func TestWalletUnifiedCreate_ServerDerivedFieldsOnly(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{order: &service.BillingUnifiedOrder{OrderNo: "U1", Currency: "CNY", AmountCents: 23000, PayAmountCents: 23000, PaymentStatus: "UNPAID", AggregateStatus: "PENDING_PAY"}}
	injectMockUnifiedBillingClient(t, mock)

	w := callCreateUnified(t, 42, `{"amountCents":23000,"clientRequestId":"crid-1","skuId":"evil-sku","sourceOrderId":"evil-src","owner":{"type":"ORGANIZATION","id":"999"},"operatorUserId":"evil-operator","newApiUserId":999}`)
	require.Equal(t, 201, w.Code, w.Body.String())
	require.NotNil(t, mock.lastCreateReq)
	assert.Equal(t, "sku-quota-topup", mock.lastCreateReq.SkuID, "skuId must come from server config, never body")
	assert.Equal(t, int64(230), mock.lastCreateReq.Quantity)
	assert.Equal(t, "crid-1", mock.lastCreateReq.ClientRequestID)
	assert.Equal(t, "crid-1", mock.lastCreateReq.SourceOrderID, "sourceOrderId is derived from clientRequestId")
	assert.Equal(t, "USER", mock.lastCreateReq.Owner.Type, "owner type is fixed to USER")
	assert.Equal(t, "7777777777777777", mock.lastCreateReq.Owner.ID, "owner id must be the wischoicer natural person ID resolved from context")
	assert.NotEqual(t, "42", mock.lastCreateReq.Owner.ID, "local wallet id must never be used as owner.id")
	assert.Equal(t, "7777777777777777", mock.lastCreateReq.OperatorUserID, "operatorUserId is the same natural person ID, never body")
}

// 身份域解析（#123 复审 B2/R1）：owner.id/operatorUserId 是统一账号自然人 ID，
// 不是 new-api 本地钱包 ID；旧 16 位纯 hex cloud_id 兼容；无绑定/撤销/企业键/
// 产品键一律 fail-closed 409 WALLET_MAPPING_NOT_FOUND 且不触达 billing。
func TestWalletUnifiedCreate_IdentityMappingDomain(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{order: &service.BillingUnifiedOrder{OrderNo: "U-ID", Currency: "CNY", AmountCents: 100, PayAmountCents: 100, PaymentStatus: "UNPAID", AggregateStatus: "PENDING_PAY"}}
	injectMockUnifiedBillingClient(t, mock)

	// 用户 42：u: 复合外部键 → 剥前缀。
	w := callCreateUnified(t, 42, `{"amountCents":100}`)
	require.Equal(t, 201, w.Code, w.Body.String())
	require.NotNil(t, mock.lastCreateReq)
	assert.Equal(t, "7777777777777777", mock.lastCreateReq.Owner.ID, "owner.id must be the wischoicer natural person ID, never the local wallet id")
	assert.NotEqual(t, "42", mock.lastCreateReq.Owner.ID)
	assert.Equal(t, "7777777777777777", mock.lastCreateReq.OperatorUserID, "operatorUserId is the same natural person ID")
	mock.lastCreateReq = nil

	// 用户 43：旧 16 位纯 hex cloud_id 兼容原样。
	w = callCreateUnified(t, 43, `{"amountCents":100}`)
	require.Equal(t, 201, w.Code, w.Body.String())
	require.NotNil(t, mock.lastCreateReq)
	assert.Equal(t, "0222222222222222", mock.lastCreateReq.Owner.ID)
	assert.Equal(t, "0222222222222222", mock.lastCreateReq.OperatorUserID)
	mock.lastCreateReq = nil

	// 44 无绑定 / 45 企业键 / 46 已撤销 / 47 产品键：fail-closed 409，绝不触达 billing。
	for _, uid := range []int{44, 45, 46, 47} {
		w := callCreateUnified(t, uid, `{"amountCents":100}`)
		require.Equal(t, 409, w.Code, "user %d: %s", uid, w.Body.String())
		assert.Contains(t, w.Body.String(), `"code":"WALLET_MAPPING_NOT_FOUND"`)
		assert.Nil(t, mock.lastCreateReq, "user %d must never reach billing", uid)
	}
}

// 新链路安全投影：响应是 201 + WAC 平铺资源对象（无 success/data 信封），只含安全
// 字段：status 统一投影 aggregateStatus（#116 口径，新链真实枚举 PENDING_PAY 等）、
// 回显 clientRequestId、expireTime/createdAt 按 RFC 3339 换算 Unix 秒；绝不出现
// quota/token/billing/内部记账字样。
func TestWalletUnifiedCreate_ProjectsOnlySafeFields(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	credit := uint64(11500)
	mock := &mockUnifiedBillingClient{order: &service.BillingUnifiedOrder{
		OrderNo: "U-ORDER", SkuID: "sku-quota-topup", Quantity: 230, Currency: "CNY",
		AmountCents: 23000, PayAmountCents: 23000, CreditAmount: &credit,
		// 真实枚举：paymentStatus=UNPAID 与 aggregateStatus=PENDING_PAY 不同值，确保
		// 投影取 aggregateStatus（不是 paymentStatus）。
		PaymentStatus: "UNPAID", AggregateStatus: "PENDING_PAY",
		ExpireTime: "2026-12-23T05:00:00Z", CreatedAt: "2026-12-23T04:30:00Z",
	}}
	injectMockUnifiedBillingClient(t, mock)

	w := callCreateUnified(t, 42, `{"amountCents":23000,"clientRequestId":"crid-echo"}`)
	require.Equal(t, 201, w.Code, w.Body.String())

	var resp struct {
		OrderNo         string `json:"orderNo"`
		ClientRequestID string `json:"clientRequestId"`
		AmountCents     int64  `json:"amountCents"`
		Currency        string `json:"currency"`
		Status          string `json:"status"`
		ExpireTime      int64  `json:"expireTime"`
		CreateTime      int64  `json:"createTime"`
		PayAmountCents  uint64 `json:"payAmountCents"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "U-ORDER", resp.OrderNo)
	assert.Equal(t, "crid-echo", resp.ClientRequestID, "clientRequestId is echoed for retries")
	assert.Equal(t, int64(23000), resp.AmountCents)
	assert.Equal(t, "CNY", resp.Currency)
	assert.Equal(t, "PENDING_PAY", resp.Status, "status projects aggregateStatus (not paymentStatus)")
	assert.Equal(t, int64(1798002000), resp.ExpireTime, "RFC3339 expireTime converts to Unix seconds")
	assert.Equal(t, int64(1798000200), resp.CreateTime, "RFC3339 createdAt converts to Unix seconds")
	assert.Equal(t, uint64(23000), resp.PayAmountCents)
	assert.NotContains(t, w.Body.String(), `"success"`, "new endpoint must not use the legacy envelope")

	lower := strings.ToLower(w.Body.String())
	assert.NotContains(t, lower, "quota")
	assert.NotContains(t, lower, "token")
	assert.NotContains(t, lower, "billing")
	assert.NotContains(t, lower, "creditamount", "credit bookkeeping stays internal")
}

// 开关开启但服务端策略 SKU 未配置：fail-closed 503，绝不猜 SKU、绝不触达下游。
func TestWalletUnifiedCreate_SkuNotConfiguredFailsClosed(t *testing.T) {
	enableUnifiedRecharge(t, "")
	mock := &mockUnifiedBillingClient{}
	injectMockUnifiedBillingClient(t, mock)

	w := callCreateUnified(t, 42, `{"amountCents":23000}`)
	require.Equal(t, 503, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"code":"SERVICE_UNAVAILABLE"`)
	assert.Nil(t, mock.lastCreateReq)
}

// 新链路错误映射（#123 复审 I1 / A-3）：billing PR #26 mapPayOrderError 真实线码
// → unified 专用映射表 → WAC 平铺错误体。未映射/legacy 幻码（ORDER_NOT_FOUND、
// QUOTA_CAPACITY_EXCEEDED、CREDIT_USER_UNAVAILABLE、FULFILLMENT_NOT_ADMITTED）
// 绝不出现；create 无 JSON 体 404 归 503 而绝不是 404 ORDER_NOT_FOUND；上下文
// 取消/超时 503（非 500 unexpected）；非 billing 错误 500 INTERNAL_ERROR。
func TestWalletUnifiedCreate_BillingErrorMapping(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "invalid_argument_400", err: &service.BillingRechargeError{HTTPStatus: 400, Code: service.BillingErrInvalidArgument}, wantStatus: 400, wantCode: "INVALID_ARGUMENT"},
		{name: "owner_type_unsupported_400", err: &service.BillingRechargeError{HTTPStatus: 400, Code: service.BillingErrOwnerTypeUnsupported}, wantStatus: 400, wantCode: "OWNER_TYPE_UNSUPPORTED"},
		{name: "price_override_forbidden_400", err: &service.BillingRechargeError{HTTPStatus: 400, Code: service.BillingErrPriceOverrideForbidden}, wantStatus: 400, wantCode: "PRICE_OVERRIDE_FORBIDDEN"},
		{name: "benefit_override_forbidden_400", err: &service.BillingRechargeError{HTTPStatus: 400, Code: service.BillingErrBenefitOverrideForbidden}, wantStatus: 400, wantCode: "BENEFIT_OVERRIDE_FORBIDDEN"},
		{name: "wallet_override_forbidden_400", err: &service.BillingRechargeError{HTTPStatus: 400, Code: service.BillingErrWalletOverrideForbidden}, wantStatus: 400, wantCode: "WALLET_OVERRIDE_FORBIDDEN"},
		{name: "business_order_conflict_409", err: &service.BillingRechargeError{HTTPStatus: 409, Code: service.BillingErrBusinessOrderConflict}, wantStatus: 409, wantCode: "ORDER_CONFLICT"},
		{name: "wallet_mapping_not_found_409", err: &service.BillingRechargeError{HTTPStatus: 409, Code: service.BillingErrWalletMappingNotFound}, wantStatus: 409, wantCode: "WALLET_MAPPING_NOT_FOUND"},
		{name: "price_version_changed_409", err: &service.BillingRechargeError{HTTPStatus: 409, Code: service.BillingErrPriceVersionChanged}, wantStatus: 409, wantCode: "PRICE_VERSION_CHANGED"},
		{name: "price_not_available_503_price_unavailable", err: &service.BillingRechargeError{HTTPStatus: 409, Code: service.BillingErrPriceNotAvailable}, wantStatus: 503, wantCode: "PRICE_UNAVAILABLE"},
		{name: "product_not_enabled_503", err: &service.BillingRechargeError{HTTPStatus: 409, Code: service.BillingErrProductNotEnabled}, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "product_token_mismatch_503", err: &service.BillingRechargeError{HTTPStatus: 403, Code: service.BillingErrProductTokenMismatch}, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "mapping_unavailable_503", err: &service.BillingRechargeError{HTTPStatus: 503, Code: service.BillingErrMappingUnavailable}, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "price_hash_mismatch_503", err: &service.BillingRechargeError{HTTPStatus: 500, Code: service.BillingErrPriceHashMismatch}, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "internal_error_503", err: &service.BillingRechargeError{HTTPStatus: 500, Code: service.BillingErrInternalError}, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "unauthorized_503", err: &service.BillingRechargeError{HTTPStatus: 401, Code: service.BillingErrUnauthorized}, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "transport_retryable_503", err: &service.BillingRechargeError{Retryable: true}, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "plain_404_unmounted_503_not_order_not_found", err: &service.BillingRechargeError{HTTPStatus: 404}, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "unknown_code_503", err: &service.BillingRechargeError{HTTPStatus: 500, Code: "SOME_NEW_CODE"}, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "context_canceled_503", err: context.Canceled, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "context_deadline_503", err: context.DeadlineExceeded, wantStatus: 503, wantCode: "SERVICE_UNAVAILABLE"},
		{name: "non_billing_error_500_internal", err: errors.New("boom"), wantStatus: 500, wantCode: "INTERNAL_ERROR"},
	}
	tableCodes := map[string]bool{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &mockUnifiedBillingClient{err: tc.err}
			injectMockUnifiedBillingClient(t, mock)
			w := callCreateUnified(t, 42, `{"amountCents":23000}`)
			require.Equal(t, tc.wantStatus, w.Code, w.Body.String())
			body := w.Body.String()
			assert.Contains(t, body, `"code":"`+tc.wantCode+`"`, "stable client-facing code expected")
			// 未映射 billing 码、legacy 幻码与未知码绝不出现。
			for _, leaked := range []string{"PRICE_NOT_AVAILABLE", "PRODUCT_NOT_ENABLED", "PRODUCT_TOKEN_MISMATCH",
				"MAPPING_UNAVAILABLE", "PRICE_HASH_MISMATCH", "BUSINESS_ORDER_CONFLICT",
				"ORDER_NOT_FOUND", "QUOTA_CAPACITY_EXCEEDED", "CREDIT_USER_UNAVAILABLE",
				"FULFILLMENT_NOT_ADMITTED", "SOME_NEW_CODE"} {
				assert.NotContains(t, body, leaked, "internal/legacy code %q must never leak", leaked)
			}
			assert.NotContains(t, body, `"code":"UNAUTHORIZED"`, "downstream auth failure must not surface as UNAUTHORIZED")
			if tc.err == nil {
				return
			}
			var berr *service.BillingRechargeError
			if errors.As(tc.err, &berr) && berr.Code != "" {
				tableCodes[berr.Code] = true
			}
		})
	}
	// 映射表全覆盖：walletUnifiedBillingErrorTable 的每个真实 wire 码都必须有用例钉住。
	for code := range walletUnifiedBillingErrorTable {
		assert.True(t, tableCodes[code], "billing wire code %s must have a mapping test case", code)
	}
}

// clientRequestId 缺省时由 façade 生成并回显（浏览器重试带同一值）；sourceOrderId
// 与其同值（同一意图一个业务单）。
func TestWalletUnifiedCreate_ClientRequestIDGeneratedWhenAbsent(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{order: &service.BillingUnifiedOrder{OrderNo: "U1", Currency: "CNY", PaymentStatus: "UNPAID", AggregateStatus: "PENDING_PAY"}}
	injectMockUnifiedBillingClient(t, mock)

	w := callCreateUnified(t, 42, `{"amountCents":23000}`)
	require.Equal(t, 201, w.Code, w.Body.String())
	require.NotNil(t, mock.lastCreateReq)
	assert.NotEmpty(t, mock.lastCreateReq.ClientRequestID)
	assert.LessOrEqual(t, len(mock.lastCreateReq.ClientRequestID), 64)
	assert.Equal(t, mock.lastCreateReq.ClientRequestID, mock.lastCreateReq.SourceOrderID)
	var resp struct {
		ClientRequestID string `json:"clientRequestId"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, mock.lastCreateReq.ClientRequestID, resp.ClientRequestID, "server-generated clientRequestId must be echoed for retries")
}

// façade 前提缺失（Token A/基址未配置）但新链路开关开着：纵深守卫同样 404——
// 与路由挂载双闸同构，钉住守卫的 wallet 分支。
func TestWalletUnifiedCreate_WalletFacadeOffFailsClosed(t *testing.T) {
	origWallet := common.WischoicerWalletRechargeEnabled
	origUnified := common.WischoicerUnifiedRechargeEnabled
	origSku := common.WischoicerUnifiedRechargeSkuID
	common.WischoicerWalletRechargeEnabled = false
	common.WischoicerUnifiedRechargeEnabled = true
	common.WischoicerUnifiedRechargeSkuID = "sku-quota-topup"
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled = origWallet
		common.WischoicerUnifiedRechargeEnabled = origUnified
		common.WischoicerUnifiedRechargeSkuID = origSku
	})
	mock := &mockUnifiedBillingClient{}
	injectMockUnifiedBillingClient(t, mock)

	w := callCreateUnified(t, 42, `{"amountCents":23000}`)
	require.Equal(t, 404, w.Code, w.Body.String())
	assert.Nil(t, mock.lastCreateReq, "façade off must never reach billing even with the flag on")
}

// 新链路开关关闭但钱包 façade 就绪（= 生产回退 legacy 的运行形态）：纵深守卫
// 同样 404——钉住守卫的 unified 分支。
func TestWalletUnifiedCreate_FlagOffFacadeOnFailsClosed(t *testing.T) {
	origWallet := common.WischoicerWalletRechargeEnabled
	origUnified := common.WischoicerUnifiedRechargeEnabled
	origSku := common.WischoicerUnifiedRechargeSkuID
	common.WischoicerWalletRechargeEnabled = true
	common.WischoicerUnifiedRechargeEnabled = false
	common.WischoicerUnifiedRechargeSkuID = "sku-quota-topup"
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled = origWallet
		common.WischoicerUnifiedRechargeEnabled = origUnified
		common.WischoicerUnifiedRechargeSkuID = origSku
	})
	mock := &mockUnifiedBillingClient{}
	injectMockUnifiedBillingClient(t, mock)

	w := callCreateUnified(t, 42, `{"amountCents":23000}`)
	require.Equal(t, 404, w.Code, w.Body.String())
	assert.Nil(t, mock.lastCreateReq, "flag off (rollback posture) must never reach billing")
}

// ---------------------------------------------------------------------------
// 跨仓契约夹具（#123 复审 A-1：B1/B2 根因是 new-api 请求体/身份域没有对齐 billing
// 真实 createRequestKeys/validateShape 的测试）。真源：Wischoicer-Xian/
// wischoicer-billing PR #26 head a7998280 — internal/api/handler/internal_payorders.go
// （createRequestKeys / priceOverrideKeys / benefitOverrideKeys / walletOverrideKeys
// / extractCreateInput）与 internal/logic/payorder/create.go（validateShape 必填、
// 长度上限、quantityLiteralPattern）。下面镜像其允许键、禁止键、必填与长度约束，
// 对 new-api 真实 handler 经生产 client 发出的 HTTP 请求字节做同构校验。
// ---------------------------------------------------------------------------

var billingContractCreateRequestKeys = map[string]struct{}{
	"skuId": {}, "quantity": {}, "sourceOrderId": {}, "clientRequestId": {},
	"businessBatchId": {}, "owner": {}, "operatorUserId": {},
	"expectedPriceVersionId": {}, "productId": {},
}

var billingContractPriceOverrideKeys = map[string]struct{}{
	"amount": {}, "amountCents": {}, "amount_cents": {},
	"payAmount": {}, "payAmountCents": {}, "pay_amount_cents": {},
	"price": {}, "unitPrice": {}, "unitPriceCents": {}, "unit_price_cents": {},
	"listPrice": {}, "listPriceCents": {}, "list_price_cents": {},
	"discount": {}, "discountRate": {}, "discount_rate": {},
	"quota": {},
}

var billingContractBenefitOverrideKeys = map[string]struct{}{
	"benefit": {}, "benefitSpec": {}, "benefit_spec": {},
	"level": {}, "durationDays": {}, "duration_days": {},
	"credit": {}, "creditAmount": {}, "credit_amount": {},
	"baseQuotaPerStep": {}, "base_quota_per_step": {},
	"bonusQuotaPerStep": {}, "bonus_quota_per_step": {},
}

var billingContractWalletOverrideKeys = map[string]struct{}{
	"newApiUserId": {}, "new_api_user_id": {}, "targetNewApiUserId": {},
	"wallet": {}, "walletMappingRef": {},
}

// billingContractNaturalPersonIDPattern 是统一账号自然人 ID 形态（契约 §3：user#62
// User.id String(16)；wischoicer_identities 自然人形态 u:<16hex> / 旧 16hex）。
var billingContractNaturalPersonIDPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)

// billingContractString 镜像 billing rawString + validateShape 的单字段校验。
func billingContractString(t *testing.T, raw map[string]json.RawMessage, key string, required bool, maxLen int) string {
	t.Helper()
	v, ok := raw[key]
	if !ok || len(v) == 0 {
		if required {
			t.Errorf("billing contract: %s is required", key)
		}
		return ""
	}
	var s string
	require.NoError(t, common.Unmarshal(v, &s), "billing contract: %s must be a JSON string", key)
	if required && s == "" {
		t.Errorf("billing contract: %s must be non-empty", key)
	}
	if len(s) > maxLen {
		t.Errorf("billing contract: %s exceeds %d chars", key, maxLen)
	}
	return s
}

// validateBillingCreateContract 对捕获的真实请求字节执行 billing PR #26
// extractCreateInput + validateShape 的同构校验（失败用 t.Errorf 汇总报告）。
func validateBillingCreateContract(t *testing.T, body []byte) {
	t.Helper()
	var raw map[string]json.RawMessage
	require.NoError(t, common.Unmarshal(body, &raw), "billing contract: body must be one JSON object")
	// 扫描顺序同 billing：价格覆盖 → 权益覆盖 → 钱包覆盖 → createRequestKeys。
	for k := range raw {
		if _, bad := billingContractPriceOverrideKeys[k]; bad {
			t.Errorf("billing contract: price/amount override key %q must never be sent", k)
		}
		if _, bad := billingContractBenefitOverrideKeys[k]; bad {
			t.Errorf("billing contract: benefit override key %q must never be sent", k)
		}
		if _, bad := billingContractWalletOverrideKeys[k]; bad {
			t.Errorf("billing contract: wallet override key %q must never be sent", k)
		}
		if _, ok := billingContractCreateRequestKeys[k]; !ok {
			t.Errorf("billing contract: unknown body key %q (not in createRequestKeys)", k)
		}
	}
	billingContractString(t, raw, "skuId", true, 64)
	billingContractString(t, raw, "sourceOrderId", true, 64)
	billingContractString(t, raw, "clientRequestId", true, 64)
	operatorUserID := billingContractString(t, raw, "operatorUserId", true, 64)

	// owner: object with exactly {type,id} strings (type<=16, id<=64).
	ownerRaw, ok := raw["owner"]
	require.True(t, ok && len(ownerRaw) > 0, "billing contract: owner is required")
	var owner map[string]json.RawMessage
	require.NoError(t, common.Unmarshal(ownerRaw, &owner), "billing contract: owner must be a JSON object {type,id}")
	for k := range owner {
		if k != "type" && k != "id" {
			t.Errorf("billing contract: owner.%s is not a known field", k)
		}
	}
	ownerType := billingContractString(t, owner, "type", true, 16)
	ownerID := billingContractString(t, owner, "id", true, 64)

	// quantity: JSON integer literal >= 1 (billing parseQuantityLiteral).
	qRaw, ok := raw["quantity"]
	require.True(t, ok && len(qRaw) > 0, "billing contract: quantity is required")
	assert.Regexp(t, regexp.MustCompile(`^[0-9]+$`), string(qRaw), "billing contract: quantity must be a positive integer literal")
	var qty int64
	require.NoError(t, json.Unmarshal(qRaw, &qty))
	assert.GreaterOrEqual(t, qty, int64(1))

	// 身份域（契约 §3 / 复审 B2）：owner.id 与 operatorUserId 必须是自然人 ID（16 hex），
	// 且钱包 façade 登录即本人 → operatorUserId == owner.id。
	assert.Equal(t, "USER", ownerType, "wallet façade owner.type is USER")
	assert.Regexp(t, billingContractNaturalPersonIDPattern, ownerID, "owner.id must be a wischoicer natural person ID (not a local wallet id)")
	assert.Regexp(t, billingContractNaturalPersonIDPattern, operatorUserID, "operatorUserId must be a wischoicer natural person ID")
	assert.Equal(t, ownerID, operatorUserID, "wallet façade is self-operated: operator is the owner natural person")
}

// TestWalletUnifiedCreate_CrossRepoBillingCreateContract 把 new-api 真实 handler
// 经生产 client（NewWischoicerUnifiedBillingClient）发出的 HTTP 请求字节交给跨仓
// 契约夹具校验：补 operatorUserId、owner.id 自然人域、无覆盖键、字段/长度/类型
// 全部对齐 billing PR #26（#123 复审 A-1/A-2）。
func TestWalletUnifiedCreate_CrossRepoBillingCreateContract(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")

	origBaseURL, origToken, origTimeout := common.WischoicerBillingBaseURL, common.NewApiToBillingServiceToken, common.WischoicerBillingClientTimeoutSeconds
	t.Cleanup(func() {
		common.WischoicerBillingBaseURL = origBaseURL
		common.NewApiToBillingServiceToken = origToken
		common.WischoicerBillingClientTimeoutSeconds = origTimeout
	})

	var gotBody []byte
	var gotPath, gotMethod, gotToken, gotContentType string
	fakeBilling := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		gotToken = r.Header.Get("X-Internal-Service-Token")
		gotContentType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK) // billing 内部建单成功返回 200（对客 façade 转 201）
		_, _ = w.Write([]byte(`{"orderNo":"2A7B9C00000000000000","skuId":"sku-quota-topup","quantity":230,"currency":"CNY","amountCents":23000,"payAmountCents":23000,"creditAmount":11500,"paymentStatus":"UNPAID","aggregateStatus":"PENDING_PAY","expireTime":"2026-12-23T05:00:00Z","createdAt":"2026-12-23T04:30:00Z"}`))
	}))
	defer fakeBilling.Close()

	common.WischoicerBillingBaseURL = fakeBilling.URL
	common.NewApiToBillingServiceToken = "token-A-contract"
	common.WischoicerBillingClientTimeoutSeconds = 2
	injectMockUnifiedBillingClient(t, service.NewWischoicerUnifiedBillingClient())

	w := callCreateUnified(t, 42, `{"amountCents":23000,"clientRequestId":"crid-contract"}`)
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())

	assert.Equal(t, "/internal/billing/orders", gotPath)
	assert.Equal(t, http.MethodPost, gotMethod)
	assert.Equal(t, "token-A-contract", gotToken, "X-Internal-Service-Token must carry Token A from config")
	assert.Equal(t, "application/json", gotContentType)

	validateBillingCreateContract(t, gotBody)
	assert.JSONEq(t,
		`{"skuId":"sku-quota-topup","quantity":230,"sourceOrderId":"crid-contract","clientRequestId":"crid-contract","owner":{"type":"USER","id":"7777777777777777"},"operatorUserId":"7777777777777777"}`,
		string(gotBody), "captured wire body must match the billing PR #26 contract exactly")
}

// ---------------------------------------------------------------------------
// #125 统一收银台查单（GET）与首取码/换码（POST payment-attempts）
// ---------------------------------------------------------------------------

const testUnifiedNaturalPersonID = "7777777777777777" // 用户 42 经身份夹具解析的自然人 ID

func callUnifiedGet(t *testing.T, userID int, orderNo string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", userID)
	c.Request = httptest.NewRequest("GET", "/api/wallet/unified-recharges/"+orderNo, nil)
	c.Params = gin.Params{{Key: "orderNo", Value: orderNo}}
	GetWischoicerWalletUnifiedRecharge(c)
	return w
}

func callUnifiedAttempt(t *testing.T, userID int, orderNo string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", userID)
	c.Request = httptest.NewRequest("POST", "/api/wallet/unified-recharges/"+orderNo+"/payment-attempts", nil)
	c.Params = gin.Params{{Key: "orderNo", Value: orderNo}}
	CreateWischoicerUnifiedPaymentAttempt(c)
	return w
}

// testUnifiedOrderDetail 的 AggregateStatus 用非首枚举值（#125 R1 G11：与常量
// 相同的夹具值会让「投影写死 PENDING_PAY」的变异存活）。
//
// GH#244 / WIS-1081：夹具带齐 billing canonical detail 的订单形态三字段
// （wire 值逐字：QUOTA_TOPUP / token / PAY_ORDER）——缺了它们，取码闸会把每一张
// 单都当「非充值单」拒掉，其余用例全数假红。
func testUnifiedOrderDetail(ownerID string) *service.BillingUnifiedOrderDetail {
	return &service.BillingUnifiedOrderDetail{
		OrderNo:         "2A7B9C00000000000000",
		OrderType:       service.BillingUnifiedOrderTypeQuotaTopup,
		ProductID:       service.BillingUnifiedWalletProductID,
		Source:          service.BillingUnifiedOrderSourcePayOrder,
		OwnerID:         ownerID,
		OwnerType:       "USER",
		Currency:        "CNY",
		AmountCents:     23000,
		PayAmountCents:  23000,
		AggregateStatus: "PAYMENT_SUCCESS_FULFILLING",
		ExpireTime:      "2026-12-23T05:00:00Z",
		CreatedAt:       "2026-12-23T04:30:00Z",
	}
}

// 查单投影：owner 本人 200，拿到冻结安全字段（status=aggregateStatus、时间 Unix
// 秒、人民币分）；ownerId/ownerType 等服务端归属字段绝不出境；clientRequestId
// 形状稳定（billing canonical 查单契约无此字段，恒空串）。
func TestWalletUnifiedGet_ProjectsSafeFieldsForOwner(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{detail: testUnifiedOrderDetail(testUnifiedNaturalPersonID)}
	injectMockUnifiedBillingClient(t, mock)

	w := callUnifiedGet(t, 42, "2A7B9C00000000000000")
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Equal(t, "2A7B9C00000000000000", mock.lastDetailReq, "façade must query the path orderNo")
	var body map[string]any
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "2A7B9C00000000000000", body["orderNo"])
	assert.Equal(t, "PAYMENT_SUCCESS_FULFILLING", body["status"], "status must project aggregateStatus")
	assert.Equal(t, "CNY", body["currency"])
	assert.Equal(t, float64(23000), body["amountCents"])
	assert.Equal(t, float64(23000), body["payAmountCents"])
	assert.Equal(t, float64(1798002000), body["expireTime"], "RFC 3339 must be converted to Unix seconds")
	assert.Equal(t, float64(1798000200), body["createTime"])
	assert.Equal(t, "", body["clientRequestId"], "canonical detail has no clientRequestId; shape stays stable")
	assert.NotContains(t, w.Body.String(), "ownerId", "server-side ownership field must never reach the browser")
	assert.NotContains(t, w.Body.String(), `"success"`, "flat WAC response, no legacy envelope")
}

// 归属防越权（资金安全面）：A 查/取 B 的单与「订单不存在」同形 404（防枚举），
// 服务端留 SysError 审计；且绝不进入取码调用。
func TestWalletUnifiedGet_ForeignOwnerIs404NotLeakingExistence(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{detail: testUnifiedOrderDetail("9999999999999999")}
	injectMockUnifiedBillingClient(t, mock)

	w := callUnifiedGet(t, 42, "2A7B9C00000000000000")
	require.Equal(t, 404, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"code":"NOT_FOUND"`)

	w = callUnifiedAttempt(t, 42, "2A7B9C00000000000000")
	require.Equal(t, 404, w.Code, "foreign-owner order must be blocked before any code switch")
	assert.Equal(t, 0, mock.attemptCalls, "code switch must never be reached for a foreign order")
}

// billing 侧 404（订单真不存在 / 产品边界过滤）按 404 NOT_FOUND 透出。
func TestWalletUnifiedGet_BillingNotFoundPropagates(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{detailErr: &service.BillingRechargeError{HTTPStatus: 404, Code: service.BillingErrOrderNotFound}}
	injectMockUnifiedBillingClient(t, mock)

	w := callUnifiedGet(t, 42, "2A7B9C00000000000000")
	require.Equal(t, 404, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"code":"NOT_FOUND"`)
}

// 身份映射缺失（无绑定用户）fail-closed 409，与建单同口径。
func TestWalletUnifiedGet_IdentityMissingIs409(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{detail: testUnifiedOrderDetail(testUnifiedNaturalPersonID)}
	injectMockUnifiedBillingClient(t, mock)

	w := callUnifiedGet(t, 44, "2A7B9C00000000000000")
	require.Equal(t, 409, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"code":"WALLET_MAPPING_NOT_FOUND"`)
	assert.Empty(t, mock.lastDetailReq, "identity gate must come before any billing call")
}

// 双闸关闭：查单/取码 handler 纵深守卫 404，下游零调用（与建单同构）。
func TestWalletUnifiedGetAndAttempt_GatesClosedFailClosed(t *testing.T) {
	mock := &mockUnifiedBillingClient{detail: testUnifiedOrderDetail(testUnifiedNaturalPersonID)}
	injectMockUnifiedBillingClient(t, mock)

	wGet := callUnifiedGet(t, 42, "2A7B9C00000000000000")
	assert.Equal(t, 404, wGet.Code)
	wAttempt := callUnifiedAttempt(t, 42, "2A7B9C00000000000000")
	assert.Equal(t, 404, wAttempt.Code)
	assert.Empty(t, mock.lastDetailReq)
	assert.Equal(t, 0, mock.attemptCalls)
}

// 路径参数形态：空 / 超长 orderNo 一律 400，绝不触达下游。
func TestWalletUnifiedGet_MalformedOrderNoIs400(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{detail: testUnifiedOrderDetail(testUnifiedNaturalPersonID)}
	injectMockUnifiedBillingClient(t, mock)

	w := callUnifiedGet(t, 42, strings.Repeat("A", 65))
	require.Equal(t, 400, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"code":"INVALID_ARGUMENT"`)
	assert.Empty(t, mock.lastDetailReq)
}

// 首取码：201 新码投影 codeUrl/attemptSeq/payAmountCents 与 Unix 秒 expireTime；
// 归属校验先于取码（查单 → 比对 → 换码的调用顺序）。
func TestWalletUnifiedAttempt_CodeIssued201(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{
		detail: testUnifiedOrderDetail(testUnifiedNaturalPersonID),
		attempt: &service.BillingUnifiedPaymentAttempt{
			OrderNo:        "2A7B9C00000000000000",
			AttemptSeq:     1,
			CodeURL:        "weixin://wxpay/bizpayurl?pr=abc123",
			PayAmountCents: 23000,
			ExpireTime:     "2026-12-23T05:00:00Z",
		},
	}
	injectMockUnifiedBillingClient(t, mock)

	w := callUnifiedAttempt(t, 42, "2A7B9C00000000000000")
	require.Equal(t, 201, w.Code, w.Body.String())
	assert.Equal(t, "2A7B9C00000000000000", mock.lastDetailReq, "ownership check must run before the switch")
	assert.Equal(t, "2A7B9C00000000000000", mock.lastAttemptReq)
	assert.Equal(t, 1, mock.attemptCalls)

	var body map[string]any
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "weixin://wxpay/bizpayurl?pr=abc123", body["codeUrl"])
	assert.Equal(t, float64(1), body["attemptSeq"])
	assert.Equal(t, float64(23000), body["payAmountCents"])
	assert.Equal(t, float64(1798002000), body["expireTime"])
	assert.NotContains(t, w.Body.String(), "outTradeNo", "merchant number must never be echoed")
	assert.NotContains(t, w.Body.String(), "ownerId")
}

// 已付单：200 orderAlreadyPaid + aggregateStatus 投影，无新码字段。
func TestWalletUnifiedAttempt_AlreadyPaid200(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{
		detail: testUnifiedOrderDetail(testUnifiedNaturalPersonID),
		attempt: &service.BillingUnifiedPaymentAttempt{
			OrderAlreadyPaid: true,
			OrderNo:          "2A7B9C00000000000000",
			PaymentStatus:    "PAID",
			AggregateStatus:  "PAYMENT_SUCCESS_FULFILLING",
			PayAmountCents:   23000,
			ExpireTime:       "2026-12-23T05:00:00Z",
		},
	}
	injectMockUnifiedBillingClient(t, mock)

	w := callUnifiedAttempt(t, 42, "2A7B9C00000000000000")
	require.Equal(t, 200, w.Code, w.Body.String())
	var body map[string]any
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, true, body["orderAlreadyPaid"])
	assert.Equal(t, "PAYMENT_SUCCESS_FULFILLING", body["status"])
	assert.NotContains(t, w.Body.String(), "codeUrl", "paid orders must not carry a QR code")
	assert.NotContains(t, w.Body.String(), "attemptSeq")
}

// 409 ATTEMPT_SWITCH_IN_PROGRESS：对客 409 且 retryAfter 镜像 billing 建议退避
// （真实调度值透传，非硬编码）。
func TestWalletUnifiedAttempt_SwitchInProgress409CarriesRetryAfter(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{
		detail:     testUnifiedOrderDetail(testUnifiedNaturalPersonID),
		attemptErr: &service.BillingRechargeError{HTTPStatus: 409, Code: service.BillingErrAttemptSwitchInProgress, RetryAfterSeconds: 3},
	}
	injectMockUnifiedBillingClient(t, mock)

	w := callUnifiedAttempt(t, 42, "2A7B9C00000000000000")
	require.Equal(t, 409, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"code":"ATTEMPT_SWITCH_IN_PROGRESS"`)
	assert.Contains(t, w.Body.String(), `"retryAfter":3`)
}

// 409 ORDER_EXPIRED / PAY_ORDER_NOT_PAYABLE：终态业务语义逐码透出。
func TestWalletUnifiedAttempt_Terminal409Codes(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	for name, tc := range map[string]struct {
		code    string
		status  int
		outCode string
	}{
		"expired":    {service.BillingErrOrderExpired, 409, "ORDER_EXPIRED"},
		"notPayable": {service.BillingErrPayOrderNotPayable, 409, "PAY_ORDER_NOT_PAYABLE"},
	} {
		mock := &mockUnifiedBillingClient{
			detail:     testUnifiedOrderDetail(testUnifiedNaturalPersonID),
			attemptErr: &service.BillingRechargeError{HTTPStatus: tc.status, Code: tc.code},
		}
		injectMockUnifiedBillingClient(t, mock)
		w := callUnifiedAttempt(t, 42, "2A7B9C00000000000000")
		require.Equal(t, tc.status, w.Code, name)
		assert.Contains(t, w.Body.String(), `"code":"`+tc.outCode+`"`, name)
	}
}

// 502 PREPAY_FAILED（微信预支付失败，同号可重试）对客归 503 可重试语义；
// 部署错配码（PRODUCT_TOKEN_MISMATCH / ORDER_FORBIDDEN）fail-closed 503 绝不透传。
// #125 R1（M-2/II-6）：输入对齐 billing 真实状态码——billing
// payment_attempts.go 对 PRODUCT_TOKEN_MISMATCH / ORDER_FORBIDDEN 发 403、
// 未知码随 5xx；fail-closed 503 的结论不变，但码表 fall-through 分支必须被
// 真实输入执行到，而不是靠 Retryable 捷径。
func TestWalletUnifiedAttempt_UpstreamAndMisconfigAre503(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	for name, tc := range map[string]struct {
		status int
		code   string
	}{
		"prepayFailed":  {http.StatusBadGateway, service.BillingErrPrepayFailed},
		"tokenMismatch": {http.StatusForbidden, service.BillingErrProductTokenMismatch},
		"forbidden":     {http.StatusForbidden, service.BillingErrOrderForbidden},
		"unknown":       {http.StatusInternalServerError, "SOME_FUTURE_CODE"},
	} {
		mock := &mockUnifiedBillingClient{
			detail:     testUnifiedOrderDetail(testUnifiedNaturalPersonID),
			attemptErr: &service.BillingRechargeError{HTTPStatus: tc.status, Code: tc.code},
		}
		injectMockUnifiedBillingClient(t, mock)
		w := callUnifiedAttempt(t, 42, "2A7B9C00000000000000")
		require.Equal(t, 503, w.Code, name+", body: "+w.Body.String())
		assert.Contains(t, w.Body.String(), `"code":"SERVICE_UNAVAILABLE"`, name)
		assert.NotContains(t, w.Body.String(), tc.code, name+" must not leak the billing wire code")
	}
}

// ---------------------------------------------------------------------------
// #125 R1 补钉：OwnerType 纵深守卫（II-2）、未登录守卫（G09/G10）、
// 取码遇 billing 404（G19）
// ---------------------------------------------------------------------------

// ownerType != USER（纵深防御）：本 façade 只建 USER 单，非 USER 形态只可能
// 是配置错配——与不存在同形 404，绝不开口子。
func TestWalletUnifiedGetAndAttempt_NonUserOwnerIs404(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	for name, ownerType := range map[string]string{
		"organization": "ORGANIZATION",
		"empty":        "",
	} {
		detail := testUnifiedOrderDetail(testUnifiedNaturalPersonID)
		detail.OwnerType = ownerType
		mock := &mockUnifiedBillingClient{detail: detail}
		injectMockUnifiedBillingClient(t, mock)

		wGet := callUnifiedGet(t, 42, "2A7B9C00000000000000")
		require.Equal(t, 404, wGet.Code, name+", body: "+wGet.Body.String())
		assert.Contains(t, wGet.Body.String(), `"code":"NOT_FOUND"`, name)

		wAttempt := callUnifiedAttempt(t, 42, "2A7B9C00000000000000")
		require.Equal(t, 404, wAttempt.Code, name)
		assert.Equal(t, 0, mock.attemptCalls, name+" must never reach the switch")
	}
}

// GH#244 / WIS-1081 评审（RFC v2 §1「读权限不授予换码权；原统一换码另验 PAY_ORDER、
// token 充值及本人自然人 USER 归属」）：自然人对上只证明「这张单属于本人」。同产品下
// 本人的非充值单（MEMBERSHIP / PRODUCT_MEMBERSHIP）、非 PAY_ORDER 来源的旧钱包原单、
// 他产品单，以及契约字段缺失（billing 漂移），查单与取码一律同形 404 且换码入口零调用；
// 应答不泄露这张单的任何形态信息。
func TestWalletUnifiedGetAndAttempt_OwnNonQuotaTopupOrderNeverSwitches(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	for name, mutate := range map[string]func(*service.BillingUnifiedOrderDetail){
		"own MEMBERSHIP order":                  func(d *service.BillingUnifiedOrderDetail) { d.OrderType = "MEMBERSHIP" },
		"own PRODUCT_MEMBERSHIP order":          func(d *service.BillingUnifiedOrderDetail) { d.OrderType = "PRODUCT_MEMBERSHIP" },
		"own ENTITLEMENT_PACK order":            func(d *service.BillingUnifiedOrderDetail) { d.OrderType = "ENTITLEMENT_PACK" },
		"legacy recharge order (not PAY_ORDER)": func(d *service.BillingUnifiedOrderDetail) { d.Source = "LEGACY_RECHARGE" },
		"other product":                         func(d *service.BillingUnifiedOrderDetail) { d.ProductID = "entws" },
		"contract drift: orderType missing":     func(d *service.BillingUnifiedOrderDetail) { d.OrderType = "" },
		"contract drift: productId missing":     func(d *service.BillingUnifiedOrderDetail) { d.ProductID = "" },
		"contract drift: source missing":        func(d *service.BillingUnifiedOrderDetail) { d.Source = "" },
	} {
		detail := testUnifiedOrderDetail(testUnifiedNaturalPersonID)
		mutate(detail)
		mock := &mockUnifiedBillingClient{detail: detail}
		injectMockUnifiedBillingClient(t, mock)

		wGet := callUnifiedGet(t, 42, "2A7B9C00000000000000")
		require.Equal(t, 404, wGet.Code, name+", body: "+wGet.Body.String())
		assert.Contains(t, wGet.Body.String(), `"code":"NOT_FOUND"`, name)
		assert.NotContains(t, wGet.Body.String(), "aggregateStatus", name+": no order data may leak")

		wAttempt := callUnifiedAttempt(t, 42, "2A7B9C00000000000000")
		require.Equal(t, 404, wAttempt.Code, name)
		assert.Equal(t, 0, mock.attemptCalls, name+" must never reach the switch")
	}

	// 对照组：恰为本 façade 所建充值单形态的本人单，查单与取码照常放行。
	mock := &mockUnifiedBillingClient{
		detail: testUnifiedOrderDetail(testUnifiedNaturalPersonID),
		attempt: &service.BillingUnifiedPaymentAttempt{
			OrderNo:        "2A7B9C00000000000000",
			AttemptSeq:     1,
			CodeURL:        "weixin://wxpay/bizpayurl?pr=quota",
			PayAmountCents: 23000,
			ExpireTime:     "2026-12-23T05:00:00Z",
		},
	}
	injectMockUnifiedBillingClient(t, mock)
	require.Equal(t, 200, callUnifiedGet(t, 42, "2A7B9C00000000000000").Code)
	require.Equal(t, 201, callUnifiedAttempt(t, 42, "2A7B9C00000000000000").Code)
	assert.Equal(t, 1, mock.attemptCalls)
}

// 未登录（UserAuth 缺失 / userID<=0）：查单与取码 handler 各自的纵深守卫 401，
// 下游零调用（#125 R1 G09/G10）。
func TestWalletUnifiedGetAndAttempt_UnauthenticatedIs401(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{detail: testUnifiedOrderDetail(testUnifiedNaturalPersonID)}
	injectMockUnifiedBillingClient(t, mock)

	wGet := callUnifiedGet(t, 0, "2A7B9C00000000000000")
	assert.Equal(t, 401, wGet.Code, wGet.Body.String())
	assert.Empty(t, mock.lastDetailReq)

	wAttempt := callUnifiedAttempt(t, 0, "2A7B9C00000000000000")
	assert.Equal(t, 401, wAttempt.Code, wAttempt.Body.String())
	assert.Empty(t, mock.lastDetailReq)
	assert.Equal(t, 0, mock.attemptCalls)
}

// 归属闸门已先行时取码再遇 billing 404（归属校验与取码之间的竞态删除/边界）：
// 按 404 NOT_FOUND 回应（#125 R1 G19）。
func TestWalletUnifiedAttempt_BillingNotFoundIs404(t *testing.T) {
	enableUnifiedRecharge(t, "sku-quota-topup")
	mock := &mockUnifiedBillingClient{
		detail:     testUnifiedOrderDetail(testUnifiedNaturalPersonID),
		attemptErr: &service.BillingRechargeError{HTTPStatus: 404, Code: service.BillingErrOrderNotFound},
	}
	injectMockUnifiedBillingClient(t, mock)

	w := callUnifiedAttempt(t, 42, "2A7B9C00000000000000")
	require.Equal(t, 404, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"code":"NOT_FOUND"`)
}

// ---------------------------------------------------------------------------
// #244 旧订单入口撤下：旧 handler 第二道闸、只读能力与充值历史、credit 归属改道
// ---------------------------------------------------------------------------

// mockWalletReadClient 记录只读历史链下发的请求，返回预设结果，用于隔离 billing。
type mockWalletReadClient struct {
	calls          int
	lastListUser   int
	lastListCursor string
	lastListLimit  int
	lastGetOrderNo string
	lastGetUser    int
	listResult     *service.BillingListResult
	order          *service.BillingRechargeOrder
	err            error
}

func (m *mockWalletReadClient) ListWalletOrders(ctx context.Context, newApiUserID int, cursor string, limit int) (*service.BillingListResult, error) {
	m.calls++
	m.lastListUser, m.lastListCursor, m.lastListLimit = newApiUserID, cursor, limit
	return m.listResult, m.err
}

func (m *mockWalletReadClient) GetWalletOrder(ctx context.Context, orderNo string, newApiUserID int) (*service.BillingRechargeOrder, error) {
	m.calls++
	m.lastGetOrderNo, m.lastGetUser = orderNo, newApiUserID
	return m.order, m.err
}

func injectMockWalletReadClient(t *testing.T, m service.WischoicerWalletReadClient) {
	t.Helper()
	wischoicerWalletReadClientMu.Lock()
	original := wischoicerWalletReadClientInstance
	wischoicerWalletReadClientInstance = m
	wischoicerWalletReadClientMu.Unlock()
	t.Cleanup(func() {
		wischoicerWalletReadClientMu.Lock()
		wischoicerWalletReadClientInstance = original
		wischoicerWalletReadClientMu.Unlock()
	})
}

// setWalletReadSwitches 设置钱包 façade 与只读发送槽两个生效开关，cleanup 恢复。
func setWalletReadSwitches(t *testing.T, walletFacade, walletRead bool) {
	t.Helper()
	origFacade, origRead := common.WischoicerWalletRechargeEnabled, common.WischoicerWalletReadEnabled
	common.WischoicerWalletRechargeEnabled, common.WischoicerWalletReadEnabled = walletFacade, walletRead
	t.Cleanup(func() {
		common.WischoicerWalletRechargeEnabled, common.WischoicerWalletReadEnabled = origFacade, origRead
	})
}

// 旧建单 / 列表 / 详情的第二道闸：K 关（默认）或钱包 façade 未挂载时，即便 handler 被
// 误挂载也按路由不存在回应，且不碰任何 billing 调用。闸一开，同一个请求就进入旧逻辑
// （对照组，证明负例不是被别的分支拦下的）。
func TestWalletLegacyOrderHandlers_GatedBySwitch(t *testing.T) {
	mock := &mockBillingClient{
		order:      &service.BillingRechargeOrder{OrderNo: "LEGACY-1", AmountCents: 1000, Currency: "CNY", Status: "PENDING_PAYMENT"},
		listResult: &service.BillingListResult{},
	}
	injectMockBillingClient(t, mock) // 同时打开 W 与 K（兼容模式）
	calls := map[string]struct {
		method, target, body string
		handler              gin.HandlerFunc
	}{
		"create": {"POST", "/api/wallet/recharges", `{"amountCents":1000}`, CreateWischoicerWalletRecharge},
		"list":   {"GET", "/api/wallet/recharges?limit=5", "", ListWischoicerWalletRecharges},
		"detail": {"GET", "/api/wallet/recharges/LEGACY-1", "", GetWischoicerWalletRecharge},
	}
	legit := walletMachineCaller{userID: 42, params: map[string]string{"orderNo": "LEGACY-1"}}

	// 对照组：K=1 时三条旧入口都进入旧逻辑（到达 Token A client，钱包 ID 取自登录态）。
	for name, call := range calls {
		mock.lastCreateReq, mock.lastListUser, mock.lastGetOrderNo = nil, 0, ""
		w := callWalletMachine(t, legit, call.method, call.target, call.body, call.handler)
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", name, w.Body.String())
		switch name {
		case "create":
			require.NotNil(t, mock.lastCreateReq, "create must reach the Token A client")
			assert.Equal(t, 42, mock.lastCreateReq.NewApiUserID)
		case "list":
			assert.Equal(t, 42, mock.lastListUser, "list must reach the Token A client")
		case "detail":
			assert.Equal(t, "LEGACY-1", mock.lastGetOrderNo, "detail must reach the Token A client")
			assert.Equal(t, 42, mock.lastGetUser)
		}
	}

	// K 关：三条入口一律 404（与路由撤下同形），零 billing 调用。
	for _, switches := range []struct {
		name           string
		wallet, legacy bool
	}{
		{"K off (default)", true, false},
		{"wallet facade off", false, true},
		{"both off", false, false},
	} {
		origFacade, origLegacy := common.WischoicerWalletRechargeEnabled, common.WischoicerLegacyOrderRoutesEnabled
		common.WischoicerWalletRechargeEnabled, common.WischoicerLegacyOrderRoutesEnabled = switches.wallet, switches.legacy
		for name, call := range calls {
			mock.lastCreateReq, mock.lastListUser, mock.lastGetOrderNo = nil, 0, ""
			w := callWalletMachine(t, legit, call.method, call.target, call.body, call.handler)
			require.Equal(t, http.StatusNotFound, w.Code, "%s / %s: %s", switches.name, name, w.Body.String())
			body := decodeWalletBody(t, w)
			assert.Equal(t, false, body["success"], "%s / %s", switches.name, name)
			assert.NotContains(t, body, "data", "%s / %s", switches.name, name)
			assert.Nil(t, mock.lastCreateReq, "%s / %s: the retired create logic must not run", switches.name, name)
			assert.Equal(t, 0, mock.lastListUser, "%s / %s: the retired list logic must not run", switches.name, name)
			assert.Empty(t, mock.lastGetOrderNo, "%s / %s: the retired detail logic must not run", switches.name, name)
		}
		common.WischoicerWalletRechargeEnabled, common.WischoicerLegacyOrderRoutesEnabled = origFacade, origLegacy
	}
}

// 能力接口与路由挂载同源：两个布尔就是 W&&U、W&&K（真值表），data 里只有这两个键，
// 不带额度、SKU 或任何内部状态；未登录 401。
func TestWalletRechargeCapabilities_FollowRoutePosture(t *testing.T) {
	caller := walletMachineCaller{userID: 42}
	for _, wallet := range []bool{false, true} {
		for _, unified := range []bool{false, true} {
			for _, legacy := range []bool{false, true} {
				origFacade, origUnified, origLegacy := common.WischoicerWalletRechargeEnabled, common.WischoicerUnifiedRechargeEnabled, common.WischoicerLegacyOrderRoutesEnabled
				common.WischoicerWalletRechargeEnabled, common.WischoicerUnifiedRechargeEnabled, common.WischoicerLegacyOrderRoutesEnabled = wallet, unified, legacy
				w := callWalletMachine(t, caller, "GET", "/api/wallet/recharge-capabilities", "", GetWischoicerWalletRechargeCapabilities)
				require.Equal(t, http.StatusOK, w.Code, "W/U/K=%t%t%t: %s", wallet, unified, legacy, w.Body.String())
				body := decodeWalletBody(t, w)
				assert.Equal(t, true, body["success"])
				data, ok := body["data"].(map[string]any)
				require.True(t, ok)
				assert.Equal(t, map[string]any{
					"unifiedAvailable": wallet && unified,
					"legacyAvailable":  wallet && legacy,
				}, data, "W/U/K=%t%t%t", wallet, unified, legacy)
				common.WischoicerWalletRechargeEnabled, common.WischoicerUnifiedRechargeEnabled, common.WischoicerLegacyOrderRoutesEnabled = origFacade, origUnified, origLegacy
			}
		}
	}

	w := callWalletMachine(t, walletMachineCaller{userID: 0}, "GET", "/api/wallet/recharge-capabilities", "", GetWischoicerWalletRechargeCapabilities)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
	assert.Equal(t, false, decodeWalletBody(t, w)["success"])
}

// 列表查询串是白名单：伪造的身份/产品参数、重复键、越界 limit 一律 400，绝不静默忽略，
// 也绝不发出任何 billing 请求（本接口不读的参数不能看起来像被采纳了）。
func TestWalletRechargeHistory_ListRejectsUnexpectedQuery(t *testing.T) {
	setWalletReadSwitches(t, true, true)
	mock := &mockWalletReadClient{listResult: &service.BillingListResult{}}
	injectMockWalletReadClient(t, mock)
	caller := walletMachineCaller{userID: 42}

	for name, target := range map[string]string{
		"ownerId":                    "/api/wallet/recharge-history?ownerId=org-1",
		"userId":                     "/api/wallet/recharge-history?userId=43",
		"newApiUserId":               "/api/wallet/recharge-history?newApiUserId=43",
		"enterpriseId":               "/api/wallet/recharge-history?enterpriseId=org-1",
		"productId":                  "/api/wallet/recharge-history?productId=entws",
		"bare unexpected key":        "/api/wallet/recharge-history?newApiUserId",
		"cursor repeated":            "/api/wallet/recharge-history?cursor=a&cursor=b",
		"limit repeated":             "/api/wallet/recharge-history?limit=5&limit=6",
		"limit zero":                 "/api/wallet/recharge-history?limit=0",
		"limit negative":             "/api/wallet/recharge-history?limit=-1",
		"limit above the cap":        "/api/wallet/recharge-history?limit=51",
		"limit not numeric":          "/api/wallet/recharge-history?limit=big",
		"limit with forged identity": "/api/wallet/recharge-history?limit=5&userId=43",
	} {
		w := callWalletMachine(t, caller, "GET", target, "", ListWischoicerWalletRechargeHistory)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", name, w.Body.String())
		body := decodeWalletBody(t, w)
		assert.Equal(t, false, body["success"], name)
		assert.NotContains(t, body, "data", name)
	}
	assert.Zero(t, mock.calls, "a rejected query must never reach billing")
}

// 历史列表与详情：钱包 ID 只来自登录态并原样下发给 billing；响应是白名单投影——列表
// 永不带 codeUrl，详情只在 billing 给出时带 codeUrl；任何 quota / 归属 / 产品 / 来源
// 字段都不出境。
func TestWalletRechargeHistory_ProjectsSafeViews(t *testing.T) {
	setWalletReadSwitches(t, true, true)
	mock := &mockWalletReadClient{listResult: &service.BillingListResult{
		Items: []service.BillingRechargeOrder{
			{OrderNo: "LEG-000000000000000000000000", AmountCents: 1000, Currency: "CNY", Status: "PENDING_PAYMENT",
				CodeURL: "weixin://wxpay/bizpayurl?pr=test-only", ExpireTime: 1700000900, CreateTime: 1700000000,
				PayAmountCents: 900, DiscountBasisPoints: 9000},
			{OrderNo: "2A7B9C00000000000000", AmountCents: 23000, Currency: "CNY", Status: "COMPLETED",
				CreateTime: 1700000500, PaidTime: 1700000550, PayAmountCents: 23000},
		},
		NextCursor: "w1.eyJoIjoxfQ.cafebabe",
	}}
	injectMockWalletReadClient(t, mock)
	caller := walletMachineCaller{userID: 42, params: map[string]string{"orderNo": "2A7B9C00000000000000"}}

	// 列表：cursor / limit 透传，钱包 ID 取自登录态。
	w := callWalletMachine(t, caller, "GET", "/api/wallet/recharge-history?cursor=w1.eyJoIjoxfQ.deadbeef&limit=7", "", ListWischoicerWalletRechargeHistory)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 42, mock.lastListUser, "the wallet id must come from the login context")
	assert.Equal(t, "w1.eyJoIjoxfQ.deadbeef", mock.lastListCursor, "the cursor is passed through verbatim")
	assert.Equal(t, 7, mock.lastListLimit)
	body := decodeWalletBody(t, w)
	assert.Equal(t, true, body["success"])
	data, ok := body["data"].(map[string]any)
	require.True(t, ok)
	assert.Len(t, data, 2, "the list payload carries only items and nextCursor")
	assert.Equal(t, "w1.eyJoIjoxfQ.cafebabe", data["nextCursor"])
	items, ok := data["items"].([]any)
	require.True(t, ok)
	require.Len(t, items, 2)
	first, ok := items[0].(map[string]any)
	require.True(t, ok)
	for key := range first {
		assert.Contains(t, []string{"orderNo", "amountCents", "currency", "status", "createTime", "paidTime", "expireTime", "payAmountCents", "discountBasisPoints"}, key, "list items carry only wallet-safe keys")
	}
	assert.Equal(t, "LEG-000000000000000000000000", first["orderNo"])
	assert.Equal(t, float64(1000), first["amountCents"])
	assert.Equal(t, float64(900), first["payAmountCents"], "legacy orders keep their actual paid amount")
	assert.Equal(t, float64(9000), first["discountBasisPoints"])
	assert.Equal(t, float64(1700000000), first["createTime"], "createTime is the real creation time")
	assert.NotContains(t, first, "codeUrl", "the list never carries a QR code even if billing sent one")
	// 空页：items 恒为数组而不是 null，nextCursor 为空串。
	mock.listResult = &service.BillingListResult{}
	w = callWalletMachine(t, caller, "GET", "/api/wallet/recharge-history", "", ListWischoicerWalletRechargeHistory)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 20, mock.lastListLimit, "limit defaults to 20")
	assert.Empty(t, mock.lastListCursor)
	data = decodeWalletBody(t, w)["data"].(map[string]any)
	assert.Equal(t, []any{}, data["items"])
	assert.Equal(t, "", data["nextCursor"])

	// 详情：codeUrl 只在详情出现，查询串必须为空。
	mock.order = &service.BillingRechargeOrder{OrderNo: "LEG-000000000000000000000000", AmountCents: 1000, Currency: "CNY",
		Status: "PENDING_PAYMENT", CodeURL: "weixin://wxpay/bizpayurl?pr=test-only", ExpireTime: 1700000900, CreateTime: 1700000000}
	caller.params = map[string]string{"orderNo": "LEG-000000000000000000000000"}
	mock.calls = 0
	w = callWalletMachine(t, caller, "GET", "/api/wallet/recharge-history/LEG-000000000000000000000000", "", GetWischoicerWalletRechargeHistory)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "LEG-000000000000000000000000", mock.lastGetOrderNo)
	assert.Equal(t, 42, mock.lastGetUser, "the wallet id must come from the login context")
	detail := decodeWalletBody(t, w)["data"].(map[string]any)
	for key := range detail {
		assert.Contains(t, []string{"orderNo", "amountCents", "currency", "status", "createTime", "paidTime", "expireTime", "payAmountCents", "discountBasisPoints", "codeUrl"}, key, "the detail carries only wallet-safe keys")
	}
	assert.Equal(t, "weixin://wxpay/bizpayurl?pr=test-only", detail["codeUrl"])
	assert.Equal(t, float64(1700000900), detail["expireTime"])
	for _, target := range []string{
		"/api/wallet/recharge-history/LEG-000000000000000000000000?newApiUserId=43",
		"/api/wallet/recharge-history/LEG-000000000000000000000000?userId=43",
	} {
		w = callWalletMachine(t, caller, "GET", target, "", GetWischoicerWalletRechargeHistory)
		assert.Equal(t, http.StatusBadRequest, w.Code, "the detail takes no query parameter: %s", target)
	}
	assert.Equal(t, 1, mock.calls, "rejected detail requests must never reach billing")
	for _, orderNo := range []string{"", " LEG-1", "LEG-1 ", strings.Repeat("L", 65)} {
		caller.params = map[string]string{"orderNo": orderNo}
		w = callWalletMachine(t, caller, "GET", "/api/wallet/recharge-history/x", "", GetWischoicerWalletRechargeHistory)
		assert.Equal(t, http.StatusBadRequest, w.Code, "orderNo %q must be rejected locally", orderNo)
	}
	assert.Equal(t, 1, mock.calls, "malformed order numbers must never reach billing")
}

// 历史与 credit 的失败口径：只有「入参非法 400」与「订单不属于本钱包 / 不存在 404」是
// 业务终态；其余一切（传输、5xx、超时、billing 鉴权失败、未登记码、重定向、响应
// 损坏）脱敏 503——billing 的 code 与 message 绝不出境，也不回落旧链。
func TestWalletRechargeHistory_FailuresAreSanitized(t *testing.T) {
	setWalletReadSwitches(t, true, true)
	mock := &mockWalletReadClient{}
	injectMockWalletReadClient(t, mock)
	caller := walletMachineCaller{userID: 42, params: map[string]string{"orderNo": "LEG-1"}}
	list := func() *httptest.ResponseRecorder {
		return callWalletMachine(t, caller, "GET", "/api/wallet/recharge-history", "", ListWischoicerWalletRechargeHistory)
	}
	detail := func() *httptest.ResponseRecorder {
		return callWalletMachine(t, caller, "GET", "/api/wallet/recharge-history/LEG-1", "", GetWischoicerWalletRechargeHistory)
	}
	for name, tc := range map[string]struct {
		err     error
		status  int
		message string
	}{
		"invalid cursor":       {&service.BillingRechargeError{HTTPStatus: http.StatusBadRequest, Code: service.BillingErrInvalidArgument}, http.StatusBadRequest, "订单参数有误"},
		"order not found":      {&service.BillingRechargeError{HTTPStatus: http.StatusNotFound, Code: service.BillingErrOrderNotFound}, http.StatusNotFound, "订单不存在"},
		"billing unreachable":  {&service.BillingRechargeError{Retryable: true, Message: "dial tcp 127.0.0.1:10104: connection refused (token wallet-secret)"}, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试"},
		"billing rejected":     {&service.BillingRechargeError{HTTPStatus: http.StatusUnauthorized, Code: service.BillingErrUnauthorized}, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试"},
		"read chain disabled":  {&service.BillingRechargeError{HTTPStatus: http.StatusServiceUnavailable, Code: "WALLET_READ_UNAVAILABLE", Retryable: true}, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试"},
		"method not allowed":   {&service.BillingRechargeError{HTTPStatus: http.StatusMethodNotAllowed, Code: "METHOD_NOT_ALLOWED"}, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试"},
		"billing redirected":   {&service.BillingRechargeError{HTTPStatus: http.StatusFound}, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试"},
		"undecodable response": {&service.BillingRechargeError{HTTPStatus: http.StatusOK}, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试"},
		"unregistered code":    {&service.BillingRechargeError{HTTPStatus: http.StatusBadRequest, Code: "SOME_NEW_CODE"}, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试"},
		// HTTP 状态可重试时以它为准：不被响应体里捎带的业务码带进终态分支（503 而非 404）。
		"retryable carrying not-found": {&service.BillingRechargeError{HTTPStatus: http.StatusServiceUnavailable, Code: service.BillingErrOrderNotFound, Retryable: true}, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试"},
		"non-billing error":            {errors.New("boom wallet-secret"), http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试"},
	} {
		mock.err = tc.err
		for _, call := range []struct {
			name string
			do   func() *httptest.ResponseRecorder
		}{{"list", list}, {"detail", detail}} {
			w := call.do()
			require.Equal(t, tc.status, w.Code, "%s / %s: %s", name, call.name, w.Body.String())
			body := decodeWalletBody(t, w)
			assert.Equal(t, false, body["success"], "%s / %s", name, call.name)
			assert.Equal(t, tc.message, body["message"], "%s / %s", name, call.name)
			assert.Len(t, body, 2, "%s / %s: an error body carries only success and message", name, call.name)
			assert.NotContains(t, strings.ToLower(w.Body.String()), "wallet-secret", "%s / %s: no upstream detail may leak", name, call.name)
			assert.NotContains(t, w.Body.String(), service.BillingErrInvalidArgument, "%s / %s: billing codes stay internal", name, call.name)
		}
	}
}

// 只读链不可用时（发送槽缺失或冲突）不发任何请求、答脱敏 503；钱包 façade 未挂载按路由
// 不存在回应。credit 的归属校验同理：未确认归属绝不返回到账数据。
func TestWalletRechargeHistory_NotUsableNeverCallsBilling(t *testing.T) {
	mock := &mockWalletReadClient{
		listResult: &service.BillingListResult{Items: []service.BillingRechargeOrder{{OrderNo: "LEG-1"}}},
		order:      &service.BillingRechargeOrder{OrderNo: "LEG-1"},
	}
	injectMockWalletReadClient(t, mock)
	caller := walletMachineCaller{userID: 42, params: map[string]string{"orderNo": "LEG-1"}}

	setWalletReadSwitches(t, true, false)
	db := setupWalletMachineTestDB(t)
	require.NoError(t, db.Create(&model.WischoicerRechargeCredit{
		OrderNo: "LEG-1", NewAPIUserId: 42, Quota: 500_000, AmountCents: 1000, Currency: "CNY",
		PaymentProvider: "wischoicer_wechat", Status: model.WischoicerCreditStatusSuccess,
	}).Error)
	// credit 是机器端点：持 wallet:read 的 Scoped PAT 调用。
	creditCaller := walletMachineCaller{userID: 42, pat: true, scopes: []string{"wallet:read"}, params: map[string]string{"orderNo": "LEG-1"}}
	for name, call := range map[string]struct {
		target  string
		handler gin.HandlerFunc
		caller  walletMachineCaller
	}{
		"history list":   {"/api/wallet/recharge-history", ListWischoicerWalletRechargeHistory, caller},
		"history detail": {"/api/wallet/recharge-history/LEG-1", GetWischoicerWalletRechargeHistory, caller},
		"credit":         {"/api/wallet/recharges/LEG-1/credit", GetWischoicerWalletRechargeCredit, creditCaller},
	} {
		w := callWalletMachine(t, call.caller, "GET", call.target, "", call.handler)
		require.Equal(t, http.StatusServiceUnavailable, w.Code, "%s: %s", name, w.Body.String())
		body := decodeWalletBody(t, w)
		assert.NotContains(t, body, "data", "%s: no credit or history data without a confirmed owner", name)
		assert.NotContains(t, strings.ToLower(w.Body.String()), "quota", name)
		if name == "credit" {
			assert.Equal(t, "UPSTREAM_UNAVAILABLE", body["code"], name)
		}
	}
	assert.Zero(t, mock.calls, "a missing sending slot must not produce any billing request")

	// 钱包 façade 未挂载：历史两条按路由不存在回应（与路由撤下同形），同样零请求。
	setWalletReadSwitches(t, false, true)
	for name, call := range map[string]struct {
		target  string
		handler gin.HandlerFunc
	}{
		"history list":   {"/api/wallet/recharge-history", ListWischoicerWalletRechargeHistory},
		"history detail": {"/api/wallet/recharge-history/LEG-1", GetWischoicerWalletRechargeHistory},
	} {
		w := callWalletMachine(t, caller, "GET", call.target, "", call.handler)
		assert.Equal(t, http.StatusNotFound, w.Code, "%s: %s", name, w.Body.String())
		assert.NotContains(t, decodeWalletBody(t, w), "data", name)
	}
	assert.Zero(t, mock.calls)

	// 发送槽可用：credit 恢复返回到账事实（对照组）。
	setWalletReadSwitches(t, true, true)
	w := callWalletMachine(t, creditCaller, "GET", "/api/wallet/recharges/LEG-1/credit", "", GetWischoicerWalletRechargeCredit)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "SUCCESS", decodeWalletBody(t, w)["data"].(map[string]any)["status"])
	assert.Equal(t, 42, mock.lastGetUser)
}
