package model

import (
	"context"
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/relay/asrlive"
	"gorm.io/gorm"
)

func (s *ASRStore) Close(ctx context.Context, sent map[string]int64, reason string) error {
	return s.CloseMetered(ctx, sent, reason, nil)
}

// Seal 固定最后一个已送达的位置并收回发送权。等尾稿期间不提前结算或释放原资金。
func (s *ASRStore) Seal(ctx context.Context, sent map[string]int64, reason string) error {
	return s.finish(ctx, sent, reason, asrFinish{seal: true})
}

func (s *ASRStore) CloseMetered(ctx context.Context, sent map[string]int64, reason string, meters map[string]asrlive.Meter) error {
	return s.finish(ctx, sent, reason, asrFinish{meters: meters})
}

// Abandon 仅供请求结束且无法提供最终位置的兜底路径调用。不能用空终值覆盖活动请求。
func (s *ASRStore) Abandon(ctx context.Context) error {
	return s.finish(ctx, nil, "DISCONNECTED", asrFinish{abandoned: true})
}

type asrFinish struct {
	expired, seal, abandoned bool
	meters                   map[string]asrlive.Meter
}

func (s *ASRStore) finish(ctx context.Context, sent map[string]int64, reason string, mode asrFinish) error {
	return s.update(ctx, !mode.seal, func(tx *gorm.DB, l *asrLedger) error {
		g := &l.g
		if g.State == "closed" || g.State == asrReviewHold || mode.expired && g.LeaseUntil > l.now {
			return nil
		}
		if _, err := LookupASRIdentity(tx, g.OwnerID, g.TokenID, g.ProductCode); err != nil {
			return err
		}
		if mode.seal && g.State != "active" && g.State != "draining" {
			return ErrASRRevoked
		}
		if g.State != "active" {
			for _, r := range l.lines {
				if end, ok := sent[r.Source]; ok && end != r.DurableEnd {
					return ErrASRInvalid
				}
			}
		}
		if err := l.progress(tx, sent, true); err != nil {
			return err
		}
		if g.State == "draining" && mode.seal {
			return nil
		}
		if len(reason) > 48 || !asrID.MatchString(reason) {
			reason = "STOPPED"
		}
		if g.State != "draining" || !mode.expired && !mode.abandoned {
			g.StopReason = reason
		}
		if mode.seal {
			g.State = "draining"
			g.LeaseUntil = l.now + 5000
			return l.save(tx)
		}

		// 只有活动租期失联才有未落库的在途帧。已封口、未开流都没有这段敞口。
		interrupted := (mode.expired || mode.abandoned) && g.State == "active"
		refunds := newASRRefunds()
		g.State, g.ClosedAt = "closed", l.now
		for i := range l.lines {
			r := &l.lines[i]
			if err := r.measure(mode.meters[r.Source], interrupted); err != nil {
				return err
			}
			if r.BillingBasis == asrReviewHold {
				g.State, g.ClosedAt = asrReviewHold, 0
			}
			if err := l.settleLine(tx, i, refunds); err != nil {
				return err
			}
		}
		if err := l.account.apply(tx, refunds.amounts, refunds.periods, l.now); err != nil {
			return err
		}
		return l.save(tx)
	})
}

type ASRReceipt struct {
	RequestID      string             `json:"requestId"`
	GroupRequestID string             `json:"groupRequestId"`
	State          string             `json:"state"`
	Final          bool               `json:"final"`
	Revision       int64              `json:"revision"`
	Streams        []ASRReceiptStream `json:"streams"`
	Segments       []ASRReceiptPart   `json:"segments,omitempty"`
	NextCursor     int64              `json:"nextCursor,omitempty"`
}
type ASRReceiptStream struct {
	BillingBasis     string `json:"billingBasis"`
	BilledSeconds    int64  `json:"billedSeconds"`
	QuotaPerSecond   int64  `json:"quotaPerSecond"`
	NeedsReview      bool   `json:"needsReview"`
	RequestID        string `json:"requestId"`
	Source           string `json:"source"`
	ConfirmedSamples int64  `json:"confirmedSamples"`
	Reserved         int64  `json:"reserved"`
	Charged          int64  `json:"charged"`
	Released         int64  `json:"released"`
	Uncovered        int64  `json:"uncovered"`
	Pending          int64  `json:"pending"`
	SettledAt        string `json:"settledAt,omitempty"`
}
type ASRReceiptPart struct {
	RequestID    string `json:"requestId"`
	SegmentSeq   int64  `json:"segmentSeq"`
	Source       string `json:"source"`
	FundingType  string `json:"fundingType"`
	StartSample  int64  `json:"startSample"`
	ConfirmedEnd int64  `json:"confirmedEnd"`
	HourStart    string `json:"hourStart"`
	Reserved     int64  `json:"reserved"`
	Charged      int64  `json:"charged"`
	Released     int64  `json:"released"`
}

func GetASRReceipt(ctx context.Context, owner, token int, product, id string) (ASRReceipt, error) {
	return ASRReceiptPage(ctx, owner, token, product, id, 0, 0)
}

func ASRReceiptPage(ctx context.Context, owner, token int, product, id string, cursor, revision int64) (ASRReceipt, error) {
	var out ASRReceipt
	if owner <= 0 || token <= 0 || !asrProduct.MatchString(product) {
		return out, ErrASRNotFound
	}
	if !asrID.MatchString(id) || cursor < 0 || revision < 0 || cursor > 0 && revision == 0 {
		return out, ErrASRInvalid
	}
	if DB == nil {
		return out, ErrASRUnavailable
	}
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var g ASRGroup
		q := tx.Where("owner_id=? AND token_id=? AND product_code=?", owner, token, product)
		single := strings.HasPrefix(id, "asr-")
		if single {
			q = q.Where("id IN (?)", tx.Model(&ASRStream{}).Select("group_id").Where("request_id=?", id))
		} else {
			q = q.Where("group_request_id=?", id)
		}
		if err := q.Take(&g).Error; err != nil {
			return err
		}
		if g.ProductCode != product || !single && g.GroupRequestID != id {
			return ErrASRNotFound
		}
		if revision > 0 && revision != g.Revision {
			return ErrASRConflict
		}
		out = ASRReceipt{RequestID: id, GroupRequestID: g.GroupRequestID, State: g.State, Final: g.State == "closed", Revision: g.Revision, Streams: []ASRReceiptStream{}}
		lines, e := asrLines(tx, g.ID)
		if e != nil {
			return e
		}
		streamIDs := map[int64]ASRStream{}
		var ids []int64
		for _, r := range lines {
			if single && r.RequestID != id {
				continue
			}
			streamIDs[r.ID] = r
			ids = append(ids, r.ID)
			v := ASRReceiptStream{
				RequestID: r.RequestID, Source: r.Source, ConfirmedSamples: r.DurableEnd, Reserved: r.Reserved,
				Charged: r.Charged, Released: r.Released, Uncovered: r.Uncovered,
				Pending:      r.Reserved - r.Charged - r.Released,
				BillingBasis: r.BillingBasis, BilledSeconds: r.BilledSeconds, QuotaPerSecond: r.QuotaPerSecond, NeedsReview: r.NeedsReview,
			}
			if r.ClosedAt > 0 {
				v.SettledAt = asrUTCFromMillis(r.ClosedAt).Format("2006-01-02T15:04:05.000Z")
			}
			if v.Uncovered != 0 || v.Pending != 0 || r.State != "closed" {
				out.Final = false
			}
			out.Streams = append(out.Streams, v)
		}
		if single && len(ids) != 1 {
			return ErrASRNotFound
		}
		const page = 50
		var parts []ASRSegment
		if len(ids) > 0 {
			if e = tx.Where("stream_id IN ? AND id>?", ids, cursor).Order("id").Limit(page + 1).Find(&parts).Error; e != nil {
				return e
			}
		}
		if len(parts) > page {
			parts = parts[:page]
			out.NextCursor = parts[page-1].ID
		}
		for _, p := range parts {
			r := streamIDs[p.StreamID]
			out.Segments = append(out.Segments, ASRReceiptPart{
				RequestID: r.RequestID, SegmentSeq: p.SegmentSeq, Source: r.Source, FundingType: p.FundingType,
				StartSample: p.StartSample, ConfirmedEnd: p.ConfirmedEnd,
				HourStart: asrUTCFromMillis(p.HourStart).Format("2006-01-02T15:04:05Z"), Reserved: p.Reserved,
				Charged: p.Charged, Released: p.Released,
			})
		}
		// READ COMMITTED 下禁止混读两个修订。
		var current ASRGroup
		if e = tx.Select("revision").First(&current, g.ID).Error; e != nil {
			return e
		}
		if current.Revision != g.Revision {
			return ErrASRConflict
		}
		return nil
	})
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = ErrASRNotFound
	}
	if err != nil {
		return ASRReceipt{}, err
	}
	return out, nil
}
