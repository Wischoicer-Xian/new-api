# 图片任务数据投影（workspace#83 N4，fork 自有）

> 适用：Wischoicer 的 new-api fork。CW 的图片任务经 `POST /v1/tasks/_auto` 走任务插件 `wis-plugins/apinebula-connect/plugin.js`。
> 基线：`origin/develop` @ `08dce5721c72183dcf370cd4e3470689b26e4aaa`（已含 #87），本分支已并入；行号按并入后的当前实现核对。
> 实现：`service/task_data_projection.go`；调用点 `controller/relay.go`、`service/task_polling.go`；插件 `2.2.0`。

## 1. 结论

- 新任务写入 `tasks.data` 时，只保留轮询与取产物需要的字段；上游提交/轮询响应的原文（提示词回显、内联 base64、`data:` URL、状态信封）不再落库。
- 只对**走任务插件管线、动作是 `generate` / `edit` 的图片任务**生效；其他任务逐字节不变。
- 投影保留严格 URL 白名单。不符合规则的条目会被丢弃并记一条固定结构的 Warn（只记数量与原因分类，不记 URL 原文）；任务仍按上游结果成功，但被丢弃条目对应的产物不存在。
- 只对新写入生效，**不回填存量**（NA-7）。

## 2. 前置核对清单

### 2.1 apinebula-connect 对任务数据的读取点

| 位置（`plugin.js`） | 读取字段 | 用途 | 是否必需 |
|---|---|---|---|
| `imageEntries` `:251-256` | `task.detail.data[].download_url` | 产物定位的公共读取函数 | 必需 |
| `listArtifacts` `:382-394`（`:384`） | `task.data.storedImage === true` | 同步出图直接给出 `image` 产物 | 必需 |
| `listArtifacts` `:385`（`inlineImages` `:377-380`） | `task.data.images[]` | 内联图片产物（旧形态） | 保留 |
| `listArtifacts` `:391` | `task.data.detail.data[].download_url` | 异步出图产物 | 必需 |
| `buildContentRequest` `:402-413`（`:403`，经 `inlineImages`） | `ctx.data.images[]` | 内联产物下载地址 | 保留 |
| `buildContentRequest` `:410-412` | `ctx.data.detail.data[].download_url` | 异步产物下载地址 | 必需 |

其余钩子不读存量数据：`parseTaskResult` `:360-375` 只用上游本次响应体；`buildQueryRequest` `:352-358` 只用 `ctx.taskId`；`extractUsage` 只用请求体。与设计 §4.2 更正块的结论一致（6 处：5 处直接读取 + `imageEntries` 公共函数）。

### 2.2 new-api 核心读写 `task.Data` 的位置

| 位置 | 读 / 写 | 说明 |
|---|---|---|
| `controller/relay.go:939` | 写 | 提交落库：`task.Data = service.ProjectTaskPluginImageData(...)`（N4 投影点） |
| `service/task_polling.go:535-536` | 写 | 批量轮询覆盖：`task.SetData(responseItem.Data)` 后投影（数据来自 `relay/channel/task/jsplugin/adaptor.go:937` 的插件 `parseBatchResult` 条目） |
| `service/task_polling.go:761` | 写 | 单任务轮询、上游是 new-api 响应格式时的 `t.Data` 先投影；未识别状态等早退路径的 `recordPollFailure` 会整行落库 |
| `service/task_polling.go:776` | 写 | 单任务轮询覆盖：`redactVideoResponseBody(responseBody)` 之后投影（N4 投影点） |
| `model/task.go:765-771` | 写 | `UpdateWithStatus` 整行写回内存对象，含 `data` |
| `service/task_plugin_view.go:26-30` | 读 | `BuildTaskPluginView` 把 `task.PublicData()` 放进 `TaskView.Data`，交给插件呈现层：原生查询 `middleware/task_plugin.go:1498`、提交呈现 `controller/relay.go:1063`、`openai_responses` 渲染 `controller/plugin_protocol.go:514,860,905`、`openai_image` 渲染 `controller/plugin_protocol_image.go:129`、`openai_video` 渲染 `relay/channel/task/jsplugin/adaptor.go:1063` |
| `relay/channel/task/jsplugin/adaptor.go:1301-1328` | 读 | `taskArtifactContext` → 插件 `listArtifacts` / `buildContentRequest` 的 `ctx.data` |
| `relay/channel/task/jsplugin/adaptor.go:1331-1367` | 读 | `queryContext` → 插件查询/解析钩子的 `ctx.data` |
| `relay/requestplugin/task_report.go:147-150,204-260` | 读 | 任务终态上报：取 http(s) URL 与短文本，`data:` 与 base64 本来就排除 |
| `relay/relay_task.go:145-149` | 读 | `ResolveOriginTask` 在任务属性为空时回退读 `data.model` |
| `relay/relay_task.go:188-204` | 读 | 旧 remix 路径读 `data.seconds` / `data.size`（仅 remix 动作） |
| `relay/relay_task.go:232` | 读 | `ApplyChannelPin` 把原任务 `data` 复制给插件的 `ctx.originTasks[]` |
| `relay/relay_task.go:508`、`adaptor.go:237-249` | 读 | 提交阶段的 `AdjustBillingOnSubmit(parsed.TaskData)` 读的是**投影前**的原始结果；本改动不触及计费 |
| `relay/relay_task.go:780-802`（`TaskModel2Dto`） | 读 | `TaskDto.Data`：视频取件 `relay/relay_task.go:633-636` 与任务列表 `controller/task.go:479`；列表查询本身省略 `data` 列（`model/task.go:425,470`） |
| `controller/relay.go:671` | 读 | 幂等重放把已落库的 `task.Data` 作为 `TaskData` 返回 |
| `controller/task.go:128` | 读 | 仅 Suno 的旧音频片段 |
| `service/image_task_processor_steps.go:63`、`model/image_task_processor_state.go:286-298` | 读 | 管线 I（图片任务处理器）用 `data` 重建上游请求，**不投影**；其创建路径把客户端 RawBody 存 `tasks.data`（见 §2.3，不在本投影范围） |

### 2.3 `data.images` 内联图片的来源

- 走任务插件管线的 `tasks.data` 写入点没有生产代码写 `images` 字段：基线 `56964c143` 上 `git grep -n '"images"' 56964c143 -- '*.go' | grep -v _test` 命中的 8 处都是请求 DTO、字段白名单、表单解析或上游请求拼装（`dto/image_task.go:67`、`dto/image_task_edit.go:27,40`、`relay/channel/openai/helper.go:37`、`relay/common/relay_utils.go:182,276`、`service/image_adapter_apinebula.go:288`、`service/image_provider_core.go:169`），没有一处写 `tasks.data`；走任务插件管线的提交/轮询写入点只有 §2.2 的四个。另有管线 I（`wis_image`）的创建路径把客户端请求体原样存进 `tasks.data`：`controller/image_task.go:86-97` 读 `RawBody` → `service/image_task_create_orchestration.go:124` 存 `RequestData` → `model/image_task_billing_aggregate.go:197-208` 建 Task 落库；edit 请求体可含 `images[].image_url`（仅绝对 https URL，见 `dto/image_task.go:309-328`，不是内联 data URL）。该路径不在本投影范围，由管线 I 自身链路处理。apinebula-connect 数据里的 `data.images` 来自**插件历史版本**：v1.3.0（commit `171761d9f`，`plugins/tasks/apinebula-connect/plugin.js:223-224`）的同步对话图片分支返回 `taskData: { images: images }`，元素是 `data:` URL；v1.4.0（commit `331802eeb:238`）改成最小对象 `{storedImage, requestId, model}`，但保留了 `data.images` 的读取以兼容旧行。
- 测试环境那 1 行（`data.images` 单元素、581,239 字符的 `data:` URL，且没有 `model` 键）与 v1.3.0 的形态一致，是旧版本插件留下的终态任务，不是现行代码写入。
- `private_data.result_url` 的 581,237 字符同源：v1.3.0 时期提交阶段直接把 `immediate.url`（`data:` URL）写进 `ResultURL`；`331802eeb` 之后同步图片先经 `service.PrepareInlineImage` 落 `task_artifact_blobs`，`ResultURL` 改为代理地址（`controller/relay.go:974-985`），且同步图片模型在产物存储未开启时直接拒单（`relay/channel/task/jsplugin/adaptor.go:540,1531`）。**新任务不会再产生内联副本。**

### 2.4 轮询覆盖后的字段形态

单任务轮询在 `:776` 用上游本次响应体整体覆盖 `task.Data`（`redactVideoResponseBody` 只删 `response.bytesBase64Encoded` 等视频成员，见 `:1032`）。apinebula-connect 的上游轮询响应因此成为 `{id, object, model, status, created_at, completed_at, detail:{response_format, data:[{download_url}]}}`，与测试环境 23 行抽样一致；投影后只保留 `detail.data[].download_url` 等白名单字段。

### 2.5 content-workstation 与控制台前端

- CW（`origin/develop` @ `9786fe12e`）：`internal/adapters/newapi/client.go:100-105,142-159` 只解析提交响应的 `id/task_id/status`；`:330-334,379-403` 只解析轮询响应的 `task_id/status/fail_reason`；产物走 `/v1/tasks/{id}/artifacts`（`:405-413,432-455`）与 `/artifacts/{key}/content`（`:507`）。**CW 不读任务的 `data`。**
- 控制台：`web/src/features/usage-logs/types.ts:414-429` 的 `TaskLog.data` 只是类型声明，任务列表列、详情弹窗、产物组件都没有读取它；产物一律经 `/api/task/{id}/artifacts`。列表接口也省略了 `data` 列。

### 2.6 与设计文档不一致、以代码为准的地方

- 设计 §4.1 写「`GET /v1/tasks/{id}` 的 `data` 字段」：该路由（`controller/task.go:39-66`）只返回 `task_id/platform/status/progress/fail_reason/created_at/finished_at`，**不含 `data`**。`data` 只经 `TaskView`（插件呈现层）和 `TaskDto`（视频取件、列表）暴露。
- 设计 §4.1 写「任务续跑时从原任务复制（`relay/relay_task.go:91,134,177`）」：`relay/relay_task.go` 只有 `:232` 的只读复制，没有 `task.Data` 赋值；因此本次不需要改该文件。
- 设计把 `service/task_polling.go` 的 `t.Data` 赋值与响应体覆盖并列为写入点：`:761` 在正常路径会被 `:776` 覆盖，但两者之间的未识别状态/失败早退会经 `recordPollFailure` 整行落库，因此两处都接了投影。

## 3. 最小投影字段表

| 字段 | 来源 | 保留条件 | 读取方 |
|---|---|---|---|
| `detail.data[].download_url` | 上游轮询响应 | 绝对 `http(s)` URL（scheme 仅 `http`/`https`，host 非空），≤ 4096 字节，去除首尾空白后无内部控制/空白字符，可被 URL 解析 | 插件 `listArtifacts` / `buildContentRequest`（必需） |
| `images[]` | 上游响应 | 同上；`data:` URL、base64、非字符串丢弃 | 插件内联产物读取（旧形态兼容） |
| `storedImage` | 同步分支 | 仅 `true` | 插件同步产物标记（必需） |
| `requestId` | 同步分支 | 字符串，≤ 256 字节 | 现有同步最小对象保持不变；核心与插件都不读，待后续收缩 |
| `model` | 上游响应或插件解析的模型名 | 字符串，≤ 256 字节 | `ResolveOriginTask` 的模型兜底（`relay/relay_task.go:145-149`） |

其余键一律不落库：`id`、`object`、`status`、`created_at`、`completed_at`、`prompt`、`negative_prompt`、`error`、`detail.response_format`、`b64_json` 等。任务状态、进度、失败原因、上游任务 ID 都在 `tasks` 的专列里，不依赖 `data`。

## 4. 投影规则

- **触发条件**：任务带插件执行快照（`private_data.execution.task_plugin` 非空）且动作是 `generate` 或 `edit`。提交点用 `relayInfo.Action`（`task.Action` 在其后才赋值），轮询点用已落库的 `task.Action`。两个动作在该文件内用独立常量 `imageTaskPluginGenerateAction` / `imageTaskPluginEditAction` 命名，不引用会归一化为视频动作的遗留常量 `constant.TaskActionGenerate`；注释注明它们与 apinebula-connect `usageSchema.operation` 的契约关系。门只看快照与动作，不看插件键：今后任何任务插件只要产出这两个动作就会被投影。
- **写入点**：提交落库 `controller/relay.go:939`；批量轮询 `service/task_polling.go:535-536`；单任务轮询 `:761` 与 `:776`。插件执行快照只由任务插件提交写入，管线 I（`wis_image`）和旧视频/音频任务不受影响。
- **只保留白名单字段**：先按第 3 节重建一个新对象，而不是在原响应上做删除，所以未知键不会残留。
- **URL 过滤与丢弃原因**：`detail.data[]` 与 `images[]` 的每个条目都按第 3 节规则校验。以下形态会被丢弃，且该条不会产生产物：
  - 缺少 `download_url`、值为非字符串，或不符合 URL 规则（非绝对地址、scheme 不是 `http`/`https`、host 为空、去除首尾空白后仍含空白或控制字符、无法解析），记为 `invalid_url`；
  - URL 超过 4096 字节，记为 `overlong_url`；
  - 通过校验但超出大小预算，或在编码后截断时被丢弃，记为 `oversize`。
  过滤比宿主无凭据下载校验更严（例如含原始空格的 `download_url` 合并前可取，合并后被丢弃）。任务仍按上游结果成功，只是该条没有产物；插件侧 `minimalTaskData` 用同类白名单规则（JS 正则与 UTF-16 码元长度口径，比核心略宽：`http:///path` 这类 host 为空的地址能过插件正则但被核心丢弃）过滤提交响应里的 URL；插件没有可产出 Warn 级的日志接口（`console` 仅 debug 级，见 `pluginkit/engine.go` 的 console 桥接），提交写入点由核心投影兜底，服务端 Warn 覆盖轮询写入。每次有丢弃时记一条固定结构的 Warn，不记录任何 URL 原文：`task <id> image task data dropped entries: detail_invalid_url=<n> detail_overlong_url=<n> detail_oversize=<n> images_invalid_url=<n> images_overlong_url=<n> images_oversize=<n> original_bytes=<n> kept_bytes=<n>`。
- **大小上限**：投影后的 JSON 不超过 64 KiB（Go 侧编码口径；MySQL JSON 列回读会重排键并加空格，文本可能略大于 64 KiB，语义不变）。超限时丢弃尾部条目：先保证 `detail.data`（异步产物）的前缀，再截 `images`，单个条目仍超限时保留能放下的前缀；截断同样计入上面的 `detail_oversize` / `images_oversize` 并记同一条 Warn。无丢弃时不记 Warn，只记 Debug。
- **异常输入**：不是 JSON 对象（含数组、裸字符串、解析失败）时存 `{}` 并记 Warn（`task <id> image task data is not a JSON object; dropped <n> bytes`）；`null` 与空值原样保留。投影函数不返回错误，任务状态与结算不受影响。
- **未投影的读取路径**：`BuildTaskPluginView`、`taskArtifactContext`、`queryContext`、任务上报等读路径不改，存量形状的数据照常可读。
- **不投影的对象**：`plugins/tasks/alibaba`、`plugins/tasks/doubao` 的 `openai_image` 任务动作是 `text_to_image` / `image_to_image`，其响应体是原生 DashScope / Ark 契约的一部分（原生呈现器直接返回 `task.data`），不在 N4 的核对范围内，本次不动。

## 5. 存量数据现状（未回填）

- 抽样（测试环境 `tasks.platform='apinebula-connect'`，31 行，全部 SUCCESS）：23 行 `data` 是上游轮询响应，7 行是同步最小对象，1 行是 v1.3.0 的 `{images:[data URL]}`。
- 按用户决定（NA-7），N4 只对新任务生效，这些行保持原样。终态任务不再被轮询，不会被投影改写。
- **待办（另议）**：
  1. 是否对终态图片任务做一次性回填，把 `data` 重写为投影结果；
  2. 那行 `data.images` 与 `private_data.result_url` 的内联副本：确认 `task_artifact_blobs` 里已有同一产物后才能清除。`private_data` 由回执与结算台账任务在改，本 Task 不动它。

## 6. 部署、激活与回滚

### 6.1 插件 2.2.0 上传后必须显式激活

- `.dockerignore` 排除了 `/wis-plugins`，插件源码不随 new-api 镜像发布；插件版本行持久化在数据库（`model/task_plugin.go`）。
- 合并并部署核心后，用 `scripts/sync_newapi_plugin.sh` 上传 2.2.0（调用 `POST /api/plugin/task`）。该脚本只上传，不激活。
- `model/task_plugin.go` 的 `SaveTaskPlugin` 只在「该 key 还没有激活版本」时把新版本置为 `Active=true`；已有激活版本时新上传版本处于未激活状态（`controller/task_plugin_test.go` 的 `later upload waits for activation` 钉住这一行为）。
- 因此上传后必须再调用 `POST /api/plugin/task/apinebula-connect/activate`，请求体 `{"version":"2.2.0"}`（管理员 Bearer token；`router/api-router.go:338`、`controller/task_plugin.go:673-714`），把激活版本切到 2.2.0。未激活时核心投影仍然生效（兜底不缺位），但插件侧最小 `taskData` 不会投产，旧版本 2.1.0 继续运行。

### 6.2 新旧组合兼容关系

| 核心 | 插件 | 行为 |
|---|---|---|
| 旧（≤ `56964c143`） | 旧 2.1.0 | 改动前行为：上游提交/轮询响应原文整体落库 |
| 旧 | 新 2.2.0 | 插件提交只写最小 `taskData`，旧核心原样保存并在轮询成功时用上游响应体覆盖；插件读取的三个字段都在 |
| 新（本 PR） | 旧 2.1.0 | 核心在提交与轮询写入点投影旧插件返回的整包响应；旧插件只读 `detail.data[].download_url`、`images`、`storedImage`，全部保留（`TestExecuteTaskSubmissionProjectsImageTaskData` 用整包响应替身覆盖提交点） |
| 新 | 新 2.2.0 | 目标组合：插件与核心两层都生效 |

### 6.3 回滚

- **旧插件（2.1.0）对投影数据的读取**：`parseTaskResult` 只看上游本次响应；`buildQueryRequest` 只用 `ctx.taskId`（来自 `private_data.upstream_task_id`）；`listArtifacts` / `buildContentRequest` 只读 `detail.data[].download_url`、`images`、`storedImage`，这三个字段投影后都保留。同步任务的 `{storedImage, requestId, model}` 字段与旧版一致（JSON 键顺序可能不同）。
- **回滚后由旧版本轮询在途任务**：轮询成功时旧核心仍用上游响应体整体覆盖 `data`（旧版没有投影），之后取产物与改动前一致。新版本创建、尚未到终态的任务，其提交期 `data` 只有 `model`，在首个成功轮询前本来就没有产物可取，回滚不改变这一点。
- **本地回滚演练**（插件层）：用 `origin/develop` 的 2.1.0 插件源码读取 2.2.0 生成的提交数据与轮询数据，`parseTaskResult` 返回 `SUCCESS`，`buildQueryRequest` 正常，原始轮询体与投影后的轮询体都能列出 `image` 并解析出下载地址；提交期数据在非 SUCCESS 状态下返回空产物列表。
- **回滚核心镜像不会回退插件版本**：插件版本存在数据库，回滚镜像后激活的仍是 2.2.0。只回滚核心时「旧核心 + 2.2.0 插件」按 §6.2 兼容；若要把插件也回退到 2.1.0，需要调用 `POST /api/plugin/task/apinebula-connect/activate` 并传 `{"version":"2.1.0"}`（版本行仍在数据库时），否则重新上传 2.1.0 源码后再激活。
- **回滚前的操作建议**：等在途图片任务跑完（分钟级）再回滚。演练覆盖了插件层与「旧核心 + 旧插件轮询提交期新形态任务」；回滚 new-api 核心会同时撤掉提交点的投影，届时由旧插件写回完整上游响应，属于回滚前的既有行为。

## 7. 测试

| 测试 | 覆盖 |
|---|---|
| `wis-plugins/apinebula-connect`：`TestOneKilobyteModelUsesAsyncTaskWithAspectSize`、`TestGeminiNativeSubmitAndImmediateArtifact` | 插件同步与异步两条分支的最小 `taskData` |
| `service`：`TestProjectTaskPluginImageDataKeepsOnlyPollingAndArtifactFields` | 白名单字段保留、提示词回显与内联内容被剔除、非法条目计数 Warn |
| `service`：`TestProjectTaskPluginImageDataActionVocabulary` | 动作词表：`generate` / `edit`（含大小写与首尾空白）投影，其他动作与拼错的 `edti` 原样返回 |
| `service`：`TestProjectTaskPluginImageDataLeavesOtherTasksUntouched` | 非插件任务、视频动作、空动作逐字节不变 |
| `service`：`TestProjectTaskPluginImageDataDropsInvalidURLsWithWarn` | scheme / 空白 / 超长 / 非字符串 / `data:` 等非法条目被丢弃，Warn 计数分类准确且不含 URL 原文 |
| `service`：`TestProjectTaskPluginImageDataBoundsOversizedInput` | 64 KiB 截断保留前缀、超长 URL 丢弃、非对象输入存 `{}`、截断与非法丢弃都有 Warn |
| `service`：`TestProjectTaskPluginImageDataLogsBudgetDropAndKeepsPrefix` | 预算阶段耗尽的 17×4096 字节输入：保留前 15 条前缀并记 `detail_oversize=2` 的 Warn |
| `service`：`TestBatchTaskPollingProjectsImageTaskData` | 批量轮询写入点投影（`generate` 与 `edit` 两个子用例），任务仍到 SUCCESS |
| `service`：`TestBuildTaskPluginViewReadsLegacyTaskDataShape` | 存量形状仍可读且读路径不改写 |
| `controller`：`TestExecuteTaskSubmissionProjectsImageTaskData` | 提交写入点（`generate` 与 `edit` 子用例）：插件仍返回完整上游响应时，落库的也是投影结果 |
| `controller`：`TestApiNebulaConnectSubmitPollAndArtifact` | 真实插件链路（`generate` 与 `edit` 子用例）：提交与轮询落库均为投影结果，插件从投影数据列出并落库产物，`GET /v1/tasks/{id}` 正常 |
| `controller`：`TestApiNebulaLegacyTaskDataStaysReadable` | 未投影的存量任务：视图、产物列表、取产物地址、状态查询均正常 |
| `controller`：`TestApiNebulaOversizedPollDataIsTruncatedWithoutFailingTask` | 超限轮询响应被截断且保留首条产物前缀，任务仍成功，插件仍能列出产物 |
| `controller`：`TestWisAutoSubmitResolvesModelAndPreservesNativeInvariants` | `_auto` 入口提交落库只含最小 `model`，不含上游任务 ID 与状态 |