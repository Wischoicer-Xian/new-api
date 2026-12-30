package service

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/pricing"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"gorm.io/gorm"
)

// ─── WIS-460 preflight（跨服务只读额度预检，new-api 层）───
//
// 目的：在 content-workstation Step2 发车（置 references_generating）之前，让 wischoicer-user
// 门面调本接口问一次「这个用户按现行计费规则，能否启动一次 image2 生成」。纯读，绝不 reserve/decrease。
//
// 命门（记星 R2 review 绑定）：预检口径必须 == 真实预扣口径。图片报价复用 ModelPriceHelper
// （已被 controller/channel-test.go 无副作用调用）算 required_quota；文本报价（#83 N1，QuoteInput.Text）
// 与真实预扣共用同一个 token 估算器与 EstimateRequestPreConsume。两者都按 PreConsumeUserSubscription
// 的真实单订阅语义判定 funding；**绝不调用** PreConsumeBilling / NewBillingSession / preConsume /
// PreConsumeTokenQuota / DecreaseUserQuota / DecreaseTokenQuota / WalletFunding.PreConsume /
// SubscriptionFunding.PreConsume / PreConsumeUserSubscription。不变量测试见 quote_test.go 与
// controller/quote_test.go；防漂移测试见 relay/request_billing_test.go。

// TextQuoteMaxBytes 是文本报价里 text 成员（chat 请求体的 JSON）的字节上限，超限由入口回 413。
//
// 512 KiB 覆盖 content-workstation 默认配置下的一次转写请求：Skill 正文上限 256 KiB
// （SKILL_MAX_BODY_BYTES，默认 262144，最高可配到 4 MiB）加固定系统指令、用户原始描述和 JSON 转义。
// 它是常量，不是运行时配置；CW 调大 SKILL_MAX_BODY_BYTES 时必须在同一改动里同步调大它。
const TextQuoteMaxBytes = 512 << 10

// 文本报价新增的 reason 取值。图片报价不会返回它们。
const (
	// QuoteReasonInsufficientTokenQuota：传了 sub_key_token_id，而该子 Key 的余额付不起本次调用。
	QuoteReasonInsufficientTokenQuota = "insufficient_token_quota"
	// QuoteReasonInvalidRequest：文本报价的入参非法，入口回 400。
	QuoteReasonInvalidRequest = "invalid_request"
)

// QuoteInput 是预检入参 = Step2 将要发给 image2 的「真实计费输入镜像」（记星 P1#1 + R2 P1#2）。
// Body/Headers 非空时原样作为 tiered_expr 的 RequestInput（防 billing mode 切 body/header 依赖时
// required_quota 漂）；空时退回用 Model/Prompt/Size/Quality 构造 ImageRequest。
type QuoteInput struct {
	Model   string
	Prompt  string
	Size    string
	Quality string
	// Body 是真实 image2 请求体镜像；非空时优先解析它得 prompt/size/quality（算 ImagePriceRatio）。
	Body []byte
	// Headers 是真实 header 镜像；tiered_expr 的 header()/param() 可能读，不可传 nil 截断。
	Headers map[string]string

	// Text 非空即按文本报价（#83 N1），上面的图片字段全部忽略。它是将要发给 /v1/chat/completions
	// 的请求体原文：带 messages 时用与真实预扣相同的估算器、同一份字节数 prompt token；不带 messages
	// 时回退读它里面的 prompt_tokens。详见 computeTextQuote 与 docs/wischoicer-preflight-quote.md。
	Text []byte
	// TokenStrictQuotaCap 为 true 时按受限子 Key 的口径报价：预扣额计入输出上限。
	TokenStrictQuotaCap bool
	// SubKeyTokenId 大于 0 时读取该子 Key（必须属于 userId）：受限收紧以它的余额为预算，
	// 并预判它自己的额度是否足够。
	SubKeyTokenId int
}

// QuoteResult 是预检契约（机读/人话分层，记星 P1#4）。
type QuoteResult struct {
	CanStart        bool   `json:"can_start"`
	Reason          string `json:"reason"`           // 稳定机读码：ok|insufficient_user_quota|model_price_not_configured|internal_error|insufficient_token_quota|invalid_request
	RequiredQuota   int    `json:"required_quota"`   // 机读 + 埋点
	CurrentQuota    int    `json:"current_quota"`    // 机读 + 埋点（wallet=用户额度；subscription=单张可覆盖订阅的剩余，无限订阅=required）
	RequiredDisplay string `json:"required_display"` // 人话（前端直出）
	CurrentDisplay  string `json:"current_display"`  // 人话
	Message         string `json:"message"`          // 人话（前端直出）
	FundingSource   string `json:"funding_source"`   // wallet|subscription|""（记星 P1：只这两个）

	// 以下字段只在文本报价里出现。图片报价的响应必须逐字节不变，所以它们用指针加 omitempty：
	// 文本报价里一定输出（包括显式的 0 / false），图片报价里整个字段缺省。
	QuoteKind            string `json:"quote_kind,omitempty"`             // text
	PromptTokens         *int   `json:"prompt_tokens,omitempty"`          // 参与报价的 prompt token 数
	PricingMode          string `json:"pricing_mode,omitempty"`           // per_request|ratio|tiered_expr
	IncludesOutputTokens *bool  `json:"includes_output_tokens,omitempty"` // 预扣额是否计入输出上限
	DefaultMaxTokens     *int   `json:"default_max_tokens,omitempty"`     // 请求不带输出上限时 NA 会注入的值；不注入为 0
	MaxTokensSource      string `json:"max_tokens_source,omitempty"`      // request|model_setting|fallback|affordable_bound；缺省表示不适用
}

// ComputePreflightQuote 纯读：算 required_quota + 按用户计费偏好只读判定 funding_source / 余额 / 是否够。
// 返回 *QuoteResult（始终非 nil，reason 填失败码）；调用方（controller）按 reason 决定 HTTP 状态。
func ComputePreflightQuote(c *gin.Context, userId int, in QuoteInput) *QuoteResult {
	if len(in.Text) > 0 {
		return computeTextQuote(c, userId, in)
	}

	res := &QuoteResult{Reason: "internal_error"}

	group, err := model.GetUserGroup(userId, false)
	if err != nil {
		res.Message = "无法读取用户分组"
		return res
	}
	userSetting, err := model.GetUserSetting(userId, false)
	if err != nil {
		res.Message = "无法读取用户设置"
		return res
	}

	// 真实计费输入镜像（记星 P1#1 + R2 P1#2）：Body 非空 → 从真实请求体解析 ImageRequest；
	// 否则退回 Model/Prompt/Size/Quality 构造。model 字段为镜像里的真实模型。
	var imageReq *dto.ImageRequest
	if len(in.Body) > 0 {
		imageReq = &dto.ImageRequest{}
		if err := common.Unmarshal(in.Body, imageReq); err != nil {
			res.Message = "无法解析 billing body 镜像: " + err.Error()
			return res
		}
	} else {
		imageReq = &dto.ImageRequest{Model: in.Model, Prompt: in.Prompt, Size: in.Size, Quality: in.Quality}
	}

	headers := in.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	info := &relaycommon.RelayInfo{
		UserId:          userId,
		UserGroup:       group,
		UsingGroup:      group,
		OriginModelName: imageReq.Model,
		UserSetting:     userSetting,
		RequestHeaders:  headers,
	}
	// tiered_expr 的 param()/header() 读真实 body + headers（记星 R2 P1#2：不可 nil 截断）。
	// Body 非空原样喂；空时用 ImageRequest marshal 一份（纯 marshal，无副作用）。
	bodyBytes := in.Body
	if len(bodyBytes) == 0 {
		if b, merr := common.Marshal(imageReq); merr == nil {
			bodyBytes = b
		}
	}
	reqInput := billingexpr.RequestInput{Headers: headers, Body: bodyBytes}
	info.BillingRequestInput = &reqInput

	// ModelPriceHelper 只读（仅改内存 info.PriceData；channel-test.go:300 同样无副作用调用）。
	priceData, err := pricing.ModelPriceHelper(c, info, 0, imageReq.GetTokenCountMeta())
	if err != nil {
		// 模型未配价格/比例 → fail-closed on pricing（配置缺失，非余额不足）。
		res.Reason = "model_price_not_configured"
		res.Message = fmt.Sprintf("模型 %s 未配置计费规则，请联系管理员", imageReq.Model)
		return res
	}

	return finishQuote(res, userId, userSetting, priceData.QuotaToPreConsume, priceData.QuotaToPreConsume <= 0, "生成", nil)
}

// finishQuote 在不写账的前提下判断初始费用。只有沿用旧计费方式的免费模型才免于资金检查。
func finishQuote(res *QuoteResult, userId int, userSetting dto.UserSetting, required int, freeModel bool, verb string, token *model.Token) *QuoteResult {
	res.RequiredQuota = required
	res.RequiredDisplay = logger.FormatQuota(required)

	if freeModel {
		// 即时账户即便基础价为零也会登记原单，后续可能有工具费用。不改变原始报价和实际预扣。
		direct, err := model.DirectQuotaForBilling(userId, 0)
		if err != nil {
			quoteFunding{reason: "internal_error"}.writeTo(res, verb)
			return res
		}
		if direct && (token == nil || !token.StrictQuotaCap) {
			if token != nil && !token.UnlimitedQuota && token.RemainQuota < 1 {
				return rejectForTokenQuota(res, required, "子 Key 额度不足")
			}
			funding := resolveQuoteFunding(userId, userSetting, 0)
			funding.writeTo(res, verb)
			if funding.reason == "insufficient_user_quota" {
				res.Message = "账户额度不足"
			}
			return res
		}
		res.CanStart = true
		res.Reason = "ok"
		res.CurrentDisplay = "—"
		res.Message = "免费模型，可直接" + verb
		return res
	}
	resolveQuoteFunding(userId, userSetting, required).writeTo(res, verb)
	return res
}

// quoteFunding 是一次只读资金判定的结果。
type quoteFunding struct {
	source    string
	current   int
	canStart  bool
	reason    string
	unlimited bool
	// subAttempted 表示真实路径在得出结论前会先做一次订阅预扣：subscription_only、有活跃订阅时的
	// subscription_first，以及钱包不够时回退订阅的 wallet_first。订阅预扣额至少 1（subConsume =
	// max(preConsumedQuota, 1)），令牌也按这个数先预扣，所以令牌够不够会先于资金来源的结论。
	subAttempted bool
}

func resolveQuoteFunding(userId int, userSetting dto.UserSetting, required int) quoteFunding {
	pref := common.NormalizeBillingPreference(userSetting.BillingPreference)
	return resolveFundingReadOnly(userId, pref, required)
}

// writeTo 把资金判定写进报价：funding_source、current_quota、can_start、reason 与人话。
// required 为 0 时真实路径照样建计费会话，钱包要正余额、订阅至少预占 1，判定口径不变。
func (f quoteFunding) writeTo(res *QuoteResult, verb string) {
	res.FundingSource = f.source
	res.CurrentQuota = f.current
	if f.reason == "internal_error" {
		res.CurrentDisplay = "—"
	} else if f.unlimited {
		res.CurrentDisplay = "不限（订阅）"
	} else {
		res.CurrentDisplay = logger.FormatQuota(f.current)
	}
	res.CanStart = f.canStart
	res.Reason = f.reason
	switch {
	case f.canStart:
		res.Message = "额度充足，可以" + verb
	case f.reason == "insufficient_user_quota":
		res.Message = fmt.Sprintf("账户额度不足，需 %s，当前 %s，请充值或联系管理员后再试", res.RequiredDisplay, res.CurrentDisplay)
	default:
		res.Message = "无法判定额度，请稍后重试或联系管理员"
	}
}

// resolveFundingReadOnly 复刻 NewBillingSession 的 switch 决策（service/billing_session.go），
// 但**只走只读校验**，绝不 preConsume。
//
// 命门（记星 R2 P1#1）—— 订阅口径与真实 PreConsumeUserSubscription 对齐（model/subscription.go）：
// 真实预扣锁**单张**活跃订阅，要求单张 remain >= amount，**不跨订阅求和**；AmountTotal<=0 的无限订阅
// 跳过 remain 校验（始终覆盖）。故 can_start(subscription) = 存在任一活跃订阅覆盖（无限 或 单张剩余>=need）。
//
// wallet 口径与 tryWallet 一致：userQuota>0 且 userQuota-required>=0。
func resolveFundingReadOnly(userId int, pref string, required int) quoteFunding {
	if _, err := model.DirectQuotaForBilling(userId, 0); err != nil {
		source := BillingSourceSubscription
		if pref == "wallet_only" || pref == "wallet_first" {
			source = BillingSourceWallet
		}
		return quoteFunding{source: source, reason: "internal_error"}
	}
	need := int64(required)
	if need < 1 {
		need = 1 // 对齐 trySubscription 的 subConsume=max(preConsumed,1)
	}

	checkWallet := func() quoteFunding {
		q, err := model.GetUserQuota(userId, false)
		if err != nil {
			return quoteFunding{source: "wallet", reason: "internal_error"}
		}
		if q > 0 && q-required >= 0 {
			return quoteFunding{source: "wallet", current: q, canStart: true, reason: "ok"}
		}
		return quoteFunding{source: "wallet", current: q, reason: "insufficient_user_quota"}
	}
	// checkSubscription 按 PreConsumeUserSubscription 真实语义：单张覆盖，不求和；无限订阅覆盖。
	checkSubscription := func() quoteFunding {
		subs, err := model.GetAllActiveUserSubscriptions(userId)
		if err != nil {
			return quoteFunding{source: "subscription", reason: "internal_error", subAttempted: true}
		}
		var bestRemain int64 // display 用：最佳单张剩余
		covered := false
		hasUnlimited := false
		for _, s := range subs {
			if s.Subscription == nil {
				continue
			}
			sub := s.Subscription
			if sub.AmountTotal <= 0 {
				// 无限订阅：与 PreConsumeUserSubscription 一致，跳过 remain 校验，直接覆盖。
				hasUnlimited = true
				covered = true
				continue
			}
			remain := sub.AmountTotal - sub.AmountUsed
			if remain > bestRemain {
				bestRemain = remain
			}
			if remain >= need {
				covered = true // 单张覆盖即可（真实预扣锁这张）
			}
		}
		if covered {
			cur := int(bestRemain)
			if hasUnlimited {
				cur = required // 无限：current>=required 成立，display 标「不限」
			}
			return quoteFunding{source: "subscription", current: cur, canStart: true, reason: "ok", unlimited: hasUnlimited, subAttempted: true}
		}
		return quoteFunding{source: "subscription", current: int(bestRemain), reason: "insufficient_user_quota", subAttempted: true}
	}

	switch pref {
	case "wallet_only":
		return checkWallet()
	case "subscription_only":
		return checkSubscription()
	case "wallet_first":
		if d := checkWallet(); d.canStart || d.reason == "internal_error" {
			return d
		}
		return checkSubscription() // 钱包不足 → 回退订阅（只读判定，不 preConsume）
	case "subscription_first":
		fallthrough
	default:
		hasSub, err := model.HasActiveUserSubscription(userId)
		if err != nil {
			return quoteFunding{source: "subscription", reason: "internal_error"}
		}
		if !hasSub {
			return checkWallet()
		}
		d := checkSubscription()
		if d.canStart || d.reason == "internal_error" {
			return d
		}
		// 订阅不足：仅当活跃订阅允许钱包溢出时才回退钱包（与 NewBillingSession 一致）。
		allow, err := model.UserActiveSubscriptionsAllowWalletOverflow(userId)
		if err != nil {
			return quoteFunding{source: "subscription", reason: "internal_error"}
		}
		if allow {
			w := checkWallet()
			// 真实路径先做过订阅预扣（令牌按至少 1 预扣过），再回退钱包；令牌的先后随之提前。
			w.subAttempted = true
			return w
		}
		return d
	}
}

// ─── 文本报价（#83 N1）：给将要发出的那一次 /v1/chat/completions 调用报价 ───
//
// 口径与真实预扣（relay.PrepareRequestBilling）逐项对齐：
//
//	prompt token：调用方给 prompt_tokens 时直接采用；否则用同一个解码器解 text 得到请求 DTO，
//	             再走同一个估算器（EstimateRequestToken），喂进去的文本与真实路径逐字节相同。
//	预扣额：    EstimateRequestPreConsume(prompt token, 输出上限, 子 Key 余额)，与真实路径同一个函数。
//
// 不预占、不扣费、不写消费日志。防漂移测试在 relay/request_billing_test.go。

// computeTextQuote 按 in.Text 给一次文本调用报价。
func computeTextQuote(c *gin.Context, userId int, in QuoteInput) *QuoteResult {
	res := &QuoteResult{Reason: "internal_error", QuoteKind: "text"}

	chatReq, promptTokens, err := parseTextQuoteRequest(in.Text, in.Model)
	if err != nil {
		res.Reason = QuoteReasonInvalidRequest
		res.Message = err.Error()
		return res
	}

	group, err := model.GetUserGroup(userId, false)
	if err != nil {
		res.Message = "无法读取用户分组"
		return res
	}
	userSetting, err := model.GetUserSetting(userId, false)
	if err != nil {
		res.Message = "无法读取用户设置"
		return res
	}

	// 真实路径在鉴权时读令牌（middleware/auth.go SetupContextForToken）：令牌带分组就按令牌分组计价，
	// 不限额令牌不写 token_quota（受限预算按 0），余额以鉴权与预占实际使用的来源为准。传了
	// sub_key_token_id 就照这把子 Key 来。
	usingGroup := group
	var subKey *model.Token
	if in.SubKeyTokenId < 0 {
		res.Reason = QuoteReasonInvalidRequest
		res.Message = "sub_key_token_id 不能为负数"
		return res
	}
	if in.SubKeyTokenId > 0 {
		token, tokenErr := model.GetTokenForQuotaDecision(in.SubKeyTokenId, userId)
		switch {
		case errors.Is(tokenErr, gorm.ErrRecordNotFound):
			res.Reason = QuoteReasonInvalidRequest
			res.Message = "sub_key_token_id 不存在或不属于该用户"
			return res
		case errors.Is(tokenErr, model.ErrTokenQuotaCacheUnavailable):
			// 批量账户的主库余额可能落后于 Redis。即时账户由额度判定接口读取主库。
			res.Message = "子 Key 余额暂时无法判定，请稍后重试"
			return res
		case tokenErr != nil:
			res.Message = "无法读取子 Key"
			return res
		}
		subKey = token
		// auto 分组的令牌在真实路径里由分发器选分组，报价时还不知道选哪个，按用户分组算。
		if token.Group != "" && token.Group != "auto" {
			usingGroup = token.Group
		}
	}
	strict := in.TokenStrictQuotaCap || (subKey != nil && subKey.StrictQuotaCap)
	if strict {
		direct, err := model.DirectQuotaForBilling(userId, in.SubKeyTokenId)
		if err != nil {
			res.Message = "无法判定额度，请稍后重试或联系管理员"
			return res
		}
		if direct {
			res.Reason = QuoteReasonInvalidRequest
			res.Message = "该账户不支持严格限额子令牌"
			return res
		}
	}
	remain := 0
	switch {
	case subKey == nil:
		// 不知道是哪把子 Key：按余额付得起硬上界报价，不收紧输出上限。真实余额不足时实扣会更低或被拒。
		remain = common.MaxQuota
	case !subKey.UnlimitedQuota:
		remain = subKey.RemainQuota
	}

	// 与 relay.PrepareRequestBilling 的 meta 构造一致：token 估算开关打开时由请求 DTO 自己汇总文本，
	// 关闭时只带输出上限（此时估算结果恒为 0，真实路径同理）。输出上限与是否带媒体先由 DTO 汇总一次。
	meta := chatReq.GetTokenCountMeta()
	if len(meta.Files) > 0 {
		res.Reason = QuoteReasonInvalidRequest
		res.Message = "text 只支持纯文本消息，不能带图片、音频或文件"
		return res
	}
	requested := meta.MaxTokens
	if !constant.CountToken {
		meta = &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer, MaxTokens: requested}
	}

	headers := in.Headers
	if headers == nil {
		headers = map[string]string{}
	}
	// newInfo 照真实路径在 PrepareRequestBilling 时的 RelayInfo 搭一份临时对象；报价路径传临时对象
	// 承接 ApplyStrictQuotaCap 写回的 max_tokens，用完即弃。tiered 表达式的 param()/header() 读
	// text 原文与 headers 镜像（真实路径读的是请求体原文与请求头）。
	newInfo := func(request *dto.GeneralOpenAIRequest) *relaycommon.RelayInfo {
		requestInput := billingexpr.RequestInput{Headers: headers, Body: in.Text}
		info := &relaycommon.RelayInfo{
			UserId:                 userId,
			UserGroup:              group,
			UsingGroup:             usingGroup,
			OriginModelName:        request.Model,
			UserSetting:            userSetting,
			RequestHeaders:         headers,
			RelayFormat:            types.RelayFormatOpenAI,
			RelayMode:              relayconstant.RelayModeChatCompletions,
			IsStream:               request.IsStream(nil),
			TokenStrictQuotaCap:    strict,
			StrictTokenRemainQuota: remain,
			Request:                request,
		}
		info.BillingRequestInput = &requestInput
		return info
	}

	// 真实路径从请求上下文读原始模型名来选分词器（middleware/distributor.go 写 original_model）。
	// 报价不改入口请求的上下文，在它的副本上补这一个键。
	estimateCtx := c.Copy()
	common.SetContextKey(estimateCtx, constant.ContextKeyOriginalModel, chatReq.Model)

	tokens := promptTokens
	if promptTokens < 0 {
		tokens, err = EstimateRequestToken(estimateCtx, meta, newInfo(chatReq))
		if err != nil {
			res.Reason = QuoteReasonInvalidRequest
			res.Message = "无法估算 text 的 prompt token: " + err.Error()
			return res
		}
	}

	info := newInfo(chatReq)
	info.SetStrictPromptTokens(tokens)
	priceData, quota, err := EstimateRequestPreConsume(c, info, tokens, meta)
	if errors.Is(err, ErrStrictTokenQuotaInsufficient) {
		return rejectForTokenQuota(res, 0, "子 Key 额度连输入加一个输出 token 都付不起，请充值或联系管理员")
	}
	if err != nil {
		// 与图片报价同一处理：定价失败按配置缺失 fail-closed。错误原文可能带表达式细节，不进人话。
		res.Reason = "model_price_not_configured"
		res.Message = fmt.Sprintf("模型 %s 的计费规则不可用，请联系管理员", chatReq.Model)
		return res
	}

	// 受限收紧实际生效的条件与 ApplyStrictQuotaCap、EstimateRequestPreConsume 一致：
	// 受限 Key、不是免费模型、显式 0 保持原样（显式 0 表示不产生输出）。
	explicitZero := strictQuotaExplicitZero(chatReq)
	capped := strict && !explicitZero && !priceData.FreeModel

	// 受限子 Key 不带输出上限时 NA 会注入一个值。把请求里的输出上限去掉再估一次，注入规则就只有
	// ApplyStrictQuotaCap 一份；估出来的临时对象用完即弃，不回写请求。
	defaultMaxTokens := 0
	if capped {
		omitted, omittedMeta := *chatReq, *meta
		omitted.MaxTokens, omitted.MaxCompletionTokens = nil, nil
		omittedMeta.MaxTokens = 0
		omittedInfo := newInfo(&omitted)
		omittedInfo.SetStrictPromptTokens(tokens)
		if _, _, omittedErr := EstimateRequestPreConsume(c, omittedInfo, tokens, &omittedMeta); omittedErr != nil {
			res.Message = "无法估算默认输出上限"
			return res
		}
		defaultMaxTokens = omittedInfo.StrictMaxOutputTokens
	}

	source := ""
	switch {
	case explicitZero, requested > 0:
		source = "request"
		if capped && info.StrictMaxOutputTokens < requested {
			source = "affordable_bound"
		}
	case capped:
		// 请求没带输出上限：NA 注入默认值，余额不够时夹到可支付上限。
		switch {
		case defaultMaxTokens < strictQuotaDefaultMaxTokens(info):
			source = "affordable_bound"
		case model_setting.GetClaudeSettings().GetDefaultMaxTokens(chatReq.Model) > 0:
			source = "model_setting"
		default:
			source = "fallback"
		}
	}

	// includes_output_tokens：预扣额是否随输出上限变化。受限收紧实际生效时：
	//   比率计价带输出维度（不是按次价、模型倍率大于 0）；
	//   tiered 表达式以 C = 输出上限、Len = prompt + 输出上限求值，所以引用 c 或 len（含档位条件与
	//   未命中的分支）的表达式，预扣额会随输出上限变化；只看 p 的表达式不会。
	tiered := info.TieredBillingSnapshot != nil
	includesOutput := capped
	switch {
	case !capped:
	case tiered:
		snapshot := info.TieredBillingSnapshot
		usedVars := billingexpr.UsedVarsByHash(snapshot.ExprString, snapshot.ExprHash)
		includesOutput = usedVars["c"] || usedVars["len"]
	case priceData.UsePrice || priceData.ModelRatio <= 0:
		includesOutput = false
	}
	mode := "ratio"
	switch {
	case tiered:
		mode = "tiered_expr"
	case priceData.UsePrice:
		mode = "per_request"
	}

	res.PromptTokens = &tokens
	res.PricingMode = mode
	res.IncludesOutputTokens = &includesOutput
	res.DefaultMaxTokens = &defaultMaxTokens
	res.MaxTokensSource = source

	if priceData.FreeModel {
		return finishQuote(res, userId, userSetting, quota, true, "调用", subKey)
	}

	// 金额为 0 的付费请求不是免费：真实路径照样建计费会话并做准入（钱包要正余额、订阅至少预占 1）。
	funding := resolveQuoteFunding(userId, userSetting, quota)
	if funding.reason == "internal_error" {
		res.RequiredQuota = quota
		res.RequiredDisplay = logger.FormatQuota(quota)
		funding.writeTo(res, "调用")
		return res
	}
	// 真实路径的预扣额：订阅按 subConsume = max(预扣额, 1) 预扣，金额为 0 也预扣 1；钱包按预扣额本身。
	required := quota
	if funding.source == "subscription" && required < 1 {
		required = 1
	}
	res.RequiredQuota = required
	res.RequiredDisplay = logger.FormatQuota(required)
	// 拒绝原因的先后照真实路径：
	//   做过订阅尝试的请求先预扣令牌，至少 1（金额为 0 也是），令牌不够先报 insufficient_token_quota；
	//   只走钱包的分支先查钱包余额，不够就不预扣令牌（报 insufficient_user_quota），够了才预扣令牌，
	//   预扣额为 0 时不碰令牌。
	tokenNeed := required
	if funding.subAttempted && tokenNeed < 1 {
		tokenNeed = 1
	}
	walletRefusedFirst := !funding.subAttempted && funding.source == "wallet" && !funding.canStart
	if !walletRefusedFirst && tokenNeed > 0 && subKey != nil && !subKey.UnlimitedQuota && subKey.RemainQuota < tokenNeed {
		return rejectForTokenQuota(res, tokenNeed, fmt.Sprintf("子 Key 额度不足，需 %s，当前 %s，请充值或联系管理员后再试",
			logger.FormatQuota(tokenNeed), logger.FormatQuota(subKey.RemainQuota)))
	}
	funding.writeTo(res, "调用")
	return res
}

// rejectForTokenQuota 是 insufficient_token_quota 的结果。真实路径在这里还没预占钱包与订阅，所以
// funding_source 为空、current_quota 为 0；required_quota 为 0 表示连输入加一个输出 token 都付不起。
func rejectForTokenQuota(res *QuoteResult, required int, message string) *QuoteResult {
	res.CanStart = false
	res.Reason = QuoteReasonInsufficientTokenQuota
	res.RequiredQuota = required
	if required > 0 {
		res.RequiredDisplay = logger.FormatQuota(required)
	}
	res.Message = message
	return res
}

// parseTextQuoteRequest 解出文本报价的计费输入。返回的 promptTokens 大于等于 0 表示调用方直接给了
// token 数（text 没有 messages、只有 prompt_tokens 的回退分支），小于 0 表示要按请求体估算。
func parseTextQuoteRequest(text []byte, fallbackModel string) (*dto.GeneralOpenAIRequest, int, error) {
	if trimmed := bytes.TrimSpace(text); len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, 0, errors.New("text 必须是 chat 请求体（JSON 对象）")
	}
	// 真实路径解内存里的 JSON 请求体走的就是 UnmarshalNoCopy；同一个解码器解同一份字节，
	// 之后 GetTokenCountMeta 汇出的文本与真实路径逐字节相同。
	chatReq := &dto.GeneralOpenAIRequest{}
	if err := common.UnmarshalNoCopy(text, chatReq); err != nil {
		return nil, 0, fmt.Errorf("text 不是合法的 chat 请求体: %w", err)
	}
	// prompt_tokens 不是 chat 请求体的字段，是报价回退分支用的，单独读一次。
	var probe struct {
		PromptTokens *int `json:"prompt_tokens"`
	}
	if err := common.Unmarshal(text, &probe); err != nil {
		return nil, 0, fmt.Errorf("text 不是合法的 JSON 对象: %w", err)
	}

	given := probe.PromptTokens
	switch {
	case len(chatReq.Messages) > 0 && given != nil:
		return nil, 0, errors.New("text 带了 messages 时不能再带 prompt_tokens")
	case len(chatReq.Messages) == 0 && given == nil:
		return nil, 0, errors.New("text 缺少 messages；不带请求体时必须给 prompt_tokens")
	case given != nil && (*given < 0 || *given > TextQuoteMaxBytes):
		// 上限之内的请求体数不出比字节数更多的 token，超过它的数只可能是错填。
		return nil, 0, fmt.Errorf("text.prompt_tokens 必须在 0 到 %d 之间", TextQuoteMaxBytes)
	}

	if chatReq.Model == "" {
		chatReq.Model = fallbackModel
	}
	switch {
	case chatReq.Model == "":
		return nil, 0, errors.New("缺少 model（text.model 或请求的 model）")
	case fallbackModel != "" && chatReq.Model != fallbackModel:
		return nil, 0, errors.New("text.model 与请求的 model 不一致")
	}
	// 与 relay 入口的 max_tokens 家族上界同值同口径：helper 的 maxTokensLimit 就是 common.MaxQuota / 2
	// （service 不能 import relay/helper）。超过它的请求真实调用会被 400 拒绝，报价同样不接。
	for _, field := range []*uint{chatReq.MaxTokens, chatReq.MaxCompletionTokens, chatReq.MinTokens} {
		if lo.FromPtrOr(field, 0) > uint(strictQuotaMaxOutputTokens) {
			return nil, 0, errors.New("text 的 max_tokens 家族超出允许范围")
		}
	}

	promptTokens := -1
	if given != nil {
		promptTokens = *given
	}
	return chatReq, promptTokens, nil
}
