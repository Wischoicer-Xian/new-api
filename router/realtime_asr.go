package router

import (
	"context"
	"net/http"
	"net/netip"
	"os"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// 不从配置反序列化测试拨号器、回环特许或凭证。独立实验价不写入全局模型表。
type asrSettings struct {
	Quote           model.ASRQuote `json:"quote"`
	ListenAddress   string         `json:"listenAddress"`
	BackendPeer     string         `json:"backendPeer"`
	IsolatedNetwork bool           `json:"isolatedNetwork"`
	Sessions        bool           `json:"sessions"`
	Receipts        bool           `json:"receipts"`
	OwnerID         int            `json:"ownerId"`
	TokenID         int            `json:"tokenId"`
	ChannelID       int            `json:"channelId"`
	ProductCode     string         `json:"productCode"`
	Group           string         `json:"group"`
	Model           string         `json:"model"`
	UpstreamURL     string         `json:"upstreamUrl"`
	AllowSingle     bool           `json:"allowSingle"`
	PriceVersion    string         `json:"priceVersion"`
	QuotaPerSecond  int64          `json:"quotaPerSecond"`
	UnitSamples     int64          `json:"unitSamples"`
}

// parseRealtimeASRSettings 严格解析在线转写入口的环境配置（WISCHOICER_REALTIME_ASR_CONFIG）。
// 第二个返回值为 false 表示配置缺失或不合法；本函数不记日志，调用方按自己的场合决定是否记。
func parseRealtimeASRSettings(raw string) (asrSettings, bool) {
	if raw == "" {
		return asrSettings{}, false
	}
	var v asrSettings
	token := os.Getenv("WISCHOICER_REALTIME_ASR_SERVICE_TOKEN")
	if len(raw) > 4096 || common.AssertJSONObjectNoDuplicateKeys([]byte(raw)) != nil ||
		common.UnmarshalStrict([]byte(raw), &v) != nil || !v.valid() || len(token) < 32 || len(token) > 256 {
		return asrSettings{}, false
	}
	return v, true
}

// RealtimeASRSessionsActiveForProduct 报告某产品的在线转写入口是否启用：配置合法、会话入口打开，
// 且入口绑定的产品就是它（只开回执读口不算入口）。供使用策略的执行状态接口读取（workspace #332）；
// 只读配置，不改变入口本身的挂载行为。
func RealtimeASRSessionsActiveForProduct(productCode string) bool {
	v, ok := parseRealtimeASRSettings(os.Getenv("WISCHOICER_REALTIME_ASR_CONFIG"))
	return ok && v.Sessions && v.ProductCode == productCode
}

// ASRInternalHandler 只能挂在单独的内部监听地址，不能注册到对接公网代理的引擎。
// 跨主机或共享网络须先经受信加密通道，再从本机回环接入。
func ASRInternalHandler() (string, http.Handler) {
	raw := os.Getenv("WISCHOICER_REALTIME_ASR_CONFIG")
	if raw == "" {
		return "", nil
	}
	v, ok := parseRealtimeASRSettings(raw)
	if !ok {
		common.SysError(common.LogText("Invalid internal ASR configuration, routes disabled"))
		return "", nil
	}
	if !v.Receipts && !v.Sessions {
		return "", nil
	}
	peer, _ := netip.ParseAddr(v.BackendPeer)
	p := middleware.ASRPolicy{
		DirectPeer: peer, ServiceToken: os.Getenv("WISCHOICER_REALTIME_ASR_SERVICE_TOKEN"),
		OwnerID: v.OwnerID, TokenID: v.TokenID,
		ChannelID: v.ChannelID, ProductCode: v.ProductCode, Group: v.Group,
		Model: v.Model, UpstreamURL: v.UpstreamURL, AllowSingle: v.AllowSingle,
	}
	engine := gin.New()
	_ = engine.SetTrustedProxies(nil)
	engine.RedirectTrailingSlash = false
	engine.Use(middleware.PanicRecover(), middleware.RequestId())
	registerASR(engine, controller.ASRGateway{
		Quote: v.Quote, Policy: p, Sessions: v.Sessions, Receipts: v.Receipts, QuotaPerSecond: v.QuotaPerSecond,
		UnitSamples: v.UnitSamples, PriceVersion: v.PriceVersion,
	})
	return v.ListenAddress, engine
}

func (v asrSettings) valid() bool {
	bind, err := netip.ParseAddrPort(v.ListenAddress)
	peer, peerErr := netip.ParseAddr(v.BackendPeer)
	ip := bind.Addr()
	if err != nil || peerErr != nil || bind.Port() == 0 || ip.Zone() != "" || peer.Zone() != "" ||
		ip.Is4In6() || peer.Is4In6() || ip.Is4() != peer.Is4() {
		return false
	}
	if !(ip.IsLoopback() && peer.IsLoopback() ||
		v.IsolatedNetwork && ip.IsPrivate() && peer.IsPrivate() && ip != peer) {
		return false
	}
	if v.OwnerID <= 0 || v.TokenID <= 0 || v.Group == "" || v.ProductCode == "" || v.Model != "qwen3-asr-flash-realtime" {
		return false
	}
	c := model.ASRConfig{Quote: v.Quote,
		OwnerID: v.OwnerID, TokenID: v.TokenID, ChannelID: v.ChannelID, ProductCode: v.ProductCode,
		Group: v.Group, Model: v.Model, GroupRequestID: "config", PriceVersion: v.PriceVersion,
		QuotaPerSecond: v.QuotaPerSecond, UnitSamples: v.UnitSamples,
	}
	return !v.Sessions || (v.UpstreamURL != "" && c.Valid())
}

func registerASR(r *gin.Engine, g controller.ASRGateway) {
	r.NoRoute(middleware.RealtimeASRNotFound)
	preAuth := middleware.RealtimeASRPreAuthLimit(g.Policy)
	if g.Receipts {
		r.GET("/internal/realtime-asr/receipts/:requestId", middleware.RouteTag("relay"), preAuth, middleware.RealtimeASRAuth(g.Policy, true), middleware.RealtimeASRReceiptLimit(), g.Receipt)
	}
	if g.Sessions {
		r.GET("/internal/realtime-asr/sessions", middleware.RouteTag("relay"), preAuth, middleware.RealtimeASRAuth(g.Policy, false), middleware.RealtimeASRSessionLimit(), g.Session)
	}
}

// 与入口注册分开。停止新建或撤去凭证后也能排清已知账单。
func StartASRRecovery(parent context.Context) func() {
	if os.Getenv("WISCHOICER_REALTIME_ASR_CONFIG") == "" {
		return func() {}
	}
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(0)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				round, finish := context.WithTimeout(ctx, 4*time.Second)
				if err := model.ReapASR(round, 50); err != nil && ctx.Err() == nil {
					common.SysError(common.LogText("ASR receipt recovery pending"))
				}
				if err := model.ProjectASRLogs(round, 50); err != nil && ctx.Err() == nil {
					common.SysError(common.LogText("ASR log publication pending"))
				}
				finish()
				timer.Reset(5 * time.Second)
			}
		}
	}()
	return func() { cancel(); <-done }
}
