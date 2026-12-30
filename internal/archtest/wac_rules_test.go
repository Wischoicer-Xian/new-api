package archtest

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
)

// WAC 合规断言的判定与例外清单对账。模型与词表见 wac_model_test.go。
// 与 wischoicer-billing / wischoicer-agent-runtime 同构；new-api 差异：
// 上游冻结面（WAC-504）不参与断言，WAC-205 按「不新增」口径——版本段只有
// 已存在于上游冻结面时才允许。

// checkWAC 对一组自有面路由跑合规断言，返回去重排序后的违规项。
func checkWAC(routes []wacRoute) []wacViolation {
	found := &violationSet{seen: map[wacViolation]bool{}}
	for _, route := range routes {
		if !route.ownFace() {
			continue
		}
		found.checkPath(route)
		found.checkFieldNames(route)
		found.checkSuccessEnvelope(route)
		found.checkErrorBodies(route)
	}
	sort.Slice(found.items, func(i, j int) bool { return found.items[i].less(found.items[j]) })
	return found.items
}

// violationSet 收集违规项并去重。
type violationSet struct {
	seen  map[wacViolation]bool
	items []wacViolation
}

func (s *violationSet) add(endpoint, rule, item string) {
	v := wacViolation{Endpoint: endpoint, Rule: rule, Item: item}
	if !s.seen[v] {
		s.seen[v] = true
		s.items = append(s.items, v)
	}
}

func (v wacViolation) less(other wacViolation) bool {
	if v.Endpoint != other.Endpoint {
		return v.Endpoint < other.Endpoint
	}
	if v.Rule != other.Rule {
		return v.Rule < other.Rule
	}
	return v.Item < other.Item
}

// checkPath 查 WAC-201（kebab-case 或 :param 段）、WAC-203（动词式末段必须是 POST
// 且在 WAC-104 动词表内）、WAC-202（其余动作由 HTTP 方法表达）与 WAC-205（不新增
// 全局版本前缀：版本段必须已存在于上游冻结面）。
func (s *violationSet) checkPath(route wacRoute) {
	segments := pathSegments(route.Path)
	for i, segment := range segments {
		if _, isParam := ginParamName(segment); isParam {
			continue
		}
		if !kebabSegmentRe.MatchString(segment) {
			s.add(route.endpointForRules(), "WAC-201", segment)
		}
		if versionPrefixRe.MatchString(segment) && !upstreamVersionSegments[segment] {
			s.add(route.endpointForRules(), "WAC-205", segment)
		}
		if i != len(segments)-1 || !isVerbSegment(segment) {
			continue
		}
		switch {
		case route.Method != http.MethodPost:
			s.add(route.endpointForRules(), "WAC-202", segment)
		case !slices.Contains(wac104Verbs, strings.ToLower(strings.SplitN(segment, "-", 2)[0])):
			s.add(route.endpointForRules(), "WAC-203", segment)
		}
	}
}

// checkFieldNames 查 WAC-301：请求、成功响应的字段名、query 参数名与路径参数名
// 都用 camelCase。字段项写成「形状.字段」；嵌套字段是点分路径，按段逐段校验
// （`data.cacheStatus` 只校验 `data` 与 `cacheStatus`），`$` 占位段保持整项报出。
func (s *violationSet) checkFieldNames(route wacRoute) {
	check := func(item, name string) {
		segments := strings.Split(name, ".")
		for _, seg := range segments {
			if strings.HasPrefix(seg, "$") {
				// 占位段（$nested 等）无法静态判定，保持整项 fail-closed。
				s.add(route.endpointForRules(), "WAC-301", item)
				return
			}
		}
		for _, seg := range segments {
			if !camelCaseFieldRe.MatchString(seg) {
				s.add(route.endpointForRules(), "WAC-301", item)
				return
			}
		}
	}
	for _, shape := range route.Requests {
		if shape.Unresolved != "" {
			s.add(route.endpointForRules(), "WAC-301", shape.Unresolved)
			continue
		}
		for _, name := range shape.Fields {
			check(shape.ID+"."+name, name)
		}
		if shape.Opaque {
			s.add(route.endpointForRules(), "WAC-301", shape.ID+"."+unresolvedNested)
		}
	}
	for _, shape := range route.Responses {
		if shape.Unresolved != "" {
			s.add(route.endpointForRules(), "WAC-301", shape.Unresolved)
			continue
		}
		for _, name := range shape.Fields {
			check(shape.ID+"."+name, name)
		}
		if shape.Opaque {
			s.add(route.endpointForRules(), "WAC-301", shape.ID+"."+unresolvedNested)
		}
	}
	for _, name := range route.Query {
		if name == "" {
			s.add(route.endpointForRules(), "WAC-301", unresolvedQuery)
			continue
		}
		check("query:"+name, name)
	}
	for _, segment := range pathSegments(route.Path) {
		if name, isParam := ginParamName(segment); isParam {
			check("path:"+name, name)
		}
	}
}

// checkSuccessEnvelope 查 WAC-302：成功响应不包 success 信封。
func (s *violationSet) checkSuccessEnvelope(route wacRoute) {
	for _, shape := range route.Responses {
		if shape.Unresolved == "" && slices.Contains(shape.Keys, "success") {
			s.add(route.endpointForRules(), "WAC-302", shape.ID+".success")
		}
	}
}

// checkErrorBodies 查 WAC-401：错误码格式，以及错误体只含且必须含 code 与 message
// （details 可选）。
func (s *violationSet) checkErrorBodies(route wacRoute) {
	for _, code := range route.ErrorCodes {
		if code == "" {
			s.add(route.endpointForRules(), "WAC-401", unresolvedCode)
		} else if !errorCodeRe.MatchString(code) {
			s.add(route.endpointForRules(), "WAC-401", code)
		}
	}
	for _, shape := range route.Errors {
		if shape.Unresolved != "" {
			continue // 已由 WAC-301 报成占位标记
		}
		for _, required := range []string{"code", "message"} {
			if !slices.Contains(shape.Keys, required) {
				s.add(route.endpointForRules(), "WAC-401", shape.ID+"."+required)
			}
		}
		for _, key := range shape.Keys {
			if !slices.Contains([]string{"code", "message", "details"}, key) {
				s.add(route.endpointForRules(), "WAC-401", shape.ID+"."+key)
			}
		}
	}
}

// reconcileWACExceptions 返回例外清单与接口面不一致之处，空切片表示一致。
// 四件事都会被报出：没登记的违规、对应不上真实自有路由的条目、已不再违规的条目、
// 豁免了非自有面（上游冻结面）路由的条目。
func reconcileWACExceptions(routes []wacRoute, exceptions []wacException) []string {
	violations := checkWAC(routes)
	ownRoutes := map[string]bool{}
	for _, route := range routes {
		if route.ownFace() {
			ownRoutes[route.endpointForRules()] = true
		}
	}
	covered := map[wacViolation]bool{}
	var problems []string
	for i, exception := range exceptions {
		if !ownRoutes[exception.Endpoint] {
			problems = append(problems, fmt.Sprintf("wac-exceptions.json 第 %d 条：%s 不是自有面真实路由", i+1, exception.Endpoint))
			continue
		}
		if len(exception.Rules) == 0 || len(exception.Items) == 0 {
			problems = append(problems, fmt.Sprintf("wac-exceptions.json 第 %d 条（%s）：rules 与 items 不能为空，豁免粒度是具体违规项，不是整个端点",
				i+1, exception.Endpoint))
			continue
		}
		if strings.TrimSpace(exception.Reason) == "" {
			problems = append(problems, fmt.Sprintf("wac-exceptions.json 第 %d 条（%s）：缺少 reason", i+1, exception.Endpoint))
		}
		for _, rule := range exception.Rules {
			for _, item := range exception.Items {
				v := wacViolation{Endpoint: exception.Endpoint, Rule: rule, Item: item}
				if !slices.Contains(wacMachineRules, rule) {
					problems = append(problems, fmt.Sprintf("wac-exceptions.json 第 %d 条（%s）：%s 不是合规断言覆盖的规则 %v",
						i+1, exception.Endpoint, rule, wacMachineRules))
				} else if !slices.Contains(violations, v) {
					problems = append(problems, fmt.Sprintf("wac-exceptions.json 第 %d 条：%s 的 %s（%s）已不再违规，删除该项",
						i+1, exception.Endpoint, rule, item))
				}
				covered[v] = true
			}
		}
	}
	for _, v := range violations {
		if !covered[v] {
			problems = append(problems, fmt.Sprintf("%s 违反 %s：%s 没有登记在 wac-exceptions.json", v.Endpoint, v.Rule, v.Item))
		}
	}
	sort.Strings(problems)
	return problems
}
