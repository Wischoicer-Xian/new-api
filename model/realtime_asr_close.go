package model

import (
	"context"
	"errors"
	"strings"

	"gorm.io/gorm"
)

func (s *ASRStore) Close(ctx context.Context, sent map[string]int64, reason string) error {
	return s.close(ctx, sent, reason, false, false)
}

// Seal 在最后一帧之后结清所有区间，归还未使用的预留。收尾只能接收旧结果。
func (s *ASRStore) Seal(ctx context.Context, sent map[string]int64, reason string) error {
	return s.close(ctx, sent, reason, false, true)
}

func (s *ASRStore) close(ctx context.Context, sent map[string]int64, reason string, expired, drain bool) error {
	return s.update(ctx, true, func(tx *gorm.DB, l *asrLedger) error {
		g := &l.g
		if g.State == "closed" {
			return nil
		}
		if expired && g.LeaseUntil > l.now {
			return nil
		}
		// 原单的托管归属必须匹配。撤销或暂停开流仍允许结清这里记录的预留。
		if _, err := LookupASRIdentity(tx, g.OwnerID, g.TokenID, g.ProductCode); err != nil {
			return err
		}
		if g.State == "draining" {
			if drain {
				return nil
			}
			g.State = "closed"
			g.ClosedAt = l.now
			if !expired && len(reason) <= 48 && asrID.MatchString(reason) {
				g.StopReason = reason
			}
			return asrSaveGroup(tx, g, l.now)
		}
		if drain && g.State != "active" {
			return ErrASRRevoked
		}
		if g.State != "active" {
			for _, n := range sent {
				if n != 0 {
					return ErrASRInvalid
				}
			}
		}
		if err := l.progress(tx, sent, true); err != nil {
			return err
		}
		amounts := map[int]int64{}
		periods := map[int]int64{}
		for i := range l.lines {
			r := &l.lines[i]
			for j := range l.parts[i] {
				p := &l.parts[i][j]
				p.Released = p.Reserved - p.Charged
				if p.Released < 0 {
					return ErrASRUnavailable
				}
				amounts[p.SubscriptionID] -= p.Released
				periods[p.SubscriptionID] = p.FundingPeriod
				r.Released += p.Released
				p.SettledAt = l.now
				p.State = "closed"
				if err := tx.Model(&ASRSegment{}).Where("id=?", p.ID).Select("*").Updates(p).Error; err != nil {
					return err
				}
			}
			if r.Reserved != r.Charged+r.Released || r.Uncovered != 0 {
				return ErrASRUnavailable
			}
			r.State = "closed"
			r.ClosedAt = l.now
			r.ProjectionState = "pending"
			if r.DurableEnd > 0 {
				if err := tx.Unscoped().Model(&User{}).Where("id=?", g.OwnerID).Updates(map[string]any{"used_quota": gorm.Expr("used_quota + ?", r.Charged), "request_count": gorm.Expr("request_count+1")}).Error; err != nil {
					return err
				}
				if err := tx.Model(&Channel{}).Where("id=?", r.ChannelID).UpdateColumn("used_quota", gorm.Expr("used_quota + ?", r.Charged)).Error; err != nil {
					return err
				}
			}
		}
		if err := l.account.apply(tx, amounts, periods, l.now); err != nil {
			return err
		}
		if len(reason) > 48 || !asrID.MatchString(reason) {
			reason = "STOPPED"
		}
		g.State = "closed"
		g.ClosedAt = l.now
		if drain {
			g.State = "draining"
			g.ClosedAt = 0
			g.LeaseUntil = l.now + 5000
		}
		g.StopReason = reason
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
				Pending: r.Reserved - r.Charged - r.Released,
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
