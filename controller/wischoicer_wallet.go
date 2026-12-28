package controller

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// Wischoicer 钱包 UserAuth façade —— 浏览器 ↔ new-api 钱包（Token A 下游）
// ---------------------------------------------------------------------------
//
// 浏览器只和这个 façade 说话。它从 **UserAuth context** 取 numeric user ID，
// 绝不从 request body/header 接收 newApiUserId/user_id；然后以服务身份调用 billing
// 内部订单接口（Token A）。返回给浏览器的只有安全字段：人民币金额、orderNo、面向
// 用户的状态、codeUrl、expireTime——绝不返回 quota、内部错误码、服务名或 token。
//
// 安全边界（WIS-547 契约 §1/§3）：
//   - newApiUserID 仅来自 c.GetInt("id")（UserAuth）。
//   - 金额档位由服务端权威门禁（common.IsWischoicerRechargeAmountAllowed）；
//     前端无法改金额/quota/用户归属，绕过前端直接构造越界金额一律被拒。
//   - billing 内部错误码一律映射为用户文案，不透传 code/HTTP/quota/token。
//
// #244：旧建单 / 旧列表 / 旧详情三条入口默认撤下，只在 K=1 显式兼容模式挂载
// （WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED），handler 另有同构的第二道闸。钱包历史与
// 旧单刷新改走只读的 /api/wallet/recharge-history*（controller/wischoicer_wallet_history.go）；
// credit 的归属校验同样改经只读历史链的详情。

// wischoicerBillingClientInstance 是钱包 façade 使用的 billing Token A client
// （包级单例，E2E 依赖 S3 端点就绪；测试可经 injectMockBillingClient 注入）。
// wischoicerBillingClientMu 保护它的惰性初始化与测试注入：生产并发首次调用只创建
// 一次，读用 RLock、写（初始化 / 注入）用 Lock，杜绝读/写竞争（WIS-550 R3 race 返修）。
var (
	wischoicerBillingClientMu       sync.RWMutex
	wischoicerBillingClientInstance service.WischoicerBillingClient
)

func getWischoicerBillingClient() service.WischoicerBillingClient {
	wischoicerBillingClientMu.RLock()
	c := wischoicerBillingClientInstance
	wischoicerBillingClientMu.RUnlock()
	if c != nil {
		return c
	}

	wischoicerBillingClientMu.Lock()
	defer wischoicerBillingClientMu.Unlock()
	// 拿到写锁后必须复查：等待期间可能已有别的 goroutine 完成初始化。
	if wischoicerBillingClientInstance != nil {
		return wischoicerBillingClientInstance
	}
	wischoicerBillingClientInstance = service.NewWischoicerBillingClient()
	return wischoicerBillingClientInstance
}

// walletRechargeView 是投影给浏览器的安全订单视图。不含 quota、内部状态码、
// 服务名或 token。
type walletRechargeView struct {
	OrderNo     string `json:"orderNo"`
	AmountCents int64  `json:"amountCents"`
	Currency    string `json:"currency"`
	Status      string `json:"status"`
	CodeURL     string `json:"codeUrl,omitempty"`
	ExpireTime  int64  `json:"expireTime,omitempty"`
	// PaidTime 是订单支付时间（Unix 秒），billing 已支付订单才带；契约 §1 允许的安全
	// 字段，供钱包前端展示「支付时间」。未支付为 0，omitempty 自动省略。
	PaidTime int64 `json:"paidTime,omitempty"`
	// CreateTime 是订单真实创建时间（Unix 秒，#99）：充值记录（含工作台完成的充值）
	// 一律有真实时间，未支付关闭单不再因为没有 paidTime/expireTime 而无时间可显示；
	// 过期时间绝不冒充创建时间。不含来源、quota 或内部字段。
	CreateTime int64 `json:"createTime,omitempty"`
	// PayAmountCents / DiscountBasisPoints 是含活动的实付金额与折扣基点，仍是人民币口径。
	PayAmountCents      uint64 `json:"payAmountCents,omitempty"`
	DiscountBasisPoints uint32 `json:"discountBasisPoints,omitempty"`
}

func projectWalletRechargeView(o *service.BillingRechargeOrder) walletRechargeView {
	if o == nil {
		return walletRechargeView{}
	}
	return walletRechargeView{
		OrderNo:             o.OrderNo,
		AmountCents:         o.AmountCents,
		Currency:            o.Currency,
		Status:              o.Status,
		CodeURL:             o.CodeURL,
		ExpireTime:          o.ExpireTime,
		PaidTime:            o.PaidTime,
		CreateTime:          o.CreateTime,
		PayAmountCents:      o.PayAmountCents,
		DiscountBasisPoints: o.DiscountBasisPoints,
	}
}

type createWalletRechargeRequest struct {
	// ClientRequestID 是钱包侧幂等键（可选）。为空时由 façade 生成；浏览器重试必须复用
	// 同一值，billing 按 (newApiUserId, clientRequestId) 返回原订单。它不是身份字段。
	ClientRequestID string `json:"clientRequestId"`
	// AmountCents 是人民币分。仅接受服务端档位（¥10/20/50/100/200/500），¥1 仅白名单测试用户。
	AmountCents int64 `json:"amountCents"`
	// 注意：故意不绑定 newApiUserId / user_id —— 用户归属只从 UserAuth context 派生。
}

const wischoicerClientRequestIDMaxLen = 64

// requireLegacyOrderRoutes 是旧订单入口的第二道闸（#244 纵深防御）：旧建单 / 列表 /
// 详情只在钱包 façade 已挂载且 K=1 显式兼容模式时可达，与路由挂载条件同构；被误挂载
// 时按路由不存在回应，绝不进入旧逻辑。
func requireLegacyOrderRoutes(c *gin.Context) bool {
	if !common.WischoicerWalletRechargeEnabled || !common.WischoicerLegacyOrderRoutesEnabled {
		walletErrorResponse(c, http.StatusNotFound, "充值入口暂不可用")
		return false
	}
	return true
}

// CreateWischoicerWalletRecharge — POST /api/wallet/recharges
//
// 创建或重取充值订单。newApiUserID 仅来自 UserAuth context；金额档位服务端门禁；
// clientRequestId 缺省时生成。响应只投影安全字段。
func CreateWischoicerWalletRecharge(c *gin.Context) {
	if !requireLegacyOrderRoutes(c) {
		return
	}
	userID := c.GetInt("id")
	if userID <= 0 {
		// UserAuth 中间件已保证 id 非空；走到这里说明鉴权异常，fail-closed。
		walletErrorResponse(c, http.StatusUnauthorized, "请先登录")
		return
	}

	var req createWalletRechargeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		walletErrorResponse(c, http.StatusBadRequest, "充值请求参数有误，请刷新重试")
		return
	}

	// 服务端金额档位门禁：拒绝越界金额（含普通用户构造 amountCents=100、或自定义金额）。
	if !common.IsWischoicerRechargeAmountAllowed(req.AmountCents, userID) {
		walletErrorResponse(c, http.StatusBadRequest, "充值金额不在可选档位内")
		return
	}

	// 幂等键：缺省生成；浏览器重试复用同一值。
	clientRequestID := req.ClientRequestID
	if clientRequestID == "" {
		clientRequestID = common.GetUUID()
	} else if len(clientRequestID) > wischoicerClientRequestIDMaxLen {
		walletErrorResponse(c, http.StatusBadRequest, "充值请求参数有误，请刷新重试")
		return
	}

	order, err := getWischoicerBillingClient().CreateRechargeOrder(c.Request.Context(), service.BillingCreateOrderRequest{
		NewApiUserID:    userID, // 仅来自 UserAuth
		ClientRequestID: clientRequestID,
		AmountCents:     req.AmountCents,
	})
	if err != nil {
		walletRespondBillingError(c, err)
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    projectWalletRechargeView(order),
	})
}

// GetWischoicerWalletRecharge — GET /api/wallet/recharges/:orderNo
//
// 查单。newApiUserID 仅来自 UserAuth；billing 侧按归属过滤，跨用户查单返回
// ORDER_NOT_FOUND（防枚举）。响应只投影安全字段。
func GetWischoicerWalletRecharge(c *gin.Context) {
	if !requireLegacyOrderRoutes(c) {
		return
	}
	userID := c.GetInt("id")
	if userID <= 0 {
		walletErrorResponse(c, http.StatusUnauthorized, "请先登录")
		return
	}
	orderNo := c.Param("orderNo")
	if orderNo == "" {
		walletErrorResponse(c, http.StatusBadRequest, "订单参数有误")
		return
	}

	order, err := getWischoicerBillingClient().GetRechargeOrder(c.Request.Context(), orderNo, userID)
	if err != nil {
		walletRespondBillingError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    projectWalletRechargeView(order),
	})
}

// ListWischoicerWalletRecharges — GET /api/wallet/recharges?cursor=&limit=
//
// 订单历史/恢复。newApiUserID 仅来自 UserAuth；limit 钳制到 1–50。
func ListWischoicerWalletRecharges(c *gin.Context) {
	if !requireLegacyOrderRoutes(c) {
		return
	}
	userID := c.GetInt("id")
	if userID <= 0 {
		walletErrorResponse(c, http.StatusUnauthorized, "请先登录")
		return
	}
	cursor := c.Query("cursor")
	limit := 20
	if v := c.Query("limit"); v != "" {
		if parsed, err := strconv.Atoi(v); err == nil {
			limit = parsed
		}
	}

	result, err := getWischoicerBillingClient().ListRechargeOrders(c.Request.Context(), userID, cursor, limit)
	if err != nil {
		walletRespondBillingError(c, err)
		return
	}
	items := make([]walletRechargeView, 0, len(result.Items))
	for i := range result.Items {
		items = append(items, projectWalletRechargeView(&result.Items[i]))
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"items":      items,
			"nextCursor": result.NextCursor,
		},
	})
}

// walletPromotionView 是只读活动配置的安全投影：活动名、折扣基点、起止时间
// 与人民币口径。10000 基点 = 无活动；active=false 时前端不显示优惠区块。
// 绝不暴露 quota、内部状态码、服务名或 token。
type walletPromotionView struct {
	Currency            string `json:"currency"`
	CampaignName        string `json:"campaignName,omitempty"`
	DiscountBasisPoints uint32 `json:"discountBasisPoints"`
	StartAt             int64  `json:"startAt,omitempty"`
	EndAt               int64  `json:"endAt,omitempty"`
	Active              bool   `json:"active"`
}

// GetWischoicerWalletRechargePromotion — GET /api/wallet/recharges/promotion
//
// 只读活动配置透出。用户身份只来自 UserAuth 上下文（numeric id 由中间件保证）；
// billing 不可达、Token A 失败或配置读取失败时 fail-closed：返回「价格暂不可用，
// 请稍后再试」，绝不返回默认折扣或 0 折扣。
func GetWischoicerWalletRechargePromotion(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		walletErrorResponse(c, http.StatusUnauthorized, "请先登录")
		return
	}
	promotion, err := getWischoicerBillingClient().GetRechargePromotion(c.Request.Context())
	if err != nil {
		// 统一的 billing 错误映射不透传内部 code；活动配置类故障统一升级为
		// 「价格不可用」语义，前端据此禁用下单、绝不按错误价格收款。
		common.SysError("wischoicer wallet promotion unavailable: user=" + strconv.Itoa(userID))
		walletErrorResponse(c, http.StatusServiceUnavailable, "价格暂不可用，请稍后再试")
		return
	}
	if promotion == nil {
		walletErrorResponse(c, http.StatusServiceUnavailable, "价格暂不可用，请稍后再试")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": walletPromotionView{
			Currency:            "CNY",
			CampaignName:        promotion.CampaignName,
			DiscountBasisPoints: promotion.DiscountBasisPoints,
			StartAt:             promotion.StartAt,
			EndAt:               promotion.EndAt,
			Active:              promotion.Active,
		},
	})
}

// ---------------------------------------------------------------------------
// 机器调用方端点（Scoped PAT）：返回 quota，浏览器会话一律 403
// ---------------------------------------------------------------------------

// walletRequireAccessToken 把返回 quota 的端点限定给访问令牌：钱包对浏览器的既有
// 契约是只暴露人民币金额（契约 §1/§6），这里不开口子。
func walletRequireAccessToken(c *gin.Context) bool {
	if c.GetBool("use_access_token") {
		return true
	}
	walletMachineError(c, http.StatusForbidden, "ACCESS_TOKEN_REQUIRED", "该接口仅接受访问令牌调用")
	return false
}

// walletMachineError 输出机器调用方的错误包络。与既有浏览器钱包的错误体不同，
// 这里带稳定 code：调用方按 code 分支，不解析 message。
func walletMachineError(c *gin.Context, status int, code string, message string) {
	c.JSON(status, gin.H{
		"success": false,
		"code":    code,
		"message": message,
	})
}

// walletMachineBillingError 把 billing 只读查单的错误映射为带稳定 code 的响应。
// 只读查单（#244 钱包只读历史链详情）只有两个终态业务结果可透出：入参非法
// INVALID_ARGUMENT 与订单不属于本钱包 / 不存在 ORDER_NOT_FOUND；状态码与文案和
// walletRespondBillingError 一致。空错误码（重定向、响应无法解码）、其余任何码
// （含旧 Token A 查单才会出现的 ORDER_CONFLICT 等）以及传输与鉴权故障一律归为
// UPSTREAM_UNAVAILABLE——未确认归属时不返回到账数据。可重试的传输状态优先于响应体里可能带着的业务码：
// 调用方对 503 只会原样重试，不会被一个与 HTTP 状态对不上的业务码带进终态分支。
// billing 的 message 不透传。
func walletMachineBillingError(c *gin.Context, err error) {
	var berr *service.BillingRechargeError
	if !errors.As(err, &berr) {
		common.SysError("wischoicer wallet machine endpoint unexpected error: " + model.SanitizedDBErrorText(err))
		walletMachineError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "充值失败，请稍后再试")
		return
	}
	switch {
	case berr.Retryable || berr.Code == "" || berr.Code == service.BillingErrUnauthorized:
		common.SysError("wischoicer wallet billing unavailable: code=" + berr.Code +
			" http=" + strconv.Itoa(berr.HTTPStatus) + " retryable=" + strconv.FormatBool(berr.Retryable) +
			" user=" + strconv.Itoa(c.GetInt("id")))
		walletMachineError(c, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", "充值服务暂不可用，请稍后再试")
	case berr.Code == service.BillingErrInvalidArgument,
		berr.Code == service.BillingErrOrderNotFound:
		status, message := walletUserMessageForCode(berr.Code)
		walletMachineError(c, status, berr.Code, message)
	default:
		common.SysError("wischoicer wallet billing unavailable: code=" + berr.Code +
			" http=" + strconv.Itoa(berr.HTTPStatus) + " retryable=" + strconv.FormatBool(berr.Retryable) +
			" user=" + strconv.Itoa(c.GetInt("id")))
		walletMachineError(c, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", "充值服务暂不可用，请稍后再试")
	}
}

type walletRechargeConfigView struct {
	// UserId 是访问令牌所属的母账号。调用方在下单、恢复在途订单、划拨之前拿它核对自己记录的母账号，
	// 换过令牌时能在此之前就停手，不必靠「开通一把令牌再发现归属不对」来发现。
	UserId             int     `json:"userId"`
	Currency           string  `json:"currency"`
	QuotaPerCny        int64   `json:"quotaPerCny"`
	AllowedAmountCents []int64 `json:"allowedAmountCents"`
}

// GetWischoicerWalletRechargeConfig — GET /api/wallet/recharges/config
//
// 给机器调用方的折算口径、档位与母账号标识。quotaPerCny 必须仍是 billing 的在用汇率：
// 每次读取都用最近一笔已入账凭据复核，对不上就拒绝，不让调用方按错的汇率折算。
func GetWischoicerWalletRechargeConfig(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		walletMachineError(c, http.StatusUnauthorized, "UNAUTHORIZED", "请先登录")
		return
	}
	if !walletRequireAccessToken(c) {
		return
	}
	quotaPerCny := common.WischoicerRechargeQuotaPerCnyNow()
	consistent, err := model.WischoicerRechargePricingConsistent(quotaPerCny)
	if err != nil {
		common.SysError("wischoicer wallet pricing check failed: " + model.SanitizedDBErrorText(err))
		walletMachineError(c, http.StatusServiceUnavailable, "RECHARGE_PRICING_UNAVAILABLE", "充值折算口径暂不可用，请稍后再试")
		return
	}
	if quotaPerCny <= 0 || !consistent {
		common.SysError(common.LogText("wischoicer recharge quota-per-cny is unavailable or out of sync: %d", quotaPerCny))
		walletMachineError(c, http.StatusServiceUnavailable, "RECHARGE_PRICING_UNAVAILABLE", "充值折算口径暂不可用，请稍后再试")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": walletRechargeConfigView{
			UserId:             userID,
			Currency:           "CNY",
			QuotaPerCny:        quotaPerCny,
			AllowedAmountCents: append([]int64(nil), common.WischoicerRechargeAllowedAmountCents...),
		},
	})
}

type walletRechargeCreditView struct {
	OrderNo       string `json:"orderNo"`
	Status        string `json:"status"` // PENDING | SUCCESS | RELEASED
	CreditedQuota int    `json:"creditedQuota"`
	AmountCents   int64  `json:"amountCents"`
	PaidTime      int64  `json:"paidTime"`
}

// GetWischoicerWalletRechargeCredit — GET /api/wallet/recharges/:orderNo/credit
//
// 一笔订单在 new-api 侧的入账事实。归属先经 billing 钱包只读历史链的详情校验（#244：
// 旧 Token A 查单随旧入口撤下；越权、他钱包与不存在同为 ORDER_NOT_FOUND，防枚举），
// 再核对凭据归属。creditedQuota 直接取自
// wischoicer_recharge_credits.quota；尚未入账返回 PENDING 与 0。
func GetWischoicerWalletRechargeCredit(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		walletMachineError(c, http.StatusUnauthorized, "UNAUTHORIZED", "请先登录")
		return
	}
	if !walletRequireAccessToken(c) {
		return
	}
	orderNo := c.Param("orderNo")
	if orderNo == "" {
		walletMachineError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "订单参数有误")
		return
	}
	// 只借用 billing 的归属过滤；订单状态由调用方另行查单。发送槽缺失、billing
	// 故障、超时或鉴权失败一律 503：未确认归属绝不返回到账数据，也不回落旧查单。
	if !walletReadUsable() {
		common.SysError("wischoicer wallet credit ownership check is not usable on this instance: sending slot missing or shared")
		walletMachineError(c, http.StatusServiceUnavailable, "UPSTREAM_UNAVAILABLE", "充值服务暂不可用，请稍后再试")
		return
	}
	if _, err := getWischoicerWalletReadClient().GetWalletOrder(c.Request.Context(), orderNo, userID); err != nil {
		walletMachineBillingError(c, err)
		return
	}
	credit, err := model.GetWischoicerRechargeCredit(c.Request.Context(), orderNo)
	if err != nil && !errors.Is(err, model.ErrWischoicerCreditNotFound) {
		common.SysError("wischoicer wallet credit lookup failed: " + model.SanitizedDBErrorText(err))
		walletMachineError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "充值失败，请稍后再试")
		return
	}
	view := walletRechargeCreditView{OrderNo: orderNo, Status: "PENDING"}
	if credit != nil {
		if credit.NewAPIUserId != userID {
			walletMachineError(c, http.StatusNotFound, "ORDER_NOT_FOUND", "订单不存在")
			return
		}
		view.AmountCents = credit.AmountCents
		switch credit.Status {
		case model.WischoicerCreditStatusSuccess:
			view.Status, view.CreditedQuota, view.PaidTime = "SUCCESS", credit.Quota, credit.PaidTime
		case model.WischoicerCreditStatusReleased:
			view.Status = "RELEASED"
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    view,
	})
}

type walletSolvencyView struct {
	UserQuota             int   `json:"userQuota"`
	PositiveTokenQuotaSum int   `json:"positiveTokenQuotaSum"`
	NegativeTokenCount    int64 `json:"negativeTokenCount"`
}

// GetWischoicerWalletSolvency — GET /api/wallet/recharges/solvency
//
// 当前账号的额度兑付视图：账号余额、有限额令牌的正余额合计、负余额令牌数。
// 调用方据此与自己在途的未划拨订单一起判断准备金是否充足。
func GetWischoicerWalletSolvency(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		walletMachineError(c, http.StatusUnauthorized, "UNAUTHORIZED", "请先登录")
		return
	}
	if !walletRequireAccessToken(c) {
		return
	}
	solvency, err := model.GetTokenQuotaSolvency(userID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		walletMachineError(c, http.StatusNotFound, "USER_NOT_FOUND", "用户不存在")
		return
	}
	if err != nil {
		common.SysError("wischoicer wallet solvency failed: " + model.SanitizedDBErrorText(err))
		walletMachineError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "充值失败，请稍后再试")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": walletSolvencyView{
			UserQuota:             solvency.UserQuota,
			PositiveTokenQuotaSum: solvency.PositiveTokenQuotaSum,
			NegativeTokenCount:    solvency.NegativeTokenCount,
		},
	})
}

// ---------------------------------------------------------------------------
// 错误映射：billing 内部错误码 → 用户安全文案 + 粗粒度 HTTP 状态
// ---------------------------------------------------------------------------

// walletRespondBillingError 把 billing 错误映射为面向用户的安全响应。
// 绝不透传 billing code、message、quota、服务名或 token；只返回用户文案。
func walletRespondBillingError(c *gin.Context, err error) {
	var berr *service.BillingRechargeError
	if errors.As(err, &berr) {
		// UNAUTHORIZED / 传输错误属于服务侧异常：对用户表现为「暂不可用」，
		// 不暴露鉴权细节；内部记 SysError 供 SRE 排查（绝不记 token）。
		if berr.Code == service.BillingErrUnauthorized || berr.Retryable {
			common.SysError("wischoicer wallet billing unavailable: code=" + berr.Code +
				" http=" + strconv.Itoa(berr.HTTPStatus) + " user=" + strconv.Itoa(c.GetInt("id")))
			walletErrorResponse(c, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试")
			return
		}
		httpStatus, msg := walletUserMessageForCode(berr.Code)
		c.JSON(httpStatus, gin.H{
			"success": false,
			"message": msg,
		})
		return
	}
	// 非 *BillingRechargeError：未预期错误，不泄露细节。
	common.SysError("wischoicer wallet unexpected error: " + err.Error())
	walletErrorResponse(c, http.StatusInternalServerError, "充值失败，请稍后再试")
}

// walletUserMessageForCode 把稳定错误码映射为 (HTTP 状态, 用户文案)。
func walletUserMessageForCode(code string) (int, string) {
	switch code {
	case service.BillingErrInvalidArgument:
		return http.StatusBadRequest, "充值金额或参数有误，请刷新重试"
	case service.BillingErrOrderNotFound:
		return http.StatusNotFound, "订单不存在"
	case service.BillingErrOrderConflict:
		return http.StatusConflict, "存在一笔相同金额的未支付订单，请刷新查看或使用原订单"
	case service.BillingErrQuotaCapacityExceeded:
		return http.StatusConflict, "已达账户额度上限，请消耗后再充值或联系客服"
	case service.BillingErrCreditUserUnavailable:
		return http.StatusForbidden, "账户当前不可用，请联系客服"
	default:
		return http.StatusInternalServerError, "充值失败，请稍后再试"
	}
}

// walletErrorResponse 输出统一的安全错误包络。
func walletErrorResponse(c *gin.Context, status int, message string) {
	c.JSON(status, gin.H{
		"success": false,
		"message": message,
	})
}

// ---------------------------------------------------------------------------
// 统一收银台新链路 façade（#123）— POST /api/wallet/unified-recharges
// ---------------------------------------------------------------------------
//
// 与旧链路（CreateWischoicerWalletRecharge，六档门禁）严格分离：
//   - 挂载由服务端开关 common.WischoicerUnifiedRechargeEnabled 控制并叠加钱包
//     façade 前提（Token A + 基址齐备），默认 false 路由不挂载，handler 内另有
//     同构双闸纵深守卫 404；浏览器 body 没有任何能切换链路或绕过门禁的字段——
//     身份只来自 UserAuth context，SKU 来自服务端策略配置。
//   - 金额边界按任意整数元 1..100000（common.IsUnifiedRechargeQuantityAllowed）
//     服务端权威校验，quantity = amountCents/100 由服务端换算；Billing 侧再按
//     SKU 版本 benefitSpec 做第二层校验。绝不经旧六档 IsWischoicerRechargeAmountAllowed。
//   - 身份只来自 UserAuth context，并经受信映射解析为统一账号自然人 ID 作为
//     owner.id 与 operatorUserId（契约 §3；无绑定 fail-closed 409
//     WALLET_MAPPING_NOT_FOUND，绝不回退本地钱包 ID）；SKU 来自服务端策略配置。
//   - 下游走 service.WischoicerUnifiedBillingClient（billing 新链路 /internal/billing/*，
//     平铺协议，同 Token A header）；成功 201 平铺资源对象（status 投影
//     aggregateStatus，回显 clientRequestId），错误体 {"code","message"} 用 WAC
//     封闭对客码集合，billing wire 码经专用映射表转换后出境。

var (
	wischoicerUnifiedBillingClientMu       sync.RWMutex
	wischoicerUnifiedBillingClientInstance service.WischoicerUnifiedBillingClient
)

func getWischoicerUnifiedBillingClient() service.WischoicerUnifiedBillingClient {
	wischoicerUnifiedBillingClientMu.RLock()
	c := wischoicerUnifiedBillingClientInstance
	wischoicerUnifiedBillingClientMu.RUnlock()
	if c != nil {
		return c
	}

	wischoicerUnifiedBillingClientMu.Lock()
	defer wischoicerUnifiedBillingClientMu.Unlock()
	if wischoicerUnifiedBillingClientInstance != nil {
		return wischoicerUnifiedBillingClientInstance
	}
	wischoicerUnifiedBillingClientInstance = service.NewWischoicerUnifiedBillingClient()
	return wischoicerUnifiedBillingClientInstance
}

// createWalletUnifiedRechargeRequest 是新链路建单的浏览器请求体。刻意只收
// 金额与幂等键：skuId/sourceOrderId/owner/quantity 一律服务端派生，body 里的
// 同名字段不会被绑定，天然无法注入策略。
type createWalletUnifiedRechargeRequest struct {
	// ClientRequestID 是新链路幂等键（可选）。为空时由 façade 生成；浏览器重试
	// 必须复用同一值。sourceOrderId 与其同值（同一充值意图 = 一个业务单）。
	ClientRequestID string `json:"clientRequestId"`
	// AmountCents 是人民币分，任意整数元（IsUnifiedRechargeQuantityAllowed）。
	AmountCents int64 `json:"amountCents"`
}

// walletUnifiedError 输出新链路的 WAC 平铺错误体（{"code","message"}）。code 是
// new-api 对客稳定码集合（WAC-401/WAC-403，仅增不改名），绝不透传 billing 内部码；
// message 一律用户文案，不含内部细节。
func walletUnifiedError(c *gin.Context, status int, code string, message string) {
	c.JSON(status, gin.H{
		"code":    code,
		"message": message,
	})
}

// 新链路对客稳定错误码集合（WAC-403 封闭集合，仅增不改名；#123 复审 A-3/R5 钉死：
// 不再声称「与既有机器端点集合一致」——含新链路专属码 WALLET_MAPPING_NOT_FOUND、
// PRICE_VERSION_CHANGED、*_OVERRIDE_FORBIDDEN 与 INTERNAL_ERROR）。billing 内部码
// 必须经下方 walletUnifiedBillingErrorTable 映射后才出境。
const (
	walletUnifiedCodeNotFound                 = "NOT_FOUND"
	walletUnifiedCodeUnauthorized             = "UNAUTHORIZED"
	walletUnifiedCodeInvalidArgument          = "INVALID_ARGUMENT"
	walletUnifiedCodeOwnerTypeUnsupported     = "OWNER_TYPE_UNSUPPORTED"
	walletUnifiedCodePriceOverrideForbidden   = "PRICE_OVERRIDE_FORBIDDEN"
	walletUnifiedCodeBenefitOverrideForbidden = "BENEFIT_OVERRIDE_FORBIDDEN"
	walletUnifiedCodeWalletOverrideForbidden  = "WALLET_OVERRIDE_FORBIDDEN"
	walletUnifiedCodeOrderConflict            = "ORDER_CONFLICT"
	walletUnifiedCodeWalletMappingNotFound    = "WALLET_MAPPING_NOT_FOUND"
	walletUnifiedCodePriceVersionChanged      = "PRICE_VERSION_CHANGED"
	walletUnifiedCodePriceUnavailable         = "PRICE_UNAVAILABLE"
	walletUnifiedCodeServiceUnavailable       = "SERVICE_UNAVAILABLE"
	walletUnifiedCodeInternalError            = "INTERNAL_ERROR"
)

// CreateWischoicerWalletUnifiedRecharge 创建统一收银台充值订单（#123）。身份只从
// UserAuth context 派生，并经 wischoicer_identities 解析为统一账号自然人 ID
// （owner.id 与 operatorUserId 同域，契约 §3；绝不回退本地钱包 ID）；金额边界、
// SKU、归属全部服务端权威；成功 201 直接返回订单资源对象（WAC-302 创建 201 平铺，
// 无 success/data 信封——与旧 façade 信封的刻意差异，新增端点按 WAC-503 合规新建），
// 只含安全字段。
func CreateWischoicerWalletUnifiedRecharge(c *gin.Context) {
	// 纵深防御：与路由挂载双闸同构的第二道闸——钱包 façade 未就绪（Token A/基址
	// 缺失）或新链路开关关闭时，即便被误挂载也拒绝。
	if !common.WischoicerWalletRechargeEnabled || !common.WischoicerUnifiedRechargeEnabled {
		walletUnifiedError(c, http.StatusNotFound, walletUnifiedCodeNotFound, "充值入口暂不可用")
		return
	}

	userID := c.GetInt("id")
	if userID <= 0 {
		walletUnifiedError(c, http.StatusUnauthorized, walletUnifiedCodeUnauthorized, "请先登录")
		return
	}

	var req createWalletUnifiedRechargeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		walletUnifiedError(c, http.StatusBadRequest, walletUnifiedCodeInvalidArgument, "充值请求参数有误，请刷新重试")
		return
	}

	// 新链路金额门禁：任意整数元 1..100000；0、负数、非整元、超上界一律拒绝。
	if !common.IsUnifiedRechargeQuantityAllowed(req.AmountCents) {
		walletUnifiedError(c, http.StatusBadRequest, walletUnifiedCodeInvalidArgument, "充值金额需为 1 至 100000 的整数元")
		return
	}

	// 服务端策略 SKU：开关开启但未配置时 fail-closed，绝不猜测 SKU 建单。
	skuID := common.WischoicerUnifiedRechargeSkuID
	if skuID == "" {
		common.SysError("wischoicer unified recharge enabled but sku id unconfigured: user=" + strconv.Itoa(userID))
		walletUnifiedError(c, http.StatusServiceUnavailable, walletUnifiedCodeServiceUnavailable, "充值服务暂不可用，请稍后再试")
		return
	}

	// 幂等键：缺省生成；浏览器重试复用同一值（响应回显 clientRequestId 供重试）。
	// sourceOrderId 同值派生：billing 双层幂等键 (productId, clientRequestId)/
	// (productId, sourceOrderId) 因此指向同一意图，重试必返原单。
	clientRequestID := req.ClientRequestID
	if clientRequestID == "" {
		clientRequestID = common.GetUUID()
	} else if len(clientRequestID) > wischoicerClientRequestIDMaxLen {
		walletUnifiedError(c, http.StatusBadRequest, walletUnifiedCodeInvalidArgument, "充值请求参数有误，请刷新重试")
		return
	}

	// 统一账号自然人 ID（#123 复审 B2 / R1）：billing→user 映射查询以自然人 ID
	// 为键（契约 §3），owner.id 与本钱包 ID 不同域，绝不把本地 user_id 填进去。
	// 无绑定/已撤销/非自然人形态一律 fail-closed 409 WALLET_MAPPING_NOT_FOUND。
	naturalPersonID, err := model.ResolveWischoicerNaturalPersonID(userID)
	if err != nil {
		if errors.Is(err, model.ErrWischoicerNaturalPersonMapping) {
			logger.LogWarn(c.Request.Context(), common.LogText("wischoicer wallet unified identity mapping missing user=%d", userID))
			walletUnifiedError(c, http.StatusConflict, walletUnifiedCodeWalletMappingNotFound, "账户尚未关联统一账号，请联系客服")
			return
		}
		common.SysError("wischoicer wallet unified identity lookup failed: " + model.SanitizedDBErrorText(err) + " user=" + strconv.Itoa(userID))
		walletUnifiedError(c, http.StatusInternalServerError, walletUnifiedCodeInternalError, "充值失败，请稍后再试")
		return
	}

	order, err := getWischoicerUnifiedBillingClient().CreateUnifiedOrder(c.Request.Context(), service.BillingUnifiedCreateOrderRequest{
		SkuID:           skuID,
		Quantity:        req.AmountCents / 100,
		SourceOrderID:   clientRequestID,
		ClientRequestID: clientRequestID,
		Owner: service.BillingUnifiedOwner{
			Type: "USER",
			ID:   naturalPersonID, // 统一账号自然人 ID，仅来自 UserAuth context 经映射解析
		},
		// 实际操作的自然人：钱包 façade 为登录用户本人，与 owner.id 同一自然人 ID。
		OperatorUserID: naturalPersonID,
	})
	if err != nil {
		walletUnifiedRespondBillingError(c, err)
		return
	}
	// 成功路径可见（低频 Info，结构化字段；绝不记 token）。
	logger.LogInfo(c.Request.Context(), common.LogText("wischoicer unified recharge order created user=%d orderNo=%s clientRequestId=%s skuId=%s quantity=%d amountCents=%d aggregateStatus=%s",
		userID, order.OrderNo, clientRequestID, skuID, req.AmountCents/100, req.AmountCents, order.AggregateStatus))
	c.JSON(http.StatusCreated, projectWalletUnifiedRechargeView(order, clientRequestID))
}

// walletUnifiedRechargeView 是新链路对客投影：在钱包 façade 冻结字段
// （walletRechargeView）之上追加 clientRequestId 回显（#123 复审 M4：服务端生成
// 幂等键时浏览器重试也能带同一值）。
type walletUnifiedRechargeView struct {
	walletRechargeView
	ClientRequestID string `json:"clientRequestId"`
}

// projectWalletUnifiedRechargeView 把新链路订单视图投影为对客安全形状。
// status 统一投影 aggregateStatus（#116「统一展示 aggregateStatus」口径；新链真实
// 枚举：PENDING_PAY / CLOSED / PAYMENT_SUCCESS_FULFILLING / FULFILLING / COMPLETED /
// PAYMENT_EXCEPTION / FULFILLING_RETRYING / AWAITING_MANUAL_REFUND / REFUND_FENCING /
// REFUND_VERIFYING / REFUND_BLOCKED_REVIEW / REFUNDED）。RFC 3339 时间换算 Unix 秒；
// 金额字段防御 uint64→int64（越界按 0，异常金额不会出现在面向浏览器的投影里）；
// creditAmount 等记账字段绝不出境。
func projectWalletUnifiedRechargeView(o *service.BillingUnifiedOrder, clientRequestID string) walletUnifiedRechargeView {
	if o == nil {
		return walletUnifiedRechargeView{ClientRequestID: clientRequestID}
	}
	view := walletUnifiedRechargeView{
		walletRechargeView: walletRechargeView{
			OrderNo:        o.OrderNo,
			Currency:       o.Currency,
			Status:         o.AggregateStatus,
			PayAmountCents: o.PayAmountCents,
		},
		ClientRequestID: clientRequestID,
	}
	if o.AmountCents <= math.MaxInt64 {
		view.AmountCents = int64(o.AmountCents)
	}
	if t, err := time.Parse(time.RFC3339, o.ExpireTime); err == nil {
		view.ExpireTime = t.Unix()
	}
	if t, err := time.Parse(time.RFC3339, o.CreatedAt); err == nil {
		view.CreateTime = t.Unix()
	}
	return view
}

// walletUnifiedBillingErrorMapping 是新链路专用的 billing wire 码 → 对客响应映射。
type walletUnifiedBillingErrorMapping struct {
	status  int
	code    string
	message string
}

// walletUnifiedBillingErrorTable 是新链路专用映射表（#123 复审 I1 / A-3）：键是
// billing PR #26 internal/api/handler/internal_payorders.go mapPayOrderError 的
// 真实线码全集（commit a7998280）；对客码来自上方 WAC 封闭集合。绝不复用 legacy
// walletUserMessageForCode / billingCodeForStatus（其 404→ORDER_NOT_FOUND 会误报
// 「订单不存在」）。未列出的码一律 fail-closed 503 SERVICE_UNAVAILABLE。
var walletUnifiedBillingErrorTable = map[string]walletUnifiedBillingErrorMapping{
	service.BillingErrInvalidArgument:          {http.StatusBadRequest, walletUnifiedCodeInvalidArgument, "充值金额或参数有误，请刷新重试"},
	service.BillingErrOwnerTypeUnsupported:     {http.StatusBadRequest, walletUnifiedCodeOwnerTypeUnsupported, "当前充值方式不支持该账户类型，请联系客服"},
	service.BillingErrPriceOverrideForbidden:   {http.StatusBadRequest, walletUnifiedCodePriceOverrideForbidden, "充值请求参数有误，请刷新重试"},
	service.BillingErrBenefitOverrideForbidden: {http.StatusBadRequest, walletUnifiedCodeBenefitOverrideForbidden, "充值请求参数有误，请刷新重试"},
	service.BillingErrWalletOverrideForbidden:  {http.StatusBadRequest, walletUnifiedCodeWalletOverrideForbidden, "充值请求参数有误，请刷新重试"},
	service.BillingErrBusinessOrderConflict:    {http.StatusConflict, walletUnifiedCodeOrderConflict, "存在一笔相同业务单的充值订单，请刷新查看或使用原订单"},
	service.BillingErrWalletMappingNotFound:    {http.StatusConflict, walletUnifiedCodeWalletMappingNotFound, "账户尚未关联统一账号，请联系客服"},
	service.BillingErrPriceVersionChanged:      {http.StatusConflict, walletUnifiedCodePriceVersionChanged, "价格已变更，请刷新后重试"},
	service.BillingErrPriceNotAvailable:        {http.StatusServiceUnavailable, walletUnifiedCodePriceUnavailable, "价格暂不可用，请稍后再试"},
	service.BillingErrProductNotEnabled:        {http.StatusServiceUnavailable, walletUnifiedCodeServiceUnavailable, "充值服务暂不可用，请稍后再试"},
	service.BillingErrProductTokenMismatch:     {http.StatusServiceUnavailable, walletUnifiedCodeServiceUnavailable, "充值服务暂不可用，请稍后再试"},
	service.BillingErrMappingUnavailable:       {http.StatusServiceUnavailable, walletUnifiedCodeServiceUnavailable, "充值服务暂不可用，请稍后再试"},
	service.BillingErrPriceHashMismatch:        {http.StatusServiceUnavailable, walletUnifiedCodeServiceUnavailable, "充值服务暂不可用，请稍后再试"},
	service.BillingErrInternalError:            {http.StatusServiceUnavailable, walletUnifiedCodeServiceUnavailable, "充值服务暂不可用，请稍后再试"},
}

// walletUnifiedRespondBillingError 把 billing 新链路错误映射为 WAC 平铺安全错误体。
//   - 请求上下文取消/超时：503 SERVICE_UNAVAILABLE（与 legacy 一致），不记
//     unexpected error（#123 复审 B-2）。
//   - 传输/5xx 重试耗尽、下游鉴权失败（401）、无 JSON 错误体（含 404 路由未挂载
//     的纯文本，Code 为空）：503 SERVICE_UNAVAILABLE + SysError；绝不按 legacy 码表
//     推断业务码（#123 复审 I1：create 404 不得报 ORDER_NOT_FOUND）。
//   - 表中已映射的 wire 码：按表输出；业务 4xx 分支记结构化 Warn（code/http/user，
//     不记 message 原文、不记 token）；503 结果分支记 SysError。
//   - 未知业务码：fail-closed 503 SERVICE_UNAVAILABLE + SysError，绝不透传。
//   - 非 *BillingRechargeError：500 INTERNAL_ERROR + SysError。
func walletUnifiedRespondBillingError(c *gin.Context, err error) {
	userID := c.GetInt("id")
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		logger.LogWarn(c.Request.Context(), common.LogText("wischoicer wallet unified billing canceled user=%d", userID))
		walletUnifiedError(c, http.StatusServiceUnavailable, walletUnifiedCodeServiceUnavailable, "充值服务暂不可用，请稍后再试")
		return
	}
	var berr *service.BillingRechargeError
	if !errors.As(err, &berr) {
		common.SysError("wischoicer wallet unified unexpected error: " + err.Error())
		walletUnifiedError(c, http.StatusInternalServerError, walletUnifiedCodeInternalError, "充值失败，请稍后再试")
		return
	}
	switch {
	case berr.Retryable || berr.Code == "" || berr.Code == service.BillingErrUnauthorized:
		common.SysError("wischoicer wallet unified billing unavailable: code=" + berr.Code +
			" http=" + strconv.Itoa(berr.HTTPStatus) + " user=" + strconv.Itoa(userID))
		walletUnifiedError(c, http.StatusServiceUnavailable, walletUnifiedCodeServiceUnavailable, "充值服务暂不可用，请稍后再试")
	default:
		if m, ok := walletUnifiedBillingErrorTable[berr.Code]; ok {
			if m.status < http.StatusInternalServerError {
				// 业务 4xx 已映射分支：结构化 Warn（不记 message 原文、不记 token）。
				logger.LogWarn(c.Request.Context(), common.LogText("wischoicer wallet unified billing rejected code=%s http=%d user=%d",
					berr.Code, berr.HTTPStatus, userID))
			} else {
				common.SysError("wischoicer wallet unified billing not ready: code=" + berr.Code +
					" http=" + strconv.Itoa(berr.HTTPStatus) + " user=" + strconv.Itoa(userID))
			}
			walletUnifiedError(c, m.status, m.code, m.message)
			return
		}
		// 未知业务码（billing 侧演进新增）：fail-closed 归为暂不可用，绝不透传，
		// 也不误导调用方为 new-api 内部错误（500）。记 SysError 供排查。
		common.SysError("wischoicer wallet unified billing unknown code: code=" + berr.Code +
			" http=" + strconv.Itoa(berr.HTTPStatus) + " user=" + strconv.Itoa(userID))
		walletUnifiedError(c, http.StatusServiceUnavailable, walletUnifiedCodeServiceUnavailable, "充值服务暂不可用，请稍后再试")
	}
}

// ---------------------------------------------------------------------------
// 统一收银台新链路查单与取码（#125）— GET /api/wallet/unified-recharges/:orderNo
// POST /api/wallet/unified-recharges/:orderNo/payment-attempts
// ---------------------------------------------------------------------------
//
// #101 建单响应不含 codeUrl（billing 新链建单只冻结快照）；二维码经
// §E.4 唯一入口「首取码/换码」POST /orders/{orderNo}/payment-attempts 获取。
// billing 内部链的归属锚是 Token A 绑定的 productId——用户级防越权完全落在
// 本 façade：先查单校验 owner.id == 当前登录用户的自然人 ID（不匹配一律 404
// 防枚举），才允许查单投影或换码。换码是资金敏感动作（关旧码签新码，§C.6），
// 绝不允许 A 刷掉 B 的有效码或拿到 B 单的新码。

// fetchUnifiedOrderForUser 是查单/取码共用的归属闸门：解析当前用户自然人 ID →
// 读 billing 新链订单 → 校验 owner 就是本人。任何不满足都以 WAC 平铺错误响应
// 结束并返回 handled=true；成功返回订单安全子集（OwnerID 仅供服务端比对，
// 绝不进入浏览器投影）。
func fetchUnifiedOrderForUser(c *gin.Context, userID int, orderNo string) (*service.BillingUnifiedOrderDetail, bool) {
	if orderNo == "" || len(orderNo) > wischoicerClientRequestIDMaxLen {
		walletUnifiedError(c, http.StatusBadRequest, walletUnifiedCodeInvalidArgument, "订单参数有误")
		return nil, true
	}
	naturalPersonID, err := model.ResolveWischoicerNaturalPersonID(userID)
	if err != nil {
		if errors.Is(err, model.ErrWischoicerNaturalPersonMapping) {
			logger.LogWarn(c.Request.Context(), common.LogText("wischoicer wallet unified identity mapping missing user=%d", userID))
			walletUnifiedError(c, http.StatusConflict, walletUnifiedCodeWalletMappingNotFound, "账户尚未关联统一账号，请联系客服")
			return nil, true
		}
		common.SysError("wischoicer wallet unified identity lookup failed: " + model.SanitizedDBErrorText(err) + " user=" + strconv.Itoa(userID))
		walletUnifiedError(c, http.StatusInternalServerError, walletUnifiedCodeInternalError, "充值失败，请稍后再试")
		return nil, true
	}
	detail, err := getWischoicerUnifiedBillingClient().GetUnifiedOrder(c.Request.Context(), orderNo)
	if err != nil {
		var berr *service.BillingRechargeError
		if errors.As(err, &berr) && berr.Code == service.BillingErrInvalidArgument {
			walletUnifiedError(c, http.StatusBadRequest, walletUnifiedCodeInvalidArgument, "订单参数有误")
			return nil, true
		}
		if errors.As(err, &berr) && berr.Code == service.BillingErrOrderNotFound {
			walletUnifiedError(c, http.StatusNotFound, walletUnifiedCodeNotFound, "订单不存在")
			return nil, true
		}
		walletUnifiedRespondBillingError(c, err)
		return nil, true
	}
	// 归属或订单形态任一不符：与「订单不存在」同形回应（防枚举，§I Q16），服务端
	// 按原因留审计。
	// #125 R1（m5 纵深防御）：本钱包 façade 只创建 owner.type=USER 的单（建单
	// 恒 USER，#123 复审 R3），非 USER 形态在这里出现只可能是配置错配——同样
	// 按不存在回应，绝不为它开任何查单/取码口子。
	// GH#244 / WIS-1081 评审（RFC v2 §1「读权限不授予换码权；原统一换码另验
	// PAY_ORDER、token 充值及本人自然人 USER 归属」）：自然人对上只证明「这张单
	// 属于本人」。内部链按 Token 绑定的产品域查询，产品域 ≠ 充值类型——同产品下
	// 本人的 MEMBERSHIP 等非充值单、非 PAY_ORDER 来源的旧钱包原单、他产品单都可能
	// 在这里被读到，一律不得经本 façade 查单投影或取码/换码。契约字段缺失
	// （billing 漂移）同样按不符处理，不猜测。
	ownerMismatch := detail.OwnerType != "USER" || detail.OwnerID != naturalPersonID
	formMismatch := !detail.IsWalletQuotaTopupOrder()
	if ownerMismatch || formMismatch {
		common.SysError("wischoicer wallet unified order refused: user=" + strconv.Itoa(userID) +
			" orderNo=" + detail.OrderNo +
			" reasonOwner=" + strconv.FormatBool(ownerMismatch) +
			" reasonOrderForm=" + strconv.FormatBool(formMismatch))
		walletUnifiedError(c, http.StatusNotFound, walletUnifiedCodeNotFound, "订单不存在")
		return nil, true
	}
	return detail, false
}

// walletUnifiedOrderDetailView 是查单投影：与建单响应同一冻结字段口径
// （status=aggregateStatus、时间 Unix 秒、金额人民币分）。clientRequestId 在
// billing canonical 查单契约中不存在，恒为空串保持 JSON 形状稳定。
func projectWalletUnifiedOrderDetailView(d *service.BillingUnifiedOrderDetail) walletUnifiedRechargeView {
	if d == nil {
		return walletUnifiedRechargeView{}
	}
	view := walletUnifiedRechargeView{
		walletRechargeView: walletRechargeView{
			OrderNo:        d.OrderNo,
			Currency:       d.Currency,
			Status:         d.AggregateStatus,
			PayAmountCents: d.PayAmountCents,
		},
	}
	if d.AmountCents <= math.MaxInt64 {
		view.AmountCents = int64(d.AmountCents)
	}
	if t, err := time.Parse(time.RFC3339, d.ExpireTime); err == nil {
		view.ExpireTime = t.Unix()
	}
	if t, err := time.Parse(time.RFC3339, d.CreatedAt); err == nil {
		view.CreateTime = t.Unix()
	}
	if t, err := time.Parse(time.RFC3339, d.PaidTime); err == nil {
		view.PaidTime = t.Unix()
	}
	return view
}

// GetWischoicerWalletUnifiedRecharge — GET /api/wallet/unified-recharges/:orderNo
//
// 新链路订单轮询/恢复。归属先经 fetchUnifiedOrderForUser 校验；响应只投影
// 冻结安全字段。
func GetWischoicerWalletUnifiedRecharge(c *gin.Context) {
	// 纵深防御：与路由挂载双闸同构（同 CreateWischoicerWalletUnifiedRecharge）。
	if !common.WischoicerWalletRechargeEnabled || !common.WischoicerUnifiedRechargeEnabled {
		walletUnifiedError(c, http.StatusNotFound, walletUnifiedCodeNotFound, "充值入口暂不可用")
		return
	}
	userID := c.GetInt("id")
	if userID <= 0 {
		walletUnifiedError(c, http.StatusUnauthorized, walletUnifiedCodeUnauthorized, "请先登录")
		return
	}
	detail, handled := fetchUnifiedOrderForUser(c, userID, c.Param("orderNo"))
	if handled {
		return
	}
	c.JSON(http.StatusOK, projectWalletUnifiedOrderDetailView(detail))
}

// 新链路取码路径新增的对客稳定码（WAC-403 封闭集合「仅增」；语义对齐 billing
// §E.4 换码协议：409 三态 + 502 预支付失败归 503 可重试）。
const (
	walletUnifiedCodeOrderExpired          = "ORDER_EXPIRED"
	walletUnifiedCodeAttemptSwitchProgress = "ATTEMPT_SWITCH_IN_PROGRESS"
	walletUnifiedCodePayOrderNotPayable    = "PAY_ORDER_NOT_PAYABLE"
)

// walletUnifiedPaymentAttemptView 是取码投影：201 新码带 codeUrl/attemptSeq；
// 200 orderAlreadyPaid 带 status（billing 已付分支的 aggregateStatus）。两种
// 形状互斥；outTradeNo 绝不回显（billing 侧刻意不回显，本投影亦无此字段）。
type walletUnifiedPaymentAttemptView struct {
	OrderAlreadyPaid bool   `json:"orderAlreadyPaid,omitempty"`
	OrderNo          string `json:"orderNo"`
	AttemptSeq       uint32 `json:"attemptSeq,omitempty"`
	CodeURL          string `json:"codeUrl,omitempty"`
	Status           string `json:"status,omitempty"`
	PayAmountCents   uint64 `json:"payAmountCents,omitempty"`
	// ExpireTime 是二维码有效期（Unix 秒，钱包 façade 冻结口径）。
	ExpireTime int64 `json:"expireTime,omitempty"`
	// RetryAfterSeconds 仅在 409 ATTEMPT_SWITCH_IN_PROGRESS 出现：billing 镜像
	// 真实调度退避的建议等待秒数，供前端节流重试。
	RetryAfterSeconds int64 `json:"retryAfter,omitempty"`
}

// CreateWischoicerUnifiedPaymentAttempt — POST /api/wallet/unified-recharges/:orderNo/payment-attempts
//
// 首取码与换码同一入口（§E.4）。归属先校验（防跨用户刷码）；每次调用都可能
// 推进真实换码，client 由 service 层保证不自动重试，重试由浏览器显式发起。
func CreateWischoicerUnifiedPaymentAttempt(c *gin.Context) {
	if !common.WischoicerWalletRechargeEnabled || !common.WischoicerUnifiedRechargeEnabled {
		walletUnifiedError(c, http.StatusNotFound, walletUnifiedCodeNotFound, "充值入口暂不可用")
		return
	}
	userID := c.GetInt("id")
	if userID <= 0 {
		walletUnifiedError(c, http.StatusUnauthorized, walletUnifiedCodeUnauthorized, "请先登录")
		return
	}
	orderNo := c.Param("orderNo")
	detail, handled := fetchUnifiedOrderForUser(c, userID, orderNo)
	if handled {
		return
	}

	attempt, err := getWischoicerUnifiedBillingClient().CreateUnifiedPaymentAttempt(c.Request.Context(), detail.OrderNo)
	if err != nil {
		walletUnifiedRespondAttemptError(c, err)
		return
	}
	view := walletUnifiedPaymentAttemptView{
		OrderAlreadyPaid: attempt.OrderAlreadyPaid,
		OrderNo:          attempt.OrderNo,
		AttemptSeq:       attempt.AttemptSeq,
		CodeURL:          attempt.CodeURL,
		Status:           attempt.AggregateStatus,
		PayAmountCents:   attempt.PayAmountCents,
	}
	if t, err := time.Parse(time.RFC3339, attempt.ExpireTime); err == nil {
		view.ExpireTime = t.Unix()
	}
	status := http.StatusCreated
	if attempt.OrderAlreadyPaid {
		status = http.StatusOK
		logger.LogInfo(c.Request.Context(), common.LogText("wischoicer unified payment attempt already paid user=%d orderNo=%s aggregateStatus=%s",
			userID, attempt.OrderNo, attempt.AggregateStatus))
	} else {
		logger.LogInfo(c.Request.Context(), common.LogText("wischoicer unified payment attempt code issued user=%d orderNo=%s attemptSeq=%d",
			userID, attempt.OrderNo, attempt.AttemptSeq))
	}
	c.JSON(status, view)
}

// walletUnifiedRespondAttemptError 把取码路径的 billing 错误映射为 WAC 平铺
// 安全错误体。换码协议的错误集合与建单不同（§E.4/§C.6）：
//   - 409 ATTEMPT_SWITCH_IN_PROGRESS：前尝试仍在关闭中，原样透出 billing 的
//     retryAfter（真实退避，非内部细节）供前端节流；
//   - 409 ORDER_EXPIRED / PAY_ORDER_NOT_PAYABLE：终态业务语义，逐码透出；
//   - 404 ORDER_NOT_FOUND：归属校验已先行，走到这里只会是竞态删除/边界，仍按
//     404 NOT_FOUND；
//   - 502 PREPAY_FAILED（微信预支付失败，同号可重试）与部署错配码
//     PRODUCT_TOKEN_MISMATCH / ORDER_FORBIDDEN：503 SERVICE_UNAVAILABLE；
//   - 其余（传输/5xx/未知码/ctx 取消）沿用 walletUnifiedRespondBillingError
//     的 fail-closed 口径。
func walletUnifiedRespondAttemptError(c *gin.Context, err error) {
	var berr *service.BillingRechargeError
	if !errors.As(err, &berr) {
		walletUnifiedRespondBillingError(c, err)
		return
	}
	switch berr.Code {
	case service.BillingErrAttemptSwitchInProgress:
		logger.LogWarn(c.Request.Context(), common.LogText("wischoicer wallet unified attempt switch in progress user=%d retryAfter=%d",
			c.GetInt("id"), berr.RetryAfterSeconds))
		c.JSON(http.StatusConflict, gin.H{
			"code":       walletUnifiedCodeAttemptSwitchProgress,
			"message":    "二维码正在切换，请稍后重试",
			"retryAfter": berr.RetryAfterSeconds,
		})
		return
	case service.BillingErrOrderExpired:
		walletUnifiedError(c, http.StatusConflict, walletUnifiedCodeOrderExpired, "订单已过期，请重新下单")
		return
	case service.BillingErrPayOrderNotPayable:
		walletUnifiedError(c, http.StatusConflict, walletUnifiedCodePayOrderNotPayable, "订单当前不可支付，请联系客服")
		return
	case service.BillingErrOrderNotFound:
		walletUnifiedError(c, http.StatusNotFound, walletUnifiedCodeNotFound, "订单不存在")
		return
	}
	walletUnifiedRespondBillingError(c, err)
}
