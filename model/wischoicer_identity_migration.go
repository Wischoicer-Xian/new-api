package model

import (
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	wischoicerIdentityCloudIDColumn   = "cloud_id"
	wischoicerIdentityUserGroupColumn = "user_group"
	wischoicerIdentityCloudIDDDL      = "varchar(64)"
	wischoicerIdentityUserGroupDDL    = "varchar(64)"
)

// migrateWischoicerIdentityCompat 扩长 wischoicer_identities.cloud_id、补
// user_group 列并回填存量值（#106：统一账号复合外部键与映射期望分组）。
//
// cloud_id 是主键：不能只改结构体让旧库停留在 varchar(16)（MySQL / PostgreSQL
// 会拒绝写入更长的复合键），也不能交给 gorm 的 AlterColumn——PostgreSQL 驱动
// 对主键列会先 DROP NOT NULL（42P16），MySQL 则依赖 gorm 未给 PK 字段标
// NOT NULL 的隐式行为。所以类型变更按方言走显式 SQL（沿用
// migrateTokenModelLimitsToText 的先例），SQLite 的 varchar 长度只是声明，
// 用 glebarez 的整表重建收敛声明宽度。已齐备的表什么都不做；每次启动都会
// 调用，须幂等。
//
// 升级 / 回滚配对（W90/C90）：本 PR 单独上线与单独回滚均安全——扩长的
// cloud_id 与新增 user_group 对旧版结构体及 AutoMigrate 无感，SQLite /
// PostgreSQL 已实测；但**不得在 #107 开始推送预哈希口令后单独回滚 new-api**：
// 旧版 UpdateCredentials 会把预哈希串当明文再哈希，接口返回成功却导致新口令
// 无法登录。回滚顺序必须先停 wischoicer-user 的预哈希同步（含异步重试任务），
// 再回滚 new-api；复合键开户在旧版是 fail-closed 400。
func migrateWischoicerIdentityCompat(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("migrate wischoicer_identities compatibility: database is nil")
	}
	migrator := db.Migrator()
	if !migrator.HasTable(&WischoicerIdentity{}) {
		// 新表由 AutoMigrate 按当前模型建立，无需补列。
		return nil
	}
	if err := widenWischoicerCloudID(db); err != nil {
		return err
	}
	if !migrator.HasColumn(&WischoicerIdentity{}, "UserGroup") {
		if err := db.Exec("ALTER TABLE ? ADD COLUMN ? "+wischoicerIdentityUserGroupDDL,
			clause.Table{Name: WischoicerIdentity{}.TableName()},
			clause.Column{Name: wischoicerIdentityUserGroupColumn}).Error; err != nil {
			return err
		}
	}
	// 共享账户沿用原规则。只增加带默认值的列，不扫描或改写产品模式。
	if !migrator.HasColumn(&WischoicerIdentity{}, "QuotaWriteMode") {
		if err := migrator.AddColumn(&WischoicerIdentity{}, "QuotaWriteMode"); err != nil {
			return err
		}
	}
	// 回填存量行：旧行的期望分组就是历史托管分组。
	return db.Model(&WischoicerIdentity{}).
		Where("user_group IS NULL OR user_group = ''").
		Update("user_group", ManagedGroup).Error
}

// widenWischoicerCloudID 按声明长度把 cloud_id 扩到 varchar(64)。声明长度拿
// 不到（长度信息缺失）时不扩，避免对未知形态的库盲改。
func widenWischoicerCloudID(db *gorm.DB) error {
	columnTypes, err := db.Migrator().ColumnTypes(&WischoicerIdentity{})
	if err != nil {
		return err
	}
	for _, columnType := range columnTypes {
		if columnType.Name() != wischoicerIdentityCloudIDColumn {
			continue
		}
		length, ok := columnType.Length()
		if !ok || length <= 0 || length >= wischoicerCloudIDLength {
			return nil
		}
		table := clause.Table{Name: WischoicerIdentity{}.TableName()}
		column := clause.Column{Name: wischoicerIdentityCloudIDColumn}
		switch db.Dialector.Name() {
		case "postgres":
			// 主键约束自带 NOT NULL，ALTER TYPE 不触碰它。
			return db.Exec("ALTER TABLE ? ALTER COLUMN ? TYPE "+wischoicerIdentityCloudIDDDL, table, column).Error
		case "mysql":
			return db.Exec("ALTER TABLE ? MODIFY COLUMN ? "+wischoicerIdentityCloudIDDDL+" NOT NULL", table, column).Error
		default:
			// glebarez SQLite：Migrator.AlterColumn 走整表重建（数据与约束保留）。
			return db.Migrator().AlterColumn(&WischoicerIdentity{}, "CloudID")
		}
	}
	return fmt.Errorf("wischoicer_identities.%s column not found", wischoicerIdentityCloudIDColumn)
}
