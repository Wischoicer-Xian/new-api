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
	err error
}

func (s *session) receive(ctx context.Context, r ref) {
	for {
		tr, err := s.lanes[r.Source].Receive(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil && (!opaqueID.MatchString(tr.ItemID) || len(tr.Text) > 64<<10 || !utf8.ValidString(tr.Text)) {
			err = errors.New(upstreamProtocol)
		}
		if err != nil && s.flow.Err() == nil {
			s.halt(laneFailure(err))
		}
		select {
		case <-ctx.Done():
			return
		case s.events <- result{r, tr, err}:
		default:
			s.halt(errors.New(unavailable))
			return
		}
		if err != nil {
			return
		}
	}
}
func (s *session) transcript(r result, limit time.Time) error {
	if r.err != nil {
		return laneFailure(r.err)
	}
	v := event{"type": "transcript", "source": r.Source, "requestId": r.RequestID, "epoch": s.epoch, "itemId": r.ItemID, "text": r.Text, "final": r.Final}
	if r.StartSample != nil {
		v["startSample"] = *r.StartSample
	}
	if r.EndSample != nil {
		v["endSample"] = *r.EndSample
	}
	return s.writeBy(v, limit)
}

// 正常停发后只保留读端，逐路等到上游确认结束或共同超时。
func (s *session) drain() error {
	ctx, cancel := context.WithTimeout(s.parent, 1500*time.Millisecond)
	defer cancel()
	limit, _ := ctx.Deadline()
	finished := make(chan error, len(s.lanes))
	for _, l := range s.lanes {
		s.workers.Go(func() { finished <- l.Finish(ctx) })
	}
	pending := 2 * len(s.lanes)
	for pending > 0 {
		var err error
		select {
		case <-ctx.Done():
		case finishErr := <-finished:
			if finishErr != nil {
				err = laneFailure(finishErr)
			}
			pending--
		case r := <-s.events:
			if errors.Is(r.err, io.EOF) {
				pending--
			} else {
				err = s.transcript(r, limit)
			}
		}
		if ctx.Err() != nil {
			// 本地收尾窗口用完可以结束结算，保留原停发原因。
			return context.Cause(s.parent)
		}
		if err != nil {
			return err
		}
	}
	return nil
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
	var failure error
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
		} else if active && graceful {
			if err := s.drain(); err != nil {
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
		err := s.store.Close(ctx, maps.Clone(s.sent), code)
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
