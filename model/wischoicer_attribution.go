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

// wischoicerWorkspaceProductCode 统一账号产品复合键第二段中唯一开放消费归因的产品
// 短码：个人工作台。其他产品短码、u:/e: 键型一律不开放（WIS-1080）。
const wischoicerWorkspaceProductCode = "ws"

// ResolveWischoicerAttribution 返回本次请求允许落库的业务归因；不是归因请求、或归因被
// 拒绝时返回 nil。它是请求归因的唯一入口，落库前不要直接使用 common.ParseWischoicerAttribution。
//
// 企业头 X-Wischoicer-Account-Id 非空时直接采用：企业 ID 以企业头为准，app_user_id 保留为
// 操作者，product_code 为空，不访问数据库。
//
// 企业头缺失时，app_user_id 可能是成员的登录 ID，不能直接当作企业 ID。按付费 Key 属主的
// 托管映射确认身份（confirmWischoicerFallbackOwner）：
//   - 旧裸 16hex cloud_id：确认属主是托管主账号后回退为 app_user_id，product_code 为空；
//   - 产品复合键 p:ws:<id>：确认属主、托管令牌与操作人三方一致后，account_id 落登记的
//     个人自然人 16hex，product_code 落服务端从映射派生的短码。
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
	var accountID, productCode string
	if keyOwnerID <= 0 {
		reason = "token_owner_missing"
	} else if err := DB.Where("user_id = ?", keyOwnerID).First(&owner).Error; errors.Is(err, gorm.ErrRecordNotFound) {
		reason = "managed_identity_missing"
	} else if err != nil {
		reason = "managed_identity_lookup_error"
	} else if owner.RevokedAt != 0 {
		reason = "managed_identity_revoked"
	} else if confirmedAccountID, confirmedProductCode, ok := confirmWischoicerFallbackOwner(&owner, normalizedAppUserID, c.GetInt("token_id")); ok {
		accountID, productCode = confirmedAccountID, confirmedProductCode
	} else {
		reason = "owner_cloud_id_mismatch"
	}
	if reason != "" {
		logger.LogWarn(c, common.LogText("wischoicer attribution rejected: reason=%s token_id=%d user_id=%d request_id=%s",
			reason, c.GetInt("token_id"), keyOwnerID, c.GetString(common.RequestIdKey)))
		return nil
	}
	// 写映射登记的确认值而不是请求原值：裸键只差大小写时，同一主体不裂成两个聚合键；
	// ws 复合键时 account_id 是登记的个人自然人 16hex，product_code 只由服务端派生。
	confirmed := *attr
	confirmed.AccountID = accountID
	confirmed.ProductCode = productCode
	return &confirmed
}

// confirmWischoicerFallbackOwner 在企业头缺失时确认付费 Key 属主的归因身份（WIS-1080）。
// 返回落库用的 account_id 与服务端派生的 product_code；未确认返回 ok=false，由调用方
// 拒绝归因（只拒归因不拒消费，也不重试扣费）。
//
//   - 旧裸 16 位十六进制 cloud_id（历史登记恒为小写，这里放宽到忽略大小写以兼容脏行）：
//     保留既有本人匹配——归一后的操作人忽略大小写等于 cloud_id 即确认，落库写登记值，
//     product_code 为空。不改既有企业语义。
//   - 产品复合键 p:<code>:<id>：仅开放 ws。先校验产品短码，再确认鉴权令牌正是托管该
//     映射的令牌（tokenID > 0 且等于映射 token_id，同属主的其他普通 Key 不因此获得
//     归因资格），最后要求归一后的操作人与登记的个人 16hex 完全相等。确认后 account_id
//     是登记的个人自然人 16hex，product_code 是登记的产品短码。
//   - 其余形态（u:、e:、其他产品、畸形键、空键）一律不确认，也不退回整串比较。
func confirmWischoicerFallbackOwner(owner *WischoicerIdentity, normalizedAppUserID string, tokenID int) (accountID, productCode string, ok bool) {
	if owner == nil || normalizedAppUserID == "" {
		return "", "", false
	}
	switch {
	case legacyCloudIDPattern.MatchString(strings.ToLower(owner.CloudID)):
		// 旧裸 16 位十六进制（含历史大写脏行）：保留既有本人匹配，写登记值，不标产品。
		if strings.EqualFold(owner.CloudID, normalizedAppUserID) {
			return owner.CloudID, "", true
		}
	case compositeCloudIDPattern.MatchString(owner.CloudID):
		// 统一账号复合键（WIS-1080）：u:/e: 与畸形键不开放，也不退回整串比较。
		rest, isProductKey := strings.CutPrefix(owner.CloudID, "p:")
		code, personID, _ := strings.Cut(rest, ":")
		if !isProductKey || code != wischoicerWorkspaceProductCode {
			break
		}
		// 先确认鉴权令牌正是托管该映射的令牌，再比对操作人。
		if tokenID <= 0 || tokenID != owner.TokenID {
			break
		}
		if personID == normalizedAppUserID {
			return personID, code, true
		}
	}
	return "", "", false
}
