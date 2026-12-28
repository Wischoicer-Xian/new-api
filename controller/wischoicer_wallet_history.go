package controller

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

// ---------------------------------------------------------------------------
// Wischoicer 钱包只读能力与充值历史（#244）— 浏览器 ↔ new-api 钱包
// ---------------------------------------------------------------------------
//
// 旧建单 / 旧列表 / 旧详情三条路由默认撤下（WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED，
// 默认关）。钱包不再拿旧列表探活，也不再用旧详情查单，改走这里的三个只读端点：
//
//	GET /api/wallet/recharge-capabilities          → {unifiedAvailable, legacyAvailable}
//	GET /api/wallet/recharge-history?cursor=&limit= → {items, nextCursor}
//	GET /api/wallet/recharge-history/:orderNo       → 单个安全订单视图
//
// 边界（RFC v2 §1–§2 / v2.1）：
//   - 钱包 ID 只取自 UserAuth context（c.GetInt("id")），由 new-api 注入为 billing 的
//     newApiUserId；浏览器传来的任何身份 / 产品参数一律 400，绝不静默忽略。
//   - 下游只走 service.WischoicerWalletReadClient（专用发送槽，只读、严格 GET）；
//     发送槽缺失、billing 故障、超时或鉴权失败一律脱敏 503——不回落旧链、不拿
//     Token A 或产品列表兜底。
//   - 响应是白名单投影（projectWalletRechargeView）；列表永不带 codeUrl，codeUrl 只在
//     详情且仅当 billing 确认存量码仍有效时出现。

var (
	wischoicerWalletReadClientMu       sync.RWMutex
	wischoicerWalletReadClientInstance service.WischoicerWalletReadClient
)

// getWischoicerWalletReadClient 惰性创建钱包只读 client（包级单例；测试经
// injectMockWalletReadClient 注入）。读写分别持 RLock / Lock，与另外两个钱包
// client 的惰性初始化同一模式（WIS-550 R3：生产并发首次调用只创建一次）。
func getWischoicerWalletReadClient() service.WischoicerWalletReadClient {
	wischoicerWalletReadClientMu.RLock()
	c := wischoicerWalletReadClientInstance
	wischoicerWalletReadClientMu.RUnlock()
	if c != nil {
		return c
	}

	wischoicerWalletReadClientMu.Lock()
	defer wischoicerWalletReadClientMu.Unlock()
	if wischoicerWalletReadClientInstance != nil {
		return wischoicerWalletReadClientInstance
	}
	wischoicerWalletReadClientInstance = service.NewWischoicerWalletReadClient()
	return wischoicerWalletReadClientInstance
}

// walletRechargeCapabilitiesView 是能力接口的安全投影：只有两个布尔，说明当前
// 哪一组充值入口可达。不含额度、SKU、billing 地址或任何内部状态。
type walletRechargeCapabilitiesView struct {
	UnifiedAvailable bool `json:"unifiedAvailable"`
	LegacyAvailable  bool `json:"legacyAvailable"`
}

// GetWischoicerWalletRechargeCapabilities — GET /api/wallet/recharge-capabilities
//
// 会话只读的能力接口，取代「旧列表探活」：前端据此决定走统一、走显式兼容的旧入口，
// 或两者都不可用时收起充值入口。两个布尔与路由挂载读同一份真值表
// （common.ResolveWischoicerRechargePosture），不存在「能力说有、路由没有」的缝。
func GetWischoicerWalletRechargeCapabilities(c *gin.Context) {
	if c.GetInt("id") <= 0 {
		walletErrorResponse(c, http.StatusUnauthorized, "请先登录")
		return
	}
	posture := common.ResolveWischoicerRechargePosture(
		common.WischoicerWalletRechargeEnabled, common.WischoicerUnifiedRechargeEnabled, common.WischoicerLegacyOrderRoutesEnabled)
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": walletRechargeCapabilitiesView{
			UnifiedAvailable: posture.UnifiedAvailable,
			LegacyAvailable:  posture.LegacyAvailable,
		},
	})
}

// ListWischoicerWalletRechargeHistory — GET /api/wallet/recharge-history?cursor=&limit=
//
// 充值历史（旧钱包原单 + 统一 token 充值单，由 billing 按钱包资金池合并）。查询串是
// 白名单：只认 cursor 与 limit，各至多一次；limit 严格 1..50（默认 20），越界 400 而
// 不是静默钳制。游标失效或范围变化由 billing 答 400，前端重取首页。
func ListWischoicerWalletRechargeHistory(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		walletErrorResponse(c, http.StatusUnauthorized, "请先登录")
		return
	}
	cursor, limit, ok := parseWalletHistoryListQuery(c)
	if !ok || !walletHistoryUsable(c) {
		return
	}
	result, err := getWischoicerWalletReadClient().ListWalletOrders(c.Request.Context(), userID, cursor, limit)
	if err != nil {
		walletHistoryRespondError(c, err)
		return
	}
	items := make([]walletRechargeView, 0, len(result.Items))
	for i := range result.Items {
		view := projectWalletRechargeView(&result.Items[i])
		// 列表永不带二维码：codeUrl 仅详情（billing 列表契约同样不带，这里再钉一道）。
		view.CodeURL = ""
		items = append(items, view)
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": gin.H{
			"items":      items,
			"nextCursor": result.NextCursor,
		},
	})
}

// GetWischoicerWalletRechargeHistory — GET /api/wallet/recharge-history/:orderNo
//
// 单笔充值记录，也是旧钱包原单刷新后的查单入口：存量码仍有效时带 codeUrl 与到期
// 时间；统一单不带码，二维码仍经统一取码入口。查询串必须为空；越权与不存在同形 404。
func GetWischoicerWalletRechargeHistory(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		walletErrorResponse(c, http.StatusUnauthorized, "请先登录")
		return
	}
	orderNo := c.Param("orderNo")
	if orderNo == "" || len(orderNo) > wischoicerClientRequestIDMaxLen || orderNo != strings.TrimSpace(orderNo) ||
		len(c.Request.URL.Query()) != 0 {
		walletErrorResponse(c, http.StatusBadRequest, "订单参数有误")
		return
	}
	if !walletHistoryUsable(c) {
		return
	}
	order, err := getWischoicerWalletReadClient().GetWalletOrder(c.Request.Context(), orderNo, userID)
	if err != nil {
		walletHistoryRespondError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data":    projectWalletRechargeView(order),
	})
}

// parseWalletHistoryListQuery 解析历史列表的查询串。任何未登记的键（伪造的
// ownerId/userId/newApiUserId/enterpriseId/productId 等）、重复键或越界 limit 都
// 是 400：本接口不读的参数绝不能看起来像被采纳了。
func parseWalletHistoryListQuery(c *gin.Context) (cursor string, limit int, ok bool) {
	cursor, limit = "", 20
	for key, entries := range c.Request.URL.Query() {
		if len(entries) != 1 {
			walletErrorResponse(c, http.StatusBadRequest, "订单参数有误")
			return "", 0, false
		}
		switch key {
		case "cursor":
			cursor = entries[0]
		case "limit":
			parsed, err := strconv.Atoi(entries[0])
			if err != nil || parsed < 1 || parsed > service.BillingWalletOrderMaxLimit {
				walletErrorResponse(c, http.StatusBadRequest, "订单参数有误")
				return "", 0, false
			}
			limit = parsed
		default:
			walletErrorResponse(c, http.StatusBadRequest, "订单参数有误")
			return "", 0, false
		}
	}
	return cursor, limit, true
}

// walletReadUsable 报告钱包只读链在本实例是否可用：钱包 façade 已挂载（基址合法）
// 且发送槽就绪（非空、未与其他凭据同值）。历史两条与 credit 的归属校验共用这一道闸。
func walletReadUsable() bool {
	return common.WischoicerWalletRechargeEnabled && common.WischoicerWalletReadEnabled
}

// walletHistoryUsable 是历史读链的前置闸（纵深防御），用浏览器信封回应：钱包 façade
// 未挂载按路由不存在回应；发送槽缺失或冲突时不发任何请求，直接脱敏 503——这条读链
// 没有可回落的上游，旧 Token A 查单已随旧入口撤下。
func walletHistoryUsable(c *gin.Context) bool {
	switch {
	case !common.WischoicerWalletRechargeEnabled:
		walletErrorResponse(c, http.StatusNotFound, "充值入口暂不可用")
		return false
	case !common.WischoicerWalletReadEnabled:
		common.SysError("wischoicer wallet history is not usable on this instance: sending slot missing or shared")
		walletErrorResponse(c, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试")
		return false
	}
	return true
}

// walletHistoryRespondError 把只读历史链的错误映射为浏览器安全响应：
//   - 400 INVALID_ARGUMENT（游标失效 / 范围变化 / 入参非法）与 404 ORDER_NOT_FOUND
//     （越权、他钱包与不存在同形）按状态回应；
//   - 其余一切（传输 / 5xx / 超时 / billing 鉴权失败 / 未登记码 / 响应损坏）脱敏
//     503：不透传 billing code、message、服务名或 token，不回落旧链。
func walletHistoryRespondError(c *gin.Context, err error) {
	var berr *service.BillingRechargeError
	if errors.As(err, &berr) && !berr.Retryable {
		switch berr.Code {
		case service.BillingErrInvalidArgument:
			walletErrorResponse(c, http.StatusBadRequest, "订单参数有误")
			return
		case service.BillingErrOrderNotFound:
			walletErrorResponse(c, http.StatusNotFound, "订单不存在")
			return
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		logger.LogWarn(c.Request.Context(), common.LogText("wischoicer wallet history canceled user=%d", c.GetInt("id")))
	} else if errors.As(err, &berr) {
		common.SysError("wischoicer wallet history billing unavailable: code=" + berr.Code +
			" http=" + strconv.Itoa(berr.HTTPStatus) + " user=" + strconv.Itoa(c.GetInt("id")))
	} else {
		common.SysError("wischoicer wallet history unexpected error: " + err.Error())
	}
	walletErrorResponse(c, http.StatusServiceUnavailable, "充值服务暂不可用，请稍后再试")
}
