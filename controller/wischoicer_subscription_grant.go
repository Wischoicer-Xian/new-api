package controller

import (
	"errors"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

type wischoicerSubscriptionGrantPayload struct {
	CloudId             string `json:"cloud_id"`
	UserId              int    `json:"user_id"`
	TokenId             int    `json:"token_id"`
	ProductCode         string `json:"product_code"`
	GrantKey            string `json:"grant_key"`
	AmountQuota         int64  `json:"amount_quota"`
	StartTime           int64  `json:"start_time"`
	EndTime             int64  `json:"end_time"`
	AllowWalletOverflow *bool  `json:"allow_wallet_overflow"`
	Reason              string `json:"reason"`
}

type wischoicerSubscriptionVoidPayload struct {
	Reason string `json:"reason"`
}

// 窗口调整接口用平铺的 camelCase，不复用上面两个存量载荷的 snake_case：它是新端点，按 WAC 从一开始就合规。
// 存量发放 / 回查 / 作废三个端点的形状是已发布的契约，保持不变。
type wischoicerSubscriptionWindowPayload struct {
	StartTime       int64 `json:"startTime"`
	EndTime         int64 `json:"endTime"`
	TimelineVersion int64 `json:"timelineVersion"`
}

type wischoicerSubscriptionWindowResponse struct {
	Applied         bool  `json:"applied"`
	TimelineVersion int64 `json:"timelineVersion"`
}

// PutWischoicerSubscriptionGrantWindow — PUT /api/internal/wischoicer/subscriptions/grants/:productCode/:grantKey/window
// 按时间轴版本设置一个发放桶的窗口。完整契约（只写更大版本、允许终点已成过去、endTime <= startTime 表示停用、
// 已作废的桶不调整）见 model.AdjustWischoicerSubscriptionGrantWindow。
func PutWischoicerSubscriptionGrantWindow(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req wischoicerSubscriptionWindowPayload
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_ARGUMENT", "message": "invalid request body"})
		return
	}
	result, err := model.AdjustWischoicerSubscriptionGrantWindow(c.Request.Context(), model.WischoicerGrantWindowRequest{
		ProductCode:     c.Param("productCode"),
		GrantKey:        c.Param("grantKey"),
		StartTime:       req.StartTime,
		EndTime:         req.EndTime,
		TimelineVersion: req.TimelineVersion,
	})
	switch {
	case errors.Is(err, model.ErrWischoicerGrantInvalidArgument):
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_ARGUMENT", "message": err.Error()})
	case errors.Is(err, model.ErrWischoicerGrantNotFound):
		c.JSON(http.StatusNotFound, gin.H{"code": "GRANT_NOT_FOUND", "message": err.Error()})
	case errors.Is(err, model.ErrWischoicerGrantInconsistent):
		common.SysError("wischoicer subscription grant window inconsistent: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": "GRANT_INCONSISTENT", "message": "grant state inconsistent"})
	case err != nil:
		common.SysError("wischoicer subscription grant window failed: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": "GRANT_UNAVAILABLE", "message": "window adjust failed"})
	default:
		c.JSON(http.StatusOK, wischoicerSubscriptionWindowResponse{
			Applied:         result.Applied,
			TimelineVersion: result.TimelineVersion,
		})
	}
}

// PostWischoicerSubscriptionGrant — POST /api/internal/wischoicer/subscriptions/grants
func PostWischoicerSubscriptionGrant(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req wischoicerSubscriptionGrantPayload
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "code": "INVALID_ARGUMENT", "message": "invalid request body"})
		return
	}
	if req.CloudId == "" || req.UserId <= 0 || req.TokenId <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "code": "INVALID_ARGUMENT", "message": "missing identity fields"})
		return
	}
	owner := model.WischoicerIdentity{
		CloudID: req.CloudId,
		UserID:  req.UserId,
		TokenID: req.TokenId,
	}
	if _, _, err := owner.Resolve(model.DB.WithContext(c.Request.Context())); err != nil {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "code": "IDENTITY_MISMATCH", "message": "managed identity mismatch"})
		return
	}
	allowOverflow := true
	if req.AllowWalletOverflow != nil {
		allowOverflow = *req.AllowWalletOverflow
	}
	view, err := model.GrantWischoicerSubscription(c.Request.Context(), model.WischoicerSubscriptionGrantRequest{
		CloudId:             req.CloudId,
		UserId:              req.UserId,
		ProductCode:         req.ProductCode,
		GrantKey:            req.GrantKey,
		AmountQuota:         req.AmountQuota,
		StartTime:           req.StartTime,
		EndTime:             req.EndTime,
		AllowWalletOverflow: allowOverflow,
		Reason:              req.Reason,
	})
	switch {
	case errors.Is(err, model.ErrWischoicerGrantInvalidArgument):
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "code": "INVALID_ARGUMENT", "message": err.Error()})
	case errors.Is(err, model.ErrWischoicerGrantConflict):
		c.JSON(http.StatusConflict, gin.H{"success": false, "code": "GRANT_CONFLICT", "message": err.Error()})
	case errors.Is(err, model.ErrWischoicerGrantInconsistent):
		common.SysError("wischoicer subscription grant inconsistent: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "code": "GRANT_INCONSISTENT", "message": "grant state inconsistent"})
	case err != nil:
		common.SysError("wischoicer subscription grant failed: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "code": "GRANT_UNAVAILABLE", "message": "grant failed"})
	default:
		common.ApiSuccess(c, view)
	}
}

// GetWischoicerSubscriptionGrant — GET /api/internal/wischoicer/subscriptions/grants/:productCode/:grantKey
func GetWischoicerSubscriptionGrant(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	view, err := model.GetWischoicerSubscriptionGrant(
		c.Request.Context(),
		c.Param("productCode"),
		c.Param("grantKey"),
	)
	switch {
	case errors.Is(err, model.ErrWischoicerGrantInvalidArgument):
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "code": "INVALID_ARGUMENT", "message": err.Error()})
	case errors.Is(err, model.ErrWischoicerGrantNotFound):
		c.JSON(http.StatusNotFound, gin.H{"success": false, "code": "GRANT_NOT_FOUND", "message": err.Error()})
	case errors.Is(err, model.ErrWischoicerGrantInconsistent):
		common.SysError("wischoicer subscription grant query inconsistent: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "code": "GRANT_INCONSISTENT", "message": "grant state inconsistent"})
	case err != nil:
		common.SysError("wischoicer subscription grant query failed: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "code": "GRANT_UNAVAILABLE", "message": "query failed"})
	default:
		common.ApiSuccess(c, view)
	}
}

// PostWischoicerSubscriptionGrantVoid — POST /api/internal/wischoicer/subscriptions/grants/:productCode/:grantKey/void
func PostWischoicerSubscriptionGrantVoid(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req wischoicerSubscriptionVoidPayload
	if c.Request.Body != nil && c.Request.ContentLength > 0 {
		if err := common.DecodeJson(c.Request.Body, &req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "code": "INVALID_ARGUMENT", "message": "invalid request body"})
			return
		}
	}
	view, err := model.VoidWischoicerSubscriptionGrant(
		c.Request.Context(),
		c.Param("productCode"),
		c.Param("grantKey"),
		req.Reason,
	)
	switch {
	case errors.Is(err, model.ErrWischoicerGrantInvalidArgument):
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "code": "INVALID_ARGUMENT", "message": err.Error()})
	case errors.Is(err, model.ErrWischoicerGrantNotFound):
		c.JSON(http.StatusNotFound, gin.H{"success": false, "code": "GRANT_NOT_FOUND", "message": err.Error()})
	case errors.Is(err, model.ErrWischoicerGrantInconsistent):
		common.SysError("wischoicer subscription grant void inconsistent: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "code": "GRANT_INCONSISTENT", "message": "grant state inconsistent"})
	case err != nil:
		common.SysError("wischoicer subscription grant void failed: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "code": "GRANT_UNAVAILABLE", "message": "void failed"})
	default:
		common.ApiSuccess(c, view)
	}
}
