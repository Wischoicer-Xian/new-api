package controller

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// 使用策略投影接口（workspace #332），user → new-api。
//
// 契约：
//   - 鉴权沿用订阅积分发放的内部令牌（middleware.WischoicerSubscriptionGrantAuth）；current 槽为空时整组路由不挂载。
//   - 响应平铺、字段 camelCase，不套 success / data 信封；失败是平铺的 {code,message}。
//   - 只增字段：请求体的未知字段被忽略，policy 里的未知字段由 model 层原样保存并原样返回。
//     user 可以先于 new-api 新增字段，旧版 new-api 既不拒绝也不丢弃。
//   - 托管账户由三元组确定，并且必须属于路径里的产品：cloudId 形如 p:<productCode>:<主体>，
//     不属于同一托管账户或不是该产品的账户一律 403 IDENTITY_MISMATCH，调用方因此指定不了任意账户。
//   - 写入与回读是同一份策略的两个视图：回读原样带回三元组与版本，user 推送后据此确认 new-api
//     存的是哪个账户的哪个版本。
//   - status 按产品读，只要内部令牌、不需要托管账户：产品还没有任何会员时 user 也必须能读到执行状态。
//     billingEnabled 表示该产品的费率换算与分摊扣费已经可以执行；那部分由后续任务接入，
//     在它就绪之前恒为 false，user 的发布复核据此拒绝发布带权益的 SKU，而不是放行一个兑现不了的权益。

// wischoicerUsagePolicyBillingImplemented 在费率换算与分摊扣费接入并通过回归之后才改为 true。
// 现在没有任何扣费路径读取使用策略，如实回报 false。
const wischoicerUsagePolicyBillingImplemented = false

type wischoicerUsagePolicyPutPayload struct {
	Version int64           `json:"version"`
	CloudID string          `json:"cloudId"`
	UserID  int             `json:"userId"`
	TokenID int             `json:"tokenId"`
	Policy  json.RawMessage `json:"policy"`
}

type wischoicerUsagePolicyVersionResponse struct {
	Applied bool  `json:"applied"`
	Version int64 `json:"version"`
}

type wischoicerUsagePolicyResponse struct {
	CloudID string `json:"cloudId"`
	UserID  int    `json:"userId"`
	TokenID int    `json:"tokenId"`
	Version int64  `json:"version"`
	// Policy 是 user 编写、new-api 不解释的策略文档，原样保存、原样带回：文档里的字段名不属于本接口的契约，
	// 外层字段名 policy 由 WAC 合规断言覆盖。类型写 any 而不是 json.RawMessage——断言对无法静态展开的
	// 字段 fail-closed 报 $nested，而例外清单只减不增，新端点登记不了。
	Policy any `json:"policy"`
}

type wischoicerUsagePolicyStatusResponse struct {
	BillingEnabled    bool `json:"billingEnabled"`
	RealtimeAsrActive bool `json:"realtimeAsrActive"`
}

// resolveWischoicerUsagePolicyOwner 校验三元组属于同一托管账户，且该账户属于路径里的产品。
func resolveWischoicerUsagePolicyOwner(c *gin.Context, productCode, cloudID string, userID, tokenID int) bool {
	owner := model.WischoicerIdentity{CloudID: cloudID, UserID: userID, TokenID: tokenID}
	if !strings.HasPrefix(cloudID, "p:"+productCode+":") {
		return false
	}
	if _, _, err := owner.Resolve(model.DB.WithContext(c.Request.Context())); err != nil {
		return false
	}
	return true
}

// PutWischoicerUsagePolicy — PUT /api/internal/wischoicer/usage-policies/:productCode
func PutWischoicerUsagePolicy(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	productCode := strings.TrimSpace(c.Param("productCode"))
	var req wischoicerUsagePolicyPutPayload
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_ARGUMENT", "message": "invalid request body"})
		return
	}
	if req.CloudID == "" || req.UserID <= 0 || req.TokenID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_ARGUMENT", "message": "missing identity fields"})
		return
	}
	if !resolveWischoicerUsagePolicyOwner(c, productCode, req.CloudID, req.UserID, req.TokenID) {
		c.JSON(http.StatusForbidden, gin.H{"code": "IDENTITY_MISMATCH", "message": "managed identity mismatch"})
		return
	}
	applied, version, err := model.PutWischoicerUsagePolicy(c.Request.Context(), model.WischoicerUsagePolicy{
		UserID:      req.UserID,
		ProductCode: productCode,
		Version:     req.Version,
		PolicyJSON:  model.LongText(req.Policy),
	})
	switch {
	case errors.Is(err, model.ErrWischoicerUsagePolicyInvalidArgument):
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_ARGUMENT", "message": err.Error()})
	case err != nil:
		common.SysError("wischoicer usage policy put failed: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": "USAGE_POLICY_UNAVAILABLE", "message": "usage policy write failed"})
	default:
		c.JSON(http.StatusOK, wischoicerUsagePolicyVersionResponse{Applied: applied, Version: version})
	}
}

// GetWischoicerUsagePolicy — GET /api/internal/wischoicer/usage-policies/:productCode?cloudId=&userId=&tokenId=
func GetWischoicerUsagePolicy(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	productCode := strings.TrimSpace(c.Param("productCode"))
	cloudID := strings.TrimSpace(c.Query("cloudId"))
	userID, userIDErr := strconv.Atoi(c.Query("userId"))
	tokenID, tokenIDErr := strconv.Atoi(c.Query("tokenId"))
	if cloudID == "" || userIDErr != nil || tokenIDErr != nil || userID <= 0 || tokenID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_ARGUMENT", "message": "missing identity fields"})
		return
	}
	if !resolveWischoicerUsagePolicyOwner(c, productCode, cloudID, userID, tokenID) {
		c.JSON(http.StatusForbidden, gin.H{"code": "IDENTITY_MISMATCH", "message": "managed identity mismatch"})
		return
	}
	row, err := model.GetWischoicerUsagePolicy(c.Request.Context(), userID, productCode)
	switch {
	case errors.Is(err, model.ErrWischoicerUsagePolicyInvalidArgument):
		c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_ARGUMENT", "message": err.Error()})
	case errors.Is(err, model.ErrWischoicerUsagePolicyNotFound):
		c.JSON(http.StatusNotFound, gin.H{"code": "USAGE_POLICY_NOT_FOUND", "message": err.Error()})
	case err != nil:
		common.SysError("wischoicer usage policy query failed: " + err.Error())
		c.JSON(http.StatusServiceUnavailable, gin.H{"code": "USAGE_POLICY_UNAVAILABLE", "message": "query failed"})
	default:
		c.JSON(http.StatusOK, wischoicerUsagePolicyResponse{
			CloudID: cloudID,
			UserID:  userID,
			TokenID: tokenID,
			Version: row.Version,
			Policy:  json.RawMessage(row.PolicyJSON),
		})
	}
}

// GetWischoicerUsagePolicyStatus — GET /api/internal/wischoicer/usage-policies/:productCode/status
// realtimeASRSessionsActive 由路由层注入，回报某产品的在线转写入口是否启用。
func GetWischoicerUsagePolicyStatus(realtimeASRSessionsActive func(productCode string) bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		productCode := strings.TrimSpace(c.Param("productCode"))
		if productCode == "" || len(productCode) > model.WischoicerUsagePolicyProductMaxLen {
			c.JSON(http.StatusBadRequest, gin.H{"code": "INVALID_ARGUMENT", "message": "invalid product code"})
			return
		}
		c.JSON(http.StatusOK, wischoicerUsagePolicyStatusResponse{
			BillingEnabled:    wischoicerUsagePolicyBillingImplemented,
			RealtimeAsrActive: realtimeASRSessionsActive(productCode),
		})
	}
}
