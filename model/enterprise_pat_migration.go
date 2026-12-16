package model

import (
	"fmt"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	enterprisePATPurposeColumn = "purpose"
	// enterprisePATPurposeIndex 与 UserAccessToken.Purpose 的 tag 里写的索引名一致。
	enterprisePATPurposeIndex = "idx_user_access_tokens_purpose"
	enterprisePATPurposeDDL   = "varchar(32)"
)

// migrateEnterprisePATPurpose 给 user_access_tokens 补 #31 的 purpose 列与索引。
//
// 这里刻意不用 AutoMigrate(&UserAccessToken{}) 处理旧表：GORM v1.25.12 在已有
// 无名 uniqueIndex 的旧表上会尝试 DROP 推断出的 uni_<table>_<column> 外键，
// MySQL 报 1091，PostgreSQL 报 insufficient arguments，purpose 列加不上。
// 新表仍由 AutoMigrate 建（含主键、所有索引）；旧表只做显式 ADD COLUMN 与
// CREATE INDEX；已齐备的表什么都不做。每次启动都会调用，须幂等。
func migrateEnterprisePATPurpose(db *gorm.DB) error {
	if db == nil {
		return fmt.Errorf("migrate user_access_tokens.purpose: database is nil")
	}
	migrator := db.Migrator()
	if !migrator.HasTable(&UserAccessToken{}) {
		return db.AutoMigrate(&UserAccessToken{})
	}
	if !migrator.HasColumn(&UserAccessToken{}, enterprisePATPurposeColumn) {
		if err := db.Exec("ALTER TABLE ? ADD COLUMN ? "+enterprisePATPurposeDDL,
			clause.Table{Name: UserAccessToken{}.TableName()},
			clause.Column{Name: enterprisePATPurposeColumn}).Error; err != nil {
			return err
		}
	}
	if migrator.HasIndex(&UserAccessToken{}, enterprisePATPurposeIndex) {
		return nil
	}
	return db.Exec("CREATE INDEX ? ON ? (?)",
		clause.Column{Name: enterprisePATPurposeIndex},
		clause.Table{Name: UserAccessToken{}.TableName()},
		clause.Column{Name: enterprisePATPurposeColumn}).Error
}
