package model

import (
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"gorm.io/gorm"
)

const ManagedGroup = "知言云策"

// wischoicerCloudIDLength 与 WischoicerIdentity.CloudID 的 gorm tag 保持一致；
// 显式迁移按它判断是否需要扩长（见 wischoicer_identity_migration.go）。
const wischoicerCloudIDLength = 64

var (
	ErrIdentityConflict = errors.New("identity conflict")
	ErrInvalidIdentity  = errors.New("invalid identity")
	// 旧托管账户的 16 位十六进制 cloud_id，存量数据与行为保持不变。
	legacyCloudIDPattern = regexp.MustCompile("^[0-9a-f]{16}$")
	// 统一账号复合外部键：自然人 u:<user_id>、企业 e:<org_id>、产品
	// p:<product_id>:<user_id>。wischoicer-user 的 user_id / org_id 与旧
	// cloud_id 同形（16 位十六进制，CW ShortUserID 同源），product_id 是
	// 登记的小写字母数字短码（≤6 字符）。全小写可避免 MySQL 大小写不敏感
	// 排序规则把两个 Go 侧不同的键折叠成一行。
	compositeCloudIDPattern = regexp.MustCompile("^(?:[ue]:[0-9a-f]{16}|p:[a-z0-9]{1,6}:[0-9a-f]{16})$")
)

type WischoicerIdentity struct {
	CloudID   string `json:"cloud_id" gorm:"type:varchar(64);primaryKey"`
	UserID    int    `json:"user_id" gorm:"not null;uniqueIndex"`
	TokenID   int    `json:"token_id" gorm:"not null;uniqueIndex"`
	UserGroup string `json:"user_group" gorm:"type:varchar(64)"`
	CreatedAt int64  `json:"-"`
	RevokedAt int64  `json:"-" gorm:"not null;default:0"`
}

func (WischoicerIdentity) TableName() string { return "wischoicer_identities" }

// ValidCloudID 接受旧 16 位键与统一账号复合格式（#106）。
func ValidCloudID(cloudID string) bool {
	return legacyCloudIDPattern.MatchString(cloudID) || compositeCloudIDPattern.MatchString(cloudID)
}

func ValidSignup(username, password string) bool {
	return validSignupUsername(username) && validSignupPassword(password)
}

func validSignupUsername(username string) bool {
	n := utf8.RuneCountInString(username)
	return utf8.ValidString(username) && n >= 2 && n <= 20 && username == strings.TrimSpace(username)
}

func validSignupPassword(password string) bool {
	return strings.TrimSpace(password) != "" && common.ValidateNewAccountPassword(password) == nil &&
		utf8.RuneCountInString(password) <= 64 && len(password) <= 72
}

// validUserGroup 约束开户请求传入的期望分组；auto 是虚拟分组，不能落库。
func validUserGroup(group string) bool {
	return group != "" && group != "auto" && utf8.ValidString(group) &&
		len(group) <= wischoicerCloudIDLength && group == strings.TrimSpace(group)
}

// expectedGroup 是该映射期望的托管分组；旧行在回填前或异常为空时退回历史
// 托管分组，保证已上线托管账户行为不变。
func (id *WischoicerIdentity) expectedGroup() string {
	if id.UserGroup != "" {
		return id.UserGroup
	}
	return ManagedGroup
}

func (id *WischoicerIdentity) Resolve(tx *gorm.DB) (*User, *Token, error) {
	if !ValidCloudID(id.CloudID) || id.UserID <= 0 || id.TokenID <= 0 {
		return nil, nil, ErrInvalidIdentity
	}
	var owner WischoicerIdentity
	if err := tx.Where("cloud_id = ? AND user_id = ? AND token_id = ?", id.CloudID, id.UserID, id.TokenID).First(&owner).Error; err != nil {
		return nil, nil, err
	}
	var user User
	if err := tx.First(&user, id.UserID).Error; err != nil {
		return nil, nil, err
	}
	if owner.RevokedAt != 0 || user.Status != common.UserStatusEnabled || user.Role != common.RoleCommonUser || user.Group != owner.expectedGroup() {
		return nil, nil, ErrIdentityConflict
	}
	var token Token
	if err := tx.Where("id = ? AND user_id = ?", id.TokenID, id.UserID).First(&token).Error; err != nil {
		return nil, nil, err
	}
	if !token.Hidden || token.Status != common.TokenStatusEnabled || token.Group != "" || token.ExpiredTime != -1 || token.Key == "" {
		return nil, nil, ErrIdentityConflict
	}
	return &user, &token, nil
}

// credentialsMatch 幂等重试比对：预哈希比哈希本身，明文走常时哈希校验。
func credentialsMatch(credential string, preHashed bool, stored string) bool {
	if preHashed {
		return credential == stored
	}
	return common.ValidatePasswordAndHash(credential, stored)
}

// resolveCredential 判定受信内部调用提交的凭据：完整 BCrypt 形态按预哈希直接
// 落库；带 BCrypt 前缀但形态不完整的值是调用方错误，拒绝而不是落成明文口令；
// 其余按明文口令策略校验。
func resolveCredential(credential string) (preHashed bool, ok bool) {
	if common.IsPreHashedBcryptCredential(credential) {
		return true, true
	}
	if strings.HasPrefix(credential, "$2a$") || strings.HasPrefix(credential, "$2b$") || strings.HasPrefix(credential, "$2y$") {
		return false, false
	}
	return false, validSignupPassword(credential)
}

func ProvisionWischoicer(cloudID, username, password, userGroup string) (*Token, error) {
	if !ValidCloudID(cloudID) || !validSignupUsername(username) {
		return nil, ErrInvalidIdentity
	}
	if userGroup == "" {
		userGroup = ManagedGroup
	}
	if !validUserGroup(userGroup) {
		return nil, ErrInvalidIdentity
	}
	// 预哈希凭据只认完整 BCrypt 形态并按原样落库（方案 §5.5），跳过明文口令策略。
	preHashed, ok := resolveCredential(password)
	if !ok {
		return nil, ErrInvalidIdentity
	}
	var result *Token
	err := DB.Transaction(func(tx *gorm.DB) error {
		var existing WischoicerIdentity
		err := tx.Where("cloud_id = ?", cloudID).First(&existing).Error
		if err == nil {
			user, token, err := existing.Resolve(tx)
			if err != nil {
				return err
			}
			if user.Username != username || !credentialsMatch(password, preHashed, user.Password) {
				return ErrIdentityConflict
			}
			result = token
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var count int64
		if err = tx.Unscoped().Model(&User{}).Where("LOWER(username) = LOWER(?) OR LOWER(email) = LOWER(?)", username, username).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return ErrIdentityConflict
		}
		user := User{Username: username, DisplayName: username, Group: userGroup, Role: common.RoleCommonUser, Status: common.UserStatusEnabled}
		if preHashed {
			// 空口令建户可跳过 prepareForInsert 的二次哈希，哈希在同一事务内落库。
			if err = user.InsertWithTx(tx, 0); err != nil {
				return err
			}
			if err = tx.Model(&User{}).Where("id = ?", user.Id).Update("password", password).Error; err != nil {
				return err
			}
		} else {
			user.Password = password
			if err = user.InsertWithTx(tx, 0); err != nil {
				return err
			}
		}
		key, err := common.GenerateKey()
		if err != nil {
			return err
		}
		now := common.GetTimestamp()
		result = &Token{UserId: user.Id, Key: key, Status: common.TokenStatusEnabled, Hidden: true, Name: "知言云策系统账号", UnlimitedQuota: true, ExpiredTime: -1, CreatedTime: now, AccessedTime: now}
		if err = tx.Create(result).Error; err != nil {
			return err
		}
		if err = tx.Create(&WischoicerIdentity{CloudID: cloudID, UserID: user.Id, TokenID: result.Id, UserGroup: userGroup}).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	invalidateManagedGroupsCache()
	return result, nil
}

func (id *WischoicerIdentity) UpdateCredentials(password string, revoke bool) error {
	preHashed := false
	if !revoke {
		var ok bool
		preHashed, ok = resolveCredential(password)
		if !ok {
			return ErrInvalidIdentity
		}
	}
	err := DB.Transaction(func(tx *gorm.DB) error {
		var owner WischoicerIdentity
		if err := lockForUpdate(tx).Where("cloud_id=? AND user_id=? AND token_id=?", id.CloudID, id.UserID, id.TokenID).First(&owner).Error; err != nil {
			return err
		}
		if revoke && owner.RevokedAt > 0 {
			return nil
		}
		user, _, err := owner.Resolve(tx)
		if err != nil {
			return err
		}
		changes := map[string]any{}
		if revoke {
			if err := tx.Model(&owner).Update("revoked_at", common.GetTimestamp()).Error; err != nil {
				return err
			}
			if err := tx.Model(&Token{}).Where("user_id = ?", id.UserID).Update("status", common.TokenStatusDisabled).Error; err != nil {
				return err
			}
			if _, err := DeleteUserAccessTokensWithTx(tx, id.UserID); err != nil {
				return err
			}
			changes["status"] = common.UserStatusDisabled
			changes["access_token"] = nil
		} else {
			if credentialsMatch(password, preHashed, user.Password) {
				return nil
			}
			if preHashed {
				changes["password"] = password
			} else {
				hash, err := common.HashAccountPassword(password)
				if err != nil {
					return err
				}
				changes["password"] = hash
			}
		}
		if _, err := IncrementUserAuthVersionWithTx(tx, id.UserID); err != nil {
			return err
		}
		result := tx.Model(&User{}).Where("id=? AND role=? AND status=?", id.UserID, common.RoleCommonUser, common.UserStatusEnabled).Updates(changes)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrIdentityConflict
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := PublishUserAuthCache(id.UserID); err != nil {
		return err
	}
	if revoke {
		return InvalidateUserTokensCache(id.UserID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// 托管分组集合
// ---------------------------------------------------------------------------

// managedGroupsCacheTTL 限制多节点部署下新托管分组在其他节点上生效的延迟。
// 单节点由本进程开户后的失效调用即时生效。
const managedGroupsCacheTTL = time.Minute

var (
	managedGroupsMu    sync.RWMutex
	managedGroupsCache map[string]struct{}
	managedGroupsAt    time.Time
)

// ManagedGroups 返回身份映射中出现过的托管分组集合，恒含 ManagedGroup。
// relay 鉴权是热路径，只读缓存；未命中或过期时从库加载一次。
func ManagedGroups() map[string]struct{} {
	managedGroupsMu.RLock()
	cache, at := managedGroupsCache, managedGroupsAt
	managedGroupsMu.RUnlock()
	if cache != nil && time.Since(at) < managedGroupsCacheTTL {
		return cache
	}
	loaded := map[string]struct{}{ManagedGroup: {}}
	if DB != nil {
		var groups []string
		if err := DB.Model(&WischoicerIdentity{}).Where("user_group <> ''").Distinct().Pluck("user_group", &groups).Error; err != nil {
			common.SysError(common.LogText("failed to load managed groups: %s", err.Error()))
		} else {
			for _, group := range groups {
				loaded[group] = struct{}{}
			}
		}
	}
	managedGroupsMu.Lock()
	managedGroupsCache = loaded
	managedGroupsAt = time.Now()
	managedGroupsMu.Unlock()
	return loaded
}

// invalidateManagedGroupsCache 让下一次 ManagedGroups 重新读库；本进程新开户后调用。
func invalidateManagedGroupsCache() {
	managedGroupsMu.Lock()
	managedGroupsCache = nil
	managedGroupsMu.Unlock()
}

// IsManagedOnlyGroup 报告该分组是否为托管专用分组：出现在身份映射中，且
// 不属于公开可用分组配置。ManagedGroup 常量恒为托管专用。公开配置里的同名
// 分组（如自然人个人号的 default）保持普通语义，避免隔离所有普通用户。
func IsManagedOnlyGroup(group string) bool {
	if _, managed := ManagedGroups()[group]; !managed {
		return false
	}
	if group == ManagedGroup {
		return true
	}
	_, public := setting.GetUserUsableGroupsCopy()[group]
	return !public
}
