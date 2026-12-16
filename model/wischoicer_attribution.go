package model

import (
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// wischoicerAttributionContextKey caches the single attribution decision per
// request. Gin's Keys are request-scoped, so the snapshot and the submit
// consume log of one async task submit share the same lookup and the same Warn.
// A rejected decision is cached as a typed nil pointer: c.Get's ok flag, not
// the value, is what says the decision was already made.
const wischoicerAttributionContextKey = "wischoicer_attribution_resolved"

// ResolveWischoicerAttribution 返回本次请求允许落库的业务归因；不是归因请求、或归因被
// 拒绝时返回 nil。它是请求归因的唯一入口，落库前不要直接使用 common.ParseWischoicerAttribution。
//
// 企业头 X-Wischoicer-Account-Id 非空时直接采用：企业 ID 以企业头为准，app_user_id 保留为
// 操作者，不访问数据库。
//
// 企业头缺失时，app_user_id 可能是成员的登录 ID，不能直接当作企业 ID。只有同时满足以下
// 条件才把企业 ID 回退为 app_user_id：
//   - 上下文里取得到付费 Key 的属主（TokenAuth 写入的 id）；
//   - 属主有托管身份映射，且未撤销，映射的 cloud_id 非空；
//   - 归一后的 app_user_id 非空，且等于映射的 cloud_id
//     （common.NormalizeWischoicerAppUserID，忽略大小写）。
//
// 其余情况（成员用主账号的 Key 付费、非托管 Key、取不到属主、属主查询出错、映射已撤销或
// 脏数据）一律拒绝归因并记一条 Warn。拒绝只影响归因：消费日志、计费与任务提交照常进行。
//
// 结果按请求缓存（包括被拒的 nil）：一次请求最多一次点查、一条 Warn。这样 submit 阶段的
// 冻结快照与消费日志不会因首次查库瞬时失败而用上不同的判定。异步 settle / refund 使用
// 提交时冻结的快照，不经过这里，也不重复校验。
func ResolveWischoicerAttribution(c *gin.Context) *common.WischoicerAttribution {
	if c == nil {
		return nil
	}
	if cached, ok := c.Get(wischoicerAttributionContextKey); ok {
		attr, _ := cached.(*common.WischoicerAttribution)
		return attr
	}
	attr := resolveWischoicerAttribution(c)
	c.Set(wischoicerAttributionContextKey, attr)
	return attr
}

func resolveWischoicerAttribution(c *gin.Context) *common.WischoicerAttribution {
	if c.Request == nil {
		return nil
	}
	attr := common.ParseWischoicerAttribution(c.Request.Header)
	if attr == nil || attr.AccountID != "" {
		return attr
	}
	keyOwnerID := c.GetInt("id")
	normalizedAppUserID := common.NormalizeWischoicerAppUserID(attr.AppUserID)
	var owner WischoicerIdentity
	reason := ""
	if keyOwnerID <= 0 {
		reason = "token_owner_missing"
	} else if err := DB.Where("user_id = ?", keyOwnerID).First(&owner).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		reason = "managed_identity_missing"
	} else if err != nil {
		reason = "managed_identity_lookup_error"
	} else if owner.RevokedAt != 0 {
		reason = "managed_identity_revoked"
	} else if owner.CloudID == "" || normalizedAppUserID == "" ||
		!strings.EqualFold(owner.CloudID, normalizedAppUserID) {
		reason = "owner_cloud_id_mismatch"
	}
	if reason != "" {
		logger.LogWarn(c, common.LogText("wischoicer attribution rejected: reason=%s token_id=%d user_id=%d request_id=%s",
			reason, c.GetInt("token_id"), keyOwnerID, c.GetString(common.RequestIdKey)))
		return nil
	}
	// 写映射登记的 cloud_id 而不是请求原值：两者只差大小写时，同一企业不裂成两个聚合键。
	confirmed := *attr
	confirmed.AccountID = owner.CloudID
	return &confirmed
}
