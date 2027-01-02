package asrlive

import (
	"context"
	"errors"
	"maps"
	"math"
	"sync/atomic"
	"time"
)

const (
	checkpointInterval = 800 * time.Millisecond
	tailWait           = 100 * time.Millisecond
	maxLaneSkew        = 3200
)

var frameWaitNanos atomic.Int64

func init() {
	frameWaitNanos.Store(int64(800 * time.Millisecond))
}

func frameWait() time.Duration {
	return time.Duration(frameWaitNanos.Load())
}

func SetFrameWaitForTesting(wait time.Duration) (restore func()) {
	old := frameWaitNanos.Load()
	frameWaitNanos.Store(int64(wait))
	return func() { frameWaitNanos.Store(old) }
}

type permit struct {
	seq, limit        int64
	deadline, expires time.Time
	ends              map[string]int64
}

func (p permit) left(now time.Time) time.Duration {
	return min(p.deadline.Sub(now), p.expires.Sub(now.UTC()))
}

func (s *session) reserve() error {
	start := s.now()
	old := s.permit
	budget := 2 * time.Second
	if old.seq != 0 {
		left, code := s.liveWindow(start)
		if left <= 0 {
			return errors.New(code)
		}
		budget = min(budget, left)
	}
	ctx, cancel := context.WithTimeout(s.flow, budget)
	defer cancel()
	if ctx.Err() != nil {
		return errors.New(unavailable)
	}
	grant, err := s.store.Grant(ctx, old.seq, maps.Clone(s.sent))
	now := s.now()
	if err != nil {
		code := publicCode(err)
		if old.seq > 0 && (code == exhausted || code == tokenLimit) {
			// 续用不足仅阻止新增占用，已有保障在原边界内有效。
			s.renewalDenied = code
			if left, stopCode := s.liveWindow(now); left <= 0 {
				return errors.New(stopCode)
			}
			return nil
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			return errors.New(code)
		}
	}
	if old.seq != 0 {
		if left, code := s.liveWindow(now); left <= 0 {
			return errors.New(code)
		}
	}
	if err != nil || ctx.Err() != nil {
		return errors.New(unavailable)
	}
	if grant.GrantSeq <= old.seq || len(grant.Streams) != len(s.refs) {
		return errors.New(unavailable)
	}
	// 在进入事务前锁定本地单调上限。数据库的绝对到期点和本地上限取先到者。
	expires := grant.ExpiresAt.UTC()
	duration := min(5*time.Second, expires.Sub(start.UTC()))
	p := permit{seq: grant.GrantSeq, limit: math.MaxInt64, deadline: start.Add(duration), expires: start.UTC().Add(duration), ends: make(map[string]int64)}
	for _, st := range grant.Streams {
		pos, ok := s.sent[st.Source]
		if !ok || p.ends[st.Source] != 0 || st.ThroughSample <= pos || st.ThroughSample-pos > maxAhead || st.ThroughSample < old.ends[st.Source] {
			return errors.New(unavailable)
		}
		for _, r := range s.refs {
			if st.Source == r.Source && st.RequestID != r.RequestID {
				return errors.New(unavailable)
			}
		}
		p.ends[st.Source] = st.ThroughSample
		p.limit = min(p.limit, st.ThroughSample)
	}
	// 库侧可更新序号而不追加样本。这样的续用不得放宽网关原截止点。
	if old.seq != 0 && maps.Equal(p.ends, old.ends) {
		if old.deadline.Before(p.deadline) {
			p.deadline = old.deadline
		}
		if old.expires.Before(p.expires) {
			p.expires = old.expires
		}
	}
	if p.left(now) < time.Millisecond {
		return errors.New(grantExpired)
	}
	s.permit = p
	if old.seq == 0 {
		s.billingHour = start.UTC().Truncate(time.Hour)
	}
	maps.Copy(s.durable, s.sent)
	s.checkedAt = start
	return nil
}

func (s *session) publish() error {
	p := s.permit
	streams := make([]event, 0, len(s.refs))
	for _, r := range s.refs {
		streams = append(streams, event{"source": r.Source, "requestId": r.RequestID, "throughSample": p.ends[r.Source]})
	}
	v := s.groupEvent("grant")
	v["grantSeq"], v["streams"], v["expiresAt"] = p.seq, streams, p.expires.Format(time.RFC3339Nano)
	s.gate.Lock()
	defer s.gate.Unlock()
	now := s.now()
	left, code := s.liveWindow(now)
	if s.flow.Err() != nil || left <= 0 {
		return errors.New(code)
	}
	if ms := p.left(now).Milliseconds(); ms > 0 && (s.published == nil || s.published.left(now) > 0) {
		v["validForMs"] = ms
	} else {
		return s.boundary()
	}
	if err := s.writeBy(v, now.Add(left)); err != nil {
		return err
	}
	s.published = &p
	s.phase.Store(live)
	return nil
}

func (s *session) boundaryCode() string {
	if s.renewalDenied != "" {
		return s.renewalDenied
	}
	return grantExpired
}

func (s *session) boundary() error { return errors.New(s.boundaryCode()) }

// 已开始等待另一路时，续用、写入和进度提交共用同一个等待截止点。
func (s *session) liveWindow(now time.Time) (time.Duration, string) {
	left := s.permit.left(now)
	if !s.waitPeerUntil.IsZero() {
		if wait := s.waitPeerUntil.Sub(now); wait < left {
			if s.atLimit() {
				return wait, s.boundaryCode()
			}
			return wait, sourceStalled
		}
	}
	return left, s.boundaryCode()
}

func (s *session) audioWindow(m command, now time.Time) (time.Duration, string) {
	left, code := s.liveWindow(now)
	if authorized := m.auth.left(now); authorized < left {
		left, code = authorized, s.boundaryCode()
	}
	if left > 0 {
		if freshness := m.at.Add(frameWait()).Sub(now); freshness < left {
			left, code = freshness, unavailable
		}
	}
	return left, code
}

func (s *session) atLimit() bool {
	for _, pos := range s.sent {
		if pos == s.permit.limit {
			return true
		}
	}
	return false
}

type inputProgress struct {
	seq, end int64
	next     time.Time
}

func (s *session) acceptAudio(m command, progress map[string]inputProgress) error {
	prev := progress[m.source]
	n := int64(len(m.pcm) / 2)
	if _, ok := s.sent[m.source]; !ok || prev.seq == math.MaxInt64 || m.seq != prev.seq+1 || m.start != prev.end || m.start > math.MaxInt64-n {
		return errors.New(invalid)
	}
	// 每路最多接受一秒突发，空闲与续用都不能累积额外的加速额度。
	at := prev.next
	if at.Before(m.at) {
		at = m.at
	}
	at = at.Add(time.Duration(n) * (time.Second / sampleRate))
	if at.Sub(m.at) > time.Second {
		return errors.New(invalid)
	}
	progress[m.source] = inputProgress{seq: m.seq, end: m.start + n, next: at}
	return nil
}

func (s *session) permittedSamples(m command) int64 {
	// 续用期间已经排队的音频仍受接收时许可约束，不能借新代次补发。
	limit := min(m.auth.limit, s.permit.limit)
	return min(int64(len(m.pcm)/2), limit-s.sent[m.source])
}

func (s *session) beyondSkew(m command) bool {
	if len(s.sent) != 2 {
		return false
	}
	peer := "host"
	if m.source == "host" {
		peer = "guest"
	}
	end := s.sent[m.source] + s.permittedSamples(m)
	return end-s.sent[peer] > maxLaneSkew
}

func (s *session) run() error {
	progress := make(map[string]inputProgress)
	var held []command
	var tailUntil time.Time
	tick := time.NewTicker(checkpointInterval)
	defer tick.Stop()
	expiry := time.NewTimer(s.permit.left(s.now()))
	defer expiry.Stop()
	for {
		if s.flow.Err() != nil {
			return context.Cause(s.flow)
		}
		blocked := tailUntil.IsZero() && len(held) > 0 && s.beyondSkew(held[0])
		s.waitPeerUntil = tailUntil
		if blocked {
			s.waitPeerUntil = held[0].at.Add(frameWait())
		}
		now := s.now()
		remaining, code := s.liveWindow(now)
		if remaining <= 0 {
			return errors.New(code)
		}
		expiry.Reset(remaining)

		var m command
		fromHeld := len(held) > 0 && !blocked
		if fromHeld {
			m = held[0]
			held[0] = command{}
			held = held[1:]
		} else {
			select {
			case <-s.flow.Done():
				return context.Cause(s.flow)
			case <-expiry.C:
				return errors.New(code)
			case <-tick.C:
				if err := s.checkpoint(); err != nil {
					return err
				}
				continue
			case r := <-s.events:
				if err := s.transcript(r, now.Add(remaining)); err != nil {
					if left, code := s.liveWindow(s.now()); left <= 0 {
						return errors.New(code)
					}
					return err
				}
				continue
			case m = <-s.commands:
			}
		}
		// 到达共同上限后只补对端尾帧。忽略续用和已封顶声道的后续帧。
		if !tailUntil.IsZero() && (m.kind != "audio" || s.sent[m.source] >= s.permit.limit) {
			s.queued.Add(-1)
			continue
		}
		if !fromHeld && m.kind == "audio" {
			if err := s.acceptAudio(m, progress); err != nil {
				return err
			}
			// 只跨分路调整顺序，同一路后来的帧不能抢在等待帧之前。
			if len(held) > 0 && m.source == held[0].source || s.beyondSkew(m) {
				held = append(held, m)
				continue
			}
		}
		s.queued.Add(-1)

		if s.flow.Err() != nil {
			return context.Cause(s.flow)
		}
		if m.kind == "renew" {
			if m.seq != m.auth.seq || m.seq != s.permit.seq {
				return errors.New("CONFLICT")
			}
			// 拒绝续用后不再申请，也不让同一序号的重复请求覆盖已知原因。
			if s.renewalDenied != "" {
				continue
			}
			if err := s.reserve(); err != nil {
				return err
			}
			if s.renewalDenied == "" {
				if err := s.publish(); err != nil {
					return err
				}
			}
			continue
		}
		if err := s.send(m); err != nil {
			return err
		}
		if s.sent[m.source] != s.permit.limit {
			continue
		}
		if !tailUntil.IsZero() || len(s.sent) != 2 || s.permit.ends["host"] != s.permit.ends["guest"] {
			return s.boundary()
		}
		// 以首路写完时的剩余许可固定一次截止点，分帧和续用均不能顺延。
		now = s.now()
		tailUntil = now.Add(min(tailWait, m.auth.left(now)))
	}
}

func (s *session) send(m command) error {
	if s.flow.Err() != nil {
		return context.Cause(s.flow)
	}
	source := m.source
	pos := s.sent[source]
	if m.start != pos {
		return errors.New(invalid)
	}
	n := s.permittedSamples(m)
	if n <= 0 {
		return s.boundary()
	}
	if pos-s.durable[source]+n > sampleRate || s.now().Sub(s.checkedAt) >= checkpointInterval {
		if err := s.checkpoint(); err != nil {
			return err
		}
	}
	now := s.now()
	if hour := now.UTC().Truncate(time.Hour); hour.After(s.billingHour) {
		left, code := s.audioWindow(m, now)
		if left <= 0 {
			return errors.New(code)
		}
		ctx, cancel := context.WithTimeout(s.flow, left)
		err := s.store.BeginHour(ctx, maps.Clone(s.sent))
		cancel()
		if err != nil {
			if left, code := s.audioWindow(m, s.now()); errors.Is(err, context.DeadlineExceeded) && left <= 0 {
				return errors.New(code)
			}
			return errors.New(publicCode(err))
		}
		maps.Copy(s.durable, s.sent)
		s.billingHour = hour
		now = s.now()
	}
	left, code := s.audioWindow(m, now)
	if left <= 0 {
		return errors.New(code)
	}
	ctx, cancel := context.WithTimeout(s.flow, left)
	defer cancel()
	if left, code = s.audioWindow(m, s.now()); left <= 0 {
		return errors.New(code)
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	lane := s.lanes[source]
	if err := lane.Send(ctx, m.pcm[:2*n]); err != nil {
		lane.writeFailed = true
		if left, code = s.audioWindow(m, s.now()); errors.Is(err, context.DeadlineExceeded) && left <= 0 && code != unavailable {
			return errors.New(code)
		}
		return laneFailure(err)
	}
	// 只有整次写入成功才推进，即使完成时停止信号已经到达。
	s.sent[source] = pos + n
	if s.flow.Err() != nil {
		return context.Cause(s.flow)
	}
	if s.sent[source] == s.permit.limit {
		return nil
	}
	if n < int64(len(m.pcm)/2) {
		return s.boundary()
	}
	if s.sent[source]-s.durable[source] >= 12800 {
		return s.checkpoint()
	}
	return nil
}
