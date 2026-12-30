package common

import (
	"encoding/hex"
	"net/http"
	"strings"
	"unicode"
)

// Wischoicer 业务归因协议（WIS-499 RFC §2）。
//
// content-workstation → wischoicer-ai-gateway → new-api 全链路通过 X-Wischoicer-* 白名单
// header 承载业务归因，new-api 收敛为 logs.other.wischoicer 嵌套对象，并由 new-api 自身
// 补 schema_version 与 billing_stage。本结构对应 other.wischoicer 中除 billing_stage 外
// 的全部字段；billing_stage 由日志记录阶段（同步/异步）注入，不持久化在本结构里。
//
// 纯企业模型下的两个身份头（wischoicer-workspace#28）：
//   - X-Wischoicer-Account-Id 是企业 ID（租户边界，资源归属与数据隔离的单位）。
//   - X-Wischoicer-App-User-Id 是发起操作的登录身份（主账号或成员）。
//
// 主账号自己发起时两者相等，成员发起时不等。effective_account_id 必须是企业 ID：
// ParseWischoicerAttribution 只在企业头非空时给出它；企业头缺失时 AccountID 留空，
// 由 model.ResolveWischoicerAttribution 确认「付费 Key 属主是托管主账号，且其
// cloud_id 就是该 app_user_id」之后才回退为 app_user_id，否则整条归因拒绝落库。
// 成员的登录 ID 在任何情况下都不得被记成企业 ID。
//
// 个人 ws 产品归因（WIS-1080）：企业头缺失时，付费 Key 的属主映射为产品复合键
// p:ws:<id> 且托管令牌、操作人一致时，由 ResolveWischoicerAttribution 确认
// account_id 为登记的个人自然人 16hex，并由服务端派生 product_code=ws；请求头、
// 历史旧记录与上游自报值都不能提供 product_code。
//
// 主账号确认时先归一 X-Wischoicer-App-User-Id 再与 cloud_id 比较（见
// NormalizeWischoicerAppUserID）：回写方是 CW 还是网关不改变判定。
//
// 铁律（RFC §2.3）：聚合主键是 biz_task_id + feature_code；feature/operation 的 code 才是
// 事实源，name 仅为展示快照；禁止记录 prompt / 签名 URL / 图片 URL / 敏感输入。
type WischoicerAttribution struct {
	SchemaVersion int    `json:"schema_version"`
	SourceService string `json:"source_service"`
	// InternalFunction=true 才进入功能计费归因；与 SourceService 联合判定是否归因。
	InternalFunction bool   `json:"internal_function"`
	FeatureCode      string `json:"feature_code"`
	FeatureName      string `json:"feature_name,omitempty"`
	OperationCode    string `json:"operation_code"`
	OperationName    string `json:"operation_name,omitempty"`
	BizTaskID        string `json:"biz_task_id"`
	BizTaskTitle     string `json:"biz_task_title,omitempty"`
	SubTaskID        string `json:"sub_task_id,omitempty"`
	// AccountID 是落库主体 ID（effective_account_id）。取值只有三个来源：
	// X-Wischoicer-Account-Id（企业 ID），或经 ResolveWischoicerAttribution 确认后的
	// 托管映射——旧裸 16hex 主账号回退为 app_user_id（企业 ID），ws 产品复合键落
	// 登记的个人自然人 16hex。空串表示尚未确认，此时 IsAttributed 为 false，不得落库。
	AccountID string `json:"account_id"`
	// AppUserID 是发起操作的登录身份，不是企业 ID。
	AppUserID string `json:"app_user_id"`
	// ProductCode 是归因主体所属产品短码（如 ws），只由服务端从已确认的 ws 托管映射
	// 派生（WIS-1080）；企业头路径恒为空。上游自报值、请求头与历史旧记录都不提供它。
	ProductCode string `json:"product_code,omitempty"`
}

// WischoicerSchemaVersion 当前 other.wischoicer 结构版本。
const WischoicerSchemaVersion = 1

const (
	WischoicerSourceContentWorkstation = "content-workstation"

	// billing_stage 枚举（new-api 生成，不由上游传）。
	WischoicerStageRequest = "request" // 同步 chat / image 消费日志
	WischoicerStageSubmit  = "submit"  // 异步视频首次提交日志
	WischoicerStageSettle  = "settle"  // 异步视频轮询后的差额补扣日志
	WischoicerStageRefund  = "refund"  // 异步视频失败或回退日志
)

// X-Wischoicer-* header 名（RFC §2.1 白名单）。Go 的 http.Header.Get 会做
// canonical 化，这里保持 canonical 形式以匹配。
const (
	HeaderWischoicerSourceService    = "X-Wischoicer-Source-Service"
	HeaderWischoicerInternalFunction = "X-Wischoicer-Internal-Function"
	HeaderWischoicerFeatureCode      = "X-Wischoicer-Feature-Code"
	HeaderWischoicerFeatureName      = "X-Wischoicer-Feature-Name"
	HeaderWischoicerOperationCode    = "X-Wischoicer-Operation-Code"
	HeaderWischoicerOperationName    = "X-Wischoicer-Operation-Name"
	HeaderWischoicerBizTaskID        = "X-Wischoicer-Biz-Task-Id"
	HeaderWischoicerBizTaskTitle     = "X-Wischoicer-Biz-Task-Title"
	HeaderWischoicerSubTaskID        = "X-Wischoicer-Sub-Task-Id"
	HeaderWischoicerAccountID        = "X-Wischoicer-Account-Id"
	HeaderWischoicerAppUserID        = "X-Wischoicer-App-User-Id"
)

// NormalizeWischoicerAppUserID 把登录身份 ID 归一成可与托管 cloud_id 比较的规范写法。
//
// 同一个 Wischoicer 用户 ID 在链路上有两种写法：网关注入的 user_id 与托管身份的
// cloud_id 是 16 位十六进制；content-workstation 用 auth.ParseUserID 把它补零成 UUID
// （后 16 位全为 0）再发成 X-Wischoicer-App-User-Id。规则：
//
//  1. 去掉连字符与大括号，转小写；
//  2. 得到 32 位十六进制且后 16 位全为 0 时，取前 16 位（CW auth.ShortUserID 的逆）；
//  3. 其余输入在第 1 步之后原样返回，不截断。
//
// 后 16 位非 0 的真 UUID、含非十六进制字符的字符串因此永远不会等于一个合法的
// cloud_id（恒为 16 位十六进制），归一不会把别的 ID 折叠到主账号上。
func NormalizeWischoicerAppUserID(id string) string {
	normalized := strings.Map(func(r rune) rune {
		switch r {
		case '-', '{', '}':
			return -1
		}
		return unicode.ToLower(r)
	}, id)
	if len(normalized) != 32 || normalized[16:] != "0000000000000000" {
		return normalized
	}
	if _, err := hex.DecodeString(normalized[:16]); err != nil {
		return normalized
	}
	return normalized[:16]
}

// 已启用的 feature_code（RFC §3.1）。预留枚举也收录，便于未来扩展时不被误判为 uncategorized。
var wischoicerFeatureCodes = map[string]string{
	"reference_copy":       "爆款复刻中心 - 图文爆款复刻",
	"merch_video_clone":    "爆款复刻中心 - 视频爆款复刻",
	"image_creation":       "爆款内容工坊 - 图片创作",
	"copywriting_creation": "爆款内容工坊 - 文案创作",
	"video_creation":       "爆款内容工坊 - 视频创作",
}

// WischoicerFeatureDisplayName 返回 feature_code 对应的 canonical 中文展示名；
// 未知 code 返回空串（调用方应回退到日志快照 feature_name）。
func WischoicerFeatureDisplayName(code string) string {
	return wischoicerFeatureCodes[code]
}

// WischoicerOtherFeatureLabel 归因有效但 feature_code 缺失时面向用户的兜底展示名。
// 用于 analytics 汇总，避免把「缺 feature_code / 内部调用」等技术文案暴露给客户。
const WischoicerOtherFeatureLabel = "其他功能消耗"

// WischoicerIsKnownFeatureCode 判断 feature_code 是否属于已定义枚举（含预留）。
// 不在枚举内（含空串）的 code 在聚合时归入 uncategorized。
func WischoicerIsKnownFeatureCode(code string) bool {
	_, ok := wischoicerFeatureCodes[code]
	return ok
}

// WischoicerIsValidBillingStage 判断 billing_stage 是否合法。
func WischoicerIsValidBillingStage(stage string) bool {
	switch stage {
	case WischoicerStageRequest, WischoicerStageSubmit, WischoicerStageSettle, WischoicerStageRefund:
		return true
	}
	return false
}

// ParseWischoicerAttribution 从请求 header 解析业务归因。
//
// 仅当 SourceService=content-workstation 且 InternalFunction=true，且 RFC §2.1 必填键
// biz_task_id / app_user_id 均非空时返回非 nil；否则返回 nil（普通 API Key 调用、或
// partial rollout 缺键的请求都不进入归因统计）。
//
// AccountID 只取 X-Wischoicer-Account-Id。企业头缺失或全空白时 AccountID 为空串、
// IsAttributed 为 false：纯函数不回退 app_user_id，因为那可能是成员的登录 ID。
// 需要落库的调用方必须改用 model.ResolveWischoicerAttribution，由它在确认付费 Key
// 属主是托管主账号后完成回退。
func ParseWischoicerAttribution(h http.Header) *WischoicerAttribution {
	if h == nil {
		return nil
	}
	source := strings.TrimSpace(h.Get(HeaderWischoicerSourceService))
	if source != WischoicerSourceContentWorkstation {
		return nil
	}
	if !strings.EqualFold(strings.TrimSpace(h.Get(HeaderWischoicerInternalFunction)), "true") {
		return nil
	}
	appUserID := strings.TrimSpace(h.Get(HeaderWischoicerAppUserID))
	bizTaskID := strings.TrimSpace(h.Get(HeaderWischoicerBizTaskID))
	// 必填键卡死：缺 biz_task_id 会把同 feature 脏日志折成空任务；缺 app_user_id 会让
	// 归因失去操作者。二者缺一即不落库、不当有效归因。
	if bizTaskID == "" || appUserID == "" {
		return nil
	}
	return &WischoicerAttribution{
		SchemaVersion:    WischoicerSchemaVersion,
		SourceService:    WischoicerSourceContentWorkstation,
		InternalFunction: true,
		FeatureCode:      strings.TrimSpace(h.Get(HeaderWischoicerFeatureCode)),
		FeatureName:      strings.TrimSpace(h.Get(HeaderWischoicerFeatureName)),
		OperationCode:    strings.TrimSpace(h.Get(HeaderWischoicerOperationCode)),
		OperationName:    strings.TrimSpace(h.Get(HeaderWischoicerOperationName)),
		BizTaskID:        bizTaskID,
		BizTaskTitle:     strings.TrimSpace(h.Get(HeaderWischoicerBizTaskTitle)),
		SubTaskID:        strings.TrimSpace(h.Get(HeaderWischoicerSubTaskID)),
		AccountID:        strings.TrimSpace(h.Get(HeaderWischoicerAccountID)),
		AppUserID:        appUserID,
	}
}

// IsAttributed 该归因是否进入功能计费统计（source_service=content-workstation &&
// internal_function），且落库主体 ID 已经确定。AccountID 为空表示主体归属尚未确认
// （企业头缺失且付费 Key 属主未通过确认），这种归因不得落库。这里作为防御性断言
// 供日志、快照与聚合层复用。
func (a *WischoicerAttribution) IsAttributed() bool {
	return a != nil && a.SourceService == WischoicerSourceContentWorkstation && a.InternalFunction && a.AccountID != ""
}

// IsKnownFeature 归因的 feature_code 是否属于已定义枚举。false 表示该条日志应归入 uncategorized。
func (a *WischoicerAttribution) IsKnownFeature() bool {
	return a != nil && WischoicerIsKnownFeatureCode(a.FeatureCode)
}

// WischoicerAttributionFromMap 从已落库的 other.wischoicer 嵌套对象反解析归因。
// 供聚合查询层从 logs.other 读回归因用；与 ToOtherMap 互逆。无 source/internal 标记、
// 或缺 RFC §2.1 必填键 biz_task_id / app_user_id 时返回 nil（剔除 partial rollout 脏数据，
// 避免空 biz_task_id 把同 feature 折成空任务）。
func WischoicerAttributionFromMap(m map[string]interface{}) *WischoicerAttribution {
	if m == nil {
		return nil
	}
	getStr := func(k string) string {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok {
				return s
			}
		}
		return ""
	}
	a := &WischoicerAttribution{
		SchemaVersion: WischoicerSchemaVersion,
		SourceService: getStr("source_service"),
		FeatureCode:   getStr("feature_code"),
		FeatureName:   getStr("feature_name"),
		OperationCode: getStr("operation_code"),
		OperationName: getStr("operation_name"),
		BizTaskID:     getStr("biz_task_id"),
		BizTaskTitle:  getStr("biz_task_title"),
		SubTaskID:     getStr("sub_task_id"),
		AccountID:     getStr("account_id"),
		AppUserID:     getStr("app_user_id"),
		ProductCode:   getStr("product_code"),
	}
	if v, ok := m["internal_function"].(bool); ok {
		a.InternalFunction = v
	}
	if a.SourceService != WischoicerSourceContentWorkstation || !a.InternalFunction {
		return nil
	}
	// 必填键防御性二次校验：与 ParseWischoicerAttribution 对称，剔除历史脏数据。
	if a.BizTaskID == "" || a.AppUserID == "" {
		return nil
	}
	return a
}

// WischoicerMapString 读 other.wischoicer 里的字符串字段（request_id / upstream_request_id
// 等快照复用字段），不存在或非字符串时返回空串。
func WischoicerMapString(m map[string]interface{}, key string) string {
	if m == nil {
		return ""
	}
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

// billingStage 由日志记录阶段传入（request/submit/settle/refund），可为空。
// 调用方负责把它放进 other["wischoicer"]。
func (a *WischoicerAttribution) ToOtherMap(billingStage string) map[string]interface{} {
	if a == nil {
		return nil
	}
	m := map[string]interface{}{
		"schema_version":    a.SchemaVersion,
		"source_service":    a.SourceService,
		"internal_function": a.InternalFunction,
		"feature_code":      a.FeatureCode,
		"operation_code":    a.OperationCode,
		"biz_task_id":       a.BizTaskID,
		"account_id":        a.AccountID,
		"app_user_id":       a.AppUserID,
	}
	if a.FeatureName != "" {
		m["feature_name"] = a.FeatureName
	}
	if a.OperationName != "" {
		m["operation_name"] = a.OperationName
	}
	if a.BizTaskTitle != "" {
		m["biz_task_title"] = a.BizTaskTitle
	}
	if a.SubTaskID != "" {
		m["sub_task_id"] = a.SubTaskID
	}
	// product_code 是 WIS-1080 新增可选字段：仅个人 ws 归因有值，企业归因省略，
	// 保持 schema v1 与旧记录可读（读取方未命中时按企业口径处理）。
	if a.ProductCode != "" {
		m["product_code"] = a.ProductCode
	}
	if WischoicerIsValidBillingStage(billingStage) {
		m["billing_stage"] = billingStage
	}
	return m
}
