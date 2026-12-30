package archtest

import (
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/router"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 接口面来源（v3 口径）：
//   1. 上游冻结面（WAC-504）：testdata/upstream-routes.golden.json，按来源排除。
//      文件由上游 QuantumNous/new-api@06d1b71d 的真实 gin engine（SetRouter）导出，
//      生成方式与导出脚本见 PR 描述；PR-B 起若上游再合并，需重导并更新 upstreamSha。
//   2. 自有面：在测试里真实构建 fork 的 gin engine（SetRouter，两遍覆盖
//      LegacySsoPatDisabled 两个分支）+ ASR 独立监听引擎（registerASR），与上游
//      冻结面求差。差集即自有面，全部参与合规断言；归属不明的路由默认检查。
//
// 引擎构建只做路由注册，不连数据库、不发网络请求。

const upstreamGoldenFile = "testdata/upstream-routes.golden.json"

type upstreamGolden struct {
	UpstreamSHA   string   `json:"upstreamSha"`
	ExtractedFrom string   `json:"extractedFrom"`
	RouteCount    int      `json:"routeCount"`
	Routes        []string `json:"routes"`
}

var (
	upstreamVersionSegments = map[string]bool{}
	loadedUpstream          bool
)

func loadUpstreamGolden(t *testing.T) upstreamGolden {
	t.Helper()
	raw, err := os.ReadFile(upstreamGoldenFile)
	require.NoError(t, err)
	var golden upstreamGolden
	require.NoError(t, common.Unmarshal(raw, &golden))
	require.NotEmpty(t, golden.UpstreamSHA, "upstream golden must pin the upstream SHA")
	require.NotEmpty(t, golden.Routes, "upstream golden must not be empty")
	if !loadedUpstream {
		for _, endpoint := range golden.Routes {
			upstreamPathSet[endpoint] = true
			path := endpoint
			if i := strings.Index(endpoint, " "); i >= 0 {
				path = endpoint[i+1:]
			}
			for _, segment := range pathSegments(path) {
				if versionPrefixRe.MatchString(segment) {
					upstreamVersionSegments[segment] = true
				}
			}
		}
		loadedUpstream = true
	}
	return golden
}

// asrArchTestConfig 是能通过 asrSettings.valid() 校验的最小配置：报价满足
// providerMicrosPerSecond × multiplierPpm × quotaNumerator == rate × quotaDenominator × 1e12。
const asrArchTestConfig = `{"quote":{"region":"arch-test","providerMicrosPerSecond":1000000,` +
	`"multiplierPpm":1000000,"quotaNumerator":1,"quotaDenominator":1,"minimum":"none",` +
	`"rounding":"cumulative-half-up","unit":"audio-second"},` +
	`"listenAddress":"127.0.0.1:39101","backendPeer":"127.0.0.1",` +
	`"sessions":true,"receipts":true,"ownerId":1,"tokenId":1,"channelId":1,` +
	`"productCode":"ws","group":"arch-test","model":"qwen3-asr-flash-realtime",` +
	`"upstreamUrl":"https://127.0.0.1:1","priceVersion":"v1","quotaPerSecond":1,"unitSamples":1}`

// forceWischoicerConditionals 打开所有 Wischoicer 条件挂载。registerConditionalGates
// 的完整性守卫保证这份清单与 router 源码里的条件分支一一对应。
func forceWischoicerConditionals(t *testing.T, legacySsoPatDisabled bool) {
	t.Helper()
	common.WischoicerSubscriptionGrantEnabled = true
	common.LegacySsoPatDisabled = legacySsoPatDisabled
	common.WischoicerSsoEnabled = true
	common.WischoicerWalletRechargeEnabled = true
	common.WischoicerUnifiedRechargeEnabled = true
	common.WischoicerLegacyOrderRoutesEnabled = true
	common.WischoicerBillingInternalEnabled = true
	t.Cleanup(func() {
		common.WischoicerSubscriptionGrantEnabled = false
		common.LegacySsoPatDisabled = false
		common.WischoicerSsoEnabled = false
		common.WischoicerWalletRechargeEnabled = false
		common.WischoicerUnifiedRechargeEnabled = false
		common.WischoicerLegacyOrderRoutesEnabled = false
		common.WischoicerBillingInternalEnabled = false
	})
}

// buildEngineFace 构建真实 engine 并返回全部路由（含上游冻结面）。
// 返回值按 method+path 排序去重；closureRoutes 额外给出 handler 运行时名，
// 供形状提取定位函数声明。
type faceRoute struct {
	Method  string
	Path    string
	Handler string
}

func buildEngineFace(t *testing.T) []faceRoute {
	t.Helper()
	gin.SetMode(gin.TestMode)
	seen := map[faceRoute]bool{}
	var routes []faceRoute
	collect := func(engine *gin.Engine) {
		for _, r := range engine.Routes() {
			fr := faceRoute{Method: r.Method, Path: r.Path, Handler: r.Handler}
			if !seen[fr] {
				seen[fr] = true
				routes = append(routes, fr)
			}
		}
	}
	for _, legacySsoDisabled := range []bool{false, true} {
		forceWischoicerConditionals(t, legacySsoDisabled)
		engine := gin.New()
		router.SetRouter(engine, router.WebAssets{})
		collect(engine)
	}
	// ASR 独立监听引擎：走导出的 ASRInternalHandler（读 env 配置、独立校验后经
	// registerASR 挂载 Sessions / Receipts 两个条件分支）。
	t.Setenv("WISCHOICER_REALTIME_ASR_CONFIG", asrArchTestConfig)
	t.Setenv("WISCHOICER_REALTIME_ASR_SERVICE_TOKEN", strings.Repeat("0123456789abcdef", 2))
	_, asrHandler := router.ASRInternalHandler()
	require.NotNil(t, asrHandler, "archtest ASR config must produce the private listener engine")
	asrEngine := asrHandler.(*gin.Engine)
	collect(asrEngine)
	sort.Slice(routes, func(i, j int) bool {
		if routes[i].Path != routes[j].Path {
			return routes[i].Path < routes[j].Path
		}
		return routes[i].Method < routes[j].Method
	})
	return routes
}

// splitOwnFace 把引擎路由拆成（自有面，上游冻结面），同一 method+path 的多个
// handler 变体归到同一条路由。冻结面路由不做合规断言，只出现在上游对照证据里。
func splitOwnFace(routes []faceRoute) (own map[string][]faceRoute, frozen map[string][]faceRoute) {
	own, frozen = map[string][]faceRoute{}, map[string][]faceRoute{}
	for _, r := range routes {
		key := r.Method + " " + r.Path
		if upstreamPathSet[key] {
			frozen[key] = append(frozen[key], r)
		} else {
			own[key] = append(own[key], r)
		}
	}
	return own, frozen
}

// sortedKeys 返回 map 键的有序切片。
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
