package model

import (
	"errors"
	"math"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// 只比对提交时冻结的资金归属。轮询补充的用量、请求头和当前令牌策略都不参与判定。
func taskQuotaRecord(db *gorm.DB, task *Task) (*Task, error) {
	var stored Task
	err := db.Select("id", "user_id", "task_id", "channel_id", "quota", "private_data").
		Take(&stored, "id = ? AND user_id = ?", task.ID, task.UserId).Error
	if err != nil {
		return nil, err
	}
	a, b := stored.PrivateData, task.PrivateData
	if stored.TaskID != task.TaskID || stored.ChannelId != task.ChannelId ||
		a.TokenId != b.TokenId || a.SubscriptionId != b.SubscriptionId || a.BillingSource != b.BillingSource ||
		a.StrictQuotaCap != b.StrictQuotaCap || a.PublicTaskID != b.PublicTaskID ||
		a.SubmitRequestId != b.SubmitRequestId || a.SettlementVersion != b.SettlementVersion {
		return nil, errQuotaWriteMode
	}
	return &stored, nil
}

// TaskUsesDirectQuota 先按任务用户分流，其他账户完全沿用原资金和令牌处理路径。
func TaskUsesDirectQuota(task *Task) (bool, error) {
	if task == nil || task.UserId <= 0 {
		return false, errQuotaWriteMode
	}
	return directQuotaForAccount(DB, task.UserId, 0)
}

// SettleDirectTaskQuota 将任务额度与资金、普通令牌同事务提交。严格子令牌只走原冻结流程。
// 返回值表示是否新提交了一笔，迟到的执行者不能重复写用量和日志。
func SettleDirectTaskQuota(task *Task, finalQuota int) (bool, error) {
	if task == nil || task.ID <= 0 || task.UserId <= 0 || task.Quota < 0 || task.Quota > common.MaxQuota ||
		finalQuota < 0 || finalQuota > common.MaxQuota || finalQuota == task.Quota {
		return false, errQuotaWriteMode
	}
	p := task.PrivateData
	if p.TokenId < 0 || p.StrictQuotaCap && (p.TokenId == 0 || finalQuota > task.Quota) {
		return false, errQuotaWriteMode
	}
	walletID := task.UserId
	if p.BillingSource == "subscription" && p.SubscriptionId > 0 {
		walletID = 0
	} else if p.BillingSource != "wallet" || p.SubscriptionId != 0 {
		return false, errQuotaWriteMode
	}
	adjustToken := p.TokenId > 0 && !p.StrictQuotaCap
	var cacheToken *SettlementToken
	if adjustToken && common.RedisEnabled && common.RDB != nil {
		// 只为在用令牌取缓存键。软删令牌不查明细，按原单编号和属主更新用量。
		var row Token
		if err := DB.Select("id", "key").Where("id = ? AND user_id = ?", p.TokenId, task.UserId).Limit(1).Find(&row).Error; err != nil {
			return false, err
		}
		if row.Id > 0 {
			cacheToken = &SettlementToken{ID: row.Id, Key: row.Key}
		}
	}
	delta := finalQuota - task.Quota
	cache := captureDirectQuotaCache(walletID, cacheToken)
	var claim TaskBillingLedger
	var applied bool
	var uncovered int64
	err := settlementTransaction(func(tx *gorm.DB) error {
		stored, err := taskQuotaRecord(lockForUpdate(tx), task)
		if err != nil {
			return err
		}
		if stored.Quota == finalQuota {
			return nil
		}
		if stored.Quota != task.Quota {
			return errors.New("task reservation changed before settlement")
		}
		direct, err := directQuotaForAccount(tx, task.UserId, 0)
		if err != nil {
			return err
		}
		if !direct {
			return errQuotaWriteMode
		}
		if task.TracksSettlement() {
			if err := lockForUpdate(tx).Take(&claim, "task_db_id = ? AND stage = ? AND state = ?",
				task.ID, TaskBillingTerminal, BillingStateApplying).Error; err != nil {
				return err
			}
			plan, err := DecodeTaskTerminalPlan(claim.BillingSnapshot)
			if err != nil || plan == nil || plan.Phase != TaskTerminalPhaseTerminal || plan.PreQuota != task.Quota ||
				plan.FinalQuota != finalQuota || plan.FundingStepFor(claim.AttemptCount) != TaskTerminalFundingStepMoving {
				return ErrTaskTerminalLedgerNotOnAttempt
			}
		}
		// 与实时预留的锁顺序一致。退款沿用 RefundUserQuota 的容量守卫和存储硬界。
		if walletID > 0 {
			if delta > 0 {
				err = applyUserQuotaDelta(tx, walletID, -delta)
			} else {
				err = CreditUserQuotaTx(nil, tx, walletID, -delta)
				if errors.Is(err, ErrWischoicerQuotaCapacityExceeded) {
					_, _, err = directIncreaseWithStorageCapTx(tx, walletID, -delta)
				}
			}
			if err != nil {
				return err
			}
		}
		if adjustToken {
			if err := applyTokenQuotaDelta(tx.Unscoped().Where("user_id = ?", task.UserId), p.TokenId, -delta); err != nil {
				return err
			}
		}
		if walletID == 0 {
			var sub UserSubscription
			if err := lockForUpdate(tx).Take(&sub, "id = ? AND user_id = ?", p.SubscriptionId, task.UserId).Error; err != nil {
				return err
			}
			charge := int64(delta)
			if charge > 0 {
				limit := int64(math.MaxInt64)
				if sub.AmountTotal > 0 {
					limit = sub.AmountTotal
				}
				charge = min(charge, max(limit-max(sub.AmountUsed, 0), 0))
				uncovered = int64(delta) - charge
			}
			if err := postConsumeUserSubscriptionDeltaTx(tx, &sub, charge); err != nil {
				return err
			}
		}
		result := tx.Model(&Task{}).Where("id = ? AND user_id = ? AND quota = ?", task.ID, task.UserId, task.Quota).
			Update("quota", finalQuota)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return errors.New("task quota write-back lost ownership")
		}
		applied = true
		return nil
	})
	if applied {
		cache.finish(-int64(delta), err)
	}
	if errors.Is(err, ErrSettlementCommitUnknown) {
		// 只有同事务写入的任务额度及原单归属都吻合才确认提交，否则保留待核标记。
		stored, checkErr := taskQuotaRecord(DB, task)
		if checkErr == nil && stored.Quota == finalQuota {
			err = nil
		} else {
			if claim.ID > 0 {
				if sent, reviewErr := SendStuckTaskTerminalLedgerToReview(&claim, "funding_commit_unknown", common.GetTimestamp()); reviewErr != nil || !sent {
					common.SysError(common.LogText("task quota review transition failed: ledger_id=%d attempt=%d", claim.ID, claim.AttemptCount))
				}
			}
			common.SysError(common.LogText("task_settlement_manual_review: task_db_id=%d user_id=%d delta=%d reason=funding_commit_unknown", task.ID, task.UserId, delta))
		}
	}
	if err != nil {
		return false, err
	}
	if uncovered > 0 {
		common.SysLog(common.LogText("subscription %d exhausted at settlement, %d quota of the final delta uncovered", p.SubscriptionId, uncovered))
	}
	return applied, nil
}
