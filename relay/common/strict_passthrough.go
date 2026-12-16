package common

import (
	"fmt"
	"math"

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

// strictPassthroughCapStays 判断透传体里已有的输出上限能否原样保留：数值等价于「1..limit 的整数」
// 或显式的非正数保留，其余写法一律改成 limit——DTO 路径把 null 当未传并注入了上限，
// 原始字节流若原样发出，上游就按未设置处理，上限被绕过。科学计数与带小数的整数写法在数值上
// 没有放宽上限，按等价整数接受；0 / 负数表示客户端明确要求不产生输出（例如缓存预热），
// 改大反而会变成真实生成并计费。
func strictPassthroughCapStays(value ojson.Result, limit int) bool {
	if value.Type != ojson.Number || math.IsNaN(value.Num) {
		return false
	}
	if value.Num <= 0 {
		return true
	}
	return value.Num == math.Trunc(value.Num) && value.Num <= float64(limit)
}

// PatchStrictPassthroughMaxTokens 给受限子 Key 的透传请求体收紧 max_tokens 家族字段：
// 出现的字段只保留「数值等价于 1..limit 的整数」或显式非正数，其余写法一律写成 limit；一个都不存在时按格式的默认键注入，
// 让原始字节流路径与改写 DTO 路径执行同一个输出上限。JSON 不合法时返回错误，不做未改写透传。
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
		if strictPassthroughCapStays(value, limit) {
			continue
		}
		// 该字段有无效写法（null / 字符串 / 小数 / 越界），一律写成可支付的整数上限。
		if err := SetJSONMember(doc, field.parent, field.key, int64(limit)); err != nil {
			return nil, err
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
