package archtest

// WAC 合规断言主入口：自有面全量断言 + 例外清单对账 + 错误码集合快照 +
// Wischoicer handler 守卫。断言不读任何行为快照基线（快照只锁错误码集合，
// 更新快照不影响这里的结果）。
import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

const (
	exceptionsFile   = "../../wac-exceptions.json"
	errorCodesGolden = "testdata/error-codes.golden.json"

	// pinnedExceptionEntries / pinnedExceptionItems 是接入时的真实条目数与
	// 去重违规项数（RFC v3：登记真实数量，不假设初始为空）。清单只减不增；
	// 收缩时更新这两个数并在 PR 里说明，新增一律禁止。
	pinnedExceptionEntries = 123
	pinnedExceptionItems   = 537
)

// loadOwnFaceShapes 装载上游对照并提取全部自有面路由的形状。
func loadOwnFaceShapes(t *testing.T) (map[string]wacRoute, []string) {
	t.Helper()
	loadUpstreamGolden(t)
	routes := buildEngineFace(t)
	own, _ := splitOwnFace(routes)
	tree := loadRepoTree(t)
	shapes := make(map[string]wacRoute, len(own))
	for _, endpoint := range sortedKeys(own) {
		shapes[endpoint] = tree.extractRouteShapes(own[endpoint]...)
	}
	_, frozen := splitOwnFace(routes)
	return shapes, sortedKeys(frozen)
}

// TestWACOwnFaceCompliance 自有面全量合规断言：每条违规要么被 wac-exceptions.json
// 按项豁免（items 必须仍然违规），要么测试失败。例外对应不上真实路由、已不再
// 违规的条目同样失败。
func TestWACOwnFaceCompliance(t *testing.T) {
	shapes, _ := loadOwnFaceShapes(t)
	var routes []wacRoute
	for _, endpoint := range sortedKeys(shapes) {
		routes = append(routes, shapes[endpoint])
	}
	violations := checkWAC(routes)
	dumpViolationsIfRequested(t, violations)
	exceptions := loadExceptions(t)
	problems := reconcileWACExceptions(routes, exceptions)
	require.Empty(t, problems, "WAC 合规断言与例外清单对账失败")
}

// TestWACExceptionCountsArePinned 例外清单只减不增：条目数与去重违规项数钉在
// 测试里。收缩清单时同步改这里的数字并在 PR 里说明。
func TestWACExceptionCountsArePinned(t *testing.T) {
	exceptions := loadExceptions(t)
	var triples []string
	for _, e := range exceptions {
		for _, rule := range e.Rules {
			for _, item := range e.Items {
				triples = append(triples, e.Endpoint+"|"+rule+"|"+item)
			}
		}
	}
	require.Len(t, exceptions, pinnedExceptionEntries, "wac-exceptions.json 条目数变化：收缩时更新本测试并在 PR 说明；新增默认禁止")
	require.Len(t, dedupSorted(triples), pinnedExceptionItems, "wac-exceptions.json 去重违规项数变化：收缩时更新本测试并在 PR 说明")
}

// TestWACErrorCodesSnapshotAreOnlyAdded 错误码集合快照（WAC-403 只增不改名）：
// 独立于合规断言；删除或改名失败，新增需要更新快照并在 PR 说明。
func TestWACErrorCodesSnapshotAreOnlyAdded(t *testing.T) {
	shapes, _ := loadOwnFaceShapes(t)
	current := collectErrorCodes(shapes)
	golden := loadErrorCodesSnapshot(t)
	drift := errorCodeSnapshotDrift(golden, current.all, len(shapes), current.byEndpoint)
	require.Empty(t, drift, "自有面错误码快照漂移：%v（删除/改名按 WAC-402/502 处理；新增须更新快照并说明）", drift)
}

// loadErrorCodesSnapshot 读取仓内错误码快照 golden。
func loadErrorCodesSnapshot(t *testing.T) errorCodesSnapshot {
	t.Helper()
	raw, err := os.ReadFile(errorCodesGolden)
	require.NoError(t, err, "错误码快照缺失")
	var golden errorCodesSnapshot
	require.NoError(t, common.Unmarshal(raw, &golden))
	return golden
}

// errorCodeSnapshotDrift 对比快照与当前自有面错误码集合，返回漂移描述列表
// （空 = 一致）。纯函数：负例用它对篡改快照断言「必报漂移」。
func errorCodeSnapshotDrift(golden errorCodesSnapshot, currentAll []string, currentRouteCount int, currentByEndpoint map[string][]string) []string {
	goldenSet := map[string]bool{}
	for _, c := range golden.Codes {
		goldenSet[c] = true
	}
	currentSet := map[string]bool{}
	for _, c := range currentAll {
		currentSet[c] = true
	}
	var added, removed []string
	for _, c := range currentAll {
		if !goldenSet[c] {
			added = append(added, c)
		}
	}
	for _, c := range golden.Codes {
		if !currentSet[c] {
			removed = append(removed, c)
		}
	}
	var drift []string
	if len(added) > 0 {
		drift = append(drift, fmt.Sprintf("自有面出现快照没有的错误码（新增须更新快照并说明）: %v", added))
	}
	if len(removed) > 0 {
		drift = append(drift, fmt.Sprintf("快照错误码从自有面消失（删除/改名走 WAC-402/502）: %v", removed))
	}
	if golden.RouteCount != currentRouteCount {
		drift = append(drift, fmt.Sprintf("自有面路由数漂移: 快照 %d vs 当前 %d", golden.RouteCount, currentRouteCount))
	}
	if !maps.EqualFunc(golden.ByEndpoint, currentByEndpoint, slices.Equal) {
		drift = append(drift, "错误码按端点归属漂移")
	}
	return drift
}

// TestWACWischoicerHandlersStayOnOwnFace 守卫（RFC v2 保留，v3 口径收敛）：
// 名字含 Wischoicer 的 controller handler 只能挂自有面（绝不允许藏进上游冻结面）；
// 挂在无 wischoicer 段的路径上时，必须在 legacy-non-wischoicer-paths.json 登记
// （登记只减不增，端点必须仍然存在且 handler 名仍然含 Wischoicer）。
func TestWACWischoicerHandlersStayOnOwnFace(t *testing.T) {
	shapes, _ := loadOwnFaceShapes(t)
	legacy := loadLegacyNonWischoicerPaths(t)
	legacySet := map[string]bool{}
	for _, entry := range legacy {
		legacySet[entry.Endpoint] = true
	}
	for _, endpoint := range sortedKeys(shapes) {
		for _, faceRoute := range shapes[endpoint].originHandlers {
			if !strings.Contains(faceRoute, "Wischoicer") {
				continue
			}
			require.True(t, strings.Contains(strings.ToLower(endpoint), "wischoicer") || legacySet[endpoint],
				"%s 的 handler %s 含 Wischoicer，但路径没有 wischoicer 段：新端点必须带 wischoicer 路径段；存量路径须在 legacy-non-wischoicer-paths.json 登记", endpoint, faceRoute)
		}
	}
	// 登记条目必须仍然成立（端点存在、handler 含 Wischoicer、路径无 wischoicer 段）
	known := map[string]bool{}
	for endpoint := range shapes {
		known[endpoint] = true
	}
	for _, entry := range legacy {
		require.True(t, known[entry.Endpoint], "legacy-non-wischoicer-paths.json：%s 不再是自有面路由，删除该条", entry.Endpoint)
		hasWischoicerPath := strings.Contains(strings.ToLower(entry.Endpoint), "wischoicer")
		require.False(t, hasWischoicerPath, "legacy-non-wischoicer-paths.json：%s 已带 wischoicer 段，删除该条", entry.Endpoint)
		require.True(t, entry.HandlersContainWischoicer(shapes[entry.Endpoint].originHandlers),
			"legacy-non-wischoicer-paths.json：%s 的 handler 已不含 Wischoicer，删除该条", entry.Endpoint)
	}
}

type legacyNonWischoicerEntry struct {
	Endpoint string `json:"endpoint"`
	Handler  string `json:"handler"`
}

func (e legacyNonWischoicerEntry) HandlersContainWischoicer(handlers []string) bool {
	if e.Handler == "" {
		return len(handlers) > 0
	}
	for _, h := range handlers {
		if strings.Contains(h, e.Handler) {
			return true
		}
	}
	return false
}

func loadLegacyNonWischoicerPaths(t *testing.T) []legacyNonWischoicerEntry {
	t.Helper()
	raw, err := os.ReadFile("testdata/legacy-non-wischoicer-paths.json")
	require.NoError(t, err)
	var wrapped struct {
		Note    string                     `json:"note"`
		Entries []legacyNonWischoicerEntry `json:"entries"`
	}
	require.NoError(t, common.Unmarshal(raw, &wrapped))
	require.NotEmpty(t, wrapped.Note)
	return wrapped.Entries
}

func loadExceptions(t *testing.T) []wacException {
	t.Helper()
	raw, err := os.ReadFile(exceptionsFile)
	require.NoError(t, err, "wac-exceptions.json 缺失")
	var exceptions []wacException
	require.NoError(t, common.Unmarshal(raw, &exceptions))
	return exceptions
}

// collectErrorCodes 汇总自有面错误码集合（快照口径）。
func collectErrorCodes(shapes map[string]wacRoute) struct {
	all        []string
	byEndpoint map[string][]string
} {
	all := map[string]bool{}
	byEndpoint := map[string][]string{}
	for endpoint, route := range shapes {
		codes := dedupSorted(route.ErrorCodes)
		if len(codes) == 0 {
			continue
		}
		byEndpoint[endpoint] = codes
		for _, code := range codes {
			all[code] = true
		}
	}
	var flat []string
	for code := range all {
		flat = append(flat, code)
	}
	return struct {
		all        []string
		byEndpoint map[string][]string
	}{all: dedupSorted(flat), byEndpoint: byEndpoint}
}

type errorCodesSnapshot struct {
	Codes      []string            `json:"codes"`
	RouteCount int                 `json:"routeCount"`
	ByEndpoint map[string][]string `json:"byEndpoint"`
	Note       string              `json:"note"`
}

// dumpSurveyArtifacts 本地勘察辅助：生成错误码快照与 legacy 路径登记
// （CI 不设置这些变量）。
func dumpViolationsIfRequested(t *testing.T, violations []wacViolation) {
	t.Helper()
	if out := os.Getenv("WAC_VIOLATIONS_OUT"); out != "" {
		raw, err := common.Marshal(violations)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(out, raw, 0o644))
		t.Logf("violations written: %d", len(violations))
	}
	if out := os.Getenv("WAC_CODES_OUT"); out != "" {
		shapes, _ := loadOwnFaceShapes(t)
		codes := collectErrorCodes(shapes)
		legacy := computeLegacyNonWischoicerPaths(shapes)
		snap := errorCodesSnapshot{
			Codes:      codes.all,
			RouteCount: len(shapes),
			ByEndpoint: codes.byEndpoint,
			Note:       "自有面错误码集合快照（WAC-403 只增不改名）。更新需在 PR 说明：新增须声明来源端点，删除/改名按 WAC-502 弃用。",
		}
		legacyOut := struct {
			Note    string                     `json:"note"`
			Entries []legacyNonWischoicerEntry `json:"entries"`
		}{Note: "RFC v2 守卫的存量登记：Wischoicer 命名的 handler 挂在无 wischoicer 段路径上的接入时存量路由。只减不增；新端点必须带 wischoicer 路径段（AGENTS.md 约定）。", Entries: legacy}
		raw, err := common.Marshal(snap)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(out, raw, 0o644))
		rawLegacy, err := common.Marshal(legacyOut)
		require.NoError(t, err)
		if legacyPath := os.Getenv("WAC_LEGACY_OUT"); legacyPath != "" {
			require.NoError(t, os.WriteFile(legacyPath, rawLegacy, 0o644))
		}
		t.Logf("codes=%d legacyPaths=%d routes=%d", len(codes.all), len(legacy), len(shapes))
	}
}

// computeLegacyNonWischoicerPaths 找出「handler 名含 Wischoicer 但路径无
// wischoicer 段」的自有面路由（v2 守卫的存量登记）。
func computeLegacyNonWischoicerPaths(shapes map[string]wacRoute) []legacyNonWischoicerEntry {
	var entries []legacyNonWischoicerEntry
	for _, endpoint := range sortedKeys(shapes) {
		if strings.Contains(strings.ToLower(endpoint), "wischoicer") {
			continue
		}
		for _, handler := range shapes[endpoint].originHandlers {
			if strings.Contains(handler, "Wischoicer") {
				name := handler
				if idx := strings.LastIndex(name, "/"); idx >= 0 {
					name = name[idx+1:]
				}
				entries = append(entries, legacyNonWischoicerEntry{Endpoint: endpoint, Handler: name})
				break
			}
		}
	}
	return entries
}
