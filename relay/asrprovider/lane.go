package asrprovider

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"github.com/gorilla/websocket"
)

const (
	maxPCMBytes     = sampleRate * 2 * 200 / 1000
	maxMessageBytes = 64 << 10
	writeTimeout    = time.Second
	finishTimeout   = 2 * time.Second

	// 每路只保留最近若干个 item 的语音边界，长会话不无限增长。
	maxSpeechBounds = 64
)

const (
	appendAudio    = "input_audio_buffer.append"
	finish         = "session.finish"
	finished       = "session.finished"
	speechStarted  = "input_audio_buffer.speech_started"
	speechStopped  = "input_audio_buffer.speech_stopped"
	audioCommitted = "input_audio_buffer.committed"
	partialText    = "conversation.item.input_audio_transcription.text"
	finalText      = "conversation.item.input_audio_transcription.completed"
	failedText     = "conversation.item.input_audio_transcription.failed"
)

type vad struct {
	Type string `json:"type"`
}

type sessionUpdate struct {
	Modalities         []string `json:"modalities"`
	AudioFormat        string   `json:"input_audio_format"`
	SampleRate         int      `json:"sample_rate"`
	AudioTranscription struct{} `json:"input_audio_transcription"`
	TurnDetection      vad      `json:"turn_detection"`
}

type clientEvent struct {
	Type    string         `json:"type"`
	EventID string         `json:"event_id"`
	Session *sessionUpdate `json:"session,omitempty"`
	Audio   string         `json:"audio,omitempty"`
}

type sessionState struct {
	ID            string            `json:"id"`
	Model         string            `json:"model"`
	Modalities    []string          `json:"modalities"`
	AudioFormat   string            `json:"input_audio_format"`
	SampleRate    common.RawMessage `json:"sample_rate"`
	TurnDetection vad               `json:"turn_detection"`
}

// 千问可省略默认采样率。显式回显必须为整数 16000，null 也不能作为省略处理。
func (s *sessionState) matchesSampleRate() bool {
	if s.SampleRate == nil {
		return true
	}
	var rate int
	return common.Unmarshal(s.SampleRate, &rate) == nil && rate == sampleRate
}

type upstreamError struct {
	Code string `json:"code"`
	Type string `json:"type"`
}

type serverEvent struct {
	Type         string            `json:"type"`
	Session      *sessionState     `json:"session"`
	ItemID       string            `json:"item_id"`
	AudioStartMS *int64            `json:"audio_start_ms"`
	AudioEndMS   *int64            `json:"audio_end_ms"`
	Error        *upstreamError    `json:"error"`
	Text         *string           `json:"text"`
	Stash        *string           `json:"stash"`
	Transcript   *string           `json:"transcript"`
	Item         common.RawMessage `json:"item"`
	usage        durationUsage
}

// speechBound 是单个 item 的语音区间，单位为该路样本，末点不含。
// 任一端未知时保持 nil，绝不估算补齐。
type speechBound struct {
	start, end *int64
}

type lane struct {
	requestID     string
	sessionID     string
	ws            *websocket.Conn
	reader        chan struct{}
	writer        chan struct{}
	seq           uint64 // 准备阶段或持有 writer 时修改。
	stopping      atomic.Bool
	finishStarted atomic.Bool
	finishWritten bool // 持有 writer 时写入，所有 Lane 操作结束后读取。

	// 以下两项只由持有 reader 的协程修改，按插入顺序淘汰最旧 item。
	speechBounds     map[string]speechBound
	speechBoundOrder []string
	usage            cumulativeUsage // 持有 reader 时写入，所有 Lane 操作结束后读取。

	mu          sync.Mutex
	transport   net.Conn
	unregister  func()
	finishTimer *time.Timer
	done        chan struct{}
	reason      error // 关闭 done 后只读。
}

var _ asrlive.Lane = (*lane)(nil)
var _ asrlive.MeteredLane = (*lane)(nil)

func (l *lane) Send(ctx context.Context, pcm []byte) error {
	if len(pcm) == 0 || len(pcm)%2 != 0 || len(pcm) > maxPCMBytes {
		return errInvalid
	}
	if err := l.acquire(ctx, l.writer); err != nil {
		return err
	}
	defer func() { <-l.writer }()
	return l.write(ctx, clientEvent{Type: appendAudio, Audio: base64.StdEncoding.EncodeToString(pcm)})
}

func (l *lane) Receive(ctx context.Context) (asrlive.Transcript, error) {
	if err := l.acquire(ctx, l.reader); err != nil {
		return asrlive.Transcript{}, err
	}
	defer func() { <-l.reader }()
	if err := l.ws.SetReadDeadline(deadlineOf(ctx)); err != nil {
		return asrlive.Transcript{}, l.failIO(ctx)
	}
	// Gorilla 的读超时不可恢复。取消正在进行的读也直接关流。
	stop := context.AfterFunc(ctx, func() { l.shutdown(ctx.Err()) })
	defer stop()

	for {
		event, err := l.read(ctx)
		if err != nil {
			return asrlive.Transcript{}, err
		}
		switch event.Type {
		case partialText:
			if !validOpaqueID(event.ItemID) || (event.Text == nil && event.Stash == nil) {
				return asrlive.Transcript{}, l.shutdown(errUpstreamProtocol)
			}
			l.usage.observe(event.ItemID)
			var text string
			if event.Text != nil {
				text = *event.Text
			}
			if event.Stash != nil {
				text += *event.Stash
			}
			bound := l.speechBounds[event.ItemID]
			return asrlive.Transcript{ItemID: event.ItemID, Text: text, StartSample: bound.start, EndSample: bound.end}, nil
		case finalText:
			if !validOpaqueID(event.ItemID) || event.Transcript == nil {
				return asrlive.Transcript{}, l.shutdown(errUpstreamProtocol)
			}
			l.usage.final(event.ItemID, event.usage)
			bound := l.speechBounds[event.ItemID]
			return asrlive.Transcript{ItemID: event.ItemID, Text: *event.Transcript, Final: true, StartSample: bound.start, EndSample: bound.end}, nil
		case finished:
			if !l.finishStarted.Load() {
				return asrlive.Transcript{}, l.shutdown(errUpstreamProtocol)
			}
			if event.Error != nil || event.Session != nil && event.Session.ID != "" && event.Session.ID != l.sessionID {
				l.usage.invalid = true
			}
			_ = l.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(100*time.Millisecond))
			return asrlive.Transcript{}, l.shutdown(io.EOF)
		case "session.created", "session.updated":
			return asrlive.Transcript{}, l.shutdown(errUpstreamProtocol)
		case speechStarted, speechStopped:
			if !l.cacheVAD(event) {
				return asrlive.Transcript{}, l.shutdown(errUpstreamProtocol)
			}
			l.usage.observe(event.ItemID)
		case audioCommitted:
			l.usage.observe(event.ItemID)
		case "conversation.item.created":
			l.usage.observeCreatedItem(event.Item)
		case "input_audio_buffer.cleared":
			l.usage.invalid = true
		}
		// 其余非转写事件不改变已缓存的语音边界，音频追加没有逐包确认。
	}
}

// cacheVAD 校验并缓存一条 VAD 边界。毫秒乘采样率前先判上界，溢出按协议错误处理。
func (l *lane) cacheVAD(event serverEvent) bool {
	if !validOpaqueID(event.ItemID) {
		return false
	}
	value := event.AudioStartMS
	if event.Type == speechStarted {
		if value == nil || event.AudioEndMS != nil {
			return false
		}
	} else {
		if value != nil || event.AudioEndMS == nil {
			return false
		}
		value = event.AudioEndMS
	}
	const samplesPerMS = sampleRate / 1000
	if *value < 0 || *value > math.MaxInt64/samplesPerMS {
		return false
	}
	samples := *value * samplesPerMS
	if l.speechBounds == nil {
		l.speechBounds = make(map[string]speechBound)
	}
	bound, exists := l.speechBounds[event.ItemID]
	if event.Type == speechStarted {
		bound.start = &samples
	} else {
		bound.end = &samples
	}
	if bound.start != nil && bound.end != nil && *bound.end < *bound.start {
		return false
	}
	if !exists {
		l.speechBoundOrder = append(l.speechBoundOrder, event.ItemID)
	}
	l.speechBounds[event.ItemID] = bound
	if len(l.speechBoundOrder) > maxSpeechBounds {
		oldest := l.speechBoundOrder[0]
		l.speechBoundOrder = l.speechBoundOrder[1:]
		delete(l.speechBounds, oldest)
	}
	return true
}

// upstreamStatusError 只把上游 HTTP 状态映射为受控码，不透传响应正文。
func upstreamStatusError(status int) error {
	switch status {
	case http.StatusPaymentRequired:
		return errUpstreamPayment
	case http.StatusTooManyRequests:
		return errUpstreamRateLimited
	case http.StatusUnauthorized, http.StatusForbidden:
		return errUpstreamAuth
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return errUpstreamProtocol
	default:
		return errUpstreamUnavailable
	}
}

// upstreamErrorCode 把上游事件错误码归类。任何一类都不代表产品账户欠额。
func upstreamErrorCode(code string) error {
	switch strings.ToLower(code) {
	case "invalid_request_error", "server_vad_error", "invalidparameter", "invalidrequest", "400":
		return errUpstreamProtocol
	case "invalid_api_key", "invalidapikey", "authentication_error", "permission_error", "accessdenied", "unauthorized", "401", "403":
		return errUpstreamAuth
	case "rate_limit_error", "rate_limit_exceeded", "throttling", "throttling_exception", "throttling.ratequota", "throttling.allocationquota", "429":
		return errUpstreamRateLimited
	case "insufficient_quota", "arrears_error", "arrearage", "payment_required", "credits_exhausted", "402":
		return errUpstreamPayment
	default:
		return errUpstreamUnavailable
	}
}

func (l *lane) Finish(ctx context.Context) error {
	l.stopping.Store(true)
	if err := l.acquire(ctx, l.writer); err != nil {
		return l.shutdown(err)
	}
	defer func() { <-l.writer }()
	if l.finishStarted.Swap(true) {
		return nil
	}
	if err := l.write(ctx, clientEvent{Type: finish}); err != nil {
		return l.shutdown(err)
	}
	l.finishWritten = true
	l.mu.Lock()
	if l.reason == nil {
		l.finishTimer = time.AfterFunc(finishTimeout, func() { l.shutdown(errUpstreamUnavailable) })
	}
	l.mu.Unlock()
	return nil
}

func (l *lane) Close() error {
	l.shutdown(errUpstreamUnavailable)
	return nil
}

func (l *lane) write(ctx context.Context, event clientEvent) error {
	l.seq++
	event.EventID = "event_" + strconv.FormatUint(l.seq, 10)
	data, err := common.Marshal(event)
	if err != nil {
		return l.shutdown(errUpstreamProtocol)
	}
	deadline := time.Now().Add(writeTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	if err := l.ws.SetWriteDeadline(deadline); err != nil {
		return l.failIO(ctx)
	}
	stop := context.AfterFunc(ctx, func() { l.shutdown(ctx.Err()) })
	defer stop()
	if err := l.check(ctx); err != nil {
		return err
	}
	if event.Type == appendAudio && l.stopping.Load() {
		return errUpstreamProtocol
	}
	if err := l.ws.WriteMessage(websocket.TextMessage, data); err != nil {
		return l.failIO(ctx)
	}
	// 只有整帧写成功才向引擎报告已写出。后续取消不改变这次结果。
	return nil
}

func (l *lane) read(ctx context.Context) (serverEvent, error) {
	if err := l.check(ctx); err != nil {
		return serverEvent{}, err
	}
	kind, data, err := l.ws.ReadMessage()
	if errors.Is(err, websocket.ErrReadLimit) {
		return serverEvent{}, l.shutdown(errUpstreamProtocol)
	}
	if err != nil {
		return serverEvent{}, l.failIO(ctx)
	}
	var event serverEvent
	if kind != websocket.TextMessage || !utf8.Valid(data) || common.Unmarshal(data, &event) != nil || event.Type == "" {
		return serverEvent{}, l.shutdown(errUpstreamProtocol)
	}
	if err := l.check(ctx); err != nil {
		return serverEvent{}, err
	}
	// 建连确认和收音期间使用同一份错误码白名单，忽略上游私有文案。
	if event.Type == "error" || event.Type == failedText {
		if event.Error == nil {
			return serverEvent{}, l.shutdown(errUpstreamProtocol)
		}
		code := event.Error.Code
		if code == "" {
			code = event.Error.Type
		}
		if !validOpaqueID(code) {
			return serverEvent{}, l.shutdown(errUpstreamProtocol)
		}
		return serverEvent{}, l.shutdown(upstreamErrorCode(code))
	}
	if event.Type == finalText {
		event.usage = readDurationUsage(data)
	}
	return event, nil
}

func (l *lane) acquire(ctx context.Context, slot chan struct{}) error {
	select {
	case <-l.done:
		return l.reason
	case <-ctx.Done():
		return l.check(ctx)
	case slot <- struct{}{}:
		if err := l.check(ctx); err != nil {
			<-slot
			return err
		}
		return nil
	}
}

func deadlineOf(ctx context.Context) time.Time {
	d, _ := ctx.Deadline()
	return d
}

func (l *lane) check(ctx context.Context) error {
	select {
	case <-l.done:
		return l.reason
	default:
		if err := ctx.Err(); err != nil {
			return err
		}
		if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		return nil
	}
}

func (l *lane) failIO(ctx context.Context) error {
	if err := l.check(ctx); err != nil {
		return l.shutdown(err)
	}
	return l.shutdown(errUpstreamUnavailable)
}

// 只保留固定错误码、取消、超时和正常 EOF，不传递上游报文或底层错误。
func (l *lane) shutdown(reason error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.reason != nil {
		return l.reason
	}
	l.reason = reason
	if l.finishTimer != nil {
		l.finishTimer.Stop()
	}
	l.unregister()
	close(l.done)
	if l.transport != nil {
		_ = l.transport.Close()
	}
	return reason
}
