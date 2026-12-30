package model

import (
	"context"
	"errors"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"gorm.io/gorm"
)

// ProjectDirectOperationLogs 只补已结清超过一分钟的普通原单，给前台保留完整日志的机会。
// 日志状态独立于资金状态，补记时不重新结算、不更新用量计数。
func ProjectDirectOperationLogs(ctx context.Context, limit int) error {
	if limit <= 0 || limit > 200 {
		return ErrDirectOperationInvalid
	}
	if !common.LogConsumeEnabled {
		return nil
	}
	if DB == nil || LOG_DB == nil {
		return ErrDirectOperationInvalid
	}
	db := DB.WithContext(ctx)
	now, err := asrNow(db)
	if err != nil {
		return err
	}
	var rows []DirectOperation
	if err := db.Where("state = ? AND log_state IN ? AND updated_at < ? AND recovery_after <= ?",
		DirectSettled, []string{"pending", "sending"}, now-time.Minute.Milliseconds(), now).
		Order("updated_at, id").Limit(limit).Find(&rows).Error; err != nil {
		return err
	}
	var failures []error
	for _, op := range rows {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		if _, err := projectDirectOperationLog(ctx, op, nil); err != nil {
			failures = append(failures, &directRecoveryFailure{id: op.ID, cause: err})
		}
	}
	return errors.Join(failures...)
}

// 只允许原状态的持有者投递。已结原单的恢复时间仅用于隔开独立库写入和核查，
// 不能用更新时间作退避，否则会改变结清时刻和消费所属区间。
func setDirectLogState(db *gorm.DB, op DirectOperation, state string, retryAt int64) (bool, error) {
	res := db.Model(&DirectOperation{}).
		Where("id = ? AND request_id = ? AND state = ? AND log_state = ?", op.ID, op.RequestID, DirectSettled, op.LogState).
		UpdateColumns(map[string]any{"log_state": state, "recovery_after": retryAt})
	return res.RowsAffected == 1 && res.Error == nil, res.Error
}

func directLogReview(db *gorm.DB, op DirectOperation) error {
	changed, err := setDirectLogState(db, op, "review", 0)
	if err != nil || !changed {
		return err
	}
	return errors.New("direct consume log requires review")
}

// 订阅承担的净额可能低于计量上限，审计始终使用原单的计量值。
func (op DirectOperation) usageClamp() common.QuotaClamp {
	return common.QuotaClamp{Op: op.UsageOverflowOp, Kind: common.QuotaClampOverflow, Original: op.UsageOverflow, Clamped: op.Charged}
}

// 日志表的原号没有唯一约束。只接受同一已结原单的唯一消费，退款、重复或错单均待核。
func checkDirectLog(db *gorm.DB, op DirectOperation) (found, matches bool, err error) {
	var logs []Log
	err = db.Select("request_id", "user_id", "token_id", "channel_id", "type", "quota", "created_at", "other").
		Where("request_id = ? AND type IN ?", op.RequestID, []int{LogTypeConsume, LogTypeRefund}).
		Limit(2).Find(&logs).Error
	if err != nil || len(logs) == 0 {
		return false, false, err
	}
	var other struct {
		Admin struct {
			OperationID int64             `json:"direct_operation_id"`
			Saturation  common.QuotaClamp `json:"quota_saturation"`
		} `json:"admin_info"`
	}
	log := logs[0]
	return true, len(logs) == 1 && log.Type == LogTypeConsume && log.RequestId == op.RequestID &&
		log.UserId == op.UserID && log.TokenId == op.TokenID && log.ChannelId == op.ChannelID &&
		log.Quota == op.NetCharge() && log.CreatedAt == op.UpdatedAt/1000 &&
		common.UnmarshalJsonStr(log.Other, &other) == nil && other.Admin.OperationID == op.ID &&
		(op.UsageOverflowOp == "" || other.Admin.Saturation == op.usageClamp()), nil
}

// 返回值仅在本次实际新增并确认日志时为真，防止前台重复登记导出统计。
func projectDirectOperationLog(ctx context.Context, op DirectOperation, log *Log) (bool, error) {
	if op.State != DirectSettled || (op.LogState != "pending" && op.LogState != "sending") || !common.LogConsumeEnabled {
		return false, nil
	}
	db, logDB := DB.WithContext(ctx), LOG_DB.WithContext(ctx)
	if !directRequestID.MatchString(op.RequestID) || op.UserID <= 0 || op.TokenID <= 0 ||
		op.UpdatedAt < 1000 || op.UpdatedAt < op.CreatedAt || op.Model == "" ||
		op.Charged < 0 || op.Applied < 0 || op.Charged > common.MaxQuota || op.Applied > common.MaxQuota {
		return false, directLogReview(db, op)
	}
	if op.LogState == "pending" && !op.Billable && op.Charged == 0 {
		_, err := setDirectLogState(db, op, "", 0)
		return false, err
	}
	found, matches, err := checkDirectLog(logDB, op)
	if err != nil {
		return false, err
	}
	if found || op.LogState == "sending" {
		if !matches {
			return false, directLogReview(db, op)
		}
		_, err := setDirectLogState(db, op, "projected", 0)
		return false, err
	}
	if log == nil {
		// 中断后只补可由原单和原令牌确认的字段，不推断正文、上游号或业务归因。
		var token Token
		err := db.Unscoped().Select("hidden").Where("id = ? AND user_id = ?", op.TokenID, op.UserID).Take(&token).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, directLogReview(db, op)
		}
		if err != nil {
			return false, err
		}
		other := stampWischoicerBillingStage(NewLogOther(), common.WischoicerStageRequest)
		other.SetAdmin("direct_operation_id", op.ID)
		// 只按结算时落库的规则及计量值恢复，不使用当前费率重算，不推测原上游响应。
		if op.Disposition == "policy_fee" {
			other.MergePublic(map[string]any{"violation_fee": true, "violation_fee_code": string(types.ErrorCodeViolationFeeGrokCSAM), "fee_quota": op.Charged})
			if op.PolicyOverflow > 0 {
				clamp := common.QuotaClamp{Op: "QuotaFromDecimal", Kind: common.QuotaClampOverflow, Original: op.PolicyOverflow, Clamped: op.Charged}
				other.SetAdmin("quota_saturation", clamp.AuditMap())
			}
		} else if op.UsageOverflowOp != "" {
			clamp := op.usageClamp()
			other.SetAdmin("quota_saturation", clamp.AuditMap())
		}
		modelName := op.Model
		if token.Hidden {
			setLogOtherMappingIfAbsent(other, "upstream_model_name", op.Model)
			modelName = common.MaskedSystemModelAlias
		}
		log = &Log{UserId: op.UserID, TokenId: op.TokenID, Type: LogTypeConsume, ModelName: modelName, Other: other.JSONString()}
	}
	if log.Other == "" {
		return false, directLogReview(db, op)
	}
	log.RequestId, log.ChannelId = op.RequestID, op.ChannelID
	log.Quota, log.CreatedAt = op.NetCharge(), op.UpdatedAt/1000
	if DB == LOG_DB && !common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		var claimed bool
		err := db.Transaction(func(tx *gorm.DB) error {
			var err error
			claimed, err = setDirectLogState(tx, op, "projected", 0)
			if err != nil || !claimed {
				return err
			}
			return tx.Create(log).Error
		})
		return claimed && err == nil, err
	}

	// 先提交认领，再向独立日志库写一次。发送结果不明时保留 sending，恢复只读原号。
	now, err := asrNow(db)
	if err != nil {
		return false, err
	}
	claimed, err := setDirectLogState(db, op, "sending", now+time.Minute.Milliseconds())
	if err != nil || !claimed {
		return false, err
	}
	if err := logDB.Create(log).Error; err != nil {
		return false, err
	}
	op.LogState = "sending"
	_, matches, err = checkDirectLog(logDB, op)
	if err != nil {
		return false, err
	}
	if !matches {
		return false, directLogReview(db, op)
	}
	return setDirectLogState(db, op, "projected", 0)
}
