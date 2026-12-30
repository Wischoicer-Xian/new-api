package asrprovider

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/wsmanager"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	upstreamPayment     = "UPSTREAM_PAYMENT_REQUIRED"
	upstreamRateLimited = "UPSTREAM_RATE_LIMITED"
	upstreamAuth        = "UPSTREAM_AUTH_FAILED"
	upstreamProtocol    = "UPSTREAM_PROTOCOL_ERROR"
	upstreamUnavailable = "UPSTREAM_UNAVAILABLE"
	mockModel           = "qwen3-asr-flash-realtime"
	mockKey             = "mock-asr-provider-test"
	mockSession         = "sess_mock-1"
	mockRequest         = "asr_test_host"
	mockTimeout         = 3 * time.Second
)

type frame map[string]any

func newMockTLSProvider(t *testing.T, handler http.HandlerFunc) Config {
	t.Helper()
	ts := httptest.NewTLSServer(handler)
	t.Cleanup(ts.Close)
	// 用本次回环监听端口隔离全局连接登记，测试结束时核对没有遗留。
	channelID := ts.Listener.Addr().(*net.TCPAddr).Port
	require.Zero(t, wsmanager.CloseChannel(channelID, "mock setup"))
	t.Cleanup(func() { assert.Zero(t, wsmanager.CloseChannel(channelID, "mock cleanup")) })
	transport := ts.Client().Transport.(*http.Transport)
	return Config{
		URL: "wss" + strings.TrimPrefix(ts.URL, "https") + "/realtime", APIKey: mockKey,
		Model: mockModel, ChannelID: channelID, OnSession: func(string) error { return nil },
		Dialer: &websocket.Dialer{TLSClientConfig: transport.TLSClientConfig.Clone()},
	}
}

func newMockProvider(t *testing.T, exchange func(*websocket.Conn, *http.Request)) Config {
	t.Helper()
	var started atomic.Bool
	done := make(chan struct{})
	cfg := newMockTLSProvider(t, func(w http.ResponseWriter, req *http.Request) {
		if !started.CompareAndSwap(false, true) {
			assert.Fail(t, "不应重复拨号")
			w.WriteHeader(http.StatusConflict)
			return
		}
		defer close(done)
		upgrader := websocket.Upgrader{}
		ws, err := upgrader.Upgrade(w, req, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer ws.Close()
		_ = ws.SetReadDeadline(time.Now().Add(mockTimeout))
		_ = ws.SetWriteDeadline(time.Now().Add(mockTimeout))
		exchange(ws, req)
	})
	// httptest 不等待已升级的连接，由这里等处理函数完成断言。
	t.Cleanup(func() {
		if started.Load() {
			select {
			case <-done:
			case <-time.After(mockTimeout):
				assert.Fail(t, "模拟上游未退出")
			}
		}
	})
	return cfg
}

func sendMockEvent(t *testing.T, ws *websocket.Conn, event frame) bool {
	t.Helper()
	b, err := common.Marshal(event)
	return assert.NoError(t, err) && assert.NoError(t, ws.WriteMessage(websocket.TextMessage, b))
}

func readProviderCommand(t *testing.T, ws *websocket.Conn, wantType string) frame {
	t.Helper()
	kind, b, err := ws.ReadMessage()
	if !assert.NoError(t, err) || !assert.Equal(t, websocket.TextMessage, kind) {
		return nil
	}
	var event frame
	if !assert.NoError(t, common.Unmarshal(b, &event)) {
		return nil
	}
	assert.Equal(t, wantType, event["type"])
	assert.NotEmpty(t, event["event_id"])
	return event
}

func mockCreated() frame {
	return frame{"type": "session.created", "session": frame{"id": mockSession, "model": mockModel}}
}

func mockUpdated(overrides ...frame) frame {
	session := frame{
		"id": mockSession, "model": mockModel, "input_audio_format": "pcm", "sample_rate": 16000,
		"turn_detection": frame{"type": "server_vad"}, "modalities": []string{"text"},
	}
	for _, override := range overrides {
		maps.Copy(session, override)
	}
	return frame{"type": "session.updated", "session": session}
}

func confirmMockSession(t *testing.T, ws *websocket.Conn) bool {
	t.Helper()
	return sendMockEvent(t, ws, mockCreated()) && readProviderCommand(t, ws, "session.update") != nil && sendMockEvent(t, ws, mockUpdated())
}

func expectProviderPeerClosed(t *testing.T, ws *websocket.Conn) {
	t.Helper()
	_, _, err := ws.ReadMessage()
	assert.Error(t, err, "连接关闭前不应再收到应用帧")
	var timeout net.Error
	if errors.As(err, &timeout) {
		assert.False(t, timeout.Timeout(), "应主动关流")
	}
}

func TestDialRejectsInvalidConfigurationBeforeNetwork(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"ws", func(c *Config) { c.URL = "ws://127.0.0.1/realtime" }},
		{"missing host", func(c *Config) { c.URL = "wss:///realtime" }},
		{"empty hostname", func(c *Config) { c.URL = "wss://:443/realtime" }},
		{"invalid port", func(c *Config) { c.URL = "wss://127.0.0.1:65536/realtime" }},
		{"userinfo", func(c *Config) { c.URL = "wss://mock@127.0.0.1/realtime" }},
		{"query", func(c *Config) { c.URL += "?model=anything" }},
		{"empty query", func(c *Config) { c.URL += "?" }},
		{"fragment", func(c *Config) { c.URL += "#" }},
		{"non-loopback mock", func(c *Config) { c.URL = "wss://example.invalid/realtime" }},
		{"model alias", func(c *Config) { c.Model += "-latest" }},
		{"blank key", func(c *Config) { c.APIKey = "" }},
		{"header injection", func(c *Config) { c.APIKey += "\r\nX-Mock: x" }},
		{"missing channel", func(c *Config) { c.ChannelID = 0 }},
		{"missing session recorder", func(c *Config) { c.OnSession = nil }},
		{"TLS verification disabled", func(c *Config) { c.Dialer.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			attempted := false
			cfg := Config{
				URL: "wss://127.0.0.1/realtime", APIKey: mockKey, Model: mockModel, ChannelID: 1,
				OnSession: func(string) error { return nil },
				Dialer: &websocket.Dialer{NetDialContext: func(context.Context, string, string) (net.Conn, error) {
					attempted = true
					return nil, errors.New("模拟拨号失败")
				}},
			}
			tc.mutate(&cfg)
			lane, err := Dial(t.Context(), cfg, "host", mockRequest)
			require.EqualError(t, err, "INVALID_ARGUMENT")
			assert.Nil(t, lane)
			assert.False(t, attempted)
		})
	}
}

func TestRealtimeLaneRoundTrip(t *testing.T) {
	pcm := bytes.Repeat([]byte{0x12, 0x34}, 3200)
	peerClosed := make(chan struct{})
	cfg := newMockProvider(t, func(ws *websocket.Conn, req *http.Request) {
		defer close(peerClosed)
		assert.Equal(t, http.MethodGet, req.Method)
		assert.Equal(t, "/realtime", req.URL.Path)
		assert.Equal(t, url.Values{"model": {mockModel}}, req.URL.Query())
		assert.Equal(t, []string{"Bearer " + mockKey}, req.Header.Values("Authorization"))
		assert.Equal(t, []string{"realtime=v1"}, req.Header.Values("OpenAI-Beta"))
		assert.Empty(t, req.UserAgent())
		assert.Empty(t, req.Header.Get("Sec-WebSocket-Protocol"))
		assert.Empty(t, req.Header.Get("Sec-WebSocket-Extensions"))
		assert.Empty(t, req.Header.Get("X-Oneapi-Request-Id"))
		if !sendMockEvent(t, ws, mockCreated()) {
			return
		}
		update := readProviderCommand(t, ws, "session.update")
		if !assert.NotNil(t, update) {
			return
		}
		session, ok := update["session"].(map[string]any)
		if !assert.True(t, ok) {
			return
		}
		assert.Equal(t, "pcm", session["input_audio_format"])
		assert.EqualValues(t, 16000, session["sample_rate"])
		assert.Equal(t, []any{"text"}, session["modalities"])
		vad, ok := session["turn_detection"].(map[string]any)
		if !assert.True(t, ok) {
			return
		}
		assert.Equal(t, "server_vad", vad["type"])
		if !sendMockEvent(t, ws, mockUpdated()) {
			return
		}
		audio := readProviderCommand(t, ws, "input_audio_buffer.append")
		assert.NotEqual(t, update["event_id"], audio["event_id"])
		assert.Equal(t, base64.StdEncoding.EncodeToString(pcm), audio["audio"])
		if !sendMockEvent(t, ws, frame{"type": "input_audio_buffer.speech_started", "item_id": "item_mock", "audio_start_ms": 10}) ||
			!sendMockEvent(t, ws, frame{
				"type": "conversation.item.input_audio_transcription.text", "item_id": "item_mock",
				"text": "模拟", "stash": "转",
			}) {
			return
		}
		finish := readProviderCommand(t, ws, "session.finish")
		assert.NotEqual(t, audio["event_id"], finish["event_id"])
		if !sendMockEvent(t, ws, frame{
			"type": "conversation.item.input_audio_transcription.completed", "item_id": "item_mock",
			"transcript": "模拟转写。",
		}) || !sendMockEvent(t, ws, frame{"type": "session.finished"}) {
			return
		}
		expectProviderPeerClosed(t, ws)
	})
	cfg.Dialer.Proxy = func(*http.Request) (*url.URL, error) { return nil, errors.New("不应使用代理") }
	cfg.Dialer.Subprotocols = []string{"mock-unused"}
	cfg.Dialer.EnableCompression = true
	var recorded []string
	cfg.OnSession = func(id string) error {
		recorded = append(recorded, id)
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), mockTimeout)
	defer cancel()
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaderField: func(name string, _ []string) {
		assert.False(t, strings.EqualFold(name, "Authorization"), "调用方 trace 不应看到鉴权头")
	}})
	setup, stopSetup := context.WithCancel(traced)
	defer stopSetup()
	lane, err := Dial(setup, cfg, "host", mockRequest)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lane.Close()) })
	stopSetup()
	require.Equal(t, []string{mockSession}, recorded)
	for _, invalid := range [][]byte{nil, {1}, make([]byte, 6402)} {
		require.EqualError(t, lane.Send(ctx, invalid), "INVALID_ARGUMENT")
	}
	require.NoError(t, lane.Send(ctx, pcm))
	partial, err := lane.Receive(ctx)
	require.NoError(t, err)
	start := int64(160)
	assert.Equal(t, asrlive.Transcript{ItemID: "item_mock", Text: "模拟转", StartSample: &start}, partial)

	type receipt struct {
		transcript asrlive.Transcript
		err        error
	}
	final := make(chan receipt, 1)
	go func() {
		transcript, err := lane.Receive(ctx)
		final <- receipt{transcript, err}
	}()
	require.NoError(t, lane.Finish(ctx))
	require.Error(t, lane.Send(ctx, pcm))
	select {
	case result := <-final:
		require.NoError(t, result.err)
		assert.Equal(t, asrlive.Transcript{ItemID: "item_mock", Text: "模拟转写。", Final: true, StartSample: &start}, result.transcript)
	case <-ctx.Done():
		require.FailNow(t, "收尾定稿未送达")
	}
	_, err = lane.Receive(ctx)
	require.ErrorIs(t, err, io.EOF)
	require.NoError(t, lane.Close())
	select {
	case <-peerClosed:
	case <-ctx.Done():
		require.FailNow(t, "上游未观察到关流")
	}
	assert.Zero(t, wsmanager.CloseChannel(cfg.ChannelID, "mock channel disabled"))
}

func TestDialFailsClosedBeforeAudio(t *testing.T) {
	cases := []struct {
		name    string
		created frame
		updated frame
		persist bool
	}{
		{"missing session id", frame{"type": "session.created", "session": frame{"model": mockModel}}, nil, false},
		{"unexpected model", frame{"type": "session.created", "session": frame{"id": mockSession, "model": "mock-other"}}, nil, false},
		{"conflicting default rate", frame{"type": "session.created", "session": frame{"id": mockSession, "model": mockModel, "sample_rate": 8000}}, nil, false},
		{"early transcript", frame{"type": "conversation.item.input_audio_transcription.text", "item_id": "early"}, nil, false},
		{"unexpected updated id", mockCreated(), mockUpdated(frame{"id": "sess_other"}), false},
		{"unexpected updated model", mockCreated(), mockUpdated(frame{"model": "mock-other"}), false},
		{"wrong sample rate", mockCreated(), mockUpdated(frame{"sample_rate": 24000}), false},
		{"wrong PCM format", mockCreated(), mockUpdated(frame{"input_audio_format": "opus"}), false},
		{"VAD missing", mockCreated(), mockUpdated(frame{"turn_detection": nil}), false},
		{"wrong output modality", mockCreated(), mockUpdated(frame{"modalities": []string{"audio"}}), false},
		{"session persistence failed", mockCreated(), mockUpdated(), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peerClosed := make(chan struct{})
			cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
				defer close(peerClosed)
				if !sendMockEvent(t, ws, tc.created) {
					return
				}
				if tc.updated != nil && (readProviderCommand(t, ws, "session.update") == nil || !sendMockEvent(t, ws, tc.updated)) {
					return
				}
				expectProviderPeerClosed(t, ws)
			})
			var recorded []string
			cfg.OnSession = func(id string) error {
				recorded = append(recorded, id)
				return errors.New("模拟写入失败私有详情")
			}
			ctx, cancel := context.WithTimeout(t.Context(), mockTimeout)
			defer cancel()
			lane, err := Dial(ctx, cfg, "guest", "asr_test_guest")
			want := upstreamProtocol
			if tc.persist {
				want = upstreamUnavailable
			}
			require.EqualError(t, err, want)
			require.Nil(t, lane)
			if tc.persist {
				assert.Equal(t, []string{mockSession}, recorded)
			} else {
				assert.Empty(t, recorded)
			}
			select {
			case <-peerClosed:
			case <-ctx.Done():
				require.FailNow(t, "未关闭准备失败的连接")
			}
			assert.Zero(t, wsmanager.CloseChannel(cfg.ChannelID, "mock channel disabled"))
		})
	}
}

// 客户端固定请求 pcm/16000，服务端可回 pcm16 或省略 sample_rate。
func TestDialAcceptsConfirmedDefaultAudioFormat(t *testing.T) {
	omitSampleRate := func(overrides ...frame) frame {
		event := mockUpdated(overrides...)
		delete(event["session"].(frame), "sample_rate")
		return event
	}
	cases := []struct {
		name   string
		accept bool
		frame  frame
	}{
		{"pcm16 省略采样率", true, omitSampleRate(frame{"input_audio_format": "pcm16"})},
		{"pcm 省略采样率", true, omitSampleRate()},
		{"pcm16 显式 16000", true, mockUpdated(frame{"input_audio_format": "pcm16"})},
		{"pcm16 明确不一致", false, mockUpdated(frame{"input_audio_format": "pcm16", "sample_rate": 24000})},
		{"采样率显式为空", false, mockUpdated(frame{"sample_rate": nil})},
		{"pcm 明确不一致", false, mockUpdated(frame{"sample_rate": 8000})},
		{"其他格式", false, mockUpdated(frame{"input_audio_format": "opus"})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
				if !sendMockEvent(t, ws, mockCreated()) || readProviderCommand(t, ws, "session.update") == nil ||
					!sendMockEvent(t, ws, tc.frame) {
					return
				}
				expectProviderPeerClosed(t, ws)
			})
			ctx, cancel := context.WithTimeout(t.Context(), mockTimeout)
			defer cancel()
			lane, err := Dial(ctx, cfg, "host", mockRequest)
			if lane != nil {
				t.Cleanup(func() { assert.NoError(t, lane.Close()) })
			}
			if !tc.accept {
				require.EqualError(t, err, upstreamProtocol)
				assert.Nil(t, lane)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, lane)
		})
	}
}

func TestDialDoesNotFollowRedirect(t *testing.T) {
	cfg := newMockTLSProvider(t, func(w http.ResponseWriter, req *http.Request) {
		if !assert.Equal(t, "/realtime", req.URL.Path) {
			http.Error(w, "模拟重定向目标", http.StatusForbidden)
			return
		}
		w.Header().Set("Location", "/alternate")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	lane, err := Dial(t.Context(), cfg, "host", mockRequest)
	require.EqualError(t, err, upstreamUnavailable)
	assert.Nil(t, lane)
}

func TestDialClassifiesUpstreamHTTPStatus(t *testing.T) {
	cases := []struct {
		status int
		want   string
	}{
		{http.StatusUnauthorized, upstreamAuth},
		{http.StatusForbidden, upstreamAuth},
		{http.StatusPaymentRequired, upstreamPayment},
		{http.StatusTooManyRequests, upstreamRateLimited},
		{http.StatusBadRequest, upstreamProtocol},
		{http.StatusInternalServerError, upstreamUnavailable},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status)+fmt.Sprint(tc.status), func(t *testing.T) {
			cfg := newMockTLSProvider(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			})
			lane, err := Dial(t.Context(), cfg, "host", mockRequest)
			require.EqualError(t, err, tc.want)
			assert.Nil(t, lane)
		})
	}
}

func TestDialClassifiesUpstreamErrorEvents(t *testing.T) {
	for _, tc := range []struct {
		code        string
		afterUpdate bool
		want        string
	}{
		{"InvalidApiKey", false, upstreamAuth},
		{"Throttling.RateQuota", true, upstreamRateLimited},
		{"Arrearage", false, upstreamPayment},
		{"CREDITS_EXHAUSTED", true, upstreamPayment},
		{"ACCESS_REVOKED", true, upstreamUnavailable},
	} {
		t.Run(tc.code, func(t *testing.T) {
			cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
				if tc.afterUpdate && (!sendMockEvent(t, ws, mockCreated()) || readProviderCommand(t, ws, "session.update") == nil) {
					return
				}
				if sendMockEvent(t, ws, frame{"type": "error", "error": frame{"code": tc.code, "message": "模拟上游私有详情"}}) {
					expectProviderPeerClosed(t, ws)
				}
			})
			cfg.OnSession = func(string) error {
				assert.Fail(t, "上游拒绝准备时不应登记会话")
				return nil
			}
			lane, err := Dial(t.Context(), cfg, "host", mockRequest)
			require.EqualError(t, err, tc.want)
			assert.Nil(t, lane)
		})
	}
}

func TestDialRequiresTrustedTLS(t *testing.T) {
	cfg := newMockTLSProvider(t, func(w http.ResponseWriter, _ *http.Request) {
		assert.Fail(t, "未受信任的 TLS 连接不应发送升级请求")
		w.WriteHeader(http.StatusForbidden)
	})
	cfg.Dialer.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	lane, err := Dial(t.Context(), cfg, "host", mockRequest)
	require.EqualError(t, err, upstreamUnavailable)
	assert.Nil(t, lane)
}

func TestDialDoesNotReleaseLaneAfterRevocationDuringRecording(t *testing.T) {
	peerClosed := make(chan struct{})
	cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
		defer close(peerClosed)
		if confirmMockSession(t, ws) {
			expectProviderPeerClosed(t, ws)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), mockTimeout)
	defer cancel()
	recording, release := make(chan string, 1), make(chan struct{})
	cfg.OnSession = func(id string) error {
		recording <- id
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	result := make(chan error, 1)
	go func() {
		lane, err := Dial(ctx, cfg, "host", mockRequest)
		if lane != nil {
			_ = lane.Close()
		}
		result <- err
	}()
	select {
	case id := <-recording:
		require.Equal(t, mockSession, id)
	case <-ctx.Done():
		require.FailNow(t, "模拟上游会话号未回报")
	}
	require.Equal(t, 1, wsmanager.CloseChannel(cfg.ChannelID, "mock channel disabled"))
	select {
	case <-peerClosed:
	case <-ctx.Done():
		require.FailNow(t, "会话号写入尚未完成时，应先关闭上游连接")
	}
	close(release)
	select {
	case err := <-result:
		require.EqualError(t, err, "ACCESS_REVOKED")
	case <-ctx.Done():
		require.FailNow(t, "准备未退出")
	}
}

func TestDialStopsDuringSetup(t *testing.T) {
	for _, phase := range []string{"upgrade", "update", "revoked", "deadline"} {
		t.Run(phase, func(t *testing.T) {
			waiting := make(chan struct{})
			closed := make(chan struct{})
			var cfg Config
			if phase == "upgrade" {
				cfg = newMockTLSProvider(t, func(_ http.ResponseWriter, r *http.Request) {
					defer close(closed)
					close(waiting)
					select {
					case <-r.Context().Done():
					case <-time.After(mockTimeout):
						assert.Fail(t, "等待升级的客户端未关流")
					}
				})
			} else {
				cfg = newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
					defer close(closed)
					if sendMockEvent(t, ws, mockCreated()) && readProviderCommand(t, ws, "session.update") != nil {
						close(waiting)
						expectProviderPeerClosed(t, ws)
					}
				})
			}
			cfg.OnSession = func(string) error {
				assert.Fail(t, "配置未确认，不应记录会话号")
				return nil
			}
			var setup context.Context
			var cancel context.CancelFunc
			if phase == "deadline" {
				setup, cancel = context.WithTimeout(t.Context(), 500*time.Millisecond)
			} else {
				setup, cancel = context.WithCancel(t.Context())
			}
			defer cancel()
			result := make(chan error, 1)
			go func() {
				lane, err := Dial(setup, cfg, "host", mockRequest)
				if lane != nil {
					_ = lane.Close()
				}
				result <- err
			}()
			select {
			case <-waiting:
			case <-time.After(mockTimeout):
				require.FailNow(t, "未到达准备阶段")
			}
			switch phase {
			case "revoked":
				require.Equal(t, 1, wsmanager.CloseChannel(cfg.ChannelID, "mock channel disabled"))
			case "upgrade", "update":
				cancel()
			}
			select {
			case err := <-result:
				switch phase {
				case "revoked":
					require.EqualError(t, err, "ACCESS_REVOKED")
				case "deadline":
					require.ErrorIs(t, err, context.DeadlineExceeded)
				default:
					require.ErrorIs(t, err, context.Canceled)
				}
			case <-time.After(time.Second):
				require.FailNow(t, "取消或停用后准备没有及时返回")
			}
			select {
			case <-closed:
			case <-time.After(mockTimeout):
				require.FailNow(t, "模拟上游未观察到连接关闭")
			}
		})
	}
}

func TestLaneRejectsInvalidUpstreamFrames(t *testing.T) {
	cases := []struct {
		name string
		kind int
		body string
		want string
	}{
		{"binary", websocket.BinaryMessage, `{"type":"session.finished"}`, upstreamProtocol},
		{"malformed", websocket.TextMessage, `{"type":`, upstreamProtocol},
		{"oversized", websocket.TextMessage, `{"type":"ignored","data":"` + strings.Repeat("x", 256<<10) + `"}`, upstreamProtocol},
		{"premature finish", websocket.TextMessage, `{"type":"session.finished"}`, upstreamProtocol},
		{"missing transcript id", websocket.TextMessage, `{"type":"conversation.item.input_audio_transcription.completed","transcript":"模拟"}`, upstreamProtocol},
		{"upstream credits error", websocket.TextMessage, `{"type":"error","error":{"message":"模拟上游私有详情","code":"CREDITS_EXHAUSTED"}}`, upstreamPayment},
		{"transcript failed", websocket.TextMessage, `{"type":"conversation.item.input_audio_transcription.failed","item_id":"item_mock"}`, upstreamProtocol},
		{"转写限流", websocket.TextMessage, `{"type":"conversation.item.input_audio_transcription.failed","item_id":"item_mock","error":{"type":"rate_limit_error"}}`, upstreamRateLimited},
		{"VAD 负时间", websocket.TextMessage, `{"type":"input_audio_buffer.speech_started","item_id":"item_mock","audio_start_ms":-1}`, upstreamProtocol},
		{"VAD 缺少 item_id", websocket.TextMessage, `{"type":"input_audio_buffer.speech_started","audio_start_ms":1}`, upstreamProtocol},
		{"VAD 缺少时间", websocket.TextMessage, `{"type":"input_audio_buffer.speech_started","item_id":"item_mock"}`, upstreamProtocol},
		{"VAD 小数毫秒", websocket.TextMessage, `{"type":"input_audio_buffer.speech_started","item_id":"item_mock","audio_start_ms":1.5}`, upstreamProtocol},
		{"VAD 毫秒溢出", websocket.TextMessage, `{"type":"input_audio_buffer.speech_stopped","item_id":"item_mock","audio_end_ms":576460752303423488}`, upstreamProtocol},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
				if !confirmMockSession(t, ws) {
					return
				}
				err := ws.WriteMessage(tc.kind, []byte(tc.body))
				// 超限消息尚在发送时，客户端就可能收到头部并关闭 TCP。
				if tc.name != "oversized" {
					assert.NoError(t, err)
				}
				expectProviderPeerClosed(t, ws)
			})
			ctx, cancel := context.WithTimeout(t.Context(), mockTimeout)
			defer cancel()
			lane, err := Dial(ctx, cfg, "host", mockRequest)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, lane.Close()) })
			_, err = lane.Receive(ctx)
			require.EqualError(t, err, tc.want)
			assert.EqualError(t, lane.Send(ctx, []byte{0, 0}), tc.want)
		})
	}
}

func TestLaneVADTranscriptBounds(t *testing.T) {
	start, end := int64(160), int64(3_200)
	last := int64(9_223_372_036_854_775_792)
	cases := []struct {
		name   string
		events []frame
		want   asrlive.Transcript
	}{
		{"可表示的最后一个整毫秒", []frame{
			{"type": "input_audio_buffer.speech_stopped", "item_id": "item_bounds", "audio_end_ms": int64(576_460_752_303_423_487)},
			{"type": "conversation.item.input_audio_transcription.completed", "item_id": "item_bounds", "transcript": "末点"},
		}, asrlive.Transcript{ItemID: "item_bounds", Text: "末点", Final: true, EndSample: &last}},
		{"完整边界", []frame{
			{"type": "input_audio_buffer.speech_started", "item_id": "item_bounds", "audio_start_ms": 10},
			{"type": "input_audio_buffer.speech_stopped", "item_id": "item_bounds", "audio_end_ms": 200},
			{"type": "input_audio_buffer.speech_started", "item_id": "item_next", "audio_start_ms": 210},
			{"type": "conversation.item.input_audio_transcription.text", "item_id": "item_bounds", "text": "边界"},
		}, asrlive.Transcript{ItemID: "item_bounds", Text: "边界", StartSample: &start, EndSample: &end}},
		{"仅有开始", []frame{
			{"type": "input_audio_buffer.speech_started", "item_id": "item_bounds", "audio_start_ms": 10},
			{"type": "conversation.item.input_audio_transcription.text", "item_id": "item_bounds", "text": "开始"},
		}, asrlive.Transcript{ItemID: "item_bounds", Text: "开始", StartSample: &start}},
		{"无匹配 item_id 不伪造", []frame{
			{"type": "input_audio_buffer.speech_started", "item_id": "item_other", "audio_start_ms": 10},
			{"type": "conversation.item.input_audio_transcription.text", "item_id": "item_bounds", "text": "未知"},
		}, asrlive.Transcript{ItemID: "item_bounds", Text: "未知"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
				if !confirmMockSession(t, ws) {
					return
				}
				for _, event := range tc.events {
					if !sendMockEvent(t, ws, event) {
						return
					}
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), mockTimeout)
			defer cancel()
			lane, err := Dial(ctx, cfg, "host", mockRequest)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, lane.Close()) })
			got, err := lane.Receive(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestLaneRejectsInvalidVADBounds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events []frame
	}{
		{"溢出拒绝", []frame{
			{"type": "input_audio_buffer.speech_started", "item_id": "item_overflow", "audio_start_ms": int64(math.MaxInt64)},
		}},
		{"倒序拒绝", []frame{
			{"type": "input_audio_buffer.speech_started", "item_id": "item_mock", "audio_start_ms": 10},
			{"type": "input_audio_buffer.speech_stopped", "item_id": "item_mock", "audio_end_ms": 9},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
				if !confirmMockSession(t, ws) {
					return
				}
				for _, event := range tc.events {
					if !sendMockEvent(t, ws, event) {
						return
					}
				}
				expectProviderPeerClosed(t, ws)
			})
			ctx, cancel := context.WithTimeout(t.Context(), mockTimeout)
			defer cancel()
			lane, err := Dial(ctx, cfg, "host", mockRequest)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, lane.Close()) })
			_, err = lane.Receive(ctx)
			require.EqualError(t, err, upstreamProtocol)
		})
	}
}

func TestLaneVADCacheIsBounded(t *testing.T) {
	cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
		if !confirmMockSession(t, ws) {
			return
		}
		for i := range 65 {
			if !sendMockEvent(t, ws, frame{
				"type": "input_audio_buffer.speech_started", "item_id": fmt.Sprintf("item_%02d", i), "audio_start_ms": i + 1,
			}) {
				return
			}
		}
		if sendMockEvent(t, ws, frame{"type": "conversation.item.input_audio_transcription.text", "item_id": "item_00", "text": "已淘汰"}) {
			sendMockEvent(t, ws, frame{"type": "conversation.item.input_audio_transcription.text", "item_id": "item_64", "text": "仍保留"})
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), mockTimeout)
	defer cancel()
	lane, err := Dial(ctx, cfg, "host", mockRequest)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lane.Close()) })
	first, err := lane.Receive(ctx)
	require.NoError(t, err)
	assert.Equal(t, asrlive.Transcript{ItemID: "item_00", Text: "已淘汰"}, first)
	second, err := lane.Receive(ctx)
	require.NoError(t, err)
	start := int64(1040)
	assert.Equal(t, asrlive.Transcript{ItemID: "item_64", Text: "仍保留", StartSample: &start}, second)
}

func TestLaneClosesWhenFinishIsNotAcknowledged(t *testing.T) {
	cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
		if confirmMockSession(t, ws) && readProviderCommand(t, ws, "session.finish") != nil {
			expectProviderPeerClosed(t, ws)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), mockTimeout)
	defer cancel()
	lane, err := Dial(ctx, cfg, "host", mockRequest)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lane.Close()) })
	require.NoError(t, lane.Finish(ctx))
	_, err = lane.Receive(ctx)
	require.EqualError(t, err, upstreamUnavailable)
	assert.Zero(t, wsmanager.CloseChannel(cfg.ChannelID, "mock channel disabled"))
}

func TestLaneStopsOnDisableCloseOrReadDeadline(t *testing.T) {
	for _, reason := range []string{"revoked", "close", "deadline"} {
		t.Run(reason, func(t *testing.T) {
			closed := make(chan struct{})
			cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
				defer close(closed)
				if confirmMockSession(t, ws) {
					expectProviderPeerClosed(t, ws)
				}
			})
			lane, err := Dial(t.Context(), cfg, "host", mockRequest)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, lane.Close()) })
			readCtx := t.Context()
			if reason == "deadline" {
				var cancel context.CancelFunc
				readCtx, cancel = context.WithTimeout(readCtx, 150*time.Millisecond)
				defer cancel()
			}
			result := make(chan error, 1)
			go func() {
				_, err := lane.Receive(readCtx)
				result <- err
			}()
			if reason == "revoked" {
				require.Equal(t, 1, wsmanager.CloseChannel(cfg.ChannelID, "mock channel disabled"))
			} else if reason == "close" {
				require.NoError(t, lane.Close())
			}
			select {
			case err := <-result:
				switch reason {
				case "revoked":
					assert.EqualError(t, err, "ACCESS_REVOKED")
				case "close":
					assert.EqualError(t, err, upstreamUnavailable)
				case "deadline":
					assert.ErrorIs(t, err, context.DeadlineExceeded)
				}
			case <-time.After(mockTimeout):
				require.FailNow(t, "Receive 未退出")
			}
			require.Error(t, lane.Send(t.Context(), []byte{0, 0}))
			select {
			case <-closed:
			case <-time.After(mockTimeout):
				require.FailNow(t, "模拟上游未观察到连接关闭")
			}
			assert.Zero(t, wsmanager.CloseChannel(cfg.ChannelID, "mock channel disabled"))
		})
	}
}

func TestDurationUsageRequiresNonNegativeInteger(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      durationUsage
	}{
		{"显式零秒", `{"usage":{"duration":0}}`, durationUsage{valid: true}},
		{"精确保留大整数", `{"usage":{"duration":9223372036854775807}}`, durationUsage{seconds: math.MaxInt64, valid: true}},
		{"整数溢出", `{"usage":{"duration":9223372036854775808}}`, durationUsage{outOfRange: true}},
		{"缺失用量", `{}`, durationUsage{}},
		{"空用量", `{"usage":{}}`, durationUsage{}},
		{"null", `{"usage":{"duration":null}}`, durationUsage{}},
		{"负数", `{"usage":{"duration":-1}}`, durationUsage{}},
		{"小数", `{"usage":{"duration":2.5}}`, durationUsage{}},
		{"小数表示的整秒", `{"usage":{"duration":2.0}}`, durationUsage{}},
		{"字符串", `{"usage":{"duration":"2"}}`, durationUsage{}},
		{"重复用量字段", `{"usage":{"duration":1},"usage":{"duration":2}}`, durationUsage{}},
		{"重复秒数字段", `{"usage":{"duration":1,"duration":2}}`, durationUsage{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, readDurationUsage([]byte(tc.raw)))
		})
	}
}

func TestLaneCumulativeMeter(t *testing.T) {
	final := func(item string, seconds int) frame {
		return frame{"type": finalText, "item_id": item, "transcript": "模拟", "usage": frame{"duration": seconds}}
	}
	for _, tc := range []struct {
		name       string
		events     []frame
		end        frame
		disconnect bool
		seconds    int64
		complete   bool
		outOfRange bool
	}{
		{name: "八秒内早说", events: []frame{final("a", 2)}, seconds: 2, complete: true},
		{name: "八秒末尾才说", events: []frame{final("a", 8)}, seconds: 8, complete: true},
		{name: "两段只取最后累计", events: []frame{final("a", 2), final("b", 5)}, seconds: 5, complete: true},
		{name: "三段累计且旧定稿重放", events: []frame{final("a", 1), final("b", 2), final("c", 3), final("a", 1)}, seconds: 3, complete: true},
		{name: "同一秒可有多条定稿", events: []frame{final("a", 1), final("b", 1)}, seconds: 1, complete: true},
		{name: "定稿明确返回零秒", events: []frame{final("a", 0)}, complete: true},
		{name: "重放秒数冲突", events: []frame{final("a", 2), final("b", 5), final("a", 3)}, seconds: 5},
		{name: "新定稿累计倒退", events: []frame{final("a", 5), final("b", 2)}, seconds: 5},
		{name: "纯静音"},
		{name: "任一定稿缺用量", events: []frame{
			{"type": finalText, "item_id": "a", "transcript": "模拟"}, final("b", 5),
		}, seconds: 5},
		{name: "定稿用量超出整数范围", events: []frame{
			{"type": finalText, "item_id": "a", "transcript": "模拟", "usage": common.RawMessage(`{"duration":9223372036854775808}`)},
		}, outOfRange: true},
		{name: "已有最后一段语音但无定稿", events: []frame{
			final("a", 2), {"type": speechStarted, "item_id": "b", "audio_start_ms": 7000},
		}, seconds: 2},
		{name: "已提交的音频未定稿", events: []frame{
			final("a", 2), {"type": audioCommitted, "item_id": "b"},
		}, seconds: 2},
		{name: "已创建的音频条目未定稿", events: []frame{
			final("a", 2), {"type": "conversation.item.created", "item": frame{"id": "b", "content": []frame{{"type": "input_audio"}}}},
		}, seconds: 2},
		{name: "只有尾段临时转写", events: []frame{
			final("a", 2), {"type": partialText, "item_id": "b", "text": "模拟"},
		}, seconds: 2},
		{name: "有用量但会话未确认结束", events: []frame{final("a", 2)}, disconnect: true, seconds: 2},
		{name: "结束确认的会话不一致", events: []frame{final("a", 2)},
			end: frame{"type": finished, "session": frame{"id": "other_mock"}}, seconds: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := newMockProvider(t, func(ws *websocket.Conn, _ *http.Request) {
				if !confirmMockSession(t, ws) || readProviderCommand(t, ws, finish) == nil {
					return
				}
				for _, event := range tc.events {
					if !sendMockEvent(t, ws, event) {
						return
					}
				}
				if tc.disconnect {
					assert.NoError(t, ws.WriteControl(websocket.CloseMessage,
						websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)))
					return
				}
				end := tc.end
				if end == nil {
					end = frame{"type": finished}
				}
				if sendMockEvent(t, ws, end) {
					expectProviderPeerClosed(t, ws)
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), mockTimeout)
			defer cancel()
			lane, err := Dial(ctx, cfg, "host", mockRequest)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, lane.Close()) })
			require.NoError(t, lane.Finish(ctx))
			for _, event := range tc.events {
				if event["type"] == finalText || event["type"] == partialText {
					_, err := lane.Receive(ctx)
					require.NoError(t, err)
				}
			}
			_, err = lane.Receive(ctx)
			if tc.disconnect {
				require.EqualError(t, err, upstreamUnavailable)
			} else {
				require.ErrorIs(t, err, io.EOF)
			}
			metered, ok := lane.(asrlive.MeteredLane)
			require.True(t, ok)
			assert.Equal(t, asrlive.Meter{
				RequestID: mockRequest, Seconds: tc.seconds, Complete: tc.complete, OutOfRange: tc.outOfRange,
			}, metered.Meter())
		})
	}
}
