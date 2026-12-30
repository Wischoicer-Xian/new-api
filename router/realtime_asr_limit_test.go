package router

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRealtimeASRLimitsActualPeerBeforeAuthentication(t *testing.T) {
	oldDB, oldRedis, oldBatch := model.DB, common.RedisEnabled, common.BatchUpdateEnabled
	oldNum, oldDuration := common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration
	model.DB, common.RedisEnabled, common.BatchUpdateEnabled = nil, false, false
	common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration = 2, 60
	t.Cleanup(func() {
		model.DB, common.RedisEnabled, common.BatchUpdateEnabled = oldDB, oldRedis, oldBatch
		common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration = oldNum, oldDuration
	})
	p := middleware.ASRPolicy{DirectPeer: netip.MustParseAddr("127.0.0.1"), ServiceToken: strings.Repeat("sample", 6)}
	engine := gin.New()
	registerASR(engine, controller.ASRGateway{Policy: p, Sessions: true, Receipts: true})
	get := func(path, remote, bearer string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/internal/realtime-asr/"+path, nil)
		r.RemoteAddr = remote
		if remote != "127.0.0.1:12345" {
			r.Header.Set("X-Forwarded-For", "127.0.0.1")
		}
		r.Header.Set("X-Wischoicer-Asr-Service", p.ServiceToken)
		r.Header.Set("Authorization", bearer)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, r)
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("X-Wischoicer-Asr-Service"))
		return w
	}
	const peer = "127.0.0.1:12345"
	assert.Equal(t, http.StatusForbidden, get("receipts/sample", "127.0.0.2:12345", "Bearer sample").Code)
	assert.Equal(t, http.StatusUnauthorized, get("sessions", peer, "invalid").Code)
	assert.Equal(t, http.StatusUnauthorized, get("receipts/sample", peer, "invalid").Code)
	// 若先鉴权，这次格式正确的请求会尝试解析主库并返回 503。
	w := get("receipts/sample", peer, "Bearer sample")
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assert.NotEmpty(t, w.Header().Get("Retry-After"))
	var body map[string]string
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, "RATE_LIMITED", body["code"])
}

func TestRealtimeASRDualDenialDoesNotConsumeOneLane(t *testing.T) {
	require.NoError(t, i18n.Init())
	oldEnabled, oldMinutes, oldGroups := setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes, setting.ModelRequestRateLimitGroup
	oldTotal, oldSuccess := setting.ModelRequestRateLimitCount, setting.ModelRequestRateLimitSuccessCount
	setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes = true, 1
	setting.ModelRequestRateLimitCount, setting.ModelRequestRateLimitSuccessCount = 5, 5
	setting.ModelRequestRateLimitGroup = map[string][2]int{"default": {1, 2}}
	t.Cleanup(func() {
		setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes = oldEnabled, oldMinutes
		setting.ModelRequestRateLimitCount, setting.ModelRequestRateLimitSuccessCount = oldTotal, oldSuccess
		setting.ModelRequestRateLimitGroup = oldGroups
	})

	a := asrMockService(t, 1100)
	// 升级连接不由 httptest.Server.Close 管理。等处理器退出后再恢复全局测试库。
	finished := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { finished <- struct{}{} }()
		a.server.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	dialer := websocket.Dialer{Subprotocols: []string{"wischoicer.asr.v1"}, HandshakeTimeout: 3 * time.Second}
	target := "ws" + strings.TrimPrefix(server.URL, "http") + "/internal/realtime-asr/sessions?model=" + qaASRModel
	dial := func(headers http.Header) (*http.Response, error) {
		ws, resp, err := dialer.DialContext(t.Context(), target, headers)
		if ws != nil {
			assert.NoError(t, ws.Close())
		}
		if resp != nil {
			t.Cleanup(func() { assert.NoError(t, resp.Body.Close()) })
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "未等到会话处理器退出")
			}
		}
		return resp, err
	}
	resp, err := dial(a.hdr)
	require.Error(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.Zero(t, a.services.Load())

	header := a.hdr.Clone()
	header.Set("X-Wischoicer-Asr-Lanes", "1")
	resp, err = dial(header)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
}

func TestRealtimeASRSuccessLimitRequiresPublishedGrant(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lanes   string
		sources []string
	}{
		{"双路", "2", []string{"host", "guest"}},
		{"单路", "1", []string{"host"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, i18n.Init())
			oldEnabled, oldWindow, oldGroups := setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes, setting.ModelRequestRateLimitGroup
			setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes = true, 1
			setting.ModelRequestRateLimitGroup = map[string][2]int{"default": {0, len(tc.sources)}}
			t.Cleanup(func() {
				setting.ModelRequestRateLimitEnabled, setting.ModelRequestRateLimitDurationMinutes = oldEnabled, oldWindow
				setting.ModelRequestRateLimitGroup = oldGroups
			})
			a := asrMockService(t, 1100)
			wallet := model.DB.Model(&model.User{}).Where("id = ?", a.owner)
			require.NoError(t, wallet.Update("quota", 0).Error)
			finished := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer func() { finished <- struct{}{} }()
				a.server.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			dialer := websocket.Dialer{Subprotocols: []string{"wischoicer.asr.v1"}, HandshakeTimeout: 3 * time.Second}
			target := "ws" + strings.TrimPrefix(server.URL, "http") + "/internal/realtime-asr/sessions?model=" + qaASRModel
			headers := a.hdr.Clone()
			headers.Set("X-Wischoicer-Asr-Lanes", tc.lanes)
			wait := func(ws *websocket.Conn, resp *http.Response) {
				if ws != nil {
					assert.NoError(t, ws.Close())
				}
				if resp == nil {
					return
				}
				defer resp.Body.Close()
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					require.FailNow(t, "未等到会话处理器退出")
				}
			}
			session := func(op string, epoch int, code string, grant bool) {
				t.Helper()
				ws, resp, err := dialer.DialContext(t.Context(), target, headers)
				defer wait(ws, resp)
				require.NoError(t, err)
				require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)
				require.NoError(t, ws.SetReadDeadline(time.Now().Add(5*time.Second)))
				send := func(v map[string]any) {
					data, err := common.Marshal(v)
					require.NoError(t, err)
					require.NoError(t, ws.WriteMessage(websocket.TextMessage, data))
				}
				read := func(kind string) map[string]any {
					_, data, err := ws.ReadMessage()
					require.NoError(t, err)
					var v map[string]any
					require.NoError(t, common.Unmarshal(data, &v))
					require.Equal(t, kind, v["type"], "%v", v)
					return v
				}
				open := map[string]any{"type": "open", "operationId": op, "runId": "sample-run", "epoch": epoch, "sources": tc.sources, "model": qaASRModel, "format": "pcm", "sampleRate": 16000, "channels": 1}
				if len(tc.sources) == 1 {
					open["singleReason"] = "deviceFault"
				}
				send(open)
				opened := read("opened")
				send(map[string]any{"type": "acknowledge", "groupRequestId": opened["groupRequestId"], "epoch": epoch, "streams": opened["streams"]})
				if grant {
					assert.Len(t, read("grant")["streams"], len(tc.sources))
					send(map[string]any{"type": "invalid", "epoch": epoch})
				}
				assert.Equal(t, code, read("error")["code"])
			}

			session("sample-denied", 1, "CREDITS_EXHAUSTED", false)
			assert.Zero(t, a.services.Load())
			require.NoError(t, wallet.Update("quota", 1100).Error)
			session("sample-granted", 2, "INVALID_ARGUMENT", true)

			// 路数已用尽。用单路重试，确认双路许可占用了两个名额。
			headers.Set("X-Wischoicer-Asr-Lanes", "1")
			ws, resp, err := dialer.DialContext(t.Context(), target, headers)
			defer wait(ws, resp)
			require.Error(t, err)
			require.NotNil(t, resp)
			assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
			var body map[string]string
			require.NoError(t, common.DecodeJson(resp.Body, &body))
			assert.Equal(t, "RATE_LIMITED", body["code"])
		})
	}
}

func TestRealtimeASRClosedRoutesUsePrivateErrorContract(t *testing.T) {
	oldBatch, oldLanguage := common.BatchUpdateEnabled, common.DefaultLanguage
	common.BatchUpdateEnabled, common.DefaultLanguage = false, i18n.LangEn
	t.Cleanup(func() { common.BatchUpdateEnabled, common.DefaultLanguage = oldBatch, oldLanguage })
	engine := gin.New()
	registerASR(engine, controller.ASRGateway{Receipts: true})
	r := httptest.NewRequest(http.MethodGet, "/internal/realtime-asr/sessions?model="+qaASRModel, nil)
	r.RemoteAddr = "127.0.0.1:12345"
	r.Header.Set("Authorization", "Bearer sample")
	w := httptest.NewRecorder()
	engine.ServeHTTP(w, r)
	require.Equal(t, http.StatusNotFound, w.Code)
	var body map[string]string
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	assert.Len(t, body, 2)
	assert.Equal(t, "NOT_FOUND", body["code"])
	assert.NotEmpty(t, body["message"])
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assert.Empty(t, r.Header.Get("Authorization"))
}
