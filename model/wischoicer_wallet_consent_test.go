package model

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormmysql "gorm.io/driver/mysql"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// 单次钱包授权（#333）：验签、绑定、事务内消费与三库事务语义。
// 跨语言向量来自 testdata/wischoicer_wallet_consent_vectors.json，
// 由仓外的独立实现生成，这里只消费、不重算。

const (
	walletConsentTestProduct = "ws"
	walletConsentTestAccount = 7001
	walletConsentTestTask    = "task_0001"
	// walletConsentTestSlot 是公开的合成槽值，满足配置要求的 32 字节下限。
	walletConsentTestSlot = "unit-test-current-slot-00000000000000000000000000000000"
	// walletConsentTestAt 固定在 2026-01-01T00:00:00Z，令牌一律十分钟后到期。
	walletConsentTestAt = 1767225600
	// walletConsentTestGap 是每次预占从钱包补差的额度。
	walletConsentTestGap = 100
	// walletConsentTestWallet 是并发与回滚场景的起始钱包余额。
	walletConsentTestWallet = 1000
	// walletConsentTestColumns 是 user 对账要读的全部列，集合不可增减。
	walletConsentTestColumns = "consent_id,consumed_at,product_code,request_id,user_id,wallet_amount"
)

var (
	walletConsentTestBinding = WalletConsentBinding{
		AccountID:   walletConsentTestAccount,
		ProductCode: walletConsentTestProduct,
		TaskRef:     walletConsentTestTask,
	}
	// errWalletConsentTestReserveRejected 表示钱包余额不够补差。
	errWalletConsentTestReserveRejected = errors.New("test wallet reserve rejected")
)

type walletConsentVectorClaims struct {
	ConsentID       string `json:"consentId"`
	ProductCode     string `json:"productCode"`
	AccountID       int64  `json:"accountId"`
	TaskRef         string `json:"taskRef"`
	MaxWalletAmount int64  `json:"maxWalletAmount"`
	ExpiresAt       int64  `json:"expiresAt"`
}

type walletConsentVector struct {
	Name     string `json:"name"`
	Token    string `json:"token"`
	VerifyAt int64  `json:"verifyAt"`
	Binding  struct {
		AccountID   int    `json:"accountId"`
		ProductCode string `json:"productCode"`
		TaskRef     string `json:"taskRef"`
	} `json:"binding"`
	Expected string                     `json:"expected"`
	Claims   *walletConsentVectorClaims `json:"claims"`
}

type walletConsentVectorFile struct {
	Slots   map[string]string     `json:"slots"`
	Vectors []walletConsentVector `json:"vectors"`
}

var walletConsentExpectedErrors = map[string]error{
	"INVALID":           ErrWalletConsentInvalid,
	"SIGNATURE_INVALID": ErrWalletConsentSignatureInvalid,
	"EXPIRED":           ErrWalletConsentExpired,
	"ACCOUNT_MISMATCH":  ErrWalletConsentAccountMismatch,
	"PRODUCT_MISMATCH":  ErrWalletConsentProductMismatch,
	"TASK_MISMATCH":     ErrWalletConsentTaskMismatch,
}

func loadWalletConsentVectors(t *testing.T) walletConsentVectorFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "wischoicer_wallet_consent_vectors.json"))
	require.NoError(t, err)
	var file walletConsentVectorFile
	require.NoError(t, common.Unmarshal(raw, &file))
	require.NotEmpty(t, file.Vectors)
	return file
}

func (vector walletConsentVector) verify() error {
	_, err := VerifyWalletConsent(vector.Token, WalletConsentBinding{
		AccountID:   vector.Binding.AccountID,
		ProductCode: vector.Binding.ProductCode,
		TaskRef:     vector.Binding.TaskRef,
	}, time.Unix(vector.VerifyAt, 0))
	return err
}

// setWalletConsentSlots 设置发放令牌的两个槽，用例结束后还原。
func setWalletConsentSlots(t *testing.T, current, next string) {
	t.Helper()
	prevCurrent, prevNext := common.WischoicerSubscriptionGrantToken, common.WischoicerSubscriptionGrantTokenNext
	common.WischoicerSubscriptionGrantToken, common.WischoicerSubscriptionGrantTokenNext = current, next
	t.Cleanup(func() {
		common.WischoicerSubscriptionGrantToken, common.WischoicerSubscriptionGrantTokenNext = prevCurrent, prevNext
	})
}

// walletConsentTestPayload 按文档顺序拼出紧凑 JSON，不经过任何 JSON 编码器。
func walletConsentTestPayload(consentID, productCode, taskRef string, accountID, maxWalletAmount, expiresAt int64) string {
	return fmt.Sprintf(`{"consentId":%q,"productCode":%q,"accountId":%d,"taskRef":%q,"maxWalletAmount":%d,"expiresAt":%d}`,
		consentID, productCode, accountID, taskRef, maxWalletAmount, expiresAt)
}

// walletConsentTestSign 是测试自己的签名实现：只用标准库，不调用被测代码。
func walletConsentTestSign(slotSecret, payloadJSON string) string {
	derive := hmac.New(sha256.New, []byte(slotSecret))
	_, _ = derive.Write([]byte("wischoicer:wallet-consent:v1"))
	segment := base64.RawURLEncoding.EncodeToString([]byte(payloadJSON))
	signature := hmac.New(sha256.New, derive.Sum(nil))
	_, _ = signature.Write([]byte(segment))
	return segment + "." + base64.RawURLEncoding.EncodeToString(signature.Sum(nil))
}

// walletConsentTestToken 用 current 槽签一枚令牌。
func walletConsentTestToken(payloadJSON string) string {
	return walletConsentTestSign(common.WischoicerSubscriptionGrantToken, payloadJSON)
}

func walletConsentTestNow() time.Time {
	return time.Unix(walletConsentTestAt, 0)
}

// verifiedWalletConsentFor 产出一枚验签通过的授权，上限由用例指定。
func verifiedWalletConsentFor(t *testing.T, consentID string, maxWalletAmount int64) *WalletConsent {
	t.Helper()
	token := walletConsentTestToken(walletConsentTestPayload(consentID, walletConsentTestProduct,
		walletConsentTestTask, walletConsentTestAccount, maxWalletAmount, walletConsentTestAt+600))
	consent, err := VerifyWalletConsent(token, walletConsentTestBinding, walletConsentTestNow())
	require.NoError(t, err)
	return consent
}

func countWalletConsents(t *testing.T, db *gorm.DB, consentID string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Model(&WischoicerWalletConsent{}).Where("consent_id = ?", consentID).Count(&count).Error)
	return count
}

// consumeWithWalletReserve 模拟调用方的预占事务：授权消费与钱包扣减同生共死。
func consumeWithWalletReserve(tx *gorm.DB, consent *WalletConsent, requestID string, userID, amount int) error {
	if _, err := ConsumeWalletConsent(tx, consent, amount, requestID, walletConsentTestNow()); err != nil {
		return err
	}
	ok, err := reserveUserQuotaDB(tx, userID, amount)
	if err != nil {
		return err
	}
	if !ok {
		return errWalletConsentTestReserveRejected
	}
	return nil
}

func TestWalletConsentVectors(t *testing.T) {
	file := loadWalletConsentVectors(t)
	setWalletConsentSlots(t, file.Slots["current"], file.Slots["next"])
	for _, vector := range file.Vectors {
		t.Run(vector.Name, func(t *testing.T) {
			consent, err := VerifyWalletConsent(vector.Token, WalletConsentBinding{
				AccountID:   vector.Binding.AccountID,
				ProductCode: vector.Binding.ProductCode,
				TaskRef:     vector.Binding.TaskRef,
			}, time.Unix(vector.VerifyAt, 0))
			if vector.Expected != "OK" {
				assert.Nil(t, consent)
				require.ErrorIs(t, err, walletConsentExpectedErrors[vector.Expected])
				return
			}
			require.NoError(t, err)
			require.NotNil(t, vector.Claims)
			assert.Equal(t, vector.Claims.ConsentID, consent.ConsentID())
			assert.Equal(t, vector.Claims.ProductCode, consent.productCode)
			assert.Equal(t, vector.Claims.MaxWalletAmount, consent.MaxWalletAmount())
			assert.Equal(t, vector.Claims.AccountID, consent.accountID)
			assert.Equal(t, vector.Claims.ExpiresAt, consent.expiresAt)
		})
	}

	t.Run("rotation lifecycle", func(t *testing.T) {
		var currentSigned, nextSigned walletConsentVector
		for _, vector := range file.Vectors {
			switch vector.Name {
			case "current-slot":
				currentSigned = vector
			case "next-slot-during-rotation":
				nextSigned = vector
			}
		}
		require.NotEmpty(t, currentSigned.Token)
		require.NotEmpty(t, nextSigned.Token)
		cases := []struct {
			name        string
			current     string
			next        string
			wantCurrent error
			wantNext    error
		}{
			{name: "before rotation accepts current only", current: file.Slots["current"], wantNext: ErrWalletConsentSignatureInvalid},
			{name: "overlap accepts both slots", current: file.Slots["current"], next: file.Slots["next"]},
			{name: "after rotation accepts the promoted slot", current: file.Slots["next"], wantCurrent: ErrWalletConsentSignatureInvalid},
			{name: "empty current rejects every token", next: file.Slots["next"], wantCurrent: ErrWalletConsentSignatureInvalid, wantNext: ErrWalletConsentSignatureInvalid},
			{name: "no slot rejects every token", wantCurrent: ErrWalletConsentSignatureInvalid, wantNext: ErrWalletConsentSignatureInvalid},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				setWalletConsentSlots(t, tc.current, tc.next)
				assert.ErrorIs(t, currentSigned.verify(), tc.wantCurrent)
				assert.ErrorIs(t, nextSigned.verify(), tc.wantNext)
			})
		}
	})
}

func TestVerifyWalletConsentRejectsMalformed(t *testing.T) {
	setWalletConsentSlots(t, walletConsentTestSlot, "")
	expiresAt := int64(walletConsentTestAt + 600)
	payload := walletConsentTestPayload("cns_malformed", walletConsentTestProduct, walletConsentTestTask,
		walletConsentTestAccount, 300, expiresAt)
	token := walletConsentTestToken(payload)
	segment, signature, _ := strings.Cut(token, ".")
	// signed 签一枚只偏离契约某一处的令牌：accountID 固定为合法值，偏离全部在其余入参里。
	signed := func(consentID, productCode, taskRef string, maxWalletAmount, expiry int64) string {
		return walletConsentTestToken(walletConsentTestPayload(consentID, productCode, taskRef,
			walletConsentTestAccount, maxWalletAmount, expiry))
	}
	// 载荷字节数不是 3 的倍数时，base64url 的末字符才带填充位；签名是 32 字节，末字符恒带填充位。
	paddedSegment := base64.RawURLEncoding.EncodeToString([]byte(walletConsentTestPayload("cns_malformed_pad",
		walletConsentTestProduct, walletConsentTestTask, walletConsentTestAccount, 300, expiresAt)))
	require.NotZero(t, len(paddedSegment)%4)
	require.NotZero(t, len(signature)%4)

	cases := []struct {
		name    string
		token   string
		binding WalletConsentBinding
		wantErr error
	}{
		{name: "empty token", wantErr: ErrWalletConsentInvalid},
		{name: "no separator", token: segment, wantErr: ErrWalletConsentInvalid},
		{name: "payload segment empty", token: "." + signature, wantErr: ErrWalletConsentInvalid},
		{name: "signature segment empty", token: segment + ".", wantErr: ErrWalletConsentInvalid},
		{name: "extra segment", token: token + ".tail", wantErr: ErrWalletConsentInvalid},
		{name: "payload not base64url", token: "+" + segment[1:] + "." + signature, wantErr: ErrWalletConsentInvalid},
		{name: "payload with non-zero pad bits", token: paddedSegment[:len(paddedSegment)-1] + "B." + signature, wantErr: ErrWalletConsentInvalid},
		{name: "signature with non-zero pad bits", token: segment + "." + signature[:len(signature)-1] + "B", wantErr: ErrWalletConsentInvalid},
		{name: "signature not base64url", token: segment + ".+" + signature[1:], wantErr: ErrWalletConsentInvalid},
		{name: "signature not 32 bytes", token: segment + "." + base64.RawURLEncoding.EncodeToString(make([]byte, 31)), wantErr: ErrWalletConsentInvalid},
		{name: "token longer than 2048 bytes", token: signed("cns_malformed", walletConsentTestProduct, strings.Repeat("a", 1700), 300, expiresAt), wantErr: ErrWalletConsentInvalid},
		{name: "payload not json", token: walletConsentTestToken("{not json"), wantErr: ErrWalletConsentInvalid},
		{name: "payload not an object", token: walletConsentTestToken("[]"), wantErr: ErrWalletConsentInvalid},
		{name: "unknown field", token: walletConsentTestToken(strings.TrimSuffix(payload, "}") + `,"network":"test"}`), wantErr: ErrWalletConsentInvalid},
		{name: "missing field", token: walletConsentTestToken(strings.Replace(payload, `"taskRef":"task_0001",`, "", 1)), wantErr: ErrWalletConsentInvalid},
		{name: "duplicate key", token: walletConsentTestToken(strings.Replace(payload, `"taskRef":"task_0001"`, `"taskRef":"task_0001","taskRef":"task_0001"`, 1)), wantErr: ErrWalletConsentInvalid},
		{name: "case-folded duplicate key", token: walletConsentTestToken(strings.Replace(payload, `"consentId":"cns_malformed"`, `"consentId":"cns_malformed","CONSENTID":"cns_other"`, 1)), wantErr: ErrWalletConsentInvalid},
		{name: "lowercase field name", token: walletConsentTestToken(strings.Replace(payload, `"consentId"`, `"consentid"`, 1)), wantErr: ErrWalletConsentInvalid},
		{name: "mixed-case field name", token: walletConsentTestToken(strings.Replace(payload, `"productCode"`, `"ProductCode"`, 1)), wantErr: ErrWalletConsentInvalid},
		{name: "null field", token: walletConsentTestToken(strings.Replace(payload, `"taskRef":"task_0001"`, `"taskRef":null`, 1)), wantErr: ErrWalletConsentInvalid},
		{name: "integer as string", token: walletConsentTestToken(strings.Replace(payload, `"accountId":7001`, `"accountId":"7001"`, 1)), wantErr: ErrWalletConsentInvalid},
		{name: "integer with fraction", token: walletConsentTestToken(strings.Replace(payload, `"maxWalletAmount":300`, `"maxWalletAmount":300.0`, 1)), wantErr: ErrWalletConsentInvalid},
		{name: "integer with exponent", token: walletConsentTestToken(strings.Replace(payload, `"accountId":7001`, `"accountId":70e2`, 1)), wantErr: ErrWalletConsentInvalid},
		{name: "zero account", token: walletConsentTestToken(walletConsentTestPayload("cns_malformed", walletConsentTestProduct, walletConsentTestTask, 0, 300, expiresAt)), wantErr: ErrWalletConsentInvalid},
		{name: "negative account", token: walletConsentTestToken(walletConsentTestPayload("cns_malformed", walletConsentTestProduct, walletConsentTestTask, -1, 300, expiresAt)), wantErr: ErrWalletConsentInvalid},
		{name: "zero amount", token: signed("cns_malformed", walletConsentTestProduct, walletConsentTestTask, 0, expiresAt), wantErr: ErrWalletConsentInvalid},
		{name: "negative amount", token: signed("cns_malformed", walletConsentTestProduct, walletConsentTestTask, -1, expiresAt), wantErr: ErrWalletConsentInvalid},
		{name: "zero expiry", token: signed("cns_malformed", walletConsentTestProduct, walletConsentTestTask, 300, 0), wantErr: ErrWalletConsentInvalid},
		{name: "empty consent id", token: signed("", walletConsentTestProduct, walletConsentTestTask, 300, expiresAt), wantErr: ErrWalletConsentInvalid},
		{name: "consent id longer than 64", token: signed(strings.Repeat("c", 65), walletConsentTestProduct, walletConsentTestTask, 300, expiresAt), wantErr: ErrWalletConsentInvalid},
		{name: "consent id with control character", token: signed("cns_bad\nline", walletConsentTestProduct, walletConsentTestTask, 300, expiresAt), wantErr: ErrWalletConsentInvalid},
		{name: "empty product", token: signed("cns_malformed", "", walletConsentTestTask, 300, expiresAt), wantErr: ErrWalletConsentInvalid},
		{name: "product longer than 32", token: signed("cns_malformed", strings.Repeat("p", 33), walletConsentTestTask, 300, expiresAt), wantErr: ErrWalletConsentInvalid},
		{name: "empty task ref", token: signed("cns_malformed", walletConsentTestProduct, "", 300, expiresAt), wantErr: ErrWalletConsentInvalid},
		{name: "task ref with control character", token: signed("cns_malformed", walletConsentTestProduct, "task_bad\nline", 300, expiresAt), wantErr: ErrWalletConsentInvalid},
		{name: "zero expected account", token: token, binding: WalletConsentBinding{ProductCode: walletConsentTestProduct, TaskRef: walletConsentTestTask}, wantErr: ErrWalletConsentAccountMismatch},
		{name: "other expected account", token: token, binding: WalletConsentBinding{AccountID: walletConsentTestAccount + 1, ProductCode: walletConsentTestProduct, TaskRef: walletConsentTestTask}, wantErr: ErrWalletConsentAccountMismatch},
		{name: "empty expected product", token: token, binding: WalletConsentBinding{AccountID: walletConsentTestAccount, TaskRef: walletConsentTestTask}, wantErr: ErrWalletConsentProductMismatch},
		{name: "other expected product", token: token, binding: WalletConsentBinding{AccountID: walletConsentTestAccount, ProductCode: "cw", TaskRef: walletConsentTestTask}, wantErr: ErrWalletConsentProductMismatch},
		{name: "empty expected task", token: token, binding: WalletConsentBinding{AccountID: walletConsentTestAccount, ProductCode: walletConsentTestProduct}, wantErr: ErrWalletConsentTaskMismatch},
		{name: "other expected task", token: token, binding: WalletConsentBinding{AccountID: walletConsentTestAccount, ProductCode: walletConsentTestProduct, TaskRef: "task_0002"}, wantErr: ErrWalletConsentTaskMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 未给出绑定的用例使用与令牌一致的预期值，偏离只在令牌本身。
			binding := tc.binding
			if binding == (WalletConsentBinding{}) {
				binding = walletConsentTestBinding
			}
			consent, err := VerifyWalletConsent(tc.token, binding, walletConsentTestNow())
			assert.Nil(t, consent)
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

func TestConsumeWalletConsentRequiresTransaction(t *testing.T) {
	setWalletConsentSlots(t, walletConsentTestSlot, "")
	require.NoError(t, DB.AutoMigrate(&WischoicerWalletConsent{}))
	t.Cleanup(func() { require.NoError(t, DB.Migrator().DropTable(&WischoicerWalletConsent{})) })
	consent := verifiedWalletConsentFor(t, "cns_requires_transaction", 300)

	cases := []struct {
		name string
		tx   *gorm.DB
	}{
		{name: "nil handle", tx: nil},
		{name: "pool handle", tx: DB},
		{name: "session handle", tx: DB.Session(&gorm.Session{NewDB: true})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			consumed, err := ConsumeWalletConsent(tc.tx, consent, walletConsentTestGap, "req-no-transaction", walletConsentTestNow())
			assert.False(t, consumed)
			require.ErrorIs(t, err, ErrWalletConsentTxRequired)
		})
	}
	require.Zero(t, countWalletConsents(t, DB, "cns_requires_transaction"))
}

func TestConsumeWalletConsentRules(t *testing.T) {
	setWalletConsentSlots(t, walletConsentTestSlot, "")
	require.NoError(t, DB.AutoMigrate(&WischoicerWalletConsent{}))
	t.Cleanup(func() { require.NoError(t, DB.Migrator().DropTable(&WischoicerWalletConsent{})) })
	// 在验签之后、消费之前过期。
	expired, err := VerifyWalletConsent(walletConsentTestToken(walletConsentTestPayload("cns_expired_consume",
		walletConsentTestProduct, walletConsentTestTask, walletConsentTestAccount, 300, walletConsentTestAt-600)),
		walletConsentTestBinding, time.Unix(walletConsentTestAt-1200, 0))
	require.NoError(t, err)

	cases := []struct {
		name     string
		consent  *WalletConsent
		amount   int
		reqID    string
		want     bool
		wantErr  error
		reusable bool
	}{
		{name: "consumed below the cap", consent: verifiedWalletConsentFor(t, "cns_below_cap", 300), amount: 100, reqID: "req-below-cap", want: true},
		{name: "consumed at the cap", consent: verifiedWalletConsentFor(t, "cns_at_cap", 300), amount: 300, reqID: "req-at-cap", want: true},
		{name: "zero gap leaves the consent unused", consent: verifiedWalletConsentFor(t, "cns_zero_gap", 300), amount: 0, reqID: "req-zero-gap", reusable: true},
		{name: "negative gap leaves the consent unused", consent: verifiedWalletConsentFor(t, "cns_negative_gap", 300), amount: -5, reqID: "req-negative-gap", reusable: true},
		{name: "gap above the cap is rejected before any write", consent: verifiedWalletConsentFor(t, "cns_above_cap", 300), amount: 301, reqID: "req-above-cap", wantErr: ErrWalletConsentLimitExceeded, reusable: true},
		{name: "expired between verify and consume", consent: expired, amount: 100, reqID: "req-expired", wantErr: ErrWalletConsentExpired},
		{name: "empty request id", consent: verifiedWalletConsentFor(t, "cns_empty_request", 300), amount: 100, wantErr: ErrWalletConsentInvalid, reusable: true},
		{name: "request id longer than 64", consent: verifiedWalletConsentFor(t, "cns_long_request", 300), amount: 100, reqID: strings.Repeat("r", 65), wantErr: ErrWalletConsentInvalid, reusable: true},
		{name: "request id with control character", consent: verifiedWalletConsentFor(t, "cns_control_request", 300), amount: 100, reqID: "req\nbad", wantErr: ErrWalletConsentInvalid, reusable: true},
		{name: "zero value consent", consent: &WalletConsent{}, amount: 100, reqID: "req-forged", wantErr: ErrWalletConsentInvalid},
		{name: "nil consent", consent: nil, amount: 100, reqID: "req-nil", wantErr: ErrWalletConsentInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var consumed bool
			err := DB.Transaction(func(tx *gorm.DB) (err error) {
				consumed, err = ConsumeWalletConsent(tx, tc.consent, tc.amount, tc.reqID, walletConsentTestNow())
				return err
			})
			assert.Equal(t, tc.want, consumed)
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.wantErr)
			}
			if tc.consent == nil {
				return
			}
			consentID := tc.consent.ConsentID()
			if !tc.want {
				require.Zero(t, countWalletConsents(t, DB, consentID))
				if !tc.reusable {
					return
				}
				// 被拒或未使用的授权不留消费，之后仍可按合规参数消费。
				require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
					_, err := ConsumeWalletConsent(tx, tc.consent, 1, "req-later", walletConsentTestNow())
					return err
				}))
				require.Equal(t, int64(1), countWalletConsents(t, DB, consentID))
				return
			}
			var row WischoicerWalletConsent
			require.NoError(t, DB.Where("consent_id = ?", consentID).Take(&row).Error)
			assert.Equal(t, walletConsentTestProduct, row.ProductCode)
			assert.Equal(t, walletConsentTestAccount, row.UserID)
			assert.Equal(t, int64(tc.amount), row.WalletAmount)
			assert.Equal(t, tc.reqID, row.RequestID)
			assert.Equal(t, int64(walletConsentTestAt), row.ConsumedAt)
		})
	}
}

func TestConsumeWalletConsentReplayDoesNotCharge(t *testing.T) {
	setWalletConsentSlots(t, walletConsentTestSlot, "")
	require.NoError(t, DB.AutoMigrate(&WischoicerWalletConsent{}))
	t.Cleanup(func() { require.NoError(t, DB.Migrator().DropTable(&WischoicerWalletConsent{})) })
	user := seedWischoicerUser(t, 7333, walletConsentTestWallet)
	t.Cleanup(func() { DB.Unscoped().Where("id = ?", user.Id).Delete(&User{}) })
	consent := verifiedWalletConsentFor(t, "cns_replay", 300)

	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		return consumeWithWalletReserve(tx, consent, "req-first", user.Id, walletConsentTestGap)
	}))
	err := DB.Transaction(func(tx *gorm.DB) error {
		return consumeWithWalletReserve(tx, consent, "req-second", user.Id, walletConsentTestGap)
	})
	require.ErrorIs(t, err, ErrWalletConsentReplayed)
	require.Equal(t, int64(1), countWalletConsents(t, DB, "cns_replay"))
	var row WischoicerWalletConsent
	require.NoError(t, DB.Where("consent_id = ?", "cns_replay").Take(&row).Error)
	assert.Equal(t, "req-first", row.RequestID)
	var quota int
	require.NoError(t, DB.Model(&User{}).Where("id = ?", user.Id).Pluck("quota", &quota).Error)
	assert.Equal(t, walletConsentTestWallet-walletConsentTestGap, quota)
}

// walletConsentProductionHandle 在同一个连接池上按生产配置再开一个句柄：TranslateError 把驱动
// 错误包成固定文案的 *databaseError，SQLite 与 MySQL 还启用预处理语句。
func walletConsentProductionHandle(t *testing.T, pool gorm.ConnPool) *gorm.DB {
	t.Helper()
	var (
		dialector   gorm.Dialector
		prepareStmt bool
	)
	switch common.MainDatabaseType() {
	case common.DatabaseTypeMySQL:
		dialector, prepareStmt = mysqlMigrationDialector{gormmysql.Dialector{Config: &gormmysql.Config{Conn: pool}}}, true
	case common.DatabaseTypePostgreSQL:
		dialector = postgresMigrationDialector{gormpostgres.Dialector{Config: &gormpostgres.Config{Conn: pool}}}
	default:
		dialector, prepareStmt = sqliteDialector{sqlite.Dialector{Conn: pool}}, true
	}
	db, err := openDatabase(dialector, prepareStmt)
	require.NoError(t, err)
	return db
}

// walletConsentTransactionMatrix 在真实数据库上验证事务语义：升级建表幂等、并发恰一成功、
// 事务失败不留消费，以及生产连接配置下重放识别且数据库故障不混类。
func walletConsentTransactionMatrix(t *testing.T, db *gorm.DB) {
	t.Helper()
	// 槽为空时验签拒绝一切令牌，所以矩阵自己设槽，不依赖调用方。
	setWalletConsentSlots(t, walletConsentTestSlot, "")
	now := walletConsentTestNow()
	pool, err := db.DB()
	require.NoError(t, err)
	prod := walletConsentProductionHandle(t, pool)

	// 升级：旧库没有这张表，按生产配置连续建两次仍幂等，列集合与定版一致。
	require.NoError(t, db.Migrator().DropTable(&WischoicerWalletConsent{}))
	require.NoError(t, prod.AutoMigrate(&WischoicerWalletConsent{}))
	require.NoError(t, prod.AutoMigrate(&WischoicerWalletConsent{}))
	require.True(t, prod.Migrator().HasIndex(&WischoicerWalletConsent{}, "idx_wwc_user"))
	columns, err := prod.Migrator().ColumnTypes(&WischoicerWalletConsent{})
	require.NoError(t, err)
	names := make([]string, 0, len(columns))
	for _, column := range columns {
		name := strings.ToLower(column.Name())
		names = append(names, name)
		if name != "wallet_amount" && name != "consumed_at" {
			continue
		}
		if common.MainDatabaseType() != common.DatabaseTypeSQLite {
			require.True(t, is64BitIntegerType(common.MainDatabaseType(), column.DatabaseTypeName()),
				"%s is %s", name, column.DatabaseTypeName())
		}
	}
	slices.Sort(names)
	assert.Equal(t, walletConsentTestColumns, strings.Join(names, ","))

	newUser := func(id, quota int) *User {
		return &User{Id: id, Username: fmt.Sprintf("wallet_consent_%d_%d", id, common.GetTimestamp()),
			Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Quota: quota, AffCode: fmt.Sprintf("AFFWC%d", id)}
	}
	user := newUser(7401, walletConsentTestWallet)
	small := newUser(7402, walletConsentTestGap-1)
	for _, seeded := range []*User{user, small} {
		require.NoError(t, db.Create(seeded).Error)
	}
	readQuota := func(id int) int {
		var quota int
		require.NoError(t, db.Model(&User{}).Where("id = ?", id).Pluck("quota", &quota).Error)
		return quota
	}

	// 并发：同一个令牌、各自独立的事务，恰好一次消费、恰好一次扣款。
	const workers = 8
	shared := verifiedWalletConsentFor(t, "cns_concurrent", int64(workers)*walletConsentTestGap)
	var wg sync.WaitGroup
	results := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			results[i] = db.Transaction(func(tx *gorm.DB) error {
				return consumeWithWalletReserve(tx, shared, fmt.Sprintf("req-concurrent-%d", i), user.Id, walletConsentTestGap)
			})
		})
	}
	wg.Wait()
	var succeeded, replayed int
	for i, err := range results {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrWalletConsentReplayed):
			replayed++
		default:
			t.Fatalf("worker %d: unexpected error %v", i, err)
		}
	}
	assert.Equal(t, 1, succeeded)
	assert.Equal(t, workers-1, replayed)
	require.Equal(t, int64(1), countWalletConsents(t, db, "cns_concurrent"))
	assert.Equal(t, walletConsentTestWallet-walletConsentTestGap, readQuota(user.Id))

	// 回滚：预占事务里后续步骤失败，或钱包不够扣，消费记录都随事务消失，同一个授权之后仍可用。
	rollback := verifiedWalletConsentFor(t, "cns_rollback", 300)
	boom := errors.New("injected failure after wallet reservation")
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := consumeWithWalletReserve(tx, rollback, "req-rollback", user.Id, walletConsentTestGap); err != nil {
			return err
		}
		return boom
	})
	require.ErrorIs(t, err, boom)
	require.Zero(t, countWalletConsents(t, db, "cns_rollback"))
	assert.Equal(t, walletConsentTestWallet-walletConsentTestGap, readQuota(user.Id))

	err = db.Transaction(func(tx *gorm.DB) error {
		return consumeWithWalletReserve(tx, rollback, "req-small-wallet", small.Id, walletConsentTestGap)
	})
	require.ErrorIs(t, err, errWalletConsentTestReserveRejected)
	require.Zero(t, countWalletConsents(t, db, "cns_rollback"))
	assert.Equal(t, walletConsentTestGap-1, readQuota(small.Id))

	require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
		return consumeWithWalletReserve(tx, rollback, "req-retry", user.Id, walletConsentTestGap)
	}))
	require.Equal(t, int64(1), countWalletConsents(t, db, "cns_rollback"))

	// 生产连接配置：驱动错误被包成固定文案后，重放仍按主键冲突识别。
	production := verifiedWalletConsentFor(t, "cns_production", 300)
	var consumed bool
	require.NoError(t, prod.Transaction(func(tx *gorm.DB) error {
		var err error
		consumed, err = ConsumeWalletConsent(tx, production, walletConsentTestGap, "req-production-1", now)
		return err
	}))
	require.True(t, consumed)
	err = prod.Transaction(func(tx *gorm.DB) error {
		_, err := ConsumeWalletConsent(tx, production, walletConsentTestGap, "req-production-2", now)
		return err
	})
	require.ErrorIs(t, err, ErrWalletConsentReplayed)
	require.Equal(t, int64(1), countWalletConsents(t, db, "cns_production"))

	// 数据库故障不是重放：表缺失，以及注入的驱动错误（死锁、锁等待超时、取消）。
	missing := verifiedWalletConsentFor(t, "cns_database_failure", 300)
	require.NoError(t, prod.Migrator().DropTable(&WischoicerWalletConsent{}))
	err = prod.Transaction(func(tx *gorm.DB) error {
		_, err := ConsumeWalletConsent(tx, missing, walletConsentTestGap, "req-missing-table", now)
		return err
	})
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrWalletConsentReplayed), "a database failure is not a replay: %v", err)
	require.NoError(t, prod.AutoMigrate(&WischoicerWalletConsent{}))

	const hook = "wallet_consent_test:inject_failure"
	for _, failure := range []error{
		&mysql.MySQLError{Number: 1213}, &mysql.MySQLError{Number: 1205},
		&pgconn.PgError{Code: "40P01"}, &pgconn.PgError{Code: "55P03"},
		context.DeadlineExceeded,
	} {
		require.NoError(t, prod.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
			_ = tx.AddError(failure)
		}))
		err = prod.Transaction(func(tx *gorm.DB) error {
			_, err := ConsumeWalletConsent(tx, missing, walletConsentTestGap, "req-injected", now)
			return err
		})
		require.NoError(t, prod.Callback().Create().Remove(hook))
		require.ErrorIs(t, err, failure)
		assert.False(t, errors.Is(err, ErrWalletConsentReplayed), "%v", failure)
	}
	require.Zero(t, countWalletConsents(t, db, "cns_database_failure"))
}

func TestWalletConsentTransactionMatrixSQLite(t *testing.T) {
	// 文件库让并发事务各占一条连接，busy_timeout 负责等锁而不是立刻失败。
	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "wallet_consent.db")) + "?_pragma=busy_timeout(5000)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(16)
	t.Cleanup(func() { assert.NoError(t, pool.Close()) })
	require.NoError(t, db.AutoMigrate(&WischoicerWalletConsent{}, &User{}))
	walletConsentTransactionMatrix(t, db)
}
