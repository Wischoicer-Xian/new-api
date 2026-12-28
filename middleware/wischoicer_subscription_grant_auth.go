package middleware

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

// HeaderWischoicerSubscriptionGrantToken 是 wischoicer-user 调 new-api
// C-TOC-002 订阅积分发放/回查/作废接口时携带的独立服务凭据 Header。
const HeaderWischoicerSubscriptionGrantToken = "X-Wischoicer-Subscription-Grant-Token"

// WischoicerSubscriptionGrantAuth 校验入站订阅积分服务凭据（current/next 双槽恒时比较）。
func WischoicerSubscriptionGrantAuth() gin.HandlerFunc {
	return func(c *gin.Context) {
		if !common.WischoicerSubscriptionGrantEnabled {
			wischoicerSubscriptionGrantReject(c)
			return
		}
		provided := c.GetHeader(HeaderWischoicerSubscriptionGrantToken)
		if provided == "" || !wischoicerTokenMatchesAnySlot(
			provided,
			common.WischoicerSubscriptionGrantToken,
			common.WischoicerSubscriptionGrantTokenNext,
		) {
			wischoicerSubscriptionGrantReject(c)
			return
		}
		c.Next()
	}
}

func wischoicerSubscriptionGrantReject(c *gin.Context) {
	common.SysError("wischoicer subscription-grant auth failed: client_ip=" + c.ClientIP())
	c.JSON(http.StatusUnauthorized, gin.H{
		"success": false,
		"code":    "UNAUTHORIZED",
		"message": "UNAUTHORIZED",
	})
	c.Abort()
}
