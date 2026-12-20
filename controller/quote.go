package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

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
	// TokenStrictQuotaCap 与 SubKeyTokenId 只在文本报价里有意义，见 service.QuoteInput。
	TokenStrictQuotaCap bool `json:"token_strict_quota_cap"`
	SubKeyTokenId       int  `json:"sub_key_token_id"`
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
		respondTextQuoteError(c, http.StatusRequestEntityTooLarge, quoteCodeRequestBodyTooLarge,
			fmt.Sprintf("request body too large: text must not exceed %d bytes", service.TextQuoteMaxBytes))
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
		respondTextQuoteError(c, http.StatusRequestEntityTooLarge, quoteCodeRequestBodyTooLarge,
			fmt.Sprintf("request body too large: text must not exceed %d bytes", service.TextQuoteMaxBytes))
		return
	}

	result := service.ComputePreflightQuote(c, req.UserId, service.QuoteInput{
		Model:               req.Model,
		Headers:             req.Headers,
		Text:                text,
		TokenStrictQuotaCap: req.TokenStrictQuotaCap,
		SubKeyTokenId:       req.SubKeyTokenId,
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

func respondTextQuoteError(c *gin.Context, status int, code, message string) {
	common.ApiErrorStatus(c, status, errors.New(message), gin.H{"code": code})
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

// textQuoteBodyLimiter 包在报价请求体外层，只为带 text 成员的请求限制读取量。
//
// 图片报价的 body 镜像可能带 base64 图片，所以请求体整体不设上限：读到顶层 text 成员之前原样放行，
// 行为与 N1 之前一致。读到之后只放行该成员的值的 limit 个字节，超出立刻报错，后面的内容不再读。
//
// 它只认未转义拼写的顶层键 text（大小写不敏感，与 JSON 解码器一致）。别的写法，以及扫描器本身漏掉的
// 情况，由解码之后的精确校验（len(text) > limit → 413）兜底，那里的判定才是权威的。
type textQuoteBodyLimiter struct {
	r     io.Reader
	limit int64

	depth    int                         // 当前 { [ 的嵌套深度
	inString bool                        // 正在 JSON 字符串里
	escaped  bool                        // 字符串里刚读到反斜杠
	strLen   int                         // 顶层字符串已读到的字节数（只记到键长）
	strBuf   [len(textQuoteBodyKey)]byte // 顶层字符串开头的字节，字母按小写记
	keyDone  bool                        // 顶层刚结束一个内容是 text 的字符串，等它后面的冒号
	inText   bool                        // 正在读 text 成员的值
	textRead int64                       // text 成员的值已读到的字节数
	exceeded bool                        // 已超限
}

func (l *textQuoteBodyLimiter) Read(p []byte) (int, error) {
	if l.exceeded {
		return 0, errTextQuoteBodyTooLarge
	}
	n, err := l.r.Read(p)
	for i := 0; i < n; {
		if !l.inString && !l.keyDone && !l.inText {
			// 图片报价的请求体可能很大：没有状态要跟踪时成段跳过，只停在会改变状态的字节上。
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

// feed 吃进一个字节并更新状态，返回 text 成员是否超限。
func (l *textQuoteBodyLimiter) feed(b byte) bool {
	if l.inString {
		if l.inText {
			l.textRead++
			if l.textRead > l.limit {
				return true
			}
		}
		switch {
		case l.escaped:
			l.escaped = false
		case b == '\\':
			l.escaped = true
		case b == '"':
			l.inString = false
			l.keyDone = l.depth == 1 && l.strLen == len(textQuoteBodyKey) && string(l.strBuf[:]) == textQuoteBodyKey
		default:
			if l.depth == 1 && l.strLen < len(textQuoteBodyKey) {
				l.strBuf[l.strLen] = b | 0x20
			}
			if l.strLen <= len(textQuoteBodyKey) {
				l.strLen++
			}
		}
		return false
	}

	if l.keyDone {
		switch b {
		case ' ', '\t', '\r', '\n':
			return false
		case ':':
			l.keyDone, l.inText, l.textRead = false, true, 0
			return false
		}
		l.keyDone = false
	}
	if l.inText {
		// 值在深度 1 上遇到分隔符即结束；容器自己的收尾括号发生在更深的深度上。
		if l.depth == 1 && (b == ',' || b == '}') {
			l.inText = false
		} else if l.textRead > 0 || !isQuoteBodySpace(b) {
			l.textRead++
			if l.textRead > l.limit {
				return true
			}
		}
	}
	switch b {
	case '"':
		l.inString, l.escaped, l.strLen = true, false, 0
	case '{', '[':
		l.depth++
	case '}', ']':
		if l.depth > 0 {
			l.depth--
		}
	}
	return false
}

func isQuoteBodySpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}
