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
