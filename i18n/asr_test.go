package i18n

import (
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
)

func TestASRErrorMessagesUseSafeCodes(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("GET", "/", nil)
	c.Request.Header.Set("Accept-Language", "zh-CN")
	require.Equal(t, "积分不足", ASRMessage(c, "CREDITS_EXHAUSTED"))
	require.Equal(t, "暂时无法使用，请稍后重试", ASRMessage(c, "untrusted raw reason"))
	c.Request.Header.Set("Accept-Language", "en")
	require.Equal(t, "Settlement unconfirmed", ASRMessage(c, "SETTLEMENT_PENDING"))
}
