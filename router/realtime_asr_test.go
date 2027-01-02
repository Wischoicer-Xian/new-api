package router

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const qaASRModel = "qwen3-asr-flash-realtime"

type asrQA struct {
	readyDelay   atomic.Int64
	received     chan struct{}
	tail         func(samples int, send func(map[string]any) error)
	server       *httptest.Server
	frames       atomic.Int64
	services     atomic.Int64
	owner, token int
	hdr          http.Header
}

func asrFinal(item string, duration int) map[string]any {
	return map[string]any{
		"type": "conversation.item.input_audio_transcription.completed", "item_id": item,
		"transcript": "虚构试读", "usage": map[string]any{"duration": duration},
	}
}

func (a *asrQA) provider(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("model") != qaASRModel || r.Header.Get("X-Wischoicer-Asr-Service") != "" || r.Header.Get("Authorization") != "Bearer sample-provider" {
		http.Error(w, "invalid", 400)
		return
	}
	u := websocket.Upgrader{}
	ws, e := u.Upgrade(w, r, nil)
	if e != nil {
		return
	}
	defer ws.Close()
	a.services.Add(1)
	_ = ws.SetReadDeadline(time.Now().Add(12 * time.Second))
	session := map[string]any{"id": "qa-" + common.GetRandomString(16), "model": qaASRModel, "input_audio_format": "pcm", "sample_rate": 16000, "turn_detection": map[string]string{"type": "server_vad"}}
	send := func(event map[string]any) error {
		b, _ := common.Marshal(event)
		return ws.WriteMessage(websocket.TextMessage, b)
	}
	if send(map[string]any{"type": "session.created", "session": session}) != nil {
		return
	}
	samples := 0
	for {
		_, b, e := ws.ReadMessage()
		if e != nil {
			return
		}
		var ev struct{ Type, Audio string }
		if common.Unmarshal(b, &ev) != nil {
			return
		}
		switch ev.Type {
		case "session.update":
			if delay := a.readyDelay.Load(); delay > 0 {
				time.Sleep(time.Duration(delay))
			}
			if send(map[string]any{"type": "session.updated", "session": session}) != nil {
				return
			}
		case "input_audio_buffer.append":
			pcm, e := base64.StdEncoding.DecodeString(ev.Audio)
			if e != nil || len(pcm) == 0 {
				return
			}
			samples += len(pcm) / 2
			a.frames.Add(int64(len(pcm) / 2))
			select {
			case a.received <- struct{}{}:
			default:
			}
		case "session.finish":
			if a.tail != nil {
				a.tail(samples, send)
				return
			}
			if samples > 0 && send(asrFinal("qa-item", (samples+15999)/16000)) != nil {
				return
			}
			_ = send(map[string]any{"type": "session.finished", "session": session})
			return
		default:
			return
		}
	}
}

func seedASRTestGateway(t *testing.T, quota int, upstreamBase string) (controller.ASRGateway, http.Header) {
	t.Helper()
	old, oldLog := model.DB, model.LOG_DB
	oldMain, oldLogKind := common.MainDatabaseType(), common.LogDatabaseType()
	oldRedis, oldBatch := common.RedisEnabled, common.BatchUpdateEnabled
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	conn, err := db.DB()
	require.NoError(t, err)
	conn.SetMaxOpenConns(1)
	model.DB, model.LOG_DB = db, db
	common.RedisEnabled, common.BatchUpdateEnabled = false, false
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	model.InitCol()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = old, oldLog
		common.SetDatabaseTypes(oldMain, oldLogKind)
		model.InitCol()
		common.RedisEnabled, common.BatchUpdateEnabled = oldRedis, oldBatch
		conn.Close()
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.WischoicerIdentity{}, &model.Channel{}, &model.Ability{}, &model.UserSubscription{}, &model.WischoicerRechargeCredit{}, &model.ASRGroup{}, &model.ASRStream{}, &model.ASRSegment{}, &model.Log{}))
	key := "testModelCredentialOnly"
	p := middleware.ASRPolicy{ServiceToken: strings.Repeat("mock", 8), ProductCode: "lcqa", Group: "default", Model: qaASRModel, UpstreamURL: "wss" + strings.TrimPrefix(upstreamBase, "https") + "/api-ws/v1/realtime", OwnerID: 11, TokenID: 22, ChannelID: 33, AllowSingle: true, AllowLoopback: true}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer sk-"+key)
	headers.Set("X-Wischoicer-ASR-Service", p.ServiceToken)
	require.NoError(t, db.Create(&model.User{Id: p.OwnerID, Username: "mock-test", Status: common.UserStatusEnabled, Role: common.RoleCommonUser, Quota: quota, Group: p.Group}).Error)
	require.NoError(t, db.Create(&model.Token{Id: p.TokenID, UserId: p.OwnerID, Key: key, Hidden: true, Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: quota, ModelLimitsEnabled: true, ModelLimits: p.Model}).Error)
	require.NoError(t, db.Create(&model.WischoicerIdentity{
		CloudID: "p:lcqa:0123456789abcdef", UserID: p.OwnerID, TokenID: p.TokenID, UserGroup: p.Group,
		QuotaWriteMode: model.QuotaWriteDirect,
	}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: p.ChannelID, Type: constant.ChannelTypeAli, Status: common.ChannelStatusEnabled, Key: "sample-provider", BaseURL: &upstreamBase, Models: p.Model, Group: p.Group}).Error)
	require.NoError(t, db.Create(&model.Ability{Group: p.Group, Model: p.Model, ChannelId: p.ChannelID, Enabled: true}).Error)
	return controller.ASRGateway{
		Quote:  model.ASRQuote{Region: "fixture", ProviderMicrosPerSecond: 110, MultiplierPPM: 1000000, QuotaNumerator: 1000000, QuotaDenominator: 1, Minimum: "none", Rounding: "cumulative-half-up", Unit: "audio-second"},
		Policy: p, Sessions: true, Receipts: true, QuotaPerSecond: 110, UnitSamples: 1600, PriceVersion: "qa-v1",
	}, headers
}

func asrMockService(t *testing.T, quota int) *asrQA {
	t.Helper()
	return asrMockServiceWithBatch(t, quota, false)
}

func asrMockServiceWithBatch(t *testing.T, quota int, batch bool) *asrQA {
	t.Helper()
	a := &asrQA{}
	a.start(t, quota, batch)
	return a
}

func (a *asrQA) start(t *testing.T, quota int, batch bool) {
	t.Helper()
	restoreFrameWait := asrlive.SetFrameWaitForTesting(5 * time.Second)
	t.Cleanup(restoreFrameWait)
	a.received = make(chan struct{}, 2)
	target := httptest.NewTLSServer(http.HandlerFunc(a.provider))
	t.Cleanup(target.Close)
	ca := x509.NewCertPool()
	ca.AddCert(target.Certificate())
	g, hdr := seedASRTestGateway(t, quota, target.URL)
	// 在注册路由之前设定批量模式，确保覆盖监听入口和后续会话的同一配置。
	common.BatchUpdateEnabled = batch
	a.hdr, a.owner, a.token = hdr, g.Policy.OwnerID, g.Policy.TokenID
	g.Dialer = &websocket.Dialer{TLSClientConfig: &tls.Config{RootCAs: ca}}
	engine := gin.New()
	engine.Use(middleware.RequestId())
	registerASR(engine, g)
	// WebSocket 升级后由处理器持有连接，等它退出再恢复全局测试库。
	var handlers sync.WaitGroup
	a.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		engine.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		a.server.Close()
		handlers.Wait()
	})
}

// 入站 WebSocket 只走内存管道，复用真实握手、鉴权、开组和确认路径。
type asrPipeWriter struct {
	*httptest.ResponseRecorder
	conn net.Conn
	buf  *bufio.ReadWriter
}

func (w *asrPipeWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, w.buf, nil
}

func TestRealtimeASRBatchRevokedBeforeReserve(t *testing.T) {
	g, headers := seedASRTestGateway(t, 1100, "https://127.0.0.1:32101")
	common.BatchUpdateEnabled = true
	var dials atomic.Int64
	g.Dialer = &websocket.Dialer{NetDialContext: func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, net.ErrClosed
	}}
	engine := gin.New()
	engine.Use(middleware.RequestId())
	registerASR(engine, g)
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		buf := bufio.NewReadWriter(bufio.NewReader(server), bufio.NewWriter(server))
		req, err := http.ReadRequest(buf.Reader)
		if err != nil {
			return
		}
		req.RemoteAddr = "127.0.0.1:12345"
		engine.ServeHTTP(&asrPipeWriter{httptest.NewRecorder(), server, buf}, req)
	}()
	defer func() { client.Close(); <-done }()
	dialer := websocket.Dialer{
		Subprotocols: []string{"wischoicer.asr.v1"}, HandshakeTimeout: 3 * time.Second,
		NetDialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil },
	}
	ws, res, err := dialer.DialContext(t.Context(), "ws://127.0.0.1/internal/realtime-asr/sessions?model="+qaASRModel, headers)
	require.NoError(t, err)
	defer ws.Close()
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(5*time.Second)))
	id := res.Header.Get(common.RequestIdKey)
	require.NotEmpty(t, id)
	exchange := func(msg any) map[string]any {
		t.Helper()
		if msg != nil {
			data, err := common.Marshal(msg)
			require.NoError(t, err)
			require.NoError(t, ws.WriteMessage(websocket.TextMessage, data))
		}
		_, raw, err := ws.ReadMessage()
		require.NoError(t, err)
		var event map[string]any
		require.NoError(t, common.Unmarshal(raw, &event))
		return event
	}
	opened := exchange(map[string]any{
		"type": "open", "operationId": "pause", "runId": "qa-run", "epoch": 1, "sources": []string{"host", "guest"},
		"model": qaASRModel, "format": "pcm", "sampleRate": 16000, "channels": 1,
	})
	require.Equal(t, "opened", opened["type"])
	require.NoError(t, model.DB.Model(&model.WischoicerIdentity{}).Where("user_id = ?", g.Policy.OwnerID).
		UpdateColumn("quota_write_mode", model.QuotaWriteInherit).Error)
	rejected := exchange(map[string]any{"type": "acknowledge", "groupRequestId": id, "epoch": 1, "streams": opened["streams"]})
	require.Equal(t, "error", rejected["type"])
	assert.Equal(t, "ACCESS_REVOKED", rejected["code"])
	require.Equal(t, "closed", exchange(nil)["type"])
	assert.Zero(t, dials.Load())
	receipt, err := model.GetASRReceipt(t.Context(), g.Policy.OwnerID, g.Policy.TokenID, g.Policy.ProductCode, id)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	require.Len(t, receipt.Streams, 2)
	for _, stream := range receipt.Streams {
		assert.Zero(t, stream.Reserved)
		assert.Zero(t, stream.Charged)
	}
}

type asrTestSession struct {
	t     *testing.T
	qa    *asrQA
	ws    *websocket.Conn
	group string
	ids   map[string]string
}

func (a *asrQA) openPair(t *testing.T, op string) *asrTestSession {
	t.Helper()
	dialer := websocket.Dialer{Subprotocols: []string{"wischoicer.asr.v1"}, HandshakeTimeout: 3 * time.Second}
	target := "ws" + strings.TrimPrefix(a.server.URL, "http") + "/internal/realtime-asr/sessions?model=" + qaASRModel
	ws, res, err := dialer.DialContext(t.Context(), target, a.hdr)
	if res != nil {
		defer res.Body.Close()
	}
	require.NoError(t, err)
	t.Cleanup(func() { ws.Close() })
	require.Equal(t, http.StatusSwitchingProtocols, res.StatusCode)
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(10*time.Second)))
	require.Len(t, res.Header.Values(common.RequestIdKey), 1)
	s := &asrTestSession{t: t, qa: a, ws: ws, group: res.Header.Get(common.RequestIdKey), ids: make(map[string]string)}
	require.NotEmpty(t, s.group)
	s.send(map[string]any{
		"type": "open", "operationId": op, "runId": "qa-run", "epoch": 1, "sources": []string{"host", "guest"},
		"model": qaASRModel, "format": "pcm", "sampleRate": 16000, "channels": 1,
	})
	opened := s.read("opened")
	require.Equal(t, s.group, opened["groupRequestId"])
	streams, ok := opened["streams"].([]any)
	require.True(t, ok)
	require.Len(t, streams, 2)
	for _, item := range streams {
		stream, ok := item.(map[string]any)
		require.True(t, ok)
		source, _ := stream["source"].(string)
		s.ids[source], _ = stream["requestId"].(string)
	}
	require.NotEmpty(t, s.ids["host"])
	require.NotEmpty(t, s.ids["guest"])
	require.NotEqual(t, s.ids["host"], s.ids["guest"])
	assert.Zero(t, a.services.Load())
	s.send(map[string]any{"type": "acknowledge", "groupRequestId": s.group, "epoch": 1, "streams": streams})
	return s
}

func (s *asrTestSession) send(v map[string]any) {
	s.t.Helper()
	raw, err := common.Marshal(v)
	require.NoError(s.t, err)
	require.NoError(s.t, s.ws.WriteMessage(websocket.TextMessage, raw))
}

func (s *asrTestSession) read(kind string) map[string]any {
	s.t.Helper()
	typ, raw, err := s.ws.ReadMessage()
	require.NoError(s.t, err)
	require.Equal(s.t, websocket.TextMessage, typ)
	var event map[string]any
	require.NoError(s.t, common.Unmarshal(raw, &event))
	require.Equal(s.t, kind, event["type"], "%v", event)
	assert.True(s.t, validASRFields(event))
	return event
}

func (s *asrTestSession) grant(seq, through int) {
	s.t.Helper()
	grant := s.read("grant")
	require.EqualValues(s.t, seq, grant["grantSeq"])
	assert.EqualValues(s.t, 2, s.qa.services.Load())
	streams, ok := grant["streams"].([]any)
	require.True(s.t, ok)
	require.Len(s.t, streams, 2)
	var sources []string
	for _, item := range streams {
		stream, ok := item.(map[string]any)
		require.True(s.t, ok)
		source, _ := stream["source"].(string)
		sources = append(sources, source)
		assert.Equal(s.t, s.ids[source], stream["requestId"])
		assert.EqualValues(s.t, through, stream["throughSample"])
	}
	assert.ElementsMatch(s.t, []string{"host", "guest"}, sources)
}

// 两路都实际到达虚构上游后，才能触发续用或停发。
func (s *asrTestSession) sendPair(seq, start, host, guest int) {
	s.t.Helper()
	samples := [2]int{host, guest}
	for i, src := range []string{"host", "guest"} {
		s.send(map[string]any{
			"type": "audio", "version": 1, "source": src, "epoch": 1, "seq": seq,
			"startSample": start, "audio": make([]byte, 2*samples[i]),
		})
	}
	for range 2 {
		select {
		case <-s.qa.received:
		case <-time.After(3 * time.Second):
			require.FailNow(s.t, "上游未收到完整的双路输入")
		}
	}
}

// 两路按 200 ms 一帧供音，避免跨秒用例触发突发流量上限。
func (s *asrTestSession) sendSeconds(seconds int) {
	s.t.Helper()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for i := range 5 * seconds {
		s.sendPair(i+1, i*3200, 3200, 3200)
		<-tick.C
	}
}

func (s *asrTestSession) lookup(id string) model.ASRReceipt {
	s.t.Helper()
	req, err := http.NewRequestWithContext(s.t.Context(), http.MethodGet, s.qa.server.URL+"/internal/realtime-asr/receipts/"+id, nil)
	require.NoError(s.t, err)
	req.Header = s.qa.hdr.Clone()
	req.Header.Set("Cache-Control", "no-cache")
	response, err := s.qa.server.Client().Do(req)
	require.NoError(s.t, err)
	defer response.Body.Close()
	require.Equal(s.t, http.StatusOK, response.StatusCode)
	assert.Equal(s.t, "no-store", response.Header.Get("Cache-Control"))
	var raw common.RawMessage
	require.NoError(s.t, common.DecodeJson(response.Body, &raw))
	var body map[string]any
	require.NoError(s.t, common.Unmarshal(raw, &body))
	assert.True(s.t, validASRHTTP(response.StatusCode, body), "原单响应不符合接口约定")
	var receipt model.ASRReceipt
	require.NoError(s.t, common.Unmarshal(raw, &receipt))
	assert.Equal(s.t, id, receipt.RequestID)
	assert.Equal(s.t, s.group, receipt.GroupRequestID)
	return receipt
}

// 组单和分路原单重复查询应给出同一修订、同一计量和相同的资金明细。
func (s *asrTestSession) checkReceipts() model.ASRReceipt {
	s.t.Helper()
	receipt := s.lookup(s.group)
	require.Len(s.t, receipt.Streams, 2)
	assert.NotEqual(s.t, receipt.Streams[0].Source, receipt.Streams[1].Source)
	for _, stream := range receipt.Streams {
		require.Equal(s.t, s.ids[stream.Source], stream.RequestID)
		assert.EqualValues(s.t, 110, stream.QuotaPerSecond)
		assert.Equal(s.t, stream.Reserved, stream.Charged+stream.Released+stream.Pending)
		assert.Equal(s.t, stream.Charged, stream.BilledSeconds*stream.QuotaPerSecond)
		assert.Zero(s.t, stream.Uncovered)
		single := s.lookup(stream.RequestID)
		assert.Equal(s.t, receipt.Revision, single.Revision)
		assert.Equal(s.t, receipt.Final, single.Final)
		assert.Equal(s.t, []model.ASRReceiptStream{stream}, single.Streams)
		var reserved, charged, released int64
		for _, part := range single.Segments {
			assert.Contains(s.t, receipt.Segments, part)
			assert.Equal(s.t, stream.RequestID, part.RequestID)
			assert.Equal(s.t, stream.Source, part.Source)
			reserved += part.Reserved
			charged += part.Charged
			released += part.Released
		}
		assert.Equal(s.t, stream.Reserved, reserved)
		assert.Equal(s.t, stream.Charged, charged)
		assert.Equal(s.t, stream.Released, released)
		assert.Equal(s.t, single, s.lookup(stream.RequestID))
	}
	assert.Equal(s.t, receipt, s.lookup(s.group))
	return receipt
}

// 在途资金从钱包和令牌同时扣留，关单后两者的净消费才一致。
func (a *asrQA) checkFunds(t *testing.T, wallet, tokenQuota, charged, pending int) {
	t.Helper()
	var user model.User
	var token model.Token
	require.NoError(t, model.DB.First(&user, a.owner).Error)
	require.NoError(t, model.DB.First(&token, a.token).Error)
	assert.Equal(t, wallet-charged-pending, user.Quota)
	assert.Equal(t, tokenQuota-charged-pending, token.RemainQuota)
	assert.Equal(t, charged, user.UsedQuota)
	assert.Equal(t, charged+pending, token.UsedQuota)
}

func TestRealtimeASREndToEnd(t *testing.T) {
	testRealtimeASREndToEnd(t, false)
}

func TestRealtimeASRBatchEndToEnd(t *testing.T) {
	testRealtimeASREndToEnd(t, true)
}

func testRealtimeASREndToEnd(t *testing.T, batch bool) {
	t.Helper()
	quota := 1100
	if batch {
		// 续用把窗口从 5 秒推到 5.1 秒，每路必须再担保完整的第 6 秒。
		quota += 220
	}
	a := asrMockServiceWithBatch(t, quota, batch)
	s := a.openPair(t, "test-op")
	s.grant(1, 80000)
	first := s.lookup(s.group)
	assert.False(t, first.Final)
	require.Len(t, first.Streams, 2)
	for _, stream := range first.Streams {
		assert.EqualValues(t, 550, stream.Reserved)
		assert.EqualValues(t, 550, stream.Pending)
		assert.Zero(t, stream.Charged)
		assert.Zero(t, stream.Released)
	}
	a.checkFunds(t, quota, quota, 0, 1100)
	s.sendPair(1, 0, 1600, 1600)
	pairs := 1
	if batch {
		s.send(map[string]any{"type": "renew", "groupRequestId": s.group, "epoch": 1, "grantSeq": 1})
		s.grant(2, 81600)
		a.checkFunds(t, quota, quota, 0, 1320)
		s.sendPair(2, 1600, 1600, 1600)
		pairs++
	}
	s.stop()
	assert.Equal(t, map[string][]string{"host": {"qa-item"}, "guest": {"qa-item"}}, s.readFinals(2))
	require.Equal(t, "CLIENT_STOPPED", s.read("closed")["code"])
	receipt := s.checkReceipts()
	require.True(t, receipt.Final)
	assert.EqualValues(t, 3200*pairs, a.frames.Load())
	for _, stream := range receipt.Streams {
		assert.EqualValues(t, 1600*pairs, stream.ConfirmedSamples)
		assert.EqualValues(t, quota/2, stream.Reserved)
		assert.Equal(t, "provider_duration", stream.BillingBasis)
		assert.EqualValues(t, 1, stream.BilledSeconds)
		assert.False(t, stream.NeedsReview)
		assert.EqualValues(t, 110, stream.Charged)
		assert.EqualValues(t, quota/2-110, stream.Released)
		assert.Zero(t, stream.Pending)
	}
	a.checkFunds(t, quota, quota, 220, 0)
}

func (s *asrTestSession) stop() {
	s.t.Helper()
	s.send(map[string]any{"type": "stop", "groupRequestId": s.group, "epoch": 1})
	require.Equal(s.t, "CLIENT_STOPPED", s.read("stopped")["code"])
}

func (s *asrTestSession) readFinals(n int) map[string][]string {
	s.t.Helper()
	items := make(map[string][]string)
	for range n {
		event := s.read("transcript")
		source, _ := event["source"].(string)
		require.Equal(s.t, s.ids[source], event["requestId"])
		require.Equal(s.t, true, event["final"])
		assert.NotContains(s.t, event, "usage")
		id, _ := event["itemId"].(string)
		require.NotEmpty(s.t, id)
		items[source] = append(items[source], id)
	}
	return items
}

func TestRealtimeASRWaitsForFinishedAndChargesLastDurationPerStream(t *testing.T) {
	allowFinish := make(chan struct{})
	finish := sync.OnceFunc(func() { close(allowFinish) })
	defer finish()
	a := &asrQA{tail: func(samples int, send func(map[string]any) error) {
		// 两路故意复用相同的 item 号，用实际收到的帧长区分连接，不依赖并发拨号顺序。
		last := 1
		if samples == 19200 {
			last = 2
		}
		if send(asrFinal("first", 1)) != nil || send(asrFinal("last", last)) != nil {
			return
		}
		<-allowFinish
		_ = send(map[string]any{"type": "session.finished"})
	}}
	a.start(t, 1100, false)
	s := a.openPair(t, "qa-cumulative")
	s.grant(1, 80000)
	s.sendSeconds(1)
	s.sendPair(6, 16000, 1600, 3200)
	s.stop()
	assert.Equal(t, map[string][]string{
		"host": {"first", "last"}, "guest": {"first", "last"},
	}, s.readFinals(4))

	// 两路尾稿均已到达，但上游还没确认结束。此时只能封口，不能扣费或退回预占。
	sealed := s.lookup(s.group)
	require.False(t, sealed.Final)
	require.Equal(t, "draining", sealed.State)
	require.Len(t, sealed.Streams, 2)
	samples := map[string]int64{"host": 17600, "guest": 19200}
	for _, stream := range sealed.Streams {
		assert.Equal(t, samples[stream.Source], stream.ConfirmedSamples)
		assert.EqualValues(t, 550, stream.Pending)
		assert.Zero(t, stream.Charged)
		assert.Zero(t, stream.Released)
		assert.Empty(t, stream.SettledAt)
	}
	a.checkFunds(t, 1100, 1100, 0, 1100)
	finish()
	require.Equal(t, "CLIENT_STOPPED", s.read("closed")["code"])
	a.checkFunds(t, 1100, 1100, 330, 0)
	receipt := s.checkReceipts()
	require.True(t, receipt.Final)
	assert.Greater(t, receipt.Revision, sealed.Revision)
	assert.EqualValues(t, 36800, a.frames.Load())
	seconds := map[string]int64{"host": 1, "guest": 2}
	for _, stream := range receipt.Streams {
		want := seconds[stream.Source]
		assert.Equal(t, samples[stream.Source], stream.ConfirmedSamples)
		assert.Equal(t, "provider_duration", stream.BillingBasis)
		assert.False(t, stream.NeedsReview)
		assert.Equal(t, want, stream.BilledSeconds)
		assert.EqualValues(t, 550, stream.Reserved)
		assert.Equal(t, want*110, stream.Charged)
		assert.Equal(t, 550-want*110, stream.Released)
		assert.Zero(t, stream.Pending)
		assert.NotEmpty(t, stream.SettledAt)
	}
	a.checkFunds(t, 1100, 1100, 330, 0)
}

func TestRealtimeASRIncompleteMeterFallsBackOnlyOnAffectedStream(t *testing.T) {
	for _, tc := range []struct {
		name          string
		firstUsage    any
		missingFinish bool
	}{
		{"missing-usage", nil, false},
		{"empty-usage", map[string]any{}, false},
		{"fractional-duration", map[string]any{"duration": 0.5}, false},
		{"missing-finish", map[string]any{"duration": 1}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &asrQA{tail: func(samples int, send func(map[string]any) error) {
				if samples == 1600 {
					first := asrFinal("first", 1)
					if tc.firstUsage == nil {
						delete(first, "usage")
					} else {
						first["usage"] = tc.firstUsage
					}
					if send(first) != nil {
						return
					}
				}
				if send(asrFinal("last", 1)) != nil || samples == 1600 && tc.missingFinish {
					return
				}
				_ = send(map[string]any{"type": "session.finished"})
			}}
			a.start(t, 1100, false)
			s := a.openPair(t, "qa-incomplete")
			s.grant(1, 80000)
			s.sendPair(1, 0, 1600, 3200)
			s.stop()
			assert.Equal(t, map[string][]string{"host": {"first", "last"}, "guest": {"last"}}, s.readFinals(3))
			code := "CLIENT_STOPPED"
			if tc.missingFinish {
				code = "UPSTREAM_UNAVAILABLE"
			}
			require.Equal(t, code, s.read("closed")["code"])
			receipt := s.checkReceipts()
			require.True(t, receipt.Final)
			for _, stream := range receipt.Streams {
				if stream.Source == "host" {
					assert.Equal(t, "sent_upper_bound", stream.BillingBasis)
					assert.True(t, stream.NeedsReview)
					assert.EqualValues(t, 1600, stream.ConfirmedSamples)
				} else {
					assert.Equal(t, "provider_duration", stream.BillingBasis)
					assert.False(t, stream.NeedsReview)
					assert.EqualValues(t, 3200, stream.ConfirmedSamples)
				}
				assert.EqualValues(t, 1, stream.BilledSeconds)
				assert.EqualValues(t, 110, stream.Charged)
				assert.EqualValues(t, 440, stream.Released)
				assert.Zero(t, stream.Pending)
			}
			a.checkFunds(t, 1100, 1100, 220, 0)
		})
	}
}

func TestRealtimeASRSealedOverreportSettlesAtSentUpperBound(t *testing.T) {
	// 实发两秒。一条连接报三秒，另一条甚至超过五秒预留。封口已确认实发位置，
	// 两路都要标记待核，并立即退回各自多预留的三秒。
	var first atomic.Bool
	a := &asrQA{tail: func(_ int, send func(map[string]any) error) {
		duration := 3
		if first.Swap(true) {
			duration = 6
		}
		if send(asrFinal("item-"+strconv.Itoa(duration), duration)) == nil {
			_ = send(map[string]any{"type": "session.finished"})
		}
	}}
	a.start(t, 1100, false)
	s := a.openPair(t, "qa-over-limit")
	s.grant(1, 80000)
	a.checkFunds(t, 1100, 1100, 0, 1100)
	s.sendSeconds(2)
	s.stop()
	items := s.readFinals(2)
	require.Len(t, items, 2)
	assert.ElementsMatch(t, []string{"item-3", "item-6"}, append(items["host"], items["guest"]...))
	require.Equal(t, "CLIENT_STOPPED", s.read("closed")["code"])
	a.checkFunds(t, 1100, 1100, 440, 0)
	receipt := s.checkReceipts()
	require.True(t, receipt.Final)
	assert.Equal(t, "closed", receipt.State)
	assert.EqualValues(t, 64000, a.frames.Load())
	for _, stream := range receipt.Streams {
		assert.Equal(t, "sent_upper_bound", stream.BillingBasis)
		assert.True(t, stream.NeedsReview)
		assert.EqualValues(t, 32000, stream.ConfirmedSamples)
		assert.EqualValues(t, 2, stream.BilledSeconds)
		assert.EqualValues(t, 550, stream.Reserved)
		assert.EqualValues(t, 220, stream.Charged)
		assert.EqualValues(t, 330, stream.Released)
		assert.Zero(t, stream.Pending)
		assert.NotEmpty(t, stream.SettledAt)
	}
	a.checkFunds(t, 1100, 1100, 440, 0)
}

func TestRealtimeASRZeroFramesRefundsBothReservations(t *testing.T) {
	a := asrMockService(t, 1100)
	s := a.openPair(t, "qa-zero")
	s.grant(1, 80000)
	a.checkFunds(t, 1100, 1100, 0, 1100)
	s.stop()
	require.Equal(t, "CLIENT_STOPPED", s.read("closed")["code"])
	receipt := s.checkReceipts()
	require.True(t, receipt.Final)
	assert.Zero(t, a.frames.Load())
	for _, stream := range receipt.Streams {
		assert.Equal(t, "zero_frames", stream.BillingBasis)
		assert.False(t, stream.NeedsReview)
		assert.Zero(t, stream.ConfirmedSamples)
		assert.Zero(t, stream.BilledSeconds)
		assert.EqualValues(t, 550, stream.Reserved)
		assert.Zero(t, stream.Charged)
		assert.EqualValues(t, 550, stream.Released)
		assert.Zero(t, stream.Pending)
	}
	a.checkFunds(t, 1100, 1100, 0, 0)
}

func TestRealtimeASRProductProbe(t *testing.T) {
	bin := os.Getenv("ASR8_PROBE_BINARY")
	if bin == "" {
		t.Skip("联调时提供本机独立构建的 asr-probe 绝对路径")
	}
	require.True(t, filepath.IsAbs(bin) && filepath.Base(bin) == "asr-probe")
	f, err := os.Lstat(bin)
	require.NoError(t, err)
	require.True(t, f.Mode().IsRegular() && f.Mode().Perm()&0022 == 0)
	for _, tc := range []struct {
		name                           string
		quota, samples, frame, charged int
		single, batch                  bool
	}{
		{"empty", 1100, 0, 100, 0, false, false},
		{"dual-50", 1100, 16000, 50, 220, false, false},
		{"dual-100", 1100, 16000, 100, 220, false, false},
		{"dual-200", 1100, 16000, 200, 220, false, false},
		{"device-fault", 550, 8000, 100, 110, true, false},
		{"slow-prepare", 220, 1600, 100, 220, false, false},
		{"renew", 4000, 99200, 100, 1540, false, false},
		{"renew-batch", 4000, 99200, 100, 1540, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := asrMockServiceWithBatch(t, tc.quota, tc.batch)
			if tc.name == "slow-prepare" {
				// 余额仅够两路各一秒，准备耗时超过一秒也不能提前消耗发送许可。
				a.readyDelay.Store(int64(1300 * time.Millisecond))
			}
			args := []string{"-gateway-url", a.server.URL, "-samples", strconv.Itoa(tc.samples), "-frame-ms", strconv.Itoa(tc.frame), "-waveform", "pulse"}
			sources := 2
			if tc.single {
				args = append(args, "-source", "guest", "-device-fault")
				sources = 1
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Env = []string{"LANG=C"}
			output, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", output)
			var reply struct {
				Sessions []struct {
					ReceiptState string
					Receipts     []model.ASRReceipt
				}
			}
			require.NoError(t, common.Unmarshal(output, &reply))
			require.Len(t, reply.Sessions, 1)
			receipt := reply.Sessions[0]
			assert.Equal(t, "verified", receipt.ReceiptState)
			require.Len(t, receipt.Receipts, sources+1)
			assert.EqualValues(t, sources*tc.samples, a.frames.Load())
			a.checkFunds(t, tc.quota, tc.quota, tc.charged, 0)
		})
	}
}

func TestRealtimeASRNoFundsNoAudio(t *testing.T) {
	a := asrMockService(t, 5000)
	// 只差一个额度单位也不得给双路发出不足一秒的许可。
	require.NoError(t, model.DB.Model(&model.User{}).Where("id=?", a.owner).Update("quota", 219).Error)
	s := a.openPair(t, "qa-denied")
	assert.Equal(t, "CREDITS_EXHAUSTED", s.read("error")["code"])
	s.read("closed")
	assert.Zero(t, a.services.Load())
	assert.Zero(t, a.frames.Load())
	receipt := s.checkReceipts()
	require.True(t, receipt.Final)
	for _, stream := range receipt.Streams {
		assert.Equal(t, "zero_frames", stream.BillingBasis)
		assert.Zero(t, stream.BilledSeconds)
		assert.Zero(t, stream.Reserved)
		assert.Zero(t, stream.Charged)
		assert.Zero(t, stream.Released)
		assert.Zero(t, stream.Pending)
	}
	a.checkFunds(t, 219, 5000, 0, 0)
}

// 余额足够两路各一秒，距第二秒还差一个额度单位。拒绝续用后由网关独立停流。
// 即使上游确认结束但没有定稿，已转发的音频仍按每路整秒上界计费。
func TestRealtimeASRExhaustedWhileConnected(t *testing.T) {
	a := &asrQA{tail: func(_ int, send func(map[string]any) error) {
		_ = send(map[string]any{"type": "session.finished"})
	}}
	a.start(t, 5000, false)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id=?", a.owner).Update("quota", 439).Error)
	s := a.openPair(t, "qa-exhaust")
	s.grant(1, 16000)
	start := time.Now()
	a.checkFunds(t, 439, 5000, 0, 220)
	s.sendPair(1, 0, 1600, 1600)
	s.send(map[string]any{"type": "renew", "groupRequestId": s.group, "epoch": 1, "grantSeq": 1})
	stopped := s.read("stopped")
	require.Equal(t, "CREDITS_EXHAUSTED", stopped["code"])
	require.Less(t, time.Since(start), 1500*time.Millisecond)
	assert.Equal(t, map[string]any{"host": float64(1600), "guest": float64(1600)}, stopped["positions"])
	require.Equal(t, "CREDITS_EXHAUSTED", s.read("closed")["code"])
	receipt := s.checkReceipts()
	require.True(t, receipt.Final)
	for _, stream := range receipt.Streams {
		assert.Equal(t, "sent_upper_bound", stream.BillingBasis)
		assert.True(t, stream.NeedsReview)
		assert.EqualValues(t, 1600, stream.ConfirmedSamples)
		assert.EqualValues(t, 1, stream.BilledSeconds)
		assert.EqualValues(t, 110, stream.Reserved)
		assert.EqualValues(t, 110, stream.Charged)
		assert.Zero(t, stream.Released)
		assert.Zero(t, stream.Pending)
	}
	require.EqualValues(t, 3200, a.frames.Load())
	a.checkFunds(t, 439, 5000, 220, 0)
}
