package model

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/alicebob/miniredis/v2"
	"github.com/glebarez/sqlite"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestManagedIdentityOwnership(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
	const uid = "abdef12345678901"
	const name = "managed-isolation"
	const password = "original-long-password-kept"
	token, err := ProvisionWischoicer(uid, name, password, ManagedGroup, false)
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
	retry, err := ProvisionWischoicer(uid, name, password, ManagedGroup, false)
	require.NoError(t, err)
	assert.Equal(t, token.Id, retry.Id)
	_, err = ProvisionWischoicer("abdef12345678902", name, password, ManagedGroup, false)
	assert.ErrorIs(t, err, ErrIdentityConflict)
	_, err = ProvisionWischoicer(uid, name, "different-password", ManagedGroup, false)
	assert.ErrorIs(t, err, ErrIdentityConflict)
	require.NoError(t, DB.Model(&user).Update("role", common.RoleAdminUser).Error)
	_, err = ProvisionWischoicer(uid, name, password, ManagedGroup, false)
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
	token, err := ProvisionWischoicer(uid, name, "not-a-user-secret", ManagedGroup, false)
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
	token, err := ProvisionWischoicer(cloud, "managed-update", "original-password", ManagedGroup, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id=?", cloud).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, token.Id)
		DB.Unscoped().Delete(&User{}, token.UserId)
	})
	id := WischoicerIdentity{CloudID: cloud, TokenID: token.Id, UserID: token.UserId}
	wrong := id
	wrong.TokenID++
	require.Error(t, wrong.UpdateCredentials("", true, false))
	require.Error(t, id.UpdateCredentials("short", false, false))
	require.NoError(t, id.UpdateCredentials("changed-password", false, false))
	u, _, err := id.Resolve(DB)
	require.NoError(t, err)
	require.True(t, common.ValidatePasswordAndHash("changed-password", u.Password))
	require.NoError(t, id.UpdateCredentials("", true, false))
	require.NoError(t, id.UpdateCredentials("", true, false))
	require.Error(t, id.UpdateCredentials("another-password", false, false))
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
// upgrade=true 用例在 MySQL 8.0.46 上失败，原因不在 purpose 列：对已有无名
// uniqueIndex 的旧表，GORM AutoMigrate 会执行 DROP FOREIGN KEY
// 'uni_<table>_<column>' 报 1091；仓内既有的 TestMigrateTokenKeyUniquenessMySQL
// 在同一实例以同类错误失败。仓内测试与生产使用 PostgreSQL 16，该用例与
// TestEnterprisePATStartupMigration 的 postgres 分支覆盖 PG 旧库升级。
func testEnterprisePATSchema(t *testing.T, db *gorm.DB, upgrade bool) {
	t.Helper()
	if upgrade {
		require.NoError(t, db.AutoMigrate(&releasedUserAccessToken{}))
		for _, hash := range []string{"released-a", "released-b"} {
			require.NoError(t, db.Create(&releasedUserAccessToken{UserId: 7, Name: hash, TokenHash: hash, TokenHint: "ease"}).Error)
		}
	}
	// 走仓内显式迁移，而不是 AutoMigrate(&UserAccessToken{})：后者在已有无名
	// uniqueIndex 的旧表上会让 GORM 尝试 DROP 推断出的 uni_<table>_<column> 外键。
	// 连跑两次对应「重复启动迁移幂等」。
	for range 2 {
		require.NoError(t, migrateEnterprisePATPurpose(db), "startup migration must be idempotent")
	}
	assert.True(t, db.Migrator().HasColumn(&UserAccessToken{}, "purpose"))
	assert.True(t, db.Migrator().HasIndex(&UserAccessToken{}, "idx_user_access_tokens_purpose"))
	assert.False(t, db.Migrator().HasIndex(&UserAccessToken{}, "uk_user_access_tokens_user_purpose"),
		"no composite unique index: it breaks MySQL upgrades")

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
	systemToken, err := ProvisionWischoicer(cloudID, "dup-guard-owner", "duplicate-guard-password", ManagedGroup, false)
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

// TestEnterprisePATStartupMigration 走完整的 migrateDB() 启动迁移（显式 purpose
// 迁移 + 全表 AutoMigrate），验证新库与旧库都不触发 GORM 对旧表无名 uniqueIndex
// 的推断外键删除，且旧数据保留。SQLite 用独立的临时文件库，MySQL / PostgreSQL 用
// TEST_MYSQL_DSN / TEST_POSTGRES_DSN 指向实例里的隔离库。
func TestEnterprisePATStartupMigration(t *testing.T) {
	for _, tc := range []struct {
		kind, env string
		typ       common.DatabaseType
	}{
		{"sqlite", "", common.DatabaseTypeSQLite},
		{"mysql", "TEST_MYSQL_DSN", common.DatabaseTypeMySQL},
		{"postgres", "TEST_POSTGRES_DSN", common.DatabaseTypePostgreSQL},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(tc.env))
			if tc.env != "" && dsn == "" {
				t.Skip(tc.env + " is not configured")
			}
			for _, upgrade := range []bool{false, true} {
				t.Run(fmt.Sprintf("upgrade=%v", upgrade), func(t *testing.T) {
					db := enterprisePATMigrationDB(t, tc.kind, dsn)
					previousDB, previousMain := DB, common.MainDatabaseType()
					DB = db
					common.SetDatabaseTypes(tc.typ, tc.typ)
					t.Cleanup(func() { DB = previousDB; common.SetDatabaseTypes(previousMain, previousMain) })
					if upgrade {
						require.NoError(t, db.AutoMigrate(&releasedUserAccessToken{}))
						require.NoError(t, db.Create(&releasedUserAccessToken{UserId: 7, Name: "legacy", TokenHash: "legacy-hash", TokenHint: "hint"}).Error)
					}
					// 一次完整启动迁移。连跑两次 migrateDB() 会撞上基线既有的
					// MySQL uni_tokens_key 重复迁移缺陷（1091），与本 PR 无关；
					// 本 PR 迁移自身的重复执行幂等由 testEnterprisePATSchema
					// 连跑两次 migrateEnterprisePATPurpose 覆盖。
					require.NoError(t, migrateDB())
					assert.True(t, db.Migrator().HasColumn(&UserAccessToken{}, "purpose"))
					assert.True(t, db.Migrator().HasIndex(&UserAccessToken{}, enterprisePATPurposeIndex))
					if upgrade {
						var legacy UserAccessToken
						require.NoError(t, db.Where("token_hash = ?", "legacy-hash").First(&legacy).Error)
						assert.Nil(t, legacy.Purpose, "legacy rows get NULL purpose")
					}
				})
			}
		})
	}
}

// enterprisePATMigrationDB 开一个一次性隔离库，供启动迁移测试连跑两次使用。
func enterprisePATMigrationDB(t *testing.T, kind, dsn string) *gorm.DB {
	t.Helper()
	if kind == "sqlite" {
		path := filepath.Join(t.TempDir(), "startup.db")
		db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
		require.NoError(t, err)
		return db
	}
	name := fmt.Sprintf("newapi_pat_startup_%d", time.Now().UnixNano())
	var admin, isolated *gorm.DB
	var err error
	if kind == "mysql" {
		admin, err = gorm.Open(mysql.Open(dsn), &gorm.Config{})
		require.NoError(t, err)
		require.NoError(t, admin.Exec("CREATE DATABASE "+name+" CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci").Error)
		base, _, _ := strings.Cut(dsn, "?")
		suffix := ""
		if _, query, ok := strings.Cut(dsn, "?"); ok {
			suffix = "?" + query
		}
		isolated, err = gorm.Open(mysql.Open(base[:strings.LastIndex(base, "/")+1]+name+suffix), &gorm.Config{})
	} else {
		admin, err = gorm.Open(postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true}), &gorm.Config{})
		require.NoError(t, err)
		require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
		parsed, err := url.Parse(dsn)
		require.NoError(t, err)
		parsed.Path = "/" + name
		isolated, err = gorm.Open(postgres.New(postgres.Config{DSN: parsed.String(), PreferSimpleProtocol: true}), &gorm.Config{})
	}
	require.NoError(t, err)
	adminSQL, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = adminSQL.Close() })
	conn, err := isolated.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return isolated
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

// TestEnterprisePATConcurrentDeleteVsRevoke 在行锁库上让控制台删除与内部撤销
// 并发。删除事务持锁期间发起撤销，断言撤销最终只报告真实删掉的行。
// 本用例覆盖两路径真并发时不留悬空审计与返回值。
// TestEnterprisePATRevokeLocksTokenRows 在行锁库上断言读取 existing 的 SELECT
// 带 FOR UPDATE。这是并发锁缺口的确定性守卫，不依赖 goroutine 调度时序。
func TestEnterprisePATRevokeLocksTokenRows(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("TEST_MYSQL_DSN is not configured")
	}
	db := enterprisePATMigrationDB(t, "mysql", dsn)
	previousDB, previousMain := DB, common.MainDatabaseType()
	DB = db
	common.SetDatabaseTypes(common.DatabaseTypeMySQL, common.DatabaseTypeSQLite)
	t.Cleanup(func() { DB = previousDB; common.SetDatabaseTypes(previousMain, previousMain) })
	require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}, &UserAccessToken{}))
	const cloudID = "abdef12345678901"
	systemToken, err := ProvisionWischoicer(cloudID, "sql-lock-owner", "sql-lock-password", ManagedGroup, false)
	require.NoError(t, err)
	identity := WischoicerIdentity{CloudID: cloudID, UserID: systemToken.UserId, TokenID: systemToken.Id}

	recorder := &migrationSQLRecorder{}
	_, err = EnsureEnterprisePAT(identity, EnterprisePATPurposeAdmin)
	require.NoError(t, err)
	recorder.reset()
	recording := db.Session(&gorm.Session{Logger: recorder})
	previousRecording := DB
	DB = recording
	_, err = RevokeEnterprisePAT(identity, EnterprisePATPurposeAdmin)
	DB = previousRecording
	require.NoError(t, err)

	var lockedSelect string
	for _, statement := range recorder.statements {
		normalized := strings.ToUpper(statement)
		if strings.Contains(normalized, "FROM `USER_ACCESS_TOKENS`") && strings.Contains(normalized, "PURPOSE") && strings.Contains(normalized, "FOR UPDATE") {
			lockedSelect = statement
		}
	}
	assert.NotEmpty(t, lockedSelect, "the existing-token lookup must take FOR UPDATE: %v", recorder.statements)
}

func TestEnterprisePATConcurrentDeleteVsRevoke(t *testing.T) {
	for _, tc := range []struct {
		kind, env string
		typ       common.DatabaseType
	}{
		{"mysql", "TEST_MYSQL_DSN", common.DatabaseTypeMySQL},
		{"postgres", "TEST_POSTGRES_DSN", common.DatabaseTypePostgreSQL},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			dsn := strings.TrimSpace(os.Getenv(tc.env))
			if dsn == "" {
				t.Skip(tc.env + " is not configured")
			}
			var db *gorm.DB
			if tc.kind == "mysql" {
				admin, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
				require.NoError(t, err)
				name := fmt.Sprintf("newapi_pat_lock_%d", time.Now().UnixNano())
				require.NoError(t, admin.Exec("CREATE DATABASE "+name+" CHARACTER SET utf8mb4 COLLATE utf8mb4_unicode_ci").Error)
				base, _, _ := strings.Cut(dsn, "?")
				suffix := ""
				if _, query, ok := strings.Cut(dsn, "?"); ok {
					suffix = "?" + query
				}
				db, err = gorm.Open(mysql.Open(base[:strings.LastIndex(base, "/")+1]+name+suffix), &gorm.Config{})
				require.NoError(t, err)
				sqlDB, err := admin.DB()
				require.NoError(t, err)
				t.Cleanup(func() { _ = sqlDB.Close() })
			} else {
				admin, err := gorm.Open(postgres.New(postgres.Config{DSN: dsn, PreferSimpleProtocol: true}), &gorm.Config{})
				require.NoError(t, err)
				name := fmt.Sprintf("newapi_pat_lock_%d", time.Now().UnixNano())
				require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
				parsed, err := url.Parse(dsn)
				require.NoError(t, err)
				parsed.Path = "/" + name
				db, err = gorm.Open(postgres.New(postgres.Config{DSN: parsed.String(), PreferSimpleProtocol: true}), &gorm.Config{})
				require.NoError(t, err)
				sqlDB, err := admin.DB()
				require.NoError(t, err)
				t.Cleanup(func() { _ = sqlDB.Close() })
			}
			conn, err := db.DB()
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			previousDB, previousMain := DB, common.MainDatabaseType()
			DB = db
			common.SetDatabaseTypes(tc.typ, tc.typ)
			t.Cleanup(func() { DB = previousDB; common.SetDatabaseTypes(previousMain, previousMain) })
			require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}, &UserAccessToken{}))

			const cloudID = "abdef12345678901"
			systemToken, err := ProvisionWischoicer(cloudID, "lock-race-owner", "lock-race-password", ManagedGroup, false)
			require.NoError(t, err)
			identity := WischoicerIdentity{CloudID: cloudID, UserID: systemToken.UserId, TokenID: systemToken.Id}
			created, err := EnsureEnterprisePAT(identity, EnterprisePATPurposeAdmin)
			require.NoError(t, err)
			require.True(t, created.Created)

			// 确定性同步，不用 sleep：删除事务持锁后等「撤销已经开始读 existing」
			// 的信号再提交。有 FOR UPDATE 时撤销会阻塞在锁上（信号由尝试读取发出，
			// 删除随后提交，撤销读到 0 行）；没有则读到旧行并报告 revoked_count=1。
			locked := make(chan struct{})
			revokeAttempted := make(chan struct{})
			var once sync.Once
			const deleteHook = "test:enterprise_pat_delete_locked"
			const queryHook = "test:enterprise_pat_revoke_query"
			require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register(deleteHook, func(tx *gorm.DB) {
				if tx.Statement.Table == "user_access_tokens" {
					close(locked)
					<-revokeAttempted
				}
			}))
			require.NoError(t, db.Callback().Query().Before("gorm:query").Register(queryHook, func(tx *gorm.DB) {
				if tx.Statement.Table == "user_access_tokens" {
					once.Do(func() { close(revokeAttempted) })
				}
			}))
			t.Cleanup(func() {
				_ = db.Callback().Delete().Remove(deleteHook)
				_ = db.Callback().Query().Remove(queryHook)
			})

			var wg sync.WaitGroup
			deleted := make(chan error, 1)
			revoked := make(chan []UserAccessToken, 1)
			revokeErr := make(chan error, 1)
			wg.Go(func() {
				_, err := DeleteUserAccessToken(identity.UserID, created.Token.Id)
				deleted <- err
			})
			<-locked
			wg.Go(func() {
				rows, err := RevokeEnterprisePAT(identity, EnterprisePATPurposeAdmin)
				revokeErr <- err
				revoked <- rows
			})
			wg.Wait()
			require.NoError(t, <-deleted)
			require.NoError(t, <-revokeErr)
			assert.Empty(t, <-revoked, "the token was already deleted, so revoke reports nothing")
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

// TestIsSQLiteBusyOrLockedErrorUnwrapsProtectedErrors 覆盖生产 sqliteDialector
// 对 BUSY 错误的包装：runWischoicerTx 必须能识别并重试，否则超时后直接 500。
func TestIsSQLiteBusyOrLockedErrorUnwrapsProtectedErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"bare busy", fmt.Errorf("database is locked (SQLITE_BUSY)"), true},
		{"protected busy", protectDatabaseError(fmt.Errorf("database is locked (SQLITE_BUSY)")), true},
		{"protected other", protectDatabaseError(fmt.Errorf("constraint failed: UNIQUE")), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isSQLiteBusyOrLockedError(tc.err))
		})
	}
}

// TestValidCloudID 固化 #106 的键口径：旧 16 位十六进制键与统一账号复合键均可解析。
func TestValidCloudID(t *testing.T) {
	for _, tc := range []struct {
		cloudID string
		want    bool
	}{
		{"0123456789abcdef", true},
		{"u:0123456789abcdef", true},
		{"e:0123456789abcdef", true},
		{"p:ws:0123456789abcdef", true},
		{"p:entws1:0123456789abcdef", true},
		{"", false},
		{"0123456789abcde", false},
		{"0123456789abcdef0", false},
		{"0123456789ABCDEF", false},
		{"x:0123456789abcdef", false},
		{"u:", false},
		{"p:WS:0123456789abcdef", false},
		{"p:wstoolong:0123456789abcdef", false},
		{"u:0123456789abcdeg", false},
	} {
		assert.Equal(t, tc.want, ValidCloudID(tc.cloudID), tc.cloudID)
	}
}

// TestCompositeCloudIDWithMappedGroup 验证复合键开户、期望分组落库与幂等重试。
func TestCompositeCloudIDWithMappedGroup(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
	const cloudID = "p:ws:0123456789abcdef"
	const productGroup = "wspro"
	token, err := ProvisionWischoicer(cloudID, "composite-owner", "composite-password", productGroup, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id = ?", cloudID).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, token.Id)
		DB.Unscoped().Delete(&User{}, token.UserId)
	})
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloudID).First(&identity).Error)
	assert.Equal(t, productGroup, identity.UserGroup)
	var user User
	require.NoError(t, DB.First(&user, token.UserId).Error)
	assert.Equal(t, productGroup, user.Group)
	_, resolvedToken, err := (&WischoicerIdentity{CloudID: cloudID, UserID: token.UserId, TokenID: token.Id}).Resolve(DB)
	require.NoError(t, err)
	assert.Equal(t, token.Id, resolvedToken.Id)
	retry, err := ProvisionWischoicer(cloudID, "composite-owner", "composite-password", productGroup, false)
	require.NoError(t, err)
	assert.Equal(t, token.Id, retry.Id)
	// 用户实际分组偏离映射期望分组时拒绝解析
	require.NoError(t, DB.Model(&User{}).Where("id = ?", token.UserId).Update("group", "default").Error)
	_, _, err = (&WischoicerIdentity{CloudID: cloudID, UserID: token.UserId, TokenID: token.Id}).Resolve(DB)
	assert.ErrorIs(t, err, ErrIdentityConflict)
}

// TestPreHashedProvision 预哈希 BCrypt 直接落库且原明文登录可验证成功（#106）。
func TestPreHashedProvision(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
	const cloudID = "u:fedcba9876543210"
	const username = "prehashed-owner"
	const password = "prehashed-secret"
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	require.NoError(t, err)
	credential := string(hash)
	token, err := ProvisionWischoicer(cloudID, username, credential, "", true)
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id = ?", cloudID).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, token.Id)
		DB.Unscoped().Delete(&User{}, token.UserId)
	})
	var user User
	require.NoError(t, DB.First(&user, token.UserId).Error)
	assert.Equal(t, credential, user.Password, "pre-hashed credential must be stored verbatim")
	assert.True(t, common.ValidatePasswordAndHash(password, user.Password), "original plaintext must authenticate")
	assert.Equal(t, ManagedGroup, user.Group, "empty user_group falls back to the historical managed group")
	retry, err := ProvisionWischoicer(cloudID, username, credential, "", true)
	require.NoError(t, err)
	assert.Equal(t, token.Id, retry.Id, "same hash is idempotent")
	again, err := ProvisionWischoicer(cloudID, username, password, "", false)
	require.NoError(t, err)
	assert.Equal(t, token.Id, again.Id, "same plaintext is idempotent against the stored hash")
	otherHash, err := bcrypt.GenerateFromPassword([]byte("another-password-1"), bcrypt.DefaultCost)
	require.NoError(t, err)
	_, err = ProvisionWischoicer(cloudID, username, string(otherHash), "", true)
	assert.ErrorIs(t, err, ErrIdentityConflict, "a different hash is a credential conflict")
	// 带 BCrypt 前缀但形态不完整的值是调用方错误，不能落成明文口令
	_, err = ProvisionWischoicer("e:1111111111111111", "shape-check-user", credential[:59], "", true)
	assert.ErrorIs(t, err, ErrInvalidIdentity)
}

// TestPreHashedPasswordSync 改密入口接受预哈希并按哈希幂等。
func TestPreHashedPasswordSync(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}, &UserAccessToken{}))
	const cloud = "e:2222333344445555"
	const password = "initial-secret"
	token, err := ProvisionWischoicer(cloud, "prehashed-sync", password, ManagedGroup, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id = ?", cloud).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, token.Id)
		DB.Unscoped().Delete(&User{}, token.UserId)
	})
	id := WischoicerIdentity{CloudID: cloud, TokenID: token.Id, UserID: token.UserId}
	newHash, err := bcrypt.GenerateFromPassword([]byte("rotated-secret-1"), bcrypt.DefaultCost)
	require.NoError(t, err)
	require.NoError(t, id.UpdateCredentials(string(newHash), false, true))
	var user User
	require.NoError(t, DB.First(&user, token.UserId).Error)
	assert.Equal(t, string(newHash), user.Password, "pre-hashed password must be stored verbatim")
	assert.True(t, common.ValidatePasswordAndHash("rotated-"+"secret-"+"1", user.Password))
	assert.False(t, common.ValidatePasswordAndHash(password, user.Password), "the old plaintext must stop authenticating")
	version := user.AuthVersion
	require.NoError(t, id.UpdateCredentials(string(newHash), false, true))
	require.NoError(t, DB.First(&user, token.UserId).Error)
	assert.Equal(t, string(newHash), user.Password)
	assert.Equal(t, version, user.AuthVersion, "idempotent resync must not bump auth version")
}

// releasedWischoicerIdentity 是扩长前的 wischoicer_identities 表结构，用来
// 验证旧库升级后数据保留、迁移幂等。
type releasedWischoicerIdentity struct {
	CloudID   string `json:"cloud_id" gorm:"type:varchar(16);primaryKey"`
	UserID    int    `json:"user_id" gorm:"not null;uniqueIndex"`
	TokenID   int    `json:"token_id" gorm:"not null;uniqueIndex"`
	CreatedAt int64  `json:"-"`
	RevokedAt int64  `json:"-" gorm:"not null;default:0"`
}

func (releasedWischoicerIdentity) TableName() string { return "wischoicer_identities" }

func testWischoicerIdentityMigration(t *testing.T, db *gorm.DB, upgrade bool) {
	t.Helper()
	const legacyCloudID = "1234567890abcdef"
	const legacyPassword = "legacy-managed-password"
	legacyHash, err := bcrypt.GenerateFromPassword([]byte(legacyPassword), bcrypt.DefaultCost)
	require.NoError(t, err)
	if upgrade {
		require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &releasedWischoicerIdentity{}))
		require.NoError(t, db.Create(&User{Id: 1, Username: "legacy-managed-user", Group: ManagedGroup, Password: string(legacyHash), Role: common.RoleCommonUser, Status: common.UserStatusEnabled}).Error)
		require.NoError(t, db.Create(&Token{Id: 11, UserId: 1, Key: "legacy-system-key", Status: common.TokenStatusEnabled, Hidden: true, ExpiredTime: -1}).Error)
		require.NoError(t, db.Create(&releasedWischoicerIdentity{CloudID: legacyCloudID, UserID: 1, TokenID: 11}).Error)
	} else {
		require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
		require.NoError(t, db.Create(&WischoicerIdentity{CloudID: legacyCloudID, UserID: 1, TokenID: 11}).Error)
	}
	// 连跑两次对应「重复启动迁移幂等」。
	for range 2 {
		require.NoError(t, migrateWischoicerIdentityCompat(db), "startup migration must be idempotent")
	}
	assert.True(t, db.Migrator().HasColumn(&WischoicerIdentity{}, "UserGroup"))
	var row WischoicerIdentity
	require.NoError(t, db.Where("cloud_id = ?", legacyCloudID).First(&row).Error)
	assert.Equal(t, QuotaWriteInherit, row.QuotaWriteMode)
	assert.Equal(t, ManagedGroup, row.UserGroup, "legacy row is backfilled with the historical managed group")
	if upgrade {
		// I7：已上线托管账户迁移后分组与凭据不变，可正常 Resolve 并用原明文登录。
		user, token, err := (&WischoicerIdentity{CloudID: legacyCloudID, UserID: 1, TokenID: 11}).Resolve(db)
		require.NoError(t, err)
		assert.Equal(t, ManagedGroup, user.Group)
		assert.Equal(t, string(legacyHash), user.Password)
		assert.True(t, common.ValidatePasswordAndHash(legacyPassword, user.Password))
		assert.Equal(t, 11, token.Id)
	}
	// 复合键可完整写入；旧 varchar(16) 会截断或拒绝。
	require.NoError(t, db.Create(&WischoicerIdentity{CloudID: "p:ws:fedcba9876543210", UserID: 2, TokenID: 22, UserGroup: "wspro"}).Error)
	if upgrade {
		for _, columnType := range func() []gorm.ColumnType {
			columnTypes, err := db.Migrator().ColumnTypes(&WischoicerIdentity{})
			require.NoError(t, err)
			return columnTypes
		}() {
			if columnType.Name() != "cloud_id" {
				continue
			}
			if length, ok := columnType.Length(); ok && length > 0 {
				assert.GreaterOrEqual(t, length, int64(wischoicerCloudIDLength), "cloud_id declared width must be widened")
			}
		}
	}
	invalidateManagedGroupsCache()
}

func TestMigrateWischoicerIdentityCompatSQLite(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%v", upgrade), func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			testWischoicerIdentityMigration(t, db, upgrade)
		})
	}
}

func TestMigrateWischoicerIdentityCompatMySQL(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_MYSQL_DSN"))
	if dsn == "" {
		t.Skip("TEST_MYSQL_DSN is not configured")
	}
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%v", upgrade), func(t *testing.T) {
			testWischoicerIdentityMigration(t, enterprisePATMigrationDB(t, "mysql", dsn), upgrade)
		})
	}
}

func TestMigrateWischoicerIdentityCompatPostgreSQL(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN is not configured")
	}
	for _, upgrade := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgrade=%v", upgrade), func(t *testing.T) {
			testWischoicerIdentityMigration(t, enterprisePATMigrationDB(t, "postgres", dsn), upgrade)
		})
	}
}

// TestManagedProvisionIdempotencyDoesNotDuplicateAccountsOrTokens 钉住 I7：
// 同一 cloud_id 的幂等重试不增加用户数或令牌数。
func TestManagedProvisionIdempotencyDoesNotDuplicateAccountsOrTokens(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
	const cloudID = "u:3333444455556666"
	const name = "idempotent-owner"
	first, err := ProvisionWischoicer(cloudID, name, "idempotent-password", "default", false)
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id = ?", cloudID).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, first.Id)
		DB.Unscoped().Delete(&User{}, first.UserId)
	})
	var usersBefore, tokensBefore int64
	require.NoError(t, DB.Model(&User{}).Where("username = ?", name).Count(&usersBefore).Error)
	require.NoError(t, DB.Model(&Token{}).Where("user_id = ?", first.UserId).Count(&tokensBefore).Error)
	second, err := ProvisionWischoicer(cloudID, name, "idempotent-password", "default", false)
	require.NoError(t, err)
	assert.Equal(t, first.Id, second.Id)
	assert.Equal(t, first.UserId, second.UserId)
	var usersAfter, tokensAfter int64
	require.NoError(t, DB.Model(&User{}).Where("username = ?", name).Count(&usersAfter).Error)
	require.NoError(t, DB.Model(&Token{}).Where("user_id = ?", first.UserId).Count(&tokensAfter).Error)
	assert.Equal(t, usersBefore, usersAfter, "idempotent retry must not create a second account")
	assert.Equal(t, tokensBefore, tokensAfter, "idempotent retry must not create a second token")
}

// TestProvisionIdempotencyRejectsGroupChange 钉住 I1：同一 cloud_id 换分组
// 重试必须返回冲突，不能静默沿用旧分组。
func TestProvisionIdempotencyRejectsGroupChange(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
	const cloudID = "p:ws:7777888899990000"
	token, err := ProvisionWischoicer(cloudID, "group-conflict-owner", "group-conflict-password", "wspro", false)
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id = ?", cloudID).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, token.Id)
		DB.Unscoped().Delete(&User{}, token.UserId)
	})
	for _, group := range []string{"default", "", ManagedGroup} {
		_, err := ProvisionWischoicer(cloudID, "group-conflict-owner", "group-conflict-password", group, false)
		assert.ErrorIs(t, err, ErrIdentityConflict, "group %q must conflict", group)
	}
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloudID).First(&identity).Error)
	assert.Equal(t, "wspro", identity.UserGroup)
}

// TestPreHashedCostBounds 钉住 I2：只有 [MinPreHashedBcryptCost, MaxPreHashedBcryptCost]
// 的 BCrypt 哈希可作为预哈希凭据；低/高 cost 与畸形形态一律拒绝。
func TestPreHashedCostBounds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cost      int
		prehashed bool
		wantOK    bool
	}{
		{"min accepted", common.MinPreHashedBcryptCost, true, true},
		{"default accepted", bcrypt.DefaultCost, true, true},
		{"max accepted", common.MaxPreHashedBcryptCost, true, true},
		{"below min rejected", common.MinPreHashedBcryptCost - 1, true, false},
		{"above max rejected", common.MaxPreHashedBcryptCost + 1, true, false},
		{"bcrypt max 31 rejected", bcrypt.MaxCost, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			credential := fmt.Sprintf("$2b$%02d$%s", tc.cost, strings.Repeat("a", 53))
			err := resolveInternalCredential(credential, tc.prehashed)
			if tc.wantOK {
				require.NoError(t, err)
				assert.Equal(t, tc.cost, common.PreHashedBcryptCost(credential))
			} else {
				assert.ErrorIs(t, err, ErrInvalidIdentity)
			}
		})
	}
}

// TestExplicitPrehashFlagControlsStorage 钉住 I3a：凭据类型由显式字段声明，
// 完整 BCrypt 形态的明文在 flag=false 时按明文重新哈希，flag=true 接受预哈希。
func TestExplicitPrehashFlagControlsStorage(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
	hash, err := bcrypt.GenerateFromPassword([]byte("{{SECRET_8f2m4x7k}}"), bcrypt.DefaultCost)
	require.NoError(t, err)
	credential := string(hash) // 作为明文口令提交的完整 BCrypt 形态字符串
	plaintextToken, err := ProvisionWischoicer("u:7777000011112222", "explicit-plain", credential, "default", false)
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id IN ?", []string{"u:7777000011112222", "u:8888000011112222"}).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, plaintextToken.Id)
		DB.Unscoped().Delete(&User{}, plaintextToken.UserId)
	})
	var plainUser User
	require.NoError(t, DB.First(&plainUser, plaintextToken.UserId).Error)
	assert.NotEqual(t, credential, plainUser.Password, "flag=false must re-hash even a BCrypt-shaped plaintext")
	assert.True(t, common.ValidatePasswordAndHash(credential, plainUser.Password))
	prehashedToken, err := ProvisionWischoicer("u:8888000011112222", "explicit-prehashed", credential, "default", true)
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Unscoped().Delete(&Token{}, prehashedToken.Id)
		DB.Unscoped().Delete(&User{}, prehashedToken.UserId)
	})
	var prehashedUser User
	require.NoError(t, DB.First(&prehashedUser, prehashedToken.UserId).Error)
	assert.Equal(t, credential, prehashedUser.Password, "flag=true stores the hash verbatim")
	assert.True(t, common.ValidatePasswordAndHash("{{SECRET_8f2m4x7k}}", prehashedUser.Password))
	// flag=true 但缺前缀或越界 cost 一律拒绝
	_, err = ProvisionWischoicer("p:ws:9999000011112222", "explicit-bad", "not-a-hash", "default", true)
	assert.ErrorIs(t, err, ErrInvalidIdentity)
}

// TestManagedGroupsDoesNotCacheLoadFailure 钉住 B2：读库失败不缓存失败结果，
// 恢复后下一次调用立即看到新分组。
func TestManagedGroupsDoesNotCacheLoadFailure(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&WischoicerIdentity{}))
	require.NoError(t, db.Create(&WischoicerIdentity{CloudID: "p:ws:abcdef0123456789", UserID: 1, TokenID: 11, UserGroup: "wspro"}).Error)
	previousDB := DB
	DB = db
	invalidateManagedGroupsCache()
	t.Cleanup(func() { DB = previousDB; invalidateManagedGroupsCache() })

	// 让后续查询失败：删除表后 ManagedGroups 的 Pluck 报错。
	require.NoError(t, db.Migrator().DropTable(&WischoicerIdentity{}))
	failed := ManagedGroups()
	assert.Equal(t, map[string]struct{}{ManagedGroup: {}}, failed, "load failure must not expose managed groups")

	// 表恢复后（相当于瞬时故障解决），不沿用失败缓存，立即得到 wspro。
	require.NoError(t, db.AutoMigrate(&WischoicerIdentity{}))
	require.NoError(t, db.Create(&WischoicerIdentity{CloudID: "p:ws:abcdef0123456789", UserID: 1, TokenID: 11, UserGroup: "wspro"}).Error)
	assert.Contains(t, ManagedGroups(), "wspro", "a failed load must not be cached for the TTL")
}

// TestWischoicerNaturalPersonIDFromCloudID 钉住 #123 复审 B2 的身份域解析：
// 只有统一账号自然人形态可作 owner.id——u:<16hex> 剥前缀、旧 16 位纯 hex 兼容；
// 企业 e:、产品 p:、非法形态一律不解析（绝不回退本地钱包 ID）。
func TestWischoicerNaturalPersonIDFromCloudID(t *testing.T) {
	cases := []struct {
		name    string
		cloudID string
		want    string
		wantOK  bool
	}{
		{"composite natural person u:", "u:7777777777777777", "7777777777777777", true},
		{"legacy 16 hex", "0123456789abcdef", "0123456789abcdef", true},
		{"enterprise key rejected", "e:3333333333333333", "", false},
		{"product composite key rejected", "p:token:5555555555555555", "", false},
		{"u: with wrong length rejected", "u:7777", "", false},
		{"u: with uppercase hex rejected", "u:777777777777777A", "", false},
		{"uppercase legacy rejected", "0123456789ABCDEF", "", false},
		{"plain local id rejected", "42", "", false},
		{"empty rejected", "", "", false},
		{"spaces rejected", " u:7777777777777777", "", false},
	}
	for _, tc := range cases {
		got, ok := WischoicerNaturalPersonIDFromCloudID(tc.cloudID)
		assert.Equal(t, tc.wantOK, ok, "%s: ok", tc.name)
		assert.Equal(t, tc.want, got, "%s: id", tc.name)
	}
}

// TestResolveWischoicerNaturalPersonID 钉住 local user_id → 统一账号自然人 ID 的
// 解析：只查未撤销的 wischoicer_identities 绑定，无绑定/撤销/非自然人形态 fail-closed
// 返回 ErrWischoicerNaturalPersonMapping。
func TestResolveWischoicerNaturalPersonID(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&WischoicerIdentity{}))
	rows := []WischoicerIdentity{
		{CloudID: "u:7777777777777777", UserID: 9001, TokenID: 1},
		{CloudID: "0123456789abcdef", UserID: 9002, TokenID: 2},
		{CloudID: "e:3333333333333333", UserID: 9003, TokenID: 3},
		{CloudID: "p:token:5555555555555555", UserID: 9004, TokenID: 4},
		{CloudID: "u:4444444444444444", UserID: 9005, TokenID: 5, RevokedAt: 1700000000},
	}
	for i := range rows {
		require.NoError(t, DB.Create(&rows[i]).Error)
	}
	t.Cleanup(func() {
		for _, r := range rows {
			DB.Where("cloud_id = ?", r.CloudID).Delete(&WischoicerIdentity{})
		}
	})

	// u: 复合外部键 → 剥前缀得到自然人 ID。
	id, err := ResolveWischoicerNaturalPersonID(9001)
	require.NoError(t, err)
	assert.Equal(t, "7777777777777777", id)

	// 旧 16 位纯 hex cloud_id 兼容原样。
	id, err = ResolveWischoicerNaturalPersonID(9002)
	require.NoError(t, err)
	assert.Equal(t, "0123456789abcdef", id)

	// 无绑定 / 企业键 / 产品键 / 已撤销 / 非正用户：一律 fail-closed。
	for _, uid := range []int{9009, 9003, 9004, 9005, 0, -1} {
		_, err := ResolveWischoicerNaturalPersonID(uid)
		assert.ErrorIs(t, err, ErrWischoicerNaturalPersonMapping, "user %d must fail closed", uid)
	}
}

// ---------------------------------------------------------------------------
// WIS-1086（RFC v4）T10 原子主体转换：SQLite 单写者语义下的阶段机、幂等、
// pinned 边界与剥离原子性。三库（MySQL / PostgreSQL 行锁与并发时序）在
// wischoicer_identity_migration_integration_test.go 用真实引擎验证。
// ---------------------------------------------------------------------------

// migrationUserAccessToken 是迁移夹具专用的 user_access_tokens 形状：去掉
// TokenHash 的匿名 uniqueIndex。MySQL 的 AutoMigrate 对单列唯一索引会在
// reconcile 阶段按并不存在的 uni_ 约束名做 DROP（1091，仓内既有结论见
// migrateEnterprisePATPurpose 与 migration_dialector.go 注释）；迁移链路只需
// 要「按 user_id 删行」，索引形状无关。
type migrationUserAccessToken struct {
	ID        int    `json:"id" gorm:"primaryKey;column:id"`
	UserID    int    `json:"-" gorm:"index;column:user_id"`
	Name      string `json:"name" gorm:"type:varchar(64)"`
	TokenHash string `json:"token_ref" gorm:"type:varchar(64);index"`
	ExpiresAt int64  `json:"expires_at" gorm:"type:bigint;index"`
	CreatedAt int64  `json:"created_at" gorm:"type:bigint"`
}

func (migrationUserAccessToken) TableName() string { return "user_access_tokens" }

// migrationPasskeyCredential / migrationAuthFlow 同理：detach 对这两张表只按
// user_id 删行，把匿名 uniqueIndex 降级为普通索引以避开 uni_ 假名 DROP。
type migrationPasskeyCredential struct {
	ID              int     `json:"id" gorm:"primaryKey"`
	UserID          int     `json:"user_id" gorm:"index;not null"`
	RPID            *string `json:"rp_id" gorm:"column:rp_id;type:varchar(253)"`
	CredentialID    string  `json:"credential_id" gorm:"type:varchar(512);index;not null"`
	PublicKey       string  `json:"public_key" gorm:"type:text;not null"`
	AttestationType string  `json:"attestation_type" gorm:"type:varchar(255)"`
	AAGUID          string  `json:"aaguid" gorm:"type:varchar(512)"`
	SignCount       uint32  `json:"sign_count" gorm:"default:0"`
	CloneWarning    bool    `json:"clone_warning"`
	UserPresent     bool    `json:"user_present"`
	UserVerified    bool    `json:"user_verified"`
	BackupEligible  bool    `json:"backup_eligible"`
	BackupState     bool    `json:"backup_state"`
	Transports      string  `json:"transports" gorm:"type:text"`
}

func (migrationPasskeyCredential) TableName() string { return "passkey_credentials" }

type migrationAuthFlow struct {
	ID         int64      `json:"id" gorm:"primaryKey;column:id"`
	TokenHash  string     `json:"-" gorm:"type:char(64);not null;index"`
	Purpose    string     `json:"purpose" gorm:"type:varchar(32);not null;index:idx_auth_flow_purpose_expiry"`
	Provider   string     `json:"provider" gorm:"type:varchar(64)"`
	Intent     string     `json:"intent" gorm:"type:varchar(16)"`
	UserID     int        `json:"user_id" gorm:"index;column:user_id"`
	SessionID  string     `json:"session_id" gorm:"type:varchar(64);index;column:session_id"`
	Payload    string     `json:"-" gorm:"type:text"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at" gorm:"not null;index:idx_auth_flow_purpose_expiry"`
	ConsumedAt *time.Time `json:"consumed_at" gorm:"index"`
}

func (migrationAuthFlow) TableName() string { return "auth_flows" }

// ensureMigrationTables 补齐迁移链路触及的全部表：身份三元组、阶段行与
// detach 清理的凭据 / 会话表。users / tokens / 身份表已由共享夹具或集成
// setup 建好时跳过——对已建表重复 AutoMigrate 会让 MySQL 按并不存在的
// uni_ 约束名 DROP 唯一索引（1091，见 migrationUserAccessToken 注释）。
func ensureMigrationTables(t *testing.T) {
	t.Helper()
	// detach 清理触及的表逐个建：同一批 AutoMigrate 里既有新表又有旧表时，
	// GORM 的列 reconcile 会对新表刚建的唯一索引按 uni_ 假名做 DROP（1091）；
	// 逐表调用每个都是「全新建表、无 reconcile」，实测在 MySQL 上全部通过。
	for _, m := range []any{
		&migrationUserAccessToken{}, &UserOAuthBinding{}, &ExternalIdentityClaim{},
		&migrationPasskeyCredential{}, &TwoFABackupCode{}, &TwoFA{}, &UserSession{}, &migrationAuthFlow{},
	} {
		require.NoError(t, DB.AutoMigrate(m))
	}
	for _, m := range []any{&User{}, &Token{}, &WischoicerIdentity{}, &WischoicerIdentityTransition{}} {
		if !DB.Migrator().HasTable(m) {
			require.NoError(t, DB.AutoMigrate(m))
		}
	}
}

func provisionMigrationFixture(t *testing.T, cloud, name string) (*Token, *User) {
	t.Helper()
	ensureMigrationTables(t)
	token, err := ProvisionWischoicer(cloud, name, "migration-password", ManagedGroup, false)
	require.NoError(t, err)
	var user User
	require.NoError(t, DB.First(&user, token.UserId).Error)
	t.Cleanup(func() {
		DB.Where("cloud_id = ?", cloud).Delete(&WischoicerIdentity{})
		DB.Where("cloud_id = ?", cloud).Delete(&WischoicerIdentityTransition{})
		DB.Unscoped().Where("user_id = ?", token.UserId).Delete(&Token{})
		DB.Unscoped().Where("id = ?", token.UserId).Delete(&User{})
		DB.Unscoped().Where("user_id = ?", token.UserId).Delete(&UserSession{})
		DB.Unscoped().Where("user_id = ?", token.UserId).Delete(&UserAccessToken{})
	})
	return token, &user
}

func migrationSelfKey(t *testing.T, userID int, group string, mutate func(*Token)) Token {
	t.Helper()
	token := Token{UserId: userID, Key: fmt.Sprintf("sk-mig-%d-%s", time.Now().UnixNano(), group),
		Status: common.TokenStatusEnabled,
		Name:   "migration-fixture", UnlimitedQuota: true, ExpiredTime: -1, Group: group,
		CreatedTime: common.GetTimestamp(), AccessedTime: common.GetTimestamp()}
	if mutate != nil {
		mutate(&token)
	}
	require.NoError(t, DB.Create(&token).Error)
	t.Cleanup(func() { DB.Unscoped().Where("id = ?", token.Id).Delete(&Token{}) })
	return token
}

func nameForMigrationKey(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("%d", common.GetTimestamp())
}

func TestManagedIdentityMigrationPersonalThenEnterprise(t *testing.T) {
	const cloud = "aaa1234567890bbb"
	_, user := provisionMigrationFixture(t, cloud, "migration-lifecycle")

	// —— 首次个人转换：phase 与批准目标组不符必须拒绝（userGroup 空串 ≠ default）。
	versionBefore := user.AuthVersion
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)
	result, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000000", TransitionPhasePersonal, "")
	require.ErrorIs(t, err, ErrInvalidIdentity, "phase 与批准目标组不符必须拒绝")
	require.Nil(t, result)

	// 正确的个人转换载荷（tokenId 用身份行的系统 Key）。
	result, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000001", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err)
	require.True(t, result.IsChanged)
	require.Equal(t, TransitionPersonalTargetGroup, result.TargetGroup)
	require.Equal(t, ManagedGroup, result.PreviousGroup)
	require.Greater(t, result.AuthVersion, versionBefore, "实际改组必须升版")

	var afterUser User
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, TransitionPersonalTargetGroup, afterUser.Group)
	var afterIdentity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&afterIdentity).Error)
	require.Equal(t, TransitionPersonalTargetGroup, afterIdentity.UserGroup)
	var record WischoicerIdentityTransition
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&record).Error)
	require.Equal(t, TransitionPhasePersonal, record.Phase)
	require.Equal(t, "01800000-0000-7000-8000-000000000001", record.OperationID)
	require.Equal(t, result.AuthVersion, record.AuthVersion)

	// —— 同操作同载荷重放：isChanged=false，不重复升版，两表不变。
	replay, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000001", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err)
	require.False(t, replay.IsChanged)
	require.Equal(t, result.AuthVersion, replay.AuthVersion, "重放不得重复升版")

	// —— 不同操作不得覆盖已确认记录；同操作异参同样拒绝。
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000002", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrIdentityConflict)
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID+1,
		"01800000-0000-7000-8000-000000000001", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrIdentityNotFound, "三元组不符在身份行锁处 404")

	// —— GET：回显阶段、最近操作与实际两表分组。
	status, err := GetManagedIdentityMigration(cloud, identity.UserID, identity.TokenID)
	require.NoError(t, err)
	require.Equal(t, TransitionPhasePersonal, status.Phase)
	require.Equal(t, "01800000-0000-7000-8000-000000000001", status.OperationID)
	require.Equal(t, TransitionPersonalTargetGroup, status.TargetGroup)

	// —— PERSONAL 阶段原子推进到 ENTERPRISE：同事务剥离 + 两表企业组 + 一次升版。
	// 先造一把钉在当前分组（default）的自建 Key：企业分支不做 pinned 检查，剥离本身停用它。
	pinned := migrationSelfKey(t, identity.UserID, TransitionPersonalTargetGroup, nil)
	entVersionBefore := afterUser.AuthVersion
	ent, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000003", TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, err)
	require.True(t, ent.IsChanged)
	require.True(t, ent.EnterpriseDetach)
	require.Greater(t, ent.AuthVersion, entVersionBefore, "企业转换恰好再升一次版")
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, ManagedGroup, afterUser.Group)
	require.Equal(t, "ent_"+cloud, afterUser.Username, "剥离改名腾出自然人用户名")
	var pinnedAfter Token
	require.NoError(t, DB.First(&pinnedAfter, pinned.Id).Error, "剥离停用要回读数据库断言")
	require.Equal(t, common.TokenStatusDisabled, pinnedAfter.Status, "自建普通 Key 被剥离停用")
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&record).Error)
	require.Equal(t, TransitionPhaseEnterprise, record.Phase)

	// —— 企业终态后收到个人请求：无条件 409 STALE_PERSONAL_TRANSITION，
	// 包括曾成功旧操作的重放。
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000004", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrStalePersonalTransition)
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000001", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrStalePersonalTransition)

	// —— 企业同操作重放：幂等确认，不重复剥离、不重复升版。
	entropy := afterUser.AuthVersion
	entReplay, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000003", TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, err)
	require.False(t, entReplay.IsChanged)
	require.Equal(t, entropy, entReplay.AuthVersion)
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, entropy, afterUser.AuthVersion, "企业重放版本不变")
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000005", TransitionPhaseEnterprise, ManagedGroup)
	require.ErrorIs(t, err, ErrIdentityConflict, "不同企业操作不得覆盖终态")
}

func TestManagedIdentityMigrationValidationAndGuards(t *testing.T) {
	const cloud = "ccc1234567890ccc"
	provisionMigrationFixture(t, cloud, "migration-guards")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)

	// 只处理 T10 原始裸键：复合键一律 400。
	for _, bad := range []string{"u:" + cloud, "e:1111111111111111", "p:ws:" + cloud, "short", "ZZZ1234567890123"} {
		_, err := MigrateManagedIdentity(bad, identity.UserID, identity.TokenID,
			"01800000-0000-7000-8000-000000000010", TransitionPhasePersonal, TransitionPersonalTargetGroup)
		require.ErrorIs(t, err, ErrInvalidIdentity, "cloud %q must be rejected", bad)
	}
	// operation_id：空、超长、带空白、带控制符都拒绝。
	for _, badOp := range []string{"", strings.Repeat("x", 65), " padded", "ctrl\x01id"} {
		_, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
			badOp, TransitionPhasePersonal, TransitionPersonalTargetGroup)
		require.ErrorIs(t, err, ErrInvalidIdentity)
	}
	// 非法三元组：0 / 负数。
	_, err := MigrateManagedIdentity(cloud, 0, identity.TokenID,
		"01800000-0000-7000-8000-000000000010", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrInvalidIdentity)
	// 未知三元组 404；已撤销身份 409。
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID+77,
		"01800000-0000-7000-8000-000000000010", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrIdentityNotFound)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("cloud_id = ?", cloud).
		Update("revoked_at", common.GetTimestamp()).Error)
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000010", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrIdentityConflict)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("cloud_id = ?", cloud).
		Update("revoked_at", 0).Error)

	// 阶段行与两表不一致（人工改组）时重放拒绝：PERSONAL 记录 + 用户被外部改回。
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000011", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", identity.UserID).Update("group", "vip").Error)
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000011", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrIdentityConflict, "阶段与实际数据冲突必须拒绝")

	// GET 对无记录身份返回空阶段与实际分组；三元组不符 404。
	const fresh = "ddd1234567890ddd"
	_, freshUser := provisionMigrationFixture(t, fresh, "migration-get-fresh")
	status, err := GetManagedIdentityMigration(fresh, freshUser.Id, func() int {
		var row WischoicerIdentity
		require.NoError(t, DB.Where("cloud_id = ?", fresh).First(&row).Error)
		return row.TokenID
	}())
	require.NoError(t, err)
	require.Empty(t, status.Phase)
	require.Empty(t, status.OperationID)
	require.Equal(t, ManagedGroup, status.PreviousGroup)
	_, err = GetManagedIdentityMigration(fresh, freshUser.Id, 999999)
	require.ErrorIs(t, err, ErrIdentityNotFound)
}

// TestManagedIdentityMigrationPersonalStageGuards 钉住 RFC v4 P1-1 兜底行：PERSONAL
// 阶段只有「不同操作 ID 且三元组一致」的企业请求能原子推进——同操作 ID 换阶段是
// 同操作异参，阶段行仍绑定重绑前旧三元组、登记阶段被写成非法值都是阶段与实际
// 数据冲突，全部 409 且零写入。锁内复核遇到数据库读失败则原样上抛（调用方按
// 503 重放收敛），不得折叠成 409——调用方会把 409 当成终态冲突。
func TestManagedIdentityMigrationPersonalStageGuards(t *testing.T) {
	const cloud = "eee1234567890eef"
	provisionMigrationFixture(t, cloud, "mig-stage-guards")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)
	const personalOp = "01800000-0000-7000-8000-000000000060"
	_, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		personalOp, TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err)
	// 钉在当前分组的自建 Key：企业推进会经剥离停用它，零写入断言据此可观察。
	key := migrationSelfKey(t, identity.UserID, TransitionPersonalTargetGroup, nil)

	type stageState struct {
		user     User
		identity WischoicerIdentity
		record   WischoicerIdentityTransition
		key      Token
	}
	// 被拒请求前后相关各行逐字段相同，即零写入。
	snapshot := func() stageState {
		var state stageState
		require.NoError(t, DB.First(&state.user, identity.UserID).Error)
		require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&state.identity).Error)
		require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&state.record).Error)
		require.NoError(t, DB.First(&state.key, key.Id).Error)
		return state
	}
	personalState := snapshot()
	require.Equal(t, TransitionPhasePersonal, personalState.record.Phase)

	// 同操作 ID 换阶段：同操作异参，不得推进。
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		personalOp, TransitionPhaseEnterprise, ManagedGroup)
	require.ErrorIs(t, err, ErrIdentityConflict, "同操作 ID 换阶段不得推进")
	assert.Equal(t, personalState, snapshot(), "同操作异参必须零写入")

	// 重绑：身份行换绑到另一把系统 Key，阶段行仍绑定旧三元组——阶段与实际数据
	// 冲突，与 GET 同口径拒绝；恢复绑定后才能推进。
	rebound := migrationSelfKey(t, identity.UserID, "", func(token *Token) {
		token.Hidden = true
		token.Name = "mig-rebound-system"
	})
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("cloud_id = ?", cloud).
		Update("token_id", rebound.Id).Error)
	reboundState := snapshot()
	_, err = MigrateManagedIdentity(cloud, identity.UserID, rebound.Id,
		"01800000-0000-7000-8000-000000000061", TransitionPhaseEnterprise, ManagedGroup)
	require.ErrorIs(t, err, ErrIdentityConflict, "阶段行仍绑定重绑前旧三元组时不得推进")
	assert.Equal(t, reboundState, snapshot(), "阶段与实际数据冲突必须零写入")
	_, err = GetManagedIdentityMigration(cloud, identity.UserID, rebound.Id)
	require.ErrorIs(t, err, ErrIdentityConflict, "GET 与 PUT 同口径")
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("cloud_id = ?", cloud).
		Update("token_id", identity.TokenID).Error)

	// 登记阶段被写成非法值（人工改库 / 缺陷写入）：不得当成可确认的重放回 200。
	require.NoError(t, DB.Model(&WischoicerIdentityTransition{}).Where("cloud_id = ?", cloud).
		Update("phase", "BOGUS").Error)
	corruptedState := snapshot()
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		personalOp, TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrIdentityConflict, "登记阶段非法不得确认重放")
	assert.Equal(t, corruptedState, snapshot(), "登记阶段非法必须零写入")
	require.NoError(t, DB.Model(&WischoicerIdentityTransition{}).Where("cloud_id = ?", cloud).
		Update("phase", TransitionPhasePersonal).Error)

	// 不同操作 ID 且三元组一致：照常原子推进。
	ent, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000062", TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, err)
	require.True(t, ent.EnterpriseDetach)

	// 锁内复核遇到数据库读失败：原样上抛，不得折叠成 409。
	const callbackName = "test:migration-system-key-read-failure"
	enterpriseState := snapshot()
	require.NoError(t, DB.Callback().Query().Before("gorm:query").Register(callbackName, func(tx *gorm.DB) {
		if tx.Statement.Table == "tokens" {
			tx.AddError(errors.New("forced system key database read failure"))
		}
	}))
	t.Cleanup(func() { DB.Callback().Query().Remove(callbackName) })
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000063", TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, DB.Callback().Query().Remove(callbackName))
	require.ErrorContains(t, err, "forced system key database read failure")
	assert.NotErrorIs(t, err, ErrIdentityConflict, "数据库读失败不得报成终态冲突")
	assert.NotErrorIs(t, err, ErrMigrationCachePending, "事务未提交不得报成提交后缓存未确认")
	assert.Equal(t, enterpriseState, snapshot(), "数据库读失败必须零写入")
}

// TestManagedIdentityMigrationStageDriftRejectsEnterpriseAdvance 钉住 RFC v4
// P1-1「阶段与实际数据冲突一律拒绝」在推进分支上的落实：已登记 PERSONAL/default
// 后两表被外部同时改成企业组（阶段与三元组不变），两表彼此一致、Resolve 挡不住，
// 新操作的企业请求不得在冲突的现态上剥离——409 且零写入（用户名、普通 Key、
// PAT、会话、版本、两表与阶段行全部不变）。无阶段记录且原组已是企业组的首次剥离
// 不受影响，见 TestManagedIdentityMigrationEnterpriseFirstDetachEvenInTargetGroup。
func TestManagedIdentityMigrationStageDriftRejectsEnterpriseAdvance(t *testing.T) {
	const cloud = "eee1234567890efa"
	provisionMigrationFixture(t, cloud, "mig-stage-drift")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)
	_, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000070", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err)
	migrationSelfKey(t, identity.UserID, TransitionPersonalTargetGroup, nil)
	pat := migrationUserAccessToken{UserID: identity.UserID, Name: "mig-stage-drift-pat",
		TokenHash: "mig-stage-drift-pat-" + cloud, ExpiresAt: common.GetTimestamp() + 3600,
		CreatedAt: common.GetTimestamp()}
	require.NoError(t, DB.Create(&pat).Error)
	session := newTestUserSession("mig-stage-drift-session", identity.UserID, time.Now().Unix())
	require.NoError(t, DB.Create(session).Error)

	type driftState struct {
		user     User
		identity WischoicerIdentity
		record   WischoicerIdentityTransition
		keys     []Token
		pats     []migrationUserAccessToken
		session  UserSession
	}
	snapshot := func() driftState {
		var state driftState
		require.NoError(t, DB.First(&state.user, identity.UserID).Error)
		require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&state.identity).Error)
		require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&state.record).Error)
		require.NoError(t, DB.Where("user_id = ?", identity.UserID).Order("id ASC").Find(&state.keys).Error)
		require.NoError(t, DB.Where("user_id = ?", identity.UserID).Order("id ASC").Find(&state.pats).Error)
		require.NoError(t, DB.Where("sid = ?", session.SID).First(&state.session).Error)
		return state
	}

	// 外部把两张业务表同时改成企业组：与已登记的 PERSONAL/default 冲突。
	require.NoError(t, DB.Model(&User{}).Where("id = ?", identity.UserID).Update("group", ManagedGroup).Error)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("cloud_id = ?", cloud).
		Update("user_group", ManagedGroup).Error)
	drifted := snapshot()
	require.Equal(t, ManagedGroup, drifted.user.Group)
	require.Equal(t, ManagedGroup, drifted.identity.UserGroup)
	require.Equal(t, TransitionPhasePersonal, drifted.record.Phase)
	require.Len(t, drifted.pats, 1)

	const enterpriseOp = "01800000-0000-7000-8000-000000000071"
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		enterpriseOp, TransitionPhaseEnterprise, ManagedGroup)
	require.ErrorIs(t, err, ErrIdentityConflict, "阶段与实际数据冲突时不得推进，更不得剥离")
	assert.Equal(t, drifted, snapshot(),
		"冲突拒绝必须零写入：用户名、普通 Key、PAT、会话、版本、两表与阶段行都不变")

	// 两表恢复为登记目标后，同一操作重放照常原子推进（正常推进正例）。
	require.NoError(t, DB.Model(&User{}).Where("id = ?", identity.UserID).
		Update("group", TransitionPersonalTargetGroup).Error)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("cloud_id = ?", cloud).
		Update("user_group", TransitionPersonalTargetGroup).Error)
	ent, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		enterpriseOp, TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, err)
	require.True(t, ent.EnterpriseDetach)
	var advancedUser User
	require.NoError(t, DB.First(&advancedUser, identity.UserID).Error)
	require.Equal(t, "ent_"+cloud, advancedUser.Username)
	var advancedRecord WischoicerIdentityTransition
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&advancedRecord).Error)
	require.Equal(t, TransitionPhaseEnterprise, advancedRecord.Phase)
	require.Equal(t, enterpriseOp, advancedRecord.OperationID)
	// 反过来证明上面的零写入断言盯的是剥离真会动的东西：推进时 PAT 与会话才被清掉。
	var remaining int64
	require.NoError(t, DB.Model(&migrationUserAccessToken{}).Where("user_id = ?", identity.UserID).
		Count(&remaining).Error)
	require.Zero(t, remaining, "推进时个人访问令牌才被删除")
	require.ErrorIs(t, DB.Where("sid = ?", session.SID).First(&UserSession{}).Error,
		gorm.ErrRecordNotFound, "推进时会话才被清除")
}

func TestManagedIdentityMigrationPinnedBoundary(t *testing.T) {
	const cloud = "eee1234567890eee"
	provisionMigrationFixture(t, cloud, "migration-pinned")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)

	// 阻断集：可用自建 Key 钉在当前分组（知言云策）。
	blocker := migrationSelfKey(t, identity.UserID, ManagedGroup, nil)
	_, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000020", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.Error(t, err)
	var pinned *PinnedTokenGroupError
	require.ErrorAs(t, err, &pinned)
	require.Len(t, pinned.Details, 1)
	require.Equal(t, strconv.Itoa(blocker.Id), pinned.Details[0].TokenID)
	require.Equal(t, ManagedGroup, pinned.Details[0].UserGroup)
	// 零写入：两表与阶段行都不变。
	var midUser User
	require.NoError(t, DB.First(&midUser, identity.UserID).Error)
	require.Equal(t, ManagedGroup, midUser.Group)
	var count int64
	require.NoError(t, DB.Model(&WischoicerIdentityTransition{}).Where("cloud_id = ?", cloud).Count(&count).Error)
	require.Zero(t, count, "pinned 拒绝不落阶段行")

	// 停用 blocker 后再验证不阻断集逐项放过：过期、停用、hidden、异组、空分组、软删。
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", blocker.Id).
		Update("status", common.TokenStatusDisabled).Error)
	migrationSelfKey(t, identity.UserID, ManagedGroup, func(k *Token) { k.ExpiredTime = common.GetTimestamp() - 10 })
	migrationSelfKey(t, identity.UserID, ManagedGroup, func(k *Token) { k.Status = common.TokenStatusDisabled })
	migrationSelfKey(t, identity.UserID, ManagedGroup, func(k *Token) { k.Hidden = true })
	migrationSelfKey(t, identity.UserID, "other-group", nil)
	migrationSelfKey(t, identity.UserID, "", nil)
	softDeleted := migrationSelfKey(t, identity.UserID, ManagedGroup, nil)
	require.NoError(t, DB.Delete(&Token{}, softDeleted.Id).Error)

	result, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000021", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err, "以上 Key 都不构成阻断")
	require.True(t, result.IsChanged)
}

// forcedRedisFailureHook 让「任一字符串参数以 keyPrefix 开头」的 Redis 命令直接
// 失败并短路（不会到达 miniredis），其余命令照常执行。用于精确强制某一条提交
// 后缓存链路失败："user:" 命中用户认证缓存发布（writeUserCache 的 Eval 首键
// user:<id>；栅栏键以 auth: 开头不受影响），"token:" 命中令牌缓存失效，
// "auth:session:" 命中会话拒绝栅栏（即撤会话）。
type forcedRedisFailureHook struct {
	keyPrefix string
	enabled   atomic.Bool
	attempts  atomic.Int32
}

func (hook *forcedRedisFailureHook) BeforeProcess(ctx context.Context, cmd redis.Cmder) (context.Context, error) {
	if !hook.enabled.Load() {
		return ctx, nil
	}
	for _, arg := range cmd.Args() {
		if value, ok := arg.(string); ok && strings.HasPrefix(value, hook.keyPrefix) {
			hook.attempts.Add(1)
			return ctx, fmt.Errorf("test: forced redis failure for %q keys", hook.keyPrefix)
		}
	}
	return ctx, nil
}

func (*forcedRedisFailureHook) AfterProcess(context.Context, redis.Cmder) error {
	return nil
}

func (*forcedRedisFailureHook) BeforeProcessPipeline(ctx context.Context, _ []redis.Cmder) (context.Context, error) {
	return ctx, nil
}

func (*forcedRedisFailureHook) AfterProcessPipeline(context.Context, []redis.Cmder) error {
	return nil
}

// forceRedisCommandFailure 在 miniredis 上挂 forcedRedisFailureHook：命中
// keyPrefix 的命令立即失败，其余命令由 miniredis 真实执行（含 Lua）。
// enabled 置 false 即模拟链路恢复，attempts 记录被拦截的命令数。
func forceRedisCommandFailure(t *testing.T, keyPrefix string) (*miniredis.Miniredis, *forcedRedisFailureHook) {
	t.Helper()
	server := useUserCacheMiniRedis(t)
	hook := &forcedRedisFailureHook{keyPrefix: keyPrefix}
	hook.enabled.Store(true)
	common.RDB.AddHook(hook)
	return server, hook
}

// TestManagedIdentityMigrationPublishFailureStillRevokesSessions 钉住 RFC v3
// PR-B 保留条款：提交后缓存发布未确认返回 ErrMigrationCachePending（503 语义），
// 但库内数据已提交、变组时的会话撤销已独立执行；同操作重放补发布且不重复升版、
// 不重撤变组后新登录的会话；链路恢复后重放真实补发布并清掉 pending 围栏。
func TestManagedIdentityMigrationPublishFailureStillRevokesSessions(t *testing.T) {
	const cloud = "bbb1234567890bbb"
	const operation = "01800000-0000-7000-8000-000000000050"
	_, user := provisionMigrationFixture(t, cloud, "migration-cachefail")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)
	now := time.Now().Unix()
	oldSession := newTestUserSession("mig-publish-fail-old", identity.UserID, now)
	oldSession.UserAuthVersion = user.AuthVersion
	require.NoError(t, DB.Create(oldSession).Error)

	server, hook := forceRedisCommandFailure(t, "user:")

	// 首次个人转换：发布被强制失败 → 503 语义；库内已提交，撤会话照常执行。
	result, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		operation, TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrMigrationCachePending, "发布未确认必须 503 语义")
	require.ErrorContains(t, err, "publish user auth cache", "未确认项带出底层原因")
	require.EqualValues(t, 1, hook.attempts.Load())
	require.True(t, result.IsChanged)
	require.Equal(t, TransitionPersonalTargetGroup, result.IdentityGroup)
	require.Greater(t, result.AuthVersion, user.AuthVersion)

	var afterUser User
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, TransitionPersonalTargetGroup, afterUser.Group, "503 时库内已变")
	require.Equal(t, result.AuthVersion, afterUser.AuthVersion)
	var stored UserSession
	require.NoError(t, DB.Where("sid = ?", oldSession.SID).First(&stored).Error)
	require.Equal(t, UserSessionStatusRevoked, stored.Status, "缓存发布报错也不跳过撤会话")
	require.Equal(t, "wischoicer_managed_group_changed", stored.RevokedReason)

	// 发布未确认期间，事务内写下的 pending 围栏仍在且领先于缓存：读路径取库内新值。
	fenceKey := getUserAuthFenceKey(identity.UserID)
	pending, err := server.Get(fenceKey)
	require.NoError(t, err)
	require.Equal(t, strconv.FormatInt(result.AuthVersion, 10), pending)

	// 变组后新登录的会话：重放不得撤它。
	newSession := newTestUserSession("mig-publish-fail-new", identity.UserID, now)
	newSession.UserAuthVersion = result.AuthVersion
	require.NoError(t, DB.Create(newSession).Error)

	// 同操作重放：补发布仍失败 → 仍 503；不重复升版、不重复撤会话。
	replay, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		operation, TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrMigrationCachePending)
	require.EqualValues(t, 2, hook.attempts.Load(), "重放补发布：发布被再次尝试")
	require.False(t, replay.IsChanged)
	require.Equal(t, result.AuthVersion, replay.AuthVersion)
	require.Equal(t, TransitionPersonalTargetGroup, replay.IdentityGroup)
	var storedNew UserSession
	require.NoError(t, DB.Where("sid = ?", newSession.SID).First(&storedNew).Error)
	require.Equal(t, UserSessionStatusActive, storedNew.Status, "重放不全撤变组后新登录的会话")

	// 链路恢复后同操作重放：真实补发布成功 → 成功返回，pending 围栏清除，
	// 版本不再增加。
	hook.enabled.Store(false)
	recovered, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		operation, TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err)
	require.False(t, recovered.IsChanged)
	require.Equal(t, result.AuthVersion, recovered.AuthVersion)
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, result.AuthVersion, afterUser.AuthVersion, "重放版本不再增加")
	require.False(t, server.Exists(fenceKey), "补发布成功后 pending 围栏被清除")
	committed, err := server.Get(getUserAuthVersionKey(identity.UserID))
	require.NoError(t, err)
	require.Equal(t, strconv.FormatInt(result.AuthVersion, 10), committed)
	require.NoError(t, DB.Where("sid = ?", newSession.SID).First(&storedNew).Error)
	require.Equal(t, UserSessionStatusActive, storedNew.Status, "恢复后的重放同样不撤新会话")
}

// TestManagedIdentityMigrationRevokeFailureDoesNotBlock 钉住 RFC v3 保留条款
// 的另一半：撤会话自身失败只告警，缓存发布成功时整体仍成功返回（不落 503）。
// 残余风险按 RFC 原文钉住：旧会话记录仍显示为活动态直至过期，靠升版后的
// 版本比对在鉴权与刷新时拒绝。
func TestManagedIdentityMigrationRevokeFailureDoesNotBlock(t *testing.T) {
	const cloud = "bbb1234567890ccc"
	_, user := provisionMigrationFixture(t, cloud, "mig-revokefail")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)
	now := time.Now().Unix()
	oldSession := newTestUserSession("mig-revoke-fail", identity.UserID, now)
	oldSession.UserAuthVersion = user.AuthVersion
	require.NoError(t, DB.Create(oldSession).Error)

	_, hook := forceRedisCommandFailure(t, "auth:session:")

	result, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000051", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err, "撤会话失败不阻断：发布成功仍成功返回")
	require.Positive(t, hook.attempts.Load(), "撤会话确被尝试")
	require.True(t, result.IsChanged)
	require.Greater(t, result.AuthVersion, user.AuthVersion)

	var afterUser User
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, TransitionPersonalTargetGroup, afterUser.Group, "库内已提交")
	var stored UserSession
	require.NoError(t, DB.Where("sid = ?", oldSession.SID).First(&stored).Error)
	require.Equal(t, UserSessionStatusActive, stored.Status, "撤会话失败时会话记录仍为活动态（RFC 记明的残余风险）")
	require.Less(t, stored.UserAuthVersion, afterUser.AuthVersion, "旧会话版本低于用户当前版本，鉴权与刷新按版本拒绝")
}

// TestManagedIdentityMigrationTokenCacheFailureReturnsPending 钉住企业分支的
// 令牌缓存失效按已确认的企业阶段决定、不依赖本次是否执行剥离（RFC v4：发布
// 或令牌失效未确认返回 503，同操作重放只重验并补缓存）。令牌缓存失效持续
// 失败时，首次转换与之后的每次同操作重放都再尝试并返回
// ErrMigrationCachePending（503 语义）；恢复后才成功返回（200）且
// isChanged=false。重放不重复剥离、不重复升版、不撤销变组后新登录的会话。
func TestManagedIdentityMigrationTokenCacheFailureReturnsPending(t *testing.T) {
	const cloud = "bbb1234567890ddd"
	const operation = "01800000-0000-7000-8000-000000000052"
	_, user := provisionMigrationFixture(t, cloud, "mig-tokenfail")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)
	var systemKey Token
	require.NoError(t, DB.First(&systemKey, identity.TokenID).Error)

	server, hook := forceRedisCommandFailure(t, "token:")

	// 首次企业转换：剥离与企业终态已提交，令牌缓存失效未确认 → 503 语义。
	result, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		operation, TransitionPhaseEnterprise, ManagedGroup)
	require.ErrorIs(t, err, ErrMigrationCachePending)
	require.ErrorContains(t, err, "invalidate user tokens cache", "未确认项带出底层原因")
	require.Positive(t, hook.attempts.Load(), "令牌缓存失效确被尝试")
	require.True(t, result.IsChanged)
	require.True(t, result.EnterpriseDetach)
	require.Equal(t, TransitionPhaseEnterprise, result.Phase)
	require.Equal(t, ManagedGroup, result.IdentityGroup)
	require.Greater(t, result.AuthVersion, user.AuthVersion)

	var committed User
	require.NoError(t, DB.First(&committed, identity.UserID).Error)
	require.Equal(t, ManagedGroup, committed.Group, "503 时库内企业终态已提交")
	require.Equal(t, "ent_"+cloud, committed.Username, "剥离改名已随事务提交")
	var committedRecord WischoicerIdentityTransition
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&committedRecord).Error)
	require.Equal(t, TransitionPhaseEnterprise, committedRecord.Phase)
	require.Equal(t, result.AuthVersion, committedRecord.AuthVersion)

	// 变组后新登录的会话：之后的重放不得撤它。
	newSession := newTestUserSession("mig-token-fail-new", identity.UserID, time.Now().Unix())
	newSession.UserAuthVersion = committed.AuthVersion
	require.NoError(t, DB.Create(newSession).Error)

	// 持续故障：每次同操作重放都再尝试令牌缓存失效并返回 503；零业务写。
	for round := 1; round <= 2; round++ {
		before := hook.attempts.Load()
		replay, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
			operation, TransitionPhaseEnterprise, ManagedGroup)
		require.ErrorIs(t, err, ErrMigrationCachePending, "第 %d 次重放：令牌缓存失效未确认必须仍为 503 语义", round)
		require.Greater(t, hook.attempts.Load(), before, "第 %d 次重放：令牌缓存失效被再次尝试", round)
		require.False(t, replay.EnterpriseDetach, "重放不重复剥离")
		require.False(t, replay.IsChanged)
		var after User
		require.NoError(t, DB.First(&after, identity.UserID).Error)
		require.Equal(t, committed.AuthVersion, after.AuthVersion, "重放不重复升版")
		require.Equal(t, committed.Username, after.Username, "重放不重复剥离")
		var afterRecord WischoicerIdentityTransition
		require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&afterRecord).Error)
		require.Equal(t, committedRecord.OperationID, afterRecord.OperationID)
		require.Equal(t, committedRecord.AuthVersion, afterRecord.AuthVersion)
		require.Equal(t, committedRecord.UpdatedAt, afterRecord.UpdatedAt, "阶段行不被重写")
		var storedNew UserSession
		require.NoError(t, DB.Where("sid = ?", newSession.SID).First(&storedNew).Error)
		require.Equal(t, UserSessionStatusActive, storedNew.Status, "重放不撤销变组后新登录的会话")
	}

	// 链路恢复：同操作重放补做令牌缓存失效后才成功返回（200），isChanged=false。
	hook.enabled.Store(false)
	recovered, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		operation, TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, err, "恢复后才返回成功")
	require.False(t, recovered.IsChanged)
	require.False(t, recovered.EnterpriseDetach)
	require.Equal(t, TransitionPhaseEnterprise, recovered.Phase)
	require.Equal(t, result.AuthVersion, recovered.AuthVersion)
	require.True(t, server.Exists(getTokenCacheFenceKey(systemKey.Key)), "恢复后的重放补做了令牌缓存失效")
	var final User
	require.NoError(t, DB.First(&final, identity.UserID).Error)
	require.Equal(t, committed.AuthVersion, final.AuthVersion, "恢复后的重放不升版")
	require.Equal(t, committed.Username, final.Username)
	var storedNew UserSession
	require.NoError(t, DB.Where("sid = ?", newSession.SID).First(&storedNew).Error)
	require.Equal(t, UserSessionStatusActive, storedNew.Status, "恢复后的重放同样不撤新会话")
}

func TestManagedIdentityMigrationEnterpriseRollsBackCleanly(t *testing.T) {
	const cloud = "fff1234567890fff"
	provisionMigrationFixture(t, cloud, "migration-rollback")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)
	// 先转个人，再在阶段落库处注入失败，断言企业推进零净变化。
	_, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000030", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.NoError(t, err)

	selfKey := migrationSelfKey(t, identity.UserID, TransitionPersonalTargetGroup, nil)
	var beforeUser User
	require.NoError(t, DB.First(&beforeUser, identity.UserID).Error)
	versionBefore := beforeUser.AuthVersion

	const hook = "test:reject_transition_write"
	transitionTable := WischoicerIdentityTransition{}.TableName()
	require.NoError(t, DB.Callback().Update().Before("gorm:update").Register(hook, func(tx *gorm.DB) {
		// 阶段行 CAS 落库处注入失败（推进路径走 Updates 而非 Create）：
		// 断言其之前的剥离、两表写入与升版全部随事务回滚。
		if tx.Statement.Table == transitionTable {
			tx.AddError(errors.New("test: injected phase-write failure"))
		}
	}))
	t.Cleanup(func() { DB.Callback().Update().Remove(hook) })

	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000031", TransitionPhaseEnterprise, ManagedGroup)
	require.Error(t, err, "注入的阶段写失败必须让整笔回滚")

	// 零净变化：两表分组、用户名、版本、自建 Key 状态、阶段行。
	var afterUser User
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, TransitionPersonalTargetGroup, afterUser.Group, "分组回滚")
	require.Equal(t, beforeUser.Username, afterUser.Username, "剥离改名回滚")
	require.Equal(t, versionBefore, afterUser.AuthVersion, "版本回滚")
	var rolledBackKey Token
	require.NoError(t, DB.First(&rolledBackKey, selfKey.Id).Error)
	require.Equal(t, common.TokenStatusEnabled, rolledBackKey.Status, "剥离停用回滚（回读数据库断言）")
	var count int64
	require.NoError(t, DB.Model(&WischoicerIdentityTransition{}).Where("cloud_id = ?", cloud).Count(&count).Error)
	require.Equal(t, int64(1), count, "只剩 PERSONAL 阶段行")
	var afterIdentity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&afterIdentity).Error)
	require.Equal(t, TransitionPersonalTargetGroup, afterIdentity.UserGroup)

	// 去掉注入后同操作重试收敛（user 侧恢复语义：同操作重放推进）。
	DB.Callback().Update().Remove(hook)
	ent, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000031", TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, err)
	require.True(t, ent.IsChanged)
	require.Equal(t, ManagedGroup, func() string {
		var u User
		require.NoError(t, DB.First(&u, identity.UserID).Error)
		return u.Group
	}())
}

func TestManagedIdentityMigrationEnterpriseFirstDetachEvenInTargetGroup(t *testing.T) {
	// 即使原组已是企业组（历史漂移形态），首次企业转换也要完成剥离：
	// 改名、停自建 Key、阶段落库、升版一样不缺。
	const cloud = "aaa1234567890aaa"
	_, user := provisionMigrationFixture(t, cloud, "migration-detach")
	var identity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&identity).Error)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", identity.UserID).Update("group", ManagedGroup).Error)
	require.NoError(t, DB.Model(&WischoicerIdentity{}).Where("cloud_id = ?", cloud).Update("user_group", ManagedGroup).Error)

	selfKey := migrationSelfKey(t, identity.UserID, ManagedGroup, nil)
	versionBefore := user.AuthVersion
	result, err := MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000040", TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, err)
	require.True(t, result.IsChanged, "首次剥离的凭据清理计入 isChanged")
	require.True(t, result.EnterpriseDetach)
	var afterUser User
	require.NoError(t, DB.First(&afterUser, identity.UserID).Error)
	require.Equal(t, "ent_"+cloud, afterUser.Username)
	require.Greater(t, afterUser.AuthVersion, versionBefore)
	var afterSelfKey Token
	require.NoError(t, DB.First(&afterSelfKey, selfKey.Id).Error, "剥离停用要回读数据库断言")
	require.Equal(t, common.TokenStatusDisabled, afterSelfKey.Status)
	var record WischoicerIdentityTransition
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&record).Error)
	require.Equal(t, TransitionPhaseEnterprise, record.Phase)

	// 企业终态后的迟到个人请求（无记录直转路径同样适用）：无条件 409，状态不再变化。
	_, err = MigrateManagedIdentity(cloud, identity.UserID, identity.TokenID,
		"01800000-0000-7000-8000-000000000042", TransitionPhasePersonal, TransitionPersonalTargetGroup)
	require.ErrorIs(t, err, ErrStalePersonalTransition)
	var late User
	require.NoError(t, DB.First(&late, identity.UserID).Error)
	require.Equal(t, afterUser.AuthVersion, late.AuthVersion, "迟到个人请求零写入")
	require.Equal(t, "ent_"+cloud, late.Username)
	var lateRecord WischoicerIdentityTransition
	require.NoError(t, DB.Where("cloud_id = ?", cloud).First(&lateRecord).Error)
	require.Equal(t, record, lateRecord, "阶段行不被迟到的个人请求改写")

	// 原组已是企业组且没有自建 Key：剥离（改名）与升版照样发生，非重放的企业
	// 转换一律 isChanged=true，调用方不得按「未变更」处理。
	const plain = "aaa1234567890aab"
	_, plainUser := provisionMigrationFixture(t, plain, "mig-detach-plain")
	var plainIdentity WischoicerIdentity
	require.NoError(t, DB.Where("cloud_id = ?", plain).First(&plainIdentity).Error)
	plainResult, err := MigrateManagedIdentity(plain, plainIdentity.UserID, plainIdentity.TokenID,
		"01800000-0000-7000-8000-000000000041", TransitionPhaseEnterprise, ManagedGroup)
	require.NoError(t, err)
	require.True(t, plainResult.IsChanged, "无自建 Key、原组已是企业组时剥离仍实际执行")
	require.True(t, plainResult.EnterpriseDetach)
	require.Greater(t, plainResult.AuthVersion, plainUser.AuthVersion)
	require.Equal(t, ManagedGroup, plainResult.IdentityGroup)
	var plainAfter User
	require.NoError(t, DB.First(&plainAfter, plainIdentity.UserID).Error)
	require.Equal(t, "ent_"+plain, plainAfter.Username, "剥离改名照样执行")
}
