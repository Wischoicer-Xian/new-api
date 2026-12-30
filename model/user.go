package model

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const UserNameMaxLength = 20

var userSortColumns = map[string]string{
	"id":            "id",
	"username":      "username",
	"quota":         "quota",
	"group":         "group",
	"created_at":    "created_at",
	"last_login_at": "last_login_at",
}

type UserSortOptions struct {
	SortBy    string
	SortOrder string
}

func NewUserSortOptions(sortBy string, sortOrder string) UserSortOptions {
	normalizedSortBy := strings.ToLower(strings.TrimSpace(sortBy))
	normalizedSortOrder := strings.ToLower(strings.TrimSpace(sortOrder))
	if _, ok := userSortColumns[normalizedSortBy]; !ok {
		normalizedSortBy = "id"
		normalizedSortOrder = "desc"
	} else if normalizedSortOrder != "asc" {
		normalizedSortOrder = "desc"
	}

	return UserSortOptions{
		SortBy:    normalizedSortBy,
		SortOrder: normalizedSortOrder,
	}
}

func (options UserSortOptions) Apply(query *gorm.DB) *gorm.DB {
	columnName, ok := userSortColumns[options.SortBy]
	if !ok {
		columnName = "id"
	}
	q := query.Order(clause.OrderByColumn{
		Column: clause.Column{Name: columnName},
		Desc:   options.SortOrder != "asc",
	})
	if columnName != "id" {
		q = q.Order(clause.OrderByColumn{
			Column: clause.Column{Name: "id"},
			Desc:   true,
		})
	}
	return q
}

func resolveUserSortOptions(sortOptions []UserSortOptions) UserSortOptions {
	if len(sortOptions) == 0 {
		return NewUserSortOptions("", "")
	}
	return sortOptions[0]
}

// User if you add sensitive fields, don't forget to clean them in setupLogin function.
// Otherwise, the sensitive information will be saved on local storage in plain text!
type User struct {
	Id                   int                        `json:"id"`
	Username             string                     `json:"username" gorm:"unique;index" validate:"max=20"`
	Password             string                     `json:"password" gorm:"not null;" validate:"min=8,max=128"`
	HasPassword          bool                       `json:"-" gorm:"-:all"`
	OriginalPassword     string                     `json:"original_password" gorm:"-:all"` // this field is only for Password change verification, don't save it to database!
	DisplayName          string                     `json:"display_name" gorm:"index" validate:"max=20"`
	Role                 int                        `json:"role" gorm:"type:int;default:1"`   // admin, common
	Status               int                        `json:"status" gorm:"type:int;default:1"` // enabled, disabled
	Email                string                     `json:"email" gorm:"index" validate:"max=50"`
	GitHubId             string                     `json:"github_id" gorm:"column:github_id;index"`
	DiscordId            string                     `json:"discord_id" gorm:"column:discord_id;index"`
	OidcId               string                     `json:"oidc_id" gorm:"column:oidc_id;index"`
	WeChatId             string                     `json:"wechat_id" gorm:"column:wechat_id;index"`
	TelegramId           string                     `json:"telegram_id" gorm:"column:telegram_id;index"`
	VerificationCode     string                     `json:"verification_code" gorm:"-:all"`                         // this field is only for Email verification, don't save it to database!
	AccessToken          *string                    `json:"-" gorm:"type:char(32);column:access_token;uniqueIndex"` // Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
	AccessTokenCreatedAt *int64                     `json:"-" gorm:"type:bigint;column:access_token_created_at"`    // Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
	Quota                int                        `json:"quota" gorm:"type:bigint;default:0"`
	UsedQuota            int                        `json:"used_quota" gorm:"type:bigint;default:0;column:used_quota"` // used quota
	RequestCount         int                        `json:"request_count" gorm:"type:int;default:0;"`                  // request number
	Group                string                     `json:"group" gorm:"type:varchar(64);default:'default'"`
	AffCode              string                     `json:"aff_code" gorm:"type:varchar(32);column:aff_code;uniqueIndex"`
	AffCount             int                        `json:"aff_count" gorm:"type:int;default:0;column:aff_count"`
	AffQuota             int                        `json:"aff_quota" gorm:"type:bigint;default:0;column:aff_quota"`           // 邀请剩余额度
	AffHistoryQuota      int                        `json:"aff_history_quota" gorm:"type:bigint;default:0;column:aff_history"` // 邀请历史额度
	InviterId            int                        `json:"inviter_id" gorm:"type:int;column:inviter_id;index"`
	DeletedAt            gorm.DeletedAt             `gorm:"index"`
	LinuxDOId            string                     `json:"linux_do_id" gorm:"column:linux_do_id;index"`
	Setting              string                     `json:"setting" gorm:"type:text;column:setting"`
	Remark               string                     `json:"remark,omitempty" gorm:"type:varchar(255)" validate:"max=255"`
	StripeCustomer       string                     `json:"stripe_customer" gorm:"type:varchar(64);column:stripe_customer;index"`
	CreatedAt            int64                      `json:"created_at" gorm:"autoCreateTime;column:created_at"`
	LastLoginAt          int64                      `json:"last_login_at" gorm:"default:0;column:last_login_at"`
	AuthVersion          int64                      `json:"-" gorm:"type:bigint;not null;default:1;column:auth_version"`
	AdminPermissions     map[string]map[string]bool `json:"admin_permissions,omitempty" gorm:"-:all"`
}

func (user *User) ToBaseUser() *UserBase {
	cache := &UserBase{
		Id:          user.Id,
		Group:       user.Group,
		Quota:       user.Quota,
		Status:      user.Status,
		Role:        user.Role,
		Username:    user.Username,
		Setting:     user.Setting,
		Email:       user.Email,
		AuthVersion: user.AuthVersion,
		CacheSchema: userCacheSchemaVersion,
	}
	return cache
}

// Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
func (user *User) GetAccessToken() string {
	if user.AccessToken == nil {
		return ""
	}
	return *user.AccessToken
}

// Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
func (user *User) SetAccessToken(token string) {
	user.AccessToken = &token
}

// UpdateLegacyAccessToken rotates the pre-scoped dashboard token without
// writing a stale user snapshot back over concurrently updated fields.
// Deprecated: 旧版面板访问令牌，仅在过渡期内使用。
func UpdateLegacyAccessToken(id int, token string) error {
	if id == 0 {
		return errors.New("id 为空！")
	}
	result := DB.Model(&User{}).Where("id = ?", id).Updates(map[string]any{
		"access_token":            token,
		"access_token_created_at": common.GetTimestamp(),
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

// RevokeUserAccessToken returns the generation actually revoked under the row lock.
//
// Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
func RevokeUserAccessToken(id int) (string, error) {
	var tokenRef string
	err := DB.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Select("id", "access_token").First(&user, id).Error; err != nil {
			return err
		}
		tokenRef = AccessTokenFingerprint(user.GetAccessToken())
		if tokenRef == "" {
			return nil
		}
		return tx.Model(&User{}).Where("id = ?", id).Updates(map[string]any{"access_token": nil, "access_token_created_at": nil}).Error
	})
	return tokenRef, err
}

func (user *User) GetSetting() dto.UserSetting {
	setting := dto.UserSetting{}
	if user.Setting != "" {
		err := common.Unmarshal([]byte(user.Setting), &setting)
		if err != nil {
			common.SysLog("failed to unmarshal setting: " + err.Error())
		}
	}
	return setting
}

func (user *User) SetSetting(setting dto.UserSetting) {
	settingBytes, err := common.Marshal(setting)
	if err != nil {
		common.SysLog("failed to marshal setting: " + err.Error())
		return
	}
	user.Setting = string(settingBytes)
}

func UpdateUserSetting(userId int, setting dto.UserSetting) error {
	if userId == 0 {
		return errors.New("id 为空！")
	}
	settingBytes, err := common.Marshal(setting)
	if err != nil {
		return err
	}
	settingValue := string(settingBytes)
	if err = DB.Model(&User{}).Where("id = ?", userId).Update("setting", settingValue).Error; err != nil {
		return err
	}
	return PublishUserAuthCache(userId)
}

// userBindColumns 允许通过 UpdateUserBindColumn 更新的第三方账号绑定列白名单。
// 列名只可能来自代码内部的 provider 实现，白名单是防御纵深，不依赖调用方自律。
var userBindColumns = map[string]bool{
	"github_id":   true,
	"discord_id":  true,
	"oidc_id":     true,
	"linux_do_id": true,
	"wechat_id":   true,
}

// UpdateUserBindColumn 第三方账号绑定字段的专用更新。
// 绑定操作必须只写绑定列：若改为“读取完整用户 → 改一个字段 → 整体更新”，
// 读快照期间并发发生的封禁、降权或分组变更会被旧快照覆盖恢复。
// 角色、状态、分组只允许通过各自带锁/CAS 的专用方法修改。
func UpdateUserBindColumn(userId int, column string, value string) error {
	if userId <= 0 {
		return errors.New("id 为空！")
	}
	if !userBindColumns[column] {
		return fmt.Errorf("invalid user bind column: %s", column)
	}
	return DB.Model(&User{}).Where("id = ?", userId).Update(column, value).Error
}

// 根据用户角色生成默认的边栏配置
func generateDefaultSidebarConfigForRole(userRole int) string {
	defaultConfig := map[string]any{}

	// 聊天区域 - 所有用户都可以访问
	defaultConfig["chat"] = map[string]any{
		"enabled":    true,
		"playground": true,
		"chat":       true,
	}

	// 控制台区域 - 所有用户都可以访问
	defaultConfig["console"] = map[string]any{
		"enabled":    true,
		"detail":     true,
		"token":      true,
		"log":        true,
		"midjourney": true,
		"task":       true,
	}

	// 个人中心区域 - 所有用户都可以访问
	defaultConfig["personal"] = map[string]any{
		"enabled":  true,
		"topup":    true,
		"personal": true,
	}

	// 管理员区域 - 根据角色决定
	if userRole == common.RoleAdminUser {
		// 管理员可以访问管理员区域，但不能访问系统设置
		defaultConfig["admin"] = map[string]any{
			"enabled":    true,
			"channel":    true,
			"models":     true,
			"redemption": true,
			"user":       true,
			"setting":    false, // 管理员不能访问系统设置
		}
	} else if userRole == common.RoleRootUser {
		// 超级管理员可以访问所有功能
		defaultConfig["admin"] = map[string]any{
			"enabled":    true,
			"channel":    true,
			"models":     true,
			"redemption": true,
			"user":       true,
			"setting":    true,
		}
	}
	// 普通用户不包含admin区域

	// 转换为JSON字符串
	configBytes, err := common.Marshal(defaultConfig)
	if err != nil {
		common.SysLog("生成默认边栏配置失败: " + err.Error())
		return ""
	}

	return string(configBytes)
}

// CheckUserExistOrDeleted check if user exist or deleted, if not exist, return false, nil, if deleted or exist, return true, nil
func CheckUserExistOrDeleted(username string, email string) (bool, error) {
	var user User

	// err := DB.Unscoped().First(&user, "username = ? or email = ?", username, email).Error
	// check email if empty
	var err error
	email = NormalizeEmail(email)
	if email == "" {
		err = DB.Unscoped().First(&user, "username = ?", username).Error
	} else {
		err = DB.Unscoped().First(&user, "username = ? or LOWER(email) = ?", username, email).Error
	}
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// not exist, return false, nil
			return false, nil
		}
		// other error, return false, err
		return false, err
	}
	// exist, return true, nil
	return true, nil
}

func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func emailQuery(tx *gorm.DB, email string) *gorm.DB {
	if tx == nil {
		tx = DB
	}
	return tx.Unscoped().Model(&User{}).Where("LOWER(email) = ?", NormalizeEmail(email))
}

func CountUsersByEmail(email string) (int64, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return 0, nil
	}
	var count int64
	err := emailQuery(DB, email).Count(&count).Error
	return count, err
}

func IsEmailAvailable(email string, excludeUserID int) (bool, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return true, nil
	}
	query := emailQuery(DB, email)
	if excludeUserID > 0 {
		query = query.Where("id <> ?", excludeUserID)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return false, err
	}
	return count == 0, nil
}

func EnsureEmailAvailable(email string, excludeUserID int) error {
	available, err := IsEmailAvailable(email, excludeUserID)
	if err != nil {
		return err
	}
	if !available {
		return ErrEmailAlreadyTaken
	}
	return nil
}

// withNormalizedEmailLock serializes concurrent writers that target the same
// normalized email inside tx, so a "check then write" sequence cannot be raced
// by two transactions. It must be called inside an active transaction; the lock
// is scoped to that transaction and released on commit/rollback.
//
//   - PostgreSQL: transaction-level advisory lock keyed by the normalized email.
//   - MySQL (default REPEATABLE READ): a locking read that takes a next-key/gap
//     lock on the email index, blocking concurrent inserts of the same value.
//   - SQLite: no explicit lock; the single-writer model already serializes the
//     write, so a racing second write fails instead of duplicating.
//
// An empty email is allowed to repeat and needs no serialization.
func withNormalizedEmailLock(tx *gorm.DB, email string, fn func(tx *gorm.DB) error) error {
	if err := lockNormalizedEmail(tx, email); err != nil {
		return err
	}
	return fn(tx)
}

func lockNormalizedEmail(tx *gorm.DB, email string) error {
	email = NormalizeEmail(email)
	if email == "" {
		return nil
	}
	switch {
	case common.UsingMainDatabase(common.DatabaseTypePostgreSQL):
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", email).Error; err != nil {
			return err
		}
	case common.UsingMainDatabase(common.DatabaseTypeMySQL):
		var ids []int
		if err := tx.Raw("SELECT id FROM users WHERE email = ? FOR UPDATE", email).Scan(&ids).Error; err != nil {
			return err
		}
	}
	return nil
}

func GetMaxUserId() int {
	var user User
	DB.Unscoped().Last(&user)
	return user.Id
}

func GetAllUsers(pageInfo *common.PageInfo, sortOptions ...UserSortOptions) (users []*User, total int64, err error) {
	// Start transaction
	tx := DB.Begin()
	if tx.Error != nil {
		return nil, 0, tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	// Get total count within transaction
	err = tx.Unscoped().Model(&User{}).Count(&total).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// Get paginated users within same transaction
	order := resolveUserSortOptions(sortOptions)
	err = order.Apply(tx.Unscoped()).Limit(pageInfo.GetPageSize()).Offset(pageInfo.GetStartIdx()).Omit("password", "access_token").Find(&users).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// Commit transaction
	if err = tx.Commit().Error; err != nil {
		return nil, 0, err
	}

	return users, total, nil
}

func SearchUsers(keyword string, group string, role *int, status *int, startIdx int, num int, sortOptions ...UserSortOptions) ([]*User, int64, error) {
	var users []*User
	var total int64
	var err error

	// 开始事务
	tx := DB.Begin()
	if tx.Error != nil {
		return nil, 0, tx.Error
	}
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
		}
	}()

	// 构建基础查询
	query := tx.Unscoped().Model(&User{})

	// 构建搜索条件
	likeCondition := "username LIKE ? OR email LIKE ? OR display_name LIKE ?"
	likeArgs := []any{"%" + keyword + "%", "%" + keyword + "%", "%" + keyword + "%"}

	// 尝试将关键字转换为整数ID
	keywordInt, err := strconv.Atoi(keyword)
	if err == nil {
		// 如果是数字，同时搜索ID和其他字段
		likeCondition = "id = ? OR " + likeCondition
		likeArgs = append([]any{keywordInt}, likeArgs...)
	}

	query = query.Where("("+likeCondition+")", likeArgs...)
	if group != "" {
		query = query.Where(commonGroupCol+" = ?", group)
	}
	if role != nil {
		query = query.Where("role = ?", *role)
	}
	if status != nil {
		if *status == -1 {
			query = query.Where("deleted_at IS NOT NULL")
		} else {
			query = query.Where("deleted_at IS NULL").Where("status = ?", *status)
		}
	}

	// 获取总数
	err = query.Count(&total).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// 获取分页数据
	order := resolveUserSortOptions(sortOptions)
	err = order.Apply(query.Omit("password", "access_token")).Limit(num).Offset(startIdx).Find(&users).Error
	if err != nil {
		tx.Rollback()
		return nil, 0, err
	}

	// 提交事务
	if err = tx.Commit().Error; err != nil {
		return nil, 0, err
	}

	return users, total, nil
}

func GetUserById(id int, selectAll bool) (*User, error) {
	if id == 0 {
		return nil, errors.New("id 为空！")
	}
	user := User{Id: id}
	var err error = nil
	if selectAll {
		err = DB.First(&user, "id = ?", id).Error
	} else {
		err = DB.Omit("password", "access_token").First(&user, "id = ?", id).Error
	}
	return &user, err
}

// GetSelfUserById reads dashboard profile data and password existence in one
// query. The password hash and management access token are never selected.
func GetSelfUserById(id int) (*User, error) {
	if id == 0 {
		return nil, errors.New("id 为空！")
	}
	var profile struct {
		User
		HasPassword bool `gorm:"column:has_password"`
	}
	err := DB.Model(&User{}).Select([]string{
		"id", "username", "display_name", "role", "status", "email",
		"github_id", "discord_id", "oidc_id", "wechat_id", "telegram_id",
		"group", "quota", "used_quota", "request_count", "aff_code", "aff_count",
		"aff_quota", "aff_history", "inviter_id", "linux_do_id", "setting",
		"stripe_customer", "auth_version",
		"CASE WHEN password <> '' THEN 1 ELSE 0 END AS has_password",
	}).First(&profile, "id = ?", id).Error
	profile.User.HasPassword = profile.HasPassword
	return &profile.User, err
}

func GetUserIdByAffCode(affCode string) (int, error) {
	if affCode == "" {
		return 0, errors.New("affCode 为空！")
	}
	var user User
	err := DB.Select("id").First(&user, "aff_code = ?", affCode).Error
	return user.Id, err
}

// DeleteUserById soft-deletes a user and returns how many scoped access tokens
// were deleted with it.
func DeleteUserById(id int) (int64, error) {
	if id == 0 {
		return 0, errors.New("id 为空！")
	}
	// 统一走 delete：事务内锁 user 行、重查 RESERVED 预留并回收 scoped token，
	// 消除「检查 → 删除」之间的 TOCTOU，同时保留 upstream 的认证版本推进。
	user := User{Id: id}
	return user.Delete()
}

// HardDeleteUserById permanently deletes a user and returns how many scoped
// access tokens were deleted with it.
func HardDeleteUserById(id int) (int64, error) {
	if id == 0 {
		return 0, errors.New("id 为空！")
	}
	user := User{Id: id}
	return user.HardDelete()
}

func inviteUser(inviterId int) error {
	result := DB.Model(&User{}).Where("id = ?", inviterId).Updates(map[string]any{
		"aff_count":   gorm.Expr("aff_count + ?", 1),
		"aff_quota":   gorm.Expr("aff_quota + ?", common.QuotaForInviter),
		"aff_history": gorm.Expr("aff_history + ?", common.QuotaForInviter),
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return nil
}

func (user *User) TransferAffQuotaToQuota(quota int) error {
	// 检查quota是否小于最小额度
	if float64(quota) < common.QuotaPerUnit {
		return fmt.Errorf("转移额度最小为%s！", logger.LogQuota(common.QuotaFromFloat(common.QuotaPerUnit)))
	}

	// 开始数据库事务
	tx := DB.Begin()
	if tx.Error != nil {
		return tx.Error
	}
	defer tx.Rollback() // 确保在函数退出时事务能回滚

	// 加锁查询用户以确保数据一致性
	err := lockForUpdate(tx).First(user, user.Id).Error
	if err != nil {
		return err
	}

	// 再次检查用户的AffQuota是否足够
	if user.AffQuota < quota {
		return errors.New("邀请额度不足！")
	}

	// 扣减 AffQuota 与累计历史额度
	if err := tx.Model(&User{}).Where("id = ?", user.Id).Updates(map[string]interface{}{
		"aff_quota":   gorm.Expr("aff_quota - ?", quota),
		"aff_history": gorm.Expr("aff_history + ?", quota),
	}).Error; err != nil {
		return err
	}

	// 正向额度增加走容量守卫（方案 §3.2）
	if err := CreditUserQuotaTx(nil, tx, user.Id, quota); err != nil {
		return err
	}

	// 提交事务
	if err := tx.Commit().Error; err != nil {
		return err
	}
	rearmWalletQuotaReminderIfRecovered(user.Id)
	return nil
}

func (user *User) prepareForInsert(tx *gorm.DB) error {
	user.Email = NormalizeEmail(user.Email)
	if err := ensureEmailAvailableWithTx(tx, user.Email, 0); err != nil {
		return err
	}
	if user.Password == "" {
		return nil
	}
	var err error
	user.Password, err = common.HashAccountPassword(user.Password)
	return err
}

// BindEmailToUser atomically checks email availability and assigns it to the
// user, serializing concurrent binds of the same email so two accounts cannot
// end up sharing one address. The email is normalized before check and store.
func BindEmailToUser(user *User, email string) error {
	email = NormalizeEmail(email)
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return withNormalizedEmailLock(tx, email, func(tx *gorm.DB) error {
			if err := ensureEmailAvailableWithTx(tx, email, user.Id); err != nil {
				return err
			}
			user.Email = email
			return user.UpdateWithTx(tx, false)
		})
	}); err != nil {
		return err
	}
	return updateUserCache(*user)
}

func ensureEmailAvailableWithTx(tx *gorm.DB, email string, excludeUserID int) error {
	email = NormalizeEmail(email)
	if email == "" {
		return nil
	}
	query := emailQuery(tx, email)
	if excludeUserID > 0 {
		query = query.Where("id <> ?", excludeUserID)
	}
	var count int64
	if err := query.Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return ErrEmailAlreadyTaken
	}
	return nil
}

func (user *User) Insert(inviterId int) error {
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return withNormalizedEmailLock(tx, user.Email, func(tx *gorm.DB) error {
			if err := user.prepareForInsert(tx); err != nil {
				return err
			}
			user.Quota = common.QuotaForNewUser
			user.AffCode = common.GetRandomString(4)

			// 初始化用户设置，包括默认的边栏配置
			if user.Setting == "" {
				defaultSetting := dto.UserSetting{}
				// 这里暂时不设置SidebarModules，因为需要在用户创建后根据角色设置
				user.SetSetting(defaultSetting)
			}

			return tx.Create(user).Error
		})
	}); err != nil {
		return err
	}

	user.finishInsert(inviterId)
	return nil
}

func (user *User) finishInsert(inviterId int) {
	// 用户创建成功后，根据角色初始化边栏配置
	// 需要重新获取用户以确保有正确的ID和Role
	var createdUser User
	if err := DB.Where("username = ?", user.Username).First(&createdUser).Error; err == nil {
		// 生成基于角色的默认边栏配置
		defaultSidebarConfig := generateDefaultSidebarConfigForRole(createdUser.Role)
		if defaultSidebarConfig != "" {
			currentSetting := createdUser.GetSetting()
			currentSetting.SidebarModules = defaultSidebarConfig
			createdUser.SetSetting(currentSetting)
			createdUser.Update(false)
			common.SysLog(fmt.Sprintf("为新用户 %s (角色: %d) 初始化边栏配置", createdUser.Username, createdUser.Role))
		}
	}

	if common.QuotaForNewUser > 0 {
		RecordLog(user.Id, LogTypeSystem, common.NewMessage(fmt.Sprintf("新用户注册赠送 %s", logger.LogQuota(common.QuotaForNewUser))))
	}
	if inviterId != 0 && operation_setting.IsPaymentComplianceConfirmed() {
		if common.QuotaForInvitee > 0 {
			// 正向额度增加走容量守卫 CreditUserQuota（方案 §3.2）
			if err := CreditUserQuota(user.Id, common.QuotaForInvitee); err != nil {
				common.SysError("failed to credit invitee bonus: " + err.Error())
			}
			RecordLog(user.Id, LogTypeSystem, common.NewMessage(fmt.Sprintf("使用邀请码赠送 %s", logger.LogQuota(common.QuotaForInvitee))))
		}
		if common.QuotaForInviter > 0 {
			//_ = IncreaseUserQuota(inviterId, common.QuotaForInviter)
			RecordLog(inviterId, LogTypeSystem, common.NewMessage(fmt.Sprintf("邀请用户赠送 %s", logger.LogQuota(common.QuotaForInviter))))
			_ = inviteUser(inviterId)
		}
	}
}

func (user *User) FinishInsert(inviterId int) {
	user.finishInsert(inviterId)
}

// InsertWithTx inserts a new user within an existing transaction.
// This is used for OAuth registration where user creation and binding need to be atomic.
// Post-creation tasks (sidebar config, logs, inviter rewards) are handled after the transaction commits.
func (user *User) InsertWithTx(tx *gorm.DB, inviterId int) error {
	return withNormalizedEmailLock(tx, user.Email, func(tx *gorm.DB) error {
		if err := user.prepareForInsert(tx); err != nil {
			return err
		}
		user.Quota = common.QuotaForNewUser
		user.AffCode = common.GetRandomString(4)

		// 初始化用户设置
		if user.Setting == "" {
			defaultSetting := dto.UserSetting{}
			user.SetSetting(defaultSetting)
		}

		return tx.Create(user).Error
	})
}

// FinalizeOAuthUserCreation performs post-transaction tasks for OAuth user creation.
// This should be called after the transaction commits successfully.
func (user *User) FinalizeOAuthUserCreation(inviterId int) {
	// 用户创建成功后，根据角色初始化边栏配置
	var createdUser User
	if err := DB.Where("id = ?", user.Id).First(&createdUser).Error; err == nil {
		defaultSidebarConfig := generateDefaultSidebarConfigForRole(createdUser.Role)
		if defaultSidebarConfig != "" {
			currentSetting := createdUser.GetSetting()
			currentSetting.SidebarModules = defaultSidebarConfig
			createdUser.SetSetting(currentSetting)
			createdUser.Update(false)
			common.SysLog(fmt.Sprintf("为新用户 %s (角色: %d) 初始化边栏配置", createdUser.Username, createdUser.Role))
		}
	}

	if common.QuotaForNewUser > 0 {
		RecordLog(user.Id, LogTypeSystem, common.NewMessage(fmt.Sprintf("新用户注册赠送 %s", logger.LogQuota(common.QuotaForNewUser))))
	}
	if inviterId != 0 && operation_setting.IsPaymentComplianceConfirmed() {
		if common.QuotaForInvitee > 0 {
			// 正向额度增加走容量守卫 CreditUserQuota（方案 §3.2）
			if err := CreditUserQuota(user.Id, common.QuotaForInvitee); err != nil {
				common.SysError("failed to credit invitee bonus (oauth): " + err.Error())
			}
			RecordLog(user.Id, LogTypeSystem, common.NewMessage(fmt.Sprintf("使用邀请码赠送 %s", logger.LogQuota(common.QuotaForInvitee))))
		}
		if common.QuotaForInviter > 0 {
			RecordLog(inviterId, LogTypeSystem, common.NewMessage(fmt.Sprintf("邀请用户赠送 %s", logger.LogQuota(common.QuotaForInviter))))
			_ = inviteUser(inviterId)
		}
	}
}

func (user *User) Update(updatePassword bool) error {
	var previousAuthVersion int64
	if err := DB.Model(&User{}).Where("id = ?", user.Id).Select("auth_version").Find(&previousAuthVersion).Error; err != nil {
		return err
	}
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return user.UpdateWithTx(tx, updatePassword)
	}); err != nil {
		return err
	}
	if err := updateUserCache(*user); err != nil {
		return err
	}
	if user.AuthVersion > previousAuthVersion {
		_, err := RevokeAllUserSessions(user.Id, "user_security_changed")
		return err
	}
	return nil
}

func (user *User) UpdateWithTx(tx *gorm.DB, updatePassword bool) error {
	var err error
	if updatePassword {
		user.Password, err = common.HashAccountPassword(user.Password)
		if err != nil {
			return err
		}
	}
	newUser := *user
	current := User{}
	if err = tx.First(&current, user.Id).Error; err != nil {
		return err
	}
	// Updates(struct) ignores zero values. Match that behavior when deciding
	// whether this request actually changes authentication-sensitive state;
	// partial self-profile updates intentionally leave role/status/group empty.
	authChanged := (updatePassword && current.Password != newUser.Password) ||
		(newUser.Role != 0 && current.Role != newUser.Role) ||
		(newUser.Status != 0 && current.Status != newUser.Status) ||
		(newUser.Group != "" && current.Group != newUser.Group)
	if authChanged {
		newUser.AuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
	}
	if err = tx.Model(&current).Omit(
		"access_token",
		"quota",
		"used_quota",
		"request_count",
		"aff_count",
		"aff_quota",
		"aff_history",
		"auth_version",
	).Updates(newUser).Error; err != nil {
		return err
	}
	return tx.First(user, user.Id).Error
}

func (user *User) Edit(updatePassword bool) error {
	var previousAuthVersion int64
	if err := DB.Model(&User{}).Where("id = ?", user.Id).Select("auth_version").Find(&previousAuthVersion).Error; err != nil {
		return err
	}
	if err := DB.Transaction(func(tx *gorm.DB) error {
		return user.EditWithTx(tx, updatePassword)
	}); err != nil {
		return err
	}
	if err := updateUserCache(*user); err != nil {
		return err
	}
	if user.AuthVersion > previousAuthVersion {
		_, err := RevokeAllUserSessions(user.Id, "user_security_changed")
		return err
	}
	return nil
}

func (user *User) EditWithTx(tx *gorm.DB, updatePassword bool) error {
	var err error
	if updatePassword {
		user.Password, err = common.HashAccountPassword(user.Password)
		if err != nil {
			return err
		}
	}

	newUser := *user
	updates := map[string]any{
		"username":     newUser.Username,
		"display_name": newUser.DisplayName,
		"group":        newUser.Group,
		"remark":       newUser.Remark,
	}
	if updatePassword {
		updates["password"] = newUser.Password
	}

	current := User{}
	if err = tx.First(&current, user.Id).Error; err != nil {
		return err
	}
	authChanged := (updatePassword && current.Password != newUser.Password) || current.Group != newUser.Group
	if authChanged {
		newUser.AuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
	}
	if err = tx.Model(&current).Updates(updates).Error; err != nil {
		return err
	}
	return tx.First(user, user.Id).Error
}

func (user *User) ClearBinding(bindingType string) error {
	if user.Id == 0 {
		return errors.New("user id is empty")
	}

	bindingColumnMap := map[string]string{
		"email":    "email",
		"github":   "github_id",
		"discord":  "discord_id",
		"oidc":     "oidc_id",
		"wechat":   "wechat_id",
		"telegram": "telegram_id",
		"linuxdo":  "linux_do_id",
	}

	column, ok := bindingColumnMap[bindingType]
	if !ok {
		return errors.New("invalid binding type")
	}

	if err := DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&User{}).Where("id = ?", user.Id).Update(column, "").Error; err != nil {
			return err
		}
		if bindingType == ExternalIdentityProviderTelegram {
			return ReleaseExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, user.Id)
		}
		return nil
	}); err != nil {
		return err
	}

	if err := DB.Where("id = ?", user.Id).First(user).Error; err != nil {
		return err
	}

	return updateUserCache(*user)
}

func (user *User) Delete() (int64, error) {
	return user.delete(nil)
}

func DeleteUserForSession(identity AuthSessionIdentity) (int64, error) {
	user := User{Id: identity.UserID}
	return user.delete(&identity)
}

func (user *User) delete(identity *AuthSessionIdentity) (int64, error) {
	if user.Id == 0 {
		return 0, errors.New("id 为空！")
	}
	var nextAuthVersion int64
	var revokedAccessTokens int64
	if err := DB.Transaction(func(tx *gorm.DB) error {
		// ReserveExternalRecharge 与删除都先锁 users 行，再检查充值预留，
		// 确保删除提交前不会并发创建新的 RESERVED 记录。
		var lockedUser User
		if err := lockForUpdate(tx).Where("id = ?", user.Id).First(&lockedUser).Error; err != nil {
			return err
		}
		hasReserved, err := hasActiveReservedQuotaTx(tx, user.Id)
		if err != nil {
			return err
		}
		if hasReserved {
			return errors.New("该用户存在未完成的充值容量预留，请先释放后再删除")
		}
		if identity != nil {
			if err := ValidateAuthSessionWithTx(tx, *identity); err != nil {
				return err
			}
			if lockedUser.Role == common.RoleRootUser {
				return ErrCannotDeleteRootUser
			}
		}
		if err := checkDirectDeletion(tx, lockedUser.Id, 0); err != nil {
			return err
		}
		nextAuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
		revokedAccessTokens, err = DeleteUserAccessTokensWithTx(tx, user.Id)
		if err != nil {
			return err
		}
		return tx.Delete(&lockedUser).Error
	}); err != nil {
		return 0, err
	}
	if err := publishCommittedUserAuthVersion(user.Id, nextAuthVersion); err != nil {
		return revokedAccessTokens, err
	}
	if _, err := RevokeAllUserSessions(user.Id, "user_deleted"); err != nil {
		return revokedAccessTokens, err
	}
	return revokedAccessTokens, invalidateUserCache(user.Id)
}

func (user *User) HardDelete() (int64, error) {
	if user.Id == 0 {
		return 0, errors.New("id 为空！")
	}
	var tokens []Token
	var deletedAuthVersion int64
	var revokedAccessTokens int64
	err := DB.Transaction(func(tx *gorm.DB) error {
		// 与充值预留使用相同的 users → credits 锁顺序，消除预留创建与硬删除之间的
		// TOCTOU；物理删除后预留记录会失去入账目标，因此存在 RESERVED 时必须拒绝。
		var lockedUser User
		if err := lockForUpdate(tx).Unscoped().Where("id = ?", user.Id).First(&lockedUser).Error; err != nil {
			return err
		}
		hasReserved, err := hasActiveReservedQuotaTx(tx, user.Id)
		if err != nil {
			return err
		}
		if hasReserved {
			return errors.New("该用户存在未完成的充值容量预留，请先释放后再删除")
		}
		if err := checkDirectDeletionTx(tx, lockedUser.Id, 0, true); err != nil {
			return err
		}
		deletedAuthVersion, err = IncrementUserAuthVersionWithTx(tx, user.Id)
		if err != nil {
			return err
		}
		revokedAccessTokens, err = DeleteUserAccessTokensWithTx(tx, user.Id)
		if err != nil {
			return err
		}
		if common.RedisEnabled {
			if err := tx.Unscoped().Select("id", commonKeyCol).Where("user_id = ?", user.Id).Find(&tokens).Error; err != nil {
				return err
			}
		}
		if err := deleteUserAuthenticationData(tx, user.Id); err != nil {
			return err
		}
		return tx.Unscoped().Delete(&lockedUser).Error
	})
	if err != nil {
		return 0, err
	}
	if err := publishCommittedUserAuthVersion(user.Id, deletedAuthVersion); err != nil {
		common.SysError(fmt.Sprintf("failed to publish auth tombstone after hard deleting user %d: %v", user.Id, err))
	}
	if err := invalidateTokensCache(tokens); err != nil {
		common.SysError(fmt.Sprintf("failed to invalidate token cache after hard deleting user %d: %v", user.Id, err))
	}
	if err := invalidateUserCache(user.Id); err != nil {
		common.SysError(fmt.Sprintf("failed to invalidate user cache after hard deleting user %d: %v", user.Id, err))
	}
	return revokedAccessTokens, nil
}

func deleteUserAuthenticationData(tx *gorm.DB, userId int) error {
	if err := releaseAllExternalIdentitiesWithTx(tx, userId); err != nil {
		return err
	}
	for _, authenticationData := range []any{
		&TwoFABackupCode{},
		&TwoFA{},
		&UserSession{},
		&AuthFlow{},
		&PasskeyCredential{},
		&Token{},
	} {
		if err := tx.Unscoped().Where("user_id = ?", userId).Delete(authenticationData).Error; err != nil {
			return err
		}
	}
	return deleteUserOAuthBindingsByUserId(tx, userId)
}

// ValidateAndFill check password & user status
func (user *User) ValidateAndFill() (err error) {
	// When querying with struct, GORM will only query with non-zero fields,
	// that means if your field's value is 0, '', false or other zero values,
	// it won't be used to build query conditions
	password := user.Password
	username := strings.TrimSpace(user.Username)
	if username == "" || password == "" {
		return ErrUserEmptyCredentials
	}
	// Preserve username lookup semantics; email must identify one exact account.
	err = DB.Where("username = ?", username).First(user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) && strings.Contains(username, "@") {
		user.Email = username
		err = user.FillUserByEmail()
	}
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, ErrEmailNotFound) || errors.Is(err, ErrEmailAmbiguous) {
			return ErrInvalidCredentials
		}
		return fmt.Errorf("%w: %v", ErrDatabase, err)
	}
	if user.Password == "" {
		return ErrInvalidCredentials
	}
	okay := common.ValidatePasswordAndHash(password, user.Password)
	if !okay || user.Status != common.UserStatusEnabled {
		return ErrInvalidCredentials
	}
	return nil
}

func (user *User) FillUserById() error {
	if user.Id == 0 {
		return errors.New("id 为空！")
	}
	DB.Where(User{Id: user.Id}).First(user)
	return nil
}

func (user *User) FillUserByEmail() error {
	if user.Email == "" {
		return errors.New("email 为空！")
	}
	matched, err := GetUniqueUserByEmail(user.Email)
	if err != nil {
		return err
	}
	*user = *matched
	return nil
}

func (user *User) FillUserByGitHubId() error {
	if user.GitHubId == "" {
		return errors.New("GitHub id 为空！")
	}
	DB.Where(User{GitHubId: user.GitHubId}).First(user)
	return nil
}

func (user *User) FillUserByDiscordId() error {
	if user.DiscordId == "" {
		return errors.New("discord id 为空！")
	}
	DB.Where(User{DiscordId: user.DiscordId}).First(user)
	return nil
}

func (user *User) FillUserByOidcId() error {
	if user.OidcId == "" {
		return errors.New("oidc id 为空！")
	}
	DB.Where(User{OidcId: user.OidcId}).First(user)
	return nil
}

func (user *User) FillUserByWeChatId() error {
	if user.WeChatId == "" {
		return errors.New("WeChat id 为空！")
	}
	DB.Where(User{WeChatId: user.WeChatId}).First(user)
	return nil
}

func (user *User) FillUserByTelegramId() error {
	if user.TelegramId == "" {
		return errors.New("Telegram id 为空！")
	}
	err := DB.Where(User{TelegramId: user.TelegramId}).First(user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return errors.New("该 Telegram 账户未绑定")
	}
	return nil
}

func IsEmailAlreadyTaken(email string) bool {
	count, err := CountUsersByEmail(email)
	return err == nil && count > 0
}

func GetUniqueUserByEmail(email string) (*User, error) {
	email = NormalizeEmail(email)
	if email == "" {
		return nil, ErrEmailNotFound
	}
	var candidates []User
	if err := DB.Where("LOWER(email) = ?", email).Find(&candidates).Error; err != nil {
		return nil, err
	}
	// Compare normalized emails in Go so accent-insensitive database collations
	// (such as MySQL's utf8mb4_0900_ai_ci) cannot match look-alike addresses.
	var matched *User
	for i := range candidates {
		if NormalizeEmail(candidates[i].Email) != email {
			continue
		}
		if matched != nil {
			return nil, ErrEmailAmbiguous
		}
		matched = &candidates[i]
	}
	if matched == nil {
		return nil, ErrEmailNotFound
	}
	return matched, nil
}

func IsWeChatIdAlreadyTaken(wechatId string) bool {
	return DB.Unscoped().Where("wechat_id = ?", wechatId).Find(&User{}).RowsAffected == 1
}

func IsGitHubIdAlreadyTaken(githubId string) bool {
	return DB.Unscoped().Where("github_id = ?", githubId).Find(&User{}).RowsAffected == 1
}

func IsDiscordIdAlreadyTaken(discordId string) bool {
	return DB.Unscoped().Where("discord_id = ?", discordId).Find(&User{}).RowsAffected == 1
}

func IsOidcIdAlreadyTaken(oidcId string) bool {
	return DB.Where("oidc_id = ?", oidcId).Find(&User{}).RowsAffected == 1
}

func IsTelegramIdAlreadyTaken(telegramId string) bool {
	return DB.Unscoped().Where("telegram_id = ?", telegramId).Find(&User{}).RowsAffected == 1
}

func ResetUserPasswordByEmail(email string, password string) error {
	if email == "" || password == "" {
		return errors.New("邮箱地址或密码为空！")
	}
	user, err := GetUniqueUserByEmail(email)
	if err != nil {
		return err
	}
	hashedPassword, err := common.HashAccountPassword(password)
	if err != nil {
		return err
	}
	if err = DB.Transaction(func(tx *gorm.DB) error {
		if _, err := IncrementUserAuthVersionWithTx(tx, user.Id); err != nil {
			return err
		}
		return tx.Model(&User{}).Where("id = ?", user.Id).Update("password", hashedPassword).Error
	}); err != nil {
		return err
	}
	if err := PublishUserAuthCache(user.Id); err != nil {
		return err
	}
	_, err = RevokeAllUserSessions(user.Id, "password_reset")
	return err
}

func IsAdmin(userId int) bool {
	if userId == 0 {
		return false
	}
	var user User
	err := DB.Where("id = ?", userId).Select("role").Find(&user).Error
	if err != nil {
		common.SysLog("no such user " + err.Error())
		return false
	}
	return user.Role >= common.RoleAdminUser
}

// ValidateAccessToken resolves a legacy plaintext access token. After the
// transition deadline it rejects every value without querying the database.
//
// Deprecated: 旧版面板访问令牌，仅在升级后的过渡期内使用；删除 users.access_token 列时一并移除。
func ValidateAccessToken(token string) (*User, error) {
	if token == "" {
		return nil, nil
	}
	if LegacyAccessTokensRetired(common.GetTimestamp()) {
		return nil, ErrLegacyAccessTokenRetired
	}
	token = strings.Replace(token, "Bearer ", "", 1)
	user := &User{}
	err := DB.Where("access_token = ?", token).First(user).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: %v", ErrDatabase, err)
	}
	return user, nil
}

// 批量账户保留原实时计数；直接账户的可用余额只以主库为准。
func GetUserQuota(id int, fromDB bool) (quota int, err error) {
	if !fromDB && common.RedisEnabled {
		owner, modeErr := lookupQuotaOwner(DB, id, 0, true)
		if modeErr != nil {
			return 0, modeErr
		}
		if !owner.direct {
			return getUserQuotaCache(id)
		}
		err = owner.activeQuotaScope(DB).Model(&User{}).Select("quota").Take(&quota, "id = ?", id).Error
		return quota, err
	}
	err = DB.Model(&User{}).Where("id = ?", id).Select("quota").Find(&quota).Error
	if err != nil {
		return 0, err
	}

	return quota, nil
}

func GetUserUsedQuota(id int) (quota int, err error) {
	err = DB.Model(&User{}).Where("id = ?", id).Select("used_quota").Find(&quota).Error
	return quota, err
}

func GetUserEmail(id int) (email string, err error) {
	err = DB.Model(&User{}).Where("id = ?", id).Select("email").Find(&email).Error
	return email, err
}

// GetUserGroup gets group from Redis first, falls back to DB if needed
func GetUserGroup(id int, fromDB bool) (group string, err error) {
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) {
			gopool.Go(func() {
				if err := RefreshUserGroupCache(id); err != nil {
					common.SysLog("failed to update user group cache: " + err.Error())
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		group, err := getUserGroupCache(id)
		if err == nil {
			return group, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	err = DB.Model(&User{}).Where("id = ?", id).Select(commonGroupCol).Find(&group).Error
	if err != nil {
		return "", err
	}

	return group, nil
}

// GetUserSetting gets setting from Redis first, falls back to DB if needed
func GetUserSetting(id int, fromDB bool) (settingMap dto.UserSetting, err error) {
	var setting string
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) {
			gopool.Go(func() {
				if err := PublishUserAuthCache(id); err != nil {
					common.SysLog(common.LogText("failed to update user setting cache: %s", err.Error()))
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		setting, err := getUserSettingCache(id)
		if err == nil {
			return setting, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	// can be nil setting
	var safeSetting sql.NullString
	err = DB.Model(&User{}).Where("id = ?", id).Select("setting").Find(&safeSetting).Error
	if err != nil {
		return settingMap, err
	}
	if safeSetting.Valid {
		setting = safeSetting.String
	} else {
		setting = ""
	}
	userBase := &UserBase{
		Setting: setting,
	}
	return userBase.GetSetting(), nil
}

// IncreaseUserQuota 对用户 quota 做正向增量。
//
// db=true（立即写库）路径经过容量守卫 CreditUserQuota，保证
// currentUserQuota + activeReservedQuota + delta <= WischoicerMaxUserQuota（方案 §3.2）。
// 管理员加额等会引入新容量承诺的正向写入必须传 db=true。守卫成功后才增加缓存，
// 避免守卫拒绝时缓存虚高；缓存写入与写库同步完成，避免缓存滞后。
//
// db=false 路径保留聚合批量 / 直接 quota+? 语义，仅供中继消费链路的负向差额结算
// （DecreaseUserQuota 扣费聚合）：负向 delta 不会超容量，不需要守卫。
//
// 退还先前扣除额度的正向写入（funding_source/task_billing/quota 的退款、差额退还）
// 不能用本函数 db=false（会在 RESERVED 存在时破坏容量不变量），也不能用 db=true
// （守卫在容量接近上限时拒绝会让退款丢失额度）；统一使用 RefundUserQuota，它走守卫
// 并在容量瞬时打满时受控降级直写 + 告警，保证退款必到账。
func IncreaseUserQuota(id int, quota int, db bool) (err error) {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	if quota == 0 {
		return nil
	}
	owner, err := resolveQuotaOwner(DB, id, 0)
	direct := owner.direct
	if err != nil {
		return err
	}
	if direct {
		return changeDirectUserQuota(id, quota, db)
	}
	if db {
		if err := CreditUserQuota(id, quota); err != nil {
			return err
		}
		// 同步更新缓存（对齐 upstream）：守卫已通过，写库成功后立即反映到缓存，
		// 避免「库已加额、缓存仍为旧值」导致余额读到旧数据。
		if cacheErr := cacheIncrUserQuota(id, int64(quota)); cacheErr != nil {
			common.SysLog(common.LogText("failed to increase user quota cache: %s", cacheErr.Error()))
		}
		return nil
	}
	if common.BatchUpdateEnabled {
		if err := owner.enqueueQuota(quota, 0); err != nil {
			return err
		}
		if cacheErr := cacheIncrUserQuota(id, int64(quota)); cacheErr != nil {
			common.SysLog(common.LogText("failed to increase user quota: %s", cacheErr.Error()))
		}
		return nil
	}
	if err := increaseUserQuota(DB, id, quota); err != nil {
		return err
	}
	if cacheErr := cacheIncrUserQuota(id, int64(quota)); cacheErr != nil {
		common.SysLog(common.LogText("failed to increase user quota: %s", cacheErr.Error()))
	}
	return nil
}

// IncreaseUserQuotaByAdmin 执行管理员显式加额。
//
// 管理员加额不是支付前的容量预留，不受 Wischoicer 充值软上限约束。user 的 quota
// 列已统一 bigint（SQLite INTEGER affinity / MySQL gorm type:bigint + 生产 ALTER
// int4→bigint，见 WIS-561），余额走 int64 范围。单次模型计费的 MaxQuota 防溢出规则保持不变。
func IncreaseUserQuotaByAdmin(id int, quota int) error {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	if quota == 0 {
		return nil
	}

	err := runWischoicerTx(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Where("id = ?", id).First(&user).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrWischoicerCreditUserUnavailable
			}
			return err
		}
		maxBalance := maxUserBalanceForStorage()
		if user.Quota > common.MaxWalletQuota || int64(quota) > int64(common.MaxWalletQuota)-int64(user.Quota) {
			return ErrWalletQuotaLimitExceeded
		}
		if user.Quota < 0 || int64(user.Quota) > maxBalance || int64(quota) > maxBalance-int64(user.Quota) {
			return ErrWischoicerQuotaOverflow
		}
		result := tx.Model(&User{}).
			Where("id = ?", id).
			Update("quota", gorm.Expr("quota + ?", quota))
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrWischoicerCreditUserUnavailable
		}
		return nil
	})
	if err != nil {
		return err
	}

	if cacheErr := syncCommittedWalletChange(id, int64(quota)); cacheErr != nil {
		common.SysLog(common.LogText("failed to increase user quota cache: %s", cacheErr.Error()))
	}
	return nil
}

// maxUserBalanceForStorage 返回 user.quota 列可存储的最大余额。user 的 4 个 quota
// 字段已统一 bigint（SQLite INTEGER affinity / MySQL gorm type:bigint + 生产 ALTER
// int4→bigint，见 WIS-561），存储层上限对齐 int64；应用层 CAS 守此硬界，不依赖 DB
// 方言的隐式 cast。
func maxUserBalanceForStorage() int64 {
	return math.MaxInt64
}

func increaseUserQuota(tx *gorm.DB, id int, quota int) (err error) {
	result := tx.Model(&User{}).
		Where("id = ? AND quota <= ?", id, common.MaxWalletQuota-quota).
		Update("quota", gorm.Expr("quota + ?", quota))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 1 {
		return nil
	}
	var count int64
	if err := tx.Model(&User{}).Where("id = ?", id).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return gorm.ErrRecordNotFound
	}
	return ErrWalletQuotaLimitExceeded
}

func changeDirectUserQuota(id, delta int, credit bool) error {
	if delta == 0 {
		return nil
	}
	counter := captureDirectQuotaCache(id, nil)
	err := settlementTransaction(func(tx *gorm.DB) error {
		if credit {
			return CreditUserQuotaTx(nil, tx, id, delta)
		}
		if delta > 0 {
			return increaseUserQuota(tx, id, delta)
		}
		return applyUserQuotaDelta(tx, id, delta)
	})
	counter.finish(int64(delta), err)
	return err
}

func DecreaseUserQuota(id int, quota int, db bool) (err error) {
	if quota < 0 {
		return errors.New("quota 不能为负数！")
	}
	owner, err := resolveQuotaOwner(DB, id, 0)
	direct := owner.direct
	if err != nil {
		return err
	}
	if direct {
		return changeDirectUserQuota(id, -quota, false)
	}
	if !db && common.BatchUpdateEnabled {
		if err := owner.enqueueQuota(-quota, 0); err != nil {
			return err
		}
		if cacheErr := cacheDecrUserQuota(id, int64(quota)); cacheErr != nil {
			common.SysLog(common.LogText("failed to decrease user quota: %s", cacheErr.Error()))
		}
		return nil
	}
	if err := decreaseUserQuota(id, quota); err != nil {
		return err
	}
	if cacheErr := cacheDecrUserQuota(id, int64(quota)); cacheErr != nil {
		common.SysLog(common.LogText("failed to decrease user quota: %s", cacheErr.Error()))
	}
	return nil
}

func decreaseUserQuota(id int, quota int) (err error) {
	err = DB.Model(&User{}).Where("id = ?", id).Update("quota", gorm.Expr("quota - ?", quota)).Error
	if err != nil {
		return err
	}
	return err
}

func DeltaUpdateUserQuota(id int, delta int) (err error) {
	if delta == 0 {
		return nil
	}
	if delta > 0 {
		return IncreaseUserQuota(id, delta, true)
	} else {
		return DecreaseUserQuota(id, -delta, false)
	}
}

// RefundUserQuota 把先前扣除的 quota 退还给用户。
//
// 退还 delta 源自近期的 DecreaseUserQuota（预扣费、差额补扣），业务上必须到账，
// 不能因容量瞬时打满而丢额度。本函数先经容量守卫 CreditUserQuota；若被拒
// （ErrWischoicerQuotaCapacityExceeded，说明 currentUserQuota + activeReservedQuota + delta
// 瞬时超软上限），降级为直接 increaseUserQuota 并 SysError 告警，让运维关注
// 「退还后 current + reserved > limit」异常。
//
// WischoicerMaxUserQuota 是「新预约/新正向加额」的软上限（reservation admission
// threshold），不是物理硬界——退款必到账允许突破它。真正的物理硬界是 user.quota 列的
// 存储宽度（bigint 后 int64，见 maxUserBalanceForStorage）：降级直写前锁 user 行、
// 汇总 activeReservedQuota，守住 `current + activeReservedQuota + delta` 不溢出存储上限
// （覆盖已付款 RESERVED 凭据消费时会叠加到 quota 列的那部分，不能只看 current），溢出时
// 拒绝退款（ErrWischoicerQuotaOverflow）并 SysError 告警。这是「退款必须到账」的唯一例外
// ——存储溢出无业务解（int64 极难触达，触达通常意味异常积压），需运维人工介入核账。
//
// 降级直写会让 current 瞬时突破软上限，但不影响已付款 RESERVED 凭据的消费：
// consumeQuotaForCreditTx 不再检查容量，消费只是把 reserved 转为 actual、净额不变，
// 退款突破不会让已付款 reservation 永久拒绝（避免用户付了钱到不了账）。突破只影响
// 新 reservation——ReserveExternalRecharge 的 `current + activeReserved + newQuota <= limit`
// 守卫会正确拒绝，等待 RESERVED 凭据 SUCCESS/RELEASE 后恢复正常。CreditUserQuotaTx
// （其他正向加额，如 admin 加额/签到）仍守卫容量，是新正向额度的唯一 gate。
//
// 直接账户在确认提交后同步原代缓存，其他账户沿用异步更新。
func RefundUserQuota(id int, quota int) (err error) {
	if quota <= 0 {
		return nil
	}
	owner, err := resolveQuotaOwner(DB, id, 0)
	direct := owner.direct
	if err != nil {
		return err
	}
	if direct {
		// 软上限拒绝时尚未写入。在同一事务内检查存储硬界，提交回执丢失时禁止重放退款。
		counter := captureDirectQuotaCache(id, nil)
		err = runWischoicerTxWithCommitCheck(true, func(tx *gorm.DB) error {
			err := CreditUserQuotaTx(nil, tx, id, quota)
			if errors.Is(err, ErrWischoicerQuotaCapacityExceeded) {
				return refundUserQuotaDirectWithStorageCapTx(tx, id, quota)
			}
			return err
		})
		counter.finish(int64(quota), err)
		return err
	}
	err = CreditUserQuota(id, quota)
	if err == nil {
		// 守卫通过：异步更新缓存。
	} else if errors.Is(err, ErrWischoicerQuotaCapacityExceeded) {
		// 软上限瞬时超限：退款必须到账，降级直写（仍守存储硬界 int64）。
		if err = runWischoicerTx(func(tx *gorm.DB) error {
			return refundUserQuotaDirectWithStorageCapTx(tx, id, quota)
		}); err != nil {
			return err
		}
	} else {
		return err
	}
	gopool.Go(func() {
		if e := cacheIncrUserQuota(id, int64(quota)); e != nil {
			common.SysLog("failed to increase user quota cache: " + e.Error())
		}
	})
	return nil
}

// directIncreaseWithStorageCapTx 是「软上限拒绝后降级直写」的共享 CAS 核心：在已持有的
// tx 内锁 user 行，汇总 activeReservedQuota，校验 current+reserved+delta 不超过存储
// 硬界（user.quota 列 bigint 后的 int64 上限，见 maxUserBalanceForStorage）后直接叠加 quota。
//
// 唯一约束：叠加后不得溢出 user.quota 列的存储宽度。真正的硬界不是
// `current + delta`，而是「用户所有未消费 RESERVED 凭据消费完之后」的 quota 峰值，
// 即 `current + activeReservedQuota + delta`——已付款 RESERVED 消费
// （consumeQuotaForCreditTx）不再检查容量，只把 reserved 转 actual 直接叠加到
// quota 列，一旦降级直写把 current 推到某个值，使得 current+reserved 后续消费会溢出
// 存储上限，consume 阶段只能靠数据库报错回滚，已付款订单永久死信、无法入账。所以硬界
// 检查必须锁 user 行、汇总 activeReservedQuota，与 CreditUserQuotaTx 同构，只是上限换成
// maxUserBalanceForStorage()（存储硬界）而不是 WischoicerMaxUserQuota（软上限）。
//
// 是 RefundUserQuota（退款降级）与 CreditPaidTopUp（已收款到账降级）共享的核心；
// 调用方持有各自的事务边界，负责在溢出时补上带上下文的 SysError 审计文案。
func directIncreaseWithStorageCapTx(tx *gorm.DB, id int, quota int) (reservedSum int, currentQuota int, err error) {
	var user User
	if err := lockForUpdate(tx).Where("id = ?", id).First(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, 0, ErrWischoicerCreditUserUnavailable
		}
		return 0, 0, err
	}
	reservedSum, err = sumActiveReservedQuotaTx(tx, id)
	if err != nil {
		return 0, user.Quota, err
	}
	// 防 int64 运算溢出：余额接近 MaxInt64 时加法会 wrap 成负数绕过上限检查，
	// 故先逐项 checked 相加，任一步溢出或超过存储硬界即拒绝。
	cur := int64(user.Quota)
	reserved := int64(reservedSum)
	sum := cur + reserved
	if sum < cur {
		return reservedSum, user.Quota, ErrWischoicerQuotaOverflow
	}
	projected := sum + int64(quota)
	if projected < sum || projected > maxUserBalanceForStorage() {
		return reservedSum, user.Quota, ErrWischoicerQuotaOverflow
	}
	result := tx.Model(&User{}).Where("id = ?", id).Update("quota", gorm.Expr("quota + ?", quota))
	if result.Error != nil {
		return reservedSum, user.Quota, result.Error
	}
	if result.RowsAffected == 0 {
		return reservedSum, user.Quota, ErrWischoicerCreditUserUnavailable
	}
	return reservedSum, user.Quota, nil
}

// refundUserQuotaDirectWithStorageCapTx 是 RefundUserQuota 的降级直写路径：软上限已拒绝，
// 退款在 user.quota 上直接叠加 delta，仍守存储硬界（bigint 后 int64 上限）。溢出即拒绝
// 并 SysError 告警——理论上 int64 余额极少触达，触达通常意味异常积压（如海量失败任务
// 退款总和），需运维人工介入核账。
func refundUserQuotaDirectWithStorageCapTx(tx *gorm.DB, id int, quota int) error {
	reservedSum, currentQuota, err := directIncreaseWithStorageCapTx(tx, id, quota)
	if err != nil {
		if errors.Is(err, ErrWischoicerQuotaOverflow) {
			common.SysError(fmt.Sprintf(
				"quota refund rejected: would overflow storage hard cap (int64) including active reservations, manual intervention required: user=%d current=%d reserved=%d delta=%d",
				id, currentQuota, reservedSum, quota,
			))
		}
		return err
	}
	common.SysError(fmt.Sprintf("quota capacity guard rejected refund, falling back to direct increase: user=%d delta=%d", id, quota))
	return nil
}

// CreditPaidTopUpTx 是已确认收款的充值到账入口（Stripe/Creem/Waffo/Epay 等无预留的
// 旧充值通道，与 Wis 微信充值的 reserve→pay→consume 不同，钱已经在支付回调时收到）。
// 调用方必须已持有事务 tx。
//
// 与 RefundUserQuota 同样语义：钱已收到，credit 是不可拒绝的义务，不能被「新售卖软
// 上限」（WischoicerMaxUserQuota）挡住，否则用户已付款却拿不到额度。守卫放行走正常
// 路径；软上限拒绝时降级为 directIncreaseWithStorageCapTx（仅检查存储硬界+activeReserved
// 的 CAS，与 refundUserQuotaDirectWithStorageCap 相同的硬界保护）。
func CreditPaidTopUpTx(tx *gorm.DB, id int, quota int) error {
	if quota <= 0 {
		return nil
	}
	err := CreditUserQuotaTx(nil, tx, id, quota)
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrWischoicerQuotaCapacityExceeded) {
		return err
	}
	// 软上限瞬时超限：已收款的到账必须成立，降级直写（仍守存储硬界 int64）。
	reservedSum, currentQuota, dErr := directIncreaseWithStorageCapTx(tx, id, quota)
	if dErr != nil {
		if errors.Is(dErr, ErrWischoicerQuotaOverflow) {
			common.SysError(fmt.Sprintf(
				"paid topup credit rejected: would overflow storage hard cap (int64) including active reservations, manual intervention required: user=%d current=%d reserved=%d delta=%d",
				id, currentQuota, reservedSum, quota,
			))
		}
		return dErr
	}
	common.SysError(fmt.Sprintf("paid topup credit rejected by soft cap, falling back to direct increase: user=%d delta=%d", id, quota))
	return nil
}

// CreditPaidTopUp 是 CreditPaidTopUpTx 的事务包装，供未持有事务句柄的调用方使用
// （如 Epay webhook 回调）。
func CreditPaidTopUp(id int, quota int) error {
	if quota <= 0 {
		return nil
	}
	return runWischoicerTx(func(tx *gorm.DB) error {
		return CreditPaidTopUpTx(tx, id, quota)
	})
}

// SetUserQuota 是管理员显式设置用户 quota 绝对值的唯一入口（override 操作）。
//
// override 是管理员显式管理行为，不是「新预约」，不受「新售卖准入」软上限
// （WischoicerMaxUserQuota）限制。SQLite 账户余额允许超过单次计费使用的 MaxQuota；
// MySQL/PostgreSQL 列已 bigint（WIS-561），余额走 int64 存储。activeReservedQuota 也计入存储范围检查。
func SetUserQuota(id int, newQuota int) error {
	if newQuota < 0 {
		return ErrWischoicerInvalidArgument
	}
	return runWischoicerTx(func(tx *gorm.DB) error {
		var user User
		if err := lockForUpdate(tx).Where("id = ?", id).First(&user).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrWischoicerCreditUserUnavailable
			}
			return err
		}
		reservedSum, err := sumActiveReservedQuotaTx(tx, id)
		if err != nil {
			return err
		}
		maxBalance := maxUserBalanceForStorage()
		if int64(newQuota) > maxBalance || reservedSum < 0 || int64(reservedSum) > maxBalance-int64(newQuota) {
			return ErrWischoicerQuotaOverflow
		}
		result := tx.Model(&User{}).Where("id = ?", id).Update("quota", newQuota)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrWischoicerCreditUserUnavailable
		}
		return nil
	})
}

//func GetRootUserEmail() (email string) {
//	DB.Model(&User{}).Where("role = ?", common.RoleRootUser).Select("email").Find(&email)
//	return email
//}

func UpdateUserLastLoginAt(id int) {
	if err := DB.Model(&User{}).Where("id = ?", id).Update("last_login_at", common.GetTimestamp()).Error; err != nil {
		common.SysLog("failed to update user last_login_at: " + err.Error())
	}
}

func UpdateUserUsedQuotaAndRequestCount(id int, quota int) {
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUsedQuota, id, quota)
		addNewRecord(BatchUpdateTypeRequestCount, id, 1)
		return
	}
	updateUserUsedQuotaAndRequestCount(id, quota, 1)
}

// UpdateUserUsedQuota adjusts accumulated usage without changing request count.
func UpdateUserUsedQuota(id int, quota int) {
	if common.BatchUpdateEnabled {
		addNewRecord(BatchUpdateTypeUsedQuota, id, quota)
		return
	}
	if err := DB.Model(&User{}).Where("id = ?", id).Update("used_quota", gorm.Expr("used_quota + ?", quota)).Error; err != nil {
		common.SysLog("failed to update user used quota: " + err.Error())
	}
}

func updateUserUsedQuotaAndRequestCount(id int, quota int, count int) {
	err := DB.Model(&User{}).Where("id = ?", id).Updates(
		map[string]any{
			"used_quota":    gorm.Expr("used_quota + ?", quota),
			"request_count": gorm.Expr("request_count + ?", count),
		},
	).Error
	if err != nil {
		common.SysLog("failed to update user used quota and request count: " + err.Error())
		return
	}

	//// 更新缓存
	//if err := invalidateUserCache(id); err != nil {
	//	common.SysError("failed to invalidate user cache: " + err.Error())
	//}
}

func updateUserQuotaUsedQuotaAndRequestCount(db *gorm.DB, id, quota, usedQuota, requestCount int) error {
	if quota == 0 && usedQuota == 0 && requestCount == 0 {
		return nil
	}

	return db.Model(&User{}).Where("id = ?", id).Updates(
		map[string]any{
			"quota":         gorm.Expr("quota + ?", quota),
			"used_quota":    gorm.Expr("used_quota + ?", usedQuota),
			"request_count": gorm.Expr("request_count + ?", requestCount),
		},
	).Error
}

// GetUsernameById gets username from Redis first, falls back to DB if needed
func GetUsernameById(id int, fromDB bool) (username string, err error) {
	defer func() {
		// Update Redis cache asynchronously on successful DB read
		if shouldUpdateRedis(fromDB, err) {
			gopool.Go(func() {
				if err := PublishUserAuthCache(id); err != nil {
					common.SysLog(common.LogText("failed to update user name cache: %s", err.Error()))
				}
			})
		}
	}()
	if !fromDB && common.RedisEnabled {
		username, err := getUserNameCache(id)
		if err == nil {
			return username, nil
		}
		// Don't return error - fall through to DB
	}
	fromDB = true
	err = DB.Model(&User{}).Where("id = ?", id).Select("username").Find(&username).Error
	if err != nil {
		return "", err
	}

	return username, nil
}

func IsLinuxDOIdAlreadyTaken(linuxDOId string) bool {
	var user User
	err := DB.Unscoped().Where("linux_do_id = ?", linuxDOId).First(&user).Error
	return !errors.Is(err, gorm.ErrRecordNotFound)
}

func (user *User) FillUserByLinuxDOId() error {
	if user.LinuxDOId == "" {
		return errors.New("linux do id is empty")
	}
	err := DB.Where("linux_do_id = ?", user.LinuxDOId).First(user).Error
	return err
}

func RootUserExists() bool {
	var user User
	err := DB.Where("role = ?", common.RoleRootUser).First(&user).Error
	if err != nil {
		return false
	}
	return true
}
