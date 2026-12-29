package controller

import (
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	"net/http"
	"strconv"
)

func ProvisionWischoicer(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req struct {
		ID                string `json:"cloud_id"`
		Username          string `json:"username"`
		Password          string `json:"password"`
		PasswordPrehashed bool   `json:"password_prehashed"`
		UserGroup         string `json:"user_group"`
	}
	if c.ShouldBindJSON(&req) != nil {
		c.Status(http.StatusBadRequest)
		return
	}
	token, err := model.ProvisionWischoicer(req.ID, req.Username, req.Password, req.UserGroup, req.PasswordPrehashed)
	switch {
	case errors.Is(err, model.ErrInvalidIdentity):
		c.Status(http.StatusBadRequest)
	case errors.Is(err, model.ErrIdentityConflict):
		c.Status(http.StatusConflict)
	case err != nil:
		c.Status(http.StatusServiceUnavailable)
	default:
		// 回显映射里实际生效的期望分组，不回显未生效的请求值（R1 I1）。
		var identity model.WischoicerIdentity
		if err := model.DB.Where("cloud_id = ?", req.ID).First(&identity).Error; err != nil {
			c.Status(http.StatusServiceUnavailable)
			return
		}
		c.JSON(http.StatusOK, gin.H{"cloud_id": req.ID, "user_id": token.UserId, "token_id": token.Id, "key": token.GetFullKey(), "user_group": identity.ExpectedGroup(), "group": token.Group})
	}
}

func RecoverWischoicer(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req struct {
		CloudID string `json:"cloud_id"`
		UserID  int    `json:"user_id"`
	}
	if c.ShouldBindJSON(&req) != nil || req.UserID <= 0 || req.CloudID == "" {
		c.Status(http.StatusBadRequest)
		return
	}
	var id model.WischoicerIdentity
	if err := model.DB.Where("cloud_id = ? AND user_id = ?", req.CloudID, req.UserID).First(&id).Error; err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	user, token, err := id.Resolve(model.DB)
	if err != nil {
		c.Status(http.StatusConflict)
		return
	}
	c.JSON(http.StatusOK, gin.H{"cloud_id": id.CloudID, "user_id": id.UserID, "token_id": id.TokenID, "key": token.GetFullKey(), "user_group": user.Group, "group": token.Group})
}

// LookupWischoicer 供 wischoicer-user 的 U1 只读身份对账查询（WIS-1085 §10.1）。
// 200 平铺返回身份三元组、分组与撤销状态（已撤销身份 key 为空串、无法解析行不外发）；
// 404 仅表示该键没有身份行；身份行存在但已撤销未生效可读、未撤销却 Resolve 不通过归 409；
// 其余读库错误一律 503，绝不冒充 404。响应平铺无 success 信封，与 #106 开户/找回的形状一致。
func LookupWischoicer(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req struct {
		CloudID string `json:"cloud_id"`
	}
	if c.ShouldBindJSON(&req) != nil || !model.ValidCloudID(req.CloudID) {
		c.Status(http.StatusBadRequest)
		return
	}
	var id model.WischoicerIdentity
	err := model.DB.WithContext(c.Request.Context()).Where("cloud_id = ?", req.CloudID).First(&id).Error
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		c.Status(http.StatusNotFound)
		return
	case err != nil:
		common.SysError("wischoicer identity lookup read failed: " + err.Error())
		c.Status(http.StatusServiceUnavailable)
		return
	}
	if id.RevokedAt != 0 {
		// 已撤销身份不解析行、不外发 Key；分组给期望分组供对账日志，撤销判定以 revoked 为准。
		c.JSON(http.StatusOK, gin.H{"cloud_id": id.CloudID, "user_id": id.UserID, "token_id": id.TokenID,
			"key": "", "user_group": id.ExpectedGroup(), "group": "", "revoked": true})
		return
	}
	user, token, resolveErr := id.Resolve(model.DB.WithContext(c.Request.Context()))
	if resolveErr != nil {
		// 行存在且未撤销，但归属 / 用户状态 / 令牌状态任一不通过：调用方定性 REJECTED。
		c.Status(http.StatusConflict)
		return
	}
	c.JSON(http.StatusOK, gin.H{"cloud_id": id.CloudID, "user_id": id.UserID, "token_id": id.TokenID,
		"key": token.GetFullKey(), "user_group": user.Group, "group": token.Group, "revoked": false})
}

func ManagedFeeOwner(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	id, err := strconv.Atoi(c.Param("id"))
	tokenID, tokenErr := strconv.Atoi(c.GetHeader("X-Wischoicer-Token-Id"))
	if err != nil || tokenErr != nil || id <= 0 || tokenID <= 0 {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	owner := model.WischoicerIdentity{CloudID: c.GetHeader("X-Wischoicer-Cloud-Id"), UserID: id, TokenID: tokenID}
	u, _, err := owner.Resolve(model.DB.WithContext(c.Request.Context()))
	if err != nil {
		c.AbortWithStatus(http.StatusForbidden)
		return
	}
	c.Set("id", id)
	c.Set("balance", gin.H{"quota": u.Quota, "used_quota": u.UsedQuota})
}

func ManagedBalance(c *gin.Context) {
	base, _ := c.MustGet("balance").(gin.H)
	quota := int64(0)
	usedQuota := int64(0)
	if v, ok := base["quota"].(int); ok {
		quota = int64(v)
	} else if v, ok := base["quota"].(int64); ok {
		quota = v
	}
	if v, ok := base["used_quota"].(int); ok {
		usedQuota = int64(v)
	} else if v, ok := base["used_quota"].(int64); ok {
		usedQuota = v
	}
	subSnap, err := model.GetManagedSubscriptionBalanceSnapshot(
		c.Request.Context(),
		c.GetInt("id"),
		model.GetDBTimestamp(),
	)
	if err != nil {
		common.SysError("managed balance subscription snapshot failed: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"code":    "BALANCE_UNAVAILABLE",
			"message": "balance snapshot unavailable",
		})
		return
	}
	totalAvailable, ok := model.SafeAddInt64(quota, subSnap.ActiveRemaining)
	if !ok {
		common.SysError("managed balance total overflow")
		c.JSON(http.StatusServiceUnavailable, gin.H{
			"success": false,
			"code":    "BALANCE_UNAVAILABLE",
			"message": "balance snapshot overflow",
		})
		return
	}
	common.ApiSuccess(c, gin.H{
		"quota":           quota,
		"used_quota":      usedQuota,
		"total_available": totalAvailable,
		"wallet": gin.H{
			"remaining": quota,
			"used":      usedQuota,
		},
		"subscription": subSnap,
	})
}

func UpdateManagedCredentials(revoke bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		var req struct {
			model.WischoicerIdentity
			Password          string `json:"password"`
			PasswordPrehashed bool   `json:"password_prehashed"`
		}
		if c.ShouldBindJSON(&req) != nil || req.CloudID == "" || req.UserID <= 0 || req.TokenID <= 0 || revoke && req.Password != "" {
			c.AbortWithStatus(http.StatusBadRequest)
			return
		}
		if err := req.UpdateCredentials(req.Password, revoke, req.PasswordPrehashed); err != nil {
			c.AbortWithStatus(http.StatusConflict)
			return
		}
		c.Status(http.StatusNoContent)
	}
}

// DetachEnterprisePersonalCredentials 供 wischoicer-user 迁移存量企业主调用：停自建普通 Key、
// 清个人认证渠道与个人访问令牌，系统 Key 与受管子 Key 保持原权限（#115）。
func DetachEnterprisePersonalCredentials(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req struct {
		CloudID string `json:"cloud_id"`
		UserID  int    `json:"user_id"`
		TokenID int    `json:"token_id"`
	}
	if c.ShouldBindJSON(&req) != nil {
		c.AbortWithStatus(http.StatusBadRequest)
		return
	}
	if err := model.DetachEnterprisePersonalCredentials(req.CloudID, req.UserID, req.TokenID); err != nil {
		switch {
		case errors.Is(err, model.ErrInvalidIdentity):
			c.AbortWithStatus(http.StatusBadRequest)
		case errors.Is(err, model.ErrIdentityConflict):
			c.AbortWithStatus(http.StatusConflict)
		default:
			c.AbortWithStatus(http.StatusServiceUnavailable)
		}
		return
	}
	c.Status(http.StatusNoContent)
}
