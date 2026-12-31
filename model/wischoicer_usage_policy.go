package model

import (
	"context"
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// 使用策略投影（workspace #332）：user 把「托管账户 × 产品」的费率窗口与钱包补差授权按版本推送到这里。
// 本文件只提供存储、按版本写入与回读；费率换算与分摊扣费由后续任务接入，在那之前没有任何扣费路径读取本表。
//
// 契约：
//   - 版本只增：入参 version 大于已存版本才写入（applied=true）；小于或等于一律不写库，并回当前版本
//     （applied=false）。重推、乱序与并发因此都安全。
//   - 裁决只依赖一条带 version < ? 条件的 UPDATE，不做「先读后比较」：MySQL / PostgreSQL 由行锁串行，
//     SQLite 由单写者串行。行不存在时的并发首写由唯一键 uk_wup_user 裁决，输家重试后回到同一条 UPDATE。
//   - 只增字段：policy 保存 user 发来的 JSON 对象原文（不解析再重组），未知字段与键序原样保留、回读原样返回。
//     new-api 不认识的字段不会被丢弃，user 可以先于 new-api 新增字段。

const (
	// wischoicerVersionedWriteAttempts 是按版本写入（使用策略、发放窗口调整）遇到唯一键冲突、死锁或
	// 写锁繁忙时的有界重试次数，与订阅积分发放的并发首写同一口径。重做一遍只会得到同样的裁决。
	wischoicerVersionedWriteAttempts   = 8
	WischoicerUsagePolicyProductMaxLen = 32
)

var (
	ErrWischoicerUsagePolicyInvalidArgument = errors.New("wischoicer usage policy invalid argument")
	ErrWischoicerUsagePolicyNotFound        = errors.New("wischoicer usage policy not found")
)

// WischoicerUsagePolicy 是一个托管账户在一个产品下的使用策略，版本号单调。
// policy_json 在逻辑上是 JSON；物理上用 LongText（MySQL longtext，PostgreSQL / SQLite text）保存原文，
// 既保留未知字段，也不受 MySQL TEXT 的 64 KiB 上限约束（窗口按期排列，一年的期数可接近该上限）。
type WischoicerUsagePolicy struct {
	ID          int64    `json:"id"`
	UserID      int      `json:"user_id" gorm:"not null;uniqueIndex:uk_wup_user,priority:1"`
	ProductCode string   `json:"product_code" gorm:"type:varchar(32);not null;uniqueIndex:uk_wup_user,priority:2"`
	Version     int64    `json:"version" gorm:"type:bigint;not null"`
	PolicyJSON  LongText `json:"policy_json" gorm:"column:policy_json;not null"`
	UpdatedAt   int64    `json:"updated_at" gorm:"type:bigint;not null"`
}

func (WischoicerUsagePolicy) TableName() string { return "wischoicer_usage_policies" }

// PutWischoicerUsagePolicy 按版本写入使用策略。返回本次是否写入，以及库中当前的版本
// （未写入时它是已存的版本，供调用方判断是重推还是乱序）。
func PutWischoicerUsagePolicy(ctx context.Context, policy WischoicerUsagePolicy) (applied bool, storedVersion int64, err error) {
	policy.ProductCode = strings.TrimSpace(policy.ProductCode)
	policyJSON := common.RawMessage([]byte(policy.PolicyJSON))
	if policy.UserID <= 0 || policy.ProductCode == "" || len(policy.ProductCode) > WischoicerUsagePolicyProductMaxLen ||
		policy.Version <= 0 || !common.Valid(policyJSON) || common.GetJsonType(policyJSON) != "object" {
		return false, 0, ErrWischoicerUsagePolicyInvalidArgument
	}

	db := DB
	if ctx != nil {
		db = db.WithContext(ctx)
	}
	for range wischoicerVersionedWriteAttempts {
		applied, storedVersion, err = putWischoicerUsagePolicyOnce(db, &policy)
		if !isWischoicerRetryableWriteConflict(err) {
			return applied, storedVersion, err
		}
	}
	return false, 0, err
}

func putWischoicerUsagePolicyOnce(db *gorm.DB, policy *WischoicerUsagePolicy) (bool, int64, error) {
	// 时间戳必须在事务外取：GetDBTimestamp 走全局 DB，单连接池下在事务里再取连接会自锁。
	now := GetDBTimestamp()
	var applied bool
	var storedVersion int64
	err := db.Transaction(func(tx *gorm.DB) error {
		res := tx.Model(&WischoicerUsagePolicy{}).
			Where("user_id = ? AND product_code = ? AND version < ?", policy.UserID, policy.ProductCode, policy.Version).
			Updates(map[string]any{
				"version":     policy.Version,
				"policy_json": policy.PolicyJSON,
				"updated_at":  now,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 1 {
			applied, storedVersion = true, policy.Version
			return nil
		}
		var existing WischoicerUsagePolicy
		err := tx.Where("user_id = ? AND product_code = ?", policy.UserID, policy.ProductCode).First(&existing).Error
		switch {
		case err == nil:
			storedVersion = existing.Version
			return nil
		case !errors.Is(err, gorm.ErrRecordNotFound):
			return err
		}
		row := WischoicerUsagePolicy{
			UserID:      policy.UserID,
			ProductCode: policy.ProductCode,
			Version:     policy.Version,
			PolicyJSON:  policy.PolicyJSON,
			UpdatedAt:   now,
		}
		if cerr := tx.Create(&row).Error; cerr != nil {
			return cerr
		}
		applied, storedVersion = true, policy.Version
		return nil
	})
	return applied, storedVersion, err
}

// GetWischoicerUsagePolicy 回读一个托管账户在一个产品下的使用策略；从未写入过时返回 ErrWischoicerUsagePolicyNotFound。
func GetWischoicerUsagePolicy(ctx context.Context, userID int, productCode string) (*WischoicerUsagePolicy, error) {
	productCode = strings.TrimSpace(productCode)
	if userID <= 0 || productCode == "" || len(productCode) > WischoicerUsagePolicyProductMaxLen {
		return nil, ErrWischoicerUsagePolicyInvalidArgument
	}
	db := DB
	if ctx != nil {
		db = db.WithContext(ctx)
	}
	var row WischoicerUsagePolicy
	if err := db.Where("user_id = ? AND product_code = ?", userID, productCode).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrWischoicerUsagePolicyNotFound
		}
		return nil, err
	}
	return &row, nil
}

// isWischoicerRetryableWriteConflict 判断一次写入失败是否只是与并发写入撞车：唯一键冲突、死锁，
// 或 SQLite 的写锁繁忙。这几种情况下重做一遍「按版本比较再写」即可得到正确结果，不会重复生效。
func isWischoicerRetryableWriteConflict(err error) bool {
	if err == nil {
		return false
	}
	if isWischoicerDuplicateKeyErr(err) || isWischoicerDeadlockErr(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy")
}
