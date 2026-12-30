package model

import (
	"errors"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

var ErrDirectDeletionPending = errors.New("unsettled direct charges prevent deletion")

func checkDirectDeletion(tx *gorm.DB, userID, subscriptionID int) error {
	return checkDirectDeletionTx(tx, userID, subscriptionID, false)
}

// 调用方已锁定账户，删除订阅时还锁定了该实例。预占也要经过相同的锁。
// 结算先锁原单再锁账户，这里只读已提交的原单，不能反向锁原单。
// 归属只取自原单，不依赖当前凭据、托管权限、订阅状态或现行周期。
func checkDirectDeletionTx(tx *gorm.DB, userID, subscriptionID int, hardDelete bool) error {
	// 部分独立模块只建本模块的表。查目录失败不能当成没有占用。
	tables, err := tx.Migrator().GetTables()
	if err != nil {
		return err
	}
	hasOperations := slices.Contains(tables, tx.NamingStrategy.TableName("DirectOperation"))
	asrTable := (ASRStream{}).TableName()
	if subscriptionID != 0 {
		asrTable = (ASRSegment{}).TableName()
	}
	hasASR := slices.Contains(tables, asrTable)
	// 独立开户记录只作缺表保护。正常查单不能因映射撤销或开户标记丢失而跳过。
	if (!hasOperations || !hasASR) && slices.Contains(tables, tx.NamingStrategy.TableName("DirectQuotaAccount")) {
		var account DirectQuotaAccount
		result := tx.Where("user_id = ?", userID).Limit(1).Find(&account)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 0 {
			return ErrDirectOperationInvalid
		}
	}
	if hasOperations {
		q := tx.Model(&DirectOperation{}).Where("user_id = ? AND state IN ?", userID,
			[]string{DirectReserved, DirectSending, DirectSettling, DirectReview})
		if subscriptionID != 0 {
			q = q.Where("subscription_id = ?", subscriptionID)
		}
		if err := rejectOutstandingCharge(q); err != nil {
			return err
		}
		// 仅已启用消费日志的结清单会登记 pending。补记要读原令牌的隐藏标记，
		// sending 已经发出，只按原号核对，不再依赖令牌行。
		if hardDelete {
			q := tx.Model(&DirectOperation{}).Where("user_id = ? AND state = ? AND log_state = ?", userID, DirectSettled, "pending")
			if err := rejectOutstandingCharge(q); err != nil {
				return err
			}
		}
	}

	// 未发放许可的组也要用原账户、原令牌关单。过期只允许回收器接手，不等于关单完成。
	if hardDelete && slices.Contains(tables, (ASRGroup{}).TableName()) {
		q := tx.Model(&ASRGroup{}).Where("owner_id = ? AND state IN ?", userID,
			[]string{"pending", "open", "preparing", "active", "draining"})
		if err := rejectOutstandingCharge(q); err != nil {
			return err
		}
	}
	// 订阅只看该实例出资的区间，不能因同组使用了另一份订阅而误拦。
	if !hasASR {
		return nil
	}
	const outstanding = "(reserved - charged > released OR uncovered > 0)"
	if subscriptionID != 0 {
		return rejectOutstandingCharge(tx.Model(&ASRSegment{}).Where("subscription_id = ?", subscriptionID).Where(outstanding))
	}
	groups := tx.Model(&ASRGroup{}).Select("id").Where("owner_id = ?", userID)
	streams := tx.Model(&ASRStream{}).Where("group_id IN (?)", groups)
	if err := rejectOutstandingCharge(streams.Session(&gorm.Session{}).Where(outstanding)); err != nil || !hardDelete {
		return err
	}
	// 投递器即使跳过零帧也会锁原账户。独立库发送结果不明时必须保留核对依据。
	closed := streams.Where("state = ?", "closed")
	if common.LogConsumeEnabled {
		return rejectOutstandingCharge(closed.Where("projection_state IN ?", []string{"pending", "sending"}))
	}
	if err := rejectOutstandingCharge(closed.Session(&gorm.Session{}).Where("projection_state = ?", "sending")); err != nil {
		return err
	}
	// 关闭日志时关单也会留下 pending。随硬删同事务跳过未发送的记录，
	// 防止恢复日志后反复查找已物理删除的属主。删除回滚时跳过标记也回滚。
	return closed.Where("projection_state = ?", "pending").UpdateColumns(map[string]any{
		"projection_state": "skipped", "next_retry_at": 0, "retry_count": 0,
	}).Error
}

func rejectOutstandingCharge(q *gorm.DB) error {
	var id int64
	result := q.Limit(1).Pluck("id", &id)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 0 {
		return ErrDirectDeletionPending
	}
	return nil
}
