package i18n

import "github.com/gin-gonic/gin"

// ASRMessage 只允许已知分类进入翻译器，未知上游正文和底层错误永不透传。
func ASRMessage(c *gin.Context, code string) string {
	if err := Init(); err != nil {
		return "UNAVAILABLE"
	}
	key := MsgASRUnavailable
	switch code {
	case "INVALID_ARGUMENT":
		key = MsgASRInvalidRequest
	case "NOT_FOUND":
		key = MsgASRReceiptUnavailable
	case "CONFLICT":
		key = MsgASRChanged
	case "UNAUTHORIZED", "ACCESS_REVOKED", "FORBIDDEN":
		key = MsgASRDenied
	case "CREDITS_EXHAUSTED":
		key = MsgASRInsufficient
	case "SETTLEMENT_PENDING":
		key = MsgASRUnconfirmed
	case "RATE_LIMITED":
		key = MsgASRBusy
	}
	return T(c, key)
}
