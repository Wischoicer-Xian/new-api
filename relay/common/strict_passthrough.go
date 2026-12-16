package common

import (
	"fmt"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
)

type strictPassthroughField struct {
	parent, key string
}

func (f strictPassthroughField) path() string {
	if f.parent == "" {
		return ojson.Escape(f.key)
	}
	return f.parent + "." + ojson.Escape(f.key)
}

// PatchStrictPassthroughMaxTokens 给受限子 Key 的透传请求体收紧 max_tokens 家族字段：
// 每个出现的字段只往收紧方向改；一个都不存在时按格式的默认键注入，让原始字节流路径
// 与改写 DTO 路径执行同一个输出上限。JSON 不合法时返回错误，不做未改写透传。
func PatchStrictPassthroughMaxTokens(jsonData []byte, format types.RelayFormat, limit int, useMaxCompletionTokens bool) ([]byte, error) {
	if limit <= 0 || len(jsonData) == 0 {
		return jsonData, nil
	}
	var fields []strictPassthroughField
	switch format {
	case types.RelayFormatOpenAI:
		fields = []strictPassthroughField{{"", "max_tokens"}, {"", "max_completion_tokens"}}
		if useMaxCompletionTokens {
			fields = []strictPassthroughField{{"", "max_completion_tokens"}, {"", "max_tokens"}}
		}
	case types.RelayFormatClaude:
		fields = []strictPassthroughField{{"", "max_tokens"}, {"", "max_tokens_to_sample"}}
	case types.RelayFormatGemini:
		fields = []strictPassthroughField{{"generationConfig", "maxOutputTokens"}, {"generation_config", "max_output_tokens"}}
	case types.RelayFormatOpenAIResponses:
		fields = []strictPassthroughField{{"", "max_output_tokens"}}
	default:
		return nil, fmt.Errorf("strict passthrough body patch does not support format %s", format)
	}
	if !ojson.ValidBytes(jsonData) {
		common.SysError(common.LogText("PatchStrictPassthroughMaxTokens invalid JSON"))
		return nil, fmt.Errorf("strict passthrough body is not valid JSON")
	}
	doc := ojson.NewDoc(jsonData)
	present := false
	for _, field := range fields {
		value := doc.Get(field.path())
		if !value.Exists() {
			continue
		}
		present = true
		if value.Int() > int64(limit) {
			if err := SetJSONMember(doc, field.parent, field.key, int64(limit)); err != nil {
				return nil, err
			}
		}
	}
	if !present {
		defaultField := fields[0]
		if err := SetJSONMember(doc, defaultField.parent, defaultField.key, int64(limit)); err != nil {
			return nil, err
		}
	}
	return doc.Bytes(), nil
}
