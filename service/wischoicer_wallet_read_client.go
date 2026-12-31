package service

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// ---------------------------------------------------------------------------
// Wischoicer 钱包只读历史链 billing client（#244）— new-api → billing
// ---------------------------------------------------------------------------
//
// 该 client 只调 billing 钱包只读历史链的两条路由（RFC v2.1）：
//
//	GET /internal/billing/wallet-orders?newApiUserId=&cursor=&limit=
//	GET /internal/billing/wallet-orders/{orderNo}?newApiUserId=
//
// 鉴权是专用发送槽 common.WischoicerBillingWalletReadToken——单个
// X-Internal-Service-Token，既不是 Token A 也不进 billing 的通用产品表：billing 用它
// 固定绑定 new-api-wallet / token / wallet-orders:read 身份，只读、严格仅 GET。
// 发送槽只证明持有，绝不写入日志/响应/tracing；3xx 不跟随（凭据不出 billing）。
//
// newApiUserID 只由调用方从 UserAuth context 派生后注入，绝不来自浏览器；billing 按
// 钱包资金池谓词过滤，跨钱包一律同形 404 ORDER_NOT_FOUND。billing 即便误返 quota 或
// 归属字段，DTO（BillingRechargeOrder）没有对应字段，反序列化即丢弃。

// BillingRechargeOrder 是 billing 钱包只读历史链返回给 new-api 的订单视图。
// 它只含浏览器可见的安全字段；billing 即便误返 quota，本结构也无 Quota 字段，
// 反序列化时被静默丢弃，不会回流到浏览器（契约 §1/§6）。
type BillingRechargeOrder struct {
	OrderNo     string `json:"orderNo"`
	AmountCents int64  `json:"amountCents"`
	Currency    string `json:"currency"`
	Status      string `json:"status"`
	CodeURL     string `json:"codeUrl,omitempty"`
	ExpireTime  int64  `json:"expireTime,omitempty"`
	PaidTime    int64  `json:"paidTime,omitempty"`
	// CreateTime 是订单真实创建时间（Unix 秒，#99）：未支付关闭单没有 paidTime，
	// 历史记录仍要有时间；绝不能拿二维码 expireTime 冒充创建时间。只供展示，
	// 不参与状态判断。
	CreateTime int64 `json:"createTime,omitempty"`
	// PayAmountCents / DiscountBasisPoints 是含活动的实付金额与折扣基点（10000 = 无折扣），
	// 仍是人民币口径的安全字段；金额面值 AmountCents 才是入账依据。
	PayAmountCents      uint64 `json:"payAmountCents,omitempty"`
	DiscountBasisPoints uint32 `json:"discountBasisPoints,omitempty"`
}

// BillingListResult 是订单历史/恢复列表结果。
type BillingListResult struct {
	Items      []BillingRechargeOrder `json:"items"`
	NextCursor string                 `json:"nextCursor,omitempty"`
}

// WischoicerWalletReadClient 是钱包只读历史链的 client 契约。
type WischoicerWalletReadClient interface {
	// ListWalletOrders 读钱包的一页充值历史。cursor 原样透传（billing 签发的 w1 游标）。
	ListWalletOrders(ctx context.Context, newApiUserID int, cursor string, limit int) (*BillingListResult, error)
	// GetWalletOrder 读钱包资金池内的一笔订单详情；仅在存量码仍有效时带 codeUrl。
	GetWalletOrder(ctx context.Context, orderNo string, newApiUserID int) (*BillingRechargeOrder, error)
}

// BillingWalletOrderMaxLimit 是 billing 侧对 limit 的硬上限（严格 1..50，越界 400）。
const BillingWalletOrderMaxLimit = 50

const (
	billingWalletOrdersPath = "/internal/billing/wallet-orders"
	// billingWalletCursorMaxLen 远大于 w1 游标的实际长度，只用于挡住异常超长的入参。
	billingWalletCursorMaxLen = 2048
)

// billingWalletOrderPage 是列表响应的线上形状（billing walletOrderListResponse）。
// Items 用指针，才能区分「缺 items 或 items 为 null」与合法的空数组。
type billingWalletOrderPage struct {
	Items      *[]BillingRechargeOrder `json:"items"`
	NextCursor string                  `json:"nextCursor"`
}

// httpWalletReadClient 是 WischoicerWalletReadClient 的 HTTP 实现。协议与统一收银台
// client 同为 billing 平铺协议，所以复用它的请求执行器（doUnified：单次
// X-Internal-Service-Token、禁跟随 redirect、429/5xx/超时同路径重试、平铺
// {code,message} 错误体），仅把发送凭据换成钱包只读发送槽。
type httpWalletReadClient struct {
	core *httpUnifiedBillingClient
}

// NewWischoicerWalletReadClient 用解析后的发送槽 + 已校验的 billing 基址构造 client。
// 只读请求幂等，5xx/超时的同路径重试不改变任何状态。
func NewWischoicerWalletReadClient() WischoicerWalletReadClient {
	return &httpWalletReadClient{core: &httpUnifiedBillingClient{
		baseURL: common.WischoicerBillingBaseURL,
		token:   common.WischoicerBillingWalletReadToken,
		httpClient: &http.Client{
			Timeout: time.Duration(common.WischoicerBillingClientTimeoutSeconds) * time.Second,
			// 与 Token A client 同一安全边界：禁止跟随 redirect，发送槽不随 30x 转发。
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		maxRetries: 2,
		backoff:    150 * time.Millisecond,
	}}
}

// ListWalletOrders 读一页钱包历史。入参形态先在本地校验，避免把明显非法的请求
// 发到 billing（空 ID / 越界 limit / 超长 cursor 一律本地 400）。
func (c *httpWalletReadClient) ListWalletOrders(ctx context.Context, newApiUserID int, cursor string, limit int) (*BillingListResult, error) {
	if newApiUserID <= 0 || limit <= 0 || limit > BillingWalletOrderMaxLimit || len(cursor) > billingWalletCursorMaxLen {
		return nil, &BillingRechargeError{Code: BillingErrInvalidArgument}
	}
	q := url.Values{}
	q.Set("newApiUserId", fmt.Sprintf("%d", newApiUserID))
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	q.Set("limit", fmt.Sprintf("%d", limit))
	var page *billingWalletOrderPage
	if err := c.core.doUnified(ctx, http.MethodGet, billingWalletOrdersPath+"?"+q.Encode(), nil, &page, c.core.maxRetries); err != nil {
		return nil, err
	}
	// billing 契约：items 永远是数组（空页为 []）。2xx 却没有资源对象或没有 items，
	// 属于响应损坏——按结果未知上抛，绝不把损坏的响应当成「没有历史」。
	if page == nil || page.Items == nil {
		return nil, &BillingRechargeError{Message: "empty wallet order page response", Retryable: true}
	}
	return &BillingListResult{Items: *page.Items, NextCursor: page.NextCursor}, nil
}

// GetWalletOrder 读一笔钱包订单详情。orderNo 只做形态校验（非空且 ≤64），归属过滤
// 由 billing 按 newApiUserID 完成。
func (c *httpWalletReadClient) GetWalletOrder(ctx context.Context, orderNo string, newApiUserID int) (*BillingRechargeOrder, error) {
	if orderNo == "" || len(orderNo) > billingUnifiedMaxKeyLen || newApiUserID <= 0 {
		return nil, &BillingRechargeError{Code: BillingErrInvalidArgument}
	}
	q := url.Values{}
	q.Set("newApiUserId", fmt.Sprintf("%d", newApiUserID))
	var order *BillingRechargeOrder
	if err := c.core.doUnified(ctx, http.MethodGet,
		billingWalletOrdersPath+"/"+url.PathEscape(orderNo)+"?"+q.Encode(), nil, &order, c.core.maxRetries); err != nil {
		return nil, err
	}
	if order == nil || order.OrderNo == "" {
		return nil, &BillingRechargeError{Message: "empty wallet order detail response", Retryable: true}
	}
	return order, nil
}
