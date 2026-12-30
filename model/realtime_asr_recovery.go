package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"gorm.io/gorm"
)

// ReapASR 限批回收租期已结束的组。结算事务再次核验租期、代次和属主，沿用已落库位置。
func ReapASR(ctx context.Context, limit int) error {
	if limit <= 0 || limit > 200 {
		return ErrASRInvalid
	}
	if common.BatchUpdateEnabled {
		return ErrASRUnavailable
	}
	db := DB.WithContext(ctx)
	due, err := asrNow(db)
	if err != nil {
		logger.LogError(ctx, common.LogText("ASR recovery clock read failed: error=%v", err))
		return fmt.Errorf("read ASR recovery clock: %w", err)
	}
	var groups []ASRGroup
	if err = db.Where("state IN ? AND lease_until <= ? AND (recovery_after IS NULL OR recovery_after <= ?)",
		[]string{"pending", "open", "preparing", "active", "draining"}, due, due).
		Order("CASE WHEN recovery_after > lease_until THEN recovery_after ELSE lease_until END, id").
		Limit(limit).Find(&groups).Error; err != nil {
		logger.LogError(ctx, common.LogText("ASR recovery queue read failed: error=%v", err))
		return fmt.Errorf("list expired ASR groups: %w", err)
	}

	var failures []error
	for _, g := range groups {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		// 先持久化下次可尝试时间。坏单、超时或认领后进程退出都让后续原单继续排账。
		attempts := max(g.RecoveryAttempts, 0)
		retryAt := due + asrRetryDelay(attempts).Milliseconds()
		claim := db.Session(&gorm.Session{SkipDefaultTransaction: true}).Model(&ASRGroup{}).
			Where("id = ? AND state = ? AND fence = ? AND revision = ? AND lease_until <= ? AND (recovery_after IS NULL OR recovery_after <= ?)",
				g.ID, g.State, g.Fence, g.Revision, due, due).
			UpdateColumns(map[string]any{
				"recovery_after": retryAt, "recovery_attempts": min(attempts, math.MaxInt-1) + 1,
			})
		if claim.Error != nil {
			logger.LogWarn(ctx, common.LogText("ASR group recovery claim failed: group_request_id=%q group_id=%d error=%v",
				g.GroupRequestID, g.ID, claim.Error))
			failures = append(failures, fmt.Errorf("claim ASR recovery group_request_id=%q: %w", g.GroupRequestID, claim.Error))
			continue
		}
		if claim.RowsAffected != 1 {
			continue
		}

		start := time.Now()
		st := ASRStore{cfg: ASRConfig{OwnerID: g.OwnerID, TokenID: g.TokenID, ProductCode: g.ProductCode, GroupRequestID: g.GroupRequestID}, fence: g.Fence}
		if err := st.close(ctx, nil, "LEASE_EXPIRED", true, false); err != nil {
			logger.LogWarn(ctx, common.LogText("ASR group recovery pending: group_request_id=%q group_id=%d user_id=%d token_id=%d duration_ms=%d recovery_after=%d error=%v",
				g.GroupRequestID, g.ID, g.OwnerID, g.TokenID, time.Since(start).Milliseconds(), retryAt, err))
			failures = append(failures, fmt.Errorf("recover ASR group_request_id=%q: %w", g.GroupRequestID, err))
			continue
		}
		logger.LogInfo(ctx, common.LogText("ASR group recovery completed: group_request_id=%q group_id=%d user_id=%d token_id=%d duration_ms=%d",
			g.GroupRequestID, g.ID, g.OwnerID, g.TokenID, time.Since(start).Milliseconds()))
	}
	return errors.Join(failures...)
}

func asrRetryDelay(attempts int) time.Duration {
	return min((10*time.Second)<<min(max(attempts, 0), 5), 5*time.Minute)
}
