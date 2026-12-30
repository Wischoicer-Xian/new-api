package archtest

// 负例样例（RFC v3 执行面）：用合成路由与合成例外清单钉住断言引擎的行为边界。
// 合规断言不读任何快照基线；更新快照不能让违规消失；例外豁免不了清单之外的新
// 违规；对应不上真实路由或已不再违规的例外条目都失败。
import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func negRoute(method, path string, shapes ...func(*wacRoute)) wacRoute {
	r := wacRoute{Method: method, Path: path}
	for _, fn := range shapes {
		fn(&r)
	}
	return r
}

func withRequest(fields ...string) func(*wacRoute) {
	return func(r *wacRoute) {
		r.Requests = append(r.Requests, wacShape{ID: kindRequest + ":body", Fields: fields})
	}
}

func withResponse(keys ...string) func(*wacRoute) {
	return func(r *wacRoute) {
		r.Responses = append(r.Responses, wacShape{ID: kindResponse + ":body", Keys: keys, Fields: keys})
	}
}

func withErrorBody(status, shapeID string, keys ...string) func(*wacRoute) {
	return func(r *wacRoute) {
		r.Errors = append(r.Errors, wacShape{ID: kindError + ":" + shapeID, Keys: keys, Fields: keys})
		r.Statuses = append(r.Statuses, status)
	}
}

func withErrorCode(code string) func(*wacRoute) {
	return func(r *wacRoute) {
		r.ErrorCodes = append(r.ErrorCodes, code)
	}
}

// TestWACNegativeFlagsViolatingRoute 故意违规的假路由必须被逐条报出：
// snake 路径段、动词末段、snake 字段、success 信封、非法错误码。
func TestWACNegativeFlagsViolatingRoute(t *testing.T) {
	routes := []wacRoute{
		negRoute("POST", "/api/foo/barList", withRequest("user_name"), withResponse("success", "data")),
		negRoute("GET", "/api/foo/listBar"),
		negRoute("POST", "/api/foo/orders", withErrorCode("not_found"),
			withErrorBody("400", "err", "code", "message")),
	}
	violations := checkWAC(routes)
	items := map[string]bool{}
	for _, v := range violations {
		items[v.Rule+" "+v.Item] = true
	}
	require.True(t, items["WAC-201 barList"], "驼峰路径段必须报 WAC-201")
	require.True(t, items["WAC-202 listBar"], "动词段 listBar 的 GET 必须报 WAC-202")
	require.True(t, items["WAC-301 request:body.user_name"], "请求字段 snake_case 必须报 WAC-301")
	require.True(t, items["WAC-302 response:body.success"], "success 信封必须报 WAC-302")
	require.True(t, items["WAC-401 not_found"], "小写错误码必须报 WAC-401")
}

// TestWACNegativeCompliantRoutePasses 干净样例零发现（实施计划 Task 5 的
// 干净样例口径）。
func TestWACNegativeCompliantRoutePasses(t *testing.T) {
	routes := []wacRoute{
		negRoute("POST", "/api/foo/bar-items",
			withRequest("pageSize"),
			withErrorBody("409", "err", "code", "message"),
			withErrorCode("BAR_ITEM_NAME_TAKEN")),
	}
	require.Empty(t, checkWAC(routes))
}

// TestWACNegativeNestedFieldPathsCheckedPerSegment 嵌套字段按路径段逐段校验
// （复审 P0 回归负例）：合规的 camelCase 嵌套字段零发现，嵌套 snake_case 才报出；
// 此前整条点分路径直接匹配 camelCase 正则，所有嵌套字段都被误报。
func TestWACNegativeNestedFieldPathsCheckedPerSegment(t *testing.T) {
	ok := checkWAC([]wacRoute{negRoute("GET", "/api/real/nested-ok",
		withResponse("data", "data.cacheStatus", "data.orderNo", "data.items", "data.items.tag"))})
	require.Empty(t, ok, "合规 camelCase 嵌套字段不得报 WAC-301: %v", ok)

	bad := checkWAC([]wacRoute{negRoute("GET", "/api/real/nested-bad",
		withResponse("data", "data.user_name", "data.items", "data.items.created_by", "data.okField"))})
	var items []string
	for _, v := range bad {
		require.Equal(t, "WAC-301", v.Rule, "合规路径段不得连带报出其他规则")
		items = append(items, v.Item)
	}
	require.ElementsMatch(t, []string{"response:body.data.user_name", "response:body.data.items.created_by"}, items,
		"只报含 snake_case 段的嵌套字段，合法段不报")
}

// TestWACNegativeExceptionMustMatchRealRoute 例外对应不上真实路由必须失败。
func TestWACNegativeExceptionMustMatchRealRoute(t *testing.T) {
	routes := []wacRoute{negRoute("GET", "/api/real/route", withResponse("user_name"))}
	exceptions := []wacException{{
		Endpoint: "GET /api/real/rount", // 拼写错误
		Rules:    []string{"WAC-301"},
		Items:    []string{"response:body.user_name"},
		Reason:   "测试",
	}}
	problems := reconcileWACExceptions(routes, exceptions)
	require.Len(t, problems, 2) // 条目不是真实路由 + 违规未登记
	joined := strings.Join(problems, "\n")
	require.Contains(t, joined, "不是自有面真实路由")
	require.Contains(t, joined, "没有登记在 wac-exceptions.json")
}

// TestWACNegativeExceptionDoesNotCoverNewViolation 获豁免端点上新增清单之外的
// 违规字段仍被报出：豁免按具体违规项生效，不继承到新字段。
func TestWACNegativeExceptionDoesNotCoverNewViolation(t *testing.T) {
	routes := []wacRoute{negRoute("GET", "/api/real/route", withResponse("user_name", "created_by"))}
	exceptions := []wacException{{
		Endpoint: "GET /api/real/route",
		Rules:    []string{"WAC-301"},
		Items:    []string{"response:body.user_name"},
		Reason:   "存量字段",
	}}
	problems := reconcileWACExceptions(routes, exceptions)
	require.Len(t, problems, 1)
	require.Contains(t, problems[0], "created_by")
}

// TestWACNegativeSharedTypeChangeIsReported 共享响应类型新增违规字段会出现在
// 所有引用它的路由上，逐条报出、不被旧例外吸收。
func TestWACNegativeSharedTypeChangeIsReported(t *testing.T) {
	shared := wacShape{ID: kindResponse + ":shared", Keys: []string{"user_name", "created_by"}, Fields: []string{"user_name", "created_by"}}
	routes := []wacRoute{
		negRoute("GET", "/api/real/one", func(r *wacRoute) { r.Responses = append(r.Responses, shared) }),
		negRoute("GET", "/api/real/two", func(r *wacRoute) { r.Responses = append(r.Responses, shared) }),
	}
	exceptions := []wacException{
		{Endpoint: "GET /api/real/one", Rules: []string{"WAC-301"}, Items: []string{"response:shared.user_name"}, Reason: "存量字段"},
		{Endpoint: "GET /api/real/two", Rules: []string{"WAC-301"}, Items: []string{"response:shared.user_name"}, Reason: "存量字段"},
	}
	problems := reconcileWACExceptions(routes, exceptions)
	require.Len(t, problems, 2)
	require.Contains(t, problems[0], "created_by")
	require.Contains(t, problems[1], "created_by")
}

// TestWACNegativeStaleExceptionEntryFails 已不再违规的例外条目必须被要求删除。
func TestWACNegativeStaleExceptionEntryFails(t *testing.T) {
	routes := []wacRoute{negRoute("GET", "/api/real/route", withResponse("userName"))}
	exceptions := []wacException{{
		Endpoint: "GET /api/real/route",
		Rules:    []string{"WAC-301"},
		Items:    []string{"response:body.user_name"}, // 已改成 userName
		Reason:   "已修复",
	}}
	problems := reconcileWACExceptions(routes, exceptions)
	require.Len(t, problems, 1)
	require.Contains(t, problems[0], "已不再违规")
}

// TestWACNegativeExceptionCannotCoverFrozenFace 上游冻结面路由不接受例外登记
// （冻结面本来就不参与断言，登记它只会掩盖对照漂移）。
func TestWACNegativeExceptionCannotCoverFrozenFace(t *testing.T) {
	routes := []wacRoute{negRoute("GET", "/upstream/route", withResponse("user_name"))}
	upstreamPathSet["GET /upstream/route"] = true
	defer delete(upstreamPathSet, "GET /upstream/route")
	exceptions := []wacException{{
		Endpoint: "GET /upstream/route",
		Rules:    []string{"WAC-301"},
		Items:    []string{"response:body.user_name"},
		Reason:   "上游路由",
	}}
	problems := reconcileWACExceptions(routes, exceptions)
	require.Len(t, problems, 1)
	require.Contains(t, problems[0], "不是自有面真实路由")
}

// TestWACNegativeSnapshotTamperDoesNotHideViolations 错误码快照对比器必须对
// 篡改后的快照报漂移：向快照塞入违规码、删掉真实码、改路由数都要被发现——
// 「更新快照不能消除规则违规、也不能伪造绿」（复审要求把恒真断言换成真实
// 篡改路径）。规则违规本身不读快照（合规断言输入只有路由形状与例外清单），
// 由前一个断言独立保证。
func TestWACNegativeSnapshotTamperDoesNotHideViolations(t *testing.T) {
	routes := []wacRoute{negRoute("POST", "/api/real/route", withErrorCode("bad_code"))}
	before := checkWAC(routes)
	after := checkWAC(routes)
	require.Equal(t, before, after, "规则违规不读快照，改快照前后结果一致")
	require.Len(t, after, 1)
	require.Equal(t, "WAC-401", after[0].Rule)
	require.Equal(t, "bad_code", after[0].Item)

	// 真实篡改：以当前仓的快照为底，塞入未知码 + 删掉一个真实码 + 改路由数。
	shapes, _ := loadOwnFaceShapes(t)
	current := collectErrorCodes(shapes)
	golden := loadErrorCodesSnapshot(t)
	tampered := golden
	tampered.Codes = append(append([]string{}, golden.Codes...), "BAD_CODE_NOT_IN_REPO")
	tampered.RouteCount = golden.RouteCount + 7
	var removed string
	for _, c := range golden.Codes {
		if !slices.Contains(current.all, c) {
			continue
		}
		if c != "" {
			removed = c
			break
		}
	}
	require.NotEmpty(t, removed, "快照里应存在可删除的真实错误码")
	filtered := []string{}
	for _, c := range tampered.Codes {
		if c != removed {
			filtered = append(filtered, c)
		}
	}
	tampered.Codes = filtered
	drift := errorCodeSnapshotDrift(tampered, current.all, len(shapes), current.byEndpoint)
	require.NotEmpty(t, drift, "篡改后的快照必须报漂移")
	joined := strings.Join(drift, "\n")
	require.Contains(t, joined, "BAD_CODE_NOT_IN_REPO", "快照里多出的码必须被发现")
	require.Contains(t, joined, removed, "快照里被删的真实码必须被发现")
	require.Contains(t, joined, "路由数", "路由数漂移必须被发现")
	require.Empty(t, errorCodeSnapshotDrift(golden, current.all, len(shapes), current.byEndpoint),
		"未篡改的快照对齐当前仓时必须零漂移")
}

// TestWACNegativeStreamingRoutePreStreamErrorsChecked 流式路由的建流前错误照常
// 按 WAC-401 检查（实施计划 Review Focus 5）。
func TestWACNegativeStreamingRoutePreStreamErrorsChecked(t *testing.T) {
	routes := []wacRoute{negRoute("GET", "/api/real/stream",
		withErrorBody("401", "prestream", "code", "message"),
		func(r *wacRoute) {
			r.Responses = append(r.Responses, wacShape{ID: kindResponse + ":stream", Unresolved: unresolvedResponse})
		},
		withErrorCode("lowercase_code"))}
	violations := checkWAC(routes)
	var rules401 []string
	for _, v := range violations {
		if v.Rule == "WAC-401" {
			rules401 = append(rules401, v.Item)
		}
	}
	require.Contains(t, rules401, "lowercase_code", "建流前的非法错误码照常报出")
	require.NotContains(t, rules401, "error:prestream.code", "建流前的合规错误体不报")
}
