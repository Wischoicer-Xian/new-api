package controller

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// WIS-1086（RFC v4）T10 原子主体转换端点：PUT 幂等推进阶段（PERSONAL 只置两表
// 个人组、ENTERPRISE 同事务剥离与置组），GET 只读对账。仅内部身份令牌可调用
// （middleware.WischoicerIdentityAuthJSON，401 带 JSON 体），不经公网网关开放。
// 请求 / 响应 ID 一律字符串域；错误平铺 {code,message}（+details），无 success
// 信封；200 回显协议标识 T10_ATOMIC_V4。

type migrationIdentityRequest struct {
	OperationID string `json:"operationId"`
	UserID      string `json:"userId"`
	TokenID     string `json:"tokenId"`
	Phase       string `json:"phase"`
	UserGroup   string `json:"userGroup"`
}

type migrationIdentityResponse struct {
	Protocol      string `json:"protocol"`
	CloudID       string `json:"cloudId"`
	UserID        string `json:"userId"`
	TokenID       string `json:"tokenId"`
	Phase         string `json:"phase"`
	OperationID   string `json:"operationId"`
	TargetGroup   string `json:"targetGroup"`
	IdentityGroup string `json:"identityGroup"`
	PreviousGroup string `json:"previousGroup"`
	AuthVersion   int64  `json:"authVersion"`
	IsChanged     bool   `json:"isChanged"`
}

func migrationErrorResponse(c *gin.Context, status int, code, message string, details any) {
	body := gin.H{"code": code, "message": message}
	if details != nil {
		body["details"] = details
	}
	c.JSON(status, body)
}

// parseMigrationIdentityIDs 把字符串域的 userId / tokenId 解析为正整数；解析失败
// 属 400 INVALID_IDENTITY，不外发原始值。
func parseMigrationIdentityIDs(rawUserID, rawTokenID string) (int, int, bool) {
	userID, userErr := strconv.Atoi(rawUserID)
	tokenID, tokenErr := strconv.Atoi(rawTokenID)
	if userErr != nil || tokenErr != nil || userID <= 0 || tokenID <= 0 {
		return 0, 0, false
	}
	return userID, tokenID, true
}

func migrationResultResponse(c *gin.Context, result *model.ManagedIdentityMigrationResult) {
	c.JSON(http.StatusOK, migrationIdentityResponse{
		Protocol:      model.WischoicerTransitionProtocol,
		CloudID:       result.CloudID,
		UserID:        strconv.Itoa(result.UserID),
		TokenID:       strconv.Itoa(result.TokenID),
		Phase:         result.Phase,
		OperationID:   result.OperationID,
		TargetGroup:   result.TargetGroup,
		IdentityGroup: result.IdentityGroup,
		PreviousGroup: result.PreviousGroup,
		AuthVersion:   result.AuthVersion,
		IsChanged:     result.IsChanged,
	})
}

// migrationModelErrorResponse 把模型层错误映射为平铺错误体。语义（RFC v2 §2 +
// RFC v4）：400 INVALID_IDENTITY；404 IDENTITY_NOT_FOUND；409 IDENTITY_CONFLICT /
// PINNED_TOKEN_GROUP（details[] 只含 tokenId、userGroup）/ STALE_PERSONAL_
// TRANSITION；503 SERVICE_UNAVAILABLE（含提交后缓存发布未确认）。
func migrationModelErrorResponse(c *gin.Context, err error) {
	var pinned *model.PinnedTokenGroupError
	switch {
	case errors.Is(err, model.ErrInvalidIdentity):
		migrationErrorResponse(c, http.StatusBadRequest, "INVALID_IDENTITY",
			"identity payload or phase target is invalid", nil)
	case errors.Is(err, model.ErrIdentityNotFound):
		migrationErrorResponse(c, http.StatusNotFound, "IDENTITY_NOT_FOUND",
			"identity triple not found or rebound", nil)
	case errors.As(err, &pinned):
		migrationErrorResponse(c, http.StatusConflict, "PINNED_TOKEN_GROUP",
			"available self-created keys are pinned on the current group", pinned.Details)
	case errors.Is(err, model.ErrStalePersonalTransition):
		migrationErrorResponse(c, http.StatusConflict, "STALE_PERSONAL_TRANSITION",
			"identity already committed to the enterprise phase", nil)
	case errors.Is(err, model.ErrIdentityConflict):
		migrationErrorResponse(c, http.StatusConflict, "IDENTITY_CONFLICT",
			"identity state conflicts with the requested transition", nil)
	case errors.Is(err, model.ErrMigrationCachePending):
		common.SysError(common.LogText("wischoicer identity migration: post-commit cache actions "+
			"unconfirmed (caller must replay same operation): cloud_id=%s err=%s",
			c.Param("cloudId"), err.Error()))
		migrationErrorResponse(c, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE",
			"transition committed but cache publish unconfirmed; replay the same operation", nil)
	default:
		common.SysError(common.LogText("wischoicer identity migration: internal error: %s", err.Error()))
		migrationErrorResponse(c, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE",
			"migration failed, state unchanged or unknown; replay to converge", nil)
	}
}

// PutManagedIdentityMigration 幂等推进主体阶段。库内已变而缓存未确认时返回 503，
// 同操作重放只重验并补发布（不重复升版、不重复剥离、不全撤新会话）。
func PutManagedIdentityMigration(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req migrationIdentityRequest
	if c.ShouldBindJSON(&req) != nil {
		migrationErrorResponse(c, http.StatusBadRequest, "INVALID_IDENTITY",
			"request body must be valid JSON", nil)
		return
	}
	userID, tokenID, ok := parseMigrationIdentityIDs(req.UserID, req.TokenID)
	if !ok {
		migrationErrorResponse(c, http.StatusBadRequest, "INVALID_IDENTITY",
			"userId and tokenId must be positive integer strings", nil)
		return
	}
	result, err := model.MigrateManagedIdentity(c.Param("cloudId"), userID, tokenID, req.OperationID, req.Phase, req.UserGroup)
	if err != nil {
		migrationModelErrorResponse(c, err)
		return
	}
	migrationResultResponse(c, result)
}

// GetManagedIdentityMigration 只读对账：当前阶段、最近操作与实际两表分组；
// 三元组须与本地匹配。GET 只证明数据库状态，不能替代 PUT 对提交后动作的确认。
func GetManagedIdentityMigration(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	userID, tokenID, ok := parseMigrationIdentityIDs(c.Query("userId"), c.Query("tokenId"))
	if !ok {
		migrationErrorResponse(c, http.StatusBadRequest, "INVALID_IDENTITY",
			"userId and tokenId query params must be positive integer strings", nil)
		return
	}
	result, err := model.GetManagedIdentityMigration(c.Param("cloudId"), userID, tokenID)
	if err != nil {
		migrationModelErrorResponse(c, err)
		return
	}
	migrationResultResponse(c, result)
}
