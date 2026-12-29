package model

import (
	"slices"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// 调用方已在同一事务锁定本次需要重置的订阅。重置可能不推进周期编号，
// 此时清空尚待释放的占用会让旧退款冲抵后来发生的消费。整批先检查再修改。
func checkASRBeforeSubscriptionReset(tx *gorm.DB, subs []UserSubscription) error {
	for batch := range slices.Chunk(subs, 500) {
		ids := make([]int, 0, len(batch))
		for _, sub := range batch {
			ids = append(ids, sub.Id)
		}
		var row ASRSegment
		q := tx.Select("id").Where("subscription_id IN ? AND state=? AND reserved > charged + released", ids, "open")
		// MySQL 可重复读事务可能已经通过套餐查询建立快照，必须看见刚刚提交的占用。
		if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
			q = lockForUpdate(q)
		}
		r := q.Limit(1).Find(&row)
		if r.Error != nil {
			return r.Error
		}
		if r.RowsAffected != 0 {
			return common.NewMessage("End the live transcription and retry after the reserved quota is released.")
		}
	}
	return nil
}

// MySQL 重置按订阅、转写分段的顺序取锁。续用和释放先锁住原订阅，避免反向等锁。
// 单纯进度记录无须修改订阅。钱包业务不经过这次查询。
func (l *asrLedger) lockHeldASRSubscriptions(tx *gorm.DB) error {
	var ids []int
	for _, list := range l.parts {
		for _, p := range list {
			if p.SubscriptionID != 0 {
				ids = append(ids, p.SubscriptionID)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var subs []UserSubscription
	return lockForUpdate(tx).Select("id").Where("id IN ? AND user_id=?", ids, l.g.OwnerID).
		Order("end_time, id").Find(&subs).Error
}
