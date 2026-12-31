package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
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

func TestRealtimeASRSessionsOnlyListenerWithBatchEnabled(t *testing.T) {
	oldRedis, oldBatch := common.RedisEnabled, common.BatchUpdateEnabled
	common.RedisEnabled, common.BatchUpdateEnabled = false, true
	t.Cleanup(func() { common.RedisEnabled, common.BatchUpdateEnabled = oldRedis, oldBatch })
	t.Setenv("WISCHOICER_DIRECT_QUOTA_PRODUCT_CODES", "")
	t.Setenv("WISCHOICER_REALTIME_ASR_SERVICE_TOKEN", strings.Repeat("sample", 6))
	cfg := asrSettings{
		ListenAddress: "127.0.0.1:32101", BackendPeer: "127.0.0.1", Sessions: true,
		OwnerID: 1, TokenID: 2, ChannelID: 3, ProductCode: "lcqa", Group: "default",
		Model: qaASRModel, UpstreamURL: "wss://127.0.0.1:32102/v1/realtime",
		PriceVersion: "qa", QuotaPerSecond: 110, UnitSamples: 1600,
		Quote: model.ASRQuote{
			Region: "fixture", ProviderMicrosPerSecond: 110, MultiplierPPM: 1_000_000,
			QuotaNumerator: 1_000_000, QuotaDenominator: 1, Minimum: "none",
			Rounding: "cumulative-half-up", Unit: "audio-second",
		},
	}
	raw, err := common.Marshal(cfg)
	require.NoError(t, err)
	t.Setenv("WISCHOICER_REALTIME_ASR_CONFIG", string(raw))
	addr, handler := ASRInternalHandler()
	require.Equal(t, cfg.ListenAddress, addr)
	require.NotNil(t, handler)
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/internal/realtime-asr/sessions?model=" + qaASRModel, http.StatusUnauthorized},
		{"/internal/realtime-asr/receipts/mock-original", http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.RemoteAddr = "127.0.0.1:8899"
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		require.Equal(t, tc.status, w.Code, tc.path)
	}
}

func TestRealtimeASRRecoveryWithSessionsDisabled(t *testing.T) {
	g, _ := seedASRTestGateway(t, 22, "https://127.0.0.1:32101")
	common.BatchUpdateEnabled = true
	t.Setenv("WISCHOICER_REALTIME_ASR_SERVICE_TOKEN", "")
	cfg := asrSettings{
		ListenAddress: "127.0.0.1:32101", BackendPeer: "127.0.0.1", Receipts: true,
		OwnerID: g.Policy.OwnerID, TokenID: g.Policy.TokenID,
		ProductCode: g.Policy.ProductCode, Group: g.Policy.Group, Model: g.Policy.Model,
	}
	raw, err := common.Marshal(cfg)
	require.NoError(t, err)
	t.Setenv("WISCHOICER_REALTIME_ASR_CONFIG", string(raw))
	_, listener := ASRInternalHandler()
	require.Nil(t, listener)
	group := model.ASRGroup{
		GroupRequestID: common.NewRequestId(), OwnerID: cfg.OwnerID, TokenID: cfg.TokenID,
		ProductCode: cfg.ProductCode, OperationID: "recovery-op", RunID: "recovery-run",
		State: "pending", Fence: "recovery-fence", LeaseUntil: 1, Revision: 1,
	}
	require.NoError(t, model.DB.Create(&group).Error)

	closed := make(chan struct{}, 1)
	require.NoError(t, model.DB.Callback().Update().After("gorm:update").Register("test:signal_asr_recovery", func(tx *gorm.DB) {
		if row, ok := tx.Statement.Dest.(*model.ASRGroup); ok && row.ID == group.ID && row.State == "closed" && tx.Error == nil {
			closed <- struct{}{}
		}
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stop := StartASRRecovery(ctx)
	defer stop()
	select {
	case <-closed:
	case <-ctx.Done():
		require.NoError(t, ctx.Err())
	}
	receipt, err := model.GetASRReceipt(ctx, group.OwnerID, group.TokenID, group.ProductCode, group.GroupRequestID)
	require.NoError(t, err)
	require.True(t, receipt.Final)
}

// TestRealtimeASRSessionsActiveForProduct 钉住使用策略 status 接口读取的在线转写入口判定（workspace #332）：
// 配置合法、会话入口打开且入口绑定的产品一致才为真；只开回执读口、别的产品、配置缺失或服务令牌不合法都为假。
func TestRealtimeASRSessionsActiveForProduct(t *testing.T) {
	const token = "WISCHOICER_REALTIME_ASR_SERVICE_TOKEN"
	const config = "WISCHOICER_REALTIME_ASR_CONFIG"
	t.Setenv(token, strings.Repeat("sample", 6))
	valid := asrSettings{
		ListenAddress: "127.0.0.1:32101", BackendPeer: "127.0.0.1", Sessions: true,
		OwnerID: 1, TokenID: 2, ChannelID: 3, ProductCode: "lcqa", Group: "default",
		Model: qaASRModel, UpstreamURL: "wss://127.0.0.1:32102/v1/realtime",
		PriceVersion: "qa", QuotaPerSecond: 110, UnitSamples: 1600,
		Quote: model.ASRQuote{
			Region: "fixture", ProviderMicrosPerSecond: 110, MultiplierPPM: 1_000_000,
			QuotaNumerator: 1_000_000, QuotaDenominator: 1, Minimum: "none",
			Rounding: "cumulative-half-up", Unit: "audio-second",
		},
	}
	raw := func(mutate func(*asrSettings)) string {
		c := valid
		mutate(&c)
		b, err := common.Marshal(c)
		require.NoError(t, err)
		return string(b)
	}

	t.Setenv(config, raw(func(*asrSettings) {}))
	require.True(t, RealtimeASRSessionsActiveForProduct("lcqa"))
	require.False(t, RealtimeASRSessionsActiveForProduct("other"))

	t.Setenv(config, raw(func(c *asrSettings) { c.Sessions, c.Receipts = false, true }))
	require.False(t, RealtimeASRSessionsActiveForProduct("lcqa"), "只开回执读口不算会话入口")

	t.Setenv(config, "")
	require.False(t, RealtimeASRSessionsActiveForProduct("lcqa"))

	t.Setenv(token, "")
	t.Setenv(config, raw(func(*asrSettings) {}))
	require.False(t, RealtimeASRSessionsActiveForProduct("lcqa"), "服务令牌不合法时入口不可用")

	t.Setenv(token, strings.Repeat("sample", 6))
	t.Setenv(config, raw(func(c *asrSettings) { c.ProductCode = "otherp" }))
	require.True(t, RealtimeASRSessionsActiveForProduct("otherp"))
	require.False(t, RealtimeASRSessionsActiveForProduct("lcqa"))
}
