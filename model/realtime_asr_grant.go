package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// 只锁一组的活动分段。已结清的区间不参与续用。
type asrLedger struct {
	account asrAccount
	g       ASRGroup
	lines   []ASRStream
	now     int64
	parts   [][]ASRSegment
}

func (s *ASRStore) update(ctx context.Context, funds bool, fn func(*gorm.DB, *asrLedger) error) error {
	if DB == nil {
		return ErrASRUnavailable
	}
	var l asrLedger
	commit := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if funds {
			if e := l.account.lock(tx, s.cfg); e != nil {
				return e
			}
		}
		var e error
		if l.g, e = s.group(tx); e != nil {
			return e
		}
		if l.now, e = asrNow(tx); e != nil {
			return e
		}
		if l.lines, e = asrLines(tx, l.g.ID); e != nil {
			return e
		}
		l.parts = make([][]ASRSegment, len(l.lines))
		for i, r := range l.lines {
			if e = tx.Where("stream_id=? AND state=?", r.ID, "open").Order("segment_seq").Find(&l.parts[i]).Error; e != nil {
				return e
			}
		}
		if funds && common.UsingMainDatabase(common.DatabaseTypeMySQL) {
			if e = l.lockHeldASRSubscriptions(tx); e != nil {
				return e
			}
		}
		if e = fn(tx, &l); e != nil {
			return e
		}
		commit = true
		return nil
	})
	if err != nil && commit {
		l.account.invalidateCache()
		return ErrSettlementCommitUnknown
	}
	var clamp *common.QuotaClamp
	if errors.As(err, &clamp) {
		logger.LogWarn(ctx, common.LogText("ASR quota saturation request_id=%s op=%s kind=%s", s.cfg.GroupRequestID, clamp.Op, clamp.Kind))
		s.recordSaturation(ctx, &l.g, clamp)
		return fmt.Errorf("%w: %w", ErrASRUnavailable, clamp)
	}
	if err != nil {
		return err
	}
	return l.account.syncCache()
}

// 新增占用已回滚。只记录同一代联合授权的核查标记，关单仍按已确认的用量投递原单。
func (s *ASRStore) recordSaturation(ctx context.Context, g *ASRGroup, clamp *common.QuotaClamp) {
	data, err := common.Marshal(clamp.AuditMap())
	if err == nil {
		audit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 500*time.Millisecond)
		defer cancel()
		result := DB.WithContext(audit).Model(&ASRGroup{}).
			Where("id=? AND group_request_id=? AND fence=? AND revision=? AND state IN ?", g.ID, s.cfg.GroupRequestID, s.fence, g.Revision, []string{"open", "preparing", "active"}).
			UpdateColumns(map[string]any{"quota_saturation": string(data), "revision": gorm.Expr("revision + 1")})
		if result.Error == nil && result.RowsAffected == 1 {
			return
		}
	}
	logger.LogError(ctx, common.LogText("ASR quota saturation marker pending review request_id=%s", s.cfg.GroupRequestID))
}

// 同场同音源同价连续计算，资金来源只决定每个区间由谁支付。
// 提前预留下一段时，要取上一段的授权终点。若前一段未送完，后一段不会产生实扣。
func (l *asrLedger) tail(tx *gorm.DB, i int) (int64, error) {
	r := l.lines[i]
	if parts := l.parts[i]; len(parts) > 0 {
		prev := parts[len(parts)-1]
		return asrRemainder(prev.AuthorizedEnd-prev.StartSample, r.QuotaPerSecond, prev.FractionIn), nil
	}
	var last ASRSegment
	res := tx.Table("realtime_asr_segments AS p").Select("p.fraction_out").
		Joins("JOIN realtime_asr_streams AS s ON s.id=p.stream_id").
		Joins("JOIN realtime_asr_groups AS g ON g.id=s.group_id").
		Where("g.owner_id=? AND g.run_key=? AND g.product_code=? AND s.source=? AND s.price_key=? AND s.quota_per_second=? AND p.confirmed_end>p.start_sample",
			l.g.OwnerID, l.g.RunKey, l.g.ProductCode, r.Source, r.PriceKey, r.QuotaPerSecond).
		Order("g.epoch DESC, p.segment_seq DESC").Limit(1).Scan(&last)
	return last.FractionOut, res.Error
}

func asrRemainder(n, rate, carry int64) int64 {
	return (carry + (n%asrHz)*(rate%asrHz)) % asrHz
}

type asrOption struct {
	f      asrFunding
	part   ASRSegment
	extend bool
}

func (l *asrLedger) option(tx *gorm.DB, i int, f asrFunding) (asrOption, error) {
	line := l.lines[i]
	list := l.parts[i]
	if len(list) > 0 {
		last := list[len(list)-1]
		if last.SubscriptionID == f.id && last.FundingPeriod == f.period && last.AuthorizedEnd == line.AuthorizedEnd {
			return asrOption{f, last, true}, nil
		}
	}
	tail, err := l.tail(tx, i)
	if err != nil {
		return asrOption{}, err
	}
	var seq int64
	if len(list) > 0 {
		seq = list[len(list)-1].SegmentSeq
	} else if err = tx.Model(&ASRSegment{}).Select("COALESCE(MAX(segment_seq),0)").Where("stream_id=?", line.ID).Scan(&seq).Error; err != nil {
		return asrOption{}, err
	}
	kind := "subscription"
	if f.id == 0 {
		kind = "wallet"
	}
	return asrOption{f: f, part: ASRSegment{
		StreamID: line.ID, SegmentSeq: seq + 1, FundingType: kind, SubscriptionID: f.id,
		FundingPeriod: f.period, FundingUntil: f.until, StartSample: line.AuthorizedEnd,
		ConfirmedEnd: line.AuthorizedEnd, AuthorizedEnd: line.AuthorizedEnd, FractionIn: tail,
		FractionOut: tail, HourStart: l.now / asrHour * asrHour, State: "open", CreatedAt: l.now,
	}}, nil
}

func (o asrOption) amount(n, rate int64) (int64, error) {
	cost, err := asrCost(o.part.AuthorizedEnd-o.part.StartSample+n, rate, o.part.FractionIn, true)
	if err != nil {
		return 0, err
	}
	if cost < o.part.Reserved {
		return 0, ErrASRInvalid
	}
	return cost - o.part.Reserved, nil
}

// 同时计算两路能支付的完整短段，先临期来源，再在同一组合内二分最大长度。
func (l *asrLedger) plan(tx *gorm.DB, c ASRConfig, sources []asrFunding, remaining int64) ([]asrOption, int64, int64, error) {
	var choice []asrOption
	u := c.UnitSamples
	until := l.now + 5000
	token := l.account.token
	if token.ExpiredTime >= 0 {
		until = min(until, token.ExpiredTime*1000)
	}
	for _, parts := range l.parts {
		for _, p := range parts {
			if p.ConfirmedEnd < p.AuthorizedEnd {
				until = min(until, p.FundingUntil)
			}
		}
	}
	if until <= l.now {
		return nil, 0, 0, ErrASRRevoked
	}
	// 旧许可尚有覆盖，但暂时连一个完整计量单位都加不下。
	// 返回原上界和原截止时间，既不另扣，也不把尚未到续用点误作欠费。
	if remaining > 0 && min(asrWindow, (until-l.now)*16)-remaining < u {
		return nil, 0, min(until, l.g.GrantUntil), nil
	}
	// 达不到最小单位的零头不强行分成两笔。对称的双路如果都能用同一期，先平分。
	var candidates [][]asrOption
	for _, f := range sources {
		if f.available <= 0 || f.until <= l.now {
			continue
		}
		row := make([]asrOption, len(l.lines))
		for i := range row {
			o, e := l.option(tx, i, f)
			if e != nil {
				return nil, 0, 0, e
			}
			row[i] = o
		}
		candidates = append(candidates, row)
	}
	errReason := ErrASRCredits
	for _, first := range candidates {
		for _, second := range candidates {
			choice = []asrOption{first[0]}
			if len(l.lines) == 2 {
				choice = append(choice, second[1])
			}
			deadline := until
			for _, o := range choice {
				deadline = min(deadline, o.f.until)
			}
			maxUnits := (min(asrWindow, (deadline-l.now)*16) - remaining) / u
			low, high := int64(0), maxUnits
			for low < high {
				k := (low + high + 1) / 2
				var combined int64
				affordable := true
				for i, o := range choice {
					delta, err := o.amount(k*u, c.QuotaPerSecond)
					if err != nil {
						return nil, 0, 0, err
					}
					combined += delta
					if delta > o.f.available || i == 1 && o.f.id == choice[0].f.id && combined > o.f.available {
						affordable = false
					}
				}
				if affordable && !token.UnlimitedQuota && combined > int64(token.RemainQuota) {
					affordable = false
					errReason = ErrASRToken
				}
				if affordable {
					low = k
				} else {
					high = k - 1
				}
			}
			if low > 0 {
				return choice, low * u, deadline, nil
			}
			if len(l.lines) == 1 {
				break
			}
		}
	}
	return nil, 0, 0, errReason
}

func (l *asrLedger) checkFunding(sources []asrFunding) error {
	// 已预留的订阅一旦被作废，不能将原授权延续到新的钱包或订阅上。
	for _, parts := range l.parts {
		for _, p := range parts {
			if p.SubscriptionID == 0 || p.AuthorizedEnd == p.ConfirmedEnd {
				continue
			}
			valid := false
			for _, f := range sources {
				if f.id == p.SubscriptionID && f.period == p.FundingPeriod && f.until >= p.FundingUntil {
					valid = true
					break
				}
			}
			if !valid {
				return ErrASRRevoked
			}
		}
	}
	return nil
}

func (l *asrLedger) extend(tx *gorm.DB, c ASRConfig, remaining int64) (int64, error) {
	sources, err := l.account.sources(tx, l.now)
	if err != nil {
		return 0, err
	}
	if err = l.checkFunding(sources); err != nil {
		return 0, err
	}
	options, n, deadline, err := l.plan(tx, c, sources, remaining)
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return deadline, nil
	}
	amounts := map[int]int64{}
	periods := map[int]int64{}
	for i, o := range options {
		d, e := o.amount(n, c.QuotaPerSecond)
		if e != nil {
			return 0, e
		}
		p := o.part
		p.AuthorizedEnd += n
		p.Reserved += d
		p.UpdatedAt = l.now
		p.Revision++
		r := &l.lines[i]
		r.AuthorizedEnd += n
		total, err := common.QuotaFromDecimalStrict(decimal.NewFromInt(r.Reserved).Add(decimal.NewFromInt(d)))
		if err != nil {
			return 0, err
		}
		r.Reserved = int64(total)
		amounts[p.SubscriptionID] += d
		periods[p.SubscriptionID] = p.FundingPeriod
		if o.extend {
			err = tx.Model(&ASRSegment{}).Where("id=?", p.ID).Select("*").Updates(&p).Error
		} else {
			err = tx.Create(&p).Error
		}
		if err != nil {
			return 0, err
		}
	}
	if err = l.account.apply(tx, amounts, periods, l.now); err != nil {
		return 0, err
	}
	return min(deadline, l.now+(remaining+n+15)/16), nil
}

func (l *asrLedger) save(tx *gorm.DB) error {
	for i := range l.lines {
		r := &l.lines[i]
		r.Revision++
		r.UpdatedAt = l.now
		if err := tx.Model(&ASRStream{}).Where("id=?", r.ID).Select("*").Updates(r).Error; err != nil {
			return err
		}
	}
	return asrSaveGroup(tx, &l.g, l.now)
}

// Prepare 只锁一批有资金保障的样本。准备租期与送音许可独立，连接外部服务时不持锁。
func (s *ASRStore) Prepare(ctx context.Context) error {
	return s.update(ctx, true, func(tx *gorm.DB, l *asrLedger) error {
		if l.g.State != "open" || l.now >= l.g.LeaseUntil || len(l.lines) == 0 {
			return ErrASRRevoked
		}
		if err := l.account.authorize(tx, s.cfg, l.now); err != nil {
			return err
		}
		if _, err := l.extend(tx, s.cfg, 0); err != nil {
			return err
		}
		l.g.State = "preparing"
		// 上游配置至多等 6 秒，给超时关单预留 2 秒。
		l.g.LeaseUntil = l.now + 8000
		for i := range l.lines {
			l.lines[i].State = "preparing"
		}
		return l.save(tx)
	})
}

func (l *asrLedger) activate(tx *gorm.DB) (int64, error) {
	sources, err := l.account.sources(tx, l.now)
	if err != nil {
		return 0, err
	}
	if err = l.checkFunding(sources); err != nil {
		return 0, err
	}
	deadline := l.now + 5000
	// 建连完成后起算上限，独立核验凭证和原资金的绝对到期点。
	if l.account.token.ExpiredTime >= 0 {
		deadline = min(deadline, l.account.token.ExpiredTime*1000)
	}
	for i, r := range l.lines {
		if r.UpstreamID == "" || r.DurableEnd != 0 || r.AuthorizedEnd <= 0 || r.AuthorizedEnd > asrWindow || len(l.parts[i]) != 1 {
			return 0, ErrASRRevoked
		}
		if err := l.rollHour(tx, l.parts[i]); err != nil {
			return 0, err
		}
		deadline = min(deadline, l.now+(r.AuthorizedEnd+15)/16, l.parts[i][0].FundingUntil)
	}
	return deadline, nil
}

func (s *ASRStore) Grant(ctx context.Context, prev int64, sent map[string]int64) (asrlive.Grant, error) {
	var result asrlive.Grant
	start := time.Now()
	digest := fmt.Sprintf("%d:%d:%d", prev, sent["host"], sent["guest"])
	err := s.update(ctx, true, func(tx *gorm.DB, l *asrLedger) error {
		g := &l.g
		if g.State != "preparing" && g.State != "active" || g.LeaseUntil <= l.now || len(l.lines) == 0 || prev < 0 {
			return ErrASRRevoked
		}
		if g.GrantSeq > 0 && g.GrantUntil <= l.now {
			return ErrASRRevoked
		}
		if err := l.account.authorize(tx, s.cfg, l.now); err != nil {
			return err
		}
		if g.GrantSeq == prev+1 && g.GrantDigest == digest {
			// 重放只复核原许可尚未用完的订阅，不重新选资金来源、预占或延长截止时间。
			if err := l.checkReserved(lockForUpdate(tx)); err != nil {
				return err
			}
			result = asrlive.Grant{GrantSeq: g.GrantSeq, ExpiresAt: asrUTCFromMillis(g.GrantUntil), Streams: asrView(l.lines)}
			return nil
		}
		if prev != g.GrantSeq {
			return ErrASRConflict
		}
		var deadline int64
		var err error
		if g.State == "preparing" {
			for _, pos := range sent {
				if pos != 0 {
					return ErrASRInvalid
				}
			}
			deadline, err = l.activate(tx)
		} else {
			if err := l.progress(tx, sent, false); err != nil {
				return err
			}
			var remaining int64
			for _, r := range l.lines {
				remaining = max(remaining, r.AuthorizedEnd-r.DurableEnd)
			}
			deadline, err = l.extend(tx, s.cfg, remaining)
		}
		if err != nil {
			return err
		}
		now, err := asrNow(tx)
		if err != nil {
			return err
		}
		if now >= deadline || g.LeaseUntil <= now || time.Since(start) >= 5*time.Second {
			return ErrASRUnavailable
		}
		g.GrantSeq++
		g.GrantUntil = deadline
		g.GrantDigest = digest
		g.LeaseUntil = deadline + 5000
		g.State = "active"
		for i := range l.lines {
			l.lines[i].State = "active"
		}
		if err := l.save(tx); err != nil {
			return err
		}
		result = asrlive.Grant{GrantSeq: g.GrantSeq, ExpiresAt: asrUTCFromMillis(deadline), Streams: asrView(l.lines)}
		return nil
	})
	if err != nil {
		return asrlive.Grant{}, err
	}
	return result, nil
}

func (s *ASRStore) Checkpoint(ctx context.Context, sent map[string]int64) error {
	var invalidated error
	err := s.update(ctx, false, func(tx *gorm.DB, l *asrLedger) error {
		if l.g.State != "active" || l.now >= l.g.LeaseUntil {
			return ErrASRRevoked
		}
		// 已送音的进度先落在同一事务。发现撤销时把错误留到提交后返回，
		// 避免原本已经确认的声音因新的撤销而跟着回滚。
		invalidated = l.checkReserved(tx)
		if len(sent) == 0 {
			return nil
		}
		if err := l.progress(tx, sent, false); err != nil {
			return err
		}
		return l.save(tx)
	})
	if err != nil {
		return err
	}
	return invalidated
}

func (l *asrLedger) checkReserved(tx *gorm.DB) error {
	held := map[int]ASRSegment{}
	var ids []int
	for _, list := range l.parts {
		for _, part := range list {
			if part.SubscriptionID == 0 || part.ConfirmedEnd == part.AuthorizedEnd {
				continue
			}
			if _, ok := held[part.SubscriptionID]; !ok {
				ids = append(ids, part.SubscriptionID)
			}
			held[part.SubscriptionID] = part
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var current []UserSubscription
	err := tx.Select("id", "last_reset_time", "end_time").
		Where("user_id=? AND id IN ? AND status=? AND start_time<=? AND end_time>?", l.g.OwnerID, ids, "active", l.now/1000, l.now/1000).
		Find(&current).Error
	if err != nil {
		return err
	}
	if len(current) != len(ids) {
		return ErrASRRevoked
	}
	for _, sub := range current {
		part := held[sub.Id]
		if sub.LastResetTime != part.FundingPeriod || sub.EndTime < part.FundingUntil/1000 {
			return ErrASRRevoked
		}
	}
	return nil
}

// 只提交已成功写出的单调位置。空位置只允许在开启或恢复时沿用已落库的位置。
func (l *asrLedger) progress(tx *gorm.DB, sent map[string]int64, closing bool) error {
	seen := 0
	for i := range l.lines {
		r := &l.lines[i]
		end, ok := sent[r.Source]
		if !ok {
			end = r.DurableEnd
		} else {
			seen++
		}
		if end < r.DurableEnd || end > r.AuthorizedEnd || end-r.DurableEnd > asrHz {
			return ErrASRInvalid
		}
		if end == r.DurableEnd && !closing {
			continue
		}
		for j := range l.parts[i] {
			p := &l.parts[i][j]
			target := max(p.StartSample, min(end, p.AuthorizedEnd))
			if target == p.ConfirmedEnd && !closing {
				continue
			}
			n := target - p.StartSample
			due, err := asrCost(n, r.QuotaPerSecond, p.FractionIn, false)
			if err != nil {
				return err
			}
			if due < p.Charged || due > p.Reserved {
				return ErrASRInvalid
			}
			r.Charged += due - p.Charged
			p.Charged = due
			p.ConfirmedEnd = target
			p.FractionOut = asrRemainder(n, r.QuotaPerSecond, p.FractionIn)
			p.UpdatedAt = l.now
			p.Revision++
			if err := tx.Model(&ASRSegment{}).Where("id=?", p.ID).Select("*").Updates(p).Error; err != nil {
				return err
			}
		}
		r.DurableEnd = end
	}
	if seen != len(sent) {
		return ErrASRInvalid
	}
	return nil
}
