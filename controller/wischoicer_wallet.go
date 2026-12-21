package controller

import (
	"errors"
	"net/http"
	"strconv"
	"sync"

	"github.com/QuantumNous/new-api/common"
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

// CreateWischoicerWalletRecharge — POST /api/wallet/recharges
//
// 创建或重取充值订单。newApiUserID 仅来自 UserAuth context；金额档位服务端门禁；
// clientRequestId 缺省时生成。响应只投影安全字段。
func CreateWischoicerWalletRecharge(c *gin.Context) {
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

// walletMachineBillingError 把 billing 查单错误映射为带稳定 code 的响应。
// 只透出登记过的 billing 业务错误码，状态码与文案和 walletRespondBillingError 一致；
// 空错误码（重定向、响应无法解码）、未登记的错误码以及传输与鉴权故障一律归为
// UPSTREAM_UNAVAILABLE。可重试的传输状态优先于响应体里可能带着的业务码：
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
		berr.Code == service.BillingErrOrderNotFound,
		berr.Code == service.BillingErrOrderConflict,
		berr.Code == service.BillingErrQuotaCapacityExceeded,
		berr.Code == service.BillingErrCreditUserUnavailable:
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
// 一笔订单在 new-api 侧的入账事实。归属先经 billing 查单校验（跨用户即
// ORDER_NOT_FOUND，防枚举），再核对凭据归属。creditedQuota 直接取自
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
	// 只借用 billing 的归属过滤；订单状态由调用方另行查单。
	if _, err := getWischoicerBillingClient().GetRechargeOrder(c.Request.Context(), orderNo, userID); err != nil {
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
