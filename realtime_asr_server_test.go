package main

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestInternalASRListenerDoesNotSharePublicMux(t *testing.T) {
	oldRedis := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() { common.RedisEnabled = oldRedis })
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	const env = "WISCHOICER_REALTIME_ASR_CONFIG"
	t.Setenv(env, `{"receipts":true,"ownerId":1,"tokenId":2,"productCode":"lcqa","group":"default","model":"qwen3-asr-flash-realtime","listenAddress":"`+addr+`","backendPeer":"127.0.0.1"}`)
	t.Setenv("WISCHOICER_REALTIME_ASR_SERVICE_TOKEN", strings.Repeat("mock", 8))
	drains := 0
	shutdown := accountingShutdown{drainHandlers: func(context.Context) error { drains++; return nil }}
	primary := &http.Server{Addr: addr, Handler: http.NotFoundHandler()}
	// 端口冲突不能干扰主站。
	startInternalASR(primary, &shutdown)()
	require.NoError(t, listener.Close())
	primary.Addr = "127.0.0.1:0"
	stop := startInternalASR(primary, &shutdown)
	t.Cleanup(stop)
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 2 * time.Second}
	for path, expected := range map[string]int{"/api/status": 404, "/v1/realtime": 404, "/internal/realtime-asr/receipts/test": 401, "/internal/realtime-asr/sessions": 404} {
		resp, e := client.Get("http://" + addr + path)
		require.NoError(t, e)
		defer resp.Body.Close()
		require.NotEmpty(t, resp.Header.Get(common.RequestIdKey))
		require.Equal(t, expected, resp.StatusCode)
		if expected == http.StatusUnauthorized {
			var body map[string]string
			require.NoError(t, common.DecodeJson(resp.Body, &body))
			require.Equal(t, "UNAUTHORIZED", body["code"])
		}
	}
	stop()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	require.NoError(t, shutdown.drainHandlers(ctx))
	require.Equal(t, 1, drains)
	conn, e := net.DialTimeout("tcp", addr, time.Second)
	if e == nil {
		conn.Close()
		require.FailNow(t, "listener still active")
	}
}
