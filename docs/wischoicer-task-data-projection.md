# 图片任务数据投影（workspace#83 N4，fork 自有）

> 适用：Wischoicer 的 new-api fork。CW 的图片任务经 `POST /v1/tasks/_auto` 走任务插件 `wis-plugins/apinebula-connect/plugin.js`。
> 基线：`origin/develop` @ `56964c1438b45bed2624d3ae4cc05a59481db34b`；行号未特别说明时均指该提交。
> 实现：`service/task_data_projection.go`；调用点 `controller/relay.go`、`service/task_polling.go`；插件 `2.2.0`。

## 1. 结论

- 新任务写入 `tasks.data` 时，只保留轮询与取产物需要的字段；上游提交/轮询响应的原文（提示词回显、内联 base64、`data:` URL、状态信封）不再落库。
- 只对**走任务插件管线、动作是 `generate` / `edit` 的图片任务**生效；其他任务逐字节不变。
- 只对新写入生效，**不回填存量**（NA-7）。

## 2. 前置核对清单

### 2.1 apinebula-connect 对任务数据的读取点

| 位置（`plugin.js`） | 读取字段 | 用途 | 是否必需 |
|---|---|---|---|
| `imageEntries` `:251-256` | `task.detail.data[].download_url` | 产物定位的公共读取函数 | 必需 |
| `listArtifacts` `:345-357`（`:347`） | `task.data.storedImage === true` | 同步出图直接给出 `image` 产物 | 必需 |
| `listArtifacts` `:348`（经 `inlineImages` `:340-343`） | `task.data.images[]` | 内联图片产物（旧形态） | 保留 |
| `listArtifacts` `:354` | `task.data.detail.data[].download_url` | 异步出图产物 | 必需 |
| `buildContentRequest` `:366`（经 `inlineImages`） | `ctx.data.images[]` | 内联产物下载地址 | 保留 |
| `buildContentRequest` `:373-375` | `ctx.data.detail.data[].download_url` | 异步产物下载地址 | 必需 |

其余钩子不读存量数据：`parseTaskResult` `:323-338` 只用上游本次响应体；`buildQueryRequest` `:315-321` 只用 `ctx.taskId`；`extractUsage` `:305-309` 只用请求体。与设计 §4.2 更正块的结论一致（6 处：5 处直接读取 + `imageEntries` 公共函数）。

### 2.2 new-api 核心读写 `task.Data` 的位置

| 位置 | 读 / 写 | 说明 |
|---|---|---|
| `controller/relay.go:925` | 写 | 提交落库：`task.Data = result.TaskData`（N4 投影点） |
| `service/task_polling.go:536` | 写 | 批量轮询覆盖：`task.SetData(responseItem.Data)`（数据来自 `relay/channel/task/jsplugin/adaptor.go:937` 的插件 `parseBatchResult` 条目） |
| `service/task_polling.go:764` | 写 | 单任务轮询、上游是 new-api 响应格式时的 `t.Data`；随后被 `:779` 覆盖 |
| `service/task_polling.go:779` | 写 | 单任务轮询覆盖：`redactVideoResponseBody(responseBody)`，只脱敏视频字段，图片字段原样（N4 投影点） |
| `model/task.go:745-751` | 写 | `UpdateWithStatus` 整行写回内存对象，含 `data` |
| `service/task_plugin_view.go:26-30` | 读 | `BuildTaskPluginView` 把 `task.PublicData()` 放进 `TaskView.Data`，交给插件呈现层：原生查询 `middleware/task_plugin.go:1498`、提交呈现 `controller/relay.go:1044`、`openai_responses` 渲染 `controller/plugin_protocol.go:514,860,905`、`openai_image` 渲染 `controller/plugin_protocol_image.go:129`、`openai_video` 渲染 `relay/channel/task/jsplugin/adaptor.go:1063` |
| `relay/channel/task/jsplugin/adaptor.go:1301-1328` | 读 | `taskArtifactContext` → 插件 `listArtifacts` / `buildContentRequest` 的 `ctx.data` |
| `relay/channel/task/jsplugin/adaptor.go:1331-1367` | 读 | `queryContext` → 插件查询/解析钩子的 `ctx.data` |
| `relay/requestplugin/task_report.go:147-150,204-260` | 读 | 任务终态上报：取 http(s) URL 与短文本，`data:` 与 base64 本来就排除 |
| `relay/relay_task.go:145-149` | 读 | `ResolveOriginTask` 在任务属性为空时回退读 `data.model` |
| `relay/relay_task.go:188-204` | 读 | 旧 remix 路径读 `data.seconds` / `data.size`（仅 remix 动作） |
| `relay/relay_task.go:232` | 读 | `ApplyChannelPin` 把原任务 `data` 复制给插件的 `ctx.originTasks[]` |
| `relay/relay_task.go:508`、`adaptor.go:237-249` | 读 | 提交阶段的 `AdjustBillingOnSubmit(parsed.TaskData)` 读的是**投影前**的原始结果；本改动不触及计费 |
| `relay/relay_task.go:780-802`（`TaskModel2Dto`） | 读 | `TaskDto.Data`：视频取件 `relay/relay_task.go:633-636` 与任务列表 `controller/task.go:479`；列表查询本身省略 `data` 列（`model/task.go:410,455`） |
| `controller/relay.go:669` | 读 | 幂等重放把已落库的 `task.Data` 作为 `TaskData` 返回 |
| `controller/task.go:128` | 读 | 仅 Suno 的旧音频片段 |
| `service/image_task_processor_steps.go:63`、`model/image_task_processor_state.go:286-298` | 读 | 管线 I（图片任务处理器）用 `data` 重建上游请求，**不投影** |

### 2.3 `data.images` 内联图片的来源

- new-api 核心没有任何生产代码往 `data.images` 写值（`git grep '"images"'` 只命中测试夹具）。它来自**插件历史版本**：v1.3.0（commit `171761d9f`，`plugins/tasks/apinebula-connect/plugin.js:223-224`）的同步对话图片分支返回 `taskData: { images: images }`，元素是 `data:` URL；v1.4.0（commit `331802eeb:238`）改成最小对象 `{storedImage, requestId, model}`，但保留了 `data.images` 的读取以兼容旧行。
- 测试环境那 1 行（`data.images` 单元素、581,239 字符的 `data:` URL，且没有 `model` 键）与 v1.3.0 的形态一致，是旧版本插件留下的终态任务，不是现行代码写入。
- `private_data.result_url` 的 581,237 字符同源：v1.3.0 时期提交阶段直接把 `immediate.url`（`data:` URL）写进 `ResultURL`；`331802eeb` 之后同步图片先经 `service.PrepareInlineImage` 落 `task_artifact_blobs`，`ResultURL` 改为代理地址（`controller/relay.go:961-970`），且同步图片模型在产物存储未开启时直接拒单（`relay/channel/task/jsplugin/adaptor.go:537-541,1530-1532`）。**新任务不会再产生内联副本。**

### 2.4 轮询覆盖后的字段形态

单任务轮询在 `:779` 用上游本次响应体整体覆盖 `task.Data`（`redactVideoResponseBody` 只删 `response.bytesBase64Encoded` 等视频成员，见 `:1014-1047`）。apinebula-connect 的上游轮询响应因此成为 `{id, object, model, status, created_at, completed_at, detail:{response_format, data:[{download_url}]}}`，与测试环境 23 行抽样一致。

### 2.5 content-workstation 与控制台前端

- CW（`origin/develop` @ `9786fe12e`）：`internal/adapters/newapi/client.go:100-105,142-159` 只解析提交响应的 `id/task_id/status`；`:330-334,379-403` 只解析轮询响应的 `task_id/status/fail_reason`；产物走 `/v1/tasks/{id}/artifacts`（`:405-413,432-455`）与 `/artifacts/{key}/content`（`:507`）。**CW 不读任务的 `data`。**
- 控制台：`web/src/features/usage-logs/types.ts:414-429` 的 `TaskLog.data` 只是类型声明，任务列表列、详情弹窗、产物组件都没有读取它；产物一律经 `/api/task/{id}/artifacts`。列表接口也省略了 `data` 列。

### 2.6 与设计文档不一致、以代码为准的地方

- 设计 §4.1 写「`GET /v1/tasks/{id}` 的 `data` 字段」：基线上该路由（`controller/task.go:39-66`）只返回 `task_id/platform/status/progress/fail_reason/created_at/finished_at`，**不含 `data`**。`data` 只经 `TaskView`（插件呈现层）和 `TaskDto`（视频取件、列表）暴露。
- 设计 §4.1 写「任务续跑时从原任务复制（`relay/relay_task.go:91,134,177`）」：基线上 `relay/relay_task.go` 只有 `:232` 的只读复制，没有 `task.Data` 赋值；因此本次不需要改该文件。
- 设计把 `service/task_polling.go:764` 与 `:779` 并列为写入点：`:764` 的赋值随后必被 `:779` 覆盖。两处都接了投影，实际生效的是 `:779`。

## 3. 最小投影字段表

| 字段 | 来源 | 保留条件 | 读取方 |
|---|---|---|---|
| `detail.data[].download_url` | 上游轮询响应 | 绝对 `http(s)` URL，≤ 4096 字节，无空白/控制字符 | 插件 `listArtifacts` / `buildContentRequest`（必需） |
| `images[]` | 上游响应 | 同上；`data:` URL、base64、非字符串丢弃 | 插件内联产物读取（旧形态兼容） |
| `storedImage` | 同步分支 | 仅 `true` | 插件同步产物标记（必需） |
| `requestId` | 同步分支 | 字符串，≤ 256 字节 | 现有同步最小对象保持不变；核心与插件都不读，待后续收缩 |
| `model` | 上游响应或插件解析的模型名 | 字符串，≤ 256 字节 | `ResolveOriginTask` 的模型兜底（`relay/relay_task.go:145-149`） |

其余键一律不落库：`id`、`object`、`status`、`created_at`、`completed_at`、`prompt`、`negative_prompt`、`error`、`detail.response_format`、`b64_json` 等。任务状态、进度、失败原因、上游任务 ID 都在 `tasks` 的专列里，不依赖 `data`。

## 4. 投影规则

- **触发条件**：任务带插件执行快照（`private_data.execution.task_plugin` 非空）且动作是 `generate` 或 `edit`。提交点用 `relayInfo.Action`（`task.Action` 在其后才赋值），轮询点用已落库的 `task.Action`。
- **写入点**：提交落库 `controller/relay.go:925`；批量轮询 `service/task_polling.go:536`；单任务轮询 `:764` 与 `:779`。插件执行快照只由任务插件提交写入，管线 I（`wis_image`）和旧视频/音频任务不受影响。
- **只保留白名单字段**：先按第 3 节重建一个新对象，而不是在原响应上做删除，所以未知键不会残留。
- **大小上限**：投影后的 JSON 不超过 64 KiB。超限时按顺序丢弃尾部条目：先保证 `detail.data`（异步产物）的前缀，再截 `images`，单个条目仍超限时保留能放下的前缀；记一条 Warn（任务 ID、原始字节数、保留字节数、丢弃条目数）。
- **异常输入**：不是 JSON 对象（含数组、裸字符串、解析失败）时存 `{}` 并记 Warn；`null` 与空值原样保留。投影函数不返回错误，任务状态与结算不受影响。
- **未投影的读取路径**：`BuildTaskPluginView`、`taskArtifactContext`、`queryContext`、任务上报等读路径不改，存量形状的数据照常可读。
- **不投影的对象**：`plugins/tasks/alibaba`、`plugins/tasks/doubao` 的 `openai_image` 任务动作是 `text_to_image` / `image_to_image`，其响应体是原生 DashScope / Ark 契约的一部分（原生呈现器直接返回 `task.data`），不在 N4 的核对范围内，本次不动。

## 5. 存量数据现状（未回填）

- 抽样（测试环境 `tasks.platform='apinebula-connect'`，31 行，全部 SUCCESS）：23 行 `data` 是上游轮询响应，7 行是同步最小对象，1 行是 v1.3.0 的 `{images:[data URL]}`。
- 按用户决定（NA-7），N4 只对新任务生效，这些行保持原样。终态任务不再被轮询，不会被投影改写。
- **待办（另议）**：
  1. 是否对终态图片任务做一次性回填，把 `data` 重写为投影结果；
  2. 那行 `data.images` 与 `private_data.result_url` 的内联副本：确认 `task_artifact_blobs` 里已有同一产物后才能清除。`private_data` 由回执与结算台账任务在改，本 Task 不动它。

## 6. 回滚

- **旧插件（2.1.0）对投影数据的读取**：`parseTaskResult` 只看上游本次响应；`buildQueryRequest` 只用 `ctx.taskId`（来自 `private_data.upstream_task_id`）；`listArtifacts` / `buildContentRequest` 只读 `detail.data[].download_url`、`images`、`storedImage`，这三个字段投影后都保留。同步任务的 `{storedImage, requestId, model}` 与旧版完全一致。
- **回滚后由旧版本轮询在途任务**：轮询成功时旧核心仍用上游响应体整体覆盖 `data`（旧版没有投影），之后取产物与改动前一致。新版本创建、尚未到终态的任务，其提交期 `data` 只有 `model`，在首个成功轮询前本来就没有产物可取，回滚不改变这一点。
- **本地回滚演练**（插件层）：用 `origin/develop` 的 2.1.0 插件源码读取 2.2.0 生成的提交数据与轮询数据，`parseTaskResult` 返回 `SUCCESS`，`buildQueryRequest` 正常，原始轮询体与投影后的轮询体都能列出 `image` 并解析出下载地址；提交期数据在非 SUCCESS 状态下返回空产物列表。日志见证据目录 `rollback-drill.log`。
- **回滚前的操作建议**：等在途图片任务跑完（分钟级）再回滚。演练只覆盖插件层；回滚 new-api 核心会同时撤掉提交点的投影，届时由旧插件写回完整上游响应，属于回滚前的既有行为。

## 7. 测试

| 测试 | 覆盖 |
|---|---|
| `wis-plugins/apinebula-connect`：`TestOneKilobyteModelUsesAsyncTaskWithAspectSize`、`TestGeminiNativeSubmitAndImmediateArtifact` | 插件同步与异步两条分支的最小 `taskData` |
| `service`：`TestProjectTaskPluginImageDataKeepsOnlyPollingAndArtifactFields` | 白名单字段保留、提示词回显与内联内容被剔除 |
| `service`：`TestProjectTaskPluginImageDataLeavesOtherTasksUntouched` | 非插件任务、视频动作、空动作逐字节不变 |
| `service`：`TestProjectTaskPluginImageDataBoundsOversizedInput` | 64 KiB 截断、超长 URL 丢弃、非对象输入存 `{}` |
| `service`：`TestBatchTaskPollingProjectsImageTaskData` | 批量轮询写入点投影，任务仍到 SUCCESS |
| `service`：`TestBuildTaskPluginViewReadsLegacyTaskDataShape` | 存量形状仍可读且读路径不改写 |
| `controller`：`TestExecuteTaskSubmissionProjectsImageTaskData` | 提交写入点：插件仍返回完整上游响应时，落库的也是投影结果 |
| `controller`：`TestApiNebulaConnectSubmitPollAndArtifact` | 提交与轮询落库均为投影结果，产物入库与 `GET /v1/tasks/{id}` 正常 |
| `controller`：`TestApiNebulaLegacyTaskDataStaysReadable` | 未投影的存量任务：视图、产物列表、取产物地址、状态查询均正常 |
| `controller`：`TestApiNebulaOversizedPollDataIsTruncatedWithoutFailingTask` | 超限轮询响应被截断，任务仍成功，首个产物仍可解析 |
