package archtest

import (
	"regexp"
	"slices"
	"sort"
	"strings"
)

// WAC 合规断言的模型与词表。判定与例外清单对账见 wac_rules_test.go。
// 规则范围限于工作区 docs/conventions/api-design.md「合规断言查什么」列出的规则，
// 其余 WAC 规则由评审兜底。引擎不读行为快照，也不读例外清单。
// 与 wischoicer-billing / wischoicer-agent-runtime 的 archtest 同构；new-api 的
// 差异点：路由面从真实 gin engine 提取（SetRouter + registerASR），上游冻结面按
// 来源对照（testdata/upstream-routes.golden.json，上游 06d1b71d），形状提取面向
// gin 的 ShouldBindJSON / c.JSON / common.Api* 写法。

// 形状的种类，也是形状标识的前缀。
const (
	kindRequest  = "request"
	kindResponse = "response"
	kindError    = "error"
)

// wacShape 是一个 JSON 对象的形状。
type wacShape struct {
	// ID 是形状标识：request:provisionRequest、response:envelope、
	// response:map[items,total]。违规项写成「ID.字段」，豁免因此按形状生效，
	// 新结构复用已豁免的字段名不会被一并放行。
	ID     string
	Keys   []string // 顶层 JSON 键
	Fields []string // 含嵌套对象的全部字段名（嵌套段写成 data.xxx）
	// Unresolved 非空表示整个形状无法静态确定，值是 unresolved* 标记之一。
	Unresolved string
	// Opaque 表示形状里有看不到内部的部分：any 字段、外部类型、原始 JSON。
	Opaque bool
	// Via 非空表示形状来源标注：helper 函数名或占位标记的来源。
	Via string
}

func newShape(kind, name string, keys, fields []string) wacShape {
	return wacShape{ID: kind + ":" + name, Keys: keys, Fields: fields}
}

// wacRoute 是一个路由的接口面。
type wacRoute struct {
	Method     string // "POST"；空串表示路由没有声明方法
	Path       string // gin 路径模板，参数写成 :param
	Requests   []wacShape
	Responses  []wacShape // 2xx 写出的响应体
	Errors     []wacShape // 建流前（状态码 >= 400）写出的错误体
	ErrorCodes []string   // 建流前的错误码，每个出现记一次；空串表示无法静态求值
	Query      []string   // query 参数名；空串表示读到的参数名不是字面量
	Statuses   []string   // 建流前写出过的 HTTP 状态码；求不出的记成 unresolvedStatus

	// originHandlers 是该路由挂的 handler 运行时名（守卫与勘察用）。
	originHandlers []string
}

// upstreamPathSet 是上游冻结面（WAC-504）的 method+path 集合。
var upstreamPathSet = map[string]bool{}

// ownFace 判定：不属于上游冻结面的路由就是自有面。v3 口径：与上游来源对照，
// 新路由及归属不明项默认检查。
func (r wacRoute) ownFace() bool {
	return !upstreamPathSet[r.Method+" "+r.Path]
}

// endpointForRules 的写法与 wac-exceptions.json 的 endpoint 字段一致：
// 方法、空格、路径模板。
func (r wacRoute) endpointForRules() string { return r.Method + " " + r.Path }

type wacViolation struct {
	Endpoint string `json:"endpoint"`
	Rule     string `json:"rule"`
	Item     string `json:"item"`
}

// wacException 是 wac-exceptions.json 里的一条例外（api-design.md「例外清单」）。
// 一条只登记一个规则：rules 与 items 会做笛卡尔积对账。
type wacException struct {
	Endpoint string   `json:"endpoint"`
	Rules    []string `json:"rules"`
	Items    []string `json:"items"`
	Reason   string   `json:"reason"`
}

var (
	kebabSegmentRe   = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	camelCaseFieldRe = regexp.MustCompile(`^[a-z][a-zA-Z0-9]*$`)
	errorCodeRe      = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,}$`)
	versionPrefixRe  = regexp.MustCompile(`^v[0-9]+$`)
	ginParamRe       = regexp.MustCompile(`^:([A-Za-z_][A-Za-z0-9_]*)$`)
)

// 无法静态确定的接口面用这些标记占位；标记本身就是违规项，必须显式登记例外。
const (
	unresolvedRequest  = "$request"
	unresolvedResponse = "$response"
	unresolvedQuery    = "$query"
	unresolvedCode     = "$code"
	unresolvedStatus   = "$status"
	unresolvedNested   = "$nested" // 形状里有看不到内部的部分
)

// wacMachineRules 是合规断言覆盖的规则。WAC-205（不新增全局版本前缀）的口径：
// 版本段（/v<N>）只有已存在于上游冻结面时才允许（不「新增」），其余一律违规。
var wacMachineRules = []string{"WAC-201", "WAC-202", "WAC-203", "WAC-205", "WAC-301", "WAC-302", "WAC-401"}

// wac104Verbs 是 WAC-104 动词表（小写）。
var wac104Verbs = []string{"create", "get", "list", "update", "delete", "cancel", "copy", "publish", "verify", "retry"}

// actionVerbs 是机器认得出的动作动词：WAC-104 动词表、它点名不用的同义词，以及一批
// 常见动作词。表里没有的动词由评审核对；要机器多认一个词，在这里补。
var actionVerbs = []string{
	"create", "get", "list", "update", "delete", "cancel", "copy", "publish", "verify", "retry",
	"modify", "edit", "describe", "fetch", "remove", "query",
	"activate", "apply", "approve", "archive", "assign", "confirm", "convert", "deploy", "disable",
	"download", "duplicate", "enable", "execute", "export", "import", "login", "logout", "migrate",
	"notify", "pause", "refresh", "reject", "release", "rename", "reset", "resolve", "restore",
	"resume", "restart", "revoke", "rotate", "run", "send", "start", "stop", "submit", "sync",
	"trigger", "unlock", "upload", "validate",
}

// isVerbSegment 报告路径段是不是一个动作动词：整个段、kebab 复合段的首词（send-email）
// 是一个动词，或者以动词开头接大写字母（listBar、getFoo）。
func isVerbSegment(segment string) bool {
	first, _, _ := strings.Cut(segment, "-")
	if slices.Contains(actionVerbs, strings.ToLower(first)) {
		return true
	}
	for _, verb := range actionVerbs {
		if len(segment) > len(verb) && strings.EqualFold(segment[:len(verb)], verb) {
			if next := segment[len(verb)]; next >= 'A' && next <= 'Z' {
				return true
			}
		}
	}
	return false
}

func pathSegments(path string) []string {
	var segments []string
	for segment := range strings.SplitSeq(path, "/") {
		if segment != "" {
			segments = append(segments, segment)
		}
	}
	return segments
}

// dedupSorted 去重并排序（错误码集合、query 名、状态码列表用）。
func dedupSorted(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// ginParamName 返回 gin 路径参数段的参数名（:id）；不是参数段返回 false。
func ginParamName(segment string) (string, bool) {
	if m := ginParamRe.FindStringSubmatch(segment); m != nil {
		return m[1], true
	}
	return "", false
}
