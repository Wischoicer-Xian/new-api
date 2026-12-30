package model

import (
	"context"

	"gorm.io/gorm"
)

// BeginHour 在整点后第一帧放行前划分统计区间。先确认旧帧，再移交旧许可中尚未
// 使用的样本和对应的整秒预留。只重排这一笔内的金额，不触碰钱包，不扩大或延长许可。
func (s *ASRStore) BeginHour(ctx context.Context, sent map[string]int64) error {
	return s.update(ctx, false, func(tx *gorm.DB, l *asrLedger) error {
		if l.g.State != "active" || l.g.GrantUntil <= l.now {
			return ErrASRRevoked
		}
		if err := l.checkReserved(tx); err != nil {
			return err
		}
		if err := l.progress(tx, sent, false); err != nil {
			return err
		}
		for i, parts := range l.parts {
			if err := l.rollHour(tx, parts, l.lines[i].QuotaPerSecond); err != nil {
				return err
			}
		}
		return l.save(tx)
	})
}

func (l *asrLedger) rollHour(tx *gorm.DB, parts []ASRSegment, rate int64) error {
	hour := l.now / asrHour * asrHour
	split := -1
	for i, p := range parts {
		if p.ConfirmedEnd > p.StartSample && p.ConfirmedEnd < p.AuthorizedEnd && p.HourStart < hour {
			split = i
			break
		}
	}
	// 如果已有随后的一段（例如切换到钱包），倒序让出新行的序号。
	for i := len(parts) - 1; i >= 0; i-- {
		p := parts[i]
		if p.ConfirmedEnd == p.AuthorizedEnd {
			continue
		}
		dirty := false
		if split >= 0 && i > split {
			p.SegmentSeq++
			dirty = true
		}
		if i != split && p.HourStart < hour {
			p.HourStart = hour
			dirty = true
		}
		if !dirty && i != split {
			continue
		}
		p.Revision++
		p.UpdatedAt = l.now
		next := p
		if i == split {
			// 跨整点的一秒随首个样本归入前一小时。两段都要等最终用量，不能提前结清。
			held, err := asrIntervalCost(p.StartSample, p.ConfirmedEnd, rate)
			if err != nil {
				return err
			}
			p.AuthorizedEnd, p.Reserved = p.ConfirmedEnd, held
		}
		if err := tx.Model(&ASRSegment{}).Where("id=?", p.ID).Select("*").Updates(&p).Error; err != nil {
			return err
		}
		if i == split {
			next.ID, next.SegmentSeq, next.Revision = 0, p.SegmentSeq+1, 1
			next.StartSample = p.ConfirmedEnd
			next.Reserved, next.Charged = next.Reserved-p.Reserved, 0
			next.HourStart, next.CreatedAt = hour, l.now
			if next.Reserved < 0 {
				return ErrASRInvalid
			}
			if err := tx.Create(&next).Error; err != nil {
				return err
			}
		}
	}
	return nil
}
