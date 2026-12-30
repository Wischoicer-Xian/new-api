package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newUnifiedTestClient 构造一个直连 httptest server 的统一链路 client（#123），
// backoff 极小以加速重试路径测试；httpClient 镜像生产构造（含禁止 redirect 的
// CheckRedirect）。生产构造器的接线本身另由
// TestUnifiedBillingClient_ProductionConstructorWiresSafetyBoundaries 走真实
// NewWischoicerUnifiedBillingClient() 钉住（#123 复审 I2/M11/M12）。
func newUnifiedTestClient(t *testing.T, baseURL, token string) *httpUnifiedBillingClient {
	t.Helper()
	return &httpUnifiedBillingClient{
		baseURL: baseURL,
		token:   token,
		httpClient: &http.Client{
			Timeout: 2 * time.Second,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		maxRetries: 2,
		backoff:    time.Millisecond,
	}
}

// naturalPersonID 是测试用统一账号自然人 ID（16 位十六进制；契约 §3）。
const naturalPersonID = "7777777777777777"

func sampleUnifiedRequest() BillingUnifiedCreateOrderRequest {
	return BillingUnifiedCreateOrderRequest{
		SkuID:           "sku-quota-topup",
		Quantity:        23,
		SourceOrderID:   "wallet-crid-1",
		ClientRequestID: "crid-1",
		Owner:           BillingUnifiedOwner{Type: "USER", ID: naturalPersonID},
		OperatorUserID:  naturalPersonID,
	}
}

// TestUnifiedBillingClient_CreateOrder_SendsFlatBodyWithTokenA 钉住新链路建单契约：
// POST /internal/billing/orders，X-Internal-Service-Token（Token A，billing 以
// productId="token" 兼容位注入绑定表），body 平铺 {skuId, quantity, sourceOrderId,
// clientRequestId, owner{type,id}, operatorUserId}——与 billing PR #26
// createRequestKeys 白名单与 validateShape 必填约束对齐（#123 复审 B1：
// operatorUserId 必填；跨仓夹具另见 controller 测试）。绝不携带任何价格/权益/
// 钱包覆盖字段。响应是 WAC 平铺资源对象（无 {success,data} 信封）。
func TestUnifiedBillingClient_CreateOrder_SendsFlatBodyWithTokenA(t *testing.T) {
	var seenToken, seenPath, seenMethod string
	var seenBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken = r.Header.Get(billingInternalTokenHeader)
		seenPath, seenMethod = r.URL.Path, r.Method
		seenBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"orderNo":"2A7B9C00000000000000","fulfillmentId":"2A7B9C00000000000000","skuId":"sku-quota-topup","quantity":23,"currency":"CNY","amountCents":2300,"payAmountCents":2300,"creditAmount":11500,"paymentStatus":"UNPAID","aggregateStatus":"PENDING_PAY","expireTime":"2026-12-23T05:00:00Z","createdAt":"2026-12-23T04:30:00Z","snapshot":{"unitPriceCents":100},"quota":999}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	order, err := c.CreateUnifiedOrder(context.Background(), sampleUnifiedRequest())
	require.NoError(t, err)
	require.NotNil(t, order)
	assert.Equal(t, "2A7B9C00000000000000", order.OrderNo)
	assert.Equal(t, "sku-quota-topup", order.SkuID)
	assert.Equal(t, uint32(23), order.Quantity)
	assert.Equal(t, "CNY", order.Currency)
	assert.Equal(t, uint64(2300), order.AmountCents)
	assert.Equal(t, uint64(2300), order.PayAmountCents)
	require.NotNil(t, order.CreditAmount)
	assert.Equal(t, uint64(11500), *order.CreditAmount)
	assert.Equal(t, "UNPAID", order.PaymentStatus)
	assert.Equal(t, "PENDING_PAY", order.AggregateStatus)
	assert.Equal(t, "2026-12-23T05:00:00Z", order.ExpireTime)

	// Token A 随请求发送；路径与方法正确。
	assert.Equal(t, "token-A-secret", seenToken)
	assert.Equal(t, billingUnifiedCreateOrderPath, seenPath)
	assert.Equal(t, http.MethodPost, seenMethod)

	// 请求体是 #116 内部建单契约的精确投影；billing 即便误返 quota/快照明细也
	// 不进入本结构（上面的 assert 隐式覆盖了 quota=999 未落入 order）。
	var sent map[string]json.RawMessage
	require.NoError(t, common.Unmarshal(seenBody, &sent))
	assert.JSONEq(t, `"sku-quota-topup"`, string(sent["skuId"]))
	assert.JSONEq(t, `23`, string(sent["quantity"]))
	assert.JSONEq(t, `"wallet-crid-1"`, string(sent["sourceOrderId"]))
	assert.JSONEq(t, `"crid-1"`, string(sent["clientRequestId"]))
	assert.JSONEq(t, `{"type":"USER","id":"7777777777777777"}`, string(sent["owner"]))
	assert.JSONEq(t, `"7777777777777777"`, string(sent["operatorUserId"]), "operatorUserId is required by billing validateShape")
	assert.Len(t, sent, 6, "wire body carries exactly the six contract fields")
	// 价格/权益/钱包覆盖字段绝不出现——billing 收到即 400 拒单（fail-closed 契约）。
	for _, forbidden := range []string{"amount", "amountCents", "payAmount", "payAmountCents", "price", "unitPrice",
		"discount", "quota", "credit", "creditAmount", "benefit", "benefitSpec", "level", "durationDays",
		"newApiUserId", "wallet", "walletMappingRef"} {
		assert.NotContains(t, sent, forbidden, "override key %q must never be sent", forbidden)
	}
}

// TestUnifiedBillingClient_CreateOrder_FlatErrorBodies 钉住新链路平铺错误体映射：
// billing 新链是 WAC 平铺 {code,message}（无信封），码表对齐 PR #26
// mapPayOrderError 真实线码；4xx 业务终态不重试。
func TestUnifiedBillingClient_CreateOrder_FlatErrorBodies(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		wantCode  string
		retryable bool
	}{
		{"business_order_conflict", http.StatusConflict, `{"code":"BUSINESS_ORDER_CONFLICT","message":"same source order"}`, BillingErrBusinessOrderConflict, false},
		{"wallet_mapping_not_found", http.StatusConflict, `{"code":"WALLET_MAPPING_NOT_FOUND","message":"mapping missing"}`, BillingErrWalletMappingNotFound, false},
		{"owner_type_unsupported", http.StatusBadRequest, `{"code":"OWNER_TYPE_UNSUPPORTED","message":"owner type not supported"}`, BillingErrOwnerTypeUnsupported, false},
		{"wallet_override_forbidden", http.StatusBadRequest, `{"code":"WALLET_OVERRIDE_FORBIDDEN","message":"wallet override forbidden"}`, BillingErrWalletOverrideForbidden, false},
		{"price_override_forbidden", http.StatusBadRequest, `{"code":"PRICE_OVERRIDE_FORBIDDEN","message":"price override forbidden"}`, BillingErrPriceOverrideForbidden, false},
		{"invalid_argument", http.StatusBadRequest, `{"code":"INVALID_ARGUMENT","message":"unknown field"}`, BillingErrInvalidArgument, false},
		{"price_version_changed", http.StatusConflict, `{"code":"PRICE_VERSION_CHANGED","message":"price version moved"}`, BillingErrPriceVersionChanged, false},
		{"unauthorized", http.StatusUnauthorized, `{"code":"UNAUTHORIZED","message":"bad token"}`, BillingErrUnauthorized, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt32(&attempts, 1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := newUnifiedTestClient(t, srv.URL, "token-A")
			_, err := c.CreateUnifiedOrder(context.Background(), sampleUnifiedRequest())
			require.Error(t, err)
			var berr *BillingRechargeError
			require.ErrorAs(t, err, &berr)
			assert.Equal(t, tc.status, berr.HTTPStatus)
			assert.Equal(t, tc.wantCode, berr.Code)
			assert.Equal(t, tc.retryable, berr.Retryable)
			assert.Equal(t, int32(1), atomic.LoadInt32(&attempts), "4xx terminal must not retry")
		})
	}
}

// TestUnifiedBillingClient_CreateOrder_NonJSON404NeverOrderNotFound 钉住 #123 复审
// I1：create 路径遇到无 JSON 体的 404（billing 新链路路由未挂载，如
// BILLING_PAY_ORDERS_ENABLED=false）绝不按 legacy billingCodeForStatus 推成
// ORDER_NOT_FOUND——保持 Code 为空、非可重试，由 façade 归 503 SERVICE_UNAVAILABLE。
func TestUnifiedBillingClient_CreateOrder_NonJSON404NeverOrderNotFound(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("404 page not found"))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A")
	_, err := c.CreateUnifiedOrder(context.Background(), sampleUnifiedRequest())
	require.Error(t, err)
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.Equal(t, http.StatusNotFound, berr.HTTPStatus)
	assert.Equal(t, "", berr.Code, "plain 404 must not be inferred into a business code")
	assert.NotEqual(t, BillingErrOrderNotFound, berr.Code, "create 404 must never surface as ORDER_NOT_FOUND")
	assert.False(t, berr.Retryable)
	assert.Equal(t, int32(1), atomic.LoadInt32(&attempts))
}

// TestUnifiedBillingClient_CreateOrder_Retries5xxWithSameIdempotencyKeys：5xx 是
// 结果未知，可重试；重试必须复用同一 clientRequestId/sourceOrderId（幂等键）。
func TestUnifiedBillingClient_CreateOrder_Retries5xxWithSameIdempotencyKeys(t *testing.T) {
	var attempts int32
	var lastBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		lastBody, _ = io.ReadAll(r.Body)
		if atomic.LoadInt32(&attempts) < 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"orderNo":"ORD-RETRY","skuId":"sku","quantity":1,"currency":"CNY","amountCents":100,"payAmountCents":100,"paymentStatus":"UNPAID","aggregateStatus":"PENDING_PAY"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A")
	order, err := c.CreateUnifiedOrder(context.Background(), sampleUnifiedRequest())
	require.NoError(t, err)
	require.Equal(t, "ORD-RETRY", order.OrderNo)
	assert.GreaterOrEqual(t, atomic.LoadInt32(&attempts), int32(2), "must retry on 5xx")

	var sent BillingUnifiedCreateOrderRequest
	require.NoError(t, common.Unmarshal(lastBody, &sent))
	assert.Equal(t, "crid-1", sent.ClientRequestID)
	assert.Equal(t, "wallet-crid-1", sent.SourceOrderID, "retry must reuse the same source order id")
	assert.Equal(t, naturalPersonID, sent.OperatorUserID)
}

// TestUnifiedBillingClient_CreateOrder_TransportAndNonJSONRetryable：传输错误与
// 非 JSON 坏响应都是「结果未知」，可重试。
func TestUnifiedBillingClient_CreateOrder_TransportAndNonJSONRetryable(t *testing.T) {
	t.Run("transport_error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hj, ok := w.(http.Hijacker)
			require.True(t, ok)
			conn, _, _ := hj.Hijack()
			_ = conn.Close()
		}))
		defer srv.Close()

		c := newUnifiedTestClient(t, srv.URL, "token-A")
		_, err := c.CreateUnifiedOrder(context.Background(), sampleUnifiedRequest())
		require.Error(t, err)
		var berr *BillingRechargeError
		require.ErrorAs(t, err, &berr)
		assert.True(t, berr.Retryable, "transport error must be retryable (result unknown)")
	})
	t.Run("non_json_response", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("<html>bad gateway</html>"))
		}))
		defer srv.Close()

		c := newUnifiedTestClient(t, srv.URL, "token-A")
		_, err := c.CreateUnifiedOrder(context.Background(), sampleUnifiedRequest())
		require.Error(t, err)
		var berr *BillingRechargeError
		require.ErrorAs(t, err, &berr)
		assert.True(t, berr.Retryable, "non-JSON response must be retryable")
	})
}

// TestUnifiedBillingClient_CreateOrder_InvalidArgumentsRejectedLocally：明显无效的
// 请求在本地拒绝（INVALID_ARGUMENT），不发 HTTP（含 billing validateShape 必填的
// operatorUserId 与 owner 长度约束）。
func TestUnifiedBillingClient_CreateOrder_InvalidArgumentsRejectedLocally(t *testing.T) {
	base := sampleUnifiedRequest()
	cases := []struct {
		name   string
		mutate func(*BillingUnifiedCreateOrderRequest)
	}{
		{"empty_sku", func(r *BillingUnifiedCreateOrderRequest) { r.SkuID = "" }},
		{"sku_too_long", func(r *BillingUnifiedCreateOrderRequest) { r.SkuID = string(make([]byte, 65)) }},
		{"zero_quantity", func(r *BillingUnifiedCreateOrderRequest) { r.Quantity = 0 }},
		{"negative_quantity", func(r *BillingUnifiedCreateOrderRequest) { r.Quantity = -5 }},
		{"empty_source_order", func(r *BillingUnifiedCreateOrderRequest) { r.SourceOrderID = "" }},
		{"empty_client_request", func(r *BillingUnifiedCreateOrderRequest) { r.ClientRequestID = "" }},
		{"client_request_too_long", func(r *BillingUnifiedCreateOrderRequest) { r.ClientRequestID = string(make([]byte, 65)) }},
		{"empty_owner_type", func(r *BillingUnifiedCreateOrderRequest) { r.Owner.Type = "" }},
		{"owner_type_too_long", func(r *BillingUnifiedCreateOrderRequest) { r.Owner.Type = string(make([]byte, 17)) }},
		{"empty_owner_id", func(r *BillingUnifiedCreateOrderRequest) { r.Owner.ID = "" }},
		{"owner_id_too_long", func(r *BillingUnifiedCreateOrderRequest) { r.Owner.ID = string(make([]byte, 65)) }},
		{"empty_operator_user_id", func(r *BillingUnifiedCreateOrderRequest) { r.OperatorUserID = "" }},
		{"operator_user_id_too_long", func(r *BillingUnifiedCreateOrderRequest) { r.OperatorUserID = string(make([]byte, 65)) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := base
			tc.mutate(&req)
			_, err := newUnifiedTestClient(t, "http://example.internal", "token-A").CreateUnifiedOrder(context.Background(), req)
			require.Error(t, err)
			var berr *BillingRechargeError
			require.ErrorAs(t, err, &berr)
			assert.Equal(t, BillingErrInvalidArgument, berr.Code)
		})
	}
}

// P1-1 同构（R2 复审口径）：新链路 client 返回 3xx redirect 时也必须不跟随——
// redirect 目标主机永远收不到请求，Token A 绝不泄露到 billing 之外。
func TestUnifiedBillingClient_CreateOrder_RedirectNotFollowed_TokenNotLeaked(t *testing.T) {
	var targetHits int32
	var targetToken string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&targetHits, 1)
		targetToken = r.Header.Get(billingInternalTokenHeader)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer target.Close()

	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer billing.Close()

	c := newUnifiedTestClient(t, billing.URL, "token-A-secret")
	_, err := c.CreateUnifiedOrder(context.Background(), sampleUnifiedRequest())
	require.Error(t, err)
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.False(t, berr.Retryable, "redirect must not be retried")
	assert.Equal(t, int32(0), atomic.LoadInt32(&targetHits), "redirect target must receive NO request; Token A must not leak cross-host")
	assert.Empty(t, targetToken)
}

// TestUnifiedBillingClient_ProductionConstructorWiresSafetyBoundaries 走真实生产
// 构造函数 NewWischoicerUnifiedBillingClient()（#123 复审 I2：M11 CheckRedirect
// 置 nil、M12 token 置空 曾存活）。临时注入 common 全局配置，断言：Token A header
// 来源、禁跟随 redirect（直接调用 CheckRedirect 与真实 302 请求两层）、超时/
// 重试/退避配置。
func TestUnifiedBillingClient_ProductionConstructorWiresSafetyBoundaries(t *testing.T) {
	origBaseURL, origToken, origTimeout := common.WischoicerBillingBaseURL, common.NewApiToBillingServiceToken, common.WischoicerBillingClientTimeoutSeconds
	t.Cleanup(func() {
		common.WischoicerBillingBaseURL = origBaseURL
		common.NewApiToBillingServiceToken = origToken
		common.WischoicerBillingClientTimeoutSeconds = origTimeout
	})

	var targetHits int32
	var targetToken string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&targetHits, 1)
		targetToken = r.Header.Get(billingInternalTokenHeader)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer target.Close()

	var seenToken string
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken = r.Header.Get(billingInternalTokenHeader)
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer billing.Close()

	common.WischoicerBillingBaseURL = billing.URL
	common.NewApiToBillingServiceToken = "token-A-production"
	common.WischoicerBillingClientTimeoutSeconds = 3

	client := NewWischoicerUnifiedBillingClient()
	impl, ok := client.(*httpUnifiedBillingClient)
	require.True(t, ok, "production constructor must return the HTTP implementation")
	assert.Equal(t, billing.URL, impl.baseURL, "base URL must come from common.WischoicerBillingBaseURL")
	assert.Equal(t, "token-A-production", impl.token, "Token A must come from common.NewApiToBillingServiceToken")
	assert.Equal(t, 3*time.Second, impl.httpClient.Timeout, "timeout must come from common.WischoicerBillingClientTimeoutSeconds")
	assert.Equal(t, 2, impl.maxRetries, "production retry budget stays 2")
	assert.Positive(t, impl.backoff)
	require.NotNil(t, impl.httpClient.CheckRedirect, "production client must install a redirect guard")
	redirectErr := impl.httpClient.CheckRedirect(httptest.NewRequest(http.MethodGet, target.URL, nil), nil)
	assert.ErrorIs(t, redirectErr, http.ErrUseLastResponse, "production CheckRedirect must refuse to follow 3xx")

	_, err := client.CreateUnifiedOrder(context.Background(), sampleUnifiedRequest())
	require.Error(t, err)
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.Equal(t, http.StatusFound, berr.HTTPStatus)
	assert.False(t, berr.Retryable)
	assert.Equal(t, "token-A-production", seenToken, "wire header must carry configured Token A")
	assert.Equal(t, int32(0), atomic.LoadInt32(&targetHits), "production redirect guard must keep Token A from the redirect target")
	assert.Empty(t, targetToken)
}

// TestUnifiedBillingClient_ListSkus_ParsesPagedList 钉住字典读取契约：
// GET /internal/billing/skus?page=1&pageSize=100，平铺分页响应。
func TestUnifiedBillingClient_ListSkus_ParsesPagedList(t *testing.T) {
	var seenToken, seenPath, seenQuery, seenMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken, seenPath, seenQuery, seenMethod = r.Header.Get(billingInternalTokenHeader), r.URL.Path, r.URL.RawQuery, r.Method
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"skuId":"sku-quota-topup","productId":"token","orderType":"QUOTA_TOPUP","allowedOwnerTypes":"USER,ORGANIZATION","priceVersionId":"pv1","versionNo":1,"catalogVersionNo":1,"currency":"CNY","unitPriceCents":100,"listPriceCents":100,"benefitSpec":{"kind":"QUOTA_TOPUP","faceUnitCents":100,"baseQuotaPerStep":500000,"bonusQuotaPerStep":0,"minQuantity":1,"maxQuantity":100000,"stepQuantity":1},"benefitSpecHash":"h1","contentHash":"c1"}],"total":1,"page":1,"pageSize":100}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A")
	page, err := c.ListUnifiedSkus(context.Background())
	require.NoError(t, err)
	require.NotNil(t, page)
	require.Len(t, page.Items, 1)
	sku := page.Items[0]
	assert.Equal(t, "sku-quota-topup", sku.SkuID)
	assert.Equal(t, "token", sku.ProductID)
	assert.Equal(t, "QUOTA_TOPUP", sku.OrderType)
	assert.Equal(t, uint64(100), sku.UnitPriceCents)
	require.NotNil(t, sku.BenefitSpec)
	assert.Contains(t, string(sku.BenefitSpec), `"baseQuotaPerStep":500000`)
	assert.Equal(t, 1, page.Total)

	assert.Equal(t, "token-A", seenToken)
	assert.Equal(t, billingUnifiedSkusPath, seenPath)
	assert.Equal(t, http.MethodGet, seenMethod)
	assert.Equal(t, "page=1&pageSize=100", seenQuery)
}

// TestUnifiedBillingClient_ListSkus_ErrorMapped：字典读取失败按平铺错误体映射
// （5xx 可重试；wire 码对齐 billing mapPayOrderError 的 INTERNAL_ERROR）。
func TestUnifiedBillingClient_ListSkus_ErrorMapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":"INTERNAL_ERROR","message":"internal error"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A")
	_, err := c.ListUnifiedSkus(context.Background())
	require.Error(t, err)
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.Equal(t, BillingErrInternalError, berr.Code)
	assert.True(t, berr.Retryable, "5xx must be retryable")
}

// ---------------------------------------------------------------------------
// #125 查单（GET /internal/billing/orders/{orderNo}）与首取码/换码
//（POST .../payment-attempts）
// ---------------------------------------------------------------------------

// TestUnifiedBillingClient_GetOrder_ParsesCanonicalDetail 钉住查单契约：GET 路径
// 携带 Token A，canonical detail 安全子集落入 DTO（ownerId 供 controller 归属
// 校验）；billing 误返的 creditAmount/pricing/skuId 等富化字段不进 DTO。
func TestUnifiedBillingClient_GetOrder_ParsesCanonicalDetail(t *testing.T) {
	var seenToken, seenPath, seenMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken = r.Header.Get(billingInternalTokenHeader)
		seenPath, seenMethod = r.URL.Path, r.Method
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"orderNo":"2A7B9C00000000000000","orderType":"QUOTA_TOPUP","productId":"token","sourceOrderId":"crid-1","ownerType":"USER","ownerId":"7777777777777777","operatorUserId":"7777777777777777","amountCents":23000,"payAmountCents":23000,"currency":"CNY","creditAmount":11500,"aggregateStatus":"PENDING_PAY","createdAt":"2026-12-23T04:30:00Z","paidTime":"","source":"PAY_ORDER","skuId":"sku-quota-topup","quantity":230,"expireTime":"2026-12-23T05:00:00Z","attemptSeq":1,"attemptCount":1,"pricing":{"priceVersionId":"v1"}}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	detail, err := c.GetUnifiedOrder(context.Background(), "2A7B9C00000000000000")
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Equal(t, "2A7B9C00000000000000", detail.OrderNo)
	assert.Equal(t, "7777777777777777", detail.OwnerID, "ownerId is required for the façade ownership check")
	assert.Equal(t, "USER", detail.OwnerType)
	// GH#244 / WIS-1081：订单形态三字段是换码闸的契约输入（billing wire 值逐字）。
	assert.Equal(t, BillingUnifiedOrderTypeQuotaTopup, detail.OrderType)
	assert.Equal(t, BillingUnifiedWalletProductID, detail.ProductID)
	assert.Equal(t, BillingUnifiedOrderSourcePayOrder, detail.Source)
	assert.True(t, detail.IsWalletQuotaTopupOrder())
	assert.Equal(t, "CNY", detail.Currency)
	assert.Equal(t, uint64(23000), detail.AmountCents)
	assert.Equal(t, uint64(23000), detail.PayAmountCents)
	assert.Equal(t, "PENDING_PAY", detail.AggregateStatus)
	assert.Equal(t, "2026-12-23T05:00:00Z", detail.ExpireTime)
	assert.Equal(t, "2026-12-23T04:30:00Z", detail.CreatedAt)
	assert.Empty(t, detail.PaidTime)

	assert.Equal(t, "token-A-secret", seenToken)
	assert.Equal(t, billingUnifiedOrderDetailPath+"2A7B9C00000000000000", seenPath)
	assert.Equal(t, http.MethodGet, seenMethod)
}

// IsWalletQuotaTopupOrder 是换码闸的订单形态判定（GH#244 / WIS-1081）：只有
// QUOTA_TOPUP + token + PAY_ORDER 三者齐备才为 true。同产品下别的单（MEMBERSHIP、
// PRODUCT_MEMBERSHIP）、非 PAY_ORDER 来源的旧钱包原单、他产品单、任一契约字段缺失
// 一律 false——缺字段不猜测。
func TestUnifiedOrderDetail_IsWalletQuotaTopupOrder(t *testing.T) {
	canonical := func() BillingUnifiedOrderDetail {
		return BillingUnifiedOrderDetail{
			OrderType: "QUOTA_TOPUP",
			ProductID: "token",
			Source:    "PAY_ORDER",
		}
	}
	exact := canonical()
	assert.True(t, exact.IsWalletQuotaTopupOrder(), "the exact form this façade creates")
	var missing *BillingUnifiedOrderDetail
	assert.False(t, missing.IsWalletQuotaTopupOrder(), "a nil detail is never a recharge order")

	for name, mutate := range map[string]func(*BillingUnifiedOrderDetail){
		"membership":            func(d *BillingUnifiedOrderDetail) { d.OrderType = "MEMBERSHIP" },
		"product membership":    func(d *BillingUnifiedOrderDetail) { d.OrderType = "PRODUCT_MEMBERSHIP" },
		"entitlement pack":      func(d *BillingUnifiedOrderDetail) { d.OrderType = "ENTITLEMENT_PACK" },
		"case drift":            func(d *BillingUnifiedOrderDetail) { d.OrderType = "quota_topup" },
		"legacy recharge order": func(d *BillingUnifiedOrderDetail) { d.Source = "LEGACY_RECHARGE" },
		"table-name source":     func(d *BillingUnifiedOrderDetail) { d.Source = "pay_orders" },
		"other product":         func(d *BillingUnifiedOrderDetail) { d.ProductID = "entws" },
		"other product (ws)":    func(d *BillingUnifiedOrderDetail) { d.ProductID = "ws" },
		"orderType missing":     func(d *BillingUnifiedOrderDetail) { d.OrderType = "" },
		"productId missing":     func(d *BillingUnifiedOrderDetail) { d.ProductID = "" },
		"source missing":        func(d *BillingUnifiedOrderDetail) { d.Source = "" },
	} {
		detail := canonical()
		mutate(&detail)
		assert.False(t, detail.IsWalletQuotaTopupOrder(), name)
	}
}

// billing 404 ORDER_NOT_FOUND：4xx 业务终态，透传不重试。
func TestUnifiedBillingClient_GetOrder_NotFoundNotRetried(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"ORDER_NOT_FOUND","message":"order not found"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	_, err := c.GetUnifiedOrder(context.Background(), "2A7B9C00000000000000")
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.Equal(t, BillingErrOrderNotFound, berr.Code)
	assert.False(t, berr.Retryable)
	assert.Equal(t, 1, calls, "terminal 4xx must not be retried")
}

// 5xx 查询结果未知：只读幂等路径同语义自动重试。
func TestUnifiedBillingClient_GetOrder_Retries5xx(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"orderNo":"2A7B9C00000000000000","ownerId":"7777777777777777","aggregateStatus":"PENDING_PAY","createdAt":"2026-12-23T04:30:00Z"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	detail, err := c.GetUnifiedOrder(context.Background(), "2A7B9C00000000000000")
	require.NoError(t, err)
	require.NotNil(t, detail)
	assert.Equal(t, 2, calls)
}

// TestUnifiedBillingClient_CreatePaymentAttempt 钉住取码契约：POST
// /internal/billing/orders/{orderNo}/payment-attempts（§E.4 首取码/换码唯一入口），
// 无请求体；201 新码解析 codeUrl/attemptSeq。
func TestUnifiedBillingClient_CreatePaymentAttempt_PostsPath(t *testing.T) {
	var seenToken, seenPath, seenMethod string
	var seenBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken = r.Header.Get(billingInternalTokenHeader)
		seenPath, seenMethod = r.URL.Path, r.Method
		seenBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"orderNo":"2A7B9C00000000000000","attemptSeq":2,"codeUrl":"weixin://wxpay/bizpayurl?pr=x","payAmountCents":23000,"expireTime":"2026-12-23T05:00:00Z","outTradeNo":"SHOULD_NOT_MAP"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	attempt, err := c.CreateUnifiedPaymentAttempt(context.Background(), "2A7B9C00000000000000")
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.False(t, attempt.OrderAlreadyPaid)
	assert.Equal(t, uint32(2), attempt.AttemptSeq)
	assert.Equal(t, "weixin://wxpay/bizpayurl?pr=x", attempt.CodeURL)
	assert.Equal(t, uint64(23000), attempt.PayAmountCents)
	assert.Empty(t, attempt.PaymentStatus, "201 branch carries no payment status")
	assert.Empty(t, attempt.AggregateStatus)

	assert.Equal(t, "token-A-secret", seenToken)
	assert.Equal(t, billingUnifiedOrderDetailPath+"2A7B9C00000000000000"+billingUnifiedOrderAttemptSuffix, seenPath)
	assert.Equal(t, http.MethodPost, seenMethod)
	assert.Empty(t, seenBody, "the switch protocol takes no request body")
}

// TestUnifiedBillingClient_CreatePaymentAttempt_NeverAutoRetries 换码推进不可自动
// 重发：5xx「结果未知」时绝不重试（server 计数必须为 1），决策交调用方。
func TestUnifiedBillingClient_CreatePaymentAttempt_NeverAutoRetries(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"code":"PREPAY_FAILED","message":"wechat prepay failed"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	_, err := c.CreateUnifiedPaymentAttempt(context.Background(), "2A7B9C00000000000000")
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.Equal(t, BillingErrPrepayFailed, berr.Code)
	assert.Equal(t, 1, calls, "a code switch must never be replayed blindly on unknown outcome")
}

// 200 orderAlreadyPaid：已付分支解析 paymentStatus/aggregateStatus，无码字段。
func TestUnifiedBillingClient_CreatePaymentAttempt_AlreadyPaid200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"orderAlreadyPaid":true,"orderNo":"2A7B9C00000000000000","paymentStatus":"PAID","aggregateStatus":"COMPLETED","payAmountCents":23000,"expireTime":"2026-12-23T05:00:00Z"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	attempt, err := c.CreateUnifiedPaymentAttempt(context.Background(), "2A7B9C00000000000000")
	require.NoError(t, err)
	require.NotNil(t, attempt)
	assert.True(t, attempt.OrderAlreadyPaid)
	assert.Equal(t, "PAID", attempt.PaymentStatus)
	assert.Equal(t, "COMPLETED", attempt.AggregateStatus)
	assert.Empty(t, attempt.CodeURL)
	assert.Empty(t, attempt.AttemptSeq)
}

// 409 ATTEMPT_SWITCH_IN_PROGRESS：retryAfter 整型秒镜像 billing 真实调度退避，
// 解析进 RetryAfterSeconds。
func TestUnifiedBillingClient_CreatePaymentAttempt_SwitchingRetryAfterParsed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"ATTEMPT_SWITCH_IN_PROGRESS","message":"the previous payment attempt is still closing; retry shortly","retryAfter":3}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	_, err := c.CreateUnifiedPaymentAttempt(context.Background(), "2A7B9C00000000000000")
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.Equal(t, BillingErrAttemptSwitchInProgress, berr.Code)
	assert.Equal(t, int64(3), berr.RetryAfterSeconds)
}

// 畸形成功响应（200 但既无 codeUrl 也无 orderAlreadyPaid）：结果未知，返回可
// 重试错误交调用方决策，绝不伪造一个空码成功。
func TestUnifiedBillingClient_CreatePaymentAttempt_MalformedSuccessIsUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"orderNo":"2A7B9C00000000000000"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	_, err := c.CreateUnifiedPaymentAttempt(context.Background(), "2A7B9C00000000000000")
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.True(t, berr.Retryable, "malformed success is an unknown outcome")
}

// 本地参数校验：空 / 超长 orderNo 不发请求。
func TestUnifiedBillingClient_CreatePaymentAttempt_AndGet_RejectBadOrderNo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("billing must not be called for a malformed orderNo")
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	for _, orderNo := range []string{"", strings.Repeat("A", 65)} {
		_, err := c.CreateUnifiedPaymentAttempt(context.Background(), orderNo)
		var berr *BillingRechargeError
		require.ErrorAs(t, err, &berr, "orderNo %q", orderNo)
		assert.Equal(t, BillingErrInvalidArgument, berr.Code)

		_, err = c.GetUnifiedOrder(context.Background(), orderNo)
		require.ErrorAs(t, err, &berr, "orderNo %q", orderNo)
		assert.Equal(t, BillingErrInvalidArgument, berr.Code)
	}
}

// #125 R1（S07/S08）：billing 返回空 detail / 空 orderNo 属「结果未知」，
// 必须上抛可重试错误，绝不把空投影当成功交给调用方。
func TestUnifiedBillingClient_GetOrder_EmptyDetailIsUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	_, err := c.GetUnifiedOrder(context.Background(), "2A7B9C00000000000000")
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.True(t, berr.Retryable, "empty detail is an unknown outcome, never a success")
}

func TestUnifiedBillingClient_CreatePaymentAttempt_EmptyOrderNoIsUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"attemptSeq":1,"codeUrl":"weixin://wxpay/bizpayurl?pr=x"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	_, err := c.CreateUnifiedPaymentAttempt(context.Background(), "2A7B9C00000000000000")
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.True(t, berr.Retryable, "missing orderNo in a 201 is an unknown outcome")
}

// ---------------------------------------------------------------------------
// #244 钱包只读历史链 client（service/wischoicer_wallet_read_client.go）
// ---------------------------------------------------------------------------

func newWalletReadTestClient(t *testing.T, baseURL, token string) *httpWalletReadClient {
	t.Helper()
	return &httpWalletReadClient{core: newUnifiedTestClient(t, baseURL, token)}
}

// TestWalletReadClient_ListSendsWalletSlotAndOwner 钉住只读列表的线上契约：
// GET /internal/billing/wallet-orders，查询串恰为 newApiUserId/cursor/limit 三个键
// （无 cursor 时该键不出现），X-Internal-Service-Token 恰一行且是钱包只读发送槽——
// 不是 Token A；响应是平铺 {items,nextCursor}。
func TestWalletReadClient_ListSendsWalletSlotAndOwner(t *testing.T) {
	var seenToken, seenPath, seenQuery, seenMethod string
	var tokenLines, hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		seenToken, seenPath, seenQuery, seenMethod = r.Header.Get(billingInternalTokenHeader), r.URL.Path, r.URL.RawQuery, r.Method
		tokenLines = len(r.Header.Values(billingInternalTokenHeader))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[{"orderNo":"LEG-1","amountCents":1000,"currency":"CNY","status":"PENDING_PAYMENT","createTime":1700000000,"expireTime":1700000900,"payAmountCents":900,"discountBasisPoints":9000}],"nextCursor":"w1.abc.def"}`))
	}))
	defer srv.Close()

	c := newWalletReadTestClient(t, srv.URL, "wallet-read-slot")
	page, err := c.ListWalletOrders(context.Background(), 42, "w1.prev.sig", 7)
	require.NoError(t, err)
	require.NotNil(t, page)
	assert.Equal(t, http.MethodGet, seenMethod)
	assert.Equal(t, billingWalletOrdersPath, seenPath)
	assert.Equal(t, "wallet-read-slot", seenToken, "the wire header must carry the wallet read slot, not Token A")
	assert.Equal(t, 1, tokenLines, "exactly one credential header line")
	q, err := url.ParseQuery(seenQuery)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"newApiUserId": {"42"}, "cursor": {"w1.prev.sig"}, "limit": {"7"}}, map[string][]string(q),
		"the owner id is injected by new-api; no other key is ever sent")
	assert.Equal(t, "w1.abc.def", page.NextCursor)
	require.Len(t, page.Items, 1)
	first := page.Items[0]
	assert.Equal(t, "LEG-1", first.OrderNo)
	assert.Equal(t, int64(1000), first.AmountCents)
	assert.Equal(t, uint64(900), first.PayAmountCents)
	assert.Equal(t, uint32(9000), first.DiscountBasisPoints)
	assert.Equal(t, int64(1700000000), first.CreateTime)
	assert.Empty(t, first.CodeURL, "billing's list contract carries no code")

	// 首页（无 cursor）：查询串只有 newApiUserId 与 limit。
	page, err = c.ListWalletOrders(context.Background(), 42, "", BillingWalletOrderMaxLimit)
	require.NoError(t, err)
	q, err = url.ParseQuery(seenQuery)
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"newApiUserId": {"42"}, "limit": {"50"}}, map[string][]string(q))
	assert.Equal(t, 2, hits)
}

// TestWalletReadClient_GetSendsOwnerAndEscapesPath 钉住只读详情契约：
// GET /internal/billing/wallet-orders/{orderNo}?newApiUserId=，单号做路径转义。
func TestWalletReadClient_GetSendsOwnerAndEscapesPath(t *testing.T) {
	var seenToken, seenPath, seenQuery, seenMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken, seenPath, seenQuery, seenMethod = r.Header.Get(billingInternalTokenHeader), r.URL.EscapedPath(), r.URL.RawQuery, r.Method
		_, _ = w.Write([]byte(`{"orderNo":"LEG 1","amountCents":1000,"currency":"CNY","status":"PENDING_PAYMENT","createTime":1700000000,"codeUrl":"weixin://wxpay/bizpayurl?pr=x","expireTime":1700000900}`))
	}))
	defer srv.Close()

	c := newWalletReadTestClient(t, srv.URL, "wallet-read-slot")
	order, err := c.GetWalletOrder(context.Background(), "LEG 1", 42)
	require.NoError(t, err)
	require.NotNil(t, order)
	assert.Equal(t, http.MethodGet, seenMethod)
	assert.Equal(t, billingWalletOrdersPath+"/LEG%201", seenPath)
	assert.Equal(t, "newApiUserId=42", seenQuery)
	assert.Equal(t, "wallet-read-slot", seenToken)
	assert.Equal(t, "LEG 1", order.OrderNo)
	assert.Equal(t, "weixin://wxpay/bizpayurl?pr=x", order.CodeURL, "the detail may carry the stored code")
}

// TestWalletReadClient_FailureOutcomes 钉住只读链的失败口径：404 ORDER_NOT_FOUND、
// 400 INVALID_ARGUMENT、401、405 是终态（不重试）；503 可重试且同路径重试到预算用尽；
// 无 JSON 错误体的 404 保持空码，绝不推断成 ORDER_NOT_FOUND。
func TestWalletReadClient_FailureOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		status    int
		body      string
		wantCode  string
		retryable bool
		wantHits  int
	}{
		"order not found":       {http.StatusNotFound, `{"code":"ORDER_NOT_FOUND","message":"order not found"}`, BillingErrOrderNotFound, false, 1},
		"invalid cursor":        {http.StatusBadRequest, `{"code":"INVALID_ARGUMENT","message":"invalid argument"}`, BillingErrInvalidArgument, false, 1},
		"slot rejected":         {http.StatusUnauthorized, `{"code":"UNAUTHORIZED","message":"missing or invalid internal service token"}`, BillingErrUnauthorized, false, 1},
		"method not allowed":    {http.StatusMethodNotAllowed, `{"code":"METHOD_NOT_ALLOWED","message":"only GET is allowed"}`, "METHOD_NOT_ALLOWED", false, 1},
		"read chain disabled":   {http.StatusServiceUnavailable, `{"code":"WALLET_READ_UNAVAILABLE","message":"wallet read-only history is not available"}`, "WALLET_READ_UNAVAILABLE", true, 3},
		"route absent upstream": {http.StatusNotFound, `404 page not found`, "", false, 1},
	} {
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))
		c := newWalletReadTestClient(t, srv.URL, "wallet-read-slot")
		_, err := c.GetWalletOrder(context.Background(), "LEG-1", 42)
		var berr *BillingRechargeError
		require.ErrorAs(t, err, &berr, name)
		assert.Equal(t, tc.status, berr.HTTPStatus, name)
		assert.Equal(t, tc.wantCode, berr.Code, name)
		assert.Equal(t, tc.retryable, berr.Retryable, name)
		assert.Equal(t, tc.wantHits, hits, "%s: retry budget", name)
		srv.Close()
	}
}

// TestWalletReadClient_RedirectNotFollowed_SlotNotLeaked：billing 返回 3xx 时不跟随，
// 发送槽绝不随 redirect 出 billing（与 Token A client 同一安全边界）。
func TestWalletReadClient_RedirectNotFollowed_SlotNotLeaked(t *testing.T) {
	var targetHits int32
	var targetToken string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&targetHits, 1)
		targetToken = r.Header.Get(billingInternalTokenHeader)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer target.Close()
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer billing.Close()

	c := newWalletReadTestClient(t, billing.URL, "wallet-read-slot")
	_, err := c.ListWalletOrders(context.Background(), 42, "", 20)
	require.Error(t, err)
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.Equal(t, http.StatusFound, berr.HTTPStatus)
	assert.False(t, berr.Retryable)
	assert.Equal(t, int32(0), atomic.LoadInt32(&targetHits), "the redirect target must receive NO request")
	assert.Empty(t, targetToken)
}

// TestWalletReadClient_ProductionConstructorUsesWalletSlot 走真实生产构造函数：发送
// 凭据必须是 common.WischoicerBillingWalletReadToken（换成 Token A 即泄露旧链身份），
// 基址复用已校验的 billing 基址，超时 / 重试 / 禁跟随 redirect 与其他 client 同源。
func TestWalletReadClient_ProductionConstructorUsesWalletSlot(t *testing.T) {
	origBaseURL := common.WischoicerBillingBaseURL
	origTokenA := common.NewApiToBillingServiceToken
	origSlot := common.WischoicerBillingWalletReadToken
	origTimeout := common.WischoicerBillingClientTimeoutSeconds
	t.Cleanup(func() {
		common.WischoicerBillingBaseURL = origBaseURL
		common.NewApiToBillingServiceToken = origTokenA
		common.WischoicerBillingWalletReadToken = origSlot
		common.WischoicerBillingClientTimeoutSeconds = origTimeout
	})

	var targetHits int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&targetHits, 1)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer target.Close()
	var seenToken string
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken = r.Header.Get(billingInternalTokenHeader)
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer billing.Close()

	common.WischoicerBillingBaseURL = billing.URL
	common.NewApiToBillingServiceToken = "token-A-production"
	common.WischoicerBillingWalletReadToken = "wallet-read-production"
	common.WischoicerBillingClientTimeoutSeconds = 3

	client := NewWischoicerWalletReadClient()
	impl, ok := client.(*httpWalletReadClient)
	require.True(t, ok, "production constructor must return the HTTP implementation")
	assert.Equal(t, billing.URL, impl.core.baseURL, "base URL must be the validated billing base URL")
	assert.Equal(t, "wallet-read-production", impl.core.token, "the sending credential must be the wallet read slot")
	assert.NotEqual(t, common.NewApiToBillingServiceToken, impl.core.token)
	assert.Equal(t, 3*time.Second, impl.core.httpClient.Timeout)
	assert.Equal(t, 2, impl.core.maxRetries)
	require.NotNil(t, impl.core.httpClient.CheckRedirect)
	assert.ErrorIs(t, impl.core.httpClient.CheckRedirect(httptest.NewRequest(http.MethodGet, target.URL, nil), nil), http.ErrUseLastResponse)

	_, err := client.GetWalletOrder(context.Background(), "LEG-1", 42)
	require.Error(t, err)
	assert.Equal(t, "wallet-read-production", seenToken, "the wire header must carry the wallet read slot")
	assert.Equal(t, int32(0), atomic.LoadInt32(&targetHits), "the redirect guard must keep the slot from the redirect target")
}

// TestWalletReadClient_LocalValidationRejectsBeforeDialing：明显非法的入参在本地
// 拒绝（400 INVALID_ARGUMENT），绝不发出站请求。
func TestWalletReadClient_LocalValidationRejectsBeforeDialing(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()
	c := newWalletReadTestClient(t, srv.URL, "wallet-read-slot")

	for name, call := range map[string]func() error{
		"zero wallet":     func() error { _, err := c.ListWalletOrders(context.Background(), 0, "", 20); return err },
		"negative wallet": func() error { _, err := c.ListWalletOrders(context.Background(), -1, "", 20); return err },
		"zero limit":      func() error { _, err := c.ListWalletOrders(context.Background(), 42, "", 0); return err },
		"limit above the cap": func() error {
			_, err := c.ListWalletOrders(context.Background(), 42, "", BillingWalletOrderMaxLimit+1)
			return err
		},
		"oversized cursor": func() error {
			_, err := c.ListWalletOrders(context.Background(), 42, strings.Repeat("c", billingWalletCursorMaxLen+1), 20)
			return err
		},
		"empty order number": func() error { _, err := c.GetWalletOrder(context.Background(), "", 42); return err },
		"oversized order number": func() error {
			_, err := c.GetWalletOrder(context.Background(), strings.Repeat("L", billingUnifiedMaxKeyLen+1), 42)
			return err
		},
		"detail without wallet": func() error { _, err := c.GetWalletOrder(context.Background(), "LEG-1", 0); return err },
	} {
		err := call()
		var berr *BillingRechargeError
		require.ErrorAs(t, err, &berr, name)
		assert.Equal(t, BillingErrInvalidArgument, berr.Code, name)
		assert.False(t, berr.Retryable, name)
	}
	assert.Zero(t, hits, "locally rejected input must never reach billing")
}

// TestWalletReadClient_EmptySuccessIsUnknown：2xx 但没有资源对象（或列表缺 items）的
// 响应按「结果未知」上抛（可重试），绝不把损坏的响应当成空历史或空订单；items 为空
// 数组的合法空页照常返回。
func TestWalletReadClient_EmptySuccessIsUnknown(t *testing.T) {
	for _, body := range []string{``, `null`, `{}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		c := newWalletReadTestClient(t, srv.URL, "wallet-read-slot")
		_, err := c.GetWalletOrder(context.Background(), "LEG-1", 42)
		var berr *BillingRechargeError
		require.ErrorAs(t, err, &berr, "detail body %q", body)
		assert.True(t, berr.Retryable, "detail body %q: an empty detail is an unknown result", body)

		_, err = c.ListWalletOrders(context.Background(), 42, "", 20)
		require.ErrorAs(t, err, &berr, "list body %q", body)
		assert.True(t, berr.Retryable, "list body %q: an empty page is an unknown result", body)
		srv.Close()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"items":[],"nextCursor":""}`))
	}))
	defer srv.Close()
	c := newWalletReadTestClient(t, srv.URL, "wallet-read-slot")
	page, err := c.ListWalletOrders(context.Background(), 42, "", 20)
	require.NoError(t, err)
	require.NotNil(t, page)
	assert.NotNil(t, page.Items, "an empty page is an empty array, never nil")
	assert.Empty(t, page.Items)
}
