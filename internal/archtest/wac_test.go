package archtest

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

// TestWACDumpOwnFaceSurvey 是一次性勘察入口（本地生成例外清单与快照用，
// 平时不运行；用 -run TestWACDumpOwnFaceSurvey 且设 WAC_SURVEY_OUT 才生效）。
func TestWACDumpOwnFaceSurvey(t *testing.T) {
	out := os.Getenv("WAC_SURVEY_OUT")
	if out == "" {
		t.Skip("set WAC_SURVEY_OUT to run the survey dump")
	}
	loadUpstreamGolden(t)
	tree := loadRepoTree(t)
	routes := buildEngineFace(t)
	own, frozen := splitOwnFace(routes)
	type routeDump struct {
		Endpoint string   `json:"endpoint"`
		Handlers []string `json:"handlers"`
		Face     wacRoute `json:"face"`
	}
	dump := struct {
		Own    int         `json:"own"`
		Frozen int         `json:"frozen"`
		Routes []routeDump `json:"routes"`
	}{Own: len(own), Frozen: len(frozen)}
	for _, endpoint := range sortedKeys(own) {
		handlers := own[endpoint]
		var names []string
		for _, h := range handlers {
			names = append(names, h.Handler)
		}
		dump.Routes = append(dump.Routes, routeDump{
			Endpoint: endpoint, Handlers: names, Face: tree.extractRouteShapes(handlers...),
		})
	}
	raw, err := common.Marshal(dump)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(out, raw, 0o644))
	t.Logf("survey written: own=%d frozen=%d", len(own), len(frozen))
}

// TestWACOwnFaceResolvesHandlers 保证自有面每条路由都能定位 handler：
// 定位不到就是提取盲区，必须显式处理，不允许静默跳过。
func TestWACOwnFaceResolvesHandlers(t *testing.T) {
	loadUpstreamGolden(t)
	tree := loadRepoTree(t)
	routes := buildEngineFace(t)
	own, frozen := splitOwnFace(routes)
	require.NotEmpty(t, own, "own face must not be empty")
	require.NotEmpty(t, frozen, "upstream frozen face must not be empty")
	for _, endpoint := range sortedKeys(own) {
		for _, r := range own[endpoint] {
			_, ok := tree.resolveHandlerName(r.Handler)
			require.True(t, ok, "handler 无法定位: %s -> %s", endpoint, r.Handler)
		}
	}
}

// TestWACConditionalGatesAreForced 守卫：router 源码里的每个 Wischoicer 条件挂载
// 都必须在 forceWischoicerConditionals 里打开，条件分支不允许静默缺席。
// 新增条件挂载时，这里失败并提示把新开关加进强制清单。
func TestWACConditionalGatesAreForced(t *testing.T) {
	entries, err := os.ReadDir(filepathJoin("..", "..", "router"))
	require.NoError(t, err)
	forced := map[string]bool{
		"WischoicerSubscriptionGrantEnabled": true,
		"LegacySsoPatDisabled":               true,
		"WischoicerSsoEnabled":               true,
		"WischoicerWalletRechargeEnabled":    true,
		"WischoicerUnifiedRechargeEnabled":   true,
		"WischoicerLegacyOrderRoutesEnabled": true,
		"WischoicerBillingInternalEnabled":   true,
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(filepathJoin("..", "..", "router", entry.Name()))
		require.NoError(t, err)
		for _, m := range conditionalGateRe.FindAllStringSubmatch(string(raw), -1) {
			flag := strings.TrimPrefix(m[1], "common.")
			if strings.Contains(flag, "Wischoicer") || strings.Contains(flag, "LegacySso") {
				require.True(t, forced[flag], "router/%s 的条件开关 %s 没有加入 archtest 的强制清单", entry.Name(), flag)
			}
		}
	}
}

// TestWACUpstreamGoldenIsPinned 快照元数据守卫：上游冻结面必须钉住上游 SHA 与
// 路由数，防止静默重置对照基线。
func TestWACUpstreamGoldenIsPinned(t *testing.T) {
	golden := loadUpstreamGolden(t)
	require.Regexp(t, `^[0-9a-f]{40}$`, golden.UpstreamSHA)
	require.Len(t, golden.Routes, golden.RouteCount)
	require.Contains(t, golden.ExtractedFrom, "gin engine")
}

var conditionalGateRe = regexp.MustCompile(`if (common\.[A-Za-z0-9_]+)`)

func filepathJoin(parts ...string) string {
	return strings.Join(parts, "/")
}
