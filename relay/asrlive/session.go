package asrlive

import (
	"context"
	"errors"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	awaitingOpen int32 = iota
	opening
	awaitingAck
	preparing
	live
)

type session struct {
	parent, flow context.Context
	halt         context.CancelCauseFunc
	ws           *websocket.Conn
	group        string
	store        Store
	dial         Dial
	now          func() time.Time
	errorMessage func(code string) string

	phase           atomic.Int32
	queued          atomic.Int32
	gate            sync.Mutex
	published       *permit
	epoch           int64
	refs            []ref
	commands        chan command
	events          chan result
	lanes           map[string]*sessionLane
	drainEnds       chan error
	drainRevoked    atomic.Bool
	workers         sync.WaitGroup
	cancelReceivers context.CancelFunc

	opened        bool
	sent, durable map[string]int64
	permit        permit
	billingHour   time.Time
	checkedAt     time.Time
	waitPeerUntil time.Time
	renewalDenied string
}

// Serve 处理已鉴权、完成协议协商的转写连接。
func Serve(ctx context.Context, ws *websocket.Conn, groupID string, store Store, dial Dial) error {
	return ServeWithErrorMessage(ctx, ws, groupID, store, dial, nil)
}

// ServeWithErrorMessage 用已过滤的公开错误码查询本地化文案。空文案使用默认值。
func ServeWithErrorMessage(ctx context.Context, ws *websocket.Conn, groupID string, store Store, dial Dial, message func(code string) string) error {
	_, err := ServeWithGrantStatus(ctx, ws, groupID, store, dial, message)
	return err
}

// ServeWithGrantStatus 报告是否成功写出过发送许可，后续会话错误不改变该结果。
// message 可按公开错误码提供本地化文案。
func ServeWithGrantStatus(ctx context.Context, ws *websocket.Conn, groupID string, store Store, dial Dial, message func(code string) string) (published bool, err error) {
	return serve(ctx, ws, groupID, store, dial, time.Now, message)
}

func serve(ctx context.Context, ws *websocket.Conn, groupID string, store Store, dial Dial, now func() time.Time, message func(code string) string) (bool, error) {
	if ws == nil {
		return false, errors.New(invalid)
	}
	if !opaqueID.MatchString(groupID) || ws.Subprotocol() != "wischoicer.asr.v1" || store == nil || dial == nil {
		_ = ws.Close()
		return false, errors.New(invalid)
	}
	flow, halt := context.WithCancelCause(ctx)
	defer halt(nil)
	s := &session{parent: ctx, flow: flow, halt: halt, ws: ws, group: groupID, store: store, dial: dial, now: now, errorMessage: message,
		commands: make(chan command, 32), events: make(chan result, 16), lanes: make(map[string]*sessionLane), sent: make(map[string]int64), durable: make(map[string]int64)}
	readerDone := make(chan struct{})
	go func() { defer close(readerDone); s.read() }()
	defer func() { ws.Close(); <-readerDone }()
	err := s.prepare()
	if err == nil {
		err = s.run()
	}
	halt(err)
	return s.published != nil, s.shutdown(context.Cause(flow))
}

// 读端在排队前处理停发与断线。写端独占存储进度、许可和下游数据帧。
func (s *session) read() {
	s.ws.SetReadLimit(12 << 10)
	for s.flow.Err() == nil {
		timeout := 12 * time.Second
		if s.phase.Load() <= awaitingAck {
			timeout = 3 * time.Second
		}
		if s.ws.SetReadDeadline(time.Now().Add(timeout)) != nil {
			s.halt(errors.New(unavailable))
			return
		}
		typ, data, err := s.ws.ReadMessage()
		if err != nil {
			s.halt(errors.New(unavailable))
			return
		}
		at := s.now()
		s.gate.Lock()
		phase := s.phase.Load()
		auth := s.published
		s.gate.Unlock()
		m, ok := decode(data)
		m.at, m.auth = at, auth
		if typ != websocket.TextMessage || !ok || phase >= awaitingAck && (m.in.Epoch != s.epoch || m.kind != "audio" && m.group != s.group) {
			s.halt(errors.New(invalid))
			return
		}
		switch {
		case phase == awaitingOpen && m.kind == "open":
			s.phase.Store(opening)
		case phase >= awaitingAck && m.kind == "stop":
			s.halt(errors.New(stopped))
			return
		case phase == awaitingAck && m.kind == "acknowledge":
			s.phase.Store(preparing)
		case phase == live && (m.kind == "audio" || m.kind == "renew"):
		default:
			s.halt(errors.New(invalid))
			return
		}
		// 同一上限覆盖读端队列和等待另一分路的帧。
		if s.queued.Add(1) > int32(cap(s.commands)) {
			s.queued.Add(-1)
			s.halt(errors.New(unavailable))
			return
		}
		s.commands <- m
	}
}

func (s *session) prepare() error {
	var msg command
	select {
	case <-s.flow.Done():
		return context.Cause(s.flow)
	case msg = <-s.commands:
		s.queued.Add(-1)
	}
	if s.flow.Err() != nil {
		return context.Cause(s.flow)
	}
	s.epoch = msg.in.Epoch
	for _, src := range msg.in.Sources {
		s.sent[src] = 0
	}
	ctx, cancel := context.WithTimeout(s.flow, 2*time.Second)
	streams, err := s.store.Open(ctx, msg.in)
	cancel()
	if err != nil {
		return errors.New(publicCode(err))
	}
	s.opened = true
	ids := map[string]bool{s.group: true}
	if len(streams) != len(s.sent) {
		return errors.New(unavailable)
	}
	s.refs = make([]ref, len(streams))
	for _, st := range streams {
		idx := slices.Index(msg.in.Sources, st.Source)
		if idx < 0 || ids[st.RequestID] || !opaqueID.MatchString(st.RequestID) || st.ThroughSample != 0 {
			return errors.New(unavailable)
		}
		if _, ok := s.durable[st.Source]; ok {
			return errors.New(unavailable)
		}
		s.durable[st.Source] = 0
		ids[st.RequestID] = true
		s.refs[idx] = ref{st.Source, st.RequestID}
	}
	v := s.groupEvent("opened")
	v["streams"] = s.refs
	if s.flow.Err() != nil {
		return context.Cause(s.flow)
	}
	s.gate.Lock()
	err = s.write(v)
	s.phase.Store(awaitingAck)
	s.gate.Unlock()
	if err != nil {
		return err
	}
	select {
	case <-s.flow.Done():
		return context.Cause(s.flow)
	case msg = <-s.commands:
		s.queued.Add(-1)
	}
	if !slices.Equal(msg.refs, s.refs) {
		return errors.New(invalid)
	}
	if s.flow.Err() != nil {
		return context.Cause(s.flow)
	}
	ctx, cancel = context.WithTimeout(s.flow, 2*time.Second)
	err = s.store.Prepare(ctx)
	if err == nil {
		err = ctx.Err()
	}
	cancel()
	if err != nil {
		return errors.New(publicCode(err))
	}
	if err = s.connect(); err != nil {
		return err
	}
	// 两路都就绪后，以 prev=0 复核占用并开始首份发送许可。
	if err = s.reserve(); err != nil {
		return err
	}
	return s.publish()
}

func (s *session) connect() error {
	ctx, cancel := context.WithTimeout(s.flow, 6*time.Second)
	defer cancel()
	type connected struct {
		source string
		lane   Lane
		err    error
	}
	ready := make(chan connected, len(s.refs))
	for _, r := range s.refs {
		go func() {
			if ctx.Err() != nil {
				ready <- connected{err: ctx.Err()}
				return
			}
			l, err := s.dial(ctx, r.Source, r.RequestID)
			ready <- connected{r.Source, l, err}
		}()
	}
	var failure error
	for range s.refs {
		c := <-ready
		if c.lane != nil {
			s.lanes[c.source] = &sessionLane{Lane: c.lane}
		}
		if failure == nil && (c.err != nil || c.lane == nil) {
			failure = laneFailure(c.err)
			cancel()
		}
	}
	if failure != nil {
		return failure
	}
	if ctx.Err() != nil {
		return laneFailure(ctx.Err())
	}
	recv, cancelReceivers := context.WithCancel(s.parent)
	s.cancelReceivers = cancelReceivers
	s.drainEnds = make(chan error, 2*len(s.lanes))
	for _, r := range s.refs {
		s.workers.Go(func() { s.receive(recv, r) })
	}
	return nil
}

func (s *session) checkpoint() error {
	// 进度相同也要复核，空闲不延迟订阅撤权检查。
	start := s.now()
	left, code := s.liveWindow(start)
	if left <= 0 {
		return errors.New(code)
	}
	ctx, cancel := context.WithTimeout(s.flow, min(checkpointInterval, left))
	defer cancel()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	err := s.store.Checkpoint(ctx, maps.Clone(s.sent))
	if err != nil && !errors.Is(err, context.DeadlineExceeded) {
		return errors.New(publicCode(err))
	}
	if left, code = s.liveWindow(s.now()); left <= 0 {
		return errors.New(code)
	}
	if err != nil || ctx.Err() != nil {
		return errors.New(unavailable)
	}
	maps.Copy(s.durable, s.sent)
	s.checkedAt = start
	return nil
}
