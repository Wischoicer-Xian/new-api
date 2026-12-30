// Package asrprovider 对接已审核的千问实时转写渠道，每个 Lane 使用一条上游连接。
package asrprovider

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/pkg/wsmanager"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/gorilla/websocket"
)

const (
	modelName      = "qwen3-asr-flash-realtime"
	sampleRate     = 16_000
	prepareTimeout = 5 * time.Second
)

var (
	errInvalid             = errors.New("INVALID_ARGUMENT")
	errUpstreamPayment     = errors.New("UPSTREAM_PAYMENT_REQUIRED")
	errUpstreamRateLimited = errors.New("UPSTREAM_RATE_LIMITED")
	errUpstreamAuth        = errors.New("UPSTREAM_AUTH_FAILED")
	errUpstreamProtocol    = errors.New("UPSTREAM_PROTOCOL_ERROR")
	errUpstreamUnavailable = errors.New("UPSTREAM_UNAVAILABLE")
	errRevoked             = errors.New("ACCESS_REVOKED")
)

// Config 由网关提供，URL 必须已按渠道审核。Dialer 仅用于本机 TLS 模拟。
// OnSession 同步保存已确认的上游会话号，调用者须限制其写入时间。
type Config struct {
	URL, APIKey, Model string
	ChannelID          int
	OnSession          func(string) error
	Dialer             *websocket.Dialer
}

// Dial 完成上游配置确认和会话号登记后交出单路连接。
// ctx 约束准备阶段，返回后各 Lane 操作使用自己的上下文。
func Dial(ctx context.Context, cfg Config, source, requestID string) (_ asrlive.Lane, err error) {
	if (source != "host" && source != "guest") || !validOpaqueID(requestID) ||
		cfg.Model != modelName || cfg.ChannelID <= 0 || cfg.OnSession == nil || !visibleASCII(cfg.APIKey) {
		return nil, errInvalid
	}
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Scheme != "wss" || u.Opaque != "" || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || strings.Contains(cfg.URL, "#") || !validHost(u) {
		return nil, errInvalid
	}
	u.RawQuery = url.Values{"model": {cfg.Model}}.Encode()

	var dialer websocket.Dialer
	if cfg.Dialer != nil {
		ip, _ := netip.ParseAddr(u.Hostname())
		if !ip.IsLoopback() || cfg.Dialer.NetDialTLSContext != nil ||
			(cfg.Dialer.NetDial != nil && cfg.Dialer.NetDialContext == nil) {
			return nil, errInvalid
		}
		dialer = *cfg.Dialer
	}
	// 只由此适配器构造鉴权。注入拨号器也不发送代理请求、Cookie 或协议扩展。
	dialer.Proxy = nil
	dialer.Jar = nil
	dialer.Subprotocols = nil
	dialer.EnableCompression = false
	if dialer.TLSClientConfig == nil {
		dialer.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else {
		if dialer.TLSClientConfig.InsecureSkipVerify {
			return nil, errInvalid
		}
		dialer.TLSClientConfig = dialer.TLSClientConfig.Clone()
		dialer.TLSClientConfig.MinVersion = max(dialer.TLSClientConfig.MinVersion, tls.VersionTLS12)
	}

	setup, cancel := context.WithTimeout(ctx, prepareTimeout)
	l := &lane{requestID: requestID, done: make(chan struct{}), reader: make(chan struct{}, 1), writer: make(chan struct{}, 1)}
	l.mu.Lock()
	l.unregister = wsmanager.Register(cfg.ChannelID, wsmanager.KindRealtime, func(string) {
		l.shutdown(errRevoked)
		cancel()
	})
	l.mu.Unlock()
	stopSetup := context.AfterFunc(setup, func() { l.shutdown(setup.Err()) })
	defer func() {
		stopSetup()
		if err != nil {
			err = l.shutdown(err)
		}
		cancel()
	}()

	// 保存 TCP 连接，升级响应尚未到达时也能打断读取。
	netDial := dialer.NetDialContext
	if netDial == nil {
		netDial = (&net.Dialer{}).DialContext
	}
	dialer.NetDialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := netDial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if err := l.check(ctx); err != nil {
			_ = conn.Close()
			return nil, err
		}
		l.transport = conn
		return conn, nil
	}
	if err := l.check(setup); err != nil {
		return nil, err
	}
	headers := http.Header{
		"Authorization": {"Bearer " + cfg.APIKey},
		"User-Agent":    {""},
		"OpenAI-Beta":   {"realtime=v1"},
	}
	ws, resp, err := dialer.DialContext(upstreamContext{setup}, u.String(), headers)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if resp != nil {
			if ctxErr := l.check(setup); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, l.shutdown(upstreamStatusError(resp.StatusCode))
		}
		return nil, l.failIO(setup)
	}
	l.ws = ws
	ws.SetReadLimit(maxMessageBytes)
	// 上游不得擅自启用扩展，尤其是会让帧长与解压后大小分离的压缩扩展。
	if len(resp.Header.Values("Sec-WebSocket-Extensions")) != 0 || ws.Subprotocol() != "" ||
		ws.SetReadDeadline(deadlineOf(setup)) != nil {
		return nil, l.shutdown(errUpstreamProtocol)
	}
	created, err := l.read(setup)
	if err != nil {
		return nil, err
	}
	if created.Type != "session.created" || created.Session == nil || created.Session.Model != cfg.Model ||
		!validOpaqueID(created.Session.ID) || !created.Session.matchesSampleRate() {
		return nil, l.shutdown(errUpstreamProtocol)
	}
	sessionID := created.Session.ID
	l.sessionID = sessionID
	if err := l.write(setup, clientEvent{Type: "session.update", Session: &sessionUpdate{
		Modalities: []string{"text"}, AudioFormat: "pcm", SampleRate: sampleRate,
		TurnDetection: vad{Type: "server_vad"},
	}}); err != nil {
		return nil, err
	}
	updated, err := l.read(setup)
	if err != nil {
		return nil, err
	}
	session := updated.Session
	if updated.Type != "session.updated" || session == nil || session.ID != sessionID || session.Model != cfg.Model ||
		(session.AudioFormat != "pcm" && session.AudioFormat != "pcm16") ||
		!session.matchesSampleRate() || session.TurnDetection.Type != "server_vad" ||
		(session.Modalities != nil && (len(session.Modalities) != 1 || session.Modalities[0] != "text")) {
		return nil, l.shutdown(errUpstreamProtocol)
	}
	if err := l.check(setup); err != nil {
		return nil, err
	}
	if err := cfg.OnSession(sessionID); err != nil {
		return nil, l.failIO(setup)
	}
	if !stopSetup() {
		return nil, l.failIO(setup)
	}
	if err := l.check(setup); err != nil {
		return nil, err
	}
	return l, nil
}

// 只向上游拨号传递截止时间和取消信号，隔离可能记录请求头的 HTTP trace。
type upstreamContext struct{ context.Context }

func (upstreamContext) Value(any) any { return nil }

func validHost(u *url.URL) bool {
	if strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Zone() == "" && ip.Is6() == strings.HasPrefix(u.Host, "[")
	}
	if strings.HasPrefix(u.Host, "[") {
		return false
	}
	host = strings.TrimSuffix(host, ".")
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

func validOpaqueID(s string) bool {
	return len(s) <= 128 && visibleASCII(s)
}

func visibleASCII(s string) bool {
	for i := range len(s) {
		if s[i] <= ' ' || s[i] > '~' {
			return false
		}
	}
	return len(s) != 0
}
