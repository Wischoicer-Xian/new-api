package router

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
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
	server       *httptest.Server
	frames       atomic.Int64
	services     atomic.Int64
	owner, token int
	hdr          http.Header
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
			a.frames.Add(int64(len(pcm) / 2))
			select {
			case a.received <- struct{}{}:
			default:
			}
		case "session.finish":
			_ = send(map[string]any{"type": "conversation.item.input_audio_transcription.completed", "item_id": "qa-item", "transcript": "虚构试读"})
			_ = send(map[string]any{"type": "session.finished"})
			return
		default:
			return
		}
	}
}

func asrMockService(t *testing.T, quota int) *asrQA {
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
	a := &asrQA{owner: 11, token: 22, hdr: http.Header{}, received: make(chan struct{}, 2)}
	target := httptest.NewTLSServer(http.HandlerFunc(a.provider))
	t.Cleanup(target.Close)
	ca := x509.NewCertPool()
	ca.AddCert(target.Certificate())
	key := "testModelCredentialOnly"
	p := middleware.ASRPolicy{ServiceToken: strings.Repeat("mock", 8), ProductCode: "lcqa", Group: "default", Model: qaASRModel, UpstreamURL: "wss" + strings.TrimPrefix(target.URL, "https") + "/api-ws/v1/realtime", OwnerID: a.owner, TokenID: a.token, ChannelID: 33, AllowSingle: true, AllowLoopback: true}
	a.hdr.Set("Authorization", "Bearer sk-"+key)
	a.hdr.Set("X-Wischoicer-ASR-Service", p.ServiceToken)
	require.NoError(t, db.Create(&model.User{Id: a.owner, Username: "mock-test", Status: common.UserStatusEnabled, Role: common.RoleCommonUser, Quota: quota, Group: p.Group}).Error)
	require.NoError(t, db.Create(&model.Token{Id: a.token, UserId: a.owner, Key: key, Hidden: true, Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: quota, ModelLimitsEnabled: true, ModelLimits: p.Model}).Error)
	require.NoError(t, db.Create(&model.WischoicerIdentity{CloudID: "p:lcqa:0123456789abcdef", UserID: a.owner, TokenID: a.token, UserGroup: p.Group}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: p.ChannelID, Type: constant.ChannelTypeAli, Status: common.ChannelStatusEnabled, Key: "sample-provider", BaseURL: &target.URL, Models: p.Model, Group: p.Group}).Error)
	require.NoError(t, db.Create(&model.Ability{Group: p.Group, Model: p.Model, ChannelId: p.ChannelID, Enabled: true}).Error)
	engine := gin.New()
	engine.Use(middleware.RequestId())
	registerASR(engine, controller.ASRGateway{
		Quote:  model.ASRQuote{Region: "fixture", ProviderMicrosPerSecond: 110, MultiplierPPM: 1000000, QuotaNumerator: 1000000, QuotaDenominator: 1, Minimum: "none", Rounding: "cumulative-half-up", Unit: "audio-second"},
		Policy: p, Sessions: true, Receipts: true, QuotaPerSecond: 110, UnitSamples: 1600, PriceVersion: "qa-v1", Dialer: &websocket.Dialer{TLSClientConfig: &tls.Config{RootCAs: ca}}})
	a.server = httptest.NewServer(engine)
	t.Cleanup(a.server.Close)
	return a
}
func TestRealtimeASREndToEnd(t *testing.T) {
	a := asrMockService(t, 1100)
	ws, res, err := (&websocket.Dialer{Subprotocols: []string{"wischoicer.asr.v1"}}).Dial("ws"+strings.TrimPrefix(a.server.URL, "http")+"/internal/realtime-asr/sessions?model="+qaASRModel, a.hdr)
	if res != nil {
		defer res.Body.Close()
		t.Log("upgrade", res.StatusCode)
	}
	require.NoError(t, err)
	defer ws.Close()
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(10*time.Second)))
	group := res.Header.Get(common.RequestIdKey)
	require.Len(t, res.Header.Values(common.RequestIdKey), 1)
	require.NotEmpty(t, group)
	send := func(v any) {
		b, err := common.Marshal(v)
		require.NoError(t, err)
		require.NoError(t, ws.WriteMessage(websocket.TextMessage, b))
	}
	read := func() map[string]any {
		_, b, e := ws.ReadMessage()
		require.NoError(t, e)
		var v map[string]any
		require.NoError(t, common.Unmarshal(b, &v))
		return v
	}
	send(map[string]any{"type": "open", "operationId": "test-op", "runId": "qa-run", "epoch": 1, "sources": []string{"host", "guest"}, "model": qaASRModel, "format": "pcm", "sampleRate": 16000, "channels": 1})
	opened := read()
	require.Equal(t, "opened", opened["type"], "%v", opened)
	require.Equal(t, group, opened["groupRequestId"])
	require.Len(t, opened["streams"], 2)
	assert.Zero(t, a.services.Load())
	send(map[string]any{"type": "acknowledge", "groupRequestId": group, "epoch": 1, "streams": opened["streams"]})
	grant := read()
	require.Equal(t, "grant", grant["type"], "%v", grant)
	assert.EqualValues(t, 2, a.services.Load())
	lookup := func() model.ASRReceipt {
		req, err := http.NewRequest(http.MethodGet, a.server.URL+"/internal/realtime-asr/receipts/"+group, nil)
		require.NoError(t, err)
		req.Header = a.hdr.Clone()
		req.Header.Set("Cache-Control", "no-cache")
		response, err := a.server.Client().Do(req)
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, 200, response.StatusCode)
		var result model.ASRReceipt
		require.NoError(t, common.DecodeJson(response.Body, &result))
		return result
	}
	assert.False(t, lookup().Final)
	for _, src := range []string{"host", "guest"} {
		send(map[string]any{"type": "audio", "version": 1, "source": src, "epoch": 1, "seq": 1, "startSample": 0, "audio": base64.StdEncoding.EncodeToString(make([]byte, 3200))})
	}
	// 用模拟上游实际收到的帧界定正常结束。主动 stop 应优先丢弃尚未送出的队列。
	for range 2 {
		select {
		case <-a.received:
		case <-time.After(3 * time.Second):
			require.FailNow(t, "上游未收到完整的双路输入")
		}
	}
	send(map[string]any{"type": "stop", "groupRequestId": group, "epoch": 1})
	for {
		e := read()
		if e["type"] == "closed" {
			break
		}
		require.NotEqual(t, "error", e["type"], "%v", e)
	}
	receipt := lookup()
	require.True(t, receipt.Final)
	require.Len(t, receipt.Streams, 2)
	assert.EqualValues(t, 3200, a.frames.Load())
	for _, s := range receipt.Streams {
		assert.EqualValues(t, 11, s.Charged)
		assert.EqualValues(t, 539, s.Released)
	}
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
		single                         bool
	}{
		{"empty", 1100, 0, 100, 0, false},
		{"dual-50", 1100, 16000, 50, 220, false},
		{"dual-100", 1100, 16000, 100, 220, false},
		{"dual-200", 1100, 16000, 200, 220, false},
		{"device-fault", 550, 8000, 100, 55, true},
		{"slow-prepare", 110, 1600, 100, 22, false},
		{"renew", 4000, 99200, 100, 1364, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := asrMockService(t, tc.quota)
			if tc.name == "slow-prepare" {
				// 余额仅够两路各 500ms，但模拟上游的准备比它多花 300ms。
				a.readyDelay.Store(int64(800 * time.Millisecond))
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
			var user model.User
			require.NoError(t, model.DB.First(&user, a.owner).Error)
			assert.Equal(t, tc.quota-tc.charged, user.Quota)
			assert.Equal(t, tc.charged, user.UsedQuota)
			t.Logf("sources=%d samples=%d charged=%d receipts=%d", sources, a.frames.Load(), user.UsedQuota, len(receipt.Receipts))
		})
	}
}
func TestRealtimeASRNoFundsNoAudio(t *testing.T) {
	a := asrMockService(t, 5000)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id=?", a.owner).Update("quota", 11).Error)
	dial := websocket.Dialer{Subprotocols: []string{"wischoicer.asr.v1"}}
	ws, res, err := dial.Dial("ws"+strings.TrimPrefix(a.server.URL, "http")+"/internal/realtime-asr/sessions?model="+qaASRModel, a.hdr)
	require.NoError(t, err)
	defer ws.Close()
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(4*time.Second)))
	group := res.Header.Get(common.RequestIdKey)
	require.NotEmpty(t, group)
	send := func(v any) {
		b, e := common.Marshal(v)
		require.NoError(t, e)
		require.NoError(t, ws.WriteMessage(websocket.TextMessage, b))
	}
	read := func() map[string]any {
		_, b, e := ws.ReadMessage()
		require.NoError(t, e)
		var v map[string]any
		require.NoError(t, common.Unmarshal(b, &v))
		return v
	}
	send(map[string]any{"type": "open", "operationId": "qa-denied", "runId": "qa-run", "epoch": 1, "sources": []string{"host", "guest"}, "model": qaASRModel, "format": "pcm", "sampleRate": 16000, "channels": 1})
	opened := read()
	require.Equal(t, "opened", opened["type"])
	send(map[string]any{"type": "acknowledge", "groupRequestId": group, "epoch": 1, "streams": opened["streams"]})
	rejected := read()
	require.Equal(t, "error", rejected["type"])
	assert.Equal(t, "CREDITS_EXHAUSTED", rejected["code"])
	require.Equal(t, "closed", read()["type"])
	assert.Zero(t, a.services.Load())
	assert.Zero(t, a.frames.Load())
	receipt, err := model.GetASRReceipt(t.Context(), a.owner, a.token, "lcqa", group)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	for _, r := range receipt.Streams {
		assert.Zero(t, r.Reserved)
		assert.Zero(t, r.Charged)
	}
	var owner model.User
	require.NoError(t, model.DB.First(&owner, a.owner).Error)
	assert.Equal(t, 11, owner.Quota)
}

// 两路开始发送后，最后一份许可仍然有效。拒绝续用时测试端不主动停，
// 由网关独立收口。保证不会把无定稿误判为免费，也不把预占全部当作消耗。
func TestRealtimeASRExhaustedWhileConnected(t *testing.T) {
	a := asrMockService(t, 5000)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id=?", a.owner).Update("quota", 220).Error)
	ws, res, err := (&websocket.Dialer{Subprotocols: []string{"wischoicer.asr.v1"}}).Dial("ws"+strings.TrimPrefix(a.server.URL, "http")+"/internal/realtime-asr/sessions?model="+qaASRModel, a.hdr)
	require.NoError(t, err)
	defer ws.Close()
	require.NoError(t, ws.SetReadDeadline(time.Now().Add(4*time.Second)))
	group := res.Header.Get(common.RequestIdKey)
	require.NotEmpty(t, group)
	send := func(v any) {
		b, e := common.Marshal(v)
		require.NoError(t, e)
		require.NoError(t, ws.WriteMessage(websocket.TextMessage, b))
	}
	read := func() map[string]any {
		_, b, e := ws.ReadMessage()
		require.NoError(t, e)
		var v map[string]any
		require.NoError(t, common.Unmarshal(b, &v))
		return v
	}
	send(map[string]any{"type": "open", "operationId": "qa-exhaust", "runId": "qa-run", "epoch": 1, "sources": []string{"host", "guest"}, "model": qaASRModel, "format": "pcm", "sampleRate": 16000, "channels": 1})
	opened := read()
	require.Equal(t, "opened", opened["type"])
	send(map[string]any{"type": "acknowledge", "groupRequestId": group, "epoch": 1, "streams": opened["streams"]})
	grant := read()
	require.Equal(t, "grant", grant["type"])
	start := time.Now()
	for _, src := range []string{"host", "guest"} {
		send(map[string]any{"type": "audio", "version": 1, "source": src, "epoch": 1, "seq": 1, "startSample": 0, "audio": base64.StdEncoding.EncodeToString(make([]byte, 3200))})
	}
	for range 2 {
		select {
		case <-a.received:
		case <-time.After(time.Second):
			require.FailNow(t, "missing audio")
		}
	}
	send(map[string]any{"type": "renew", "groupRequestId": group, "epoch": 1, "grantSeq": grant["grantSeq"]})
	stopped := read()
	require.Equal(t, "stopped", stopped["type"], "%v", stopped)
	require.Equal(t, "CREDITS_EXHAUSTED", stopped["code"])
	elapsed := time.Since(start)
	require.Less(t, elapsed, 1500*time.Millisecond)
	for i := 0; i <= 2; i++ {
		ev := read()
		if ev["type"] == "closed" {
			break
		}
		require.Equal(t, "transcript", ev["type"])
		require.Less(t, i, 2)
	}
	receipt, err := model.GetASRReceipt(t.Context(), a.owner, a.token, "lcqa", group)
	require.NoError(t, err)
	require.True(t, receipt.Final)
	require.Len(t, receipt.Streams, 2)
	for _, r := range receipt.Streams {
		require.EqualValues(t, 110, r.Reserved)
		require.EqualValues(t, 11, r.Charged)
		require.EqualValues(t, 99, r.Released)
	}
	require.EqualValues(t, 3200, a.frames.Load())
	var owner model.User
	require.NoError(t, model.DB.First(&owner, a.owner).Error)
	require.Equal(t, 198, owner.Quota)
	t.Logf("no manual stop: elapsed from grant %s, samples=3200 reserved=220 charged=22 released=198", elapsed)
}
