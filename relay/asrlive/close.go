package asrlive

import (
	"context"
	"errors"
	"io"
	"maps"
	"time"
	"unicode/utf8"
)

type result struct {
	ref
	Transcript
}

type sessionLane struct {
	Lane
	eofAt       time.Time // 由接收协程写入。
	finishAt    time.Time // 由收尾协程写入。
	finishOK    bool
	writeFailed bool // 由会话主协程写入。
}

func (s *session) receive(ctx context.Context, r ref) {
	lane := s.lanes[r.Source]
	var end error
	for end == nil {
		tr, err := lane.Receive(ctx)
		switch {
		case ctx.Err() != nil:
			end = ctx.Err()
		case err != nil:
			end = err
		case !opaqueID.MatchString(tr.ItemID) || len(tr.Text) > 64<<10 || !utf8.ValidString(tr.Text):
			end = errors.New(upstreamProtocol)
		default:
			select {
			case <-ctx.Done():
				end = ctx.Err()
			case s.events <- result{r, tr}:
			default:
				end = errors.New(unavailable)
				s.halt(end)
			}
		}
	}
	if errors.Is(end, io.EOF) {
		lane.eofAt = time.Now()
	}
	if s.flow.Err() == nil {
		s.halt(laneFailure(end))
	}
	if !lane.eofAt.IsZero() {
		end = nil
	}
	s.reportDrainEnd(end)
}

func (s *session) reportDrainEnd(err error) {
	if err != nil && err.Error() == "ACCESS_REVOKED" {
		s.drainRevoked.Store(true)
	}
	// 结束通知与转写分开入队，转写积压也不会丢失收尾状态。
	s.drainEnds <- err
}

func (s *session) transcript(r result, limit time.Time) error {
	v := event{"type": "transcript", "source": r.Source, "requestId": r.RequestID, "epoch": s.epoch, "itemId": r.ItemID, "text": r.Text, "final": r.Final}
	if r.StartSample != nil {
		v["startSample"] = *r.StartSample
	}
	if r.EndSample != nil {
		v["endSample"] = *r.EndSample
	}
	return s.writeBy(v, limit)
}

// 停发后等每路结束或共同超时。一路失败或客户端写入失败时仍收取其他路的终态。
func (s *session) drain(forward bool) (time.Time, error) {
	ctx, cancel := context.WithTimeout(s.parent, 1500*time.Millisecond)
	defer cancel()
	limit, _ := ctx.Deadline()
	for _, l := range s.lanes {
		s.workers.Go(func() {
			l.finishAt = time.Now()
			err := l.Finish(ctx)
			l.finishOK = err == nil && ctx.Err() == nil && time.Now().Before(limit)
			s.reportDrainEnd(err)
		})
	}
	pending := 2 * len(s.lanes)
	var failure error
	for pending > 0 || len(s.events) > 0 {
		var err error
		select {
		case <-ctx.Done():
		case end := <-s.drainEnds:
			pending--
			if end != nil {
				err = laneFailure(end)
			}
		case r := <-s.events:
			// 撤销后继续等上游计量，停止向客户端转发尾稿。
			if forward && !s.drainRevoked.Load() && ctx.Err() == nil {
				err = s.transcript(r, limit)
				forward = err == nil
			}
		}
		if ctx.Err() != nil {
			// 收尾窗口用完时保留已收到的终态。单纯超时沿用原停发原因。
			if failure == nil {
				failure = context.Cause(s.parent)
			}
			break
		}
		if failure == nil {
			failure = err
		}
	}
	if s.drainRevoked.Load() {
		return limit, errors.New("ACCESS_REVOKED")
	}
	return limit, failure
}

func (s *session) finalMeters(drainLimit time.Time) map[string]Meter {
	meters := make(map[string]Meter, len(s.lanes))
	for _, r := range s.refs {
		l := s.lanes[r.Source]
		if l == nil {
			continue
		}
		metered, ok := l.Lane.(MeteredLane)
		if !ok {
			continue
		}
		meter := metered.Meter()
		if meter.RequestID != r.RequestID {
			continue
		}
		// 上游按整秒计量，以已成功发送的样本向上取整为上限。
		sent := s.sent[r.Source]
		maxSeconds := sent / sampleRate
		if sent%sampleRate != 0 {
			maxSeconds++
		}
		meter.OutOfRange = meter.OutOfRange || meter.Seconds > maxSeconds
		meter.Complete = meter.Complete && !meter.OutOfRange && meter.Seconds >= 0 && !l.writeFailed &&
			l.finishOK && !l.eofAt.Before(l.finishAt) && !l.eofAt.After(drainLimit)
		meters[r.Source] = meter
	}
	return meters
}

func (s *session) terminalEvent(kind, code string) event {
	v := event{"type": kind, "code": code}
	if s.epoch > 0 {
		v["groupRequestId"], v["epoch"], v["positions"] = s.group, s.epoch, s.sent
	}
	return v
}

func (s *session) writeError(code string) error {
	v := s.terminalEvent("error", code)
	var message string
	if s.errorMessage != nil {
		message = s.errorMessage(code)
	}
	if message == "" {
		if code == settlementPending {
			message = "Settlement unconfirmed"
		} else {
			message = "ASR session stopped"
		}
	}
	v["message"] = message
	return s.write(v)
}

func (s *session) shutdown(cause error) error {
	code := publicCode(cause)
	if cause.Error() == stopped {
		code = stopped
		// 客户端也会在同一边界主动停发，保留已确认的续用拒绝原因。
		if s.renewalDenied != "" && (s.atLimit() || s.permit.left(s.now()) <= 0) {
			code = s.renewalDenied
		}
	}
	active := s.phase.Load() == live
	graceful := code == stopped || code == exhausted || code == tokenLimit || code == grantExpired
	upstreamFailed := code == upstreamUnavailable || code == upstreamProtocol || code == upstreamAuth ||
		code == upstreamPayment || code == upstreamRateLimited
	var failure error
	var drainLimit time.Time
	if code != stopped {
		failure = errors.New(code)
		if !active || !graceful {
			_ = s.writeError(code)
		}
	}
	if active || code == stopped {
		stoppedCode := code
		if active && graceful {
			// 先冻结可发送位置，再通知切换。收尾写账遇到不明结果时只按同一位置关单。
			ctx, cancel := context.WithTimeout(context.WithoutCancel(s.parent), 800*time.Millisecond)
			err := s.store.Seal(ctx, maps.Clone(s.sent), code)
			cancel()
			if err != nil {
				stoppedCode = settlementPending
				graceful = false
			}
		}
		if err := s.write(s.terminalEvent("stopped", stoppedCode)); err != nil {
			failure = err
		} else if active && (graceful || upstreamFailed) {
			// 活跃时某路上游先出错，仍尝试收齐另一路的计量。错误停发后不转发转写。
			var err error
			drainLimit, err = s.drain(graceful)
			if err != nil && graceful {
				failure = err
				if (code != exhausted && code != tokenLimit) || publicCode(err) == "ACCESS_REVOKED" {
					code = publicCode(err)
				}
			}
		}
	}
	if s.cancelReceivers != nil {
		s.cancelReceivers()
	}
	for _, l := range s.lanes {
		_ = l.Close()
	}
	s.workers.Wait()
	if s.opened {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(s.parent), 3*time.Second)
		var err error
		if metered, ok := s.store.(MeteredStore); ok {
			err = metered.CloseMetered(ctx, maps.Clone(s.sent), code, s.finalMeters(drainLimit))
		} else {
			err = s.store.Close(ctx, maps.Clone(s.sent), code)
		}
		cancel()
		if err != nil {
			_ = s.writeError(settlementPending)
			return errors.New(settlementPending)
		}
		if err = s.write(s.terminalEvent("closed", code)); err != nil {
			return err
		}
	}
	return failure
}
