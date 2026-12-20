# WIS #83 / #88：任务级回执、结算台账与兜底扫描

> 适用：new-api 管线 G（通用任务插件中继）的异步任务、同步调用与提交结果未知的提交。
> 回答的问题是「这笔钱结清了没」。设计依据是工作空间 `evidence/.../wis79/evidence/vna/DESIGN.md` §2；
> 本文只写实现落在哪、怎么判定、怎么处置。

## 1. 一句话结论

调用方读一条回执，只看 `settlement.final`：`true` 表示这笔钱已经结清并且 new-api 为它背书，
`false` 表示还没结清或者 new-api 不背书（存量任务、待人工核对）。不要用金额、日志条数或 hold 状态去推断。

## 2. 回执契约

三条路由共用一个响应结构，`subject.kind` 区分主体。都挂在 `TokenAuth()` 下，归属按**令牌**校验。

| 路由 | 主体 | 定位方式 |
|---|---|---|
| `GET /v1/tasks/{task_id}/receipt` | 异步任务（`task`） | 任务 ID + 提交它的令牌 |
| `GET /v1/requests/{request_id}/receipt` | 同步调用（`request`） | `request_id` 取被查询那次调用的响应头 `X-Oneapi-Request-Id` |
| `GET /v1/task-submits/receipt?idempotency_key=<key>` | 提交（`submit_intent`） | 当前令牌所属用户下、同一幂等键、近 7 天的意向 |

- 幂等键走查询串：它可以含 `/`。
- 令牌归属：任务、同步调用与提交意向都只认发起它的令牌。别的用户与不存在统一为 404；同用户的别的令牌是 403。
  同步调用按它在途预占与消费日志里记下的令牌判定。没有记录令牌 ID 的记录（如任务的 `private_data.token_id` 为空）不归属任何令牌。
- `require=terminal|settled`：不满足时返回 409，而不是 200 加一个未决状态。不带 `require` 时，已存在的主体恒返回 200。
- 响应带 `Cache-Control: no-store`。回执响应上的 `X-Oneapi-Request-Id` 是这次回执请求自己的 ID，
  被查询对象的 ID 在响应体的 `subject.request_id`。
- 金额全部是 new-api 内部额度单位的整数，不换算。

### 2.1 响应

```json
{
  "object": "task_receipt",
  "subject": {"kind": "task", "id": "task_xxx", "request_id": "…", "idempotency_key": ""},
  "task": {"platform": "…", "action": "…", "status": "SUCCESS", "terminal": true, "finished_at": 1797000000},
  "settlement": {
    "state": "settled", "final": true, "authoritative": true, "kind": "charge",
    "pre_quota": 50000, "final_quota": 80000, "refund_quota": 0, "net_charged_quota": 80000,
    "clamped": false, "settled_at": 1797000003, "reason": "token_recalc",
    "record_id": 12, "revision": 1, "needs_review": false, "amount_source": "ledger",
    "attempts": 1, "next_retry_at": 0, "updated_at": 1797000003
  },
  "hold": {"hold_id": "task_xxx", "status": "released", "released_by": "settle", "released_at": 1797000003, "quota": 80000, "released_before_settle": false},
  "entries": [
    {"entry_id": "task_xxx#submit", "log_id": 836, "stage": "submit", "type": "consume", "quota": 50000, "created_at": 1797000000, "request_id": "…"},
    {"entry_id": "task_xxx#settle", "log_id": 837, "stage": "settle", "type": "consume", "quota": 30000, "created_at": 1797000003, "request_id": "…"}
  ],
  "attribution": {"account_id": "…", "biz_task_id": "…", "sub_task_id": "…", "feature_code": "…", "operation_code": "…"},
  "warnings": []
}
```

| 字段 | 说明 |
|---|---|
| `settlement.state` | 见 §3 |
| `settlement.final` | `state ∈ {settled, refunded, partial_refunded}` 且 `authoritative=true`。**调用方只认它。** |
| `settlement.authoritative` | `false` 表示由旧数据推导，new-api 不保证不再变动 |
| `settlement.kind` | `none` / `charge`（补扣）/ `partial_refunded`（退差）/ `refund`（全额退款） |
| `settlement.net_charged_quota` | 结算后的净实扣，等于结算完成后的 `tasks.quota`；未结清时为 `null` |
| `settlement.clamped` | 受限子 Key 的实扣超过预扣，被夹到预扣 |
| `settlement.reason` | 结算依据（如 `token_recalc`、`expression_error`、`per_call`）或转人工的原因。人工收口的行恒为 `manual_confirmed`，金额是人工核对后声明的净实扣 |
| `settlement.record_id` / `revision` | 台账行 ID / 尝试次数 |
| `settlement.amount_source` | `ledger` / `log` / `hold` / `task` / `derived` / `unavailable` |
| `hold` | 受限子 Key 的在途预占。`status=absent` 表示记录已不在（已释放的 hold 保留 7 天），不等于「未释放」 |
| `entries[].entry_id` | `{subject_id}#{stage}`，不依赖数据库自增 ID，是调用方去重用的回执 ID。`log_id` 可以为空。任务日志的阶段取日志上盖的 `billing_stage`（无归因时在 `other` 顶层，有归因时在 `other.wischoicer`），不靠日志顺序推断：提交日志被清理后结算条目仍是 `#settle`。本 PR 之前写的日志没有阶段：差额结算按 `actual_quota` 识别，其余按位置推断（见 §9 第 11 条） |
| `subject.idempotency_key` | 仅当主体是任务、且由一个已接受的提交意向创建、且该意向属于当前令牌时填提交时的幂等键；否则为空串 |
| `warnings` | 见 §3.2 |

同步调用没有 `task`（为 `null`）；提交回执在提交未被接受时 `task` 也是 `null`。

### 2.2 错误

错误体沿用中继路由的形状：`{"error": {"code": "…", "message": "…", "type": "invalid_request_error"}}`。

| 场景 | HTTP | `error.code` |
|---|---|---|
| 不存在，或不属于当前令牌的用户 | 404 | `task_not_found` |
| 同一用户、但不是当前令牌提交的 | 403 | `task_not_owned_by_token` |
| `require=terminal` 而未到终态 | 409 | `task_not_terminal` |
| `require=settled` 而结算未完成 | 409 | `task_not_settled` |
| 同步请求找不到任何记录（没有 hold、没有日志） | 404 | `request_not_found` |
| 该任务类型没有回执（管线 I 任务没有已应用的 `reserve` 台账行） | 404 | `receipt_unavailable` |
| 缺 `idempotency_key`、`require` 取值非法、任务 ID 或请求 ID 格式非法 | 400 | `invalid_request` |
| 同一幂等键命中当前令牌的多条提交意向 | 409 | `idempotency_key_ambiguous` |
| 读库失败 | 500 | `receipt_query_failed` |
| 令牌失效、用户禁用（`TokenAuth` 既有行为） | 401 / 403 | 既有错误体 |

调用方规则：凡是不是 200 的响应一律视为未决，绝不视为已结清。

## 3. 状态划分

### 3.1 异步任务（管线 G）

| `settlement.state` | 判定 | `final` |
|---|---|---|
| `not_terminal` | 任务未到终态 | false |
| `settled` | 终态台账 `applied`，方案为「无差额」或「补扣」 | true |
| `refunded` | 终态台账 `applied`，方案为「全额退款」 | true |
| `partial_refunded` | 终态台账 `applied`，方案为「退差」 | true |
| `pending` | 已终态，台账为 `pending`；或 `applying` 未超过 120 秒宽限期；或带标记却没有台账行（另给 `settlement_ledger_missing`） | false |
| `manual_review` | 台账 `manual_review`，或 `applying` 超过宽限期 | false |
| `legacy_derived` | 没有跟踪标记、也没有终态台账行（存量任务）。`authoritative=false`，金额由 `tasks.quota` 与日志推导 | false |

管线 I（图片任务处理器，平台 `wis_image`）直接读它自己的 `reserve` / `settle` / `refund` 台账行：终态与结算是同一事务，
`reserve` 已 `applied` 且任务终态即为 `settled` / `refunded` / `partial_refunded`。

### 3.2 警告 `warnings`

| 值 | 含义 |
|---|---|
| `hold_reclaimed_before_settle` | 受限子 Key 的 hold 在结算之前被孤儿回收。钱包正确；子 Key 额度少扣（回收是全额回补）。另给 `hold.released_before_settle=true` |
| `hold_still_active` | 结算已 final，hold 仍在途（不应出现，出现即需排查） |
| `refund_waived_legacy` | 存量任务早于 `TaskRefundLegacyCutoff`，旧系统明确不退款 |
| `failed_task_quota_retained` | 存量失败任务的预扣仍留在 `tasks.quota`，没有任何流程会退它 |
| `settlement_ledger_missing` | 带跟踪标记却没有台账行，兜底扫描找不到它 |
| `amount_unavailable` | 结算状态已知，但金额读不到（消费日志关闭、非受限提交没有 hold） |
| `logs_unavailable` | 日志库读失败。`entries` 为空，`final` 不受影响 |
| `duplicate_stage_entries` | 同一阶段出现多条日志（带标记的任务不应出现）。条目 ID 带序号后缀 |
| `settlement_plan_unreadable` | 终态台账的 `billing_snapshot` 无法解码。金额按 `amount_source=unavailable` 返回；`applied` / `manual_review` 的行按 `manual_review`、`needs_review=true`、`reason=plan_unreadable` 返回，由人工收口 |
| `submit_needs_review` / `submit_rejection_refund_untracked` / `submit_outcome_unrecorded` | 提交回执的三种非权威状态，见 §5 |

### 3.3 同步调用

同步热路径不为此增加任何数据库写入。回执由在途预占与消费日志推导（都只认 `source=sync` 的 hold）：

| 证据 | `state` | `final` |
|---|---|---|
| 有消费日志（日志在结算之后写） | `settled`，金额取自日志 | true |
| 没有 hold 也没有日志 | 404 `request_not_found` | — |
| hold `active` | `pending` | false |
| hold 以 `refund` 释放，没有日志 | `refunded`，金额 `unavailable` | true（见 §9 第 3 条） |
| hold 以 `settle` 释放，没有日志 | `settled`，`final_quota=null`、`amount_source=unavailable` | true |
| hold 以 `reclaim` 释放 | `unknown` | false |

日志库读失败时：有 hold 就由 hold 给出 `state` 与 `final`（`entries` 为空，带 `logs_unavailable`，以及按 hold 状态附加的 `amount_unavailable` 等），不返回 500；
连 hold 都没有就无从判断这次调用是否存在，返回 500 `receipt_query_failed`。

违规费在同一请求 ID 下追加一条消费日志，回执里是一条 `entry_id = {request_id}#violation_fee` 的独立条目。
异步任务的提交、结算、退款日志也带着提交请求的 ID，而提交日志在任务结清之前就写了，所以同步回执不读它们：
用任务的提交请求 ID 查同步回执得到 404 `request_not_found`，任务请用任务回执。

## 4. 结算台账

### 4.1 跟踪标记

提交时在 `TaskPrivateData` 写 `settlement_version: 1`（JSON 列，没有 DDL）。只有带标记的任务走新逻辑；
存量任务的行为一行不变，回执是 `legacy_derived`，兜底扫描不选取它们。

### 4.2 台账行

复用 `task_billing_ledger`，为每个带标记的任务建一行 `stage=terminal`（`(task_db_id, stage)` 唯一）。
`billing_snapshot` 是方案文档（`schema = wis.task_terminal_settlement/1`），记录阶段、种类、预扣额、目标额、依据与结果。

```mermaid
stateDiagram-v2
    [*] --> pending: 终态 CAS 之前建行
    pending --> pending: 写入方案（资金一定没动）
    pending --> applying: 认领（state=pending 上的 CAS）
    applying --> applied: 资金函数完成，回写核实
    applying --> pending: 第一步资金动作报错（没动钱），退避重试
    applying --> manual_review: 钱已动而回写未完成，或重试用尽
    applying --> manual_review: 超过 120 秒未结束（扫描）
    pending --> manual_review: 扫描无法判定
    manual_review --> applied: 人工确认资金已处理，并声明净实扣
    manual_review --> pending: 人工确认资金没动过，交扫描执行
    applied --> [*]
```

| 台账状态 | 资金是否可能已动 |
|---|---|
| `pending` | 一定没有 |
| `applying` | 不确定 |
| `applied` | 已完成 |
| `manual_review` | 不确定，不再自动动钱 |

**认领栅栏（`attempt_count`）**：每次 `pending → applying` 的认领把 `attempt_count` 加一，它永不归零。
`applied` / 退避回 `pending` / 转 `manual_review` 的每次推进都以 `state` 与认领时的 `attempt_count` 为条件：
行被超期扫描转进人工核对、又经人工交回并被新 worker 重新认领之后，老 worker 晚到的 finish / defer / 转人工都匹配不到这一行，
不会覆盖新认领的状态。`funds_untouched` 交回 `pending` 不重置 `attempt_count`，新的重试预算从交回时的计数起算（记在方案的 `retry_base`）。
执行者认领成功后按 ID 回读 `attempt_count` 作为自己的 attempt，不用列出行时的副本——副本可能已经落后一次「认领 → 延后」。
回读失败就不动钱：行停在 `applying`，由超期扫描转人工。

**方案里的 `funding_step`（绑定认领轮次 `funding_attempt`）**：资金函数调用**之前**，执行者先用带认领轮次条件的更新把标记写成
`moving`；这次写入失败就不动钱。资金函数返回后由同一轮的收尾改写结果：`moved` = 资金函数已返回成功（含返回后回写/释放核实失败）；
`not_moved` = 第一步资金动作报错（退避时写回）、重试用尽，或人工确认本轮没动过；空 = 本轮还没有开始资金步骤
（标记属于更早一轮的，按空处理：它对当前轮次不构成任何说法）。因此「钱已动」的行最差也是 `moving`，不可能说自己是 `not_moved` 或空。
`funds_untouched` 只接受当前轮次为空或 `not_moved` 的行；`moving` 与 `moved` 一律 409。复核列表展示的也是按当前轮次解释后的值。
方案信息以 JSON 为准，升级后仍可读。代价：进程恰好死在「写入 `moving`」与资金调用之间时，这一行只能 `funds_handled` 收口（人工退款），
窗口是相邻的两次写入。

### 4.3 终态收尾的调用点

| 入口 | 建行时机 | 说明 |
|---|---|---|
| 轮询终态（单任务、批量、连续失败转失败） | 终态 CAS 之前 | 建行失败则本轮不推进终态，下一轮重试 |
| 超时扫描 | 终态 CAS 之前 | 同上 |
| 批量失败（上游任务 ID 为空、渠道信息读取失败） | 批量更新之前 | 原先既不退款也不记日志；现在建行并走同一条收尾。批量更新只改 `status NOT IN (SUCCESS, FAILURE)` 的任务，不覆盖并发到达的 SUCCESS；更新后重读任务行，只有确实为 FAILURE 的才按失败结算，行已到终态（或任务行缺失）的不再按失败处理 |
| 提交即终态 | 与任务行同一事务 | 没有终态 CAS；提交请求结算完置 `applied`，结算失败直接转人工。回执的预扣额取补扣之后、结算之前的预占额 |
CAS 赢家：算出方案 → 写入台账（仍是 `pending`）→ 置 `applying` → 调用既有资金函数 → 置 `applied`。
执行前核对 `tasks.quota` 仍等于方案记下的预扣额；不相等说明有别的路径动过这笔钱，不执行，转人工（`plan_quota_mismatch`）。
资金动作只经 `RecalculateTaskQuota` / `RefundTaskQuota` / `settleStrictTaskTokenQuota`，它们的内部实现没有改动。

### 4.4 失败分流

只重试「第一步资金动作就报错」的失败，因为那时确定没有动钱。上限 5 次（含第一次），
第 n 次失败后等 `30 × 2^(n-1)` 秒（30、60、120、240）再由扫描重试。

资金调用**之前**先把 `moving` 写进台账（带认领轮次条件），写不进去就不动钱——这是「钱动了而回写没落库」不可重放的前提。
`moving` 的行超期转人工后，系统已无法判断钱是否已落，只能人工收口；代价见 §9 第 10 条。

| 方案 | 失败点 | 钱动了吗 | 处置 |
|---|---|---|---|
| 全额退款 | 资金退款报错 | 没有 | 重试 |
| 全额退款 | 没有预扣可退（预扣额 0），hold 释放或读回失败 | 没有（hold 的释放是一个事务里的 CAS，失败即什么都没改） | 重试 |
| 全额退款 | 资金已退，`tasks.quota` 回写失败 | 动了 | 转人工（`funds_moved_writeback_incomplete`） |
| 全额退款 | 资金已退，受限子 Key 的 hold 释放失败或读不回来 | 动了 | 转人工（`hold_release_incomplete`） |
| 差额结算 | 资金调整报错 | 没有 | 重试 |
| 差额结算 | 有效资金差额为 0（实际额等于预扣额，或受限子 Key 夹到预扣额） | 没有（`RecalculateTaskQuota` 只释放 hold） | 只释放 hold；hold 释放或读回失败可重试 |
| 差额结算 | 资金已调整，`tasks.quota` 回写失败 | 动了 | 转人工 |
| 差额结算 | 资金已调整，受限子 Key 的 hold 释放失败或读不回来 | 动了 | 转人工（`hold_release_incomplete`） |
| 无差额 | hold 释放报错或读不回来 | 没有 | 重试 |
| 任意 | 重试用尽 | — | 转人工（`retries_exhausted`，方案记 `funding_step=not_moved`） |

`hold_release_incomplete` 只在资金步骤已成功（钱已进入钱包或订阅）后 hold 仍未释放时出现；有效资金差额为 0 的差额结算与按次计费只做幂等的 hold 释放，失败一律可重试。
重试的分流依据是资金函数本身的返回，而不是原因分类：资金函数返回成功即记 `funding_step=moved`，此后任何核实失败都只转人工，不再自动重放。

日志写入失败与非受限 Key 的令牌额度增量调整失败（既有行为只记日志）不改变资金结果，不参与分流；后者不在 NA-3 的保证范围内（见 §9）。

### 4.5 受限子 Key 的终态结果（C17 / C18 的替代口径）

受限子 Key（`strict_quota_cap`）在终态时是否已按实际消费结清，不在方案 JSON 里另存一份严格结算结果：
结果由 `token_quota_holds` 行的 `status` / `released_by`（`settle` / `refund` / `reclaim`）与 `task_billing_ledger` 行的状态共同表达。
回执与扫描只读这两处（回执的 `hold` 字段即 hold 表的投影），方案只记录结算动作本身（`kind`、金额、`funding_step`）。
该口径已由协调者确认；hold 行过 7 天保留期被清理后，回执的 `hold.status=absent`，最终性仍只看台账。

## 5. 提交回执

| 意向状态 | `state` | `authoritative` | 说明 |
|---|---|---|---|
| `unknown` | `submit_unknown` | true | 上游可能已接收、应答丢失。钱包保留预扣等人工核对，没有任务行也没有日志。带 hold 的状态与金额 |
| `accepted` | 任务回执 | — | `subject.kind=task`，调用方改用任务回执 |
| `rejected` | `refunded` | false | 上游明确拒绝，预扣在提交请求里退回；退款不在台账里，new-api 不为它背书 |
| `recording` | `pending` | false | 提交仍在进行，或进程在记下结果之前退出；没有谁会再推进它 |

意向的 `token_id` 列出现之前写入的行不归属任何令牌，对谁都按 404 处理。
未知提交的意向在 `public_task_id` 里保留提交时预生成的公开任务 ID（即 hold ID），供回执读到在途预占。
同键回收一条被拒绝（`rejected`）的意向时，`token_id` 与 `created_at` 都更新为这次提交的值：回执归属与 7 天时间窗从这次提交起算，
`public_task_id` / `upstream_task_id` / `failure_category` 清空。查询走覆盖索引 `idx_task_submit_intent_receipt (owner_user_id, idempotency_key, created_at, token_id)`。
任务回执的 `subject.idempotency_key` 由任务的 `public_task_id` 反查已接受（`accepted`）的意向得到，且只在意的 `token_id` 等于调用令牌时填。

## 6. 兜底扫描

master 节点每 60 秒一轮，防重入，每轮最多 200 行（超期 `applying` 与到期 `pending` 共用这个上限）。只查台账的 `terminal` 行（走 `state` 索引），不扫 `tasks` 表。
建行后 30 秒内的行留给轮询协程。两个 master 节点同时扫到同一行时，认领是 `state=pending` 上的 CAS，
只有一个能执行资金动作，另一个读到行已离开 `pending` 后跳过。超期 `applying` 的转人工写入同样带认领轮次条件：
行在扫描列出与写入之间被重新认领的，本轮跳过（告警由它自己的收尾路径负责），不会把正在正常执行的新一轮踢进人工核对。
`pending` 的转人工写入同样带轮次条件。读库或写台账错误计入 `failed`，不报成 `sent_to_review`。

| 台账 | 任务 | 扫描动作 |
|---|---|---|
| `pending`，方案已写入 | 任意 | 执行方案。资金一定没动过 |
| 无方案 | `FAILURE`，`tasks.quota == 0` 或有全额退款证据 | 只记账：置 `applied`，依据 `reconciled_by_scan` |
| 无方案 | `FAILURE`，`tasks.quota > 0`，带跟踪标记 | 方案 = 全额退款，执行 |
| 无方案 | `FAILURE`，`tasks.quota > 0`，标记已丢 | 转人工（`rollback_window_unverified`）。旧版本可能已经动过钱，不凭台账停在这里就退款 |
| 无方案 | `SUCCESS`，按次计费 | 只记账，并幂等释放 hold |
| 无方案 | `SUCCESS`，可能产生差额 | 转人工（`usage_result_lost`）：轮询结果已丢，无法重算 |
| 提交阶段的行（`phase=submit`） | 任意 | 扫描无法执行；超过 120 秒转人工（`submit_settlement_unfinished`）。这类行只能人工收口，见 §7.3 |
| 快照无法解码（`billing_snapshot` 损坏） | 任意 | `pending` 转人工（`plan_unreadable`）；`applying` 超期时把坏文档替换成可读的默认文档后转人工（`applying_stuck`），行不会卡在 `applying` |
| `applying` 超过 120 秒 | 任意 | 转人工并告警，不动钱（`applying_stuck`） |
| `manual_review` | 任意 | 不动，等人工处理；有待处理项时持续提醒 |

「全额退款证据」= 受限子 Key 的 hold 已以 `refund` 释放，或存在该任务不带 `actual_quota` 的 refund 日志。
只用于回滚窗口这种双重故障；正常运行不依赖它。

## 7. `manual_review` 处置手册

### 7.1 发现

告警落固定 key 的错误日志（`common.SysError`），按下面两个 key 检索：

| key | 含义 |
|---|---|
| `task_settlement_manual_review: ledger_id= task_db_id= task_id= user_id= quota= reason= attempts=` | 有一行刚转人工（`[SYS]` 行） |
| `task_settlement_review_pending: count=N` | 仍有 N 行待处理。数量变化时立即提醒，否则每 15 分钟一次 |
| `task_settlement_late_funding: ledger_id= task_db_id= task_id= user_id= attempt= kind= pre_quota= final_quota=` | 一个被赶下台的 worker 的资金调用事后落账了：这笔钱不在它自己的台账写入里，按流水对账 |
| `task_settlement_snapshot_unreadable: ledger_id= task_db_id= task_id= user_id= state=` | `applied` 行的方案 JSON 损坏：它不在待处理列表里，凭告警里的台账 ID 提交 `funds_handled` 重写成可读文档 |

选日志而不是系统通知的理由：既有通知通道（`notifyAdmins`）面向管理员个人的邮件 / webhook / Bark / Gotify，
需要每个管理员在控制台逐项开启，没有控制台开关就到不了任何人；也没有可回查的记录。
计费转人工必须零配置即可发现、可回查，所以用固定 key 的结构化日志，由现有的日志检索与告警订阅。

### 7.2 核对

`GET /api/task-settlement-reviews?page=1&pageSize=50`（root）列出待处理项：台账 ID、任务 ID、用户、金额、
转人工原因、上次错误、阶段（`phase`）、尝试次数、时间、方案种类与金额、`fundingStep`、`planUnreadable`（快照无法解码时为 `true`，`reason` 报 `plan_unreadable`）。
读库失败返回 500，不是 200 加空列表；单条坏快照不会让整个列表失败。按 `reason` 分三类：

| `reason` | 资金状态 | 核对什么 |
|---|---|---|
| `retries_exhausted` | 没动钱（每次都倒在第一步） | 钱包 / 订阅 / hold 为什么连续报错；修复后可回到扫描 |
| `funds_moved_writeback_incomplete`、`hold_release_incomplete` | 钱已动，回写没完成 | 对照用户额度流水与该任务的日志，确认实际结果，必要时人工补齐 |
| `applying_stuck`、`submit_settlement_unfinished`、`usage_result_lost`、`rollback_window_unverified`、`plan_unreadable`、`task_missing` | 不确定 | 对照用户额度流水、hold 记录、任务日志判断资金动没动、动了多少。`plan_unreadable` / `task_missing` / `usage_result_lost` 通常只能用 `funds_handled` 收口。`applying_stuck` 且列表 `fundingStep=moving` 的行：原 worker 可能还卡在资金调用里，**先确认执行节点已不在运行**（重启记录 / 时间远超资金路径的数据库超时），再对照流水收口，见 §9 第 9 条 |
| `plan_quota_mismatch` | 不确定 | 执行方案前发现 `tasks.quota` 与方案记下的预扣额不一致：有别的路径动过这笔钱。确认实际结果 |

列表的 `fundingStep` 是按当前认领轮次解释后的值：`moving`（本轮已开始、结果未知）、`moved`（本轮资金函数已返回成功）、
`not_moved`（本轮确认没动）、空（本轮还没开始；更早轮次留下的标记不构成对本轮的说法）。告警行里的 `quota` 与 `attempts` 分别是
方案记下的预扣额与失败的那次尝试，再看回执的 `hold` 与 `entries`，最后对用户额度流水。

### 7.3 处置

`POST /api/task-settlement-reviews/{ledger_id}/resolutions`（root），请求体 `{"decision": "…", "net_quota": N, "note": "…"}`。
端点只记录人工结论，自己不动钱；每次处置连同 `net_quota` 写审计。

| `decision` | 含义 | 请求体 | 结果 |
|---|---|---|---|
| `funds_handled` | 人工确认资金已处理完毕（含人工补齐之后），或认定这笔钱无需再动 | `net_quota` 必填：核对后这笔任务最终的净实扣（内部额度单位） | 台账置 `applied`，回执随之 `final=true` |
| `funds_untouched` | 人工确认资金没动过 | — | 台账置回 `pending`，交给扫描执行；只在下面三个条件同时满足时接受，否则 409 |

人工收口的金额取自 `net_quota`，不取自方案：操作者可能没有按方案做（例如核对后认定这笔钱应当照收）。
回执按「预扣额」与 `net_quota` 的关系给出 `refunded` / `partial_refunded` / `settled`（`kind` 为 `none` 或 `charge`），
`reason=manual_confirmed`，`net_charged_quota` 即 `net_quota`。new-api 为这个数背书的依据是操作者的核对与审计记录。

`funds_untouched` 的接受条件（不满足时返回 409，行留在待处理，调用方应改用 `funds_handled` 收口）：

1. **当前认领轮次确定没动钱。** 以「方案的 `funding_step` 绑定的轮次 = 行的当前轮次」解释后的值判断：`moving`（本轮已开始资金步骤、结果未知）
   返回 409 `the funding step of this attempt started and its outcome is unknown; close it as funds_handled`——只有对照钱包流水之后才能收口；
   `moved` 返回 409 `the settlement already moved funds; close it as funds_handled`——重放这份方案会再动一次钱。更早轮次留下的标记不参与判断。
2. **不是提交阶段的行**（`phase=submit`，见下文）。
3. **扫描能执行。** 有方案且与任务行额度一致时直接保留；无方案但能从任务行推导时写入可执行方案（`FAILURE` → 全额退款；按次计费的 `SUCCESS` → 只释放 hold）；
   方案与任务行额度不一致（`plan_quota_mismatch`）时以任务行当前额度重新对齐预扣额。任务行已不存在，或成功任务需要轮询用量结果（`usage_result_lost`）而拿不到时返回 409
   `the sweep has no settlement it can execute for this row; close it as funds_handled`——这样的行交回 pending 只会再转回待处理。

接受后：方案里记 `funding_step=not_moved`（绑定当前轮次）、清空 `review_reason`，人工结论（`manual_resolution`，含 `note` 与操作者）保留在方案文档里，
扫描执行完成写回结果时也保留它。`attempt_count` 不归零（认领栅栏令牌，见 §4.2），新的重试预算从交回时的计数起算（`retry_base`）；
下一轮认领后、动钱之前会写入它自己的 `moving` 标记，所以交回时写的 `not_moved` 不会被误当成后面轮次的事实。
`plan_unreadable` 的行按无方案处理，按条件 3 推导可执行方案（`FAILURE` 常可推导）或 409。
只有 `manual_review` 状态的行能被处置，重复处置返回 409。例外：`applied` 且快照损坏的行不在待处理列表里，
回执的 `record_id` 就是台账 ID，对它提交 `funds_handled` 会把坏文档重写成操作者声明的可读文档（同时有 `task_settlement_snapshot_unreadable` 告警）。

**提交阶段的行只能用 `funds_handled` 收口**（含 `submit_settlement_failed`、`submit_settlement_unfinished`）：它的方案只能由
创建它的那次提交请求执行，请求结束后没有任何自动路径会接手，`funds_untouched` 只会让它在「待处理」与「扫描」之间来回。
对这类行提交 `funds_untouched` 返回 409，行留在待处理。处置步骤：对照用户额度流水与该任务的提交日志确认实际扣了多少，
需要退的钱在钱包 / 订阅 / 子 Key 上人工退掉，再用 `funds_handled` 声明最终的净实扣。

## 8. 回滚

回滚 = 重新部署上一版镜像，没有运行时开关。回滚代码不回滚数据：`task_submit_intents.token_id` 列与
`idx_task_submit_intent_receipt` 索引留在库里，旧版本不认识它们也不受影响。

| 回滚后 | 结果 |
|---|---|
| 新版本留下的终态台账行 | 旧版本不读不写。停在 `pending` / `applying` 的行在旧版本下不会收敛 |
| 新版本创建、尚未终态的任务 | 旧版本按原逻辑轮询并结算。旧版本整行写回任务时会抹掉 `private_data.settlement_version`（它不认识这个字段） |
| 新版本提交即终态、结算已完成的任务 | 已 `applied`，不受影响 |
| 受限子 Key 的在途预占 | 超时仍由 2 小时孤儿回收处理（两版逻辑相同） |

**切回新版本后如何收敛**：扫描只看台账，所以旧版本结算过的任务分两种。

- 旧版本把任务推到终态（原先没有台账行）：任务没有标记、没有台账行，回执是 `legacy_derived`，扫描不选取。与存量任务同等对待，不会重复动钱。
- 新版本已经建了台账行、旧版本随后结算了它：标记已被整行写回抹掉。扫描看到 `pending` 且无方案，按 §6 处理——
  `FAILURE` 且 `tasks.quota == 0` 或有退款证据的只记账；`FAILURE` 且 `tasks.quota > 0` 的转人工而不是退款
  （旧版本可能已经调整过金额）；`SUCCESS` 按次的只记账，其余转人工。

回滚前先等在途任务跑完，可以完全避开第二种情况。

## 9. 已知缺口

1. **响应丢失的同步调用没有锚点。** 请求 ID 由 new-api 生成并通过响应头返回，客户端收不到响应就拿不到 ID。
   本期不做客户端指定请求 ID。调用方按「未知结果」转人工核对。
2. **同步调用「响应已发、结算未做」时崩溃没有持久痕迹。** hold 两小时后被回收并回补子 Key，钱包侧预扣留下。本期不修。
3. **同步调用退款时资金来源退款失败识别不了。** `BillingSession.Refund` 先以 `refund` 释放 hold，再退资金来源，
   后者失败只记日志。回执看到 hold 以 `refund` 释放就报 `refunded`，这是现行代码能给出的最强证据。
4. **任务行落库失败但响应已写出**（原生流式协议）：有扣款、有日志、没有任务行，拿不到任务回执。只能人工对账。
5. **多版本并存窗口内标记可能丢失。** 新旧版本同时运行时，旧节点整行写回新任务会抹掉跟踪标记，
   该任务随后按存量任务处理（回执 `legacy_derived`）。单实例滚动替换的窗口只有秒级。
6. **令牌额度的增量调整失败不在 NA-3 分流内。** `taskAdjustTokenQuota` 内部写失败只记日志（既有行为），资金与台账按已结清处理；
   回执的 `final` 不为子 Key 余额背书，与旧路径一致。非受限 Key 与受限子 Key 的 `strictTaskTokenSettledEarlier` /
   `strictTaskTokenNotHeld` 两种结局都走这个调用，同样只记日志。
7. **旧版本没有 `logs.request_id` 的任务日志只能回退查找。** 结算 / 退款日志在本次改动前没有 `request_id`；回执按 `other.task_id`
   在空 `request_id` 的 consume / refund 日志里回退查找（单次最多 500 条）。任务 ID 含 `%`、`\`、引号等字符时跳过回退；
   这些日志的条目 `request_id` 为空。按请求 ID 已经找到该任务任一条结算 / 退款日志时跳过回退；否则回退限定在
   `[提交时间 − 60s, max(结束时间, 提交时间) + 73h]` 的时间窗里（走 `idx_created_at_type`，`other LIKE` 只算窗内的行；
   73h 覆盖 72 小时的超时扫描），`submit_time` 为空的任务不做回退——证据缺失时按「转人工」方向处理，不会自动动钱。
8. **管线 I 早于本次改动写入的任务没有提交请求 ID 与归因。** `private_data.submit_request_id` / `wischoicer` 是本次补进投影的；
   那之前创建的图片任务回执 `subject.request_id` 为空、无 `attribution`，日志条目按 `other.task_id` 回退查找。
9. **栅栏管不到资金调用本身。** 台账的每次推进都以认领轮次为条件，但资金函数是一次普通的数据库调用：原 worker 卡在资金调用里
   超过 120 秒时，行会先被超期扫描转成 `applying_stuck`（标记 `moving`，`funds_untouched` 被拒），此后原 worker 的调用才落账。
   系统判断不了这笔钱，只有操作者能：等执行节点确定不再运行后对照钱包流水，用 `funds_handled` 收口。若收口之后那笔调用才落账，
   会有 `task_settlement_late_funding` 告警指明金额。资金路径的数据库调用没有语句级超时（不加运行时开关，不改资金函数），
   「确定不再运行」以进程重启 / 部署记录为准。
10. **写入 `moving` 与资金调用之间进程被杀的行只能人工收口。** 这是把标记挪到资金调用之前的 fail-closed 代价：系统证明不了
    「本轮没动过」，就不接受 `funds_untouched`。窗口是相邻的两次写入。
11. **旧日志的 `entry_id` 仍有一条按顺序推断的兜底。** 带 `billing_stage` 的日志（本 PR 之后写的）不靠顺序；盖阶段之前写的差额
    结算日志按 `other.actual_quota` 识别为 `#settle`；两者都没有的 consume 日志按「第一条 consume 是提交」推断——提交日志被
    清理后条目名会变。只影响存量任务（回执 `legacy_derived`，`authoritative=false`）。

## 10. fee-read 明细

`FeatureUsageDetailItem` 增 `log_id` 与 `task_id`（`other.task_id`；同步调用没有任务，为 `null`）。
fee-read（`/api/internal/wischoicer/fees/:id/details`，含独立只读进程）的投影另带 `request_id` 与 `upstream_request_id`；
客户侧 self 接口继续按 WIS-514 裁剪这两个字段。settle / refund 日志的 `logs.request_id` 列补上了提交时的请求 ID，
按它就能查到一个任务的全部日志。
