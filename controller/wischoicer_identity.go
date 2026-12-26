package controller

import (
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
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
