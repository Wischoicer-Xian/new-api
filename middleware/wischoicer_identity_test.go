package middleware

import (
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestManagedRouteFailsClosed(t *testing.T) {
	good := strings.Repeat("a", 32)
	for _, test := range []struct {
		configured, provided string
		status               int
	}{
		{"", "", 401}, {"short", "short", 401}, {good, "", 401}, {good, "invalid", 401}, {good, good, 204},
	} {
		t.Setenv("WISCHOICER_IDENTITY_TOKEN", test.configured)
		router := gin.New()
		router.POST("/", WischoicerIdentityAuth(), func(c *gin.Context) { c.Status(204) })
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.Header.Set("X-Wischoicer-Identity-Token", test.provided)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		assert.Equal(t, test.status, resp.Code)
	}
}
