package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func GetTopUpInfo(c *gin.Context) {
	complianceConfirmed := operation_setting.IsPaymentComplianceConfirmed()

	// 获取支付方式
	payMethods := slices.Clone(operation_setting.PayMethods)
	stripeMin := minimumTopUp(setting.StripeMinTopUp)
	if !complianceConfirmed {
		payMethods = []map[string]string{}
	}

	// 如果启用了 Stripe 支付，添加到支付方法列表
	if isStripeTopUpEnabled() {
		// 检查是否已经包含 Stripe
		hasStripe := false
		for i, method := range payMethods {
			if method["type"] == model.PaymentMethodStripe {
				configured, err := strconv.ParseInt(method["min_topup"], 10, 64)
				if err != nil || configured < stripeMin {
					payMethods[i] = maps.Clone(method)
					payMethods[i]["min_topup"] = strconv.FormatInt(stripeMin, 10)
				}
				hasStripe = true
				break
			}
		}

		if !hasStripe {
			stripeMethod := map[string]string{
				"name":      "Stripe",
				"type":      "stripe",
				"color":     "#635BFF",
				"min_topup": strconv.FormatInt(stripeMin, 10),
			}
			payMethods = append(payMethods, stripeMethod)
		}
	}

	// Waffo Pancake is displayed above the standard Waffo gateway.
	enableWaffoPancake := isWaffoPancakeTopUpEnabled()
	if enableWaffoPancake {
		hasWaffoPancake := false
		for _, method := range payMethods {
			if method["type"] == model.PaymentMethodWaffoPancake {
				hasWaffoPancake = true
				break
			}
		}

		if !hasWaffoPancake {
			payMethods = append(payMethods, map[string]string{
				"name":      "Waffo Pancake",
				"type":      model.PaymentMethodWaffoPancake,
				"color":     "#F97316",
				"min_topup": strconv.Itoa(setting.WaffoPancakeMinTopUp),
			})
		}
	}

	// 如果启用了 Waffo 支付，添加到支付方法列表
	enableWaffo := isWaffoTopUpEnabled()
	if enableWaffo {
		hasWaffo := false
		for _, method := range payMethods {
			if method["type"] == model.PaymentMethodWaffo {
				hasWaffo = true
				break
			}
		}

		if !hasWaffo {
			waffoMethod := map[string]string{
				"name":      "Waffo (Global Payment)",
				"type":      model.PaymentMethodWaffo,
				"color":     "#3B82F6",
				"min_topup": strconv.Itoa(setting.WaffoMinTopUp),
			}
			payMethods = append(payMethods, waffoMethod)
		}
	}

	data := gin.H{
		"enable_online_topup":              isEpayTopUpEnabled(),
		"enable_stripe_topup":              isStripeTopUpEnabled(),
		"enable_creem_topup":               isCreemTopUpEnabled(),
		"enable_waffo_topup":               enableWaffo,
		"enable_waffo_pancake_topup":       enableWaffoPancake,
		"enable_redemption":                complianceConfirmed,
		"payment_compliance_confirmed":     complianceConfirmed,
		"payment_compliance_terms_version": operation_setting.CurrentComplianceTermsVersion,
		"waffo_pay_methods": func() any {
			if enableWaffo {
				return setting.GetWaffoPayMethods()
			}
			return nil
		}(),
		"creem_products":          setting.CreemProducts,
		"pay_methods":             payMethods,
		"min_topup":               minimumTopUp(operation_setting.MinTopUp),
		"stripe_min_topup":        stripeMin,
		"waffo_min_topup":         setting.WaffoMinTopUp,
		"waffo_pancake_min_topup": setting.WaffoPancakeMinTopUp,
		"amount_options":          operation_setting.GetPaymentSetting().AmountOptions,
		"discount":                operation_setting.GetPaymentSetting().AmountDiscount,
		"topup_link":              common.TopUpLink,
	}
	common.ApiSuccess(c, data)
}

type EpayRequest struct {
	Amount        int64  `json:"amount"`
	PaymentMethod string `json:"payment_method"`
}

type AmountRequest struct {
	Amount int64 `json:"amount"`
}

func GetEpayClient() *epay.Client {
	if operation_setting.PayAddress == "" || operation_setting.EpayId == "" {
		return nil
	}
	config := &epay.Config{
		PartnerID: operation_setting.EpayId,
		Key:       operation_setting.EpayKey,
	}
	if paymentSetting := operation_setting.GetPaymentSetting(); paymentSetting.EpaySignType == operation_setting.EpaySignTypeRSA {
		config.SignType = epay.SignTypeRSA
		config.MerchantPrivateKey = paymentSetting.EpayMerchantPrivateKey
		config.PlatformPublicKey = paymentSetting.EpayPlatformPublicKey
	} else if operation_setting.EpayKey == "" {
		return nil
	}
	withUrl, err := epay.NewClient(config, operation_setting.PayAddress)
	if err != nil {
		return nil
	}
	return withUrl
}

const (
	epayRSACreatePath       = "/api/pay/create"
	epayRSARequestTimeout   = 30 * time.Second
	epayRSAMaxResponseBytes = 1 << 20 // 1 MiB
)

var (
	errEpayCreateOutcomeUncertain   = errors.New("epay create order outcome uncertain")
	errEpayResponseMissingSignature = errors.New("epay: response missing signature")
)

func isEpayRSAClient(client *epay.Client) bool {
	return client != nil && client.Config != nil && strings.EqualFold(client.Config.SignType, epay.SignTypeRSA)
}

func epayCallbackPartnerMatches(client *epay.Client, params map[string]string) bool {
	if client == nil || client.Config == nil {
		return false
	}
	if !isEpayRSAClient(client) {
		return true
	}
	expectedPID := client.Config.PartnerID
	if strings.TrimSpace(expectedPID) == "" {
		return false
	}
	return params["pid"] == expectedPID
}

// startEpayPurchase initiates an Epay checkout.
// In MD5 mode it returns the gateway submit URL and signed form parameters for browser POST.
// In RSA mode it posts the merchant-signed request directly from the server to /api/pay/create,
// verifies the platform RSA signature unless skipCreateResponseVerify is enabled, and returns only
// the jump URL with an empty parameter map so the merchant RSA signature never leaves the backend.
func startEpayPurchase(ctx context.Context, client *epay.Client, args *epay.PurchaseArgs, clientIP string, skipCreateResponseVerify bool) (string, map[string]string, error) {
	if !isEpayRSAClient(client) {
		return client.Purchase(args)
	}
	if args == nil || args.NotifyUrl == nil || args.ReturnUrl == nil || client.BaseUrl == nil {
		return "", nil, errors.New("epay create order missing required arguments")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	clientIP = strings.TrimSpace(clientIP)
	if clientIP == "" {
		clientIP = "127.0.0.1"
	}
	signedParams, err := client.SignParams(map[string]string{
		"type":         args.Type,
		"out_trade_no": args.ServiceTradeNo,
		"notify_url":   args.NotifyUrl.String(),
		"return_url":   args.ReturnUrl.String(),
		"name":         args.Name,
		"money":        args.Money,
		"device":       string(args.Device),
		"method":       "jump",
		"clientip":     clientIP,
	})
	if err != nil {
		return "", nil, err
	}

	createURL := *client.BaseUrl
	createURL.Path = path.Join(createURL.Path, epayRSACreatePath)
	createURL.RawPath = ""
	createURL.RawQuery = ""
	createURL.Fragment = ""

	form := url.Values{}
	for key, value := range signedParams {
		form.Set(key, value)
	}

	reqCtx, cancel := context.WithTimeout(ctx, epayRSARequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, createURL.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	httpClient := &http.Client{
		Timeout: epayRSARequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", errEpayCreateOutcomeUncertain, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("epay create order returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, epayRSAMaxResponseBytes+1))
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", errEpayCreateOutcomeUncertain, err)
	}
	if len(body) > epayRSAMaxResponseBytes {
		return "", nil, errors.New("epay create order response exceeds maximum size")
	}

	var fields map[string]string
	if skipCreateResponseVerify {
		var raw map[string]common.RawMessage
		if err := common.Unmarshal(body, &raw); err != nil {
			return "", nil, fmt.Errorf("epay: decode response: %w", err)
		}
		fields = make(map[string]string, len(raw))
		for key, value := range raw {
			fields[key] = common.JsonRawMessageToString(value)
		}
		if fields["code"] != "0" {
			return "", nil, fmt.Errorf("epay: request failed with code %s: %s", fields["code"], fields["msg"])
		}
	} else {
		fields, err = client.VerifyResponse(body)
		if err != nil {
			if errors.Is(err, epay.ErrInvalidSignature) {
				var raw map[string]common.RawMessage
				if common.Unmarshal(body, &raw) == nil && strings.TrimSpace(common.JsonRawMessageToString(raw["sign"])) == "" {
					return "", nil, fmt.Errorf("%w: %w", errEpayResponseMissingSignature, err)
				}
			}
			return "", nil, err
		}
	}
	if pid := strings.TrimSpace(fields["pid"]); pid != "" && pid != client.Config.PartnerID {
		return "", nil, errors.New("epay create order partner id mismatch")
	}
	payType := strings.TrimSpace(fields["pay_type"])
	if !strings.EqualFold(payType, "jump") {
		return "", nil, fmt.Errorf("epay create order returned unsupported pay_type %q", payType)
	}
	payInfo := strings.TrimSpace(fields["pay_info"])
	parsedPayURL, err := url.Parse(payInfo)
	if err != nil || (!strings.EqualFold(parsedPayURL.Scheme, "http") && !strings.EqualFold(parsedPayURL.Scheme, "https")) || parsedPayURL.Host == "" {
		return "", nil, errors.New("epay create order returned invalid payment URL")
	}
	return payInfo, map[string]string{}, nil
}

// ProbeEpaySettings verifies that an Epay RSA configuration can create a valid
// payment jump URL before saving settings. No local order is persisted.
func ProbeEpaySettings(c *gin.Context) {
	var req struct {
		PayAddress                   string  `json:"pay_address"`
		EpayID                       string  `json:"epay_id"`
		EpaySignType                 string  `json:"epay_sign_type"`
		EpayMerchantPrivateKey       string  `json:"epay_merchant_private_key"`
		EpayPlatformPublicKey        string  `json:"epay_platform_public_key"`
		EpaySkipCreateResponseVerify bool    `json:"epay_skip_create_response_verify"`
		CustomCallbackAddress        string  `json:"custom_callback_address"`
		PaymentMethod                string  `json:"payment_method"`
		MinTopUp                     float64 `json:"min_topup"`
		Price                        float64 `json:"price"`
	}
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	if !strings.EqualFold(strings.TrimSpace(req.EpaySignType), operation_setting.EpaySignTypeRSA) {
		common.ApiSuccess(c, nil)
		return
	}
	payAddress := strings.TrimRight(strings.TrimSpace(req.PayAddress), "/")
	epayID := strings.TrimSpace(req.EpayID)
	paymentMethod := strings.TrimSpace(req.PaymentMethod)
	if payAddress == "" || epayID == "" || paymentMethod == "" {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}

	privateKey := strings.TrimSpace(req.EpayMerchantPrivateKey)
	if privateKey == "" {
		common.OptionMapRWMutex.RLock()
		privateKey = operation_setting.GetPaymentSetting().EpayMerchantPrivateKey
		common.OptionMapRWMutex.RUnlock()
	}
	publicKey := strings.TrimSpace(req.EpayPlatformPublicKey)

	client, err := epay.NewClient(&epay.Config{
		PartnerID:          epayID,
		SignType:           epay.SignTypeRSA,
		MerchantPrivateKey: privateKey,
		PlatformPublicKey:  publicKey,
	}, payAddress)
	if err != nil || client.BaseUrl == nil || client.BaseUrl.Host == "" ||
		(!strings.EqualFold(client.BaseUrl.Scheme, "http") && !strings.EqualFold(client.BaseUrl.Scheme, "https")) {
		if err == nil {
			err = errors.New("invalid gateway URL")
		}
		common.ApiErrorT(c, "Epay payment link probe failed: {{error}}", map[string]any{"error": err.Error()})
		return
	}

	callbackBase := strings.TrimRight(strings.TrimSpace(req.CustomCallbackAddress), "/")
	if callbackBase == "" {
		callbackBase = strings.TrimRight(strings.TrimSpace(system_setting.ServerAddress), "/")
	}
	if callbackBase == "" {
		callbackBase = "https://example.com"
	}
	notifyURL, err := url.Parse(common.JoinBaseURLAndRequestPath(callbackBase, "/api/user/epay/notify"))
	if err != nil || notifyURL.Host == "" {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	returnURL, _ := url.Parse(common.JoinBaseURLAndRequestPath(callbackBase, "/usage-logs"))

	probeMoney := 1.0
	if req.MinTopUp > 0 && req.Price > 0 && !math.IsNaN(req.Price) && !math.IsInf(req.Price, 0) {
		units := req.MinTopUp
		if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens && common.QuotaPerUnit > 0 {
			units /= common.QuotaPerUnit
		}
		if v := units * req.Price; v >= 0.01 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			probeMoney = v
		}
	}

	_, _, err = startEpayPurchase(c.Request.Context(), client, &epay.PurchaseArgs{
		Type:           paymentMethod,
		ServiceTradeNo: fmt.Sprintf("PROBE%s%d", common.GetRandomString(6), time.Now().Unix()),
		Name:           "EpayProbe",
		Money:          strconv.FormatFloat(probeMoney, 'f', 2, 64),
		Device:         epay.PC,
		NotifyUrl:      notifyURL,
		ReturnUrl:      returnURL,
	}, c.ClientIP(), req.EpaySkipCreateResponseVerify)
	if err != nil {
		if !req.EpaySkipCreateResponseVerify {
			if errors.Is(err, errEpayResponseMissingSignature) {
				common.ApiErrorT(c, "Epay payment link probe failed: gateway response did not include a signature. Enable skipping create response signature verification and try again.")
				return
			}
			if errors.Is(err, epay.ErrInvalidSignature) {
				common.ApiErrorT(c, "Epay payment link probe failed: gateway response signature verification failed. Check the platform public key or enable skipping create response signature verification.")
				return
			}
		}
		common.ApiErrorT(c, "Epay payment link probe failed: {{error}}", map[string]any{"error": err.Error()})
		return
	}
	common.ApiSuccess(c, nil)
}

// Keep the original selection for preset discounts, its value in price
// units for the payment gateway, and the exact integer wallet credit.
type topUpQuantity struct {
	requested      int64
	units          decimal.Decimal
	unroundedQuota decimal.Decimal
	quota          int
}

// Stripe applies its group ratio before the final wallet credit can be rounded.
func unroundedTopUpQuantity(amount int64) (topUpQuantity, error) {
	if amount <= 0 || !(common.QuotaPerUnit > 0) || math.IsInf(common.QuotaPerUnit, 0) {
		return topUpQuantity{}, common.NewMessage("Invalid top-up amount")
	}
	rate := decimal.NewFromFloat(common.QuotaPerUnit)
	units := decimal.NewFromInt(amount)
	credit := units.Mul(rate)
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
		credit = units
		units = credit.Div(rate)
	}
	return topUpQuantity{requested: amount, units: units, unroundedQuota: credit}, nil
}

func parseTopUpQuantity(amount int64) (topUpQuantity, error) {
	q, err := unroundedTopUpQuantity(amount)
	if err != nil {
		return topUpQuantity{}, err
	}
	quota, err := common.WalletQuotaFromDecimalStrict(q.unroundedQuota)
	if err != nil {
		maximum := decimal.NewFromInt(common.MaxWalletQuota)
		if operation_setting.GetQuotaDisplayType() != operation_setting.QuotaDisplayTypeTokens {
			maximum = maximum.Div(decimal.NewFromFloat(common.QuotaPerUnit)).Floor()
		}
		return topUpQuantity{}, common.NewMessage("Top-up amount cannot exceed {{max}}", map[string]any{"max": maximum.IntPart()})
	}
	if quota <= 0 {
		return topUpQuantity{}, common.NewMessage("Invalid top-up amount")
	}
	q.quota = quota
	return q, nil
}

// A pre-upgrade writer cannot represent fractional units. Leave its amount
// zero so it refuses fulfillment instead of silently crediting a partial order.
func (q topUpQuantity) wholeUnits() int64 {
	if !q.units.IsInteger() || q.units.GreaterThan(decimal.NewFromInt(math.MaxInt64)) {
		return 0
	}
	return q.units.IntPart()
}

// Build the pending order from the same quantity used to quote the payment.
func (q topUpQuantity) pendingOrder(userID int, tradeNo, provider, method string, money float64) *model.TopUp {
	order := &model.TopUp{
		UserId:          userID,
		TradeNo:         tradeNo,
		PaymentProvider: provider,
		PaymentMethod:   method,
		Money:           money,
		Amount:          q.wholeUnits(),
		CreditQuota:     &q.quota,
		CreateTime:      time.Now().Unix(),
		Status:          common.TopUpStatusPending,
	}
	if order.Amount == 0 {
		order.FractionalUnits = new(q.units.InexactFloat64())
	}
	return order
}

// Stripe also applies the group ratio to wallet credit. Read the ratio once
// so a settings change cannot give the two sides of a quote different rates.
func (q topUpQuantity) paymentTerms(unitPrice float64, group string) (groupRatio, total decimal.Decimal) {
	ratio := common.GetTopupGroupRatio(group)
	if ratio == 0 {
		ratio = 1
	}
	discount := operation_setting.GetPaymentSetting().AmountDiscount[int(q.requested)]
	if discount <= 0 {
		discount = 1
	}
	for _, value := range []float64{unitPrice, ratio, discount} {
		if !(value > 0) || math.IsInf(value, 0) {
			return decimal.Zero, decimal.Zero
		}
	}
	groupRatio = decimal.NewFromFloat(ratio)
	total = q.units.Mul(decimal.NewFromFloat(unitPrice)).Mul(groupRatio).Mul(decimal.NewFromFloat(discount))
	return groupRatio, total
}

func (q topUpQuantity) payMoney(unitPrice float64, group string) float64 {
	_, total := q.paymentTerms(unitPrice, group)
	money := total.InexactFloat64()
	if math.IsInf(money, 0) {
		return 0
	}
	return money
}

// Epay and Stripe configure minima in price units. Waffo and Pancake
// already store the minimum in the request unit, including raw tokens.
func minimumTopUp(minTopup int) int64 {
	if !(common.QuotaPerUnit > 0) || math.IsInf(common.QuotaPerUnit, 0) {
		return common.MaxWalletQuota
	}
	if operation_setting.GetQuotaDisplayType() == operation_setting.QuotaDisplayTypeTokens {
		dMinTopup := decimal.NewFromInt(int64(minTopup))
		dQuotaPerUnit := decimal.NewFromFloat(common.QuotaPerUnit)
		quota, err := common.WalletQuotaFromDecimalStrict(dMinTopup.Mul(dQuotaPerUnit).Ceil())
		if err != nil {
			return common.MaxWalletQuota
		}
		minTopup = quota
	}
	return int64(minTopup)
}

func validateCreditedQuota(quota decimal.Decimal) (int, error) {
	value, err := common.WalletQuotaFromDecimalStrict(quota)
	if err != nil {
		return 0, common.NewMessage("Top-up quota exceeds the range the system can represent")
	}
	if value <= 0 {
		return 0, common.NewMessage("Top-up quota must be greater than 0")
	}
	return value, nil
}

// paymentError answers payment endpoints in their {"message": "error",
// "data": text} shape. When err is or wraps a *common.Message, the response
// also carries message_key and message_params for the web console.
func paymentError(c *gin.Context, err error) {
	err = common.PublicError(err)
	body := gin.H{"message": "error", "data": err.Error()}
	var message *common.Message
	if errors.As(err, &message) {
		maps.Copy(body, message.Fields())
	}
	c.JSON(http.StatusOK, body)
}

func rejectInvalidCreditedQuota(c *gin.Context, _ int, quota decimal.Decimal) bool {
	// Paid settlement uses CreditPaidTopUpTx, so pre-payment checks validate only
	// the charge itself and never reject an existing high-balance wallet.
	_, err := validateCreditedQuota(quota)
	if err != nil {
		paymentError(c, err)
		return true
	}
	return false
}

func checkedTopUpQuantity(c *gin.Context, _ int, amount, minimum int64) (topUpQuantity, bool) {
	if amount < minimum {
		paymentError(c, common.NewMessage("Top-up amount cannot be less than {{min}}", map[string]any{"min": minimum}))
		return topUpQuantity{}, false
	}
	q, err := parseTopUpQuantity(amount)
	if err != nil {
		paymentError(c, err)
		return topUpQuantity{}, false
	}
	return q, true
}

func RequestEpay(c *gin.Context) {
	if !isPaymentComplianceConfirmed() {
		paymentError(c, common.NewMessage("Payment, redemption, subscription, and invitation reward features are disabled. The administrator must confirm compliance terms before enabling them."))
		return
	}
	var req EpayRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "参数错误"})
		return
	}
	if !isEpayTopUpEnabled() {
		paymentError(c, common.NewMessage("Payment information has not been configured by administrator"))
		return
	}
	id := c.GetInt("id")
	quantity, ok := checkedTopUpQuantity(c, id, req.Amount, minimumTopUp(operation_setting.MinTopUp))
	if !ok {
		return
	}

	group, err := model.GetUserGroup(id, true)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "获取用户分组失败"})
		return
	}
	payMoney := quantity.payMoney(operation_setting.Price, group)
	if payMoney < 0.01 {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "充值金额过低"})
		return
	}

	if !operation_setting.ContainsPayMethod(req.PaymentMethod) {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "支付方式不存在"})
		return
	}

	callBackAddress := service.GetCallbackAddress()
	returnUrl, _ := url.Parse(paymentReturnPath("/usage-logs"))
	notifyUrl, _ := url.Parse(callBackAddress + "/api/user/epay/notify")
	tradeNo := fmt.Sprintf("%s%d", common.GetRandomString(6), time.Now().Unix())
	tradeNo = fmt.Sprintf("USR%dNO%s", id, tradeNo)
	client := GetEpayClient()
	if client == nil {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "当前管理员未配置支付信息"})
		return
	}
	topUp := quantity.pendingOrder(id, tradeNo, model.PaymentProviderEpay, req.PaymentMethod, payMoney)
	err = topUp.Insert()
	if err != nil {
		logger.LogError(c.Request.Context(), common.LogText("Epay failed to create top-up order user_id=%d trade_no=%s payment_method=%s amount=%d error=%q", id, tradeNo, req.PaymentMethod, req.Amount, err.Error()))
		paymentError(c, common.NewMessage("Failed to create order"))
		return
	}
	uri, params, err := startEpayPurchase(c.Request.Context(), client, &epay.PurchaseArgs{
		Type:           req.PaymentMethod,
		ServiceTradeNo: tradeNo,
		Name:           fmt.Sprintf("TUC%d", req.Amount),
		Money:          strconv.FormatFloat(payMoney, 'f', 2, 64),
		Device:         epay.PC,
		NotifyUrl:      notifyUrl,
		ReturnUrl:      returnUrl,
	}, c.ClientIP(), operation_setting.GetPaymentSetting().EpaySkipCreateResponseVerify)
	if err != nil {
		if !errors.Is(err, errEpayCreateOutcomeUncertain) {
			topUp.Status = common.TopUpStatusFailed
			_ = topUp.Update()
		}
		logger.LogError(c.Request.Context(), common.LogText("Epay failed to start payment user_id=%d trade_no=%s payment_method=%s amount=%d error=%q", id, tradeNo, req.PaymentMethod, req.Amount, err.Error()))
		paymentError(c, common.NewMessage("Failed to start payment"))
		return
	}
	logger.LogInfo(c.Request.Context(), common.LogText("Epay top-up order created user_id=%d trade_no=%s payment_method=%s amount=%d money=%.2f uri=%q params=%q", id, tradeNo, req.PaymentMethod, req.Amount, payMoney, uri, common.GetJsonString(params)))
	c.JSON(http.StatusOK, gin.H{"message": "success", "data": params, "url": uri})
}

// tradeNo lock
var orderLocks sync.Map
var createLock sync.Mutex

// refCountedMutex 带引用计数的互斥锁，确保最后一个使用者才从 map 中删除
type refCountedMutex struct {
	mu       sync.Mutex
	refCount int
}

// LockOrder 尝试对给定订单号加锁
func LockOrder(tradeNo string) {
	createLock.Lock()
	var rcm *refCountedMutex
	if v, ok := orderLocks.Load(tradeNo); ok {
		rcm = v.(*refCountedMutex)
	} else {
		rcm = &refCountedMutex{}
		orderLocks.Store(tradeNo, rcm)
	}
	rcm.refCount++
	createLock.Unlock()
	rcm.mu.Lock()
}

// UnlockOrder 释放给定订单号的锁
func UnlockOrder(tradeNo string) {
	v, ok := orderLocks.Load(tradeNo)
	if !ok {
		return
	}
	rcm := v.(*refCountedMutex)
	rcm.mu.Unlock()

	createLock.Lock()
	rcm.refCount--
	if rcm.refCount == 0 {
		orderLocks.Delete(tradeNo)
	}
	createLock.Unlock()
}

func EpayNotify(c *gin.Context) {
	if !isEpayWebhookEnabled() {
		logger.LogWarn(c.Request.Context(), fmt.Sprintf("易支付 webhook 被拒绝 reason=webhook_disabled path=%q client_ip=%s", c.Request.RequestURI, c.ClientIP()))
		_, _ = c.Writer.Write([]byte("fail"))
		return
	}

	var params map[string]string

	if c.Request.Method == "POST" {
		// POST 请求：从 POST body 解析参数
		if err := c.Request.ParseForm(); err != nil {
			logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 webhook POST 表单解析失败 path=%q client_ip=%s error=%q", c.Request.RequestURI, c.ClientIP(), err.Error()))
			_, _ = c.Writer.Write([]byte("fail"))
			return
		}
		params = lo.Reduce(lo.Keys(c.Request.PostForm), func(r map[string]string, t string, i int) map[string]string {
			r[t] = c.Request.PostForm.Get(t)
			return r
		}, map[string]string{})
	} else {
		// GET 请求：从 URL Query 解析参数
		params = lo.Reduce(lo.Keys(c.Request.URL.Query()), func(r map[string]string, t string, i int) map[string]string {
			r[t] = c.Request.URL.Query().Get(t)
			return r
		}, map[string]string{})
	}
	logger.LogInfo(c.Request.Context(), fmt.Sprintf("易支付 webhook 收到请求 path=%q client_ip=%s method=%s params=%q", c.Request.RequestURI, c.ClientIP(), c.Request.Method, common.GetJsonString(params)))

	if len(params) == 0 {
		logger.LogWarn(c.Request.Context(), fmt.Sprintf("易支付 webhook 参数为空 path=%q client_ip=%s", c.Request.RequestURI, c.ClientIP()))
		_, _ = c.Writer.Write([]byte("fail"))
		return
	}
	client := GetEpayClient()
	if client == nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 client 未初始化 path=%q client_ip=%s", c.Request.RequestURI, c.ClientIP()))
		_, err := c.Writer.Write([]byte("fail"))
		if err != nil {
			logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 webhook 响应写入失败 path=%q client_ip=%s error=%q", c.Request.RequestURI, c.ClientIP(), err.Error()))
		}
		return
	}
	verifyInfo, err := client.Verify(params)
	if err != nil || !verifyInfo.VerifyStatus {
		// 验签失败：不 ACK success，让 epay 按协议重试。
		if _, writeErr := c.Writer.Write([]byte("fail")); writeErr != nil {
			logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 webhook 响应写入失败 path=%q client_ip=%s error=%q", c.Request.RequestURI, c.ClientIP(), writeErr.Error()))
		}
		if err != nil {
			logger.LogWarn(c.Request.Context(), fmt.Sprintf("易支付 webhook 验签失败 path=%q client_ip=%s verify_error=%q", c.Request.RequestURI, c.ClientIP(), err.Error()))
		} else {
			logger.LogWarn(c.Request.Context(), fmt.Sprintf("易支付 webhook 验签失败 path=%q client_ip=%s verify_status=false", c.Request.RequestURI, c.ClientIP()))
		}
		return
	}
	if !epayCallbackPartnerMatches(client, params) {
		if _, writeErr := c.Writer.Write([]byte("fail")); writeErr != nil {
			logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 webhook 响应写入失败 path=%q client_ip=%s error=%q", c.Request.RequestURI, c.ClientIP(), writeErr.Error()))
		}
		logger.LogWarn(c.Request.Context(), fmt.Sprintf("易支付 webhook 商户号不匹配 path=%q client_ip=%s callback_pid=%q", c.Request.RequestURI, c.ClientIP(), params["pid"]))
		return
	}
	logger.LogInfo(c.Request.Context(), fmt.Sprintf("易支付 webhook 验签成功 trade_no=%s callback_type=%s trade_status=%s client_ip=%s verify_info=%q", verifyInfo.ServiceTradeNo, verifyInfo.Type, verifyInfo.TradeStatus, c.ClientIP(), common.GetJsonString(verifyInfo)))

	if verifyInfo.TradeStatus != epay.StatusTradeSuccess {
		// 验签通过但非交易成功事件（如 wait）：ACK success 让 epay 停止重试，无需到账。
		logger.LogInfo(c.Request.Context(), fmt.Sprintf("易支付 webhook 忽略事件 trade_no=%s callback_type=%s trade_status=%s client_ip=%s verify_info=%q", verifyInfo.ServiceTradeNo, verifyInfo.Type, verifyInfo.TradeStatus, c.ClientIP(), common.GetJsonString(verifyInfo)))
		if _, writeErr := c.Writer.Write([]byte("success")); writeErr != nil {
			logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 webhook 响应写入失败 trade_no=%s client_ip=%s error=%q", verifyInfo.ServiceTradeNo, c.ClientIP(), writeErr.Error()))
		}
		return
	}

	// 进程内互斥，单实例串行化重复通知；跨进程由 DB 行锁保证（CompleteEpayTopUpTx 内
	// lockForUpdate）。保留进程内锁可减少同进程并发重复进入业务逻辑，DB 行锁兜底跨实例。
	LockOrder(verifyInfo.ServiceTradeNo)
	defer UnlockOrder(verifyInfo.ServiceTradeNo)

	// 事务外读 topUp 仅用于计算 quotaToAdd 与日志字段；事务内 CompleteEpayTopUpTx 会
	// 权威地重新锁定并校验 provider/status。Amount 创建后不可变，事务外读到旧值不影响
	// 资金正确性。
	topUp := model.GetTopUpByTradeNo(verifyInfo.ServiceTradeNo)
	if topUp == nil {
		logger.LogWarn(c.Request.Context(), fmt.Sprintf("易支付 回调订单不存在 trade_no=%s callback_type=%s client_ip=%s verify_info=%q", verifyInfo.ServiceTradeNo, verifyInfo.Type, c.ClientIP(), common.GetJsonString(verifyInfo)))
		_, _ = c.Writer.Write([]byte("fail"))
		return
	}

	// 解析渠道回调实际支付金额（字符串，如 "10.00"）→ 最小货币单位（分），用于事务内与
	// 订单冻结金额精确比较。解析失败不进入事务，ACK fail 让 epay 重试或人工介入（r8 P1-1）。
	// common.MoneyToCents 是与订单核对共用的唯一定点换算函数：精确拒绝超过两位小数与溢出
	// 输入，不截断厘级（r9 P2-4）。
	notifyMoneyCents, err := common.MoneyToCents(verifyInfo.Money)
	if err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 回调金额解析失败 trade_no=%s money=%q client_ip=%s error=%q", verifyInfo.ServiceTradeNo, verifyInfo.Money, c.ClientIP(), err.Error()))
		_, _ = c.Writer.Write([]byte("fail"))
		return
	}

	dAmount := decimal.NewFromInt(int64(topUp.Amount))
	dQuotaPerUnit := decimal.NewFromFloat(common.QuotaPerUnit)
	// quota 换算走统一安全 helper：溢出 int32 硬界时返回 error 而非裸 int() 截断，
	// ACK fail 让 epay 重试或人工介入（r8 P1-1）。
	quotaToAdd, err := common.QuotaFromDecimalStrict(dAmount.Mul(dQuotaPerUnit))
	if err != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 quota 换算溢出 trade_no=%s user_id=%d amount=%d client_ip=%s clamp=%q", topUp.TradeNo, topUp.UserId, topUp.Amount, c.ClientIP(), err.Error()))
		_, _ = c.Writer.Write([]byte("fail"))
		return
	}

	// 单事务原子完成：锁 topup → provider/status 校验 → 幂等（已 SUCCESS 返回 credited=false）
	// → 回调金额核对 → CreditPaidTopUpTx 增 quota → 标记 SUCCESS。quota 增额与状态变更同
	// 提交，任一步失败整体回滚（订单保持 Pending + quota 不变）。仅在事务提交成功后才 ACK
	// success，失败写 fail 让 epay 重试（方案 §3.2 / r7 P1-2 / r8 P1-1）。
	var credited bool
	txErr := model.DB.Transaction(func(tx *gorm.DB) error {
		c, err := model.CompleteEpayTopUpTx(tx, verifyInfo.ServiceTradeNo, quotaToAdd, verifyInfo.Type, notifyMoneyCents)
		credited = c
		return err
	})
	if txErr != nil {
		// 签名有效但金额不一致：到账事务已回滚。先在事务外持久化幂等资金异常；写入成功后
		// ACK success，停止不会自行恢复的渠道重试。若异常事实写入失败则 ACK fail，避免资金
		// 事实静默丢失。
		var mmErr *model.EpayMoneyMismatchError
		if errors.As(txErr, &mmErr) {
			if err := model.UpsertEpayMoneyMismatchAnomaly(mmErr, c.ClientIP()); err != nil {
				logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 金额异常持久化失败，等待渠道重试 trade_no=%s user_id=%d client_ip=%s error=%q", topUp.TradeNo, topUp.UserId, c.ClientIP(), err.Error()))
				_, _ = c.Writer.Write([]byte("fail"))
				return
			}
			logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 金额异常已持久化，订单保持待处理等待人工补账或退款 trade_no=%s user_id=%d client_ip=%s expected_cents=%d notify_cents=%d", mmErr.TradeNo, mmErr.UserId, c.ClientIP(), mmErr.ExpectedCents, mmErr.NotifyCents))
			_, _ = c.Writer.Write([]byte("success"))
			return
		}
		logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 充值事务失败，订单保持待处理等待重试或人工介入 trade_no=%s user_id=%d client_ip=%s quota_to_add=%d error=%q topup=%q", topUp.TradeNo, topUp.UserId, c.ClientIP(), quotaToAdd, txErr.Error(), common.GetJsonString(topUp)))
		_, _ = c.Writer.Write([]byte("fail"))
		return
	}

	if credited {
		logger.LogInfo(c.Request.Context(), fmt.Sprintf("易支付 充值成功 trade_no=%s user_id=%d client_ip=%s quota_to_add=%d money=%.2f topup=%q", topUp.TradeNo, topUp.UserId, c.ClientIP(), quotaToAdd, topUp.Money, common.GetJsonString(topUp)))
		model.RecordTopupLog(topUp.UserId, common.NewMessage(fmt.Sprintf("使用在线充值成功，充值金额: %v，支付金额：%f", logger.LogQuota(quotaToAdd), topUp.Money)), c.ClientIP(), topUp.PaymentMethod, "epay")
	} else {
		// 幂等命中：订单已是 SUCCESS（通常为 epay 重复通知），不再增 quota 也不重复记日志。
		logger.LogInfo(c.Request.Context(), fmt.Sprintf("易支付 充值订单已处理，跳过重复通知 trade_no=%s user_id=%d client_ip=%s", topUp.TradeNo, topUp.UserId, c.ClientIP()))
	}
	// 事务提交成功（新建到账或幂等命中），ACK success 让 epay 停止重试。
	if _, writeErr := c.Writer.Write([]byte("success")); writeErr != nil {
		logger.LogError(c.Request.Context(), fmt.Sprintf("易支付 webhook 响应写入失败 trade_no=%s client_ip=%s error=%q", verifyInfo.ServiceTradeNo, c.ClientIP(), writeErr.Error()))
	}
}

func RequestAmount(c *gin.Context) {
	var req AmountRequest
	err := c.ShouldBindJSON(&req)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "参数错误"})
		return
	}

	id := c.GetInt("id")
	quantity, ok := checkedTopUpQuantity(c, id, req.Amount, minimumTopUp(operation_setting.MinTopUp))
	if !ok {
		return
	}
	group, err := model.GetUserGroup(id, true)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"message": "error", "data": "获取用户分组失败"})
		return
	}
	payMoney := quantity.payMoney(operation_setting.Price, group)
	if payMoney < 0.01 {
		paymentError(c, common.NewMessage("Payment amount is too low"))
		return
	}
	c.JSON(http.StatusOK, gin.H{"message": "success", "data": strconv.FormatFloat(payMoney, 'f', 2, 64)})
}

// The history API exposes price units, including fractional token purchases.
type topUpHistoryItem struct {
	*model.TopUp
	Amount      float64 `json:"amount"`
	CreditQuota *int    `json:"credit_quota,omitempty"`
	Money       float64 `json:"money"`
}

func topUpHistory(orders []*model.TopUp) []topUpHistoryItem {
	items := make([]topUpHistoryItem, len(orders))
	for i, order := range orders {
		amount := float64(order.Amount)
		if order.PaymentProvider == model.PaymentProviderStripe && order.CheckoutMoney != nil {
			amount = order.Money
		} else if order.FractionalUnits != nil {
			amount = *order.FractionalUnits
		}
		items[i] = topUpHistoryItem{
			TopUp:       order,
			Amount:      amount,
			CreditQuota: order.CreditQuota,
			Money:       order.PaymentAmount(),
		}
	}
	return items
}

func GetUserTopUps(c *gin.Context) {
	userId := c.GetInt("id")
	pageInfo := common.GetPageQuery(c)
	keyword := c.Query("keyword")

	var (
		topups []*model.TopUp
		total  int64
		err    error
	)
	if keyword != "" {
		topups, total, err = model.SearchUserTopUps(userId, keyword, pageInfo)
	} else {
		topups, total, err = model.GetUserTopUps(userId, pageInfo)
	}
	if err != nil {
		common.ApiError(c, err)
		return
	}

	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(topUpHistory(topups))
	common.ApiSuccess(c, pageInfo)
}

// GetAllTopUps 管理员获取全平台充值记录
func GetAllTopUps(c *gin.Context) {
	pageInfo := common.GetPageQuery(c)
	keyword := c.Query("keyword")

	var (
		topups []*model.TopUp
		total  int64
		err    error
	)
	if keyword != "" {
		topups, total, err = model.SearchAllTopUps(keyword, pageInfo)
	} else {
		topups, total, err = model.GetAllTopUps(pageInfo)
	}
	if err != nil {
		common.ApiError(c, err)
		return
	}

	pageInfo.SetTotal(int(total))
	pageInfo.SetItems(topUpHistory(topups))
	common.ApiSuccess(c, pageInfo)
}

type AdminCompleteTopupRequest struct {
	TradeNo string `json:"trade_no"`
}

// AdminCompleteTopUp 管理员补单接口
func AdminCompleteTopUp(c *gin.Context) {
	var req AdminCompleteTopupRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.TradeNo == "" {
		common.ApiErrorMsg(c, "参数错误")
		return
	}

	// 订单级互斥，防止并发补单
	LockOrder(req.TradeNo)
	defer UnlockOrder(req.TradeNo)

	if err := model.ManualCompleteTopUp(req.TradeNo, c.ClientIP()); err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, nil)
}
