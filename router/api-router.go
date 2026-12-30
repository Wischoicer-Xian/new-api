package router

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/service/authz"

	// Import oauth package to register providers via init()
	_ "github.com/QuantumNous/new-api/oauth"

	"github.com/gin-contrib/gzip"
	"github.com/gin-gonic/gin"
)

// registerDashboardWrite keeps existing clients on the same handler chain as
// consoles behind CDNs that forward POST but reject PATCH or DELETE.
func registerDashboardWrite(group *gin.RouterGroup, method, path, postPath string, handlers ...gin.HandlerFunc) {
	middleware.DeclareDashboardPostAlias(method, joinPaths(group.BasePath(), path), joinPaths(group.BasePath(), postPath))
	group.Handle(method, path, handlers...)
	group.POST(postPath, handlers...)
}

func SetApiRouter(router *gin.Engine) {
	// SSO endpoint sits outside the rate-limited group to avoid blocking
	// cross-platform login. Access is already gated by a server-generated
	// access_token, so rate-limiting is unnecessary and causes browser blank pages.
	ssoRouter := router.Group("/api")
	ssoRouter.Use(middleware.RouteTag("api"))
	ssoRouter.Use(gzip.Gzip(gzip.DefaultCompression))
	ssoRouter.Use(middleware.BodyStorageCleanup())
	ssoRouter.Use(middleware.AnonymousRequestBodyLimit())
	fees := ssoRouter.Group("/internal/wischoicer/fees/:id", middleware.NoStore(), middleware.WischoicerFeeReadAuth(), controller.ManagedFeeOwner)
	fees.GET("/balance", controller.ManagedBalance)
	fees.GET("/summary", controller.GetFeatureUsageSummary)
	fees.GET("/tasks", controller.GetManagedFeatureUsageTasks)
	fees.GET("/details", controller.GetManagedFeatureUsageDetails)
	fees.GET("/analytics", controller.GetFeatureUsageAnalytics)
	if common.WischoicerSubscriptionGrantEnabled {
		subGrants := ssoRouter.Group("/internal/wischoicer/subscriptions/grants", middleware.NoStore(), middleware.WischoicerSubscriptionGrantAuth())
		subGrants.POST("", controller.PostWischoicerSubscriptionGrant)
		subGrants.GET("/:productCode/:grantKey", controller.GetWischoicerSubscriptionGrant)
		subGrants.POST("/:productCode/:grantKey/void", controller.PostWischoicerSubscriptionGrantVoid)
	}
	ssoRouter.POST("/internal/wischoicer/identity/revoke", middleware.NoStore(), middleware.WischoicerIdentityAuth(), controller.UpdateManagedCredentials(true))
	ssoRouter.POST("/internal/wischoicer/identity/password", middleware.NoStore(), middleware.WischoicerIdentityAuth(), controller.UpdateManagedCredentials(false))
	ssoRouter.POST("/internal/wischoicer/identity/recover", middleware.NoStore(), middleware.WischoicerIdentityAuth(), controller.RecoverWischoicer)
	// WIS-1085 U1 只读身份对账：按 cloud_id 查身份行与撤销状态，供孤儿户采纳与注销三值判定。
	ssoRouter.POST("/internal/wischoicer/identity/lookup", middleware.NoStore(), middleware.WischoicerIdentityAuth(), controller.LookupWischoicer)
	ssoRouter.POST("/internal/wischoicer/identity", middleware.NoStore(), middleware.WischoicerIdentityAuth(), controller.ProvisionWischoicer)
	// #115 存量企业主拆分迁移：停用自建普通 Key 并清理个人认证渠道，仅内部身份令牌可调用。
	ssoRouter.POST("/internal/wischoicer/identity/enterprise-detach", middleware.NoStore(), middleware.WischoicerIdentityAuth(), controller.DetachEnterprisePersonalCredentials)
	// WIS-1086（RFC v4）T10 原子主体转换：PUT 幂等推进 PERSONAL/ENTERPRISE 阶段，
	// GET 只读对账。挂在根级新组（不经 /api 网关代理，api_auth_rule 不动），前置
	// 中间件与 ssoRouter 对齐，NoStore 在鉴权之前（401 JSON 也带 no-store）。
	managedIdentities := router.Group("/internal/wischoicer/managed-identities/:cloudId")
	managedIdentities.Use(middleware.RouteTag("api"))
	managedIdentities.Use(gzip.Gzip(gzip.DefaultCompression))
	managedIdentities.Use(middleware.BodyStorageCleanup())
	managedIdentities.Use(middleware.AnonymousRequestBodyLimit())
	managedIdentities.PUT("/migration", middleware.NoStore(), middleware.WischoicerIdentityAuthJSON(), controller.PutManagedIdentityMigration)
	managedIdentities.GET("/migration", middleware.NoStore(), middleware.WischoicerIdentityAuthJSON(), controller.GetManagedIdentityMigration)
	// #31 企业专用 Scoped PAT：供 wischoicer-user 为主账号自动签发、轮换、撤销固定属性的
	// PAT。三元组核验归属；只认独立服务令牌。NoStore 在鉴权中间件之前，401 也带 no-store。
	ssoRouter.POST("/internal/wischoicer/identity/scoped-pat/ensure", middleware.NoStore(), middleware.WischoicerIdentityAuth(), controller.EnsureEnterprisePAT)
	ssoRouter.POST("/internal/wischoicer/identity/scoped-pat/rotate", middleware.NoStore(), middleware.WischoicerIdentityAuth(), controller.RotateEnterprisePAT)
	ssoRouter.POST("/internal/wischoicer/identity/scoped-pat/revoke", middleware.NoStore(), middleware.WischoicerIdentityAuth(), controller.RevokeEnterprisePAT)
	// WIS-1060（RFC v1）: legacy PAT→session 入口的分阶段收口在注册处二选一。消费 boot
	// 解析好的 common.LegacySsoPatDisabled（InitEnv 一次性读取，此处不重复读 env）：
	// true（cutover/fallback）只挂 NoStore + 410 终止处理器；false/未设置原样注册旧链。
	// 拒绝分支不挂 SsoRateLimit——429 不得遮蔽 410，也不消耗与 /sso/wischoicer/start
	// 共享的 SSO 桶；组级 AnonymousRequestBodyLimit 先行，413（超限）/400（读流失败）
	// 优先级保持不变。
	if common.LegacySsoPatDisabled {
		ssoRouter.POST("/sso/login", middleware.NoStore(), controller.SsoLoginGone)
	} else {
		ssoRouter.POST("/sso/login", middleware.SsoRateLimit(), controller.SsoLogin)
	}
	// RFC v4 §2 N1: SSO v2 浏览器入口。仅在 WischoicerSsoEnabled=true（boot 已校验 origin/
	// authorize-url 合法）时挂载；SsoRateLimit 先于 handler（429 不建 flow，不写 auth_flows）。
	// C2 authorize 走另一条 internal-auth group（N2/N4），不在此。
	if common.WischoicerSsoEnabled {
		ssoRouter.GET("/sso/wischoicer/start", middleware.SsoRateLimit(), controller.SsoStart)
		// RFC v4 §2 N5 + 记星 edec1c4b: callback（浏览器回跳，消费 F2 + bsid 校验建 session）。public。
		ssoRouter.GET("/sso/wischoicer/callback", controller.SsoCallback)
		// RFC v4 §2 N4-C2 + 记星 edec1c4b: C2 authorize（user-service broker 调，mint F2）。
		// 挂 WischoicerSsoInternalAuth（sso-service-token，N2）——internal-auth group，禁落 public/UserAuth 无鉴权。
		ssoRouter.POST("/sso/wischoicer/authorize", middleware.WischoicerSsoInternalAuth(), controller.SsoAuthorize)
	}

	apiRouter := router.Group("/api")
	apiRouter.Use(middleware.RouteTag("api"))
	apiRouter.Use(gzip.Gzip(gzip.DefaultCompression))
	apiRouter.Use(middleware.AccessTokenAudit())
	apiRouter.Use(middleware.BodyStorageCleanup()) // 清理请求体存储
	apiRouter.Use(middleware.GlobalAPIRateLimit())
	anonymousRequestBodyLimit := middleware.AnonymousRequestBodyLimit()
	{
		apiRouter.GET("/setup", controller.GetSetup)
		apiRouter.POST("/setup", anonymousRequestBodyLimit, controller.PostSetup)
		apiRouter.GET("/status", controller.GetStatus)
		apiRouter.GET("/uptime/status", controller.GetUptimeKumaStatus)
		apiRouter.GET("/models", middleware.UserAuth(), controller.DashboardListModels)
		apiRouter.GET("/status/test", middleware.AdminAuth(), controller.TestStatus)
		// WIS-460 preflight：internal/admin-only 只读额度预检，供 wischoicer-user 门面调用（纯读，不 reserve/decrease）。
		apiRouter.POST("/preflight-quote", middleware.AdminAuth(), controller.QuotePreConsume)
		apiRouter.GET("/notice", controller.GetNotice)
		apiRouter.GET("/user-agreement", controller.GetUserAgreement)
		apiRouter.GET("/privacy-policy", controller.GetPrivacyPolicy)
		apiRouter.GET("/about", controller.GetAbout)
		//apiRouter.GET("/midjourney", controller.GetMidjourney)
		apiRouter.GET("/home_page_content", controller.GetHomePageContent)
		apiRouter.GET("/pricing", middleware.DisableCache(), middleware.HeaderNavModuleAuth("pricing"), controller.GetPricing)
		perfMetricsRoute := apiRouter.Group("/perf-metrics")
		perfMetricsRoute.Use(middleware.DisableCache(), middleware.HeaderNavModulePublicOrUserAuth("pricing"))
		{
			perfMetricsRoute.GET("/summary", controller.GetPerfMetricsSummary)
			perfMetricsRoute.GET("", controller.GetPerfMetrics)
		}
		apiRouter.GET("/rankings", middleware.HeaderNavModuleAuth("rankings"), controller.GetRankings)
		apiRouter.GET("/verification", middleware.DisableCache(), middleware.EmailVerificationRateLimit(), middleware.TurnstileCheck(), controller.SendEmailVerification)
		apiRouter.GET("/reset_password", middleware.DisableCache(), middleware.CriticalRateLimit(), middleware.EmailVerificationRateLimit(), middleware.TurnstileCheck(), controller.SendPasswordResetEmail)
		apiRouter.POST("/user/reset", middleware.DisableCache(), middleware.CriticalRateLimit(), anonymousRequestBodyLimit, controller.ResetPassword)
		// OAuth routes - specific routes must come before :provider wildcard
		apiRouter.POST("/oauth/state", middleware.CriticalRateLimit(), middleware.DisableCache(), middleware.TryUserAuth(), anonymousRequestBodyLimit, controller.GenerateOAuthCode)
		apiRouter.POST("/oauth/email/bind/start", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("account-security"), middleware.EmailVerificationRateLimit(), middleware.DisableCache(), controller.EmailBindStart)
		apiRouter.POST("/oauth/email/bind/resend", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("account-security"), middleware.EmailVerificationRateLimit(), middleware.DisableCache(), controller.EmailBindResend)
		apiRouter.POST("/oauth/email/bind", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("account-security"), middleware.DisableCache(), controller.EmailBind)
		// WeChat uses its existing authorization-code service.
		apiRouter.GET("/oauth/wechat", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.WeChatAuth)
		apiRouter.POST("/oauth/wechat/bind", middleware.UserAuth(), middleware.CriticalRateLimit(), controller.WeChatBind)
		apiRouter.GET("/oauth/telegram/login", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.TelegramLegacyAuth)
		apiRouter.POST("/oauth/telegram/bind/start", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.DisableCache(), controller.TelegramLegacyAuth)
		apiRouter.GET("/oauth/telegram/bind/:flow_token", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.TelegramLegacyAuth)
		// Standard OAuth providers (GitHub, Discord, OIDC, LinuxDO, Telegram) - unified route
		apiRouter.GET("/oauth/:provider", middleware.CriticalRateLimit(), middleware.DisableCache(), middleware.TryUserAuth(), controller.HandleOAuth)
		apiRouter.GET("/ratio_config", middleware.CriticalRateLimit(), controller.GetRatioConfig)

		apiRouter.POST("/stripe/webhook", anonymousRequestBodyLimit, controller.StripeWebhook)
		apiRouter.POST("/creem/webhook", anonymousRequestBodyLimit, controller.CreemWebhook)
		apiRouter.POST("/waffo/webhook", anonymousRequestBodyLimit, controller.WaffoWebhook)
		// :env separates test vs prod URLs so the operator can register each
		// in Pancake's matching webhook slot; handler enforces env match.
		apiRouter.POST("/waffo-pancake/webhook/:env", anonymousRequestBodyLimit, controller.WaffoPancakeWebhook)

		// Universal secure verification routes
		apiRouter.GET("/verify/methods", middleware.UserAuth(), middleware.DisableCache(), controller.GetVerificationMethods)
		apiRouter.POST("/verify", middleware.UserAuth(), middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.UniversalVerify)

		// Wischoicer 钱包 UserAuth façade（WIS-545 S2）：浏览器 ↔ new-api 钱包。
		// 仅在 Token A + billing 基址配置齐全时挂载（fail-closed）；UserAuth 保护，
		// numeric user ID 只从登录上下文派生；金额档位服务端门禁。浏览器永远拿不到
		// billing 地址/token/内部错误码（详见 controller/wischoicer_wallet.go）。
		// config / solvency / credit 会返回 quota，只面向持访问令牌的机器调用方
		// （controller 内校验），Scoped PAT 经 middleware/access_token_routes.go 放行。
		//
		// #244 旧订单入口撤下：旧建单 / 旧列表 / 旧详情三条路由只在
		// WISCHOICER_LEGACY_ORDER_ROUTES_ENABLED 显式为 "true" 的兼容模式注册，默认撤下
		// （路由不存在即 404，鉴权或业务拒绝都不算撤路由）。活动、solvency、config、
		// credit 与下面三条只读端点不随该开关闭合。钱包 W×U×K 的生效姿态见
		// common.ResolveWischoicerRechargePosture。
		if common.WischoicerWalletRechargeEnabled {
			walletRoute := apiRouter.Group("/wallet", middleware.UserAuth())
			{
				walletRoute.GET("/recharges/config", middleware.DisableCache(), controller.GetWischoicerWalletRechargeConfig)
				// 只读活动配置透出（浏览器会话可用；fail-closed 见 controller）。
				walletRoute.GET("/recharges/promotion", middleware.DisableCache(), controller.GetWischoicerWalletRechargePromotion)
				walletRoute.GET("/recharges/solvency", middleware.DisableCache(), controller.GetWischoicerWalletSolvency)
				if common.WischoicerLegacyOrderRoutesEnabled {
					walletRoute.POST("/recharges", middleware.CriticalRateLimit(), controller.CreateWischoicerWalletRecharge)
					walletRoute.GET("/recharges", controller.ListWischoicerWalletRecharges)
					walletRoute.GET("/recharges/:orderNo", controller.GetWischoicerWalletRecharge)
				}
				walletRoute.GET("/recharges/:orderNo/credit", middleware.DisableCache(), controller.GetWischoicerWalletRechargeCredit)
				// #244 只读能力与充值历史：取代旧列表探活与旧详情查单，钱包 ID 只来自登录态。
				walletRoute.GET("/recharge-capabilities", middleware.DisableCache(), controller.GetWischoicerWalletRechargeCapabilities)
				walletRoute.GET("/recharge-history", middleware.DisableCache(), controller.ListWischoicerWalletRechargeHistory)
				walletRoute.GET("/recharge-history/:orderNo", middleware.DisableCache(), controller.GetWischoicerWalletRechargeHistory)
			}
		}

		// Wischoicer 统一收银台新链路充值入口（#123）：仅在钱包 façade 已挂载
		// （Token A + 基址齐备）且新链路开关显式开启时挂载（开关关闭时本块整体
		// 不存在）。金额边界按任意整数元 1..100000 由
		// 服务端权威校验（见 controller/wischoicer_wallet.go），浏览器 body 无任何
		// 切换链路或绕过门禁的字段。#125 补齐查单轮询与首取码/换码代理：新链路
		// 建单响应不含 codeUrl，二维码经 payment-attempts 唯一入口获取，归属由
		// façade 先校验（billing 内部链只锚 Token product）。
		if common.WischoicerWalletRechargeEnabled && common.WischoicerUnifiedRechargeEnabled {
			unifiedWalletRoute := apiRouter.Group("/wallet", middleware.UserAuth())
			unifiedWalletRoute.POST("/unified-recharges", middleware.CriticalRateLimit(), controller.CreateWischoicerWalletUnifiedRecharge)
			unifiedWalletRoute.GET("/unified-recharges/:orderNo", controller.GetWischoicerWalletUnifiedRecharge)
			// #125 R1（m1）：取码是资金敏感动作且一次充值会多次调用（首码 + 显式
			// 重试），与登录共用的按 IP CriticalRateLimit 桶会被同一出口 IP 的取码
			// 重试挤占；改为按用户 ID 的独立 scope 桶（UserAuth 之后的按用户限流）。
			unifiedWalletRoute.POST("/unified-recharges/:orderNo/payment-attempts", middleware.UserCriticalRateLimit("unified-recharge"), controller.CreateWischoicerUnifiedPaymentAttempt)
		}

		userRoute := apiRouter.Group("/user")
		{
			userRoute.POST("/auth/refresh", middleware.SessionCookieOriginGuard(), middleware.CriticalRateLimit(), middleware.DisableCache(), controller.RefreshAuth)
			userRoute.POST("/auth/logout", middleware.SessionCookieOriginGuard(), middleware.CriticalRateLimit(), middleware.DisableCache(), controller.AuthLogout)
			userRoute.POST("/register", middleware.CriticalRateLimit(), anonymousRequestBodyLimit, middleware.TurnstileCheck(), controller.Register)
			userRoute.GET("/login/encryption-key", middleware.DisableCache(), controller.GetPasswordEncryptionKey)
			userRoute.POST("/login", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, middleware.TurnstileCheck(), controller.Login)
			userRoute.POST("/login/2fa", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.Verify2FALogin)
			userRoute.POST("/login/verify", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.VerifyLogin)
			userRoute.POST("/login/passkey/begin", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.LoginPasskeyBegin)
			userRoute.POST("/login/passkey/finish", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.LoginPasskeyFinish)
			userRoute.POST("/passkey/login/begin", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.PasskeyLoginBegin)
			userRoute.POST("/passkey/login/finish", middleware.CriticalRateLimit(), middleware.DisableCache(), anonymousRequestBodyLimit, controller.PasskeyLoginFinish)
			//userRoute.POST("/tokenlog", middleware.CriticalRateLimit(), controller.TokenLog)
			userRoute.POST("/epay/notify", anonymousRequestBodyLimit, controller.EpayNotify)
			userRoute.GET("/epay/notify", controller.EpayNotify)
			userRoute.GET("/groups", controller.GetUserGroups)

			selfRoute := userRoute.Group("/")
			selfRoute.Use(middleware.DisableCache(), middleware.UserAuth())
			{
				selfRoute.GET("/sessions", middleware.DisableCache(), controller.GetLoginSessions)
				registerDashboardWrite(selfRoute, http.MethodDelete, "/sessions/:sid", "/sessions/:sid/revoke", middleware.DisableCache(), controller.DeleteLoginSession)
				selfRoute.POST("/sessions/revoke-others", middleware.DisableCache(), controller.RevokeOtherLoginSessions)
				selfRoute.GET("/self/groups", controller.GetUserGroups)
				selfRoute.GET("/self", controller.GetSelf)
				selfRoute.GET("/models", controller.GetUserModels)
				selfRoute.PUT("/self", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.UpdateSelf)
				registerDashboardWrite(selfRoute, http.MethodDelete, "/self", "/self/close", middleware.DisableCache(), controller.DeleteSelf)
				// Fork-compatible legacy token endpoints retained during the scoped-token migration.
				selfRoute.GET("/token", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), middleware.DisableCache(), controller.GenerateAccessToken)
				selfRoute.GET("/token/status", middleware.DisableCache(), controller.GetAccessTokenStatus)
				selfRoute.POST("/token", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), middleware.DisableCache(), controller.GenerateAccessToken)
				selfRoute.DELETE("/token", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), middleware.DisableCache(), controller.RevokeAccessToken)
				accessTokenRoute := selfRoute.Group("/access_tokens")
				accessTokenRoute.Use(middleware.DisableCache())
				{
					accessTokenRoute.GET("", controller.ListAccessTokens)
					accessTokenRoute.GET("/catalog", controller.GetAccessTokenCatalog)
					accessTokenRoute.GET("/scopes", controller.GetAccessTokenScopes)
					accessTokenRoute.POST("", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), controller.CreateAccessToken)
					registerDashboardWrite(accessTokenRoute, http.MethodPatch, "/:id", "/:id/update", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), controller.UpdateAccessToken)
					registerDashboardWrite(accessTokenRoute, http.MethodDelete, "/:id", "/:id/delete", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), controller.DeleteAccessToken)
					registerDashboardWrite(accessTokenRoute, http.MethodDelete, "/legacy", "/legacy/revoke", middleware.CriticalRateLimit(), middleware.UserCriticalRateLimit("access-token"), controller.RevokeLegacyAccessToken)
				}
				selfRoute.GET("/passkey", controller.PasskeyStatus)
				selfRoute.POST("/passkey/register/begin", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.PasskeyRegisterBegin)
				selfRoute.POST("/passkey/register/finish", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.PasskeyRegisterFinish)
				selfRoute.POST("/passkey/verify/begin", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.PasskeyVerifyBegin)
				selfRoute.POST("/passkey/verify/finish", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.PasskeyVerifyFinish)
				registerDashboardWrite(selfRoute, http.MethodDelete, "/passkey", "/passkey/remove", middleware.DisableCache(), controller.PasskeyDelete)
				selfRoute.GET("/aff", controller.GetAffCode)
				selfRoute.GET("/topup/info", controller.GetTopUpInfo)
				selfRoute.GET("/topup/self", controller.GetUserTopUps)
				selfRoute.POST("/topup", middleware.CriticalRateLimit(), controller.TopUp)
				selfRoute.POST("/pay", middleware.CriticalRateLimit(), controller.RequestEpay)
				selfRoute.POST("/amount", controller.RequestAmount)
				selfRoute.POST("/stripe/pay", middleware.CriticalRateLimit(), controller.RequestStripePay)
				selfRoute.POST("/stripe/amount", controller.RequestStripeAmount)
				selfRoute.POST("/creem/pay", middleware.CriticalRateLimit(), controller.RequestCreemPay)
				selfRoute.POST("/waffo/amount", controller.RequestWaffoAmount)
				selfRoute.POST("/waffo/pay", middleware.CriticalRateLimit(), controller.RequestWaffoPay)
				selfRoute.POST("/waffo-pancake/amount", controller.RequestWaffoPancakeAmount)
				selfRoute.POST("/waffo-pancake/pay", middleware.CriticalRateLimit(), controller.RequestWaffoPancakePay)
				selfRoute.POST("/aff_transfer", middleware.UserCriticalRateLimit("aff-transfer"), controller.TransferAffQuota)
				selfRoute.PUT("/setting", controller.UpdateUserSetting)

				// 2FA routes
				selfRoute.GET("/2fa/status", controller.Get2FAStatus)
				selfRoute.POST("/2fa/setup", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.Setup2FA)
				selfRoute.POST("/2fa/enable", middleware.UserCriticalRateLimit("security-verification"), middleware.DisableCache(), controller.Enable2FA)
				selfRoute.POST("/2fa/disable", middleware.DisableCache(), controller.Disable2FA)
				selfRoute.POST("/2fa/backup_codes", middleware.DisableCache(), controller.RegenerateBackupCodes)

				// Check-in routes
				selfRoute.GET("/checkin", controller.GetCheckinStatus)
				selfRoute.POST("/checkin", middleware.TurnstileCheck(), controller.DoCheckin)

				// Custom OAuth bindings
				selfRoute.GET("/oauth/bindings", controller.GetUserOAuthBindings)
				registerDashboardWrite(selfRoute, http.MethodDelete, "/oauth/bindings/:provider_id", "/oauth/bindings/:provider_id/unbind", controller.UnbindCustomOAuth)
			}

			adminRoute := userRoute.Group("/")
			adminRoute.Use(middleware.AdminAuth())
			{
				adminRoute.GET("/", controller.GetAllUsers)
				adminRoute.GET("/topup", controller.GetAllTopUps)
				adminRoute.POST("/topup/complete", controller.AdminCompleteTopUp)
				adminRoute.GET("/search", controller.SearchUsers)
				adminRoute.GET("/:id/oauth/bindings", controller.GetUserOAuthBindingsByAdmin)
				registerDashboardWrite(adminRoute, http.MethodDelete, "/:id/oauth/bindings/:provider_id", "/:id/oauth/bindings/:provider_id/unbind", controller.UnbindCustomOAuthByAdmin)
				registerDashboardWrite(adminRoute, http.MethodDelete, "/:id/bindings/:binding_type", "/:id/bindings/:binding_type/clear", controller.AdminClearUserBinding)
				adminRoute.GET("/:id", controller.GetUser)
				adminRoute.POST("/", controller.CreateUser)
				adminRoute.POST("/manage", controller.ManageUser)
				adminRoute.PUT("/", controller.UpdateUser)
				registerDashboardWrite(adminRoute, http.MethodDelete, "/:id", "/:id/delete", controller.DeleteUser)
				registerDashboardWrite(adminRoute, http.MethodDelete, "/:id/reset_passkey", "/:id/reset_passkey", controller.AdminResetPasskey)
				adminRoute.POST("/:id/generate_access_token", controller.AdminGenerateAccessToken)

				// Admin 2FA routes
				adminRoute.GET("/2fa/stats", controller.Admin2FAStats)
				registerDashboardWrite(adminRoute, http.MethodDelete, "/:id/2fa", "/:id/2fa/disable", controller.AdminDisable2FA)
			}
		}

		// Subscription billing (plans, purchase, admin management)
		subscriptionRoute := apiRouter.Group("/subscription")
		subscriptionRoute.Use(middleware.UserAuth())
		{
			subscriptionRoute.GET("/plans", controller.GetSubscriptionPlans)
			subscriptionRoute.GET("/self", controller.GetSubscriptionSelf)
			subscriptionRoute.PUT("/self/preference", controller.UpdateSubscriptionPreference)
			subscriptionRoute.POST("/balance/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestBalancePay)
			subscriptionRoute.POST("/epay/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestEpay)
			subscriptionRoute.POST("/stripe/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestStripePay)
			subscriptionRoute.POST("/creem/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestCreemPay)
			subscriptionRoute.POST("/waffo-pancake/pay", middleware.CriticalRateLimit(), controller.SubscriptionRequestWaffoPancakePay)
		}
		subscriptionAdminRoute := apiRouter.Group("/subscription/admin")
		subscriptionAdminRoute.Use(middleware.AdminAuth())
		{
			subscriptionAdminRoute.GET("/plans", controller.AdminListSubscriptionPlans)
			subscriptionAdminRoute.POST("/plans", controller.AdminCreateSubscriptionPlan)
			subscriptionAdminRoute.PUT("/plans/:id", controller.AdminUpdateSubscriptionPlan)
			registerDashboardWrite(subscriptionAdminRoute, http.MethodPatch, "/plans/:id", "/plans/:id/status", controller.AdminUpdateSubscriptionPlanStatus)
			subscriptionAdminRoute.POST("/bind", controller.AdminBindSubscription)
			subscriptionAdminRoute.POST("/plans/:id/subscriptions/reset", controller.AdminResetPlanSubscriptions)

			// User subscription management (admin)
			subscriptionAdminRoute.GET("/users/:id/subscriptions", controller.AdminListUserSubscriptions)
			subscriptionAdminRoute.POST("/users/:id/subscriptions", controller.AdminCreateUserSubscription)
			subscriptionAdminRoute.POST("/users/:id/subscriptions/reset", controller.AdminResetUserSubscriptionsByPlan)
			subscriptionAdminRoute.POST("/user_subscriptions/:id/invalidate", controller.AdminInvalidateUserSubscription)
			registerDashboardWrite(subscriptionAdminRoute, http.MethodDelete, "/user_subscriptions/:id", "/user_subscriptions/:id/delete", controller.AdminDeleteUserSubscription)
		}

		// Subscription payment callbacks (no auth)
		apiRouter.POST("/subscription/epay/notify", anonymousRequestBodyLimit, controller.SubscriptionEpayNotify)
		apiRouter.GET("/subscription/epay/notify", controller.SubscriptionEpayNotify)
		apiRouter.GET("/subscription/epay/return", controller.SubscriptionEpayReturn)
		apiRouter.POST("/subscription/epay/return", anonymousRequestBodyLimit, controller.SubscriptionEpayReturn)
		optionRoute := apiRouter.Group("/option")
		optionRoute.Use(middleware.RootAuth())
		{
			optionRoute.GET("/", controller.GetOptions)
			optionRoute.GET("/request_policy", controller.GetRequestPolicy)
			registerDashboardWrite(optionRoute, http.MethodPatch, "/request_policy", "/request_policy", controller.UpdateRequestPolicy)
			optionRoute.PUT("/", controller.UpdateOption)
			optionRoute.PUT("/passkey/domains", controller.UpdatePasskeyDomains)
			optionRoute.GET("/model_pricing", controller.GetModelPricingConfig)
			optionRoute.GET("/model_pricing/issues", controller.GetModelPricingIssues)
			registerDashboardWrite(optionRoute, http.MethodPatch, "/model_pricing", "/model_pricing", controller.UpdateModelPricingConfig)
			optionRoute.POST("/model_pricing/convert", controller.PreviewModelPricingConversion)
			optionRoute.POST("/model_pricing/preview", controller.PreviewModelPricing)
			optionRoute.POST("/payment_compliance", controller.ConfirmPaymentCompliance)
			optionRoute.GET("/channel_affinity_cache", controller.GetChannelAffinityCacheStats)
			registerDashboardWrite(optionRoute, http.MethodDelete, "/channel_affinity_cache", "/channel_affinity_cache/clear", controller.ClearChannelAffinityCache)
			optionRoute.POST("/rest_model_ratio", controller.ResetModelRatio)
			optionRoute.GET("/waffo-pancake/catalog", controller.ListWaffoPancakeCatalog)
			optionRoute.POST("/waffo-pancake/pair", controller.CreateWaffoPancakePair)
			optionRoute.POST("/waffo-pancake/save", controller.SaveWaffoPancake)
			optionRoute.POST("/waffo-pancake/subscription-product", controller.CreateWaffoPancakeSubscriptionProduct)
			optionRoute.GET("/waffo-pancake/subscription-product-options", controller.ListWaffoPancakeSubscriptionProductOptions)
		}

		// Custom OAuth provider management (root only)
		customOAuthRoute := apiRouter.Group("/custom-oauth-provider")
		customOAuthRoute.Use(middleware.RootAuth())
		{
			customOAuthRoute.POST("/discovery", controller.FetchCustomOAuthDiscovery)
			customOAuthRoute.GET("/", controller.GetCustomOAuthProviders)
			customOAuthRoute.GET("/:id", controller.GetCustomOAuthProvider)
			customOAuthRoute.POST("/", controller.CreateCustomOAuthProvider)
			customOAuthRoute.PUT("/:id", controller.UpdateCustomOAuthProvider)
			registerDashboardWrite(customOAuthRoute, http.MethodDelete, "/:id", "/:id/delete", controller.DeleteCustomOAuthProvider)
		}
		performanceRoute := apiRouter.Group("/performance")
		performanceRoute.Use(middleware.RootAuth())
		{
			performanceRoute.GET("/stats", controller.GetPerformanceStats)
			registerDashboardWrite(performanceRoute, http.MethodDelete, "/disk_cache", "/disk_cache/clear", controller.ClearDiskCache)
			performanceRoute.POST("/reset_stats", controller.ResetPerformanceStats)
			performanceRoute.POST("/gc", controller.ForceGC)
			performanceRoute.GET("/logs", controller.GetLogFiles)
			registerDashboardWrite(performanceRoute, http.MethodDelete, "/logs", "/logs/clear", controller.CleanupLogFiles)
		}
		ratioSyncRoute := apiRouter.Group("/ratio_sync")
		ratioSyncRoute.Use(middleware.RootAuth())
		{
			ratioSyncRoute.GET("/channels", controller.GetSyncableChannels)
			ratioSyncRoute.POST("/fetch", controller.FetchUpstreamRatios)
		}
		taskPluginRoute := apiRouter.Group("/plugin/task")
		taskPluginRoute.Use(middleware.RootAuth())
		{
			taskPluginRoute.GET("", controller.ListTaskPlugins)
			taskPluginRoute.POST("", controller.UploadTaskPlugin)
			taskPluginRoute.PUT("", controller.UploadTaskPlugin)
			taskPluginRoute.GET("/runtime/status", controller.GetTaskPluginRuntime)
			taskPluginRoute.GET("/marketplace/sources", controller.GetTaskPluginMarketplaceSources)
			taskPluginRoute.PUT("/marketplace/sources", controller.UpdateTaskPluginMarketplaceSources)
			taskPluginRoute.GET("/:key", controller.GetTaskPlugin)
			taskPluginRoute.GET("/:key/icon", controller.GetTaskPluginIcon)
			taskPluginRoute.GET("/:key/versions", controller.GetTaskPluginVersions)
			taskPluginRoute.POST("/:key/activate", controller.ActivateTaskPlugin)
			taskPluginRoute.POST("/:key/status", controller.SetTaskPluginStatus)
			taskPluginRoute.POST("/:key/dryrun", controller.DryRunTaskPlugin)
			registerDashboardWrite(taskPluginRoute, http.MethodDelete, "/:key/versions/:version", "/:key/versions/:version/delete", controller.DeleteTaskPluginVersion)
		}
		handlePermissionRoute(apiRouter.Group("", middleware.AdminAuth()), http.MethodGet, "/task_plugin_options", authz.TaskPluginBind, controller.GetTaskPluginOptions)
		// Channel editors read the instances to bind them; changing them is
		// plugin management, as installing a plugin is.
		handlePermissionRoute(apiRouter.Group("", middleware.AdminAuth()), http.MethodGet, "/request_plugin/instances", authz.TaskPluginBind, controller.GetRequestPluginInstances)
		requestPluginRoute := apiRouter.Group("/request_plugin")
		requestPluginRoute.Use(middleware.RootAuth())
		{
			requestPluginRoute.PUT("/instances", controller.UpdateRequestPluginInstances)
			requestPluginRoute.POST("/dry_run", controller.DryRunRequestPlugins)
		}
		registerChannelRoutes(apiRouter)
		registerAuthzRoutes(apiRouter)
		tokenRoute := apiRouter.Group("/token")
		tokenRoute.Use(middleware.UserAuth())
		tokenRoute.Use(middleware.TokenOperationAudit())
		{
			tokenRoute.GET("/", controller.GetAllTokens)
			tokenRoute.GET("/search", middleware.SearchRateLimit(), controller.SearchTokens)
			tokenRoute.GET("/auto-groups", controller.GetTokenAutoGroups)
			tokenRoute.GET("/:id", controller.GetToken)
			// 机器调用方（Scoped PAT）用的只读原语：按 token 查区间实际净消费，停用或已软删的令牌也能查。
			tokenRoute.GET("/:id/usage-summary", middleware.DisableCache(), controller.GetTokenUsageSummary)
			tokenRoute.GET("/:id/in-flight", middleware.DisableCache(), controller.GetTokenInFlight)
			tokenRoute.POST("/:id/key", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.GetTokenKey)
			// 机器调用方（Scoped PAT）用的两个原语：原子建 Key（响应含明文 key）、幂等增量调额。
			tokenRoute.POST("/ensure", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.EnsureToken)
			tokenRoute.POST("/:id/quota", middleware.DisableCache(), controller.AdjustTokenQuota)
			tokenRoute.POST("/", controller.AddToken)
			tokenRoute.PUT("/", controller.UpdateToken)
			registerDashboardWrite(tokenRoute, http.MethodDelete, "/:id", "/:id/delete", controller.DeleteToken)
			tokenRoute.POST("/batch", controller.DeleteTokenBatch)
			tokenRoute.POST("/batch/keys", middleware.CriticalRateLimit(), middleware.DisableCache(), controller.GetTokenKeysBatch)
		}

		// Admin token routes (admin creates/updates tokens for any user)
		tokenAdminRoute := apiRouter.Group("/token/admin")
		tokenAdminRoute.Use(middleware.AdminAuth())
		{
			tokenAdminRoute.POST("/", controller.AdminCreateToken)
			tokenAdminRoute.PUT("/:id", controller.AdminUpdateToken)
		}

		usageRoute := apiRouter.Group("/usage")
		usageRoute.Use(middleware.CORS(), middleware.CriticalRateLimit())
		{
			tokenUsageRoute := usageRoute.Group("/token")
			tokenUsageRoute.Use(middleware.TokenAuthReadOnly())
			{
				tokenUsageRoute.GET("/", controller.GetTokenUsage)
			}
		}

		redemptionRoute := apiRouter.Group("/redemption")
		redemptionRoute.Use(middleware.AdminAuth())
		{
			redemptionRoute.GET("/", controller.GetAllRedemptions)
			redemptionRoute.GET("/search", controller.SearchRedemptions)
			redemptionRoute.GET("/:id", controller.GetRedemption)
			redemptionRoute.POST("/", controller.AddRedemption)
			redemptionRoute.POST("/batch", controller.DeleteRedemptionBatch)
			redemptionRoute.PUT("/", controller.UpdateRedemption)
			registerDashboardWrite(redemptionRoute, http.MethodDelete, "/invalid", "/invalid/clear", controller.DeleteInvalidRedemption)
			registerDashboardWrite(redemptionRoute, http.MethodDelete, "/:id", "/:id/delete", controller.DeleteRedemption)
		}
		handlePermissionRoute(apiRouter.Group("", middleware.DisableCache(), middleware.AdminAuth()), http.MethodGet, "/audit", authz.AuditRead, controller.GetAuditLogs)
		apiRouter.GET("/audit/self", middleware.DisableCache(), middleware.UserAuth(), controller.GetAuditLogs)
		logRoute := apiRouter.Group("/log")
		logRoute.GET("/", middleware.AdminAuth(), controller.GetAllLogs)
		logRoute.GET("/stat", middleware.AdminAuth(), controller.GetLogsStat)
		logRoute.GET("/self/stat", middleware.UserAuth(), controller.GetLogsSelfStat)
		logRoute.GET("/channel_affinity_usage_cache", middleware.AdminAuth(), controller.GetChannelAffinityUsageCacheStats)
		logRoute.GET("/search", middleware.AdminAuth(), controller.SearchAllLogs)
		logRoute.GET("/self", middleware.UserAuth(), controller.GetUserLogs)
		logRoute.GET("/export", middleware.AdminAuth(), controller.ExportAllLogs)
		logRoute.GET("/self/export", middleware.UserAuth(), controller.ExportUserLogs)
		logRoute.GET("/self/search", middleware.UserAuth(), middleware.SearchRateLimit(), controller.SearchUserLogs)
		// WIS-499 §4：业务归因费用明细聚合查询（user-self）。
		logRoute.GET("/self/feature-usage/summary", middleware.UserAuth(), controller.GetFeatureUsageSummary)
		logRoute.GET("/self/feature-usage/tasks", middleware.UserAuth(), controller.GetFeatureUsageTasks)
		logRoute.GET("/self/feature-usage/details", middleware.UserAuth(), controller.GetFeatureUsageDetails)
		logRoute.GET("/self/feature-usage/analytics", middleware.UserAuth(), controller.GetFeatureUsageAnalytics)

		systemTaskRoute := apiRouter.Group("/system-task")
		systemTaskRoute.Use(middleware.RootAuth())
		{
			systemTaskRoute.POST("/log-cleanup", controller.CreateLogCleanupSystemTask)
			systemTaskRoute.GET("/list", controller.ListSystemTasks)
			registerDashboardWrite(systemTaskRoute, http.MethodDelete, "/history", "/history/clear", controller.DeleteSystemTaskHistory)
			systemTaskRoute.GET("/current", controller.GetCurrentSystemTask)
			systemTaskRoute.GET("/:task_id", controller.GetSystemTask)
		}
		systemInfoRoute := apiRouter.Group("/system-info")
		systemInfoRoute.Use(middleware.RootAuth())
		{
			systemInfoRoute.GET("/instances", controller.ListSystemInstances)
			systemInfoRoute.GET("/sync", controller.GetNodeSync)
			registerDashboardWrite(systemInfoRoute, http.MethodDelete, "/stale-instances", "/stale-instances/clear", controller.DeleteStaleSystemInstances)
			registerDashboardWrite(systemInfoRoute, http.MethodDelete, "/instances/:node_name", "/instances/:node_name/delete", controller.DeleteStaleSystemInstance)
		}

		// WIS #83 / #88：终态结算转人工的处置入口（root）。只记录人工结论，不自动动钱。
		taskSettlementReviewRoute := apiRouter.Group("/task-settlement-reviews")
		taskSettlementReviewRoute.Use(middleware.RootAuth())
		{
			taskSettlementReviewRoute.GET("", controller.ListTaskSettlementReviews)
			taskSettlementReviewRoute.POST("/:id/resolutions", controller.ResolveTaskSettlementReview)
		}

		dataRoute := apiRouter.Group("/data")
		dataRoute.GET("/perf-metrics/summary", middleware.DisableCache(), middleware.AdminAuth(), controller.GetDashboardPerfMetricsSummary)
		dataRoute.GET("/", middleware.AdminAuth(), controller.GetAllQuotaDates)
		dataRoute.GET("/users", middleware.AdminAuth(), controller.GetQuotaDatesByUser)
		dataRoute.GET("/self", middleware.UserAuth(), controller.GetUserQuotaDates)
		dataRoute.GET("/flow", middleware.AdminAuth(), controller.GetAllFlowQuotaDates)
		dataRoute.GET("/flow/self", middleware.UserAuth(), controller.GetUserFlowQuotaDates)

		logRoute.Use(middleware.CORS(), middleware.CriticalRateLimit())
		{
			logRoute.GET("/token", middleware.TokenAuthReadOnly(), controller.GetLogByKey)
		}
		groupRoute := apiRouter.Group("/group")
		groupRoute.Use(middleware.AdminAuth())
		{
			groupRoute.GET("/", controller.GetGroups)
		}

		prefillGroupRoute := apiRouter.Group("/prefill_group")
		prefillGroupRoute.Use(middleware.AdminAuth())
		{
			prefillGroupRoute.GET("/", controller.GetPrefillGroups)
			prefillGroupRoute.POST("/", controller.CreatePrefillGroup)
			prefillGroupRoute.PUT("/", controller.UpdatePrefillGroup)
			registerDashboardWrite(prefillGroupRoute, http.MethodDelete, "/:id", "/:id/delete", controller.DeletePrefillGroup)
		}

		mjRoute := apiRouter.Group("/mj")
		mjRoute.GET("/self", middleware.UserAuth(), controller.GetUserMidjourney)
		mjRoute.GET("/", middleware.AdminAuth(), controller.GetAllMidjourney)

		taskRoute := apiRouter.Group("/task")
		{
			taskRoute.GET("/self", middleware.UserAuth(), controller.GetUserTask)
			taskRoute.GET("", middleware.AdminAuth(), controller.GetAllTask)
			taskRoute.GET("/:task_id/artifacts", middleware.UserAuth(), controller.GetDashboardTaskArtifacts)
		}

		vendorRoute := apiRouter.Group("/vendors")
		vendorRoute.Use(middleware.AdminAuth())
		{
			vendorRoute.POST("/operations/preview", controller.PreviewVendorOperation)
			vendorRoute.POST("/operations", controller.ApplyVendorOperation)
			vendorRoute.GET("/", controller.GetAllVendors)
			vendorRoute.GET("/search", controller.SearchVendors)
			vendorRoute.GET("/:id", controller.GetVendorMeta)
			vendorRoute.POST("/", controller.CreateVendorMeta)
			vendorRoute.PUT("/", controller.UpdateVendorMeta)
			registerDashboardWrite(vendorRoute, http.MethodDelete, "/:id", "/:id/delete", controller.DeleteVendorMeta)
		}

		modelsRoute := apiRouter.Group("/models")
		modelsRoute.Use(middleware.AdminAuth())
		{
			modelsRoute.GET("/sync_upstream/preview", controller.SyncUpstreamPreview)
			modelsRoute.POST("/sync_upstream", controller.SyncUpstreamModels)
			modelsRoute.POST("/delete", controller.BatchDeleteModelMeta)
			modelsRoute.GET("/missing", controller.GetMissingModels)
			modelsRoute.GET("/square_usage", controller.GetModelSquareUsage)
			modelsRoute.GET("/", controller.GetAllModelsMeta)
			modelsRoute.GET("/search", controller.SearchModelsMeta)
			modelsRoute.GET("/:id", controller.GetModelMeta)
			modelsRoute.POST("/", controller.CreateModelMeta)
			modelsRoute.PUT("/", controller.UpdateModelMeta)
			registerDashboardWrite(modelsRoute, http.MethodDelete, "/:id", "/:id/delete", controller.DeleteModelMeta)
		}

		// Deployments (model deployment management)
		deploymentsRoute := apiRouter.Group("/deployments")
		deploymentsRoute.Use(middleware.AdminAuth())
		{
			deploymentsRoute.GET("/settings", controller.GetModelDeploymentSettings)
			deploymentsRoute.POST("/settings/test-connection", controller.TestIoNetConnection)
			deploymentsRoute.GET("/", controller.GetAllDeployments)
			deploymentsRoute.GET("/search", controller.SearchDeployments)
			deploymentsRoute.POST("/test-connection", controller.TestIoNetConnection)
			deploymentsRoute.GET("/hardware-types", controller.GetHardwareTypes)
			deploymentsRoute.GET("/locations", controller.GetLocations)
			deploymentsRoute.GET("/available-replicas", controller.GetAvailableReplicas)
			deploymentsRoute.POST("/price-estimation", controller.GetPriceEstimation)
			deploymentsRoute.GET("/check-name", controller.CheckClusterNameAvailability)
			deploymentsRoute.POST("/", controller.CreateDeployment)

			deploymentsRoute.GET("/:id", controller.GetDeployment)
			deploymentsRoute.GET("/:id/logs", controller.GetDeploymentLogs)
			deploymentsRoute.GET("/:id/containers", controller.ListDeploymentContainers)
			deploymentsRoute.GET("/:id/containers/:container_id", controller.GetContainerDetails)
			deploymentsRoute.PUT("/:id", controller.UpdateDeployment)
			deploymentsRoute.PUT("/:id/name", controller.UpdateDeploymentName)
			deploymentsRoute.POST("/:id/extend", controller.ExtendDeployment)
			registerDashboardWrite(deploymentsRoute, http.MethodDelete, "/:id", "/:id/delete", controller.DeleteDeployment)
		}

		// Wischoicer 充值容量预留 / 幂等入账内部接口（方案 §7.4/7.5）。
		// 仅供 wischoicer-billing 调用，共享 Token 鉴权 + 请求体限制。
		// Token 为空时不挂载路由（条件注册，不破坏现有部署，方案 §14 渐进上线）。
		if common.WischoicerBillingInternalEnabled {
			wischoicerBillingAuth := middleware.WischoicerBillingInternalAuth()
			wischoicerInternal := apiRouter.Group("/internal/wischoicer", wischoicerBillingAuth, anonymousRequestBodyLimit)
			{
				wischoicerInternal.PUT("/recharge-reservations/:orderNo", controller.PutWischoicerRechargeReservation)
				wischoicerInternal.POST("/recharge-reservations/:orderNo/release", controller.PostWischoicerRechargeReservationRelease)
				wischoicerInternal.POST("/recharge-credits", controller.PostWischoicerRechargeCredit)
				wischoicerInternal.GET("/recharge-credits/:orderNo", controller.GetWischoicerRechargeCredit)
			}
		}
	}
}
