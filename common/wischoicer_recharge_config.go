package common

import (
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Wischoicer 充值容量预留 + 幂等入账 + 钱包桥接相关配置。
//
// 这些变量在 InitEnv 中一次性读取，不支持热更新（方案 §3.2、§12.1）。
var (
	// WischoicerMaxUserQuota 是单个 new-api 用户的正余额 + 活跃预留总和上限。
	// 默认 = wischoicerMaxUserQuotaCap（¥1,000,000 对应值：QuotaPerUnit=500000，
	// $1=¥1，故 ¥1M = 5×10¹¹ 单位），覆盖重度测试账号退款积压（如 ~12.3B 单位 ≈ ¥24,600）
	// 且留足生产余量。user.quota 列已 bigint（WIS-561），余额存储走 int64；此软上限远低于
	// maxUserBalanceForStorage() 的 int64 物理硬界。env 配置不得突破 wischoicerMaxUserQuotaCap
	// ——若产品要放宽须另取 Jirui 点头（R2 P1：cap 必须锁住，不能由实现自行放行）。
	WischoicerMaxUserQuota int64 = wischoicerMaxUserQuotaCap

	// WischoicerBillingInternalServiceToken 持有解析后的 Token B（billing → new-api：
	// reserve / release / credit / GET 内部账务接口）。方向语义明确：仅 billing 持有
	// 并发送，new-api 仅用于验证这 4 个账务路由。解析顺序：先读方向语义主名
	// BILLING_TO_NEWAPI_SERVICE_TOKEN，为空再回退兼容别名 WISCHOICER_BILLING_INTERNAL_SERVICE_TOKEN。
	// 两个名字不得同时指向不同 secret；过渡期只允许显式 alias，不允许两向复用同一 secret。
	// 为空时 4 个内部账务路由不挂载（fail-closed）。
	WischoicerBillingInternalServiceToken = ""

	// WischoicerBillingInternalServiceTokenNext 是 Token B 的 next 槽（WIS-547 R3 已锁
	// 24h current/next 无损轮换）。接收端对 current 与 next 都做 constant-time 校验、
	// 不短路；轮换窗口内两个同方向 token 都被接受，撤销后旧 token 立即失效。next 可空
	//（未轮换时只认 current）。current 为空时路由不挂载（fail-closed），即便 next 非空。
	WischoicerBillingInternalServiceTokenNext = ""

	// WischoicerBillingInternalEnabled 标记 Token B 账务路由是否挂载（Token B 非空时 true）。
	WischoicerBillingInternalEnabled = false

	// WischoicerSsoServiceToken 是 user-service → new-api SSO authorize（C2，
	// POST /api/sso/wischoicer/authorize）的入站服务凭据 sso-service-token（RFC v4 N2）。
	// 与 Token A/B 完全独立、绝不复用。current/next 双槽恒时校验（镜像 Token B 接收端）；
	// current 为空时 C2 路由不挂载（fail-closed）。
	WischoicerSsoServiceToken = ""
	// WischoicerSsoServiceTokenNext 是 sso-service-token 的 next 槽（24h 无损轮换，WIS-547 R3 同构）。
	WischoicerSsoServiceTokenNext = ""
	// WischoicerSsoInternalEnabled 标记 C2 SSO authorize 路由是否挂载（current 非空时 true）。
	WischoicerSsoInternalEnabled = false

	// WischoicerFeeReadToken 是 user-service → new-api fee-read（C5，/api/internal/wischoicer/**
	// 或复用 /api/log/self/feature-usage/*——D3 待记星 round-4 R3 拍板）的入站服务凭据
	// fee-read-token（RFC v4 N2/U4）。独立、不复用 Token A/B/sso-service-token。
	WischoicerFeeReadToken = ""
	// WischoicerFeeReadTokenNext 是 fee-read-token 的 next 槽（轮换）。
	WischoicerFeeReadTokenNext = ""
	// WischoicerFeeReadEnabled 标记 C5 fee-read 路由是否挂载（current 非空时 true）。
	WischoicerFeeReadEnabled = false

	// WischoicerSubscriptionGrantToken 是 user-service → new-api 订阅积分幂等发放/回查/作废
	// （C-TOC-002）的入站服务凭据。独立、不复用 Token A/B、sso 或 fee-read。
	WischoicerSubscriptionGrantToken = ""
	// WischoicerSubscriptionGrantTokenNext 是 subscription-grant-token 的 next 槽（双槽轮换）。
	WischoicerSubscriptionGrantTokenNext = ""
	// WischoicerSubscriptionGrantEnabled 标记 C-TOC-002 路由是否挂载（current 非空且长度 >= 32）。
	WischoicerSubscriptionGrantEnabled = false

	// NewApiToBillingServiceToken 持有解析后的 Token A current（new-api → billing：
	// /internal/new-api/v1/recharge-orders* 内部订单接口）。方向语义明确：仅 new-api
	// 持有并发送，billing 仅用于验证 internal order 路由。为空时钱包 façade 不挂载（fail-closed）。
	NewApiToBillingServiceToken = ""

	// NewApiToBillingServiceTokenNext 是 Token A 的 next 槽（WIS-547 R3 锁定的 current/next
	// 无损轮换，与 billing 侧 Token A 接收端 NewApiTrust 双槽对齐）。new-api 作为发送端始终
	// 发送 current；next 是轮换暂存槽：billing 接收端在轮换窗口内同时接受 current 与 next，
	// 故可先把 next 配到两端、再在发送端把 current 提升为原 next 值，全程不中断。next 可空
	//（未轮换时只发 current）；current 为权威：current 为空时即便 next 非空，钱包 façade 也不
	// 挂载（fail-closed，避免只配半边），与 Token B current/next 规则一致。
	NewApiToBillingServiceTokenNext = ""

	// WischoicerBillingBaseURL 是 billing 内部订单 API 的基址（如
	// http://billing-internal.svc.cluster.local:8080）。仅供 new-api 服务身份调用，
	// 不得出现在前端构建变量或浏览器可达地址中。为空或非法时钱包 façade 不挂载。
	WischoicerBillingBaseURL = ""

	// WischoicerWalletRechargeEnabled 标记钱包 UserAuth façade 是否挂载：
	// 仅当 Token A 非空且 billing 基址合法时为 true（fail-closed）。Token B 账务路由
	// 与钱包 façade 各自独立 fail-closed，互不为联调放开匿名。
	WischoicerWalletRechargeEnabled = false

	// WischoicerRechargeTestUserIDs 是允许走 ¥1（amountCents=100）测试授权路径的
	// new-api 用户 ID 白名单。仅服务端读取，前端不可改金额/quota/用户归属。
	WischoicerRechargeTestUserIDs = map[int]struct{}{}

	// WischoicerRechargeQuotaPerCny 是微信充值「每 1 元对应多少 quota」，只用于向机器调用方
	// 折算余额展示；0 表示未配置，运行时取 QuotaPerUnit。它必须与 billing 的
	// BILLING_QUOTA_PER_CNY 一致，由 /api/wallet/recharges/config 用已入账凭据复核。
	WischoicerRechargeQuotaPerCny int64 = 0

	// WischoicerBillingClientTimeoutSeconds 是 new-api 调 billing 内部订单 API 的 HTTP 超时（秒）。
	WischoicerBillingClientTimeoutSeconds = 10

	// WischoicerCacheSecondDeleteDelay 是入账后两阶段缓存删除的二次删除延迟（秒）。
	WischoicerCacheSecondDeleteDelay = 2

	// WischoicerCacheRetryInterval 是缓存删除后台扫描任务的执行间隔（秒）。
	WischoicerCacheRetryInterval = 60

	// WischoicerUnifiedRechargeEnabled 是「统一收银台新链路」放行开关（#123/#125）：
	// 开启后钱包 façade 挂载建单/查单/取码三端点（POST /api/wallet/unified-recharges、
	// GET /api/wallet/unified-recharges/:orderNo、POST /api/wallet/unified-recharges/:orderNo/payment-attempts），
	// 金额边界按任意整数元 1..100000（IsUnifiedRechargeQuantityAllowed）服务端权威
	// 校验，不经旧六档门禁。默认 false。开关只由服务端环境变量控制，浏览器请求体里的
	// 任何标志都不能切换链路。#244 起 U=1 时始终优先统一：浏览器经
	// GET /api/wallet/recharge-capabilities 读取能力，任何失败都不回落旧链；旧入口
	// 只在 K=1 的显式兼容模式下可达。
	WischoicerUnifiedRechargeEnabled = false

	// WischoicerUnifiedRechargeSkuID 是新链路建单使用的 QUOTA_TOPUP SKU ID（billing
	// SKU 字典中的productId="token" 商品）。它是服务端策略配置，绝不由浏览器指定；
	// 开关开启但此项为空时新链路 handler fail-closed（503），绝不猜测 SKU。
	WischoicerUnifiedRechargeSkuID = ""

	// WischoicerLegacyOrderRoutesEnabled 是旧订单入口开关 K（#244）：控制旧建单、
	// 旧列表、旧详情三条路由（POST /api/wallet/recharges、GET /api/wallet/recharges、
	// GET /api/wallet/recharges/:orderNo）。默认关——三条路由不注册（404），钱包历史
	// 改走只读的 /api/wallet/recharge-history*。仅原始字符串 "true" 进入兼容模式
	// （ParseWischoicerLegacyOrderRoutesEnabled）；拼错永远开不了。活动、solvency、
	// config、credit 与只读历史不随 K 关闭。
	WischoicerLegacyOrderRoutesEnabled = false

	// WischoicerBillingWalletReadToken 是钱包只读历史链的发送槽（#244）：new-api →
	// billing GET /internal/billing/wallet-orders[/{orderNo}]，只发单个
	// X-Internal-Service-Token。方向语义明确：仅 new-api 持有并发送，billing 仅用于
	// 验证那两条只读路由；与 Token A/B 完全独立、绝不复用。为空时不发任何请求，
	// 历史与 credit 归属校验一律 503（fail-closed）。
	WischoicerBillingWalletReadToken = ""

	// WischoicerWalletReadEnabled 标记钱包只读历史是否可用：钱包 façade 已挂载
	// （基址合法）、发送槽非空、且发送槽未与本进程持有的其他任何凭据同值。
	WischoicerWalletReadEnabled = false
)

// wischoicerMaxUserQuotaCap 是 WischoicerMaxUserQuota 的硬上限（也是默认值）：¥1,000,000
// 对应值（QuotaPerUnit=500000，$1=¥1，故 ¥1M = 5×10¹¹ 单位）。env 配置不得突破——
// 若产品要放宽须另取 Jirui 点头，不能由实现自行放行（R2 P1：cap 必须锁住）。
const wischoicerMaxUserQuotaCap int64 = 500_000_000_000

const (
	// Token B（billing → new-api）方向语义主名 + 兼容别名。
	EnvBillingToNewApiServiceToken     = "BILLING_TO_NEWAPI_SERVICE_TOKEN"
	EnvBillingToNewApiServiceTokenNext = "BILLING_TO_NEWAPI_SERVICE_TOKEN_NEXT"
	EnvWischoicerBillingInternalToken  = "WISCHOICER_BILLING_INTERNAL_SERVICE_TOKEN"
	// RFC v4 N2: user-service → new-api 入站服务凭据（C2 sso-service-token / C5 fee-read-token）。
	EnvWischoicerSsoServiceToken            = "WISCHOICER_SSO_SERVICE_TOKEN"
	EnvWischoicerSsoServiceTokenNext        = "WISCHOICER_SSO_SERVICE_TOKEN_NEXT"
	EnvWischoicerFeeReadToken               = "WISCHOICER_FEE_READ_TOKEN"
	EnvWischoicerFeeReadTokenNext           = "WISCHOICER_FEE_READ_TOKEN_NEXT"
	EnvWischoicerSubscriptionGrantToken     = "WISCHOICER_SUBSCRIPTION_GRANT_TOKEN"
	EnvWischoicerSubscriptionGrantTokenNext = "WISCHOICER_SUBSCRIPTION_GRANT_TOKEN_NEXT"
	// Token A（new-api → billing）方向语义主名 + next 槽。
	EnvNewApiToBillingServiceToken      = "NEWAPI_TO_BILLING_SERVICE_TOKEN"
	EnvNewApiToBillingServiceTokenNext  = "NEWAPI_TO_BILLING_SERVICE_TOKEN_NEXT"
	EnvWischoicerBillingBaseURL         = "WISCHOICER_BILLING_BASE_URL"
	EnvWischoicerRechargeTestUserIDs    = "WISCHOICER_RECHARGE_TEST_USER_IDS"
	EnvWischoicerRechargeQuotaPerCny    = "WISCHOICER_RECHARGE_QUOTA_PER_CNY"
	EnvWischoicerBillingClientTimeout   = "WISCHOICER_BILLING_CLIENT_TIMEOUT_SECONDS"
	EnvWischoicerMaxUserQuota           = "WISCHOICER_MAX_USER_QUOTA"
	EnvWischoicerCacheSecondDeleteDelay = "WISCHOICER_CACHE_SECOND_DELETE_DELAY"
	EnvWischoicerCacheRetryInterval     = "WISCHOICER_CACHE_RETRY_INTERVAL"
	// #123 统一收银台新链路：放行开关 + 服务端策略 SKU。
	EnvWischoicerUnifiedRechargeEnabled = "WISCHOICER_UNIFIED_RECHARGE_ENABLED"
	EnvWischoicerUnifiedRechargeSkuID   = "WISCHOICER_UNIFIED_RECHARGE_SKU_ID"
	// #244 旧订单入口开关 K + 钱包只读历史链发送槽。
	EnvWischoicerLegacyOrderRoutesEnabled = "WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED"
	EnvWischoicerBillingWalletReadToken   = "WISCHOICER_BILLING_WALLET_READ_TOKEN"
)

// WischoicerRechargeAllowedAmountCents 是钱包对普通用户开放的固定人民币档位（分）：
// ¥10 / ¥20 / ¥50 / ¥100 / ¥200 / ¥500。金额档位是策略锁定值，不可由前端改变；
// ¥1（100 分）仅服务端白名单测试账号路径可达（见 WischoicerRechargeTestAmountCents）。
var WischoicerRechargeAllowedAmountCents = []int64{1000, 2000, 5000, 10000, 20000, 50000}

// WischoicerRechargeTestAmountCents 是 ¥1 测试授权金额（分）。仅对
// WischoicerRechargeTestUserIDs 中的用户开放，用于服务端测试授权路径。
const WischoicerRechargeTestAmountCents int64 = 100

// WischoicerRechargeQuotaPerCnyNow 返回当前生效的「每元 quota」：显式配置优先，
// 未配置时跟随 QuotaPerUnit（本部署按 $1 = ¥1 展示）。返回 0 表示无法折算。
func WischoicerRechargeQuotaPerCnyNow() int64 {
	if WischoicerRechargeQuotaPerCny > 0 {
		return WischoicerRechargeQuotaPerCny
	}
	if QuotaPerUnit <= 0 || QuotaPerUnit != math.Trunc(QuotaPerUnit) {
		return 0
	}
	return int64(QuotaPerUnit)
}

// initWischoicerRechargeConfig 在 InitEnv 中调用，读取充值容量预留相关环境变量。
//
// 返回 error 而非直接 panic，让调用方（main）统一用 FatalLog 处理。
func initWischoicerRechargeConfig() error {
	if v := os.Getenv(EnvWischoicerMaxUserQuota); v != "" {
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return fmt.Errorf("%s must be an integer: %w", EnvWischoicerMaxUserQuota, err)
		}
		if parsed <= 0 || parsed > wischoicerMaxUserQuotaCap {
			return fmt.Errorf("%s must be in (0, %d], got %d", EnvWischoicerMaxUserQuota, wischoicerMaxUserQuotaCap, parsed)
		}
		WischoicerMaxUserQuota = parsed
	} else {
		// unset => 默认 cap（让 initWischoicerRechargeConfig 幂等：每次加载都把软上限
		// 重置为 cap 或 env 值，不残留前次 env 的值）。
		WischoicerMaxUserQuota = wischoicerMaxUserQuotaCap
	}

	// Token B（billing → new-api）：主名优先，别名回退。两者均为空时 fail-closed 不挂载。
	tokenBPrimary := os.Getenv(EnvBillingToNewApiServiceToken)
	tokenBAlias := os.Getenv(EnvWischoicerBillingInternalToken)
	switch {
	case tokenBPrimary != "" && tokenBAlias != "" && tokenBPrimary != tokenBAlias:
		// 两向复用/冲突保护：主名与别名同时配置但指向不同 secret，拒绝启动，避免静默用错 token。
		return fmt.Errorf("%s and alias %s are both set but differ; set only the primary direction-semantic name",
			EnvBillingToNewApiServiceToken, EnvWischoicerBillingInternalToken)
	case tokenBPrimary != "":
		WischoicerBillingInternalServiceToken = tokenBPrimary
	default:
		WischoicerBillingInternalServiceToken = tokenBAlias
	}
	// Token 为空时不 fail-fast，改为条件注册：4 个内部路由不挂载（billing 调到
	// 返回 404）。这样现有 new-api 部署升级不受影响；billing 上线时配好 token
	// 重启 new-api，路由才生效。鉴权仍 fail-safe——空 token 时路由根本不存在。
	// 方案 §14 渐进上线要求 new-api 先能正常启动。
	WischoicerBillingInternalEnabled = WischoicerBillingInternalServiceToken != ""

	// Token B next 槽（current/next 双槽轮换结构，WIS-547 R3 已锁）。current 为权威：
	// current 为空时即便 next 非空也不挂载（fail-closed，避免只配半边）。
	WischoicerBillingInternalServiceTokenNext = os.Getenv(EnvBillingToNewApiServiceTokenNext)

	// RFC v4 N2: user-service → new-api 入站服务凭据（C2 sso-service-token / C5 fee-read-token），
	// current/next 双槽、独立不复用 Token A/B。current 为空时对应路由不挂载（fail-closed）。
	WischoicerSsoServiceToken = os.Getenv(EnvWischoicerSsoServiceToken)
	WischoicerSsoServiceTokenNext = os.Getenv(EnvWischoicerSsoServiceTokenNext)
	WischoicerSsoInternalEnabled = WischoicerSsoServiceToken != ""
	WischoicerFeeReadToken = os.Getenv(EnvWischoicerFeeReadToken)
	WischoicerFeeReadTokenNext = os.Getenv(EnvWischoicerFeeReadTokenNext)
	WischoicerFeeReadEnabled = WischoicerFeeReadToken != ""

	// C-TOC-002: user-service → new-api 订阅积分幂等发放/回查/作废入站服务凭据。
	// current / non-empty next 均须至少 32 字节，否则拒绝启动（fail-closed）；current 为空时路由不挂载。
	WischoicerSubscriptionGrantToken = os.Getenv(EnvWischoicerSubscriptionGrantToken)
	WischoicerSubscriptionGrantTokenNext = os.Getenv(EnvWischoicerSubscriptionGrantTokenNext)
	if WischoicerSubscriptionGrantToken != "" && len(WischoicerSubscriptionGrantToken) < 32 {
		return fmt.Errorf("%s must be at least 32 bytes when set", EnvWischoicerSubscriptionGrantToken)
	}
	if WischoicerSubscriptionGrantTokenNext != "" && len(WischoicerSubscriptionGrantTokenNext) < 32 {
		return fmt.Errorf("%s must be at least 32 bytes when set", EnvWischoicerSubscriptionGrantTokenNext)
	}
	WischoicerSubscriptionGrantEnabled = len(WischoicerSubscriptionGrantToken) >= 32

	// Token A（new-api → billing）+ billing 基址：解析后决定钱包 façade 是否挂载。
	NewApiToBillingServiceToken = os.Getenv(EnvNewApiToBillingServiceToken)
	// Token A next 槽（current/next 双槽轮换结构，WIS-547 R3 已锁）。current 为权威：
	// current 为空时即便 next 非空，钱包 façade 也不挂载（fail-closed，见下），与 Token B 规则一致。
	NewApiToBillingServiceTokenNext = os.Getenv(EnvNewApiToBillingServiceTokenNext)
	WischoicerBillingBaseURL = strings.TrimRight(os.Getenv(EnvWischoicerBillingBaseURL), "/")
	if NewApiToBillingServiceToken != "" && WischoicerBillingBaseURL != "" {
		if err := validateWischoicerBillingBaseURL(WischoicerBillingBaseURL); err != nil {
			return fmt.Errorf("%s invalid: %w", EnvWischoicerBillingBaseURL, err)
		}
		WischoicerWalletRechargeEnabled = true
	} else {
		// 任一缺失：fail-closed，钱包 façade 不挂载（浏览器调到 404）。
		WischoicerWalletRechargeEnabled = false
	}

	WischoicerRechargeTestUserIDs = parseWischoicerRechargeTestUserIDs(os.Getenv(EnvWischoicerRechargeTestUserIDs))

	// 每次初始化都从未配置算起，重复调用不沿用上一次解析出的值。
	WischoicerRechargeQuotaPerCny = 0
	if v := os.Getenv(EnvWischoicerRechargeQuotaPerCny); v != "" {
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil || parsed <= 0 {
			return fmt.Errorf("%s must be a positive integer, got %q", EnvWischoicerRechargeQuotaPerCny, v)
		}
		WischoicerRechargeQuotaPerCny = parsed
	}

	WischoicerBillingClientTimeoutSeconds = GetEnvOrDefault(EnvWischoicerBillingClientTimeout, 10)
	if WischoicerBillingClientTimeoutSeconds <= 0 {
		WischoicerBillingClientTimeoutSeconds = 10
	}

	WischoicerCacheSecondDeleteDelay = GetEnvOrDefault(EnvWischoicerCacheSecondDeleteDelay, 2)
	if WischoicerCacheSecondDeleteDelay < 0 {
		WischoicerCacheSecondDeleteDelay = 2
	}

	WischoicerCacheRetryInterval = GetEnvOrDefault(EnvWischoicerCacheRetryInterval, 60)
	if WischoicerCacheRetryInterval <= 0 {
		WischoicerCacheRetryInterval = 60
	}

	// #123 新链路开关：未配置恒为 false（legacy 行为不变）；非法布尔值 fail-fast，
	// 绝不静默回退 false（配置错误必须在启动时暴露）。开关与 SKU 统一 TrimSpace。
	rawEnabled := os.Getenv(EnvWischoicerUnifiedRechargeEnabled)
	enabled, err := ParseWischoicerUnifiedRechargeEnabled(rawEnabled)
	if err != nil {
		return fmt.Errorf("%s must be a boolean, got %q", EnvWischoicerUnifiedRechargeEnabled, strings.TrimSpace(rawEnabled))
	}
	WischoicerUnifiedRechargeEnabled = enabled
	WischoicerUnifiedRechargeSkuID = strings.TrimSpace(os.Getenv(EnvWischoicerUnifiedRechargeSkuID))
	// 开关开启且 SKU 已配置时在启动期校验形态：超长/含空白或控制字符的 SKU 若放
	// 到运行期，会被 client 本地校验拒成 400 INVALID_ARGUMENT（把服务端配置错误
	// 误报成用户参数错误）。空 SKU 不 fail-fast——由 handler fail-closed 503（可
	// 在录价准备期先开开关再补 SKU，行为见 handler SysError）。
	if WischoicerUnifiedRechargeEnabled && WischoicerUnifiedRechargeSkuID != "" {
		if err := validateUnifiedRechargeSkuID(WischoicerUnifiedRechargeSkuID); err != nil {
			return fmt.Errorf("%s invalid: %w", EnvWischoicerUnifiedRechargeSkuID, err)
		}
	}

	// #244 旧订单入口开关 K（RFC v2 §3）：仅原始字符串 "true" 开、"false" 关；缺失、
	// 空串与其余任何取值一律关并 Warn。非法取值不 fail-fast——关着就是安全态（旧入口
	// 撤下）；绝不 trim、不走 ParseBool，拼错永远开不了。告警只报类别，不回显原值；
	// 区分「未配置」与「配了空占位」，两者的处置不同（补配置 / 清掉空值）。
	legacyRaw, legacySet := os.LookupEnv(EnvWischoicerLegacyOrderRoutesEnabled)
	legacyEnabled, legacyState := ParseWischoicerLegacyOrderRoutesState(legacyRaw, legacySet)
	WischoicerLegacyOrderRoutesEnabled = legacyEnabled
	if legacyState.NeedsWarning() {
		SysWarn(LogText("wischoicer recharge config: %s is %s; the legacy order routes stay CLOSED",
			EnvWischoicerLegacyOrderRoutesEnabled, legacyState))
	}

	// #244 钱包只读历史链发送槽：原样读取（billing 侧同样不 trim，两端必须配同一份）。
	// 为空或与本进程其他凭据同值 ⇒ 不可用：不发任何请求，历史与 credit 归属校验
	// 一律 503；不 fail-fast，通知与 worker 不受影响。
	WischoicerBillingWalletReadToken = os.Getenv(EnvWischoicerBillingWalletReadToken)
	WischoicerWalletReadEnabled = false
	switch {
	case !WischoicerWalletRechargeEnabled:
		// 基址未就绪时没有可用的 billing 地址，发送槽配置了也不可用。
	case WischoicerBillingWalletReadToken == "":
		SysWarn(LogText("wischoicer recharge config: %s is empty; the wallet read-only history answers 503",
			EnvWischoicerBillingWalletReadToken))
	default:
		if family := walletReadTokenConflict(WischoicerBillingWalletReadToken); family != "" {
			SysWarn(LogText("wischoicer recharge config: %s shares a value with %s; the wallet read-only history answers 503",
				EnvWischoicerBillingWalletReadToken, family))
		} else {
			WischoicerWalletReadEnabled = true
		}
	}

	posture := ResolveWischoicerRechargePosture(WischoicerWalletRechargeEnabled, WischoicerUnifiedRechargeEnabled, WischoicerLegacyOrderRoutesEnabled)
	SysLog(LogText("wischoicer recharge posture: wallet=%t unified=%t legacy=%t wallet_read=%t",
		WischoicerWalletRechargeEnabled, posture.UnifiedAvailable, posture.LegacyAvailable, WischoicerWalletReadEnabled))
	for _, warning := range posture.Warnings {
		SysWarn(LogText("wischoicer recharge posture: %s", warning))
	}

	return nil
}

// WischoicerLegacyOrderRoutesState 是 K 的解析类别（#244 RFC v2 §3）。只进日志：
// 用类别名取代原值，拼错的开关或误粘进来的其他内容不会被回显。
type WischoicerLegacyOrderRoutesState string

const (
	// LegacyOrderRoutesUnset：变量不存在。
	LegacyOrderRoutesUnset WischoicerLegacyOrderRoutesState = "unset"
	// LegacyOrderRoutesEmpty：变量存在但为空串（如照抄了 .env.example 的空占位）。
	LegacyOrderRoutesEmpty WischoicerLegacyOrderRoutesState = "empty"
	// LegacyOrderRoutesInvalid：设置了但既不是 true 也不是 false。
	LegacyOrderRoutesInvalid WischoicerLegacyOrderRoutesState = "invalid"
	// LegacyOrderRoutesExplicitTrue / LegacyOrderRoutesExplicitFalse：显式姿态，
	// 不告警（兼容模式另有姿态日志）。
	LegacyOrderRoutesExplicitTrue  WischoicerLegacyOrderRoutesState = "explicit_true"
	LegacyOrderRoutesExplicitFalse WischoicerLegacyOrderRoutesState = "explicit_false"
)

// NeedsWarning 报告该类别是否属于「并非有意关闭」：缺失、空串与非法取值一律关闭并
// 告警（RFC v2 §3），显式 true/false 是运维选定的姿态。
func (s WischoicerLegacyOrderRoutesState) NeedsWarning() bool {
	switch s {
	case LegacyOrderRoutesUnset, LegacyOrderRoutesEmpty, LegacyOrderRoutesInvalid:
		return true
	default:
		return false
	}
}

// ParseWischoicerLegacyOrderRoutesEnabled 解析 K（WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED，
// #244）：仅原始字符串 "true" 开、其余一律关（含空串、"false"、"1"/"TRUE"/"T"/"yes"/
// " true"/"true "）。不 trim、不使用 strconv.ParseBool——拼错或写宽永远开不了。
// invalid 报告「设置了但既不是 true 也不是 false」。导出供配置测试与路由挂载测试共用
// 同一解析口径；需要区分缺失与空串时用 ParseWischoicerLegacyOrderRoutesState。
func ParseWischoicerLegacyOrderRoutesEnabled(raw string) (enabled, invalid bool) {
	enabled, state := ParseWischoicerLegacyOrderRoutesState(raw, true)
	return enabled, state == LegacyOrderRoutesInvalid
}

// ParseWischoicerLegacyOrderRoutesState 是 K 的完整解析：set 报告变量是否存在
// （os.LookupEnv 的 ok），据此区分「未配置」与「配置了但为空」。关停口径与
// ParseWischoicerLegacyOrderRoutesEnabled 完全一致——除原始 "true" 外没有任何输入能开。
func ParseWischoicerLegacyOrderRoutesState(raw string, set bool) (enabled bool, state WischoicerLegacyOrderRoutesState) {
	if !set {
		return false, LegacyOrderRoutesUnset
	}
	switch raw {
	case "":
		return false, LegacyOrderRoutesEmpty
	case "true":
		return true, LegacyOrderRoutesExplicitTrue
	case "false":
		return false, LegacyOrderRoutesExplicitFalse
	default:
		return false, LegacyOrderRoutesInvalid
	}
}

// walletReadTokenConflict 报告钱包只读发送槽与本进程哪一族凭据同值，不同值返回 ""。
// 只点名凭据族（日志用），绝不回显值。钱包身份的依据是凭据独占：发送槽若与任何
// 其他凭据同值，billing 侧那条读链就不是「仅 new-api 钱包调用端」可达的。
func walletReadTokenConflict(token string) string {
	for _, other := range []struct{ family, value string }{
		{"NEWAPI_TO_BILLING_SERVICE_TOKEN", NewApiToBillingServiceToken},
		{"NEWAPI_TO_BILLING_SERVICE_TOKEN_NEXT", NewApiToBillingServiceTokenNext},
		{"BILLING_TO_NEWAPI_SERVICE_TOKEN", WischoicerBillingInternalServiceToken},
		{"BILLING_TO_NEWAPI_SERVICE_TOKEN_NEXT", WischoicerBillingInternalServiceTokenNext},
		{"WISCHOICER_SSO_SERVICE_TOKEN", WischoicerSsoServiceToken},
		{"WISCHOICER_SSO_SERVICE_TOKEN_NEXT", WischoicerSsoServiceTokenNext},
		{"WISCHOICER_FEE_READ_TOKEN", WischoicerFeeReadToken},
		{"WISCHOICER_FEE_READ_TOKEN_NEXT", WischoicerFeeReadTokenNext},
		{"WISCHOICER_SUBSCRIPTION_GRANT_TOKEN", WischoicerSubscriptionGrantToken},
		{"WISCHOICER_SUBSCRIPTION_GRANT_TOKEN_NEXT", WischoicerSubscriptionGrantTokenNext},
	} {
		if other.value != "" && other.value == token {
			return other.family
		}
	}
	return ""
}

// WischoicerRechargePosture 是钱包充值入口的生效姿态（#244 RFC v2 §3 真值表）。W/U/K 的含义：
//
//	W = 钱包 façade 已挂载（Token A + 合法 billing 基址）
//	U = 统一收银台开关
//	K = 旧订单入口开关（兼容模式）
//
// W=0 时 U、K 都不生效（整组钱包路由不挂载）；W=1 时统一三路随 U、旧三路随 K。
// 只读能力、活动、solvency、credit 与只读历史在 W=1 时始终挂载。
type WischoicerRechargePosture struct {
	// UnifiedAvailable 是能力接口的 unifiedAvailable（统一建单/详情/换码是否可达）。
	UnifiedAvailable bool
	// LegacyAvailable 是能力接口的 legacyAvailable（旧建单/列表/详情是否可达）。
	LegacyAvailable bool
	// Warnings 是组合告警（稳定的英文日志键），目标姿态（W=1、U=1、K=0）为空。
	Warnings []string
}

const (
	postureWarningFacadeOff       = "the wallet facade is not mounted (Token A or billing base URL missing); the first release requires it on"
	postureWarningUnifiedIneffect = "the unified switch is on while the wallet facade is off, so it has no effect"
	postureWarningLegacyIneffect  = "the legacy order routes switch is on while the wallet facade is off, so it has no effect"
	postureWarningReadOnly        = "read-only: unified and legacy order entries are both off, no recharge order can be created"
	postureWarningLegacyCompat    = "legacy compat: only the legacy order entries accept new orders"
	postureWarningDualCompat      = "dual compat: unified and legacy order entries are both mounted"
)

// ResolveWischoicerRechargePosture 由 W/U/K 计算生效姿态与组合告警。纯函数，路由挂载、能力接口与
// 启动日志共用同一份真值表。
func ResolveWischoicerRechargePosture(walletFacade, unified, legacy bool) WischoicerRechargePosture {
	if !walletFacade {
		posture := WischoicerRechargePosture{Warnings: []string{postureWarningFacadeOff}}
		if unified {
			posture.Warnings = append(posture.Warnings, postureWarningUnifiedIneffect)
		}
		if legacy {
			posture.Warnings = append(posture.Warnings, postureWarningLegacyIneffect)
		}
		return posture
	}
	posture := WischoicerRechargePosture{UnifiedAvailable: unified, LegacyAvailable: legacy}
	switch {
	case !unified && !legacy:
		posture.Warnings = []string{postureWarningReadOnly}
	case !unified:
		posture.Warnings = []string{postureWarningLegacyCompat}
	case legacy:
		posture.Warnings = []string{postureWarningDualCompat}
	}
	return posture
}

// ParseWischoicerUnifiedRechargeEnabled 解析 WISCHOICER_UNIFIED_RECHARGE_ENABLED
// 取值（TrimSpace 后）：空串/未设置按未配置处理恒 false（显式回滚默认，含
// "false"/"0"）；其余按 strconv.ParseBool 语义（true/1/T 等）；非法值返回错误，
// 由 InitEnv fail-fast。导出供配置测试与路由挂载测试共用同一解析口径。
func ParseWischoicerUnifiedRechargeEnabled(raw string) (bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false, nil
	}
	return strconv.ParseBool(raw)
}

// wischoicerUnifiedRechargeSkuIDMaxLen 与 billing 侧 create.go validateShape 的
// skuId 上限（64）对齐。
const wischoicerUnifiedRechargeSkuIDMaxLen = 64

// validateUnifiedRechargeSkuID 校验启动期 SKU 配置形态：≤64 字符且不含空白或
// 控制字符（billing 的 skuId 线契约是任意非空 ≤64 字符串；空白/控制字符只可能
// 是配置笔误）。
func validateUnifiedRechargeSkuID(skuID string) error {
	if len(skuID) > wischoicerUnifiedRechargeSkuIDMaxLen {
		return fmt.Errorf("must be at most %d chars, got %d", wischoicerUnifiedRechargeSkuIDMaxLen, len(skuID))
	}
	for _, r := range skuID {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("must not contain whitespace or control characters")
		}
	}
	return nil
}

// validateWischoicerBillingBaseURL 校验 billing 基址（WIS-547 R3 拍板，A方案 sidecar-only）。
//
// 应用层只允许 loopback baseURL（localhost / 127.0.0.0/8 / ::1）：测试环境 billing +
// new-api 同机 loopback；生产由本机 sidecar 终止跨机 mTLS，应用只连本机 sidecar。
// 跨机地址（不论 http 还是 https）一律 fail-closed（启动拒绝 → 钱包路由不挂载）。
//
// 不拿 scheme==https 当 mTLS 证据：http.Client 没有 client cert / private CA /
// TLSClientConfig，https 只代表服务端 TLS，不满足双向身份；真 mTLS 由 sidecar 在部署
// 门禁完成并留证。这是把 R3 边界收紧（跨机一律 fail-closed），不是放宽。
//
// 不做 SSRF/私网过滤：billing 是受信内部服务，跨机私网可达性 + ACL 由部署侧负责（契约 §5）。
func validateWischoicerBillingBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme must be http or https, got %q", u.Scheme)
	}
	host := u.Hostname() // 纯 hostname，已剥端口与 IPv6 方括号
	if host == "" {
		return fmt.Errorf("host must not be empty")
	}
	if !isLoopbackHost(host) {
		return fmt.Errorf("only loopback baseURL allowed (sidecar-only); cross-machine address must fail-closed: host=%q", host)
	}
	return nil
}

// isLoopbackHost 判定纯 hostname（无端口）是否为 loopback。只精确匹配 "localhost"，
// IP 走 net.ParseIP + IsLoopback——禁止用字符串前缀判断，避免 "127.evil.example" 这类
// 以 "127." 开头的外部 DNS 主机被误判为本机（R2 复审 P1-1）。
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// parseWischoicerRechargeTestUserIDs 解析逗号分隔的用户 ID 白名单。非法项被跳过
// （不 fail-fast，避免一个坏值阻塞启动）；空字符串返回空 map。
func parseWischoicerRechargeTestUserIDs(raw string) map[int]struct{} {
	out := map[int]struct{}{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out
	}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.Atoi(part)
		if err != nil || id <= 0 {
			continue
		}
		out[id] = struct{}{}
	}
	return out
}

// IsWischoicerRechargeAmountAllowed 判断 amountCents 是否对该用户开放。
//
// 普通用户只能选 ¥50/¥100/¥200/¥500 四档；¥1（100 分）仅当用户在服务端测试白名单中
// 才可达（测试授权路径）。前端无法改金额——这是服务端权威门禁，绕过前端直接构造
// 请求（如 amountCents=100 的普通用户、或 amountCents=3000 的越界金额）一律被拒。
func IsWischoicerRechargeAmountAllowed(amountCents int64, userID int) bool {
	if amountCents == WischoicerRechargeTestAmountCents {
		_, ok := WischoicerRechargeTestUserIDs[userID]
		return ok
	}
	// WischoicerRechargeAllowedAmountCents 已升序；二分查找判定。
	idx := sort.Search(len(WischoicerRechargeAllowedAmountCents), func(i int) bool {
		return WischoicerRechargeAllowedAmountCents[i] >= amountCents
	})
	return idx < len(WischoicerRechargeAllowedAmountCents) && WischoicerRechargeAllowedAmountCents[idx] == amountCents
}

// 统一收银台新链路（#123 / #116 Q14=A）的金额边界：任意整数元 1..100000。
// 以分表示：最小 100（¥1）、最大 10000000（¥100000）。
const (
	UnifiedRechargeMinAmountCents int64 = 100
	UnifiedRechargeMaxAmountCents int64 = 10_000_000
)

// IsUnifiedRechargeQuantityAllowed 是新链路的独立旁路门禁（#123）：判断 amountCents
// 是否对应合法的「任意整数元」充值步数（quantity = amountCents/100，步长 1 元）。
// 0、负数、非整元分（如 1050 分 = ¥10.5）、超 ¥100000 一律拒绝；Billing 侧再按 SKU
// 版本 benefitSpec（min/max/step）做第二层校验。它绝不替代也不修改 legacy 六档
// IsWischoicerRechargeAmountAllowed——两条链路的门禁严格分离，开关回退即恢复旧门禁。
func IsUnifiedRechargeQuantityAllowed(amountCents int64) bool {
	return amountCents >= UnifiedRechargeMinAmountCents &&
		amountCents <= UnifiedRechargeMaxAmountCents &&
		amountCents%100 == 0
}
