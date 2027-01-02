package asrlive

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type bindingKey struct{}
type fakeStore struct {
	opened      []Stream
	reverseOpen bool
	prepares    int
	prepare     func(context.Context) error
	grants      []int64
	calls       []map[string]int64
	checkpoints []map[string]int64
	closed      map[string]int64
	reason      string
	closeCount  int
	sealCount   int
	sealReason  string
	sealErr     error
	grant       func(context.Context, int64, map[string]int64) (Grant, error)
	checkpoint  func(context.Context, map[string]int64) error
	endErr      error
	lostBinding atomic.Bool
}

func (f *fakeStore) check(ctx context.Context) {
	if ctx.Value(bindingKey{}) != "bound" {
		f.lostBinding.Store(true)
	}
}
func (f *fakeStore) Open(ctx context.Context, in Open) ([]Stream, error) {
	f.check(ctx)
	for _, src := range in.Sources {
		f.opened = append(f.opened, Stream{Source: src, RequestID: "id-" + src})
	}
	if f.reverseOpen {
		slices.Reverse(f.opened)
	}
	return f.opened, nil
}
func (f *fakeStore) Prepare(ctx context.Context) error {
	f.check(ctx)
	f.prepares++
	if f.prepare != nil {
		return f.prepare(ctx)
	}
	return nil
}
func (f *fakeStore) Grant(ctx context.Context, prev int64, sent map[string]int64) (Grant, error) {
	f.check(ctx)
	f.grants = append(f.grants, prev)
	f.calls = append(f.calls, maps.Clone(sent))
	if f.grant != nil {
		return f.grant(ctx, prev, sent)
	}
	g := Grant{GrantSeq: prev + 1, ExpiresAt: time.Now().Add(5 * time.Second)}
	for _, ref := range f.opened {
		ref.ThroughSample = sent[ref.Source] + 80000
		g.Streams = append(g.Streams, ref)
	}
	return g, nil
}
func (f *fakeStore) Checkpoint(ctx context.Context, sent map[string]int64) error {
	f.check(ctx)
	f.checkpoints = append(f.checkpoints, maps.Clone(sent))
	if f.checkpoint != nil {
		return f.checkpoint(ctx, sent)
	}
	return nil
}
func (f *fakeStore) BeginHour(ctx context.Context, sent map[string]int64) error {
	return f.Checkpoint(ctx, sent)
}
func (f *fakeStore) Seal(ctx context.Context, sent map[string]int64, reason string) error {
	f.check(ctx)
	f.sealCount++
	f.sealReason = reason
	return f.sealErr
}
func (f *fakeStore) Close(ctx context.Context, sent map[string]int64, reason string) error {
	f.check(ctx)
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
		f.lostBinding.Store(true)
	}
	f.closed = maps.Clone(sent)
	f.reason = reason
	f.closeCount++
	return f.endErr
}

type meteredFakeStore struct {
	*fakeStore
	meters map[string]Meter
	calls  int
	called chan struct{}
}

func (f *meteredFakeStore) CloseMetered(ctx context.Context, sent map[string]int64, reason string, meters map[string]Meter) error {
	f.meters = maps.Clone(meters)
	f.calls++
	select {
	case f.called <- struct{}{}:
	default:
	}
	return f.fakeStore.Close(ctx, sent, reason)
}

type fakeLane struct {
	writes  chan []byte
	results chan Transcript
	fail    chan error
	send    func(context.Context, []byte) error
	finish  func(context.Context) error
	last    Transcript
	closed  atomic.Int32
}

func (l *fakeLane) Send(ctx context.Context, pcm []byte) error {
	if l.send != nil {
		if err := l.send(ctx, pcm); err != nil {
			return err
		}
	}
	l.writes <- pcm
	return nil
}
func (l *fakeLane) Receive(ctx context.Context) (Transcript, error) {
	select {
	case tr, ok := <-l.results:
		if !ok {
			return Transcript{}, io.EOF
		}
		return tr, nil
	case err := <-l.fail:
		return Transcript{}, err
	case <-ctx.Done():
		return Transcript{}, ctx.Err()
	}
}
func (l *fakeLane) Finish(ctx context.Context) error {
	if l.finish != nil {
		return l.finish(ctx)
	}
	if l.last.ItemID != "" {
		l.results <- l.last
	}
	close(l.results)
	return nil
}
func (l *fakeLane) Close() error { l.closed.Add(1); return nil }

type meteredFakeLane struct {
	*fakeLane
	meter Meter
}

func (l meteredFakeLane) Meter() Meter { return l.meter }

type probe struct {
	*fakeStore
	store      Store
	t          *testing.T
	ws         *websocket.Conn
	lanes      map[string]*fakeLane
	dials      atomic.Int32
	done       chan struct{}
	barrier    chan struct{}
	serverConn chan *websocket.Conn
	cancel     context.CancelFunc
	err        error
	published  bool
	dial       Dial
	now        func() time.Time
	message    func(string) string
}

func newProbe(t *testing.T) *probe {
	p := &probe{t: t, fakeStore: &fakeStore{}, done: make(chan struct{}), barrier: make(chan struct{}, 1), serverConn: make(chan *websocket.Conn, 1), lanes: map[string]*fakeLane{}}
	for _, src := range []string{"host", "guest"} {
		p.lanes[src] = &fakeLane{writes: make(chan []byte, 32), results: make(chan Transcript, 4), fail: make(chan error, 1)}
	}
	return p
}

func (p *probe) useMeters(meters map[string]Meter) *meteredFakeStore {
	store := &meteredFakeStore{fakeStore: p.fakeStore, called: make(chan struct{}, 1)}
	p.store = store
	p.dial = func(_ context.Context, src, _ string) (Lane, error) {
		return meteredFakeLane{fakeLane: p.lanes[src], meter: meters[src]}, nil
	}
	return store
}

func (p *probe) connect() {
	t := p.t
	store := p.store
	if store == nil {
		store = p.fakeStore
	}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), bindingKey{}, "bound"))
	p.cancel = cancel
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(p.done)
		u := websocket.Upgrader{Subprotocols: []string{"wischoicer.asr.v1"}}
		ws, err := u.Upgrade(w, r, http.Header{"X-Oneapi-Request-Id": {"group"}})
		if err != nil {
			p.err = err
			return
		}
		defer ws.Close()
		p.serverConn <- ws
		ws.SetPingHandler(func(string) error { p.barrier <- struct{}{}; return nil })
		dial := func(ctx context.Context, src, id string) (Lane, error) {
			p.check(ctx)
			p.dials.Add(1)
			if id != "id-"+src {
				return nil, errors.New("bad binding")
			}
			if p.dial != nil {
				return p.dial(ctx, src, id)
			}
			return p.lanes[src], nil
		}
		if p.now == nil {
			p.published, p.err = ServeWithGrantStatus(ctx, ws, "group", store, dial, p.message)
		} else {
			p.published, p.err = serve(ctx, ws, "group", store, dial, p.now, p.message)
		}
	}))
	t.Cleanup(func() {
		cancel()
		if p.ws != nil {
			p.ws.Close()
		}
		server.Close()
		p.wait()
	})
	d := websocket.Dialer{Subprotocols: []string{"wischoicer.asr.v1"}}
	var err error
	p.ws, _, err = d.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	require.NoError(t, err)
}
func (p *probe) wait() {
	p.t.Helper()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		require.FailNow(p.t, "会话未结束")
	}
	assert.False(p.t, p.lostBinding.Load())
	if p.opened != nil {
		assert.Equal(p.t, 1, p.closeCount)
	}
}
func (p *probe) write(v any) {
	p.t.Helper()
	raw, err := common.Marshal(v)
	require.NoError(p.t, err)
	require.NoError(p.t, p.ws.WriteMessage(websocket.TextMessage, raw))
}
func (p *probe) read(kind string) map[string]any {
	p.t.Helper()
	require.NoError(p.t, p.ws.SetReadDeadline(time.Now().Add(5*time.Second)))
	typ, raw, err := p.ws.ReadMessage()
	require.NoError(p.t, err)
	require.Equal(p.t, websocket.TextMessage, typ)
	var v map[string]any
	require.NoError(p.t, common.Unmarshal(raw, &v))
	require.Equal(p.t, kind, v["type"], "%v", v)
	return v
}
func intent() map[string]any {
	return map[string]any{"type": "open", "operationId": "op", "runId": "run", "model": "qwen3-asr-flash-realtime", "epoch": 3, "sources": []string{"host", "guest"}, "format": "pcm", "sampleRate": 16000, "channels": 1}
}
func group(kind string) map[string]any {
	return map[string]any{"type": kind, "groupRequestId": "group", "epoch": 3}
}
func (p *probe) open() map[string]any {
	p.connect()
	p.write(intent())
	ack := p.read("opened")
	assert.Equal(p.t, "group", ack["groupRequestId"])
	assert.Equal(p.t, float64(3), ack["epoch"])
	assert.Equal(p.t, []any{map[string]any{"source": "host", "requestId": "id-host"}, map[string]any{"source": "guest", "requestId": "id-guest"}}, ack["streams"])
	ack["type"] = "acknowledge"
	return ack
}
func (p *probe) start() map[string]any { ack := p.open(); p.write(ack); return p.read("grant") }
func frame(src string, seq, start, n int) map[string]any {
	return map[string]any{"type": "audio", "version": 1, "source": src, "epoch": 3, "seq": seq, "startSample": start, "audio": make([]byte, n*2)}
}
func (p *probe) wrote(src string, n int) {
	p.t.Helper()
	select {
	case data := <-p.lanes[src].writes:
		require.Equal(p.t, 2*n, len(data))
	case <-time.After(2 * time.Second):
		require.FailNow(p.t, "没有收到上游帧")
	}
}

func TestServeBindingBeforeGrant(t *testing.T) {
	p := newProbe(t)
	ack := p.open()
	ack["epoch"] = 2
	p.write(ack)
	assert.Equal(t, "INVALID_ARGUMENT", p.read("error")["code"])
	p.wait()
	assert.Empty(t, p.grants)
	assert.Zero(t, p.prepares)
	assert.Zero(t, p.dials.Load())
	assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.closed)
}
func TestServeFirstGrantAfterBothLanesReady(t *testing.T) {
	p := newProbe(t)
	var prepared, dialBeforePrepare atomic.Bool
	var ready atomic.Int32
	var readyAtGrant int32
	p.prepare = func(context.Context) error {
		prepared.Store(true)
		return nil
	}
	p.dial = func(_ context.Context, src, _ string) (Lane, error) {
		if !prepared.Load() {
			dialBeforePrepare.Store(true)
		}
		ready.Add(1)
		return p.lanes[src], nil
	}
	p.grant = func(_ context.Context, _ int64, _ map[string]int64) (Grant, error) {
		readyAtGrant = ready.Load()
		return twoStreams(1, 80000, time.Now().Add(5*time.Second)), nil
	}
	ack := p.open()
	p.queued()
	assert.False(t, prepared.Load())
	p.write(ack)
	assert.EqualValues(t, 1, p.read("grant")["grantSeq"])
	p.write(group("stop"))
	p.read("stopped")
	p.read("closed")
	p.wait()
	assert.True(t, p.published)
	assert.Equal(t, 1, p.prepares)
	assert.False(t, dialBeforePrepare.Load())
	assert.Equal(t, int32(2), readyAtGrant)
	assert.Equal(t, []int64{0}, p.grants)
	require.Len(t, p.calls, 1)
	assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.calls[0])
}

func TestServeDoesNotReportFailedGrantWrite(t *testing.T) {
	p := newProbe(t)
	// 许可在协议时钟上有效，写入套接字时的绝对截止点已经过去。
	now := time.Unix(1, 0)
	p.now = func() time.Time { return now }
	p.grant = func(_ context.Context, _ int64, _ map[string]int64) (Grant, error) {
		return twoStreams(1, 1600, now.Add(time.Second)), nil
	}
	p.write(p.open())
	p.wait()
	require.EqualError(t, p.err, "UNAVAILABLE")
	assert.Equal(t, []int64{0}, p.grants)
	assert.False(t, p.published)
}

func TestServePreservesRequestedSourceOrder(t *testing.T) {
	p := newProbe(t)
	p.reverseOpen = true
	g := p.start()
	assert.Equal(t, []any{
		map[string]any{"source": "host", "requestId": "id-host", "throughSample": float64(80000)},
		map[string]any{"source": "guest", "requestId": "id-guest", "throughSample": float64(80000)},
	}, g["streams"])
	p.write(group("stop"))
	p.read("stopped")
	p.read("closed")
	p.wait()
}

func TestServeJointGrantAndLateFinal(t *testing.T) {
	p := newProbe(t)
	p.lanes["guest"].last = Transcript{ItemID: "i", Text: "模拟", Final: true}
	g := p.start()
	assert.Equal(t, float64(1), g["grantSeq"])
	assert.Equal(t, int32(2), p.dials.Load())
	for _, src := range []string{"host", "guest"} {
		p.write(frame(src, 1, 0, 1600))
		p.wrote(src, 1600)
	}
	p.write(group("stop"))
	assert.Equal(t, "CLIENT_STOPPED", p.read("stopped")["code"])
	assert.Equal(t, map[string]any{"type": "transcript", "epoch": float64(3), "source": "guest", "requestId": "id-guest", "itemId": "i", "text": "模拟", "final": true}, p.read("transcript"))
	assert.Equal(t, "CLIENT_STOPPED", p.read("closed")["code"])
	p.wait()
	assert.NoError(t, p.err)
	assert.Equal(t, map[string]int64{"host": 1600, "guest": 1600}, p.closed)
	for _, l := range p.lanes {
		assert.Equal(t, int32(1), l.closed.Load())
	}
}

func TestServeClosesWithIndependentLaneMeters(t *testing.T) {
	for _, tc := range []struct {
		mode, reason string
		beforeStop   bool
		tail         bool
	}{
		{mode: "收尾期间撤销一路", reason: "ACCESS_REVOKED"},
		{mode: "发完 EOF 但 finish 写入失败", reason: "UPSTREAM_UNAVAILABLE", tail: true},
		{mode: "收尾未收到会话结束", reason: "CLIENT_STOPPED", tail: true},
		{mode: "停发时一路最后一帧写入未确认", reason: "CLIENT_STOPPED", tail: true},
		{mode: "活跃期间一路断开", reason: "UPSTREAM_UNAVAILABLE", beforeStop: true, tail: true},
		{mode: "先于 finish 收到 EOF", reason: "UPSTREAM_UNAVAILABLE", beforeStop: true, tail: true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			p := newProbe(t)
			store := p.useMeters(map[string]Meter{
				"host":  {RequestID: "id-host", Seconds: 1, Complete: true},
				"guest": {RequestID: "id-guest", Seconds: 1, Complete: true},
			})
			started, release := make(chan struct{}), make(chan struct{})
			writing := make(chan struct{})
			host, guest := p.lanes["host"], p.lanes["guest"]
			host.finish = func(ctx context.Context) error {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				if tc.tail {
					host.results <- Transcript{ItemID: "tail", Text: "模拟", Final: true}
				}
				close(host.results)
				return nil
			}
			switch tc.mode {
			case "收尾期间撤销一路":
				guest.finish = func(context.Context) error {
					guest.fail <- errors.New("ACCESS_REVOKED")
					return nil
				}
			case "发完 EOF 但 finish 写入失败":
				guest.finish = func(context.Context) error {
					close(guest.results)
					return errors.New("UPSTREAM_UNAVAILABLE")
				}
			case "收尾未收到会话结束":
				guest.finish = func(context.Context) error { return nil }
			case "停发时一路最后一帧写入未确认":
				guest.send = func(ctx context.Context, pcm []byte) error {
					if len(pcm) == 1600 {
						return nil
					}
					close(writing)
					<-ctx.Done()
					return ctx.Err()
				}
			}
			p.start()
			for _, src := range []string{"host", "guest"} {
				p.write(frame(src, 1, 0, 800))
				p.wrote(src, 800)
			}
			if tc.mode == "停发时一路最后一帧写入未确认" {
				p.write(frame("guest", 2, 800, 400))
				select {
				case <-writing:
				case <-time.After(time.Second):
					require.FailNow(t, "未进入尾帧写入")
				}
			}
			if tc.beforeStop {
				err := errors.New(tc.reason)
				if tc.mode == "先于 finish 收到 EOF" {
					err = io.EOF
				}
				guest.fail <- err
				assert.Equal(t, tc.reason, p.read("error")["code"])
			} else {
				p.write(group("stop"))
			}
			p.read("stopped")
			select {
			case <-started:
			case <-time.After(time.Second):
				require.FailNow(t, "健康声道未进入收尾")
			}
			select {
			case <-store.called:
				assert.Fail(t, "定稿到达之前就调用了 Store")
			default:
			}
			close(release)
			if tc.tail && !tc.beforeStop {
				assert.Equal(t, map[string]any{"type": "transcript", "epoch": float64(3), "source": "host", "requestId": "id-host", "itemId": "tail", "text": "模拟", "final": true}, p.read("transcript"))
			}
			assert.Equal(t, tc.reason, p.read("closed")["code"])
			p.wait()
			assert.Equal(t, 1, store.calls)
			assert.Equal(t, map[string]int64{"host": 800, "guest": 800}, p.closed)
			assert.Equal(t, map[string]Meter{
				"host":  {RequestID: "id-host", Seconds: 1, Complete: true},
				"guest": {RequestID: "id-guest", Seconds: 1},
			}, store.meters)
		})
	}
}

func TestServeChecksMeterRequestAndSentUpperBound(t *testing.T) {
	p := newProbe(t)
	store := p.useMeters(map[string]Meter{
		"host":  {RequestID: "id-host", Seconds: 2, Complete: true},
		"guest": {RequestID: "id-host", Seconds: 1, Complete: true},
	})
	p.start()
	for _, src := range []string{"host", "guest"} {
		p.write(frame(src, 1, 0, 800))
		p.wrote(src, 800)
	}
	p.write(group("stop"))
	p.read("stopped")
	p.read("closed")
	p.wait()
	assert.Equal(t, 1, store.calls)
	assert.Equal(t, map[string]Meter{"host": {RequestID: "id-host", Seconds: 2, OutOfRange: true}}, store.meters)
}

func TestServeTranscriptUsesProviderRange(t *testing.T) {
	p := newProbe(t)
	start, end := int64(0), int64(1234)
	p.lanes["host"].last = Transcript{
		ItemID: "i-range", Text: "范围", Final: true, StartSample: &start, EndSample: &end,
	}
	p.start()
	p.write(frame("host", 1, 0, 1600))
	p.wrote("host", 1600)
	p.write(group("stop"))
	p.read("stopped")
	assert.Equal(t, map[string]any{
		"type": "transcript", "epoch": float64(3), "source": "host", "requestId": "id-host",
		"itemId": "i-range", "text": "范围", "final": true, "startSample": float64(0), "endSample": float64(1234),
	}, p.read("transcript"))
	p.read("closed")
	p.wait()
}

func twoStreams(seq, through int64, expires time.Time) Grant {
	return Grant{GrantSeq: seq, ExpiresAt: expires, Streams: []Stream{
		{Source: "host", RequestID: "id-host", ThroughSample: through},
		{Source: "guest", RequestID: "id-guest", ThroughSample: through},
	}}
}

func (p *probe) renew(seq int) {
	m := group("renew")
	m["grantSeq"] = seq
	p.write(m)
}

func TestServeGrantClock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
		ms    float64
		seq   int
	}{
		{"建连后复核绝对到期点", 2 * time.Second, 3000, 1},
		{"临期不顺延", 4500 * time.Millisecond, 500, 1},
		{"建连期间已过期", 5 * time.Second, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newProbe(t)
			start := time.Now()
			var offset atomic.Int64
			p.now = func() time.Time { return start.Add(time.Duration(offset.Load())) }
			p.grant = func(_ context.Context, prev int64, _ map[string]int64) (Grant, error) {
				return twoStreams(prev+1, 80000, start.Add(5*time.Second)), nil
			}
			p.dial = func(_ context.Context, src, _ string) (Lane, error) {
				offset.Store(int64(tc.delay))
				return p.lanes[src], nil
			}
			ack := p.open()
			p.write(ack)
			if tc.seq == 0 {
				assert.Equal(t, "GRANT_EXPIRED", p.read("error")["code"])
			} else {
				g := p.read("grant")
				assert.Equal(t, tc.ms, g["validForMs"])
				assert.EqualValues(t, tc.seq, g["grantSeq"])
				expiry, err := time.Parse(time.RFC3339Nano, g["expiresAt"].(string))
				require.NoError(t, err)
				assert.True(t, expiry.Equal(p.now().Add(time.Duration(tc.ms)*time.Millisecond)))
				offset.Add(int64(5 * time.Second))
				p.write(frame("host", 1, 0, 1))
				assert.Equal(t, "GRANT_EXPIRED", p.read("stopped")["code"])
			}
			p.wait()
			assert.Len(t, p.grants, max(1, tc.seq))
			assert.Empty(t, p.lanes["host"].writes)
			assert.Zero(t, p.closed["host"])
		})
	}
}

func TestServeRenewalWithoutAdditionalSamplesKeepsDeadline(t *testing.T) {
	p := newProbe(t)
	start := time.Now()
	var elapsed atomic.Int64
	p.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	p.grant = func(_ context.Context, prev int64, _ map[string]int64) (Grant, error) {
		return twoStreams(prev+1, 80000, start.Add(5200*time.Millisecond)), nil
	}
	old := p.start()
	elapsed.Store(int64(2 * time.Second))
	p.renew(1)
	next := p.read("grant")
	assert.EqualValues(t, 2, next["grantSeq"])
	assert.Equal(t, old["streams"], next["streams"])
	assert.Equal(t, old["expiresAt"], next["expiresAt"])
	assert.EqualValues(t, 3000, next["validForMs"])
	p.write(group("stop"))
	p.read("stopped")
	p.read("closed")
	p.wait()
	assert.Equal(t, []int64{0, 1}, p.grants)
}

func TestServeRejectsExpiredRenewalAndRevocation(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
	}{
		{"原许可过期才返回", nil, "GRANT_EXPIRED"},
		{"撤销", errors.New("ACCESS_REVOKED"), "ACCESS_REVOKED"},
		{"未知错误", errors.New("detail-should-not-leak"), "UNAVAILABLE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newProbe(t)
			start := time.Now()
			var elapsed atomic.Int64
			p.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
			p.grant = func(_ context.Context, prev int64, _ map[string]int64) (Grant, error) {
				if prev == 0 {
					return twoStreams(1, 32000, start.Add(2*time.Second)), nil
				}
				if tc.err != nil {
					return Grant{}, tc.err
				}
				elapsed.Store(int64(2 * time.Second))
				return twoStreams(2, 64000, start.Add(4*time.Second)), nil
			}
			p.start()
			p.renew(1)
			if tc.code == "GRANT_EXPIRED" {
				assert.Equal(t, tc.code, p.read("stopped")["code"])
			} else {
				msg := p.read("error")
				assert.Equal(t, tc.code, msg["code"])
				assert.NotContains(t, msg["message"], "detail")
			}
			p.wait()
			assert.Equal(t, []int64{0, 1}, p.grants)
			for _, l := range p.lanes {
				assert.Empty(t, l.writes)
				assert.Equal(t, int32(1), l.closed.Load())
			}
		})
	}
}

func TestServeGrantExpirySealsAndReturnsLateFinal(t *testing.T) {
	p := newProbe(t)
	start := time.Now()
	var elapsed atomic.Int64
	p.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	p.grant = func(_ context.Context, _ int64, _ map[string]int64) (Grant, error) {
		return twoStreams(1, 32000, start.Add(time.Second)), nil
	}
	p.lanes["guest"].last = Transcript{ItemID: "late", Text: "余音", Final: true}
	p.start()
	p.write(frame("host", 1, 0, 800))
	p.wrote("host", 800)
	elapsed.Store(int64(time.Second))
	p.write(frame("guest", 1, 0, 800))
	assert.Equal(t, "GRANT_EXPIRED", p.read("stopped")["code"])
	assert.Equal(t, "late", p.read("transcript")["itemId"])
	assert.Equal(t, "GRANT_EXPIRED", p.read("closed")["code"])
	p.wait()
	assert.Empty(t, p.lanes["guest"].writes)
	assert.Equal(t, map[string]int64{"host": 800, "guest": 0}, p.closed)
}

func TestServeExpiryClosesDespiteMissingFinal(t *testing.T) {
	p := newProbe(t)
	p.grant = func(_ context.Context, _ int64, _ map[string]int64) (Grant, error) {
		return twoStreams(1, 32000, time.Now().Add(100*time.Millisecond)), nil
	}
	p.lanes["guest"].finish = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	p.start()
	assert.Equal(t, "GRANT_EXPIRED", p.read("stopped")["code"])
	start := time.Now()
	p.write(frame("guest", 1, 0, 800))
	assert.Equal(t, "GRANT_EXPIRED", p.read("closed")["code"])
	p.wait()
	assert.Less(t, time.Since(start), 3*time.Second)
	assert.Equal(t, 1, p.sealCount)
	assert.Equal(t, "GRANT_EXPIRED", p.sealReason)
	assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.closed)
	assert.Empty(t, p.lanes["guest"].writes)
	assert.Equal(t, int32(1), p.lanes["guest"].closed.Load())
}

func TestServeExhaustionCutsAtShortestCoveredSample(t *testing.T) {
	p := newProbe(t)
	p.grant = func(_ context.Context, prev int64, _ map[string]int64) (Grant, error) {
		if prev != 0 {
			return Grant{}, errors.New("CREDITS_EXHAUSTED")
		}
		g := twoStreams(1, 640, time.Now().Add(2*time.Second))
		g.Streams[0].ThroughSample = 1000
		return g, nil
	}
	p.start()
	p.renew(1)
	p.write(frame("host", 1, 0, 1600))
	p.wrote("host", 640)
	assert.Equal(t, "CREDITS_EXHAUSTED", p.read("stopped")["code"])
	assert.Equal(t, "CREDITS_EXHAUSTED", p.read("closed")["code"])
	p.wait()
	assert.Equal(t, map[string]int64{"host": 640, "guest": 0}, p.closed)
	assert.Equal(t, []int64{0, 1}, p.grants)
}

func TestServeRenewalUsesOnlySuccessfulWrites(t *testing.T) {
	p := newProbe(t)
	p.start()
	p.write(frame("guest", 1, 0, 800))
	p.wrote("guest", 800)
	p.renew(1)
	assert.Equal(t, float64(2), p.read("grant")["grantSeq"])
	p.renew(1)
	assert.Equal(t, "CONFLICT", p.read("error")["code"])
	p.wait()
	assert.Equal(t, []int64{0, 1}, p.grants)
	assert.Equal(t, map[string]int64{"host": 0, "guest": 800}, p.calls[1])
	assert.Equal(t, p.calls[1], p.closed)
}

func TestServeWaitsForOtherSourceBeforeExceedingSkew(t *testing.T) {
	for _, sources := range [][2]string{{"host", "guest"}, {"guest", "host"}} {
		lead, peer := sources[0], sources[1]
		t.Run(lead, func(t *testing.T) {
			p := newProbe(t)
			order := make(chan string, 4)
			for _, src := range sources {
				p.lanes[src].send = func(context.Context, []byte) error {
					order <- src
					return nil
				}
			}
			p.start()
			p.write(frame(lead, 1, 0, 3200))
			p.wrote(lead, 3200)
			p.write(frame(lead, 2, 3200, 1600))
			p.queued()
			p.write(frame(peer, 1, 0, 1200))
			p.write(frame(peer, 2, 1200, 400))
			for _, want := range []string{lead, peer, peer, lead} {
				select {
				case src := <-order:
					assert.Equal(t, want, src)
				case <-time.After(time.Second):
					require.FailNow(t, "另一分路追平后没有发送等待帧")
				}
			}
			p.write(group("stop"))
			p.read("stopped")
			p.read("closed")
			p.wait()
			assert.Equal(t, map[string]int64{lead: 4800, peer: 1600}, p.closed)
		})
	}
}

func TestServeStalledSourceStopsBothWithActualPositions(t *testing.T) {
	start := time.Now()
	restoreFrameWait := SetFrameWaitForTesting(4 * time.Second)
	t.Cleanup(restoreFrameWait)
	p := newProbe(t)
	p.grant = func(_ context.Context, _ int64, _ map[string]int64) (Grant, error) {
		return twoStreams(1, 32000, start.Add(4500*time.Millisecond)), nil
	}
	p.start()
	p.write(frame("host", 1, 0, 3200))
	p.wrote("host", 3200)
	p.write(frame("host", 2, 3200, 1600))
	e := p.read("error")
	assert.Equal(t, "SOURCE_STALLED", e["code"])
	assert.Equal(t, map[string]any{"host": float64(3200), "guest": float64(0)}, e["positions"])
	assert.Equal(t, "SOURCE_STALLED", p.read("stopped")["code"])
	assert.Equal(t, "SOURCE_STALLED", p.read("closed")["code"])
	p.wait()
	assert.Empty(t, p.lanes["host"].writes)
	assert.Empty(t, p.lanes["guest"].writes)
	assert.Equal(t, map[string]int64{"host": 3200, "guest": 0}, p.closed)
}

func TestServeRejectsBurstDespiteFrequentCheckpoints(t *testing.T) {
	p := newProbe(t)
	at := time.Now()
	p.now = func() time.Time { return at }
	p.start()
	for i := range 5 {
		for _, source := range []string{"host", "guest"} {
			p.write(frame(source, i+1, i*3200, 3200))
			p.wrote(source, 3200)
		}
	}
	p.write(frame("host", 6, 16000, 3200))
	assert.Equal(t, "INVALID_ARGUMENT", p.read("error")["code"])
	p.wait()
	assert.Equal(t, int64(16000), p.closed["host"])
}

func TestServeInvalidIntentAndSingleFault(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
	}{
		{"sources", []string{"host"}}, {"sources", []string{"guest", "guest"}}, {"singleReason", "deviceFault"},
		{"model", "another-model"}, {"sampleRate", 8000}, {"epoch", 0}, {"format", "wav"}, {"channels", 2}, {"price", 1},
	} {
		t.Run(tc.field, func(t *testing.T) {
			p := newProbe(t)
			p.connect()
			v := intent()
			v[tc.field] = tc.value
			p.write(v)
			assert.Equal(t, "INVALID_ARGUMENT", p.read("error")["code"])
			p.wait()
			assert.Nil(t, p.opened)
			assert.Zero(t, p.closeCount)
			assert.Zero(t, p.dials.Load())
		})
	}
	p := newProbe(t)
	p.connect()
	v := intent()
	v["sources"] = []string{"guest"}
	v["singleReason"] = "deviceFault"
	p.write(v)
	ack := p.read("opened")
	ack["type"] = "acknowledge"
	p.write(ack)
	assert.Len(t, p.read("grant")["streams"], 1)
	p.write(frame("guest", 1, 0, 1))
	p.wrote("guest", 1)
	p.write(frame("host", 1, 0, 1))
	assert.Equal(t, "INVALID_ARGUMENT", p.read("error")["code"])
	p.wait()
	assert.Equal(t, int32(1), p.dials.Load())
	assert.Equal(t, map[string]int64{"guest": 1}, p.closed)
}

func TestServeAudioVersion(t *testing.T) {
	p := newProbe(t)
	p.start()
	p.write(frame("host", 1, 0, 10))
	p.wrote("host", 10)
	v := frame("host", 2, 10, 10)
	delete(v, "version")
	p.write(v)
	assert.Equal(t, "INVALID_ARGUMENT", p.read("error")["code"])
	p.wait()
	assert.Equal(t, map[string]int64{"host": 10, "guest": 0}, p.closed)
}

func TestServeTerminalEventsIncludeConfirmedPositions(t *testing.T) {
	p := newProbe(t)
	p.start()
	p.write(frame("guest", 1, 0, 37))
	p.wrote("guest", 37)
	p.write(frame("guest", 3, 37, 16))
	for _, kind := range []string{"error", "stopped", "closed"} {
		e := p.read(kind)
		assert.Equal(t, "INVALID_ARGUMENT", e["code"])
		assert.Equal(t, "group", e["groupRequestId"])
		assert.EqualValues(t, 3, e["epoch"])
		assert.Equal(t, map[string]any{"host": float64(0), "guest": float64(37)}, e["positions"])
	}
	p.wait()
	assert.Equal(t, map[string]int64{"host": 0, "guest": 37}, p.closed)
}

func TestServeRejectsDirtyFrames(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
	}{
		{"source", "unknown"}, {"epoch", 4}, {"version", 2}, {"version", 0}, {"version", 1.5},
		{"version", "1"}, {"version", nil}, {"seq", 2}, {"seq", 1.5}, {"startSample", 1}, {"startSample", nil},
		{"startSample", uint64(1) << 63}, {"audio", "AQ=="}, {"audio", ""}, {"audio", "AA\nA="}, {"audio", "not-base64"},
		{"audio", make([]byte, 6402)}, {"format", "pcm"}, {"Epoch", 3},
	} {
		t.Run(tc.field, func(t *testing.T) {
			p := newProbe(t)
			p.start()
			v := frame("host", 1, 0, 10)
			v[tc.field] = tc.value
			p.write(v)
			assert.Equal(t, "INVALID_ARGUMENT", p.read("error")["code"])
			p.wait()
			assert.Empty(t, p.lanes["host"].writes)
			assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.closed)
		})
	}
	for _, tc := range []struct {
		kind int
		raw  string
	}{
		{websocket.TextMessage, `{"type":"audio","version":1,"source":"host","epoch":9,"epoch":3,"seq":1,"startSample":0,"audio":"AAA="}`},
		{websocket.TextMessage, `{"type":"audio","version":2,"version":1,"source":"host","epoch":3,"seq":1,"startSample":0,"audio":"AAA="}`},
		{websocket.BinaryMessage, `{"type":"audio","version":1,"source":"host","epoch":3,"seq":1,"startSample":0,"audio":"AAA="}`},
		{websocket.TextMessage, `{"type":"audio","version":1,"source":"host","epoch":3,"seq":1,"startSample":0,"audio":"AAA="}{}`},
	} {
		p := newProbe(t)
		p.start()
		require.NoError(t, p.ws.WriteMessage(tc.kind, []byte(tc.raw)))
		assert.Equal(t, "INVALID_ARGUMENT", p.read("error")["code"])
		p.wait()
		assert.Empty(t, p.lanes["host"].writes)
	}
}

func TestServeAdmissionAndDialFailure(t *testing.T) {
	for _, tc := range []string{"wrongId", "noCredit", "duplicateSource", "beyondFiveSeconds", "onlyOne", "zeroSeq", "incompleteAck", "earlyAudio"} {
		t.Run(tc, func(t *testing.T) {
			p := newProbe(t)
			if tc == "noCredit" {
				p.prepare = func(context.Context) error { return errors.New("CREDITS_EXHAUSTED") }
			}
			p.grant = func(_ context.Context, _ int64, _ map[string]int64) (Grant, error) {
				g := twoStreams(1, 80000, time.Now().Add(5*time.Second))
				switch tc {
				case "wrongId":
					g.Streams[0].RequestID = "id-guest"
				case "duplicateSource":
					g.Streams[1] = g.Streams[0]
				case "beyondFiveSeconds":
					g.Streams[0].ThroughSample++
				case "onlyOne":
					g.Streams = g.Streams[:1]
				case "zeroSeq":
					g.GrantSeq = 0
				}
				return g, nil
			}
			ack := p.open()
			switch tc {
			case "incompleteAck":
				ack["streams"] = ack["streams"].([]any)[:1]
				p.write(ack)
			case "earlyAudio":
				p.write(frame("host", 1, 0, 10))
			default:
				p.write(ack)
			}
			e := p.read("error")
			p.wait()
			if tc == "noCredit" {
				assert.Equal(t, "CREDITS_EXHAUSTED", e["code"])
			}
			switch tc {
			case "earlyAudio", "incompleteAck":
				assert.Zero(t, p.prepares)
				fallthrough
			case "noCredit":
				assert.Empty(t, p.grants)
				assert.Zero(t, p.dials.Load())
			default:
				assert.Equal(t, []int64{0}, p.grants)
				assert.Equal(t, int32(2), p.dials.Load())
			}
			assert.Zero(t, p.closed["host"])
		})
	}
	p := newProbe(t)
	hostReady := make(chan struct{})
	p.dial = func(ctx context.Context, src, _ string) (Lane, error) {
		if src == "host" {
			close(hostReady)
			return p.lanes[src], nil
		}
		select {
		case <-hostReady:
			return nil, errors.New("CREDITS_EXHAUSTED")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ack := p.open()
	p.write(ack)
	assert.Equal(t, "UPSTREAM_UNAVAILABLE", p.read("error")["code"])
	p.wait()
	assert.Equal(t, int32(1), p.lanes["host"].closed.Load())
	assert.Empty(t, p.lanes["host"].writes)
}

func TestServeUpstreamFailureCodes(t *testing.T) {
	for _, tc := range []struct {
		stage, upstream, code string
	}{
		{"dial", "UPSTREAM_PAYMENT_REQUIRED", "UPSTREAM_PAYMENT_REQUIRED"},
		{"dial", "UPSTREAM_RATE_LIMITED", "UPSTREAM_RATE_LIMITED"},
		{"dial", "UPSTREAM_AUTH_FAILED", "UPSTREAM_AUTH_FAILED"},
		{"receive", "UPSTREAM_PROTOCOL_ERROR", "UPSTREAM_PROTOCOL_ERROR"},
		{"receive", "CREDITS_EXHAUSTED", "UPSTREAM_UNAVAILABLE"},
		{"send", "模拟的内部错误细节", "UPSTREAM_UNAVAILABLE"},
	} {
		t.Run(tc.upstream, func(t *testing.T) {
			p := newProbe(t)
			err := errors.New(tc.upstream)
			switch tc.stage {
			case "dial":
				p.dial = func(_ context.Context, _, _ string) (Lane, error) { return nil, err }
				p.write(p.open())
			case "receive":
				p.start()
				p.lanes["guest"].fail <- err
			case "send":
				p.lanes["host"].send = func(context.Context, []byte) error { return err }
				p.start()
				p.write(frame("host", 1, 0, 110))
			}
			e := p.read("error")
			assert.Equal(t, tc.code, e["code"])
			assert.NotContains(t, e["message"], "内部错误细节")
			p.wait()
			assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.closed)
		})
	}
}

func TestServeLocalizesOnlyPublicErrorCodes(t *testing.T) {
	p := newProbe(t)
	p.prepare = func(context.Context) error { return errors.New("内部错误细节") }
	var code string
	p.message = func(c string) string {
		code = c
		return "转写暂不可用"
	}
	p.write(p.open())
	e := p.read("error")
	assert.Equal(t, "UNAVAILABLE", e["code"])
	assert.Equal(t, "转写暂不可用", e["message"])
	p.wait()
	assert.Equal(t, "UNAVAILABLE", code)
}

func TestServeCheckpointFailureStopsBoth(t *testing.T) {
	p := newProbe(t)
	p.checkpoint = func(ctx context.Context, sent map[string]int64) error { return errors.New("simulated store failure") }
	p.start()
	for i := range 4 {
		p.write(frame("host", i+1, i*3200, 3200))
		p.wrote("host", 3200)
		if i < 3 {
			p.write(frame("guest", i+1, i*3200, 3200))
			p.wrote("guest", 3200)
		}
	}
	assert.Equal(t, "UNAVAILABLE", p.read("error")["code"])
	p.wait()
	expected := map[string]int64{"host": 12800, "guest": 9600}
	assert.Equal(t, []map[string]int64{expected}, p.checkpoints)
	assert.Equal(t, expected, p.closed)
	for _, l := range p.lanes {
		assert.Equal(t, int32(1), l.closed.Load())
	}
}

func TestServeChecksRevocationWhileIdle(t *testing.T) {
	p := newProbe(t)
	entered, release := make(chan struct{}), make(chan struct{})
	p.checkpoint = func(ctx context.Context, _ map[string]int64) error {
		close(entered)
		select {
		case <-release:
			return errors.New("ACCESS_REVOKED")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	p.start()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "空闲时没有复核撤权")
	}
	p.write(frame("host", 1, 0, 320))
	p.queued()
	close(release)
	assert.Equal(t, "ACCESS_REVOKED", p.read("error")["code"])
	p.wait()
	assert.Equal(t, []map[string]int64{{"host": 0, "guest": 0}}, p.checkpoints)
	assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.closed)
	assert.Empty(t, p.lanes["host"].writes)
}

func TestServeRechecksOverdueIdleBeforeNextWrite(t *testing.T) {
	p := newProbe(t)
	start := time.Now()
	var elapsed atomic.Int64
	p.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	p.checkpoint = func(context.Context, map[string]int64) error { return errors.New("ACCESS_REVOKED") }
	p.start()
	elapsed.Store(int64(time.Second))
	p.write(frame("guest", 1, 0, 160))
	assert.Equal(t, "ACCESS_REVOKED", p.read("error")["code"])
	p.wait()
	assert.Equal(t, []map[string]int64{{"host": 0, "guest": 0}}, p.checkpoints)
	assert.Empty(t, p.lanes["guest"].writes)
	assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.closed)
}

func TestServePeriodicCheckpointAndStop(t *testing.T) {
	p := newProbe(t)
	entered := make(chan struct{})
	p.checkpoint = func(ctx context.Context, _ map[string]int64) error { close(entered); <-ctx.Done(); return ctx.Err() }
	p.start()
	p.write(frame("host", 1, 0, 1600))
	p.wrote("host", 1600)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "低流量未按时合并提交")
	}
	p.write(frame("guest", 1, 0, 3200))
	p.write(group("stop"))
	assert.Equal(t, "CLIENT_STOPPED", p.read("stopped")["code"])
	p.read("closed")
	p.wait()
	assert.Empty(t, p.lanes["guest"].writes)
	assert.Equal(t, map[string]int64{"host": 1600, "guest": 0}, p.closed)
}

func TestServeCancelInflightAndDiscardQueuedAudio(t *testing.T) {
	for _, tc := range []string{"stop", "cancel", "disconnect", "peerFailed", "peerRevoked", "sendFailed"} {
		t.Run(tc, func(t *testing.T) {
			p := newProbe(t)
			entered := make(chan struct{})
			p.lanes["host"].send = func(ctx context.Context, pcm []byte) error {
				p.check(ctx)
				close(entered)
				if tc == "sendFailed" {
					return errors.New("upstream detail")
				}
				<-ctx.Done()
				if tc == "stop" {
					return nil
				}
				return ctx.Err()
			}
			p.start()
			p.write(frame("host", 1, 0, 123))
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				require.FailNow(t, "未进入写入")
			}
			if tc != "sendFailed" {
				p.write(frame("guest", 1, 0, 456))
			}
			switch tc {
			case "stop":
				p.write(group("stop"))
			case "cancel":
				p.cancel()
			case "disconnect":
				require.NoError(t, p.ws.Close())
			case "peerFailed":
				p.lanes["guest"].fail <- errors.New("CREDITS_EXHAUSTED")
			case "peerRevoked":
				p.lanes["guest"].fail <- errors.New("ACCESS_REVOKED")
			}
			p.wait()
			assert.Zero(t, p.closed["guest"])
			assert.Empty(t, p.lanes["guest"].writes)
			if tc == "stop" {
				assert.Equal(t, int64(123), p.closed["host"])
				assert.Equal(t, "CLIENT_STOPPED", p.reason)
			} else {
				assert.Zero(t, p.closed["host"])
				switch tc {
				case "peerRevoked":
					assert.Equal(t, "ACCESS_REVOKED", p.reason)
				case "peerFailed", "sendFailed":
					assert.Equal(t, "UPSTREAM_UNAVAILABLE", p.reason)
				default:
					assert.Equal(t, "UNAVAILABLE", p.reason)
				}
			}
			for _, l := range p.lanes {
				assert.Equal(t, int32(1), l.closed.Load())
			}
		})
	}
}

func TestServeSettlementUnknownNeverConfirmsClosed(t *testing.T) {
	p := newProbe(t)
	store := p.useMeters(nil)
	p.endErr = errors.New("private database detail")
	p.start()
	p.write(group("stop"))
	p.read("stopped")
	e := p.read("error")
	assert.Equal(t, "SETTLEMENT_PENDING", e["code"])
	assert.NotContains(t, e["message"], "private")
	assert.Equal(t, "group", e["groupRequestId"])
	assert.Equal(t, map[string]any{"host": float64(0), "guest": float64(0)}, e["positions"])
	p.wait()
	assert.Equal(t, 1, store.calls)
	require.EqualError(t, p.err, "SETTLEMENT_PENDING")
	_, _, err := p.ws.ReadMessage()
	require.Error(t, err)
}

func TestServeSealFailureReportsPendingUntilClose(t *testing.T) {
	p := newProbe(t)
	p.sealErr = errors.New("模拟封口应答丢失")
	p.start()
	p.write(frame("host", 1, 0, 321))
	p.wrote("host", 321)
	p.write(group("stop"))
	assert.Equal(t, "SETTLEMENT_PENDING", p.read("stopped")["code"])
	assert.Equal(t, "CLIENT_STOPPED", p.read("closed")["code"])
	p.wait()
	assert.Equal(t, "CLIENT_STOPPED", p.reason)
	assert.Equal(t, map[string]int64{"host": 321, "guest": 0}, p.closed)
}

// 控制帧由同一个读协程处理，返回时此前的消息已进队。
func (p *probe) queued() {
	p.t.Helper()
	require.NoError(p.t, p.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)))
	select {
	case <-p.barrier:
	case <-time.After(2 * time.Second):
		require.FailNow(p.t, "读端未处理前序消息")
	}
}

func TestServeJointTail(t *testing.T) {
	for _, mode := range []string{"both", "expired", "stop", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			p := newProbe(t)
			start := time.Now()
			var elapsed atomic.Int64
			p.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
			p.grant = func(ctx context.Context, prev int64, sent map[string]int64) (Grant, error) {
				if prev != 0 {
					return Grant{}, errors.New("CREDITS_EXHAUSTED")
				}
				return twoStreams(1, 640, start.Add(2*time.Second)), nil
			}
			started, release := make(chan struct{}), make(chan struct{})
			p.lanes["host"].send = func(ctx context.Context, _ []byte) error {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil
			}
			p.start()
			p.renew(1)
			p.write(frame("host", 1, 0, 640))
			select {
			case <-started:
			case <-time.After(time.Second):
				require.FailNow(t, "未到达末帧")
			}
			p.write(frame("guest", 1, 0, 800))
			p.queued()
			want := map[string]int64{"host": 640, "guest": 0}
			switch mode {
			case "both":
				want["guest"] = 640
				close(release)
			case "expired":
				elapsed.Store(int64(2 * time.Second))
				close(release)
			case "stop":
				p.write(group("stop"))
			case "revoked":
				p.lanes["guest"].fail <- errors.New("ACCESS_REVOKED")
			}
			if mode == "revoked" {
				assert.Equal(t, "ACCESS_REVOKED", p.read("error")["code"])
			} else {
				assert.Equal(t, "CREDITS_EXHAUSTED", p.read("stopped")["code"])
			}
			p.wait()
			assert.Equal(t, want, p.closed)
			if mode == "both" {
				p.wrote("guest", 640)
			} else {
				assert.Empty(t, p.lanes["guest"].writes)
			}
		})
	}
}

func TestServeJointTailIgnoresRenewalsAndExtraAudio(t *testing.T) {
	for _, tc := range []struct {
		lead, peer, reason string
	}{
		{"host", "guest", "GRANT_EXPIRED"},
		{"guest", "host", "CREDITS_EXHAUSTED"},
		{"host", "guest", "TOKEN_LIMIT"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			p := newProbe(t)
			p.grant = func(_ context.Context, prev int64, _ map[string]int64) (Grant, error) {
				if prev != 0 {
					return Grant{}, errors.New(tc.reason)
				}
				return twoStreams(1, 640, time.Now().Add(2*time.Second)), nil
			}
			p.start()
			wantGrants := []int64{0}
			if tc.reason != "GRANT_EXPIRED" {
				p.renew(1)
				wantGrants = append(wantGrants, 1)
			}
			p.write(frame(tc.lead, 1, 0, 640))
			p.wrote(tc.lead, 640)
			p.renew(1)
			p.write(frame(tc.lead, 2, 640, 320))
			p.write(frame(tc.peer, 1, 0, 240))
			p.renew(1)
			p.write(frame(tc.peer, 2, 240, 800))
			assert.Equal(t, tc.reason, p.read("stopped")["code"])
			assert.Equal(t, tc.reason, p.read("closed")["code"])
			p.wait()
			assert.Equal(t, wantGrants, p.grants)
			assert.Equal(t, map[string]int64{"host": 640, "guest": 640}, p.closed)
			p.wrote(tc.peer, 240)
			p.wrote(tc.peer, 400)
			assert.Empty(t, p.lanes[tc.lead].writes)
			assert.Empty(t, p.lanes[tc.peer].writes)
		})
	}
}

func TestJointTailWindow(t *testing.T) {
	// 用虚拟时钟让首路先写完，第二路在等待开始 30ms 后才到达。
	const ms = time.Millisecond
	for _, tc := range []struct {
		name       string
		validFor   time.Duration
		interrupt  string
		partial    bool
		blockWrite bool
		wantTime   time.Duration
		wantGuest  int64
	}{
		{name: "错峰到达", validFor: time.Second, wantTime: 30 * ms, wantGuest: 640},
		{name: "许可先到期", validFor: 20 * ms, wantTime: 20 * ms},
		{name: "分帧不重置等待", validFor: time.Second, partial: true, wantTime: 100 * ms, wantGuest: 320},
		{name: "尾帧写入受原许可约束", validFor: 50 * ms, blockWrite: true, wantTime: 50 * ms},
		{name: "主动停止", validFor: time.Second, interrupt: stopped, wantTime: 10 * ms},
		{name: "撤销", validFor: time.Second, interrupt: "ACCESS_REVOKED", wantTime: 10 * ms},
		{name: "断线", validFor: time.Second, interrupt: unavailable, wantTime: 10 * ms},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newProbe(t)
				flow, halt := context.WithCancelCause(t.Context())
				defer halt(nil)
				start := time.Now()
				auth := permit{seq: 1, limit: 640, ends: map[string]int64{"host": 640, "guest": 640},
					deadline: start.Add(tc.validFor), expires: start.Add(tc.validFor).UTC()}
				s := &session{
					flow: flow, now: time.Now, checkedAt: start, billingHour: start.UTC().Truncate(time.Hour),
					permit: auth, renewalDenied: exhausted, commands: make(chan command, 3),
					sent:  map[string]int64{"host": 0, "guest": 0},
					lanes: map[string]*sessionLane{"host": {Lane: p.lanes["host"]}, "guest": {Lane: p.lanes["guest"]}},
				}
				if tc.blockWrite {
					p.lanes["guest"].send = func(ctx context.Context, _ []byte) error {
						<-ctx.Done()
						return ctx.Err()
					}
				}
				enqueue := func(source string, seq, pos, samples int64) {
					s.queued.Add(1)
					s.commands <- command{kind: "audio", source: source, seq: seq, start: pos,
						pcm: make([]byte, 2*samples), at: time.Now(), auth: &auth}
				}
				enqueue("host", 1, 0, 640)
				n := int64(800)
				if tc.partial {
					n = 320
					defer time.AfterFunc(110*ms, func() { enqueue("guest", 2, 320, 320) }).Stop()
				}
				defer time.AfterFunc(30*ms, func() { enqueue("guest", 1, 0, n) }).Stop()
				reason := exhausted
				if tc.interrupt != "" {
					reason = tc.interrupt
					defer time.AfterFunc(10*ms, func() { halt(errors.New(tc.interrupt)) }).Stop()
				}
				require.EqualError(t, s.run(), reason)
				assert.Equal(t, tc.wantTime, time.Since(start))
				assert.Equal(t, map[string]int64{"host": 640, "guest": tc.wantGuest}, s.sent)
				assert.Len(t, p.lanes["host"].writes, 1)
				if tc.wantGuest == 0 {
					assert.Empty(t, p.lanes["guest"].writes)
				} else {
					require.Len(t, p.lanes["guest"].writes, 1)
					assert.Len(t, <-p.lanes["guest"].writes, int(2*tc.wantGuest))
				}
			})
		})
	}
}

func TestServeCreditDenialAtDeadline(t *testing.T) {
	p := newProbe(t)
	start := time.Now()
	var elapsed atomic.Int64
	p.now = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	p.grant = func(_ context.Context, prev int64, _ map[string]int64) (Grant, error) {
		if prev == 0 {
			return twoStreams(1, 1600, start.Add(100*time.Millisecond)), nil
		}
		elapsed.Store(int64(100 * time.Millisecond))
		return Grant{}, errors.New("CREDITS_EXHAUSTED")
	}
	p.start()
	p.renew(1)
	assert.Equal(t, "CREDITS_EXHAUSTED", p.read("stopped")["code"])
	assert.Equal(t, "CREDITS_EXHAUSTED", p.read("closed")["code"])
	p.wait()
	assert.Equal(t, "CREDITS_EXHAUSTED", p.reason)
	assert.Equal(t, []int64{0, 1}, p.grants)
	assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.closed)
}

func TestServePrepareTimeoutReleasesWithoutDial(t *testing.T) {
	p := newProbe(t)
	p.prepare = func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	p.write(p.open())
	assert.Equal(t, "UNAVAILABLE", p.read("error")["code"])
	p.read("closed")
	p.wait()
	assert.Zero(t, p.dials.Load())
	assert.Equal(t, 1, p.prepares)
	assert.Empty(t, p.grants)
	assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.closed)
}

func TestServeFirstGrantTimeoutReleasesAndClosesBoth(t *testing.T) {
	p := newProbe(t)
	p.grant = func(ctx context.Context, _ int64, _ map[string]int64) (Grant, error) {
		<-ctx.Done()
		return Grant{}, ctx.Err()
	}
	p.write(p.open())
	assert.Equal(t, "UNAVAILABLE", p.read("error")["code"])
	p.read("closed")
	p.wait()
	assert.Equal(t, int32(2), p.dials.Load())
	assert.Equal(t, 1, p.prepares)
	assert.Equal(t, []int64{0}, p.grants)
	assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.closed)
	for _, l := range p.lanes {
		assert.Empty(t, l.writes)
		assert.Equal(t, int32(1), l.closed.Load())
	}
}

func TestServeAckReadTimeout(t *testing.T) {
	p := newProbe(t)
	p.open()
	p.queued()
	// 触发实际回环套接字的读超时，不必等待完整握手时间。
	require.NoError(t, (<-p.serverConn).UnderlyingConn().SetReadDeadline(time.Now()))
	assert.Equal(t, "UNAVAILABLE", p.read("error")["code"])
	p.wait()
	assert.Zero(t, p.dials.Load())
	assert.Empty(t, p.grants)
	assert.Equal(t, map[string]int64{"host": 0, "guest": 0}, p.closed)
}

func TestServeFrameQueuedDuringRenewal(t *testing.T) {
	p := newProbe(t)
	entered, release := make(chan struct{}), make(chan struct{})
	p.grant = func(ctx context.Context, prev int64, _ map[string]int64) (Grant, error) {
		if prev == 0 {
			return twoStreams(1, 640, time.Now().Add(3*time.Second)), nil
		}
		close(entered)
		select {
		case <-ctx.Done():
			return Grant{}, ctx.Err()
		case <-release:
		}
		return twoStreams(2, 1600, time.Now().Add(3*time.Second)), nil
	}
	p.start()
	p.renew(1)
	select {
	case <-entered:
	case <-time.After(time.Second):
		require.FailNow(t, "未进入续用")
	}
	p.write(frame("guest", 1, 0, 1000))
	p.queued()
	close(release)
	assert.EqualValues(t, 2, p.read("grant")["grantSeq"])
	p.wrote("guest", 640)
	p.wait()
	assert.Equal(t, int64(640), p.closed["guest"])
	assert.Empty(t, p.lanes["guest"].writes)
}

func TestServeAudioHeldForPeerRetainsEnqueueGrant(t *testing.T) {
	p := newProbe(t)
	p.grant = func(_ context.Context, prev int64, _ map[string]int64) (Grant, error) {
		if prev == 0 {
			return twoStreams(1, 4000, time.Now().Add(3*time.Second)), nil
		}
		return twoStreams(2, 7200, time.Now().Add(3*time.Second)), nil
	}
	p.start()
	p.write(frame("host", 1, 0, 3200))
	p.wrote("host", 3200)
	p.write(frame("host", 2, 3200, 1600))
	p.queued()
	p.renew(1)
	assert.EqualValues(t, 2, p.read("grant")["grantSeq"])
	p.write(frame("guest", 1, 0, 800))
	p.wrote("guest", 800)
	p.wrote("host", 800)
	assert.Equal(t, "GRANT_EXPIRED", p.read("stopped")["code"])
	p.read("closed")
	p.wait()
	assert.Equal(t, []int64{0, 1}, p.grants)
	require.Len(t, p.calls, 2)
	assert.Equal(t, map[string]int64{"host": 3200, "guest": 0}, p.calls[1])
	assert.Equal(t, map[string]int64{"host": 4000, "guest": 800}, p.closed)
}

func TestServeDiscardsHeldFramesWhenRenewalIsInterrupted(t *testing.T) {
	for _, reason := range []string{"CLIENT_STOPPED", "ACCESS_REVOKED", "SOURCE_STALLED"} {
		t.Run(reason, func(t *testing.T) {
			p := newProbe(t)
			entered := make(chan struct{})
			p.grant = func(ctx context.Context, prev int64, _ map[string]int64) (Grant, error) {
				if prev == 0 {
					return twoStreams(1, 80000, time.Now().Add(5*time.Second)), nil
				}
				close(entered)
				<-ctx.Done()
				return Grant{}, ctx.Err()
			}
			p.start()
			p.write(frame("host", 1, 0, 3200))
			p.wrote("host", 3200)
			p.write(frame("host", 2, 3200, 1600))
			p.renew(1)
			select {
			case <-entered:
			case <-time.After(time.Second):
				require.FailNow(t, "未进入续用")
			}
			if reason != "SOURCE_STALLED" {
				p.write(frame("guest", 1, 0, 3200))
				p.queued()
			}
			switch reason {
			case "CLIENT_STOPPED":
				p.write(group("stop"))
			case "ACCESS_REVOKED":
				p.lanes["guest"].fail <- errors.New(reason)
			}
			if reason != "CLIENT_STOPPED" {
				assert.Equal(t, reason, p.read("error")["code"])
			}
			assert.Equal(t, reason, p.read("stopped")["code"])
			assert.Equal(t, reason, p.read("closed")["code"])
			p.wait()
			assert.Equal(t, []int64{0, 1}, p.grants)
			assert.Equal(t, map[string]int64{"host": 3200, "guest": 0}, p.closed)
			assert.Empty(t, p.lanes["host"].writes)
			assert.Empty(t, p.lanes["guest"].writes)
		})
	}
}

func TestServeTokenRenewalDenialPreservesExistingCoverage(t *testing.T) {
	p := newProbe(t)
	p.grant = func(_ context.Context, prev int64, _ map[string]int64) (Grant, error) {
		if prev != 0 {
			return Grant{}, errors.New("TOKEN_LIMIT")
		}
		return twoStreams(1, 640, time.Now().Add(2*time.Second)), nil
	}
	p.start()
	p.renew(1)
	p.renew(1)
	p.write(frame("host", 1, 0, 300))
	p.wrote("host", 300)
	p.write(frame("guest", 1, 0, 300))
	p.wrote("guest", 300)
	p.write(frame("host", 2, 300, 400))
	p.wrote("host", 340)
	assert.Equal(t, "TOKEN_LIMIT", p.read("stopped")["code"])
	assert.Equal(t, "TOKEN_LIMIT", p.read("closed")["code"])
	p.wait()
	assert.Equal(t, []int64{0, 1}, p.grants)
	assert.Equal(t, map[string]int64{"host": 640, "guest": 300}, p.closed)
}

func TestServeDuplicateDeniedRenewDoesNotLoseCreditReason(t *testing.T) {
	p := newProbe(t)
	p.grant = func(ctx context.Context, prev int64, _ map[string]int64) (Grant, error) {
		if prev == 0 {
			return twoStreams(1, 640, time.Now().Add(2*time.Second)), nil
		}
		return Grant{}, errors.New("CREDITS_EXHAUSTED")
	}
	p.start()
	p.renew(1)
	p.renew(1)
	p.write(frame("guest", 1, 0, 640))
	assert.Equal(t, "CREDITS_EXHAUSTED", p.read("stopped")["code"])
	p.wait()
	assert.Equal(t, []int64{0, 1}, p.grants)
	assert.Equal(t, int64(640), p.closed["guest"])
}
