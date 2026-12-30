package service

import "github.com/QuantumNous/new-api/model"

// 拒绝发生在取得执行权之前。原因、金额、资金归属或发送痕迹有矛盾时不能出具零扣凭据。
func validDirectRejection(op *model.DirectOperation) bool {
	return (op.Disposition == "insufficient_funds" || op.Disposition == "token_limit") &&
		op.Reserved == 0 && op.Charged == 0 && op.Applied == 0 && op.ExpiredRelease == 0 && op.Uncovered == 0 &&
		!op.PeriodChanged && op.Funding == "" && op.SubscriptionID == 0 && op.Period == 0 &&
		op.SubscriptionTotal == 0 && op.SubscriptionUsed == 0 && !op.Trusted &&
		op.ChannelID == 0 && !op.Billable && op.LogState == "" && op.LeaseUntil == 0 && op.RecoveryAfter == 0 &&
		op.ReviewActorID == 0 && op.ReviewEvidence == "" && op.ReviewedAt == 0
}

// 仅有消费日志并不证明事务已结清。原令牌按普通请求号查询，以主库操作为准。
// 尚未写入日志时仍给出同一分录号，方便后续按原单核实，绝不凭预留推算实扣。
func directOperationReceipt(op *model.DirectOperation) *TaskReceipt {
	id := op.RequestID
	view := &TaskReceipt{Object: "task_receipt", Subject: ReceiptSubject{Kind: ReceiptSubjectRequest, ID: id, RequestID: id}, Entries: []ReceiptEntry{}, Warnings: []string{}}
	s := ReceiptSettlement{PreQuota: quotaPtr(op.Reserved), Kind: ReceiptKindNone, AmountSource: ReceiptAmountLedger, RecordID: op.ID, UpdatedAt: op.UpdatedAt / 1000, Revision: 1}
	switch op.State {
	case model.DirectRejected:
		if !validDirectRejection(op) {
			s.State, s.NeedsReview, s.Revision = ReceiptStateManualReview, true, 3
			s.PreQuota = nil
			break
		}
		s.State, s.Kind, s.Reason = ReceiptStateRefunded, ReceiptKindRefund, op.Disposition
		s.Final, s.Authoritative, s.Revision = true, true, 4
		s.SettledAt = s.UpdatedAt
		s.FinalQuota, s.NetChargedQuota, s.RefundQuota = quotaPtr(0), quotaPtr(0), quotaPtr(0)
	case model.DirectSettled, model.DirectRefunded:
		s.State, s.Kind = ReceiptStateSettled, ReceiptKindCharge
		s.Final, s.Authoritative = true, true
		s.SettledAt = op.UpdatedAt / 1000
		// 旧期额度失效不产生到账退款。净消费与日志使用同一口径，令牌仍按完整用量计量。
		net := op.NetCharge()
		refunded := max(op.Reserved-op.Applied, 0)
		s.NetChargedQuota, s.FinalQuota = quotaPtr(net), quotaPtr(op.Charged)
		s.RefundQuota = quotaPtr(refunded)
		s.Clamped = net < op.Charged
		if op.PeriodChanged {
			s.Reason = "subscription_period_changed"
		}
		if op.ExpiredRelease > 0 {
			view.Warnings = append(view.Warnings, "subscription_release_expired")
		}
		if op.Uncovered > 0 {
			view.Warnings = append(view.Warnings, "subscription_quota_uncovered")
		}
		s.Revision = 4
		typ, quota := "consume", net
		if op.State == model.DirectRefunded {
			s.State, s.Kind = ReceiptStateRefunded, ReceiptKindRefund
			typ, quota = "refund", refunded
		}
		view.Entries = []ReceiptEntry{{EntryID: id + "#request", Stage: "request", RequestID: id, Type: typ, Quota: quota, CreatedAt: s.SettledAt}}
	case model.DirectReserved, model.DirectSending, model.DirectSettling:
		s.State = ReceiptStatePending
		if op.State == model.DirectSending {
			s.Revision = 2
		}
		if op.State == model.DirectSettling {
			s.Revision = 3
		}
	default:
		s.State, s.NeedsReview, s.Revision = ReceiptStateManualReview, true, 3
	}
	view.Settlement = s
	return view
}
