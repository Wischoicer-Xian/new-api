package middleware

import (
	"github.com/gin-gonic/gin"
	"net/http"
	"os"
)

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
