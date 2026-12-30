package model

import (
	"context"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"gorm.io/gorm"
)

// ASRReviewDecision 以原单和已审核的实发位置处置冻结部分，不接受金额、任意退款对象或正文。
type ASRReviewDecision struct {
	GroupRequestID, RequestID                      string
	OwnerID, TokenID                               int
	ConfirmedSamples, PossibleSamples, SentSamples int64
	EvidenceDigest                                 string
}

// ResolveReviewedASRStream 与普通原单核账共用管理身份约束，仅供受信后台调用。
// 结论、管理会话对应的操作者、证据摘要和扣退在同一事务内写入。已结单不允许补扣。
func ResolveReviewedASRStream(ctx context.Context, actor AuthSessionIdentity, d ASRReviewDecision) error {
	if actor.UserID <= 0 || actor.UserID == d.OwnerID || actor.SessionID == "" || strings.HasPrefix(actor.SessionID, "pat:") ||
		d.OwnerID <= 0 || d.TokenID <= 0 || !asrID.MatchString(d.GroupRequestID) || !asrID.MatchString(d.RequestID) ||
		!directOperationID.MatchString(d.EvidenceDigest) || d.EvidenceDigest == strings.Repeat("0", 64) ||
		d.ConfirmedSamples < 0 || d.SentSamples < d.ConfirmedSamples || d.SentSamples > d.PossibleSamples ||
		d.PossibleSamples-d.ConfirmedSamples > asrHz {
		return ErrASRInvalid
	}
	if DB == nil {
		return ErrASRUnavailable
	}
	var g ASRGroup
	if err := DB.WithContext(ctx).Where("group_request_id=? AND owner_id=? AND token_id=?", d.GroupRequestID, d.OwnerID, d.TokenID).Take(&g).Error; err != nil {
		return err
	}
	s := ASRStore{cfg: ASRConfig{OwnerID: d.OwnerID, TokenID: d.TokenID, ProductCode: g.ProductCode, GroupRequestID: d.GroupRequestID}, fence: g.Fence}
	return s.update(ctx, true, func(tx *gorm.DB, l *asrLedger) error {
		if err := ValidateAuthSessionWithTx(tx, actor); err != nil {
			return err
		}
		var admin User
		if err := tx.Select("role").Take(&admin, "id=?", actor.UserID).Error; err != nil {
			return err
		}
		if admin.Role != common.RoleAdminUser && admin.Role != common.RoleRootUser {
			return ErrASRRevoked
		}
		if _, err := LookupASRIdentity(tx, g.OwnerID, g.TokenID, g.ProductCode); err != nil {
			return err
		}
		for i := range l.lines {
			r := &l.lines[i]
			if r.RequestID != d.RequestID {
				continue
			}
			if d.ConfirmedSamples != r.ReviewFrom || d.PossibleSamples != r.ReviewThrough || r.ReviewThrough > r.AuthorizedEnd {
				return ErrASRConflict
			}
			if r.ReviewedAt != 0 {
				if r.State == "closed" && r.ReviewActorID == actor.UserID && r.ReviewEvidence == d.EvidenceDigest && r.DurableEnd == d.SentSamples {
					return nil
				}
				return ErrASRConflict
			}
			if l.g.State != asrReviewHold || r.State != asrReviewHold || r.BillingBasis != asrReviewHold ||
				r.DurableEnd != d.ConfirmedSamples || r.ReviewActorID != 0 || r.ReviewEvidence != "" {
				return ErrASRConflict
			}
			r.ReviewedAt, r.ReviewActorID, r.ReviewEvidence = l.now, actor.UserID, d.EvidenceDigest
			r.DurableEnd = d.SentSamples
			if err := r.measure(asrlive.Meter{}, false); err != nil {
				return err
			}
			refunds := newASRRefunds()
			if err := l.settleLine(tx, i, refunds); err != nil {
				return err
			}
			if err := l.account.apply(tx, refunds.amounts, refunds.periods, l.now); err != nil {
				return err
			}
			// 另一条路可能已经投递消费日志，不把旧快照写回。
			r.Revision++
			r.UpdatedAt = l.now
			saved := tx.Model(&ASRStream{}).Where("id=? AND state=?", r.ID, asrReviewHold).Select("*").Updates(r)
			if saved.Error != nil {
				return saved.Error
			}
			if saved.RowsAffected != 1 {
				return ErrASRConflict
			}
			for _, other := range l.lines {
				if other.State != "closed" {
					return asrSaveGroup(tx, &l.g, l.now)
				}
			}
			l.g.State, l.g.ClosedAt = "closed", l.now
			return asrSaveGroup(tx, &l.g, l.now)
		}
		return ErrASRNotFound
	})
}
