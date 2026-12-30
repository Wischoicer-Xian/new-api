package archtest

// lint 执行面守卫（RFC v3 第 3 条）：命名 lint 对所有 PR（含纯上游同步）运行，
// 不允许按提交消息、作者或路径跳过；基线只取 merge-base(origin/develop, HEAD)；
// 安装必须校验官方 checksum。本测试把 lint.yml 的执行面钉进机器检查，
// 防止后续改动悄悄放宽。
import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err, "读取 %s 失败", path)
	return string(raw)
}

func TestWACNamingLintCoversEveryPullRequest(t *testing.T) {
	workflow := readRepoFile(t, "../../.github/workflows/lint.yml")
	require.Contains(t, workflow, "pull_request", "lint 必须挂在 PR 上")
	require.NotContains(t, workflow, "paths:", "不允许按路径过滤（纯上游同步也要跑）")
	require.NotContains(t, workflow, "merge upstream", "不允许按提交消息跳过")
	// merge-base 基线 + 全量历史
	require.Contains(t, workflow, "fetch-depth: 0", "必须取全量历史才能算 merge-base")
	require.Contains(t, workflow, "git merge-base origin/develop HEAD", "新增行基线必须是 PR 实际 base/head 的 merge-base")
	require.Contains(t, workflow, "--new-from-rev", "必须按新增行上报")
	// main.go 的 //go:embed web/dist：无占位则整个仓库无法 typecheck（复审 P1 实证）。
	require.Contains(t, workflow, "mkdir -p web/dist", "lint 运行前必须建 web/dist 占位（对齐 ci.yml）")
	// 版本钉死 + checksum 校验
	require.Contains(t, workflow, "VERSION=2.16.0", "版本必须钉死（升级时同步本测试与 .golangci.yml）")
	require.Contains(t, workflow, "WANT_SHA=9bb2f6f4a1d527a30f4dbf185efcb6435e86578f3bef62eb0a476467ca15e758", "安装包 sha256 必须钉死官方 checksums.txt 的值")
	require.Contains(t, workflow, "sha256sum -c -", "安装必须校验官方 checksums.txt")
}

func TestWACNamingLintConfigIsST1003Only(t *testing.T) {
	config := readRepoFile(t, "../../.golangci.yml")
	require.Contains(t, config, `version: "2"`)
	require.Contains(t, config, `"ST1003"`)
	// 减法写法（checks 列表里出现 `- all`）会漏掉未列入减法表的检查（billing R1 实证）。
	require.NotRegexp(t, `(?m)^\s*-\s*all`, config)
	require.Contains(t, config, "max-issues-per-linter: 0")
	require.Contains(t, config, "max-same-issues: 0")
}

// TestWACUpstreamGoldenCoversFrozenFace 上游对照必须与引擎冻结面双向集合相等：
// 引擎冻结面的每条路由都要在对照清单里（对照过期即失败，需重导上游快照）；
// 对照清单也不得混入引擎冻结面之外的路由（清单污染即失败）。
func TestWACUpstreamGoldenCoversFrozenFace(t *testing.T) {
	golden := loadUpstreamGolden(t)
	routes := buildEngineFace(t)
	own, frozen := splitOwnFace(routes)
	require.NotEmpty(t, frozen)
	require.NotEmpty(t, own, "自有面不应为空——engine 构建或归属判定失效")
	goldenSet := make(map[string]bool, len(golden.Routes))
	for _, r := range golden.Routes {
		goldenSet[r] = true
	}
	frozenSet := make(map[string]bool, len(frozen))
	for endpoint := range frozen {
		frozenSet[endpoint] = true
	}
	ownSet := make(map[string]bool, len(own))
	for endpoint := range own {
		ownSet[endpoint] = true
	}
	require.Subset(t, goldenSet, frozenSet,
		"引擎冻结面里有对照清单没有的路由（上游对照过期或清单被缩小）——重导 upstream-routes.golden.json 并更新 upstreamSha")
	var extra []string
	for r := range goldenSet {
		if !frozenSet[r] {
			extra = append(extra, r)
		}
	}
	require.Empty(t, extra,
		"对照清单里有不在引擎冻结面的路由（清单被污染，混入了 fork 自有面）：%v",
		extra)
	require.Empty(t, intersectKeys(ownSet, goldenSet),
		"自有面路由不得同时出现在上游对照清单里（归属判定与对照互相矛盾）：%v",
		intersectKeys(ownSet, goldenSet))
}

// intersectKeys 返回两个集合的交集（排序后），供集合相等断言输出细节。
func intersectKeys(a, b map[string]bool) []string {
	var out []string
	for k := range a {
		if b[k] {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out
}

// TestWACExceptionReasonsAreSubstantive 例外条目必须带实质 reason（禁止空话）。
func TestWACExceptionReasonsAreSubstantive(t *testing.T) {
	exceptions := loadExceptions(t)
	for i, e := range exceptions {
		require.NotEmpty(t, e.Items, "第 %d 条（%s）没有 items", i+1, e.Endpoint)
		require.Len(t, e.Rules, 1, "第 %d 条（%s）应一条只登记一个规则", i+1, e.Endpoint)
		require.Greater(t, len(strings.TrimSpace(e.Reason)), 20,
			"第 %d 条（%s）的 reason 过短，须写明调用方依赖与迁移方式", i+1, e.Endpoint)
	}
}
