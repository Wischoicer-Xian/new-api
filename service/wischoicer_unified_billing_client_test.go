package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newUnifiedTestClient 构造一个直连 httptest server 的统一链路 client（#123），
// backoff 极小以加速重试路径测试；httpClient 镜像生产构造（含禁止 redirect 的
// CheckRedirect），让测试覆盖真实行为。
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

// TestUnifiedBillingClient_CreateOrder_SendsFlatBodyWithTokenA 钉住新链路建单契约：
// POST /internal/billing/orders，X-Internal-Service-Token（Token A，billing 以
// productId="token" 兼容位注入绑定表），body 平铺 {skuId, quantity, sourceOrderId,
// clientRequestId, owner{type,id}}——绝不携带任何价格/权益覆盖字段（billing 对
// amountCents/quota/credit 等键显式 400 拒单，且这是 #116 的硬性契约）。响应是
// WAC 平铺资源对象（无 {success,data} 信封）。
func TestUnifiedBillingClient_CreateOrder_SendsFlatBodyWithTokenA(t *testing.T) {
	var seenToken, seenPath, seenMethod string
	var seenBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToken = r.Header.Get(billingInternalTokenHeader)
		seenPath, seenMethod = r.URL.Path, r.Method
		seenBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"orderNo":"2A7B9C00000000000000","fulfillmentId":"2A7B9C00000000000000","skuId":"sku-quota-topup","quantity":23,"currency":"CNY","amountCents":2300,"payAmountCents":2300,"creditAmount":11500,"paymentStatus":"PENDING","aggregateStatus":"PENDING_PAYMENT","expireTime":"2026-12-23T05:00:00Z","createdAt":"2026-12-23T04:30:00Z","snapshot":{"unitPriceCents":100},"quota":999}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A-secret")
	order, err := c.CreateUnifiedOrder(context.Background(), BillingUnifiedCreateOrderRequest{
		SkuID:           "sku-quota-topup",
		Quantity:        23,
		SourceOrderID:   "wallet-crid-1",
		ClientRequestID: "crid-1",
		Owner:           BillingUnifiedOwner{Type: "USER", ID: "42"},
	})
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
	assert.Equal(t, "PENDING", order.PaymentStatus)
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
	assert.JSONEq(t, `{"type":"USER","id":"42"}`, string(sent["owner"]))
	// 价格/权益覆盖字段绝不出现——billing 收到即 400 拒单（fail-closed 契约）。
	for _, forbidden := range []string{"amountCents", "amount", "payAmount", "price", "unitPrice",
		"discount", "quota", "credit", "creditAmount", "benefit", "benefitSpec", "level", "durationDays"} {
		assert.NotContains(t, sent, forbidden, "price/benefit override key %q must never be sent", forbidden)
	}
}

// TestUnifiedBillingClient_CreateOrder_FlatErrorBodies 钉住新链路平铺错误体映射：
// billing 新链是 WAC 平铺 {code,message}（无信封），4xx 业务终态不重试。
func TestUnifiedBillingClient_CreateOrder_FlatErrorBodies(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		body       string
		wantCode   string
		retryable  bool
		wantapsint int32
	}{
		{"price_not_available", http.StatusConflict, `{"code":"PRICE_NOT_AVAILABLE","message":"no active version"}`, "PRICE_NOT_AVAILABLE", false, 1},
		{"invalid_argument", http.StatusBadRequest, `{"code":"INVALID_ARGUMENT","message":"unknown field"}`, "INVALID_ARGUMENT", false, 1},
		{"unauthorized", http.StatusUnauthorized, `{"code":"UNAUTHORIZED","message":"bad token"}`, "UNAUTHORIZED", false, 1},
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
			_, err := c.CreateUnifiedOrder(context.Background(), BillingUnifiedCreateOrderRequest{
				SkuID: "sku", Quantity: 1, SourceOrderID: "s", ClientRequestID: "c",
				Owner: BillingUnifiedOwner{Type: "USER", ID: "1"},
			})
			require.Error(t, err)
			var berr *BillingRechargeError
			require.ErrorAs(t, err, &berr)
			assert.Equal(t, tc.wantCode, berr.Code)
			assert.Equal(t, tc.retryable, berr.Retryable)
			assert.Equal(t, tc.wantapsint, atomic.LoadInt32(&attempts), "4xx terminal must not retry")
		})
	}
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
		_, _ = w.Write([]byte(`{"orderNo":"ORD-RETRY","skuId":"sku","quantity":1,"currency":"CNY","amountCents":100,"payAmountCents":100,"paymentStatus":"PENDING","aggregateStatus":"PENDING_PAYMENT"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A")
	order, err := c.CreateUnifiedOrder(context.Background(), BillingUnifiedCreateOrderRequest{
		SkuID: "sku", Quantity: 1, SourceOrderID: "wallet-same", ClientRequestID: "same-crid",
		Owner: BillingUnifiedOwner{Type: "USER", ID: "7"},
	})
	require.NoError(t, err)
	require.Equal(t, "ORD-RETRY", order.OrderNo)
	assert.GreaterOrEqual(t, atomic.LoadInt32(&attempts), int32(2), "must retry on 5xx")

	var sent BillingUnifiedCreateOrderRequest
	require.NoError(t, common.Unmarshal(lastBody, &sent))
	assert.Equal(t, "same-crid", sent.ClientRequestID)
	assert.Equal(t, "wallet-same", sent.SourceOrderID, "retry must reuse the same source order id")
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
		_, err := c.CreateUnifiedOrder(context.Background(), BillingUnifiedCreateOrderRequest{
			SkuID: "sku", Quantity: 1, SourceOrderID: "s", ClientRequestID: "c",
			Owner: BillingUnifiedOwner{Type: "USER", ID: "1"},
		})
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
		_, err := c.CreateUnifiedOrder(context.Background(), BillingUnifiedCreateOrderRequest{
			SkuID: "sku", Quantity: 1, SourceOrderID: "s", ClientRequestID: "c",
			Owner: BillingUnifiedOwner{Type: "USER", ID: "1"},
		})
		require.Error(t, err)
		var berr *BillingRechargeError
		require.ErrorAs(t, err, &berr)
		assert.True(t, berr.Retryable, "non-JSON response must be retryable")
	})
}

// TestUnifiedBillingClient_CreateOrder_InvalidArgumentsRejectedLocally：明显无效的
// 请求在本地拒绝（INVALID_ARGUMENT），不发 HTTP。
func TestUnifiedBillingClient_CreateOrder_InvalidArgumentsRejectedLocally(t *testing.T) {
	cases := []BillingUnifiedCreateOrderRequest{
		{SkuID: "", Quantity: 1, SourceOrderID: "s", ClientRequestID: "c", Owner: BillingUnifiedOwner{Type: "USER", ID: "1"}},
		{SkuID: "sku", Quantity: 0, SourceOrderID: "s", ClientRequestID: "c", Owner: BillingUnifiedOwner{Type: "USER", ID: "1"}},
		{SkuID: "sku", Quantity: -5, SourceOrderID: "s", ClientRequestID: "c", Owner: BillingUnifiedOwner{Type: "USER", ID: "1"}},
		{SkuID: "sku", Quantity: 1, SourceOrderID: "", ClientRequestID: "c", Owner: BillingUnifiedOwner{Type: "USER", ID: "1"}},
		{SkuID: "sku", Quantity: 1, SourceOrderID: "s", ClientRequestID: "", Owner: BillingUnifiedOwner{Type: "USER", ID: "1"}},
		{SkuID: "sku", Quantity: 1, SourceOrderID: "s", ClientRequestID: string(make([]byte, 65)), Owner: BillingUnifiedOwner{Type: "USER", ID: "1"}},
		{SkuID: "sku", Quantity: 1, SourceOrderID: "s", ClientRequestID: "c", Owner: BillingUnifiedOwner{Type: "", ID: "1"}},
		{SkuID: "sku", Quantity: 1, SourceOrderID: "s", ClientRequestID: "c", Owner: BillingUnifiedOwner{Type: "USER", ID: ""}},
	}
	for i, tc := range cases {
		_, err := newUnifiedTestClient(t, "http://example.internal", "token-A").CreateUnifiedOrder(context.Background(), tc)
		require.Error(t, err, "case %d", i)
		var berr *BillingRechargeError
		require.ErrorAs(t, err, &berr)
		assert.Equal(t, BillingErrInvalidArgument, berr.Code, "case %d", i)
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
	_, err := c.CreateUnifiedOrder(context.Background(), BillingUnifiedCreateOrderRequest{
		SkuID: "sku", Quantity: 1, SourceOrderID: "s", ClientRequestID: "c",
		Owner: BillingUnifiedOwner{Type: "USER", ID: "1"},
	})
	require.Error(t, err)
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.False(t, berr.Retryable, "redirect must not be retried")
	assert.Equal(t, int32(0), atomic.LoadInt32(&targetHits), "redirect target must receive NO request; Token A must not leak cross-host")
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

// TestUnifiedBillingClient_ListSkus_ErrorMapped：字典读取失败按平铺错误体映射。
func TestUnifiedBillingClient_ListSkus_ErrorMapped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"code":"INTERNAL","message":"catalog unavailable"}`))
	}))
	defer srv.Close()

	c := newUnifiedTestClient(t, srv.URL, "token-A")
	_, err := c.ListUnifiedSkus(context.Background())
	require.Error(t, err)
	var berr *BillingRechargeError
	require.ErrorAs(t, err, &berr)
	assert.Equal(t, "INTERNAL", berr.Code)
	assert.True(t, berr.Retryable, "5xx must be retryable")
}
