package controller

import (
	"errors"
	"net/http"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// #31 受信内部接口：企业专用 Scoped PAT 的 ensure / rotate / revoke。
//
// 鉴权是路由组上的 WischoicerIdentityAuth（请求头 X-Wischoicer-Identity-Token），
// 不接受用户会话、也不接受 PAT 调用这三个接口。字段命名、平铺响应与空响应体错误
// 风格跟同组的 ProvisionWischoicer / RecoverWischoicer 一致。
//
// 明文只在创建那次响应的 access_token 字段里出现；库里只存 SHA-256 指纹，审计
// 沿用 access_token.generate / access_token.revoke 的 token_ref。

type enterprisePATRequest struct {
	CloudID string   `json:"cloud_id"`
	UserID  int      `json:"user_id"`
	TokenID int      `json:"token_id"`
	Purpose string   `json:"purpose"`
	Scopes  []string `json:"scopes"`
}

func (req *enterprisePATRequest) invalid() bool {
	if req.UserID <= 0 || req.TokenID <= 0 {
		return true
	}
	_, fixed, ok := model.EnterprisePATGrant(req.Purpose)
	if !ok {
		return true
	}
	if req.Scopes == nil {
		return false
	}
	// scopes 是调用方声明的期望范围，不是请求额外权限。恰为固定集合才放行：
	// 超范围、缩窄、空集合都拒绝；空白分隔字符串会在解析阶段失败。
	normalized := slices.Clone(req.Scopes)
	slices.Sort(normalized)
	want := slices.Clone(fixed)
	slices.Sort(want)
	return !slices.Equal(slices.Compact(normalized), want)
}

// parseEnterprisePATRequest 在所有失败路径都设 no-store，且只回状态码。
func parseEnterprisePATRequest(c *gin.Context) (enterprisePATRequest, model.WischoicerIdentity, bool) {
	c.Header("Cache-Control", "no-store")
	var req enterprisePATRequest
	if common.DecodeJson(c.Request.Body, &req) != nil || req.invalid() {
		c.Status(http.StatusBadRequest)
		return enterprisePATRequest{}, model.WischoicerIdentity{}, false
	}
	identity := model.WischoicerIdentity{CloudID: req.CloudID, UserID: req.UserID, TokenID: req.TokenID}
	return req, identity, true
}

// enterprisePATRejection 把身份核验失败映射到状态码，不回显错误原文。
// 三元组不匹配、身份已撤销、账号或系统令牌不可用统一 403，不泄露是哪一种。
func enterprisePATRejection(c *gin.Context, err error) {
	code := http.StatusForbidden
	if errors.Is(err, model.ErrInvalidIdentity) {
		code = http.StatusBadRequest
	} else if !errors.Is(err, gorm.ErrRecordNotFound) && !errors.Is(err, model.ErrIdentityConflict) {
		common.SysError("enterprise scoped pat rejected: " + model.SanitizeDBError(err).Error())
		code = http.StatusInternalServerError
	}
	c.Status(code)
}

// enterprisePATSuccess 写平铺响应体的公共字段。ensure 用 created 报告是否本次新建，
// created=true 时才带明文；rotate 只带明文；revoke 只带 revoked_count。
func enterprisePATSuccess(c *gin.Context, req enterprisePATRequest, result *model.EnterprisePATResult, created *bool, revokedCount *int) {
	body := gin.H{
		"cloud_id":        req.CloudID,
		"user_id":         req.UserID,
		"purpose":         req.Purpose,
		"access_token_id": 0,
		"scopes":          []string{},
	}
	if result != nil {
		if result.Token != nil {
			body["access_token_id"] = result.Token.Id
			scopes := result.Token.GetScopes()
			if scopes == nil {
				scopes = []string{}
			}
			body["scopes"] = scopes
		}
		if result.Created {
			body["access_token"] = result.Plaintext
		}
	}
	if created != nil {
		body["created"] = *created
	}
	if revokedCount != nil {
		body["revoked_count"] = *revokedCount
	}
	c.JSON(http.StatusOK, body)
}

func enterprisePATAudit(c *gin.Context, req enterprisePATRequest, action string, token *model.UserAccessToken) {
	if token == nil {
		return
	}
	params := model.AuditFields{
		"purpose":  req.Purpose,
		"token_id": token.Id,
		"scopes":   token.GetScopes(),
	}
	model.RecordAuditLog(c, model.AuditLog{
		UserId: req.UserID, ActorRole: common.RoleCommonUser,
		Category: model.AuditCategorySecurity, Action: action, AuthMethod: "wischoicer_identity",
		Success: true, TokenRef: token.TokenHash,
		Content: action,
		Other:   model.AuditOther{Op: &model.AuditOperation{Action: action, Params: params}},
	})
}

func EnsureEnterprisePAT(c *gin.Context) {
	req, identity, ok := parseEnterprisePATRequest(c)
	if !ok {
		return
	}
	result, err := model.EnsureEnterprisePAT(identity, req.Purpose)
	if err != nil {
		enterprisePATRejection(c, err)
		return
	}
	// 审计只在事务提交之后写，避免 SQLite BUSY 重试整个事务时留重复事件。
	if result.Created {
		enterprisePATAudit(c, req, "access_token.generate", result.Token)
	}
	created := result.Created
	enterprisePATSuccess(c, req, result, &created, nil)
}

func RotateEnterprisePAT(c *gin.Context) {
	req, identity, ok := parseEnterprisePATRequest(c)
	if !ok {
		return
	}
	result, err := model.RotateEnterprisePAT(identity, req.Purpose)
	if err != nil {
		enterprisePATRejection(c, err)
		return
	}
	for i := range result.Revoked {
		enterprisePATAudit(c, req, "access_token.revoke", &result.Revoked[i])
	}
	if result.Created {
		enterprisePATAudit(c, req, "access_token.generate", result.Token)
	}
	enterprisePATSuccess(c, req, result, nil, nil)
}

func RevokeEnterprisePAT(c *gin.Context) {
	req, identity, ok := parseEnterprisePATRequest(c)
	if !ok {
		return
	}
	revoked, err := model.RevokeEnterprisePAT(identity, req.Purpose)
	if err != nil {
		enterprisePATRejection(c, err)
		return
	}
	for i := range revoked {
		enterprisePATAudit(c, req, "access_token.revoke", &revoked[i])
	}
	count := len(revoked)
	enterprisePATSuccess(c, req, nil, nil, &count)
}
