package model

import (
	"context"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// DirectReviewDecision 只携带已核实证据的摘要与原单快照，不接收正文、凭据或任意资金增减指令。
// 调用方须在受信后台核实证据，再从已认证的管理会话单独传入操作者身份。
type DirectReviewDecision struct {
	RequestID      string
	OperationID    string
	UserID         int
	TokenID        int
	SystemTokenID  int
	ChannelID      int
	Model          string
	Funding        string
	SubscriptionID int
	Period         int64
	Reserved       int
	EvidenceDigest string
	Action         string
	Actual         int
}

type directReviewDecision struct {
	DirectReviewDecision
	Actor AuthSessionIdentity
}

// ResolveReviewedDirectOperation 仅供内部核账，未注册为接口或常驻管理命令。
// 处理结果和依据与结算目标同时固化，二阶段失败仍可交给普通原单回收器处理。
func ResolveReviewedDirectOperation(ctx context.Context, actor AuthSessionIdentity, d DirectReviewDecision) error {
	if actor.UserID <= 0 || actor.UserID == d.UserID || actor.SessionID == "" || strings.HasPrefix(actor.SessionID, "pat:") ||
		!directOperationID.MatchString(d.EvidenceDigest) || d.EvidenceDigest == strings.Repeat("0", 64) ||
		!directOperationID.MatchString(d.OperationID) || d.Actual < 0 || d.Actual > common.MaxQuota {
		return ErrDirectOperationInvalid
	}
	switch d.Action {
	case "release":
		if d.Actual != 0 {
			return ErrDirectOperationInvalid
		}
	case "charge":
		if d.Actual == 0 {
			return ErrDirectOperationInvalid
		}
	default:
		return ErrDirectOperationInvalid
	}
	if d.UserID <= 0 || d.TokenID <= 0 || !directRequestID.MatchString(d.RequestID) {
		return ErrDirectOperationInvalid
	}
	var op DirectOperation
	err := DB.WithContext(ctx).Where("user_id=? AND token_id=? AND request_id=?", d.UserID, d.TokenID, d.RequestID).Take(&op).Error
	if err != nil {
		return directOperationOwnershipError(err)
	}
	if op.RequestID != d.RequestID || op.OperationID != d.OperationID {
		return ErrDirectOperationInvalid
	}
	return settleDirectOutcome(ctx, &op, d.Actual, d.Action == "charge", d.Action, &directReviewDecision{d, actor}, 0)
}

func (d *directReviewDecision) check(tx *gorm.DB, row *DirectOperation) error {
	if err := ValidateAuthSessionWithTx(tx, d.Actor); err != nil {
		return err
	}
	var actor User
	if err := tx.Select("role").Take(&actor, "id=?", d.Actor.UserID).Error; err != nil {
		return err
	}
	if actor.Role != common.RoleAdminUser && actor.Role != common.RoleRootUser {
		return ErrDirectOperationInvalid
	}
	if d.UserID != row.UserID || d.TokenID != row.TokenID || d.SystemTokenID != row.SystemTokenID ||
		d.RequestID != row.RequestID || d.OperationID != row.OperationID || d.ChannelID != row.ChannelID ||
		d.Model != row.Model || d.Funding != row.Funding || d.SubscriptionID != row.SubscriptionID ||
		d.Period != row.Period || d.Reserved != row.Reserved {
		return ErrDirectOperationInvalid
	}
	if row.State == DirectReview {
		if row.Disposition != "" || row.ReviewActorID != 0 || row.ReviewEvidence != "" || row.ReviewedAt != 0 {
			return ErrDirectOperationInvalid
		}
	} else if row.ReviewActorID != d.Actor.UserID || row.ReviewEvidence != d.EvidenceDigest || row.ReviewedAt == 0 {
		return ErrDirectOperationInvalid
	}
	return nil
}
