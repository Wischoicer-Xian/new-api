package i18n

import "github.com/gin-gonic/gin"

// ASRMessage 只允许已知分类进入翻译器，未知上游正文和底层错误永不透传。
func ASRMessage(c *gin.Context, code string) string {
	if err := Init(); err != nil {
		return "UNAVAILABLE"
	}
	key := "asr.unavailable"
	switch code {
	case "INVALID_ARGUMENT":
		key = "asr.invalid_request"
	case "NOT_FOUND":
		key = "asr.receipt_unavailable"
	case "CONFLICT":
		key = "asr.changed"
	case "UNAUTHORIZED", "ACCESS_REVOKED", "FORBIDDEN":
		key = "asr.denied"
	case "CREDITS_EXHAUSTED":
		key = "asr.insufficient"
	case "SETTLEMENT_PENDING":
		key = "asr.unconfirmed"
	case "RATE_LIMITED":
		key = "asr.busy"
	}
	return T(c, key)
}
