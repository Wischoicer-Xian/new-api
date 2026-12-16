package model

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestManagedIdentityOwnership(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
	const uid = "abdef12345678901"
	const name = "managed-isolation"
	const password = "original-long-password-kept"
	token, err := ProvisionWischoicer(uid, name, password)
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id = ?", uid).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, token.Id)
		DB.Unscoped().Delete(&User{}, token.UserId)
	})
	require.True(t, token.Hidden)
	require.Empty(t, token.Group)
	var user User
	require.NoError(t, DB.First(&user, token.UserId).Error)
	assert.Equal(t, ManagedGroup, user.Group)
	assert.Equal(t, common.RoleCommonUser, user.Role)
	assert.True(t, common.ValidatePasswordAndHash(password, user.Password))
	retry, err := ProvisionWischoicer(uid, name, password)
	require.NoError(t, err)
	assert.Equal(t, token.Id, retry.Id)
	_, err = ProvisionWischoicer("abdef12345678902", name, password)
	assert.ErrorIs(t, err, ErrIdentityConflict)
	_, err = ProvisionWischoicer(uid, name, "different-password")
	assert.ErrorIs(t, err, ErrIdentityConflict)
	require.NoError(t, DB.Model(&user).Update("role", common.RoleAdminUser).Error)
	_, err = ProvisionWischoicer(uid, name, password)
	assert.ErrorIs(t, err, ErrIdentityConflict)
}

func TestManagedSignupLimits(t *testing.T) {
	assert.True(t, ValidSignup(strings.Repeat("中", 20), strings.Repeat("x", 64)))
	assert.False(t, ValidSignup(strings.Repeat("中", 21), "abcdefgh"))
	assert.False(t, ValidSignup("ab", "1234567"))
	assert.False(t, ValidSignup("ab", strings.Repeat("中", 25)))
	assert.True(t, ValidSignup("ab", strings.Repeat("中", 24)))
	assert.False(t, ValidSignup("ab", strings.Repeat("x", 65)))
}

func TestManagedIdentityRollsBackIfOwnerWriteFails(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
	const name = "rollback-owner"
	const uid = "abd00123456789ab"
	const hook = "test:reject_identity"
	require.NoError(t, DB.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*WischoicerIdentity); ok {
			tx.AddError(ErrIdentityConflict)
		}
	}))
	t.Cleanup(func() { DB.Callback().Create().Remove(hook) })
	var before, after int64
	require.NoError(t, DB.Model(&Token{}).Count(&before).Error)
	token, err := ProvisionWischoicer(uid, name, "not-a-user-secret")
	require.ErrorIs(t, err, ErrIdentityConflict)
	require.Nil(t, token)
	require.NoError(t, DB.Model(&Token{}).Count(&after).Error)
	assert.Equal(t, before, after, "no hidden token after rollback")
	require.NoError(t, DB.Model(&User{}).Where("username=?", name).Count(&after).Error)
	assert.Zero(t, after, "no orphan user after rollback")
}

func TestManagedCredentialsRequireOwnership(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}, &UserAccessToken{}))
	const cloud = "1234567890abcdef"
	token, err := ProvisionWischoicer(cloud, "managed-update", "original-password")
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id=?", cloud).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, token.Id)
		DB.Unscoped().Delete(&User{}, token.UserId)
	})
	id := WischoicerIdentity{CloudID: cloud, TokenID: token.Id, UserID: token.UserId}
	wrong := id
	wrong.TokenID++
	require.Error(t, wrong.UpdateCredentials("", true))
	require.Error(t, id.UpdateCredentials("short", false))
	require.NoError(t, id.UpdateCredentials("changed-password", false))
	u, _, err := id.Resolve(DB)
	require.NoError(t, err)
	require.True(t, common.ValidatePasswordAndHash("changed-password", u.Password))
	require.NoError(t, id.UpdateCredentials("", true))
	require.NoError(t, id.UpdateCredentials("", true))
	require.Error(t, id.UpdateCredentials("another-password", false))
	require.NoError(t, DB.First(&token, token.Id).Error)
	require.Equal(t, common.TokenStatusDisabled, token.Status)
}

// releasedUserAccessToken 是加 purpose 列之前的 user_access_tokens 表结构，
// 用来验证旧版本建的库升级后数据保留、迁移幂等。
type releasedUserAccessToken struct {
	Id         int    `json:"id"`
	UserId     int    `json:"-" gorm:"index"`
	Name       string `json:"name" gorm:"type:varchar(64)"`
	TokenHash  string `json:"token_ref" gorm:"type:varchar(64);uniqueIndex"`
	TokenHint  string `json:"token_hint" gorm:"type:varchar(8)"`
	Scopes     string `json:"-" gorm:"type:varchar(2048)"`
	ExpiresAt  int64  `json:"expires_at" gorm:"type:bigint;index"`
	LastUsedAt int64  `json:"last_used_at" gorm:"type:bigint"`
	LastUsedIp string `json:"last_used_ip" gorm:"type:varchar(64)"`
	CreatedAt  int64  `json:"created_at" gorm:"type:bigint"`
}

func (releasedUserAccessToken) TableName() string { return "user_access_tokens" }

// testEnterprisePATSchema 验证 purpose 列与索引在新库和旧库升级后的形状。
// 这里不建 (user_id, purpose) 唯一索引（裁决 A）：至多一把由事务内的行锁与
// 提交前的计数断言保证，见 TestEnterprisePATDuplicateGuardRollsBack 与
// controller 包的三库并发用例。
//
// upgrade=true 的用例在本机 MySQL 8.0.46 / PostgreSQL 14.24 上失败，原因不在
// purpose 列：对已有的无名 uniqueIndex 旧表，GORM AutoMigrate 在 MySQL 上执行
// DROP FOREIGN KEY 'uni_<table>_<column>'（1091），PostgreSQL 重复迁移报
// insufficient arguments；仓内既有的 TestMigrateTokenKeyUniqueness* 在同一实例上
// 以同类错误失败，空库跑两次 model.InitDB() 也在第二次失败。这里保持如实失败，
// 不改成跳过：MySQL / PostgreSQL 旧库升级路径目前未验证通过，见 #31 报告。
func testEnterprisePATSchema(t *testing.T, db *gorm.DB, upgrade bool) {
	t.Helper()
	if upgrade {
		require.NoError(t, db.AutoMigrate(&releasedUserAccessToken{}))
		for _, hash := range []string{"released-a", "released-b"} {
			require.NoError(t, db.Create(&releasedUserAccessToken{UserId: 7, Name: hash, TokenHash: hash, TokenHint: "ease"}).Error)
		}
	}
	require.NoError(t, db.AutoMigrate(&UserAccessToken{}))
	assert.True(t, db.Migrator().HasColumn(&UserAccessToken{}, "purpose"))
	assert.True(t, db.Migrator().HasIndex(&UserAccessToken{}, "idx_user_access_tokens_purpose"))
	assert.False(t, db.Migrator().HasIndex(&UserAccessToken{}, "uk_user_access_tokens_user_purpose"),
		"no composite unique index: it breaks MySQL / PostgreSQL upgrades")

	var released []UserAccessToken
	require.NoError(t, db.Where("name IN ?", []string{"released-a", "released-b"}).Order("id").Find(&released).Error)
	if upgrade {
		require.Len(t, released, 2, "existing personal tokens survive the upgrade")
		for i := range released {
			assert.Nil(t, released[i].Purpose, "a personal token has no purpose")
		}
	}

	// 个人 PAT 的 purpose 为 NULL，同用户可以有多把；专用 PAT 也能与它们共存。
	for _, hash := range []string{"personal-a", "personal-b"} {
		require.NoError(t, db.Create(&UserAccessToken{UserId: 7, Name: hash, TokenHash: hash, TokenHint: "onal"}).Error)
	}
	purpose, otherPurpose := EnterprisePATPurposeAdmin, "another_purpose"
	require.NoError(t, db.Create(&UserAccessToken{UserId: 7, Name: "dedicated", TokenHash: "dedi-1", TokenHint: "di-1", Purpose: &purpose}).Error)
	require.NoError(t, db.Create(&UserAccessToken{UserId: 7, Name: "other-purpose", TokenHash: "dedi-2", TokenHint: "di-2", Purpose: &otherPurpose}).Error)
	require.NoError(t, db.Create(&UserAccessToken{UserId: 8, Name: "other-user", TokenHash: "dedi-3", TokenHint: "di-3", Purpose: &purpose}).Error)
}

// TestEnterprisePATDuplicateGuardRollsBack 绕过行锁模拟另一个创建路径：在插入
// 专用 PAT 的回调里再塞一把同 (user_id, purpose) 的行，提交前的计数断言必须
// 回滚整个事务，而不是让两把有效 PAT 留下来。
func TestEnterprisePATDuplicateGuardRollsBack(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	previous := DB
	DB = db
	t.Cleanup(func() { DB = previous })
	require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}, &UserAccessToken{}))

	const cloudID = "abdef12345678901"
	systemToken, err := ProvisionWischoicer(cloudID, "dup-guard-owner", "duplicate-guard-password")
	require.NoError(t, err)
	identity := WischoicerIdentity{CloudID: cloudID, UserID: systemToken.UserId, TokenID: systemToken.Id}

	const hook = "test:enterprise_pat_duplicate"
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		row, ok := tx.Statement.Dest.(*UserAccessToken)
		if !ok || row.Purpose == nil {
			return
		}
		// 直接用 SQL 插入，绕过本回调；走 tx.Create 会和主插入共用 Statement。
		if err := tx.Exec("INSERT INTO user_access_tokens (user_id, name, token_hash, token_hint, purpose) VALUES (?, ?, ?, ?, ?)",
			row.UserId, "injected", "injected-hash", "ject", EnterprisePATPurposeAdmin).Error; err != nil {
			tx.AddError(err)
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Create().Remove(hook) })

	_, err = EnsureEnterprisePAT(identity, EnterprisePATPurposeAdmin)
	require.ErrorIs(t, err, ErrEnterprisePATDuplicate)
	var rows []UserAccessToken
	require.NoError(t, db.Where("user_id = ? AND purpose = ?", identity.UserID, EnterprisePATPurposeAdmin).Find(&rows).Error)
	assert.Empty(t, rows, "the guard rolls back the injected token too")
}

func TestEnterprisePATSchemaSQLite(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%v", upgrade), func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			testEnterprisePATSchema(t, db, upgrade)
		})
	}
}

func TestEnterprisePATSchemaMySQL(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("TEST_MYSQL_DSN is not configured")
	}
	admin, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	var version string
	require.NoError(t, admin.Raw("SELECT version()").Scan(&version).Error)
	t.Logf("mysql version: %s", version)
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%v", upgrade), func(t *testing.T) {
			// 独立数据库而不是 db.Table(...)：GORM 会给带表名的会话生成带前缀的
			// 索引名，那样测不到生产索引名，重复迁移还会误删索引。
			name := fmt.Sprintf("newapi_pat_schema_%d", time.Now().UnixNano())
			require.NoError(t, admin.Exec("CREATE DATABASE "+name+" CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci").Error)
			base, _, _ := strings.Cut(dsn, "?")
			suffix := ""
			if _, query, ok := strings.Cut(dsn, "?"); ok {
				suffix = "?" + query
			}
			isolatedDSN := base[:strings.LastIndex(base, "/")+1] + name + suffix
			db, err := gorm.Open(mysql.Open(isolatedDSN), &gorm.Config{})
			require.NoError(t, err)
			conn, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			testEnterprisePATSchema(t, db, upgrade)
		})
	}
}

func TestEnterprisePATSchemaPostgreSQL(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN is not configured")
	}
	admin, err := gorm.Open(postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true}), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	var version string
	require.NoError(t, admin.Raw("SELECT version()").Scan(&version).Error)
	t.Logf("postgres version: %s", version)
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%v", upgrade), func(t *testing.T) {
			name := fmt.Sprintf("newapi_pat_schema_%d", time.Now().UnixNano())
			require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
			parsed, err := url.Parse(dsn)
			require.NoError(t, err)
			parsed.Path = "/" + name
			db, err := gorm.Open(postgres.New(postgres.Config{DSN: parsed.String(), PreferSimpleProtocol: true}), &gorm.Config{})
			require.NoError(t, err)
			conn, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, conn.Close()) })
			testEnterprisePATSchema(t, db, upgrade)
		})
	}
}
