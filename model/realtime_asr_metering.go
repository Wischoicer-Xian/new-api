package model

import (
	"github.com/QuantumNous/new-api/relay/asrlive"
	"gorm.io/gorm"
)

const asrReviewHold = "review_hold"

// 实发位置只约束用量的上界。最终累计数已包含前一次定稿，不能跨事件相加。
// 缺失或越界的数字不是免费依据，也不允许突破已经担保的位置。
func (r *ASRStream) measure(m asrlive.Meter, interrupted bool) error {
	if r.DurableEnd < 0 || r.DurableEnd > r.AuthorizedEnd || r.AuthorizedEnd-r.DurableEnd > asrWindow || r.QuotaPerSecond <= 0 || r.Uncovered != 0 {
		return ErrASRInvalid
	}
	upper := asrSeconds(r.DurableEnd)
	switch {
	case r.DurableEnd == 0:
		r.BillingBasis = "zero_frames"
		r.BilledSeconds = 0
		r.NeedsReview = m.OutOfRange || m.Seconds != 0
	case !interrupted && m.Complete && !m.OutOfRange && m.RequestID == r.RequestID && m.Seconds > 0 && m.Seconds <= upper:
		r.BillingBasis = "provider_duration"
		r.BilledSeconds = m.Seconds
	default:
		r.BillingBasis = "sent_upper_bound"
		r.BilledSeconds = upper
		r.NeedsReview = true
	}
	if interrupted && r.AuthorizedEnd > r.DurableEnd {
		// 写出门限与检查点间至多一秒。只冻结尚未被已确认整秒覆盖的差额。
		end := r.DurableEnd + min(asrHz, r.AuthorizedEnd-r.DurableEnd)
		if asrSeconds(end) > upper {
			r.ReviewFrom, r.ReviewThrough = r.DurableEnd, end
			r.BillingBasis, r.NeedsReview = asrReviewHold, true
		}
	}
	return nil
}

type asrRefunds struct {
	amounts map[int]int64
	periods map[int]int64
}

func newASRRefunds() asrRefunds {
	return asrRefunds{map[int]int64{}, map[int]int64{}}
}

// 用量按连接的原始顺序分配。先用最早已担保的整秒，退款只归还多余部分的原资金。
// 待核单二次进入时只准处置原有冻结差额，不允许重新申请额度或追扣已释放部分。
func (l *asrLedger) settleLine(tx *gorm.DB, i int, refunds asrRefunds) error {
	r := &l.lines[i]
	planned, err := asrIntervalCost(0, r.AuthorizedEnd, r.QuotaPerSecond)
	if err != nil {
		return err
	}
	if planned != r.Reserved || r.BilledSeconds < 0 || r.BilledSeconds > asrSeconds(r.DurableEnd) || r.DurableEnd > r.AuthorizedEnd || r.Uncovered != 0 {
		return ErrASRInvalid
	}
	due := r.BilledSeconds * r.QuotaPerSecond
	var held int64
	if r.BillingBasis == asrReviewHold {
		held, err = asrIntervalCost(r.DurableEnd, r.ReviewThrough, r.QuotaPerSecond)
		if err != nil {
			return err
		}
		if held <= 0 || r.ReviewThrough > r.AuthorizedEnd {
			return ErrASRInvalid
		}
	}
	if r.Charged > due || r.Released > r.Reserved-due-held {
		return ErrASRInvalid
	}
	remaining, pending := due, held
	var cursor, priorCharge, priorRelease, priorReserved int64
	for j := range l.parts[i] {
		p := &l.parts[i][j]
		if p.StartSample != cursor || p.AuthorizedEnd > r.AuthorizedEnd || p.Uncovered != 0 {
			return ErrASRInvalid
		}
		expected, e := asrIntervalCost(cursor, p.AuthorizedEnd, r.QuotaPerSecond)
		if e != nil {
			return e
		}
		if expected != p.Reserved || p.Charged < 0 || p.Released < 0 {
			return ErrASRInvalid
		}
		cursor = p.AuthorizedEnd
		priorCharge += p.Charged
		priorRelease += p.Released
		priorReserved += p.Reserved
		charge := min(remaining, p.Reserved)
		freeze := min(pending, p.Reserved-charge)
		remaining -= charge
		pending -= freeze
		release := p.Reserved - charge - freeze
		if charge < p.Charged || release < p.Released {
			return ErrASRInvalid
		}
		if d := release - p.Released; d > 0 {
			if prev, ok := refunds.periods[p.SubscriptionID]; ok && prev != p.FundingPeriod {
				return ErrASRInvalid
			}
			refunds.amounts[p.SubscriptionID] -= d
			refunds.periods[p.SubscriptionID] = p.FundingPeriod
		}
		p.Charged, p.Released = charge, release
		p.ConfirmedEnd = max(p.StartSample, min(r.DurableEnd, p.AuthorizedEnd))
		p.Revision++
		p.UpdatedAt = l.now
		if held == 0 {
			p.SettledAt, p.State = l.now, "closed"
		}
		if err := tx.Model(&ASRSegment{}).Where("id=? AND state=?", p.ID, "open").Select("*").Updates(p); err.Error != nil {
			return err.Error
		} else if err.RowsAffected != 1 {
			return ErrASRConflict
		}
	}
	if cursor != r.AuthorizedEnd || remaining != 0 || pending != 0 || priorCharge != r.Charged || priorRelease != r.Released || priorReserved != r.Reserved {
		return ErrASRInvalid
	}
	r.Charged, r.Released = due, r.Reserved-due-held
	if held != 0 {
		r.State = asrReviewHold
		return nil
	}
	r.State, r.ClosedAt, r.ProjectionState = "closed", l.now, "pending"
	if r.DurableEnd == 0 {
		return nil
	}
	if err := tx.Unscoped().Model(&User{}).Where("id=?", l.g.OwnerID).Updates(map[string]any{"used_quota": gorm.Expr("used_quota + ?", r.Charged), "request_count": gorm.Expr("request_count+1")}).Error; err != nil {
		return err
	}
	return tx.Model(&Channel{}).Where("id=?", r.ChannelID).UpdateColumn("used_quota", gorm.Expr("used_quota + ?", r.Charged)).Error
}
