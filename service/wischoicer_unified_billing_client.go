package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// ---------------------------------------------------------------------------
// Wischoicer 统一收银台 billing client（#123）— new-api → billing 新链路
// ---------------------------------------------------------------------------
//
// 该 client 调 billing 统一收银台新链路内部接口（#117/#119，origin/develop 84c24aef+）：
// POST /internal/billing/orders（skuId+quantity 建单，Billing 按 ACTIVE 价目版本
// 计价并冻结快照）与 GET /internal/billing/skus（SKU 字典）。鉴权复用同一
// X-Internal-Service-Token（Token A current）——billing 侧把 Token A 作为
// productId="token" 的兼容位注入内部链绑定表，无新增 secret（subtract before you add）。
//
// 与旧 Token A client（wischoicer_billing_client.go，/internal/new-api/v1/*）的差异：
//   - 协议是 WAC 平铺：成功直接返回资源对象，失败返回平铺 {code,message}，
//     绝无 {success,data} 信封（§L.1 4) #116 覆盖表）。
//   - 幂等键由 Billing 按 (boundProductId, clientRequestId) 与
//     (boundProductId, sourceOrderId) 双层判定；同键重试返回原订单。
//   - 金额/权益完全由 Billing 按 SKU 版本 benefitSpec 计算——请求体绝不携带任何
//     价格/覆盖字段（billing 对此类键一律 400 拒单，fail-closed）。
//
// 关键不变量（与旧 client 同源）：
//   - Token A 绝不写入日志/响应/tracing；3xx redirect 不跟随（Token 不出 billing）。
//   - 429/5xx/网络超时/空坏响应视为「结果未知」，同幂等键重试；4xx 业务终态不重试。
//   - billing 即便误返 quota/快照明细，本文件 DTO 无对应字段，反序列化静默丢弃，
//     绝不回流到浏览器。

// BillingUnifiedOwner 是 §A.1 的 {type,id} 归属主体。钱包 façade 恒为
// {type:"USER", id:<统一账号自然人 ID>}：id 由 UserAuth 本地 user_id 经
// wischoicer_identities 解析（16 位十六进制，契约 §3），绝不来自浏览器，也绝不
// 回退 new-api 本地钱包 ID（#123 复审 B2）。
type BillingUnifiedOwner struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// BillingUnifiedCreateOrderRequest 是 POST /internal/billing/orders 的请求体，
// 与 billing PR #26 createRequestKeys 白名单及 validateShape 必填约束对齐
// （skuId/quantity/sourceOrderId/clientRequestId/owner/operatorUserId）。刻意不含
// businessBatchId/expectedPriceVersionId/productId——钱包场景一次一单，价格锁定
// 交给 Billing。operatorUserId（§A.1 必传）记录实际操作的自然人，仅用于审计；
// 钱包 façade 为登录用户本人，与 owner.id 同一自然人 ID。
type BillingUnifiedCreateOrderRequest struct {
	SkuID           string              `json:"skuId"`
	Quantity        int64               `json:"quantity"`
	SourceOrderID   string              `json:"sourceOrderId"`
	ClientRequestID string              `json:"clientRequestId"`
	Owner           BillingUnifiedOwner `json:"owner"`
	OperatorUserID  string              `json:"operatorUserId"`
}

// BillingUnifiedOrder 是新链路建单返回的订单视图安全子集（对齐 billing
// payorder.OrderView）。无 Quota/快照明细字段：billing 误返即被丢弃。
type BillingUnifiedOrder struct {
	OrderNo         string  `json:"orderNo"`
	SkuID           string  `json:"skuId"`
	Quantity        uint32  `json:"quantity"`
	Currency        string  `json:"currency"`
	AmountCents     uint64  `json:"amountCents"`
	PayAmountCents  uint64  `json:"payAmountCents"`
	CreditAmount    *uint64 `json:"creditAmount,omitempty"`
	PaymentStatus   string  `json:"paymentStatus"`
	AggregateStatus string  `json:"aggregateStatus"`
	// ExpireTime / CreatedAt 是 billing 侧 RFC 3339 UTC 字符串（WAC-307）；
	// 投影给浏览器前由 controller 换算为 Unix 秒（钱包 façade 冻结口径）。
	ExpireTime string `json:"expireTime"`
	CreatedAt  string `json:"createdAt"`
}

// BillingUnifiedSku 是 SKU 字典条目安全子集（对齐 billing SkuCatalogDTO）。
type BillingUnifiedSku struct {
	SkuID          string          `json:"skuId"`
	ProductID      string          `json:"productId"`
	OrderType      string          `json:"orderType"`
	Currency       string          `json:"currency"`
	UnitPriceCents uint64          `json:"unitPriceCents"`
	BenefitSpec    json.RawMessage `json:"benefitSpec"`
}

// BillingUnifiedSkuPage 是字典分页响应（billing pagedListResponse）。
type BillingUnifiedSkuPage struct {
	Items    []BillingUnifiedSku `json:"items"`
	Total    int                 `json:"total"`
	Page     int                 `json:"page"`
	PageSize int                 `json:"pageSize"`
}

// 新链路可能返回的业务错误码（内部判定用；真实线码全集对齐 billing
// internal/api/handler/internal_payorders.go mapPayOrderError，PR #26 head
// a7998280）。controller 侧另建 unified 专用映射表决定对客码，绝不原样透传。
const (
	BillingErrPriceOverrideForbidden   = "PRICE_OVERRIDE_FORBIDDEN"
	BillingErrBenefitOverrideForbidden = "BENEFIT_OVERRIDE_FORBIDDEN"
	BillingErrWalletOverrideForbidden  = "WALLET_OVERRIDE_FORBIDDEN"
	BillingErrWalletMappingNotFound    = "WALLET_MAPPING_NOT_FOUND"
	BillingErrMappingUnavailable       = "MAPPING_UNAVAILABLE"
	BillingErrOwnerTypeUnsupported     = "OWNER_TYPE_UNSUPPORTED"
	BillingErrProductTokenMismatch     = "PRODUCT_TOKEN_MISMATCH"
	BillingErrProductNotEnabled        = "PRODUCT_NOT_ENABLED"
	BillingErrBusinessOrderConflict    = "BUSINESS_ORDER_CONFLICT"
	BillingErrPriceNotAvailable        = "PRICE_NOT_AVAILABLE"
	BillingErrPriceVersionChanged      = "PRICE_VERSION_CHANGED"
	BillingErrPriceHashMismatch        = "PRICE_HASH_MISMATCH"
	BillingErrInternalError            = "INTERNAL_ERROR"
)

const (
	// billingUnifiedCreateOrderPath / billingUnifiedSkusPath 是 billing 新链路
	// 内部接口路径（WAC 去 /v1：/internal/billing 直接挂子路径）。
	billingUnifiedCreateOrderPath = "/internal/billing/orders"
	billingUnifiedSkusPath        = "/internal/billing/skus"
	// 字典条目数远小于 100，单页取全即可；billing 若收紧上限会在响应里分页。
	billingUnifiedSkusPageSize = 100
	billingUnifiedMaxKeyLen    = 64
	// billing validateShape ownerType 上限 16（钱包 façade 恒 "USER"）。
	billingUnifiedOwnerTypeMaxLen = 16
)

// WischoicerUnifiedBillingClient 是 new-api 调 billing 新链路的 client 契约。
// 与旧 WischoicerBillingClient 刻意保持独立接口：旧接口实现（含测试 mock）
// 不受新方法影响，两条链路可以独立回退。
type WischoicerUnifiedBillingClient interface {
	CreateUnifiedOrder(ctx context.Context, req BillingUnifiedCreateOrderRequest) (*BillingUnifiedOrder, error)
	ListUnifiedSkus(ctx context.Context) (*BillingUnifiedSkuPage, error)
}

// httpUnifiedBillingClient 是 WischoicerUnifiedBillingClient 的 HTTP 实现。
type httpUnifiedBillingClient struct {
	baseURL    string
	token      string // Token A current，发送时使用；绝不写入日志/响应/tracing
	httpClient *http.Client
	maxRetries int
	backoff    time.Duration
}

// NewWischoicerUnifiedBillingClient 用解析后的 Token A current + billing 基址构造
// 新链路 client。复用旧链路的配置解析与 fail-closed 前提
// （WischoicerWalletRechargeEnabled：Token A current 与 loopback 基址齐备），
// 新链路路由是否挂载再叠加 WischoicerUnifiedRechargeEnabled 开关。
func NewWischoicerUnifiedBillingClient() WischoicerUnifiedBillingClient {
	return &httpUnifiedBillingClient{
		baseURL: common.WischoicerBillingBaseURL,
		token:   common.NewApiToBillingServiceToken,
		httpClient: &http.Client{
			Timeout: time.Duration(common.WischoicerBillingClientTimeoutSeconds) * time.Second,
			// 与旧 client 同一安全边界：禁止跟随 redirect，X-Internal-Service-Token
			// 不随 30x 转发到 billing 之外的主机。
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		maxRetries: 2,
		backoff:    150 * time.Millisecond,
	}
}

// CreateUnifiedOrder 调 billing 新链路建单。同 (boundProductId, clientRequestId /
// sourceOrderId) 幂等返回原订单（billing 双层键），绝不新建。
func (c *httpUnifiedBillingClient) CreateUnifiedOrder(ctx context.Context, req BillingUnifiedCreateOrderRequest) (*BillingUnifiedOrder, error) {
	if req.SkuID == "" || len(req.SkuID) > billingUnifiedMaxKeyLen {
		return nil, &BillingRechargeError{Code: BillingErrInvalidArgument}
	}
	if req.Quantity <= 0 {
		return nil, &BillingRechargeError{Code: BillingErrInvalidArgument}
	}
	if req.SourceOrderID == "" || len(req.SourceOrderID) > billingUnifiedMaxKeyLen ||
		req.ClientRequestID == "" || len(req.ClientRequestID) > billingUnifiedMaxKeyLen {
		return nil, &BillingRechargeError{Code: BillingErrInvalidArgument}
	}
	if req.Owner.Type == "" || len(req.Owner.Type) > billingUnifiedOwnerTypeMaxLen ||
		req.Owner.ID == "" || len(req.Owner.ID) > billingUnifiedMaxKeyLen {
		return nil, &BillingRechargeError{Code: BillingErrInvalidArgument}
	}
	if req.OperatorUserID == "" || len(req.OperatorUserID) > billingUnifiedMaxKeyLen {
		return nil, &BillingRechargeError{Code: BillingErrInvalidArgument}
	}

	body, err := common.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal unified create order request: %w", err)
	}

	var order *BillingUnifiedOrder
	if err := c.doUnifiedWithRetry(ctx, http.MethodPost, billingUnifiedCreateOrderPath, body, &order); err != nil {
		return nil, err
	}
	if order == nil || order.OrderNo == "" {
		// billing 契约必须返回 orderNo；空响应按结果未知处理（可重试）。
		return nil, &BillingRechargeError{Message: "empty orderNo in unified create response", Retryable: true}
	}
	return order, nil
}

// ListUnifiedSkus 读取 SKU 字典第一页（条目远小于单页上限）。
func (c *httpUnifiedBillingClient) ListUnifiedSkus(ctx context.Context) (*BillingUnifiedSkuPage, error) {
	q := url.Values{}
	q.Set("page", "1")
	q.Set("pageSize", fmt.Sprintf("%d", billingUnifiedSkusPageSize))
	var page *BillingUnifiedSkuPage
	if err := c.doUnifiedWithRetry(ctx, http.MethodGet, billingUnifiedSkusPath+"?"+q.Encode(), nil, &page); err != nil {
		return nil, err
	}
	if page == nil {
		return nil, &BillingRechargeError{Message: "empty unified skus response", Retryable: true}
	}
	return page, nil
}

// billingFlatError 是 billing 新链路的平铺错误体（WAC-401：{code,message}）。
type billingFlatError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// doUnifiedWithRetry 执行一次（带重试）HTTP 调用，按 WAC 平铺协议解析。
//   - 2xx：body 直接 Unmarshal 到 into（无信封）。
//   - 非 2xx：解析平铺 {code,message}；429/5xx/网络/超时/坏响应可重试（同幂等键），
//     其余 4xx 业务终态不重试。
//   - 3xx：不跟随（Token 不出 billing），非可重试。
func (c *httpUnifiedBillingClient) doUnifiedWithRetry(ctx context.Context, method, pathWithQuery string, body []byte, into any) error {
	fullURL := c.baseURL + pathWithQuery

	var lastErr error
	attempts := 1 + c.maxRetries
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			// 指数退避：同幂等键重试，绝不新建订单。
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(c.backoff << (attempt - 1)):
			}
		}

		var bodyReader io.Reader
		if body != nil {
			bodyReader = bytes.NewReader(body)
		}
		httpReq, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
		if err != nil {
			return fmt.Errorf("build unified billing request: %w", err)
		}
		httpReq.Header.Set(billingInternalTokenHeader, c.token)
		httpReq.Header.Set("Accept", "application/json")
		if body != nil {
			httpReq.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			lastErr = &BillingRechargeError{Retryable: true, Message: err.Error()}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}

		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1MiB 上限
		resp.Body.Close()
		if readErr != nil {
			lastErr = &BillingRechargeError{HTTPStatus: resp.StatusCode, Retryable: true, Message: readErr.Error()}
			continue
		}

		// 3xx redirect：CheckRedirect 已禁止跟随，redirect 目标主机永远不会收到请求，
		// Token A 不泄露（与旧 client 同一安全边界）。到这说明 billing 行为异常。
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			return &BillingRechargeError{
				HTTPStatus: resp.StatusCode,
				Message:    "billing returned a redirect; token not forwarded",
			}
		}

		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			berr := parseBillingFlatError(respBody)
			berr.HTTPStatus = resp.StatusCode
			berr.Retryable = isBillingStatusRetryable(resp.StatusCode)
			// 新链路绝不按 legacy billingCodeForStatus 推断业务码（它的 404 会推出
			// ORDER_NOT_FOUND，把「路由未挂载」误报成「订单不存在」）。无 JSON 错误
			// 体时保持 Code 为空，由 façade 归为 503 SERVICE_UNAVAILABLE 并记日志。
			if berr.Retryable && ctx.Err() == nil {
				lastErr = berr
				continue
			}
			return berr
		}

		// 2xx 成功：平铺资源对象直接解到目标结构。body 损坏属于「结果未知」
		// （订单可能已建成），与旧 client 语义一致：可重试，同幂等键返回原单。
		if len(respBody) > 0 && into != nil {
			if err := common.Unmarshal(respBody, into); err != nil {
				lastErr = &BillingRechargeError{HTTPStatus: resp.StatusCode, Retryable: true, Message: "non-json response"}
				continue
			}
		}
		return nil
	}
	return lastErr
}

// parseBillingFlatError 解析平铺错误体（{code,message}）；空/非 JSON 响应保持
// Code 为空（由调用方按 HTTP 状态决定是否可重试，façade 归 503 SERVICE_UNAVAILABLE）。
func parseBillingFlatError(body []byte) *BillingRechargeError {
	var fe billingFlatError
	if err := common.Unmarshal(body, &fe); err != nil || fe.Code == "" {
		return &BillingRechargeError{Message: "non-json error response"}
	}
	return &BillingRechargeError{Code: fe.Code, Message: fe.Message}
}
