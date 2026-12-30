package model

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
)

const quotaReminderMarkTTL = 30 * 24 * time.Hour

// quotaReminderMarks stores per-user low-balance reminder marks when Redis is
// disabled.
var quotaReminderMarks sync.Map

func quotaReminderKey(userId int) string {
	return fmt.Sprintf("quota_reminded:%d", userId)
}

// An optional reminder must not hold up a completed credit or use a stale balance.
var ErrQuotaReminderBusy = errors.New("wallet is being flushed")

// GetSettledUserQuota 与 GetUserQuota 使用同一余额来源。未配置 Redis 时，仅批量账户合入待刷差额。
func GetSettledUserQuota(userId int) (int, error) {
	if common.RedisEnabled {
		return GetUserQuota(userId, false)
	}
	direct, err := directQuotaForAccount(DB, userId, 0)
	if err != nil {
		return 0, err
	}
	if direct {
		// 未找到可用账户时不能按余额为零发送提醒。
		var quota int
		err := DB.Model(&User{}).Select("quota").Take(&quota, "id = ?", userId).Error
		return quota, err
	}
	if !common.BatchUpdateEnabled {
		return GetUserQuota(userId, true)
	}
	row := batchRow{BatchUpdateTypeUserQuota, userId}
	// A flush can start and finish during the SELECT even when this wallet
	// had no queued delta. Use only a read from a stable batch generation.
	for range 3 {
		batchUpdateMu.Lock()
		generation := batchGeneration
		writing := writingBatch[row].quota != 0
		batchUpdateMu.Unlock()
		if writing {
			return 0, ErrQuotaReminderBusy
		}

		quota, err := GetUserQuota(userId, true)
		if err != nil {
			return 0, err
		}
		batchUpdateMu.Lock()
		stable := generation == batchGeneration
		queued := batchUpdateStores[row].quota
		batchUpdateMu.Unlock()
		if stable {
			return sumBatchDelta(row.kind, row.id, quota, queued), nil
		}
	}
	return 0, ErrQuotaReminderBusy
}

// ClaimWalletQuotaReminder updates the low-balance reminder latch for userId.
// While below is true, only the first call of a drop returns true; calls with
// below false clear the latch so the next drop reminds again. With Redis, all
// nodes share the latch.
func ClaimWalletQuotaReminder(userId int, below bool) (bool, error) {
	if !below {
		return false, ClearWalletQuotaReminder(userId)
	}
	if !common.RedisEnabled {
		_, reminded := quotaReminderMarks.LoadOrStore(userId, struct{}{})
		return !reminded, nil
	}
	return common.RDB.SetNX(context.Background(), quotaReminderKey(userId), 1, quotaReminderMarkTTL).Result()
}

// ClearWalletQuotaReminder clears the low-balance reminder latch for userId.
func ClearWalletQuotaReminder(userId int) error {
	if !common.RedisEnabled {
		quotaReminderMarks.Delete(userId)
		return nil
	}
	return common.RDB.Del(context.Background(), quotaReminderKey(userId)).Err()
}

// rearmWalletQuotaReminderIfRecovered clears a user's reminder latch after a
// credit lifts the wallet balance back to or above the reminder threshold.
// Credits that keep the balance below the threshold leave the latch in place.
func rearmWalletQuotaReminderIfRecovered(userId int) {
	if userId <= 0 {
		return
	}
	if !common.RedisEnabled {
		if _, marked := quotaReminderMarks.Load(userId); !marked {
			return
		}
	} else {
		exists, err := common.RDB.Exists(context.Background(), quotaReminderKey(userId)).Result()
		if err != nil || exists == 0 {
			return
		}
	}
	balance, err := GetSettledUserQuota(userId)
	if err != nil {
		return
	}
	threshold := float64(common.QuotaRemindThreshold)
	if setting, settingErr := GetUserSetting(userId, false); settingErr == nil && setting.QuotaWarningThreshold != 0 {
		threshold = setting.QuotaWarningThreshold
	}
	if float64(balance) >= threshold {
		if err := ClearWalletQuotaReminder(userId); err != nil {
			common.SysLog(common.LogText("failed to clear the quota reminder mark of user %d: %s", userId, err.Error()))
		}
	}
}
