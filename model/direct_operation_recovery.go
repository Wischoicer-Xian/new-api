package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"gorm.io/gorm"
)

// 详细错误保留在内部错误链，后台日志只携带首个原单编号和固定类别。
type directRecoveryFailure struct {
	id    int64
	cause error
}

func (f *directRecoveryFailure) Error() string { return fmt.Sprintf("operation %d: %v", f.id, f.cause) }
func (f *directRecoveryFailure) Unwrap() error { return f.cause }

func directRecoveryLog(phase string, err error) string {
	var failure *directRecoveryFailure
	var id int64
	if errors.As(err, &failure) {
		id, err = failure.id, failure.cause
	}
	reason := "storage_error"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "timeout"
	case errors.Is(err, context.Canceled):
		reason = "cancelled"
	case errors.Is(err, ErrSettlementCommitUnknown):
		reason = "commit_unknown"
	case errors.Is(err, ErrDirectOperationInvalid):
		reason = "invalid_operation"
	case errors.Is(err, gorm.ErrRecordNotFound):
		reason = "missing_record"
	}
	return common.LogText("direct operation recovery pending: phase=%s operation_id=%d reason=%s", phase, id, reason)
}

// RecoverDirectOperations 不依赖批量开关和转写入口。每笔在事务内重查执行权及状态。
func RecoverDirectOperations(ctx context.Context, limit int) error {
	if limit <= 0 || limit > 200 || DB == nil {
		return ErrDirectOperationInvalid
	}
	db := DB.WithContext(ctx)
	now, err := asrNow(db)
	if err != nil {
		return err
	}
	var rows []DirectOperation
	if err = db.Where("state IN ? AND lease_until <= ? AND recovery_after <= ?", []string{DirectReserved, DirectSending, DirectSettling}, now, now).Order("lease_until, id").Limit(limit).Find(&rows).Error; err != nil {
		return err
	}
	var failures []error
	for i := range rows {
		if e := ctx.Err(); e != nil {
			return errors.Join(append(failures, e)...)
		}
		row := &rows[i]
		// 领取回收任务只调整下次检查时间，永远不能续期原发送权。
		// 先短时登记再处理，原行已结算或其他实例接手就跳过。
		one, cancel := context.WithTimeout(ctx, time.Second)
		claim := DB.WithContext(one).Model(&DirectOperation{}).
			Where("id=? AND state=? AND fence=? AND lease_until=? AND recovery_after<=?", row.ID, row.State, row.Fence, row.LeaseUntil, now).
			UpdateColumn("recovery_after", now+30000)
		if claim.Error != nil || claim.RowsAffected == 0 {
			cancel()
			if claim.Error != nil {
				failures = append(failures, &directRecoveryFailure{id: row.ID, cause: claim.Error})
			}
			continue
		}
		if row.State == DirectSettling {
			err = applyDirectSettlement(one, row)
		} else {
			err = stopDirectOperation(one, row, true)
		}
		cancel()
		if err != nil {
			failures = append(failures, &directRecoveryFailure{id: row.ID, cause: err})
			continue
		}
		if row.State == DirectReview {
			logger.LogWarn(ctx, common.LogText("direct operation needs review: operation_id=%d", row.ID))
		}
	}
	return errors.Join(failures...)
}

// 仅供当前调用令牌按原单查询，不通过缓存推断资金终态。
func LookupDirectOperation(userID, tokenID int, requestID string) (*DirectOperation, error) {
	if userID <= 0 || tokenID <= 0 || !directRequestID.MatchString(requestID) {
		return nil, ErrDirectOperationInvalid
	}
	var op DirectOperation
	err := DB.Where("user_id=? AND token_id=? AND request_id=?", userID, tokenID, requestID).Take(&op).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if op.RequestID != requestID {
		return nil, nil
	}
	return &op, nil
}

func StartDirectOperationRecovery(parent context.Context) func() {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				round, stop := context.WithTimeout(ctx, 5*time.Second)
				err := RecoverDirectOperations(round, 50)
				stop()
				if err != nil && ctx.Err() == nil {
					logger.LogWarn(ctx, directRecoveryLog("settlement", err))
				}
				logRound, doneLogs := context.WithTimeout(ctx, 5*time.Second)
				logErr := ProjectDirectOperationLogs(logRound, 50)
				doneLogs()
				if logErr != nil && ctx.Err() == nil {
					logger.LogWarn(ctx, directRecoveryLog("log", logErr))
				}
				timer.Reset(15 * time.Second)
			}
		}
	}()
	return func() { cancel(); <-done }
}
