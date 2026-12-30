package middleware

import (
	"github.com/gin-gonic/gin"
	"net/http"
	"os"
)

// NoStore 让内部身份组的响应（含鉴权中间件提前返回的 401）都不被缓存。
func NoStore() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Next()
	}
}

func WischoicerIdentityAuth() gin.HandlerFunc {
	secret := os.Getenv("WISCHOICER_IDENTITY_TOKEN")
	return func(c *gin.Context) {
		provided := c.GetHeader("X-Wischoicer-Identity-Token")
		if len(secret) < 32 || provided == "" || !wischoicerTokenMatchesAnySlot(provided, secret, "") {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		c.Next()
	}
}

// WischoicerIdentityAuthJSON 是 401 带 JSON 平铺错误体的鉴权变体，仅供
// WIS-1086 T10 迁移端点使用（RFC v2 §2：调用方要按响应体 code 分类，裸 401
// 会被当成代理故障）。既有 WischoicerIdentityAuth() 不动。
func WischoicerIdentityAuthJSON() gin.HandlerFunc {
	secret := os.Getenv("WISCHOICER_IDENTITY_TOKEN")
	return func(c *gin.Context) {
		provided := c.GetHeader("X-Wischoicer-Identity-Token")
		if len(secret) < 32 || provided == "" || !wischoicerTokenMatchesAnySlot(provided, secret, "") {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"code":    "UNAUTHORIZED",
				"message": "identity token missing or invalid",
			})
			return
		}
		c.Next()
	}
}
