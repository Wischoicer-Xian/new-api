package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

// ─── WIS-460 preflight：发车前额度预检（new-api 层，internal/admin only）───
//
// POST /api/preflight-quote（AdminAuth）：供 wischoicer-user 门面（X-Internal-Service-Token → admin token）
// 在 content-workstation Step2 发车前调用，问「该用户按现行计费规则能否启动一次 image2 生成」。
//
// 纯读（service.ComputePreflightQuote）：复用 ModelPriceHelper 算 required_quota + 只读 funding 判定，
// 绝不 reserve/decrease（记星命门）。本接口不替代运行时 last_error/watchdog/前端显错（记星 P1#5）。
//
// #83 N1：请求体里出现 text 成员即按文本报价（给一次 /v1/chat/completions 调用），契约见
// docs/wischoicer-preflight-quote.md。text 不出现时走原来的图片逻辑，请求解析与响应逐字节不变
// （characterization 见 quote_test.go）。

type preflightQuoteRequest struct {
	UserId int `json:"user_id" binding:"required"`
	// Body 是真实 image2 请求体镜像（/v1/images/generations 或 /edits 的 body）；非空时优先解析它
	// 得 prompt/size/quality，并原样喂 tiered_expr（记星 R2 P1#2：不可截断真实 billing 输入）。
	Body json.RawMessage `json:"body"`
	// Headers 是真实 header 镜像；tiered_expr 的 header()/param() 可能读。
	Headers map[string]string `json:"headers"`
	// 便捷回退：无 body 时用这几个字段构 ImageRequest（model+prompt+size+quality）。
	Model   string `json:"model"`
	Prompt  string `json:"prompt"`
	Size    string `json:"size"`
	Quality string `json:"quality"`

	// Text 是将要发给 /v1/chat/completions 的请求体原文；不出现（或为 null）时按图片报价。
	Text json.RawMessage `json:"text"`
	// TokenStrictQuotaCap 与 SubKeyTokenId 只在文本报价里有意义，见 service.QuoteInput。先用原文接住、
	// 到文本分支再解：类型不对回 400，而图片报价对它们保持 N1 之前的宽容（未知字段被忽略），
	// 不会因为同名异型字段绑定失败。
	TokenStrictQuotaCap json.RawMessage `json:"token_strict_quota_cap"`
	SubKeyTokenId       json.RawMessage `json:"sub_key_token_id"`
}

// 文本报价的错误码是稳定值，CW 按它映射：超限对应「Skill 正文过大」，入参非法对应调用方的缺陷。
const (
	quoteCodeRequestBodyTooLarge = "request_body_too_large"
	quoteCodeInvalidRequest      = "invalid_request"
)

var errTextQuoteBodyTooLarge = errors.New("text quote body too large")

// QuotePreConsume 是预检入口（AdminAuth）。技术失败（reason=internal_error）回 5xx 供门面 fail-open
// 判定；其余（ok / insufficient / model_price_not_configured）回 200 + 契约（阻断决策在 content-workstation）。
// 文本报价另外会回 413（text 超限）与 400（text 入参非法）。
func QuotePreConsume(c *gin.Context) {
	var req preflightQuoteRequest
	// 边读边判断 text 是否超限，不把整个请求体读完再判断。
	var limiter *textQuoteBodyLimiter
	if c.Request.Body != nil {
		limiter = &textQuoteBodyLimiter{r: c.Request.Body, limit: service.TextQuoteMaxBytes}
		c.Request.Body = limiter
	}
	bindErr := c.ShouldBindJSON(&req)
	if limiter != nil && limiter.exceeded {
		respondTextQuoteTooLarge(c)
		return
	}
	if bindErr != nil {
		common.ApiErrorMsg(c, "invalid request: "+bindErr.Error())
		return
	}

	text := textQuotePayload(req.Text)
	if len(text) == 0 {
		result := service.ComputePreflightQuote(c, req.UserId, service.QuoteInput{
			Model:   req.Model,
			Prompt:  req.Prompt,
			Size:    req.Size,
			Quality: req.Quality,
			Body:    req.Body,
			Headers: req.Headers,
		})

		if result.Reason == "internal_error" {
			c.JSON(http.StatusInternalServerError, gin.H{"data": result})
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": result})
		return
	}
	if len(text) > service.TextQuoteMaxBytes {
		respondTextQuoteTooLarge(c)
		return
	}

	switches, switchesErr := parseTextQuoteSwitches(req.TokenStrictQuotaCap, req.SubKeyTokenId)
	if switchesErr != nil {
		respondTextQuoteError(c, http.StatusBadRequest, quoteCodeInvalidRequest, switchesErr.Error())
		return
	}

	result := service.ComputePreflightQuote(c, req.UserId, service.QuoteInput{
		Model:               req.Model,
		Headers:             req.Headers,
		Text:                text,
		TokenStrictQuotaCap: switches.strictCap,
		SubKeyTokenId:       switches.subKeyID,
	})
	switch {
	case result.Reason == service.QuoteReasonInvalidRequest:
		respondTextQuoteError(c, http.StatusBadRequest, quoteCodeInvalidRequest, result.Message)
	case result.Reason == "internal_error":
		c.JSON(http.StatusInternalServerError, gin.H{"data": result})
	default:
		c.JSON(http.StatusOK, gin.H{"data": result})
	}
}

// respondTextQuoteTooLarge 在 text 成员超过上限时回应。流式扫描与解码后的精确校验共用它。
func respondTextQuoteTooLarge(c *gin.Context) {
	respondTextQuoteError(c, http.StatusRequestEntityTooLarge, quoteCodeRequestBodyTooLarge,
		fmt.Sprintf("request body too large: text must not exceed %d bytes", service.TextQuoteMaxBytes))
}

func respondTextQuoteError(c *gin.Context, status int, code, message string) {
	common.ApiErrorStatus(c, status, errors.New(message), gin.H{"code": code})
}

// textQuoteSwitches 是文本报价专用的两个开关。
type textQuoteSwitches struct {
	strictCap bool
	subKeyID  int
}

// parseTextQuoteSwitches 解 token_strict_quota_cap 与 sub_key_token_id：缺省与 null 取默认值，
// 类型不对返回错误。错误码稳定为 invalid_request，调用方按它定位自己的缺陷。
func parseTextQuoteSwitches(strictRaw, subKeyRaw json.RawMessage) (textQuoteSwitches, error) {
	var switches textQuoteSwitches
	if raw := bytes.TrimSpace(strictRaw); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if err := common.Unmarshal(raw, &switches.strictCap); err != nil {
			return switches, errors.New("token_strict_quota_cap 必须是布尔值")
		}
	}
	if raw := bytes.TrimSpace(subKeyRaw); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if err := common.Unmarshal(raw, &switches.subKeyID); err != nil {
			return switches, errors.New("sub_key_token_id 必须是整数")
		}
		if switches.subKeyID < 0 {
			return switches, errors.New("sub_key_token_id 不能为负数")
		}
	}
	return switches, nil
}

// textQuotePayload 报告 text 成员是否出现。缺省与 null 都算没出现：N1 之前这两个写法都被忽略，
// 按图片报价，这里保持一致。
func textQuotePayload(raw json.RawMessage) []byte {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return raw
}

// textQuoteBodyKey 是触发上限的顶层成员名。
const textQuoteBodyKey = "text"

// textQuoteReadChunk 是单次从请求体读入的字节上限。解码器按自己不断增长的缓冲区要数据，不限长的话
// 一次 Read 就能把还没扫描过的内容整块预读进来；扫描器只对看过的字节作数，所以按块喂给它。
const textQuoteReadChunk = 32 << 10

// text 的值的三种形状，决定值到哪里为止。
const (
	textValueLiteral   = iota // 数字、true、false、null：到分隔符或空白为止
	textValueString           // 字符串：到收尾引号为止
	textValueContainer        // 对象或数组：到让深度回到值开始之前的收尾括号为止
)

// textQuoteBodyLimiter 包在报价请求体外层，只为带 text 成员的请求限制读取量。
//
// 图片报价的 body 镜像可能带 base64 图片，所以请求体整体不设上限：读到顶层 text 成员之前原样放行，
// 行为与 N1 之前一致。读到之后只放行该成员的值的 limit 个字节，超出立刻报错，后面的内容不再读。
//
// 它按 JSON 语法走结构：顶层键按解码规则还原（转义与 \uXXXX 都算，键名不分大小写，与解码器一致），
// 值的结束位置按形状定，值前后的空白不计。解码之后的精确校验（len(text) > limit → 413）仍然保留，
// 那里的判定是权威的。
type textQuoteBodyLimiter struct {
	r     io.Reader
	limit int64

	depth       int                             // 当前 { [ 的嵌套深度，顶层对象里面是 1
	expectKey   bool                            // 深度 1 上下一个字符串是键（刚进对象，或刚过逗号）
	inString    bool                            // 正在 JSON 字符串里
	escaped     bool                            // 字符串里刚读到反斜杠
	unicodeLeft int                             // \u 还差的十六进制位数
	unicode     rune                            // \u 已读到的码点
	decodingKey bool                            // 正在解一个顶层键
	keyLen      int                             // 键已解码出的字节数，最多记到键长加一
	keyBuf      [len(textQuoteBodyKey) + 1]byte // 键的开头，字母按小写记
	textPending bool                            // 顶层键解出来是 text，等它后面的冒号

	inText      bool  // 正在读 text 成员的值
	textStarted bool  // 值的第一个字节到了没有
	textKind    int   // 值的形状
	textDepth   int   // 容器值开始前的深度
	textRead    int64 // text 的值已读到的字节数
	exceeded    bool  // 已超限
}

func (l *textQuoteBodyLimiter) Read(p []byte) (int, error) {
	if l.exceeded {
		return 0, errTextQuoteBodyTooLarge
	}
	if len(p) > textQuoteReadChunk {
		p = p[:textQuoteReadChunk]
	}
	if l.inText && l.textStarted {
		// text 的值最多再多读一个字节：够判断超限，不把它后面的内容预读进来。
		if allowance := l.limit - l.textRead + 1; int64(len(p)) > allowance {
			p = p[:allowance]
		}
	}
	n, err := l.r.Read(p)
	for i := 0; i < n; {
		if l.inString {
			if !l.decodingKey && !l.inText && !l.escaped && l.unicodeLeft == 0 {
				// 普通字符串里只有引号与反斜杠会改变状态。刚读过反斜杠、或 \u 转义还差十六进制位时
				// 不跳过字节，逐字节传给 stepString 推进转义状态，免得把转义序列的其余字节跳过、
				// 让后面的收尾引号被当成被转义的引号。
				j := bytes.IndexAny(p[i:n], "\"\\")
				if j < 0 {
					break
				}
				i += j
			}
		} else if !l.inText && l.depth != 1 {
			// 顶层以外只有结构字符会改变状态；图片 body 镜像的嵌套对象与大字段都在这里成段跳过。
			j := bytes.IndexAny(p[i:n], "\"{[]}")
			if j < 0 {
				break
			}
			i += j
		}
		if l.feed(p[i]) {
			l.exceeded = true
			return i + 1, errTextQuoteBodyTooLarge
		}
		i++
	}
	return n, err
}

// Close 原样转给被包住的请求体，保持 io.ReadCloser 的行为。
func (l *textQuoteBodyLimiter) Close() error {
	if closer, ok := l.r.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// feed 吃进一个字节并推进状态，返回 text 成员的值是否超限。
func (l *textQuoteBodyLimiter) feed(b byte) bool {
	if l.inString {
		l.stepString(b)
		if !l.inText {
			return false
		}
		exceeded := l.countTextByte()
		if !l.inString && l.textKind == textValueString {
			l.inText = false // 标量字符串值到收尾引号为止
		}
		return exceeded
	}

	if l.inText {
		switch {
		case !l.textStarted:
			if isQuoteBodySpace(b) {
				return false // 冒号与值之间的空白不属于值
			}
			l.textStarted = true
			switch b {
			case '{', '[':
				l.textKind, l.textDepth = textValueContainer, l.depth
			case '"':
				l.textKind = textValueString
			default:
				l.textKind = textValueLiteral
			}
		case l.textKind == textValueLiteral && (isQuoteBodySpace(b) || b == ',' || b == '}' || b == ']'):
			l.inText = false // 数字、true、false、null 到分隔符或空白为止，分隔符本身不算
		}
	}

	switch b {
	case '"':
		l.inString, l.escaped, l.unicodeLeft = true, false, 0
		l.decodingKey, l.keyLen = l.depth == 1 && l.expectKey, 0
		l.expectKey = false
	case '{':
		l.depth++
		l.expectKey = l.depth == 1
	case '[':
		l.depth++
		l.expectKey = false
	case '}', ']':
		if l.depth > 0 {
			l.depth--
		}
	case ',':
		if l.depth == 1 {
			l.expectKey, l.textPending = true, false
		}
	case ':':
		if l.depth == 1 {
			l.expectKey = false
			if l.textPending {
				l.textPending, l.inText, l.textStarted, l.textRead = false, true, false, 0
				return false // 冒号本身不属于值
			}
		}
	}

	if !l.inText {
		return false
	}
	exceeded := l.countTextByte()
	if l.textKind == textValueContainer && (b == '}' || b == ']') && l.depth == l.textDepth {
		l.inText = false // 容器值的收尾括号让深度回到了值开始之前
	}
	return exceeded
}

// stepString 吃进字符串里的一个字节。只有顶层键需要按解码规则还原，别的字符串只需走完转义。
func (l *textQuoteBodyLimiter) stepString(b byte) {
	if l.unicodeLeft > 0 {
		digit, ok := quoteBodyHexDigit(b)
		if !ok {
			l.emitKeyByte(0) // 非法的 \u 转义：解码器会报错，这里只需保证键匹配不上
			l.unicodeLeft = 0
			return
		}
		l.unicode = l.unicode<<4 | rune(digit)
		l.unicodeLeft--
		if l.unicodeLeft == 0 {
			if l.unicode < utf8.RuneSelf {
				l.emitKeyByte(byte(l.unicode))
			} else {
				l.emitKeyByte(0) // 非 ASCII 不可能是 text
			}
		}
		return
	}
	if l.escaped {
		l.escaped = false
		switch b {
		case 'u':
			l.unicode, l.unicodeLeft = 0, 4
		case 'b':
			l.emitKeyByte('\b')
		case 'f':
			l.emitKeyByte('\f')
		case 'n':
			l.emitKeyByte('\n')
		case 'r':
			l.emitKeyByte('\r')
		case 't':
			l.emitKeyByte('\t')
		case '"', '\\', '/':
			l.emitKeyByte(b)
		default:
			l.emitKeyByte(0) // 非法转义
		}
		return
	}
	switch b {
	case '\\':
		l.escaped = true
	case '"':
		l.inString = false
		if l.decodingKey {
			l.decodingKey = false
			l.textPending = l.keyLen == len(textQuoteBodyKey) && string(l.keyBuf[:l.keyLen]) == textQuoteBodyKey
		}
	default:
		l.emitKeyByte(b)
	}
}

func (l *textQuoteBodyLimiter) emitKeyByte(b byte) {
	if !l.decodingKey || l.keyLen >= len(l.keyBuf) {
		return
	}
	l.keyBuf[l.keyLen] = b | 0x20 // 与解码器一致：键名不分大小写
	l.keyLen++
}

func (l *textQuoteBodyLimiter) countTextByte() bool {
	l.textRead++
	return l.textRead > l.limit
}

func isQuoteBodySpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func quoteBodyHexDigit(b byte) (int, bool) {
	switch {
	case '0' <= b && b <= '9':
		return int(b - '0'), true
	case 'a' <= b && b <= 'f':
		return int(b-'a') + 10, true
	case 'A' <= b && b <= 'F':
		return int(b-'A') + 10, true
	}
	return 0, false
}
