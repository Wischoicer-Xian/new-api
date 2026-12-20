# 预检报价接口 `POST /api/preflight-quote`（fork 自有）

> 适用：Wischoicer 的 new-api fork。图片报价由 WIS-460 引入，文本报价由 Wischoicer-Xian/wischoicer-workspace#83（N1）引入。
> 调用方是 wischoicer-user 的门面（`TokenPlatformAdminProxyService`），最终使用方是 content-workstation（下称 CW）。
> 实现：`controller/quote.go`、`service/quote.go`、`service/request_preconsume_estimate.go`；测试见文末。

## 1. 共同约定

- **鉴权**：`middleware.AdminAuth()`。门面用内部服务令牌换取 admin token 后调用；用个人或企业 PAT 调用需要 `billing:read`。
- **不产生资金与额度副作用**：报价不预占、不扣费、不写消费日志。钱包、子 Key 余额、订阅已用量与在途预占在报价前后恒等。读路径上的 getter 在 Redis 未命中、数据库读取成功时会异步回填缓存，并可能写系统日志；缓存回填属于读路径的既有行为，不是额度变更。
- **金额单位**：new-api 内部额度，`500000` = 1 美元，整数。
- **不是 200 的情况见第 5 节**。其余情况一律 HTTP 200，结果在 `data` 里，阻断与否由调用方按 `can_start` 与 `reason` 决定。
- 请求体里没有识别的字段被忽略。

## 2. 图片报价（WIS-460，行为不变）

请求体里**没有 `text` 成员**（缺省或为 `null`）时走图片报价，请求解析与响应与 N1 之前逐字节一致。

| 字段 | 必填 | 说明 |
|---|---|---|
| `user_id` | 是 | 企业主账号在 new-api 里的用户 ID |
| `body` | 否 | `/v1/images/generations` 或 `/v1/images/edits` 的请求体镜像，非空时优先 |
| `headers` | 否 | 真实请求头镜像，tiered 表达式的 `header()` / `param()` 会读 |
| `model` `prompt` `size` `quality` | 否 | 没有 `body` 时用来构造图片请求 |

调用方现在会在请求体里带 `promptTokens`、`maxTokens`，图片报价不读它们。它们**不会**触发文本报价，文本报价只由 `text` 触发。

## 3. 文本报价（#83 N1）

给将要发出的那一次 `/v1/chat/completions` 调用报价。请求体里出现 `text` 成员即按文本报价，图片字段全部忽略。

```json
{
  "user_id": 7,
  "headers": {"X-Request-Id": "…"},
  "text": {
    "model": "qwen3.6-flash",
    "messages": [
      {"role": "system", "content": "<固定系统指令>"},
      {"role": "user", "content": "<Skill 正文与用户原始描述>"}
    ],
    "max_tokens": 512
  },
  "token_strict_quota_cap": true,
  "sub_key_token_id": 123
}
```

| 字段 | 必填 | 说明 |
|---|---|---|
| `user_id` | 是 | 同上。分组、计费偏好、钱包与订阅按这个用户取 |
| `text` | 是 | 将要发给 `/v1/chat/completions` 的请求体原文，JSON 对象，见 3.1 |
| `headers` | 否 | 真实请求头镜像，tiered 表达式的 `header()` 会读 |
| `token_strict_quota_cap` | 否，默认 `false` | 为 `true` 时按受限子 Key 的口径报价，预扣额计入输出上限 |
| `sub_key_token_id` | 否 | 传入时读取这把子 Key，它必须属于 `user_id`。受限收紧以它的余额为预算，并预判它自己的额度是否足够 |
| `model` | 否 | `text` 里没有 `model` 时用它；两处都有且不一致时报 400 |

`model`、`prompt`、`size`、`quality`、`body`、`promptTokens`、`maxTokens` 在文本报价里被忽略。

### 3.1 `text` 的两种写法

**A. 带请求体（推荐）**

`text` 就是 chat 请求体本身，与真实调用要发的字节相同。new-api 用与真实预扣**同一个解码器**解它、**同一份文本**、**同一个估算器**数 prompt token，所以报价的输入与真实预扣逐字节一致。

- 支持 OpenAI chat completions 格式的文本部分：`content` 为字符串或 `type: text` 的分段、`tools`、历史 `tool_calls`。
- 不支持图片、音频、文件、视频分段，带它们回 400。
- 不能同时带 `prompt_tokens`。
- `max_tokens` / `max_completion_tokens` 可选，上界与中继入口相同（`1073741823`，即 `common.MaxQuota / 2`），超过回 400。

**B. 只给 token 数（回退）**

`text` 没有 `messages`、只有 `prompt_tokens` 时，new-api 直接采用调用方给的数，公式不变。token 数不是 new-api 数出来的，调用方要自己保证口径。

```json
{"user_id": 7, "model": "qwen3.6-flash", "text": {"prompt_tokens": 640, "max_tokens": 512}}
```

`prompt_tokens` 取值 0 到 524288。CW 按 UTF-8 字节数估 token 时会高出数倍，把余额刚够的账号误判成额度不足，所以带 Skill 的转写应当用写法 A。

### 3.2 与真实预扣同一口径

真实路径 `relay.PrepareRequestBilling` 与报价共用两段代码：

| 步骤 | 共用的函数 | 说明 |
|---|---|---|
| 数 prompt token | `service.EstimateRequestToken` | 分词器按 `text.model` 选。`CountToken` 关闭时为 0，与真实预扣一致 |
| 定价与受限收紧 | `service.EstimateRequestPreConsume` | `ModelPriceHelper` 之后跑 `ApplyStrictQuotaCap`，tiered 表达式在收紧后重算 |

| Key 类型 | 比率计价（`ratio`） | 按次计价（`per_request`） | tiered 表达式（`tiered_expr`） |
|---|---|---|---|
| 非受限 | prompt token × 预扣倍率 × 模型倍率 × 分组倍率，不含输出 | 按次价 × 分组倍率 | 表达式以 `C = 0` 求值 |
| 受限 | 上面的输入预扣，加 `输出上限 × 输出倍率 × 模型倍率 × 分组倍率` | 按次价 × 分组倍率，输出不进预扣 | 表达式以 `C = 输出上限` 求值 |

受限口径下输出上限的取法，与 `ApplyStrictQuotaCap` 是同一份逻辑：

- 请求带了 `max_tokens`：不超过可支付上限就用请求值，超过就夹到可支付上限。
- 请求没带：注入 `min(可支付上限, 模型默认输出上限)`。模型默认输出上限是 `claude.default_max_tokens`（按模型配置，未配置取 `default`，初始值 8192）；配置成 0 或负数时回落到常量 `1073741823`（`common.MaxQuota / 2`）。
- 显式写 0 表示不产生输出，保持原样，不注入。
- 可支付上限由子 Key 余额扣掉输入预扣后反推。子 Key 连输入加一个输出 token 都付不起时，真实预扣在这里拒绝，报价报 `insufficient_token_quota`。

关于 `token_strict_quota_cap` 与 `sub_key_token_id`：

- 只传 `token_strict_quota_cap=true`：按受限口径报价，但不知道是哪把子 Key，**不收紧**输出上限。真实余额不足时实扣会比报价低，或者被拒绝。
- 传了 `sub_key_token_id`：受限与否以这把子 Key 的策略位（`strict_quota_cap`）为准，与真实路径鉴权时读到的一致；余额不足预扣额时报 `insufficient_token_quota`（真实路径在这里回 403 `pre_consume_token_quota_failed`）。
- 两者都传：任一为受限即按受限口径。

子 Key 余额以鉴权与预占实际使用的来源为准：

| 环境 | 余额来源 |
|---|---|
| Redis 关闭 | 数据库 |
| Redis 开启、缓存命中 | 缓存里的余额。批量更新模式下数据库会落后，以缓存为准 |
| Redis 开启、缓存未命中 | 照真实读取路径用数据库快照初始化缓存后再读；批量更新模式下先把已入队、还没落库的增量补进快照 |
| Redis 开启但读不到（Redis 出错，或元数据变更的围栏期内缓存不写入） | 回 500 `internal_error`，不拿可能已经落后的数据库余额去猜 |

**金额为 0 的付费请求不是免费。** 真实预扣照样建计费会话并做准入：钱包要有正余额，走订阅时订阅至少预占 1（令牌也先预占 1）。报价照常判定，`can_start` 与真实预扣一致。订阅出资时真实路径的预扣额是 `subConsume = max(预扣额, 1)`，金额为 0 的请求也预扣 1，报价的 `required_quota` 同样是 1；钱包出资时 `required_quota` 是预扣额本身（金额为 0 时是 0）。只有真实预扣认定的免费模型（`quota_setting.enable_free_model_pre_consume` 关闭，且模型或分组价格为 0）才整段跳过准入，回「免费模型，可直接调用」。

### 3.3 响应

```json
{
  "data": {
    "can_start": true,
    "reason": "ok",
    "required_quota": 310,
    "current_quota": 50000000,
    "required_display": "＄0.000620",
    "current_display": "＄100.000000",
    "message": "额度充足，可以调用",
    "funding_source": "wallet",
    "quote_kind": "text",
    "prompt_tokens": 21,
    "pricing_mode": "ratio",
    "includes_output_tokens": true,
    "default_max_tokens": 300,
    "max_tokens_source": "affordable_bound"
  }
}
```

前 8 个字段与图片报价相同。`quote_kind` 在文本报价里一定输出。后 5 个字段（`prompt_tokens`、`pricing_mode`、`includes_output_tokens`、`default_max_tokens`、`max_tokens_source`）在定价完成后输出（包括 0 和 false）：`ok`、`insufficient_user_quota` 与余额不足的 `insufficient_token_quota` 都带齐。还没算出计价方式就返回的文本报价只有 `quote_kind`，不带这 5 个字段：`insufficient_token_quota` 里连输入加一个输出 token 都付不起的路径、`model_price_not_configured`，以及 500 `internal_error`（读用户、读子 Key、估算缺省输出上限等技术失败）。定价完成后才发生的资金判定技术失败（500 `internal_error`）照常带这 5 个字段。

| 字段 | 取值 | 说明 |
|---|---|---|
| `quote_kind` | `text` | 便于调用方确认走了新口径 |
| `prompt_tokens` | 整数 | 参与报价的 prompt token 数，写法 A 是 new-api 的估算结果，写法 B 是调用方给的数 |
| `pricing_mode` | `per_request` / `ratio` / `tiered_expr` | 模型的计价方式 |
| `includes_output_tokens` | 布尔 | 预扣额是否随输出上限变化。受限子 Key 且计价受输出影响时为 `true`：比率计价且不是按次价、模型倍率大于 0；tiered 表达式以 `C = 输出上限`、`Len = prompt + 输出上限` 求值，引用了 `c` 或 `len`（含档位条件与未命中的分支）时为 `true`，只看 `p` 或按次价叶子（不引用 `c` 与 `len`）时为 `false`。非受限、显式 0、免费模型都是 `false` |
| `default_max_tokens` | 整数 | 请求没有带输出上限时 new-api 会注入的值（按当时的子 Key 余额与模型默认输出上限算出来，与请求是否带了 `max_tokens` 无关）；不注入（非受限、免费模型、显式 0）时为 0 |
| `max_tokens_source` | `request` / `model_setting` / `affordable_bound` / `fallback` | 生效的输出上限从哪来，见下 |

`max_tokens_source`：

| 取值 | 含义 |
|---|---|
| `request` | 用的是请求带的值，包括显式的 0 |
| `model_setting` | 请求没带，注入了 `claude.default_max_tokens` |
| `affordable_bound` | 子 Key 余额付不起请求的或默认的输出上限，夹到了可支付上限 |
| `fallback` | 请求没带，模型默认输出上限未配置或非正，注入了常量 `1073741823`（`common.MaxQuota / 2`） |
| 缺省 | 请求没带，new-api 也不注入（非受限 Key，或免费模型） |

本次调用实际生效的输出上限：`max_tokens_source` 为 `request` 时是请求带的值，其余情况是 `default_max_tokens`。

`reason` 取值：

| 取值 | HTTP | 含义 | `required_quota` |
|---|---|---|---|
| `ok` | 200 | 额度够。金额为 0 的付费请求要求钱包正余额或订阅至少 1；真实路径认定的免费模型也是 `ok` | 真实路径的预扣额：订阅出资至少 1，钱包出资是预扣额本身 |
| `insufficient_user_quota` | 200 | 钱包或订阅不够 | 需预扣额，订阅出资至少 1 |
| `insufficient_token_quota` | 200 | 传了 `sub_key_token_id`，子 Key 余额不够 | 大于 0 表示余额不够这个数（走订阅时至少是 1）；0 表示连输入加一个输出 token 都付不起 |
| `model_price_not_configured` | 200 | 模型未配计费规则，或计价失败，fail-closed | 0 |
| `internal_error` | 500 | 读用户、读子 Key 等技术失败；开着 Redis 却读不到子 Key 的权威余额 | 0 |

`insufficient_token_quota` 时钱包与订阅还没有预占，`funding_source` 为空、`current_quota` 为 0。

钱包和子 Key 都不够时报哪一个，照真实路径的先后：

- 做过订阅尝试的请求（`subscription_only`、有活跃订阅时的 `subscription_first`，以及钱包不够时回退订阅的 `wallet_first`）先预扣令牌，金额至少 1（金额为 0 的请求也是 1）。令牌不够先报 `insufficient_token_quota`，令牌够才看订阅与钱包。
- 只走钱包的分支（`wallet_only`，或没有活跃订阅时的 `subscription_first`）先查钱包余额，不够就不预扣令牌，报 `insufficient_user_quota`；够了才预扣令牌，预扣额为 0 时不碰令牌，子 Key 余额是负的也照常放行。
- 订阅耗尽但允许钱包溢出（`allow_wallet_overflow`）时，真实路径先试订阅（令牌按至少 1 预扣过），再回退钱包。令牌不够仍报 `insufficient_token_quota`；令牌够时钱包不够报 `insufficient_user_quota`，钱包够就按钱包出资报价，`required_quota` 是预扣额本身（金额为 0 时是 0）。

## 4. 请求体上限

| 对象 | 上限 | 超出时 |
|---|---|---|
| `text` 成员的 JSON 字节数 | 524288（512 KiB） | 413 `request_body_too_large` |
| 不带 `text` 的报价请求 | 不设上限 | 与 N1 之前一致（`body` 镜像可以带 base64 图片） |

512 KiB 对应 CW 默认配置下的一次转写请求：

- CW 的 `SKILL_MAX_BODY_BYTES` 是一条 Skill 正文（UTF-8 字节）的上限，默认 262144（256 KiB），最高可配到 4194304（4 MiB）。
- `text` 是整个 chat 请求体，除 Skill 正文外还有固定系统指令、用户原始描述和 JSON 转义，所以上限取正文默认上限的两倍。
- **CW 调大 `SKILL_MAX_BODY_BYTES` 时，必须在同一改动里同步调大 new-api 的 `service.TextQuoteMaxBytes`。** 它是常量，不是环境变量。

上限是常量 `service.TextQuoteMaxBytes`。new-api 按 JSON 语义边读边判断：

- 顶层键按解码规则还原，转义与 `\uXXXX` 都算，键名不分大小写，与解码器一致。`"te\u0078t"` 与 `"text"` 同样触发上限，`"te\nxt"` 这类形似的未知键不触发。
- 值到哪里为止按形状定：字符串到收尾引号，对象与数组到让深度回去的收尾括号，数字与字面量到分隔符或空白。值前后的空白不计入。
- 字符串里的转义按 JSON 语义完整走过：`\"`、`\\`、`\n`、`\t`、`\uXXXX` 与代理对。`text` 之前的非 `text` 字符串（键或值）带转义，不影响顶层 `text` 的识别，也不影响超限时停在哪里。
- 读到顶层 `text` 成员后只放行 512 KiB，超出立刻回 413。只读到超限的那个字节为止，不预读它后面的内容；单次底层读取不超过 32 KiB。

解码之后还有一次精确校验（`len(text) > 512 KiB` 同样回 413），以它为准。

## 5. 非 200 与失败响应

| HTTP | 响应体 | 场景 |
|---|---|---|
| 413 | `{"code":"request_body_too_large","message":"request body too large: text must not exceed 524288 bytes","success":false}` | `text` 超过 512 KiB |
| 400 | `{"code":"invalid_request","message":"…","success":false}` | `text` 入参非法，见下 |
| 500 | `{"data": {… "reason":"internal_error" …}}` | 技术失败 |
| 200 | `{"message":"invalid request: …","success":false}` | 请求体不是合法 JSON，或缺 `user_id`（原有行为，图片报价相同） |

`code` 是稳定值，调用方按它映射：`request_body_too_large` 对应「Skill 正文过大」，`invalid_request` 对应调用方的缺陷。

`invalid_request` 的场景：

- `text` 不是 JSON 对象，或不是合法的 chat 请求体（字段类型不对等）
- `text` 既没有 `messages` 也没有 `prompt_tokens`，或两者同时出现
- `prompt_tokens` 为负或超过 524288
- 缺 `model`，或 `text.model` 与请求的 `model` 不一致
- `max_tokens` 家族超过中继入口的上界
- `messages` 带图片、音频、文件或视频分段
- `sub_key_token_id` 为负、不存在，或不属于 `user_id`
- `token_strict_quota_cap` 不是布尔值，或 `sub_key_token_id` 不是整数。这两个字段只在文本报价里校验；图片报价对它们保持 N1 之前的宽容，类型不对也不报错

## 6. 与真实预扣的已知差异

报价复刻了定价与受限收紧，下面这些是它没有复刻的：

- **请求插件不执行。** 配置了会改写请求体的 request plugin 时，真实预扣按改写后的请求体计数，报价按调用方发来的 `text` 计数。
- **`auto` 分组的子 Key。** 真实路径在选渠道后才知道分组，报价按用户分组算。
- **不校验令牌状态。** 子 Key 停用、过期、模型白名单、IP 限制、渠道可用性都不在报价里，这些只在真实调用时被拒绝。
- **余额是读取时刻的快照。** 受限收紧按报价那一刻的子 Key 余额算，两次调用之间余额变了，真实预扣也会变。
- **缓存未命中时报价会回填令牌缓存。** 这与真实鉴权、预占的读路径相同，不是额度变更。
- **信任额度旁路不体现在报价里。** 钱包充足且 Key 不受限时，真实路径可能不在预扣环节扣款，报价给的仍是估算的预扣额，最终按实扣结算。
- **不限额的受限子 Key。** 真实路径把它的受限预算当 0（鉴权不写 `token_quota`），按输出计价的模型会被拒绝，报价同样报 `insufficient_token_quota`。

## 7. 门面与 CW 接入要点

- CW 把将要发出的 chat 请求体原样放进 `text`，真实调用发同一份字节。
- 门面现在遇到上游非 2xx 会合成 `can_start=true`、`required_quota=0` 的放行结果。CW 把零金额报价当失败关闭，只能得到通用的不可用错误。**要让 CW 把 413 映射成用户可读的提示，门面需要把 413 与 400 的 `code` 透传出来。**
- 转写用受限子 Key 发出，报价时要传 `sub_key_token_id`，否则报价不收紧输出上限，可能高于实扣。
- tiered 表达式读请求头时，`headers` 镜像要带上对应的头。

## 8. 兼容性

- `text` 不出现时，请求解析与响应逐字节不变。`controller/testdata/quote_image_characterization.json` 存着 12 个请求在 N1 之前的响应原文，测试逐字节比对：9 个录自 `origin/develop` @ `26e89e0e9`（带 `promptTokens`、`maxTokens`、`text: null` 等写法），3 个带 `token_strict_quota_cap`、`sub_key_token_id` 的录自 `origin/develop` @ `5fc9b6483`。
- 新增的响应字段都带 `omitempty`，图片报价里整个字段缺省。
- `reason` 只增不改名。
- `token_strict_quota_cap`、`sub_key_token_id` 只在文本报价里有意义。图片报价请求里带这两个字段，无论类型对不对，都按未知字段忽略。

## 9. 测试索引

| 测试 | 位置 | 证明什么 |
|---|---|---|
| `TestQuotePreConsume_ImageQuoteUnchangedWithoutText` | `controller/quote_test.go` | 不带 `text` 的 12 个请求状态码与响应逐字节不变 |
| `TestQuotePreConsume_TextQuoteCountsPromptTokensItselfAndSkipsOutput` | 同上 | prompt token 由 new-api 数；非受限不含输出 |
| `TestQuotePreConsume_TextQuoteSelectsTokenizerByModel` | 同上 | 分词器按模型选，与真实预扣一致 |
| `TestQuotePreConsume_TextQuoteStrictSubKeyPricesOutputWithinBalance` 等四条 | 同上 | 受限收紧与注入的四种来源（C33）、按次计价、回退写法、估算开关关闭 |
| `TestQuotePreConsume_TextQuoteStrictSubKeyBelowInputCostIsInsufficient` | 同上 | 受限子 Key 付不起输入加一个输出 token；定价未完成就返回的文本报价只有 `quote_kind`，5 个定价字段缺省（与 `model_price_not_configured` 一起） |
| `TestQuotePreConsume_TextQuoteTieredIncludesOutputTokensByUsedVars` | 同上 | tiered 的 `includes_output_tokens` 按表达式引用的变量判定：`len` 分档、`c`、按次叶子、只看 `p`、非受限 |
| `TestQuotePreConsume_TextQuoteZeroAmountPaidModelStillChecksFunding` | 同上 | 金额为 0 的付费请求照样判资金；只有真实路径认定的免费模型才放行；订阅出资的预扣额至少 1；订阅溢出回退钱包时令牌与钱包的先后 |
| `TestQuotePreConsume_TextQuoteSubKeyBalanceFollowsAuthoritativeCache` 等四条 | 同上 | 子 Key 余额以鉴权与预占使用的权威来源为准：批量更新未落库、冷缓存水合、未落库增量、Redis 不可用时技术失败、令牌分组与 `auto` |
| `TestQuotePreConsume_TextQuoteHasNoSideEffects` | 同上 | 报价不产生资金与额度副作用（C54） |
| `TestQuotePreConsume_TextQuoteLimitFollowsJsonSemantics` 等两条 | 同上 | 512 KiB 上限按 JSON 语义扫描：转义键、值后空白、形似键、大尾字段，以及 `text` 之前含 `\n`、`\t`、`\u003c`、`\/`、`\"`、`\\` 等转义的非 `text` 字符串（含跨 32 KiB 块边界），每个用例断言实际读取的字节数 |
| `TestQuotePreConsume_TextQuoteInvalidInputReturnsBadRequest`、`TestQuotePreConsume_TextQuoteSwitchFieldsAcceptNull` | 同上 | 非法入参与开关字段类型错误回 400；开关字段写 `null` 取默认值 |
| `TestTextQuoteBodyLimiter*` 等三条 | 同上 | 扫描器只数顶层 `text` 的值、按块读取、读到上限多一个字节就停；`text` 之前的非 `text` 字符串带各类转义时照常推进状态 |
| `TestPrepareRequestBillingMatchesTextQuote` | `relay/request_billing_test.go` | 防漂移：真实预扣与报价的预扣额、资金来源、prompt token、输出上限、放行与拒绝逐项相等；钱包与子 Key 同时不够时报同一个码；订阅出资（含金额为 0 至少预扣 1）与订阅溢出回退钱包的先后；tiered `len` 分档 |
| `TestPrepareRequestBillingMatchesTextQuoteWhenTokenBalanceIsNotFlushed` | 同上 | 批量更新未落库时，报价与真实预扣的放行和拒绝一致 |
