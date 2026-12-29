package asrlive

import (
	"bytes"
	"encoding/base64"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/gorilla/websocket"
)

const (
	sampleRate          = 16000
	maxFrame            = sampleRate / 5
	maxAhead            = 5 * sampleRate
	invalid             = "INVALID_ARGUMENT"
	unavailable         = "UNAVAILABLE"
	exhausted           = "CREDITS_EXHAUSTED"
	stopped             = "CLIENT_STOPPED"
	upstreamPayment     = "UPSTREAM_PAYMENT_REQUIRED"
	upstreamRateLimited = "UPSTREAM_RATE_LIMITED"
	upstreamAuth        = "UPSTREAM_AUTH_FAILED"
	upstreamProtocol    = "UPSTREAM_PROTOCOL_ERROR"
	upstreamUnavailable = "UPSTREAM_UNAVAILABLE"
	settlementPending   = "SETTLEMENT_PENDING"
	grantExpired        = "GRANT_EXPIRED"
	tokenLimit          = "TOKEN_LIMIT"
	sourceStalled       = "SOURCE_STALLED"
)

var opaqueID = regexp.MustCompile(`^[A-Za-z0-9_:.~-]{1,128}$`)

func publicCode(err error) string {
	switch err.Error() {
	case invalid, tokenLimit, "ACCESS_REVOKED", "CONFLICT", exhausted, settlementPending, grantExpired, sourceStalled,
		upstreamPayment, upstreamRateLimited, upstreamAuth, upstreamProtocol, upstreamUnavailable:
		return err.Error()
	default:
		return unavailable
	}
}

// 供应商侧错误不能解释为产品账户欠费。
func laneFailure(err error) error {
	if err != nil {
		switch code := publicCode(err); code {
		case "ACCESS_REVOKED", upstreamPayment, upstreamRateLimited, upstreamAuth, upstreamProtocol, upstreamUnavailable:
			return errors.New(code)
		}
	}
	return errors.New(upstreamUnavailable)
}

type ref struct {
	Source    string `json:"source"`
	RequestID string `json:"requestId"`
}
type command struct {
	kind, group, source string
	in                  Open
	refs                []ref
	seq, start          int64
	pcm                 []byte
	at                  time.Time
	auth                *permit
}

type object map[string]common.RawMessage

// 解码器允许重复键且结构体匹配忽略大小写。逐个对象检查原始成员数和精确键名。
func (o object) exact(data []byte, keys ...string) bool {
	if len(o) != len(keys) {
		return false
	}
	for _, key := range keys {
		if raw := o[key]; raw == nil || bytes.Equal(raw, []byte("null")) {
			return false
		}
	}
	depth, count := 0, 0
	quoted := false
	for i := 0; i < len(data); i++ {
		b := data[i]
		if quoted {
			if b == '\\' {
				i++
			} else if b == '"' {
				quoted = false
			}
			continue
		}
		switch b {
		case '"':
			quoted = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case ':':
			if depth == 1 {
				count++
			}
		}
	}
	return count == len(keys)
}

func (o object) read(key string, out any) bool { return common.Unmarshal(o[key], out) == nil }

func decode(data []byte) (m command, ok bool) {
	var o object
	if !utf8.Valid(data) || common.Unmarshal(data, &o) != nil || !o.read("type", &m.kind) || !o.read("epoch", &m.in.Epoch) || m.in.Epoch <= 0 {
		return m, false
	}
	switch m.kind {
	case "open":
		in := &m.in
		keys := []string{"type", "operationId", "runId", "epoch", "sources", "model", "format", "sampleRate", "channels"}
		if !o.read("sources", &in.Sources) {
			return m, false
		}
		if len(in.Sources) == 1 && (in.Sources[0] == "host" || in.Sources[0] == "guest") {
			keys = append(keys, "singleReason")
			if !o.read("singleReason", &in.SingleReason) || in.SingleReason != "deviceFault" {
				return m, false
			}
		} else if !slices.Equal(in.Sources, []string{"host", "guest"}) {
			return m, false
		}
		return m, o.exact(data, keys...) && o.read("operationId", &in.OperationID) && opaqueID.MatchString(in.OperationID) &&
			o.read("runId", &in.RunID) && opaqueID.MatchString(in.RunID) && o.read("model", &in.Model) && in.Model == "qwen3-asr-flash-realtime" &&
			o.read("format", &in.Format) && in.Format == "pcm" && o.read("sampleRate", &in.SampleRate) && in.SampleRate == sampleRate && o.read("channels", &in.Channels) && in.Channels == 1
	case "audio":
		var version int
		var b64 string
		if !o.exact(data, "type", "version", "epoch", "source", "seq", "startSample", "audio") ||
			!o.read("version", &version) || version != 1 ||
			!o.read("source", &m.source) || (m.source != "host" && m.source != "guest") ||
			!o.read("seq", &m.seq) || m.seq <= 0 || !o.read("startSample", &m.start) || m.start < 0 ||
			!o.read("audio", &b64) || len(b64) > base64.StdEncoding.EncodedLen(2*maxFrame) || strings.ContainsAny(b64, "\r\n") {
			return m, false
		}
		pcm, err := base64.StdEncoding.Strict().DecodeString(b64)
		m.pcm = pcm
		return m, err == nil && len(pcm) > 0 && len(pcm)%2 == 0 && len(pcm) <= 2*maxFrame
	case "acknowledge", "stop", "renew":
		if !o.read("groupRequestId", &m.group) {
			return m, false
		}
		switch m.kind {
		case "stop":
			return m, o.exact(data, "type", "epoch", "groupRequestId")
		case "renew":
			return m, o.exact(data, "type", "epoch", "groupRequestId", "grantSeq") && o.read("grantSeq", &m.seq) && m.seq > 0
		}
		var refs []common.RawMessage
		if !o.exact(data, "type", "epoch", "groupRequestId", "streams") || !o.read("streams", &refs) || len(refs) < 1 || len(refs) > 2 {
			return m, false
		}
		for _, raw := range refs {
			var item object
			var r ref
			if common.Unmarshal(raw, &item) != nil || !item.exact(raw, "source", "requestId") || !item.read("source", &r.Source) || !item.read("requestId", &r.RequestID) {
				return m, false
			}
			m.refs = append(m.refs, r)
		}
		return m, true
	}
	return m, false
}

type event map[string]any

func (s *session) write(v event) error {
	return s.writeBy(v, time.Time{})
}

func (s *session) writeBy(v event, limit time.Time) error {
	data, err := common.Marshal(v)
	by := time.Now().Add(400 * time.Millisecond)
	if !limit.IsZero() && limit.Before(by) {
		by = limit
	}
	if err != nil || len(data) > 64<<10 || s.ws.SetWriteDeadline(by) != nil ||
		s.ws.WriteMessage(websocket.TextMessage, data) != nil {
		return errors.New(unavailable)
	}
	return nil
}

func (s *session) groupEvent(kind string) event {
	return event{"type": kind, "groupRequestId": s.group, "epoch": s.epoch}
}
