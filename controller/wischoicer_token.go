package controller

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// 令牌通用原语：给机器调用方（Scoped PAT）用的原子建 Key 与幂等增量调额
// ---------------------------------------------------------------------------
//
// 两者都只作用于当前登录用户自己的令牌，用户归属只取自 UserAuth context。
// 响应字段用 camelCase，错误体带稳定 code，方便服务端调用方按状态码与 code 分支。

type ensureTokenRequest struct {
	Name string `json:"name"`
	// UnlimitedQuota / AllowUserQuotaQuery 只用于显式拒绝：本原语建出的令牌恒为有限额、
	// 且不允许用令牌查询账号额度。传 true 即 400。
	UnlimitedQuota      *bool  `json:"unlimitedQuota"`
	AllowUserQuotaQuery *bool  `json:"allowUserQuotaQuery"`
	ModelLimitsEnabled  bool   `json:"modelLimitsEnabled"`
	ModelLimits         string `json:"modelLimits"`
}

type ensureTokenResponse struct {
	Id          int    `json:"id"`
	UserId      int    `json:"userId"`
	Name        string `json:"name"`
	Key         string `json:"key"`
	Status      int    `json:"status"`
	RemainQuota int    `json:"remainQuota"`
	UsedQuota   int    `json:"usedQuota"`
	Created     bool   `json:"created"`
}

func tokenPrimitiveError(c *gin.Context, status int, code string, message string, data gin.H) {
	body := gin.H{"success": false, "code": code, "message": message}
	if data != nil {
		body["data"] = data
	}
	c.JSON(status, body)
}

func tokenPrimitiveInternalError(c *gin.Context, err error) {
	// 驱动错误消息可能内联数据值，按 GORM 日志同一套规则收敛后再落日志。
	common.SysError("token primitive failed: " + model.SanitizedDBErrorText(err))
	tokenPrimitiveError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "internal error", nil)
}

// EnsureToken — POST /api/token/ensure
//
// 按 (user_id, name) 原子查重或创建一把 0 额度、永不过期的令牌，并返回可直接使用的
// 完整 API key（带 sk- 前缀）。
// 路由声明 api_key:write；因为响应带明文 key，Scoped PAT 还必须持有 api_key:reveal。
func EnsureToken(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		tokenPrimitiveError(c, http.StatusUnauthorized, "UNAUTHORIZED", "login required", nil)
		return
	}
	if !middleware.AccessTokenHasScope(c, "api_key:reveal") {
		tokenPrimitiveError(c, http.StatusForbidden, "ACCESS_TOKEN_SCOPE_DENIED",
			"The access token lacks the required permission: api_key:reveal", nil)
		return
	}
	var req ensureTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		tokenPrimitiveError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid request body", nil)
		return
	}
	if (req.UnlimitedQuota != nil && *req.UnlimitedQuota) || (req.AllowUserQuotaQuery != nil && *req.AllowUserQuotaQuery) {
		tokenPrimitiveError(c, http.StatusBadRequest, "INVALID_ARGUMENT",
			"ensured tokens are always quota-limited and cannot query account quota", nil)
		return
	}
	params := tokenAuditParams(c)
	params["name"] = req.Name
	result, err := model.EnsureToken(model.EnsureTokenRequest{
		UserID:             userID,
		Name:               req.Name,
		ModelLimitsEnabled: req.ModelLimitsEnabled,
		ModelLimits:        req.ModelLimits,
	})
	switch {
	case errors.Is(err, model.ErrTokenEnsureConflict):
		tokenPrimitiveError(c, http.StatusConflict, "TOKEN_CONFLICT",
			"a token with the same name exists with different attributes", nil)
		return
	case errors.Is(err, model.ErrTokenEnsureLimitReached):
		tokenPrimitiveError(c, http.StatusBadRequest, "TOKEN_LIMIT_REACHED",
			"maximum number of tokens reached", nil)
		return
	case errors.Is(err, model.ErrTokenQuotaAdjustmentInvalid):
		tokenPrimitiveError(c, http.StatusBadRequest, "INVALID_ARGUMENT",
			"name is required and must not exceed 50 characters", nil)
		return
	case errors.Is(err, gorm.ErrRecordNotFound):
		tokenPrimitiveError(c, http.StatusNotFound, "USER_NOT_FOUND", "user not found", nil)
		return
	case err != nil:
		tokenPrimitiveInternalError(c, err)
		return
	}
	params["id"] = result.Token.Id
	params["created"] = result.Created
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": ensureTokenResponse{
			Id:          result.Token.Id,
			UserId:      result.Token.UserId,
			Name:        result.Token.Name,
			Key:         "sk-" + result.Token.Key,
			Status:      result.Token.Status,
			RemainQuota: result.Token.RemainQuota,
			UsedQuota:   result.Token.UsedQuota,
			Created:     result.Created,
		},
	})
}

type adjustTokenQuotaRequest struct {
	Delta          int    `json:"delta"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type adjustTokenQuotaResponse struct {
	TokenId     int  `json:"tokenId"`
	Delta       int  `json:"delta"`
	RemainQuota int  `json:"remainQuota"`
	Status      int  `json:"status"`
	Duplicate   bool `json:"duplicate"`
}

// AdjustTokenQuota — POST /api/token/:id/quota
//
// 给本人一把仍可用的有限额令牌按 (user_id, idempotencyKey) 幂等地增加 delta 额度。
// 同键同参重放返回 duplicate=true 且不再加额；同键换令牌或换金额返回 409 QUOTA_ADJUSTMENT_CONFLICT，
// 调用方据此判断这笔额度是否已经划到了别的令牌上，不要换键重试；令牌被禁用或已过期
// 返回 409 TOKEN_UNAVAILABLE，被管理员隐藏或已删除返回 404 TOKEN_NOT_FOUND。
// 令牌状态的判断先于幂等流水：一笔已经提交的调额如果事后令牌被禁用、隐藏或删除，
// 重试得到的是上面三种错误而不是 duplicate=true，所以这些错误只说明「本次没有加额」，
// 调用方转人工处理时要先核对流水，不要自动重新划拨。
func AdjustTokenQuota(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		tokenPrimitiveError(c, http.StatusUnauthorized, "UNAUTHORIZED", "login required", nil)
		return
	}
	tokenID, err := strconv.Atoi(c.Param("id"))
	if err != nil || tokenID <= 0 {
		tokenPrimitiveError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid token id", nil)
		return
	}
	var req adjustTokenQuotaRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		tokenPrimitiveError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid request body", nil)
		return
	}
	params := tokenAuditParams(c)
	params["id"] = tokenID
	params["delta"] = req.Delta
	params["idempotency_key"] = req.IdempotencyKey
	maxRemainQuota := maxTokenQuota()
	if maxRemainQuota <= 0 {
		// 没有可信的上限就不调额，模型层也不接受无上限的调用。
		common.SysError("token quota adjustment refused: max token quota is not configured")
		tokenPrimitiveError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "internal error", nil)
		return
	}
	result, err := model.AdjustTokenQuota(model.AdjustTokenQuotaRequest{
		UserID:         userID,
		TokenID:        tokenID,
		Delta:          req.Delta,
		IdempotencyKey: req.IdempotencyKey,
		MaxRemainQuota: maxRemainQuota,
	})
	switch {
	case errors.Is(err, model.ErrTokenQuotaAdjustmentNotFound):
		tokenPrimitiveError(c, http.StatusNotFound, "TOKEN_NOT_FOUND", "token not found", nil)
		return
	case errors.Is(err, model.ErrTokenQuotaAdjustmentInvalid):
		tokenPrimitiveError(c, http.StatusBadRequest, "INVALID_ARGUMENT",
			"delta must be positive within quota range and idempotencyKey must match [A-Za-z0-9:._-]{1,128}", nil)
		return
	case errors.Is(err, model.ErrTokenQuotaAdjustmentConflict):
		tokenPrimitiveError(c, http.StatusConflict, "QUOTA_ADJUSTMENT_CONFLICT",
			"this idempotency key was already used for a different token or amount", nil)
		return
	case errors.Is(err, model.ErrTokenQuotaAdjustmentUnavailable):
		tokenPrimitiveError(c, http.StatusConflict, "TOKEN_UNAVAILABLE",
			"the token is disabled or expired and cannot receive quota", nil)
		return
	case err != nil:
		tokenPrimitiveInternalError(c, err)
		return
	}
	params["duplicate"] = result.Duplicate
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": adjustTokenQuotaResponse{
			TokenId:     result.TokenId,
			Delta:       result.Delta,
			RemainQuota: result.RemainQuota,
			Status:      result.Status,
			Duplicate:   result.Duplicate,
		},
	})
}
