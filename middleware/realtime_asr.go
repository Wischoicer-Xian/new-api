package middleware

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// ASRPolicy 由内部入口按已核准的产品托管户及专用渠道注入。
type ASRPolicy struct {
	ServiceToken                           string `json:"-"`
	ProductCode, Group, Model, UpstreamURL string
	OwnerID, TokenID, ChannelID            int
	AllowSingle, AllowLoopback             bool
	DirectPeer                             netip.Addr
}

// ASRAccess 仅供已鉴权的本次请求使用。查单不携带上游地址和密钥。
type ASRAccess struct {
	OwnerID, TokenID, ChannelID    int
	ProductCode, Group, Model, URL string
	APIKey                         string `json:"-"`
	AllowSingle                    bool
}

// 日志即使格式化整个策略或准入结果也只显示内部编号。
func (p ASRPolicy) Format(s fmt.State, _ rune) {
	fmt.Fprintf(s, "ASRPolicy(owner=%d token=%d channel=%d)", p.OwnerID, p.TokenID, p.ChannelID)
}

func (a ASRAccess) Format(s fmt.State, _ rune) {
	fmt.Fprintf(s, "ASRAccess(owner=%d token=%d channel=%d)", a.OwnerID, a.TokenID, a.ChannelID)
}

const (
	asrServiceHeader = "X-Wischoicer-Asr-Service"
	asrLanesHeader   = "X-Wischoicer-Asr-Lanes"
	asrProtocol      = "wischoicer.asr.v1"
	asrModel         = "qwen3-asr-flash-realtime"
)

var (
	errASRUnauthorized = errors.New("UNAUTHORIZED")
	errASRForbidden    = errors.New("FORBIDDEN")
	errASRRateLimited  = errors.New("RATE_LIMITED")
	asrServiceValue    = regexp.MustCompile(`^[!-~]{32,}$`)
	asrBearer          = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
	asrHostLabel       = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	asrProductCode     = regexp.MustCompile(`^[a-z0-9]{1,6}$`)
	asrReceiptNumber   = regexp.MustCompile(`^[A-Za-z0-9_:.~-]{1,128}$`)
)

type asrAccessKey struct{}
type asrBindingKey struct{}

// 复核保留对端、原请求取消信号与授权摘要，避免轮换或换绑后沿用旧连接。
type asrBinding struct {
	peer     netip.Addr
	readOnly bool
	done     <-chan struct{}
	policy   [sha256.Size]byte
	digest   [sha256.Size]byte
}

// 将可在查库前核验的固定策略与库中可能轮换的授权分开绑定。
func (p ASRPolicy) fingerprint(peer netip.Addr) [sha256.Size]byte {
	h := sha256.New()
	fmt.Fprintf(h, "%d %d %d %t %t %q %q %q %q %q %q %q",
		p.OwnerID, p.TokenID, p.ChannelID, p.AllowSingle, p.AllowLoopback, p.DirectPeer.String(), peer.String(),
		p.ProductCode, p.Group, p.Model, p.UpstreamURL, p.ServiceToken)
	return [sha256.Size]byte(h.Sum(nil))
}

// CurrentASR 未经本中间件准入时返回零值。
func CurrentASR(c *gin.Context) ASRAccess {
	value, _ := c.Get(asrAccessKey{})
	access, _ := value.(ASRAccess)
	return access
}

// RealtimeASRAuth 独立验证服务和原模型调用凭证，不接受通用中转的其他凭证入口。
func RealtimeASRAuth(p ASRPolicy, readOnly bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		r := c.Request
		peer, key, err := p.authenticateRequest(r, readOnly)
		if err != nil {
			rejectASR(c, err)
			return
		}
		if readOnly && !asrReceiptNumber.MatchString(c.Param("requestId")) {
			rejectASR(c, model.ErrASRInvalid)
			return
		}
		binding := asrBinding{peer: peer, readOnly: readOnly, done: r.Context().Done()}
		a, err := p.resolve(r.Context(), &binding, key)
		if err != nil {
			rejectASR(c, err)
			return
		}
		c.Request = r.WithContext(context.WithValue(r.Context(), asrBindingKey{}, binding))
		c.Set(asrAccessKey{}, a)
		common.SetContextKey(c, constant.ContextKeyUserId, a.OwnerID)
		common.SetContextKey(c, constant.ContextKeyTokenId, a.TokenID)
		common.SetContextKey(c, constant.ContextKeyUserGroup, a.Group)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, a.Group)
		common.SetContextKey(c, constant.ContextKeyOriginalModel, a.Model)
		// 服务间请求只使用网关语言，避免错误翻译再触发一次用户查询。
		common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{})
		c.Next()
	}
}

// RealtimeASRNotFound 仅供独立监听器使用，关闭的入口与未知路径返回相同错误。
func RealtimeASRNotFound(c *gin.Context) {
	rejectASR(c, model.ErrASRNotFound)
}

func rejectASR(c *gin.Context, err error) {
	c.Header("Cache-Control", "no-store")
	// 鉴权前拒绝也要从后续日志所见的请求中移除凭证和查询串。
	r := c.Request
	r.Header.Del(asrServiceHeader)
	r.Header.Del("Authorization")
	r.URL.RawQuery, r.URL.ForceQuery = "", false
	r.RequestURI = r.URL.RequestURI()

	status := http.StatusForbidden
	switch err {
	case errASRUnauthorized:
		status = http.StatusUnauthorized
	case model.ErrASRInvalid:
		status = http.StatusBadRequest
	case errASRRateLimited:
		status = http.StatusTooManyRequests
	case model.ErrASRNotFound:
		status = http.StatusNotFound
	case model.ErrASRToken, model.ErrASRRevoked, errASRForbidden:
	default:
		status, err = http.StatusServiceUnavailable, model.ErrASRUnavailable
	}
	code := err.Error()
	if status != http.StatusNotFound {
		logger.LogWarn(c, common.LogText("realtime_asr event=auth_rejected status=%d code=%s", status, code))
	}
	c.AbortWithStatusJSON(status, gin.H{"code": code, "message": i18n.ASRMessage(c, code)})
}

func (p ASRPolicy) requestPeer(r *http.Request) (netip.Addr, bool) {
	// RemoteAddr 来自 TCP 连接。即使 Gin 信任代理也不能用 ClientIP 或转发头替代。
	addr, err := netip.ParseAddrPort(r.RemoteAddr)
	peer := addr.Addr().Unmap()
	return peer, err == nil && addr.Port() != 0 && peer.Zone() == "" && p.permitsPeer(peer, r.TLS)
}

func (p ASRPolicy) authenticateRequest(r *http.Request, readOnly bool) (netip.Addr, string, error) {
	peer, allowed := p.requestPeer(r)
	h := r.Header
	services, auth := h.Values(asrServiceHeader), h.Values("Authorization")
	h.Del(asrServiceHeader)
	h.Del("Authorization")
	if !allowed {
		return peer, "", errASRForbidden
	}
	if len(services) != 1 || services[0] == "" || !wischoicerTokenMatchesAnySlot(services[0], p.ServiceToken, "") {
		return peer, "", errASRUnauthorized
	}
	if len(auth) != 1 {
		return peer, "", errASRUnauthorized
	}
	key, ok := strings.CutPrefix(auth[0], "Bearer ")
	// 只允许一个可选的 sk-。校验时始终比较整个值，不按连字符切出渠道号。
	body := strings.TrimPrefix(key, "sk-")
	if !ok || strings.HasPrefix(body, "sk-") || !asrBearer.MatchString(body) {
		return peer, "", errASRUnauthorized
	}
	if err := validateASRRequest(r, readOnly); err != nil {
		return peer, "", err
	}
	if !readOnly && !p.AllowSingle && h.Get(asrLanesHeader) == "1" {
		return peer, "", errASRForbidden
	}
	return peer, key, nil
}

// validateASRRequest 在移除两种凭证后核对剩余的传输头和协议字段。
func validateASRRequest(r *http.Request, readOnly bool) error {
	if r.Method != http.MethodGet || r.ContentLength != 0 || len(r.TransferEncoding) != 0 || r.URL.User != nil || r.URL.ForceQuery {
		return model.ErrASRInvalid
	}
	h := r.Header
	for name, values := range h {
		switch name {
		case "User-Agent", "Accept", "Accept-Encoding", "Content-Length", "Connection", "Sec-Websocket-Protocol":
		case "Cache-Control":
			if !readOnly || len(values) != 1 || values[0] != "no-cache" {
				return model.ErrASRInvalid
			}
		case "Upgrade", "Sec-Websocket-Version", "Sec-Websocket-Key", asrLanesHeader:
			if readOnly {
				return model.ErrASRInvalid
			}
		default:
			return errASRForbidden
		}
		if len(values) != 1 {
			return model.ErrASRInvalid
		}
	}
	protocol := h.Get("Sec-WebSocket-Protocol")
	if readOnly {
		if !validASRReceiptQuery(r.URL.RawQuery) || (h.Values("Sec-WebSocket-Protocol") != nil && protocol != asrProtocol) {
			return model.ErrASRInvalid
		}
		if conn := h.Get("Connection"); conn != "" && !strings.EqualFold(conn, "close") && !strings.EqualFold(conn, "keep-alive") {
			return model.ErrASRInvalid
		}
		return nil
	}
	if r.URL.RawQuery != "model="+asrModel || protocol != asrProtocol || !strings.EqualFold(h.Get("Connection"), "upgrade") ||
		!strings.EqualFold(h.Get("Upgrade"), "websocket") || h.Get("Sec-WebSocket-Version") != "13" {
		return model.ErrASRInvalid
	}
	challenge := h.Get("Sec-WebSocket-Key")
	if len(challenge) != base64.StdEncoding.EncodedLen(16) {
		return model.ErrASRInvalid
	}
	if decoded, err := base64.StdEncoding.Strict().DecodeString(challenge); err != nil || len(decoded) != 16 {
		return model.ErrASRInvalid
	}
	// 限流和 open 都读取同一份经校验的路数，单路设备故障资格仍由 open 核准。
	if _, present := h[asrLanesHeader]; !present {
		h.Set(asrLanesHeader, "2")
	} else if n := h.Get(asrLanesHeader); n != "1" && n != "2" {
		return model.ErrASRInvalid
	}
	return nil
}

func validASRReceiptQuery(raw string) bool {
	if raw == "" {
		return true
	}
	if strings.Count(raw, "&") != 1 {
		return false
	}
	query, err := url.ParseQuery(raw)
	if err != nil || len(query) != 2 {
		return false
	}
	for _, name := range []string{"cursor", "revision"} {
		// 只接受无符号十进制写法，数值不超过 MaxInt64。
		n, err := strconv.ParseUint(query.Get(name), 10, 63)
		if err != nil || n == 0 {
			return false
		}
	}
	return true
}

func (p ASRPolicy) permitsPeer(peer netip.Addr, state *tls.ConnectionState) bool {
	if p.DirectPeer.IsValid() {
		// 仅供独立监听口。必须核对实际 TCP 对端，不能接受代理声明的来源。
		return peer == p.DirectPeer && (peer.IsPrivate() || peer.IsLoopback())
	}
	if p.AllowLoopback {
		return peer.IsLoopback()
	}
	return peer.IsPrivate() && state != nil && state.HandshakeComplete && state.Version >= tls.VersionTLS12
}

// ASRRoute 每次从主库重新确认原授权，不读取钱包也不以令牌可用余额撤销已有许可。
// Grant 传入握手请求的派生上下文，以便核对原 IP、映射和凭证。独立查库不能代替身份认证。
func ASRRoute(ctx context.Context, p ASRPolicy) (ASRAccess, error) {
	if c, ok := ctx.(*gin.Context); ok {
		if c == nil || c.Request == nil {
			return ASRAccess{}, model.ErrASRRevoked
		}
		ctx = c.Request.Context()
	}
	if ctx == nil || ctx.Err() != nil {
		return ASRAccess{}, model.ErrASRRevoked
	}
	binding, ok := ctx.Value(asrBindingKey{}).(asrBinding)
	if !ok || binding.readOnly || !binding.peer.IsValid() || binding.digest == ([sha256.Size]byte{}) {
		return ASRAccess{}, model.ErrASRRevoked
	}
	fingerprint := p.fingerprint(binding.peer)
	if subtle.ConstantTimeCompare(binding.policy[:], fingerprint[:]) != 1 {
		return ASRAccess{}, model.ErrASRRevoked
	}
	select {
	case <-binding.done:
		return ASRAccess{}, model.ErrASRRevoked
	default:
	}
	a, err := p.resolve(ctx, &binding, "")
	if err == errASRUnauthorized || err == errASRForbidden {
		return ASRAccess{}, model.ErrASRRevoked
	}
	return a, err
}

// resolve 的空 bearer 只用于已经过握手的复核；HTTP 入口在查库前强制校验 Bearer 格式。
func (p ASRPolicy) resolve(ctx context.Context, b *asrBinding, bearer string) (ASRAccess, error) {
	if model.DB == nil || !asrServiceValue.MatchString(p.ServiceToken) || strings.Contains(p.ServiceToken, ",") ||
		p.OwnerID <= 0 || p.TokenID <= 0 || !asrProductCode.MatchString(p.ProductCode) || p.Model != asrModel ||
		p.Group == "" || p.Group == "auto" || !utf8.ValidString(p.Group) || len(p.Group) > 64 || strings.TrimSpace(p.Group) != p.Group {
		return ASRAccess{}, model.ErrASRUnavailable
	}
	if !b.readOnly && (common.RedisEnabled && common.RDB == nil || p.ChannelID <= 0 || p.UpstreamURL == "") {
		return ASRAccess{}, model.ErrASRUnavailable
	}
	// 只按固定编号读数据库，不把任何密钥放进 SQL、缓存或错误文本。
	db := model.DB.Session(&gorm.Session{Context: ctx, Logger: gormlogger.Discard})
	var token model.Token
	err := db.Select("id", "user_id", "key", "status", "expired_time", "hidden", "strict_quota_cap", "group", "allow_ips",
		"model_limits_enabled", "model_limits", "unlimited_quota", "remain_quota").
		Where("strict_quota_cap IS NOT NULL AND model_limits_enabled IS NOT NULL AND unlimited_quota IS NOT NULL").
		Take(&token, p.TokenID).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return ASRAccess{}, model.ErrASRUnavailable
	}
	if err != nil || token.UserId != p.OwnerID || !asrBearer.MatchString(token.Key) ||
		(bearer != "" && !wischoicerTokenMatchesAnySlot(bearer, token.Key, "sk-"+token.Key)) ||
		token.Status != common.TokenStatusEnabled && token.Status != common.TokenStatusExhausted ||
		token.ExpiredTime != -1 && token.ExpiredTime <= common.GetTimestamp() {
		return ASRAccess{}, errASRUnauthorized
	}
	if token.AllowIps != nil && *token.AllowIps != "" && !common.IsIpInCIDRList(net.IP(b.peer.AsSlice()), token.GetIpLimits()) {
		return ASRAccess{}, errASRForbidden
	}
	identity, err := p.managedIdentity(db, &token)
	if err != nil {
		return ASRAccess{}, err
	}
	a := ASRAccess{OwnerID: p.OwnerID, TokenID: p.TokenID, ProductCode: p.ProductCode, Group: p.Group, Model: p.Model}
	if b.readOnly {
		return a, nil
	}
	if !identity.UsesDirectQuota() {
		return ASRAccess{}, model.ErrASRRevoked
	}
	if bearer != "" && (token.Status == common.TokenStatusExhausted || !token.UnlimitedQuota && token.RemainQuota <= 0) {
		return ASRAccess{}, model.ErrASRToken
	}
	channelKey, err := p.channelKey(db)
	if err != nil {
		return ASRAccess{}, err
	}
	if wischoicerTokenMatchesAnySlot(channelKey, p.ServiceToken, token.Key) {
		return ASRAccess{}, model.ErrASRUnavailable
	}
	a.ChannelID, a.URL, a.APIKey, a.AllowSingle = p.ChannelID, p.UpstreamURL, channelKey, p.AllowSingle
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %q", identity.CloudID, token.Key, a.APIKey)
	if bearer != "" {
		b.policy = p.fingerprint(b.peer)
		copy(b.digest[:], h.Sum(nil))
	} else if subtle.ConstantTimeCompare(b.digest[:], h.Sum(nil)) != 1 {
		return ASRAccess{}, model.ErrASRRevoked
	}
	return a, nil
}

func (p ASRPolicy) managedIdentity(db *gorm.DB, token *model.Token) (model.WischoicerIdentity, error) {
	// 与 WischoicerIdentity.Resolve 保持一致。禁止旧映射回退到历史托管组；
	// 查单及续期可接受耗尽状态，因此不能调用会禁用、修改令牌的通用鉴权。
	if !token.Hidden || token.StrictQuotaCap || token.Group != "" || token.ExpiredTime != -1 ||
		wischoicerTokenMatchesAnySlot(p.ServiceToken, token.Key, "sk-"+token.Key) ||
		token.ModelLimitsEnabled && !TokenModelLimitAllows(token.GetModelLimitsMap(), p.Model) {
		return model.WischoicerIdentity{}, model.ErrASRRevoked
	}
	var user model.User
	if err := db.Select("id", "status", "role", "group").Take(&user, p.OwnerID).Error; err != nil {
		return model.WischoicerIdentity{}, asrLookupError(err)
	}
	if user.Status != common.UserStatusEnabled || user.Role != common.RoleCommonUser || user.Group != p.Group || !ratio_setting.ContainsGroupRatio(p.Group) {
		return model.WischoicerIdentity{}, model.ErrASRRevoked
	}
	id, err := model.LookupASRIdentity(db, p.OwnerID, p.TokenID, p.ProductCode)
	if err != nil {
		return model.WischoicerIdentity{}, asrLookupError(err)
	}
	if id.RevokedAt != 0 || id.UserGroup != p.Group {
		return model.WischoicerIdentity{}, model.ErrASRRevoked
	}
	return id, nil
}

func asrLookupError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, model.ErrASRRevoked) {
		return model.ErrASRRevoked
	}
	return model.ErrASRUnavailable
}

func (p ASRPolicy) channelKey(db *gorm.DB) (string, error) {
	// 不走可回退的渠道选择器，也不使用渠道缓存。Go 侧再次做精确比较，避免数据库排序规则放宽匹配。
	var ability model.Ability
	err := db.Select("group", "model", "channel_id", "enabled").Where(map[string]any{
		"group": p.Group, "model": p.Model, "channel_id": p.ChannelID,
	}).Take(&ability).Error
	if err != nil {
		return "", asrLookupError(err)
	}
	if !ability.Enabled || ability.Group != p.Group || ability.Model != p.Model || ability.ChannelId != p.ChannelID {
		return "", model.ErrASRRevoked
	}
	// 直接读取原 JSON，避免 ChannelInfo 的零值把缺字段或 null 误当成单 Key。
	var row struct {
		model.Channel
		RawInfo string `gorm:"column:channel_info"`
	}
	err = db.Model(&model.Channel{}).Select("id", "type", "status", "group", "models", "base_url", "key", "channel_info",
		"model_mapping", "header_override", "param_override", "setting", "settings").Take(&row, p.ChannelID).Error
	if err != nil {
		return "", asrLookupError(err)
	}
	ch := &row.Channel
	if ch.Status != common.ChannelStatusEnabled || !slices.Contains(ch.GetGroups(), p.Group) || !slices.Contains(ch.GetModels(), p.Model) {
		return "", model.ErrASRRevoked
	}
	if !asrBearer.MatchString(ch.Key) || !asrSingleKey(row.RawInfo) || ch.BaseURL == nil || !p.matchesUpstream(*ch.BaseURL) {
		return "", model.ErrASRUnavailable
	}
	switch ch.Type {
	case constant.ChannelTypeAli, constant.ChannelTypeOpenAI:
	case constant.ChannelTypeAdvancedCustom:
		if !p.matchesDedicatedASR(*ch.BaseURL, ch.OtherSettings) {
			return "", model.ErrASRUnavailable
		}
	default:
		return "", model.ErrASRUnavailable
	}
	if ch.Setting != nil && *ch.Setting != "" {
		var setting dto.ChannelSettings
		raw := []byte(*ch.Setting)
		if common.AssertJSONObjectNoDuplicateKeys(raw) != nil || common.UnmarshalStrict(raw, &setting) != nil ||
			setting.TLSInsecureSkipVerify || setting.Proxy != "" || len(setting.RequestPlugins) > 0 || setting.ValidateHTTPTransport() != nil {
			return "", model.ErrASRUnavailable
		}
	}
	for _, override := range []*string{ch.HeaderOverride, ch.ParamOverride} {
		if override != nil && *override != "" && strings.TrimSpace(*override) != "{}" {
			return "", model.ErrASRUnavailable
		}
	}
	if raw := ch.GetModelMapping(); raw != "" {
		var mapping map[string]string
		if common.AssertJSONObjectNoDuplicateKeys([]byte(raw)) != nil || common.Unmarshal([]byte(raw), &mapping) != nil {
			return "", model.ErrASRUnavailable
		}
		if mapped, ok := mapping[p.Model]; ok && mapped != p.Model {
			return "", model.ErrASRRevoked
		}
	}
	return ch.Key, nil
}

// 专属地址只接受已登记的实时转写直通规则。拨号目标和模型始终来自服务端策略，
// 不执行自定义模板，不从渠道配置提取任何鉴权或查询参数。
func (p ASRPolicy) matchesDedicatedASR(base, rawSettings string) bool {
	const suffix = ".cn-beijing.maas.aliyuncs.com"
	host, ok := strings.CutPrefix(strings.TrimSuffix(base, "/"), "https://")
	label, dedicated := strings.CutSuffix(host, suffix)
	if !ok || !dedicated || !asrHostLabel.MatchString(label) || p.Model != asrModel ||
		p.UpstreamURL != "wss://"+host+"/api-ws/v1/realtime" {
		return false
	}
	var settings dto.ChannelOtherSettings
	raw := []byte(rawSettings)
	if common.AssertJSONObjectNoDuplicateKeys(raw) != nil || common.UnmarshalStrict(raw, &settings) != nil ||
		settings.AdvancedCustom == nil || len(settings.AdvancedCustom.Routes) != 1 {
		return false
	}
	r := settings.AdvancedCustom.Routes[0]
	return r.IncomingPath == "/v1/realtime" && r.UpstreamPath == "/api-ws/v1/realtime?model={model}" &&
		(r.Converter == "" || r.Converter == "none") && r.Auth == nil && !r.PassThroughBodyEnabled &&
		(len(r.Models) == 0 || len(r.Models) == 1 && r.Models[0] == p.Model)
}

func asrSingleKey(raw string) bool {
	var info struct {
		model.ChannelInfo
		Multi *bool `json:"is_multi_key"`
	}
	data := []byte(raw)
	if common.AssertJSONObjectNoDuplicateKeys(data) != nil || common.UnmarshalStrict(data, &info) != nil {
		return false
	}
	return info.Multi != nil && !*info.Multi && info.MultiKeySize == 0 && info.MultiKeyMode == "" &&
		info.MultiKeyPollingIndex == 0 && len(info.MultiKeyStatusList) == 0 &&
		len(info.MultiKeyDisabledReason) == 0 && len(info.MultiKeyDisabledTime) == 0
}

func (p ASRPolicy) matchesUpstream(base string) bool {
	raw := p.UpstreamURL
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "wss" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#%\\") ||
		u.String() != raw || strings.HasSuffix(u.Host, ":") || path.Clean(u.Path) != u.Path || !strings.HasSuffix(u.Path, "/v1/realtime") {
		return false
	}
	if u.Port() != "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return false
		}
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		if ip.Is6() != strings.HasPrefix(u.Host, "[") || ip.IsLoopback() != p.AllowLoopback || ip.IsUnspecified() || ip.IsMulticast() {
			return false
		}
	} else {
		host := strings.TrimSuffix(u.Hostname(), ".")
		if p.AllowLoopback || strings.HasPrefix(u.Host, "[") || len(host) > 253 || strings.EqualFold(host, "localhost") {
			return false
		}
		for label := range strings.SplitSeq(host, ".") {
			if !asrHostLabel.MatchString(label) {
				return false
			}
		}
	}
	if base == raw {
		return true
	}
	// 同一地址允许配置完整 WSS URL，或对应的 HTTPS 基址。不能只比主机名或做前缀匹配。
	httpURL := "https" + strings.TrimPrefix(raw, "wss")
	base = strings.TrimSuffix(base, "/")
	return base == httpURL || base+"/v1/realtime" == httpURL || base+"/api-ws/v1/realtime" == httpURL
}
