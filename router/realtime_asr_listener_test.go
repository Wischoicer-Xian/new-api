package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestRealtimeASRPrivateListener(t *testing.T) {
	oldRedis := common.RedisEnabled
	common.RedisEnabled = false
	t.Cleanup(func() { common.RedisEnabled = oldRedis })
	const key = "WISCHOICER_REALTIME_ASR_CONFIG"
	const service = "WISCHOICER_REALTIME_ASR_SERVICE_TOKEN"
	set := func(s string) bool { t.Setenv(key, s); _, h := ASRInternalHandler(); return h != nil }
	t.Setenv(service, strings.Repeat("sample", 6))
	base := `{"receipts":true,"ownerId":1,"tokenId":2,"productCode":"lcqa","group":"default","model":"qwen3-asr-flash-realtime","listenAddress":"127.0.0.1:32101","backendPeer":"127.0.0.1"}`
	for _, bad := range []string{"", "{}", strings.Replace(base, "32101", "0", 1), strings.Replace(base, "127.0.0.1", "0.0.0.0", 1),
		strings.ReplaceAll(base, "127.0.0.1", "203.0.113.4"), strings.ReplaceAll(base, "127.0.0.1", "10.20.0.4"),
		strings.Replace(base, "127.0.0.1", "10.20.0.4", 1), strings.Replace(base, "127.0.0.1", "localhost", 1),
		strings.Replace(base, "true", "false", 1), strings.Replace(base, "true", `true,"allowLoopback":true`, 1),
		strings.Replace(base, "true", `true,"sessions":true`, 1), strings.Replace(base, "true", `false,"receipts":true`, 1)} {
		require.False(t, set(bad), bad)
	}
	require.True(t, set(base))
	addr, h := ASRInternalHandler()
	require.Equal(t, "127.0.0.1:32101", addr)
	private := strings.Replace(strings.Replace(strings.Replace(base, "127.0.0.1", "10.20.0.4", 1), "127.0.0.1", "10.20.0.5", 1), "true", `true,"isolatedNetwork":true`, 1)
	require.True(t, set(private))
	require.False(t, set(strings.Replace(private, "10.20.0.5", "0.0.0.0", 1)))
	t.Setenv(service, "")
	require.False(t, set(base))
	for _, path := range []string{"/api/status", "/v1/realtime", "/internal/realtime-asr/sessions", "/internal/realtime-asr/receipts/test"} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:8899"
		h.ServeHTTP(w, req)
		want := http.StatusNotFound
		code := "NOT_FOUND"
		if strings.HasSuffix(path, "/test") {
			want, code = http.StatusUnauthorized, "UNAUTHORIZED"
			require.NotEmpty(t, w.Header().Get(common.RequestIdKey))
		}
		require.Equal(t, want, w.Code, path)
		var body map[string]string
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
		require.Equal(t, code, body["code"], path)
	}
}
