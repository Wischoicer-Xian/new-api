package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

var (
	directOperationID = regexp.MustCompile("^[a-f0-9]{64}$")
	directRequestID   = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")
)

const (
	// 准备阶段过期后禁止旧执行者发送。发送后超时只标记待核。
	operationPrepareLease = 90 * time.Second
	operationSendLease    = 10 * time.Minute
)

// 原令牌归属和余额仍由资金事务核实。缓存只同步预先取得的代次。
func operationCache(ctx context.Context, op *DirectOperation) (directQuotaCache, error) {
	if !common.RedisEnabled || common.RDB == nil {
		return directQuotaCache{}, nil
	}
	var token Token
	if err := DB.WithContext(ctx).Unscoped().Select("id", "key").Where("id = ? AND user_id = ?", op.TokenID, op.UserID).Take(&token).Error; err != nil {
		return directQuotaCache{}, err
	}
	return captureDirectQuotaCache(op.UserID, &SettlementToken{ID: op.TokenID, Key: token.Key}), nil
}

func syncOperation(cache directQuotaCache, op *DirectOperation, delta int, err error) {
	if delta == 0 && !errors.Is(err, ErrSettlementCommitUnknown) {
		return
	}
	if op.Funding == "subscription" {
		cache.wallet = nil
	}
	cache.finish(int64(delta), err)
}

// MySQL 不能预编译保存点指令。只对这两条固定语句使用同一事务的原连接，保留执行错误。
func directReservePoint(tx *gorm.DB, restore bool) error {
	query := "SAVEPOINT direct_reserve"
	if restore {
		query = "ROLLBACK TO SAVEPOINT direct_reserve"
	}
	conn := tx.Statement.ConnPool
	if prepared, ok := conn.(*gorm.PreparedStmtTX); ok {
		conn = prepared.Tx
	}
	_, err := conn.ExecContext(tx.Statement.Context, query)
	return err
}

// CreateDirectOperation 先争取账户内的唯一操作号，再在同一事务中占用令牌与资金。
// 重复请求只能获得相同令牌的原单号，绝不返回可用于继续执行的凭据。
func CreateDirectOperation(op *DirectOperation, amount int, preference string, threshold float64) error {
	if op == nil || op.UserID <= 0 || op.TokenID <= 0 || !directOperationID.MatchString(op.OperationID) || !directRequestID.MatchString(op.RequestID) || op.Model == "" || len(op.Model) > 256 || amount < 0 || amount > common.MaxQuota {
		return ErrDirectOperationInvalid
	}
	row := DirectOperation{UserID: op.UserID, TokenID: op.TokenID, OperationID: op.OperationID, RequestID: op.RequestID, Model: op.Model, Fence: common.GetUUID(), State: DirectReserved}
	cache, err := operationCache(context.Background(), &row)
	if err != nil {
		return err
	}
	var denied error
	err = settlementTransaction(func(tx *gorm.DB) error {
		if err := tx.Create(&row).Error; err != nil {
			if isWischoicerDuplicateKeyErr(err) {
				return ErrDirectOperationDuplicate
			}
			return err
		}
		// 预扣拒绝也需要一份可按原号核实的结果。先建立保存点，不能让部分变动随拒绝凭据提交。
		if err := directReservePoint(tx, false); err != nil {
			return err
		}
		if err := reserveOperationFunds(tx, &row, amount, preference, threshold); err != nil {
			switch err {
			case ErrDirectOperationFunds, ErrDirectOperationToken:
				if rollbackErr := directReservePoint(tx, true); rollbackErr != nil {
					return rollbackErr
				}
				// 仅保留通过账户和令牌核验的明确拒绝，数据库或归属异常一律回滚。
				account, checkErr := lockDirectOperationAccount(tx, &row)
				if checkErr != nil {
					return checkErr
				}
				row.SystemTokenID, row.CloudID = account.identity.TokenID, account.identity.CloudID
				row.State, row.Disposition = DirectRejected, "insufficient_funds"
				if err == ErrDirectOperationToken {
					row.Disposition = "token_limit"
				}
				denied = err
			default:
				return err
			}
		}
		now, err := asrNow(tx)
		if err != nil {
			return err
		}
		row.CreatedAt = now
		row.UpdatedAt = now
		if denied == nil {
			row.LeaseUntil = now + operationPrepareLease.Milliseconds()
		} else if row.Reserved != 0 || row.Funding != "" {
			return ErrDirectOperationInvalid
		}
		return persistOperation(tx, &row)
	})
	if errors.Is(err, ErrDirectOperationDuplicate) {
		var previous DirectOperation
		lookup := DB.Select("request_id", "token_id", "model").Where("user_id=? AND operation_id=?", op.UserID, op.OperationID).Take(&previous).Error
		if lookup != nil {
			return lookup
		}
		if previous.TokenID != op.TokenID || previous.Model != op.Model {
			return ErrDirectOperationInvalid
		}
		*op = DirectOperation{RequestID: previous.RequestID}
		return err
	}
	syncOperation(cache, &row, -row.Reserved, err)
	if err != nil {
		return err
	}
	if denied != nil {
		*op = DirectOperation{RequestID: row.RequestID}
		return denied
	}
	*op = row
	return nil
}

func persistOperation(tx *gorm.DB, row *DirectOperation) error {
	result := tx.Model(&DirectOperation{}).Where("id = ? AND fence = ?", row.ID, row.Fence).Select("*").Omit("id").Updates(row)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrDirectOperationInvalid
	}
	return nil
}

// 命令只能操作持有相同执行权的这一笔。锁后读取数据库时间，覆盖旧进程迟到的情况。
func updateDirectOperation(ctx context.Context, op *DirectOperation, funds bool, change func(*gorm.DB, *DirectOperation, int64) error) error {
	if op == nil || op.ID <= 0 || op.Fence == "" {
		return ErrDirectOperationInvalid
	}
	var cache directQuotaCache
	var err error
	if funds {
		cache, err = operationCache(ctx, op)
		if err != nil {
			return err
		}
	}
	var row DirectOperation
	var delta int
	committed := false
	err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if e := lockForUpdate(tx).Where("id=? AND fence=? AND user_id=? AND token_id=? AND operation_id=? AND request_id=?", op.ID, op.Fence, op.UserID, op.TokenID, op.OperationID, op.RequestID).Take(&row).Error; e != nil {
			return e
		}
		now, e := asrNow(tx)
		if e != nil {
			return e
		}
		before := row
		if e = change(tx, &row, now); e != nil {
			return e
		}
		if row == before {
			return nil
		}
		row.UpdatedAt = now
		if funds {
			delta = before.Reserved - row.Reserved
			if row.State == DirectSettled || row.State == DirectRefunded {
				delta = before.Reserved - row.Charged
			}
		}
		if e = persistOperation(tx, &row); e != nil {
			return e
		}
		committed = true
		return nil
	})
	if committed && err != nil {
		err = fmt.Errorf("%w: %w", ErrSettlementCommitUnknown, err)
	}
	if funds {
		syncOperation(cache, &row, delta, err)
	}
	if err == nil {
		*op = row
	}
	return err
}

func MarkDirectOperationSending(op *DirectOperation, channelID int) error {
	return updateDirectOperation(context.Background(), op, false, func(tx *gorm.DB, row *DirectOperation, now int64) error {
		if row.State != DirectReserved || row.LeaseUntil <= now {
			return ErrDirectOperationInvalid
		}
		if err := validateOperationFunds(tx, row); err != nil {
			return err
		}
		now, err := asrNow(tx)
		if err != nil {
			return err
		}
		if row.LeaseUntil <= now {
			return ErrDirectOperationInvalid
		}
		row.ChannelID = channelID
		row.State = DirectSending
		row.LeaseUntil = now + operationSendLease.Milliseconds()
		return nil
	})
}

func IncreaseDirectOperation(op *DirectOperation, target int) error {
	if target < 0 || target > common.MaxQuota {
		return ErrDirectOperationInvalid
	}
	return updateDirectOperation(context.Background(), op, true, func(tx *gorm.DB, row *DirectOperation, now int64) error {
		if row.State != DirectReserved || row.LeaseUntil <= now {
			return ErrDirectOperationInvalid
		}
		if target <= row.Reserved {
			return nil
		}
		if err := changeOperationFunds(tx, row, target, false); err != nil {
			return err
		}
		row.Trusted = false
		return nil
	})
}

// 收到确切用量先保存结算目标。进程在两次提交之间退出，回收器可按同一目标继续。
// 尚未获得用量的 sending 记录不会被当作零消费。
func FinishDirectOperation(op *DirectOperation, actual int, billable bool) error {
	return FinishDirectOperationWithClamp(op, actual, billable, nil)
}

// FinishDirectOperationWithClamp 将普通计量封顶证据和结算目标一起提交。不能从扣款金额推断封顶。
func FinishDirectOperationWithClamp(op *DirectOperation, actual int, billable bool, clamp *common.QuotaClamp) error {
	target := directSettlementTarget{charged: actual, billable: billable}
	if clamp != nil {
		if actual != common.MaxQuota || clamp.Clamped != actual || clamp.Kind != common.QuotaClampOverflow ||
			!(clamp.Original >= float64(actual)) {
			return ErrDirectOperationInvalid
		}
		switch clamp.Op {
		case "QuotaFromDecimal", "QuotaRound", "QuotaFromFloat":
			target.usageOverflowOp = clamp.Op
			target.usageOverflow = math.Min(math.MaxFloat64, clamp.Original)
		default:
			return ErrDirectOperationInvalid
		}
	}
	return target.settle(context.Background(), op, nil)
}

// ResolveDirectFailure 只接受明确的原请求免扣或既有收费规则。未知结果仍由 AbortDirectOperation 转入待核。
func ResolveDirectFailure(op *DirectOperation, reason string, amount int, clamp *common.QuotaClamp) error {
	var overflow float64
	if clamp != nil {
		if reason != "policy_fee" || amount != common.MaxQuota || clamp.Kind != common.QuotaClampOverflow || clamp.Op != "QuotaFromDecimal" ||
			clamp.Clamped != amount || !(clamp.Original >= float64(amount)) {
			return ErrDirectOperationInvalid
		}
		overflow = math.Min(math.MaxFloat64, clamp.Original)
	}
	switch reason {
	case "not_sent", "waived":
		if amount != 0 {
			return ErrDirectOperationInvalid
		}
	case "policy_fee":
		if amount <= 0 {
			return ErrDirectOperationInvalid
		}
	default:
		return ErrDirectOperationInvalid
	}
	return settleDirectOutcome(context.Background(), op, amount, amount > 0, reason, nil, overflow)
}

type directSettlementTarget struct {
	charged         int
	billable        bool
	disposition     string
	policyOverflow  float64
	usageOverflowOp string
	usageOverflow   float64
}

func settleDirectOutcome(ctx context.Context, op *DirectOperation, actual int, billable bool, disposition string, decision *directReviewDecision, overflow float64) error {
	target := directSettlementTarget{charged: actual, billable: billable, disposition: disposition, policyOverflow: overflow}
	return target.settle(ctx, op, decision)
}

func (target directSettlementTarget) settle(ctx context.Context, op *DirectOperation, decision *directReviewDecision) error {
	if target.charged < 0 || target.charged > common.MaxQuota {
		return ErrDirectOperationInvalid
	}
	err := updateDirectOperation(ctx, op, false, func(tx *gorm.DB, row *DirectOperation, now int64) error {
		if decision != nil {
			if err := decision.check(tx, row); err != nil {
				return err
			}
		}
		switch row.State {
		case DirectSettling, DirectSettled, DirectRefunded:
			if row.Disposition != target.disposition || row.PolicyOverflow != target.policyOverflow ||
				row.UsageOverflowOp != target.usageOverflowOp || row.UsageOverflow != target.usageOverflow ||
				row.Charged != target.charged || row.Billable != target.billable || row.State == DirectRefunded && target.disposition == "" {
				return ErrDirectOperationInvalid
			}
			return nil
		case DirectSending, DirectReview:
			// 进入待核后，原执行者失去结算权。迟到的自动结单、免扣和违规费均不得替代核账。
			if (row.State == DirectReview) != (decision != nil) {
				return ErrDirectOperationInvalid
			}
			if decision != nil {
				row.ReviewActorID = decision.Actor.UserID
				row.ReviewEvidence = decision.EvidenceDigest
				row.ReviewedAt = now
			}
			row.Disposition = target.disposition
			row.PolicyOverflow = target.policyOverflow
			row.UsageOverflowOp = target.usageOverflowOp
			row.UsageOverflow = target.usageOverflow
			row.State = DirectSettling
			row.Charged = target.charged
			row.Billable = target.billable
			row.LeaseUntil = now
			row.RecoveryAfter = 0
			return nil
		default:
			return ErrDirectOperationInvalid
		}
	})
	if err != nil || op.State != DirectSettling {
		return err
	}
	return applyDirectSettlement(ctx, op)
}

func applyDirectSettlement(ctx context.Context, op *DirectOperation) error {
	return updateDirectOperation(ctx, op, true, func(tx *gorm.DB, row *DirectOperation, _ int64) error {
		if row.State == DirectSettled || row.State == DirectRefunded {
			return nil
		}
		if row.State != DirectSettling {
			return ErrDirectOperationInvalid
		}
		if err := changeOperationFunds(tx, row, row.Charged, true); err != nil {
			return err
		}
		if row.Disposition == "release" || row.Disposition == "not_sent" || row.Disposition == "waived" {
			if row.Billable || row.Charged != 0 {
				return ErrDirectOperationInvalid
			}
			row.State = DirectRefunded
			row.LeaseUntil = 0
			return nil
		}
		if row.Billable || row.Charged > 0 {
			// 用户按净扣累计，令牌和渠道按原始计量累计。计数与原单在同一事务提交。
			result := tx.Unscoped().Model(&User{}).Where("id=?", row.UserID).Updates(map[string]any{"used_quota": gorm.Expr("used_quota + ?", row.NetCharge()), "request_count": gorm.Expr("request_count+1")})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return ErrDirectOperationInvalid
			}
			if row.ChannelID > 0 && row.Charged > 0 {
				if err := updateChannelUsedQuota(tx, row.ChannelID, row.Charged); err != nil {
					return err
				}
			}
		}
		if common.LogConsumeEnabled && (row.Billable || row.Charged > 0) {
			row.LogState = "pending"
		}
		row.State = DirectSettled
		row.LeaseUntil = 0
		return nil
	})
}

func AbortDirectOperation(op *DirectOperation) error {
	return stopDirectOperation(context.Background(), op, false)
}

func stopDirectOperation(ctx context.Context, op *DirectOperation, expiredOnly bool) error {
	return updateDirectOperation(ctx, op, true, func(tx *gorm.DB, row *DirectOperation, now int64) error {
		if expiredOnly && row.LeaseUntil > now {
			return nil
		}
		switch row.State {
		case DirectReserved:
			if err := changeOperationFunds(tx, row, 0, true); err != nil {
				return err
			}
			row.State = DirectRefunded
			row.LeaseUntil = 0
		case DirectSending:
			row.State = DirectReview
			row.LeaseUntil = 0
		}
		return nil
	})
}
