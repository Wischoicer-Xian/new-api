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
	// Delta 为正加额、为负减额；0 非法。
	Delta int `json:"delta"`
	// ClampToZero 只对减额有效。省略或 true：余额不足时按实际可扣减额结算，扣到 0 为止；
	// false：余额不够扣满就整笔拒绝，不落流水。
	ClampToZero    *bool  `json:"clampToZero"`
	Period         string `json:"period"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type adjustTokenQuotaResponse struct {
	TokenId      int  `json:"tokenId"`
	Delta        int  `json:"delta"`
	AppliedDelta int  `json:"appliedDelta"`
	RemainQuota  int  `json:"remainQuota"`
	Status       int  `json:"status"`
	Duplicate    bool `json:"duplicate"`
}

// AdjustTokenQuota — POST /api/token/:id/quota
//
// 给本人一把有限额令牌按 (user_id, idempotencyKey) 幂等地调整 delta 额度：正数加额，负数减额。
// 同键同参重放返回 duplicate=true 且不再调额；同键换令牌或换金额返回 409 QUOTA_ADJUSTMENT_CONFLICT，
// 调用方据此判断这笔额度是否已经划到了别的令牌上，不要换键重试；加额遇到被禁用或已过期的令牌
// 返回 409 TOKEN_UNAVAILABLE，被管理员隐藏或已删除返回 404 TOKEN_NOT_FOUND。
// 令牌状态的判断先于幂等流水：一笔已经提交的调额如果事后令牌被禁用、隐藏或删除，
// 重试得到的是上面这些错误而不是 duplicate=true，所以这些错误只说明「本次没有调额」，
// 调用方转人工处理时要先核对流水，不要自动重新划拨。
//
// 减额：余额不足时默认按实际可扣减额结算（appliedDelta 是实际扣减量，为负数，余额最低到 0），
// 传 clampToZero=false 则余额不够扣满就整笔拒绝并返回 409 QUOTA_INSUFFICIENT，不落流水。
// 减额对已停用、已过期的令牌照常生效且从不改写 status；扣到 0 由 ValidateUserToken 按耗尽处理，之后加额补回余额。
// period 是可选的周期标识，只进审计与结构化日志，new-api 不解释它。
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
	// 与 ensure 的可选布尔同一写法：指针区分「未传」与显式 false。
	rejectIfInsufficient := req.ClampToZero != nil && !*req.ClampToZero
	params := tokenAuditParams(c)
	params["id"] = tokenID
	params["delta"] = req.Delta
	params["idempotency_key"] = req.IdempotencyKey
	if req.Period != "" {
		params["period"] = req.Period
	}
	if rejectIfInsufficient {
		params["reject_if_insufficient"] = true
	}
	maxRemainQuota := maxTokenQuota()
	if maxRemainQuota <= 0 {
		// 没有可信的上限就不调额，模型层也不接受无上限的调用。
		common.SysError("token quota adjustment refused: max token quota is not configured")
		tokenPrimitiveError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "internal error", nil)
		return
	}
	result, err := model.AdjustTokenQuota(model.AdjustTokenQuotaRequest{
		UserID:               userID,
		TokenID:              tokenID,
		Delta:                req.Delta,
		IdempotencyKey:       req.IdempotencyKey,
		MaxRemainQuota:       maxRemainQuota,
		RejectIfInsufficient: rejectIfInsufficient,
		Period:               req.Period,
	})
	switch {
	case errors.Is(err, model.ErrTokenQuotaAdjustmentNotFound):
		tokenPrimitiveError(c, http.StatusNotFound, "TOKEN_NOT_FOUND", "token not found", nil)
		return
	case errors.Is(err, model.ErrTokenQuotaInsufficient):
		tokenPrimitiveError(c, http.StatusConflict, "QUOTA_INSUFFICIENT",
			"the token balance cannot cover the requested decrease", nil)
		return
	case errors.Is(err, model.ErrTokenQuotaAdjustmentInvalid):
		tokenPrimitiveError(c, http.StatusBadRequest, "INVALID_ARGUMENT",
			"delta must be non-zero within quota range, idempotencyKey must match [A-Za-z0-9:._-]{1,128} and period must match [A-Za-z0-9:._-]{0,64}", nil)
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
	params["applied_delta"] = result.AppliedDelta
	params["remain_quota"] = result.RemainQuota
	common.SetContextKey(c, constant.ContextKeyTokenAuditSucceeded, true)
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"data": adjustTokenQuotaResponse{
			TokenId:      result.TokenId,
			Delta:        result.Delta,
			AppliedDelta: result.AppliedDelta,
			RemainQuota:  result.RemainQuota,
			Status:       result.Status,
			Duplicate:    result.Duplicate,
		},
	})
}

// GetTokenUsageSummary — GET /api/token/:id/usage-summary
//
// 给本人一把令牌按日志记录时间查 [startTimestamp, endTimestamp]（Unix 秒，闭区间，最多 92 天）
// 的实际净消费：消费计正、退款计负，净额 = 消费 - 退款。只读，无副作用。
// 令牌停用或软删后仍可查，不依赖令牌自身的 Key；他人令牌按 404 TOKEN_NOT_FOUND 处理。
// 消费日志被全局关掉时返回 503 USAGE_LOGS_DISABLED，不拿 0 冒充「没有消费」。
// 这是新端点：成功直接返回数据，错误体只有 code 与 message，不沿用上面两个原语的 success 信封。
func GetTokenUsageSummary(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		tokenUsageError(c, http.StatusUnauthorized, "UNAUTHORIZED", "login required")
		return
	}
	tokenID, err := strconv.Atoi(c.Param("id"))
	if err != nil || tokenID <= 0 {
		tokenUsageError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid token id")
		return
	}
	start, startErr := strconv.ParseInt(c.Query("startTimestamp"), 10, 64)
	end, endErr := strconv.ParseInt(c.Query("endTimestamp"), 10, 64)
	switch {
	case startErr != nil || endErr != nil || start <= 0 || end <= 0 || start > end:
		tokenUsageError(c, http.StatusBadRequest, "INVALID_ARGUMENT",
			"startTimestamp and endTimestamp are required Unix seconds with start <= end")
		return
	case end-start > model.TokenUsageMaxWindowSeconds:
		tokenUsageError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "the query window must not exceed 92 days")
		return
	}
	summary, err := model.GetTokenUsageSummary(userID, tokenID, start, end)
	switch {
	case errors.Is(err, model.ErrTokenQuotaAdjustmentNotFound):
		tokenUsageError(c, http.StatusNotFound, "TOKEN_NOT_FOUND", "token not found")
		return
	case errors.Is(err, model.ErrTokenUsageLogDisabled):
		tokenUsageError(c, http.StatusServiceUnavailable, "USAGE_LOGS_DISABLED",
			"consume logs are disabled, so actual usage cannot be reported")
		return
	case err != nil:
		common.SysError("token usage summary failed: " + model.SanitizedDBErrorText(err))
		tokenUsageError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "internal error")
		return
	}
	c.JSON(http.StatusOK, summary)
}

func tokenUsageError(c *gin.Context, status int, code string, message string) {
	c.JSON(status, gin.H{"code": code, "message": message})
}

// GetTokenInFlight — GET /api/token/:id/in-flight
//
// 给本人一把令牌查在途预占，只读无副作用。响应平铺（不套 success/data），
// 令牌停用、过期或软删后仍可查；他人令牌按 404 TOKEN_NOT_FOUND 处理。
// 这是新端点：错误体只有 code 与 message，与 usage-summary 一致。
func GetTokenInFlight(c *gin.Context) {
	userID := c.GetInt("id")
	if userID <= 0 {
		tokenUsageError(c, http.StatusUnauthorized, "UNAUTHORIZED", "login required")
		return
	}
	tokenID, err := strconv.Atoi(c.Param("id"))
	if err != nil || tokenID <= 0 {
		tokenUsageError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid token id")
		return
	}
	summary, err := model.GetTokenQuotaInFlight(userID, tokenID)
	switch {
	case errors.Is(err, model.ErrTokenQuotaAdjustmentNotFound):
		tokenUsageError(c, http.StatusNotFound, "TOKEN_NOT_FOUND", "token not found")
		return
	case errors.Is(err, model.ErrTokenQuotaAdjustmentInvalid):
		tokenUsageError(c, http.StatusBadRequest, "INVALID_ARGUMENT", "invalid token id")
		return
	case err != nil:
		common.SysError("token in-flight holds query failed: " + model.SanitizedDBErrorText(err))
		tokenUsageError(c, http.StatusInternalServerError, "INTERNAL_ERROR", "internal error")
		return
	}
	c.JSON(http.StatusOK, summary)
}
