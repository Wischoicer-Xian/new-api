package model

import (
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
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
	QuotaWriteMode string `json:"-" gorm:"type:varchar(12);not null;default:inherit"`
	CloudID        string `json:"cloud_id" gorm:"type:varchar(64);primaryKey"`
	UserID         int    `json:"user_id" gorm:"not null;uniqueIndex"`
	TokenID        int    `json:"token_id" gorm:"not null;uniqueIndex"`
	UserGroup      string `json:"user_group" gorm:"type:varchar(64)"`
	CreatedAt      int64  `json:"-"`
	RevokedAt      int64  `json:"-" gorm:"not null;default:0"`
}

func (WischoicerIdentity) TableName() string { return "wischoicer_identities" }

// ValidCloudID 接受旧 16 位键与统一账号复合格式（#106）。
func ValidCloudID(cloudID string) bool {
	return legacyCloudIDPattern.MatchString(cloudID) || compositeCloudIDPattern.MatchString(cloudID)
}

// ErrWischoicerNaturalPersonMapping 表示本地用户没有可解析的统一账号自然人映射：
// 无 wischoicer_identities 绑定、绑定已撤销、或 cloud_id 不是自然人形态（如企业
// e:<org_id>、产品复合 p:<product>:<user_id>）。对客映射为 fail-closed 的
// WALLET_MAPPING_NOT_FOUND——绝不回退成 new-api 本地钱包 ID（#123 复审 B2：
// owner.id 与 billing→user 映射查询必须同处统一账号自然人 ID 域）。
var ErrWischoicerNaturalPersonMapping = errors.New("wischoicer natural person mapping unavailable")

// WischoicerNaturalPersonIDFromCloudID 从 wischoicer_identities.cloud_id 解析
// 统一账号自然人 ID（16 位十六进制）：
//   - 统一账号复合外部键 u:<16hex> → 剥 "u:" 前缀；
//   - 旧托管 16 位纯 hex cloud_id → 原样兼容（同形同域）；
//   - 其余（企业 e:...、产品 p:...、非法形态）不是个人自然人 ID → ok=false。
func WischoicerNaturalPersonIDFromCloudID(cloudID string) (string, bool) {
	if legacyCloudIDPattern.MatchString(cloudID) {
		return cloudID, true
	}
	if rest, ok := strings.CutPrefix(cloudID, "u:"); ok && legacyCloudIDPattern.MatchString(rest) {
		return rest, true
	}
	return "", false
}

// ResolveWischoicerNaturalPersonID 把 UserAuth 的本地 user_id 解析为统一账号
// 自然人 ID（契约 §3 owner_id / operator_user_id：自然人 ID，16 位十六进制）。
// 无绑定、已撤销或非自然人形态一律 fail-closed 返回 ErrWischoicerNaturalPersonMapping；
// 数据库错误原样返回由调用方按内部错误处理。
func ResolveWischoicerNaturalPersonID(userID int) (string, error) {
	if userID <= 0 {
		return "", ErrWischoicerNaturalPersonMapping
	}
	var identity WischoicerIdentity
	err := DB.Where("user_id = ?", userID).First(&identity).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", ErrWischoicerNaturalPersonMapping
	}
	if err != nil {
		return "", err
	}
	if identity.RevokedAt != 0 {
		return "", ErrWischoicerNaturalPersonMapping
	}
	id, ok := WischoicerNaturalPersonIDFromCloudID(identity.CloudID)
	if !ok {
		return "", ErrWischoicerNaturalPersonMapping
	}
	return id, nil
}

func ValidSignup(username, password string) bool {
	return validSignupUsername(username) && validFrontendPassword(password)
}

func validSignupUsername(username string) bool {
	n := utf8.RuneCountInString(username)
	return utf8.ValidString(username) && n >= 2 && n <= 20 && username == strings.TrimSpace(username)
}

// validFrontendPassword 执行前台注册/改密的明文口令策略。刻意不拒绝 BCrypt
// 形态字符串：那是一条合法的明文口令，必须走正常哈希，不能被内部预哈希入口误收。
func validFrontendPassword(password string) bool {
	return strings.TrimSpace(password) != "" && common.ValidateNewAccountPassword(password) == nil &&
		len(password) <= 72 && utf8.RuneCountInString(password) <= 64
}

// validUserGroup 约束开户请求传入的期望分组；auto 是虚拟分组，不能落库。
func validUserGroup(group string) bool {
	return group != "" && group != "auto" && utf8.ValidString(group) &&
		len(group) <= wischoicerCloudIDLength && group == strings.TrimSpace(group)
}

// expectedGroup 是该映射期望的托管分组；旧行在回填前或异常为空时退回历史
// 托管分组，保证已上线托管账户行为不变。
// ExpectedGroup is the effective managed group of the mapping; legacy rows
// before backfill fall back to the historical managed group.
func (id *WischoicerIdentity) ExpectedGroup() string {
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
	if owner.RevokedAt != 0 || user.Status != common.UserStatusEnabled || user.Role != common.RoleCommonUser || user.Group != owner.ExpectedGroup() {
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

// resolveInternalCredential 按调用方显式声明的 password_prehashed 处理内部凭据：
// 预哈希必须完整且 cost 在 [MinPreHashedBcryptCost, MaxPreHashedBcryptCost]；
// 明文走前台口令策略（不凭内容猜测，完整 BCrypt 形态的明文仍按明文哈希）。
func resolveInternalCredential(password string, prehashed bool) error {
	if !prehashed {
		// 明文走前台口令策略；BCrypt 形态的明文按原样哈希，不借此猜测凭据类型。
		if !validFrontendPassword(password) {
			return ErrInvalidIdentity
		}
		return nil
	}
	if !common.IsPreHashedBcryptCredential(password) ||
		common.PreHashedBcryptCost(password) < common.MinPreHashedBcryptCost ||
		common.PreHashedBcryptCost(password) > common.MaxPreHashedBcryptCost {
		return ErrInvalidIdentity
	}
	return nil
}

// credentialsMatch 幂等重试比对：预哈希比哈希本身，明文走常时哈希校验。
func credentialsMatch(credential string, preHashed bool, stored string) bool {
	if preHashed {
		return credential == stored
	}
	return common.ValidatePasswordAndHash(credential, stored)
}

// ProvisionWischoicer 的 passwordPrehashed 仅对已通过 WischoicerIdentityAuth
// 的内部入口生效，由请求体 password_prehashed 显式声明（#106 R1 I3a）。
func ProvisionWischoicer(cloudID, username, password, userGroup string, passwordPrehashed bool) (*Token, error) {
	if !ValidCloudID(cloudID) || !validSignupUsername(username) {
		return nil, ErrInvalidIdentity
	}
	if userGroup == "" {
		userGroup = ManagedGroup
	}
	if !validUserGroup(userGroup) {
		return nil, ErrInvalidIdentity
	}
	if err := resolveInternalCredential(password, passwordPrehashed); err != nil {
		return nil, err
	}
	mode, err := newQuotaWriteMode(cloudID)
	if err != nil {
		return nil, err
	}
	var result *Token
	var missingMapping = errors.New("managed account mapping not found")
	// 并发开户失败后的回查与顺序重试走相同的归属、分组及凭据校验。
	resolve := func(tx *gorm.DB) error {
		var existing WischoicerIdentity
		err := tx.Where("cloud_id = ?", cloudID).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return missingMapping
		}
		if err == nil {
			if existing.QuotaWriteMode != mode {
				return ErrIdentityConflict
			}
			user, token, err := existing.Resolve(tx)
			if err != nil {
				return err
			}
			// 同一 cloud_id 的期望分组不一致是冲突，不能静默沿用旧分组（R1 I1）。
			if user.Username != username || existing.ExpectedGroup() != userGroup || !credentialsMatch(password, passwordPrehashed, user.Password) {
				return ErrIdentityConflict
			}
			result = token
			return nil
		}
		return err
	}
	creating := false
	err = DB.Transaction(func(tx *gorm.DB) error {
		err := resolve(tx)
		if err == nil {
			return nil
		}
		if !errors.Is(err, missingMapping) {
			return err
		}
		creating = true
		var count int64
		if err = tx.Unscoped().Model(&User{}).Where("LOWER(username) = LOWER(?) OR LOWER(email) = LOWER(?)", username, username).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return ErrIdentityConflict
		}
		user := User{Username: username, DisplayName: username, Group: userGroup, Role: common.RoleCommonUser, Status: common.UserStatusEnabled}
		if passwordPrehashed {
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
		if err = tx.Create(&WischoicerIdentity{QuotaWriteMode: mode, CloudID: cloudID, UserID: user.Id, TokenID: result.Id, UserGroup: userGroup}).Error; err != nil {
			return err
		}
		// 标记只随即时新户写入。映射丢失时，即便还没有首笔原单也要阻止回退到批量计费。
		if mode == QuotaWriteDirect {
			write := tx.Create(&DirectQuotaAccount{UserID: user.Id})
			if write.Error != nil {
				return write.Error
			}
			if write.RowsAffected != 1 {
				return errQuotaWriteMode
			}
		}
		return nil
	})
	// 只在本次新户竞争时查一遍胜方。不得重放写入，也不按用户名认领令牌。
	if err != nil && creating && mode == QuotaWriteDirect && (errors.Is(err, ErrIdentityConflict) || isWischoicerDuplicateKeyErr(err) || isWischoicerDeadlockErr(err)) {
		if readErr := DB.Transaction(resolve); !errors.Is(readErr, missingMapping) {
			err = readErr
		}
	}
	if err != nil {
		return nil, err
	}
	invalidateManagedGroupsCache()
	return result, nil
}

// UpdateCredentials 的 passwordPrehashed 仅对已通过 WischoicerIdentityAuth
// 的内部入口生效，由请求体 password_prehashed 显式声明。
func (id *WischoicerIdentity) UpdateCredentials(password string, revoke, passwordPrehashed bool) error {
	if !revoke {
		if err := resolveInternalCredential(password, passwordPrehashed); err != nil {
			return err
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
			if credentialsMatch(password, passwordPrehashed, user.Password) {
				return nil
			}
			if passwordPrehashed {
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
const managedGroupsCacheTTL = 30 * time.Second

var (
	managedGroupsMu    sync.RWMutex
	managedGroupsCache map[string]struct{}
	managedGroupsAt    time.Time
)

// ManagedGroups 返回身份映射中出现过的托管分组集合，恒含 ManagedGroup。
// relay 鉴权是热路径，只读成功结果缓存；读库失败绝不缓存，下一次调用立即重试，
// 避免失败结果把托管分组短暂暴露给普通用户（R1 B2）。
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
		if err := DB.Model(&WischoicerIdentity{}).Where("user_group <> '' AND user_group <> ?", ManagedGroup).Distinct().Pluck("user_group", &groups).Error; err != nil {
			common.SysError(common.LogText("failed to load managed groups: %s", err.Error()))
			return loaded
		}
		for _, group := range groups {
			loaded[group] = struct{}{}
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

// IsManagedUserGroup 按「用户是否有身份映射」判定分组是否属于托管身份，
// 不依赖组名（R1 B1）。映射里的分组一律托管专用，含与公开配置同名的分组；
// 唯一的 default 例外见 service/group.go 对自然人个人号的处理。
// 表尚不存在时按普通用户处理，避免未迁移的旧库把所有用户判成托管；
// 表存在后的查询出错则 fail-closed 按托管身份处理。
func IsManagedUserGroup(userID int) bool {
	if userID <= 0 || DB == nil || !DB.Migrator().HasTable(&WischoicerIdentity{}) {
		return false
	}
	var count int64
	if err := DB.Model(&WischoicerIdentity{}).Where("user_id = ? AND revoked_at = 0", userID).Count(&count).Error; err != nil {
		// fail-closed：无法判定身份时按托管身份处理，避免托管用户越权看到公开分组。
		common.SysError(common.LogText("failed to check managed identity: %s", err.Error()))
		return true
	}
	return count > 0
}
