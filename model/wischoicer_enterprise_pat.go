package model

import (
	"errors"
	"slices"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 企业专用 Scoped PAT：受信内部接口为一个已绑定的托管身份签发的固定属性令牌。
// 何时签发、加密托管、「主动撤销后不恢复」都在调用方（wischoicer-user）；
// 这里只提供无状态原语。

const (
	// EnterprisePATPurposeAdmin 是目前唯一支持的管理用途。
	EnterprisePATPurposeAdmin = "enterprise_admin"
	// enterprisePATName 是固定名称，只用于控制台展示；标记是 UserAccessToken.Purpose。
	enterprisePATName = "知言云策企业专用令牌"
)

// enterpriseAdminPATScopes 是 enterprise_admin 用途的固定 grant，顺序即存储与响应顺序。
var enterpriseAdminPATScopes = []string{"api_key:read", "api_key:write", "api_key:reveal"}

var (
	ErrEnterprisePATPurpose   = errors.New("unsupported enterprise access token purpose")
	ErrEnterprisePATDuplicate = errors.New("more than one dedicated enterprise access token")
)

// EnterprisePATGrant 返回用途对应的固定名称与 grant；不支持的用途返回 false。
func EnterprisePATGrant(purpose string) (name string, scopes []string, ok bool) {
	if purpose != EnterprisePATPurposeAdmin {
		return "", nil, false
	}
	return enterprisePATName, slices.Clone(enterpriseAdminPATScopes), true
}

type enterprisePATOp int

const (
	enterprisePATEnsure enterprisePATOp = iota
	enterprisePATRotate
	enterprisePATRevoke
)

// EnterprisePATResult 是一次 ensure 或 rotate 的结果。
type EnterprisePATResult struct {
	// Token 是本次新建或现存的那把专用 PAT。
	Token *UserAccessToken
	// Plaintext 只在 Created 为 true 时有值，调用方只能在创建那次响应里返回它。
	Plaintext string
	Created   bool
	// Revoked 是 rotate 撤销掉的旧令牌，供审计使用。
	Revoked []UserAccessToken
}

// EnsureEnterprisePAT 保证该 (user_id, purpose) 有一把专用 PAT：已有则原样返回
// 且不带明文，没有则新建。三元组必须解析到一个未撤销、账号可用的托管身份。
func EnsureEnterprisePAT(identity WischoicerIdentity, purpose string) (*EnterprisePATResult, error) {
	return enterprisePAT(identity, purpose, enterprisePATEnsure)
}

// RotateEnterprisePAT 撤销该 (user_id, purpose) 现有的全部专用 PAT，再新建一把。
// 不幂等：并发轮换时只有最后提交的那把有效。
func RotateEnterprisePAT(identity WischoicerIdentity, purpose string) (*EnterprisePATResult, error) {
	return enterprisePAT(identity, purpose, enterprisePATRotate)
}

// RevokeEnterprisePAT 撤销该 (user_id, purpose) 现有的全部专用 PAT，返回被撤销的
// 令牌。没有可撤销的也成功，返回空。
func RevokeEnterprisePAT(identity WischoicerIdentity, purpose string) ([]UserAccessToken, error) {
	result, err := enterprisePAT(identity, purpose, enterprisePATRevoke)
	if err != nil {
		return nil, err
	}
	return result.Revoked, nil
}

// enterprisePAT 在一个事务里核验托管身份并维护专用 PAT。
//
// 锁顺序固定为「身份行 → 用户行 → 系统令牌行 → 专用 PAT 行」：
//   - 身份行必须最先锁。UpdateCredentials(revoke=true) 先锁身份行、再删该用户全部
//     PAT、最后才写用户行；只锁用户行的话，撤销删完 PAT 之后本事务仍能插入一把，
//     给已撤销身份留下新令牌。
//   - 用户行先于 PAT 行，与 CreateUserAccessToken 和 checkAccessTokenIdentity 一致。
//
// SQLite 没有行锁，靠生产 DSN 的 BEGIN IMMEDIATE 在事务开始处串行化写事务；
// 插入后回读、提交前计数断言是不管有没有锁都成立的兜底（裁决 A）。
func enterprisePAT(identity WischoicerIdentity, purpose string, op enterprisePATOp) (*EnterprisePATResult, error) {
	name, scopes, ok := EnterprisePATGrant(purpose)
	if !ok {
		return nil, ErrEnterprisePATPurpose
	}
	var result *EnterprisePATResult
	err := runWischoicerTx(func(tx *gorm.DB) error {
		// SQLite 上 BUSY 会重跑整个事务，结果不能跨尝试残留。
		result = &EnterprisePATResult{}
		if err := resolveManagedIdentityForUpdate(tx, identity); err != nil {
			return err
		}
		// 专用 PAT 行也要上锁：控制台 DeleteUserAccessToken 只锁 user_access_tokens
		// 的行，不加锁的话 revoke/rotate 会读到正被删的行，返回偏高的 revoked_count
		// 并多写撤销审计，ensure 还会返回已不存在的 access_token_id。
		var existing []UserAccessToken
		if err := lockForUpdate(tx).Where("user_id = ? AND purpose = ?", identity.UserID, purpose).Order("id").Find(&existing).Error; err != nil {
			return err
		}
		if op == enterprisePATEnsure && len(existing) > 0 {
			result.Token = &existing[0]
			return nil
		}
		if len(existing) > 0 {
			if err := tx.Where("user_id = ? AND purpose = ?", identity.UserID, purpose).Delete(&UserAccessToken{}).Error; err != nil {
				return err
			}
			result.Revoked = existing
		}
		if op == enterprisePATRevoke {
			return nil
		}
		suffix, err := common.GenerateRandomCharsKey(43)
		if err != nil {
			return err
		}
		raw := AccessTokenPrefix + suffix
		token := &UserAccessToken{
			UserId:    identity.UserID,
			Name:      name,
			TokenHash: AccessTokenFingerprint(raw),
			TokenHint: AccessTokenHint(raw),
			CreatedAt: common.GetTimestamp(),
			Purpose:   &purpose,
		}
		if err := token.SetScopes(scopes); err != nil {
			return err
		}
		// 不依赖各驱动对冲突插入的受影响行数与自增 ID 语义：插入后一律回读，
		// 以库里存的指纹判断本次生成的那把是否真的生效。
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(token).Error; err != nil {
			return err
		}
		var stored UserAccessToken
		err = tx.Where("user_id = ? AND purpose = ?", identity.UserID, purpose).Order("id").First(&stored).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errors.New("enterprise access token missing after insert")
		}
		if err != nil {
			return err
		}
		// 提交前的兜底：在现有锁顺序下不可能出现两把，但将来有人改坏锁顺序或
		// 新增创建路径时，这道事务内断言会回滚而不是悄悄留下两把有效 PAT。
		var count int64
		if err := tx.Model(&UserAccessToken{}).Where("user_id = ? AND purpose = ?", identity.UserID, purpose).Count(&count).Error; err != nil {
			return err
		}
		if count > 1 {
			return ErrEnterprisePATDuplicate
		}
		if stored.TokenHash == token.TokenHash {
			result.Token, result.Plaintext, result.Created = &stored, raw, true
			return nil
		}
		// 另一个创建者先提交：它的令牌生效，本次生成的明文从未入库，直接丢弃。
		result.Token = &stored
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// resolveManagedIdentityForUpdate 按「身份行 → 用户行 → 系统令牌行」的顺序给三行
// 上 FOR UPDATE，再用 Resolve 的规则判定身份是否可用。
//
// 不能把 lockForUpdate(tx) 直接交给 Resolve：带子句的实例 clone 为 0，Resolve 里
// 连续三次链式查询会共用同一个 Statement，前一次的 Where 条件被带进后一次
// （实测查用户时多出 cloud_id = 1）。所以每一步都从干净的 tx 起一条新链，
// 三行锁住后，无锁的 Resolve 看到的一定是同一份状态。
func resolveManagedIdentityForUpdate(tx *gorm.DB, identity WischoicerIdentity) error {
	if !cloudIDPattern.MatchString(identity.CloudID) || identity.UserID <= 0 || identity.TokenID <= 0 {
		return ErrInvalidIdentity
	}
	var owner WischoicerIdentity
	if err := lockForUpdate(tx).Where("cloud_id = ? AND user_id = ? AND token_id = ?",
		identity.CloudID, identity.UserID, identity.TokenID).First(&owner).Error; err != nil {
		return err
	}
	if err := lockForUpdate(tx).Select("id").First(&User{}, identity.UserID).Error; err != nil {
		return err
	}
	if err := lockForUpdate(tx).Select("id").Where("id = ? AND user_id = ?", identity.TokenID, identity.UserID).
		First(&Token{}).Error; err != nil {
		return err
	}
	_, _, err := identity.Resolve(tx)
	return err
}
