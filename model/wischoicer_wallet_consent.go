package model

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	sqlitedriver "github.com/glebarez/go-sqlite"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

// 单次钱包授权令牌（workspace #333）：user 签发、new-api 本地原子消费的凭证。
// 产品后端把令牌放进请求头 X-Wischoicer-Wallet-Consent；本文件只提供验签与事务内消费两个原语，
// 不读请求头、不接扣费路径，接线由后续任务完成。
//
// 契约（签发方 wischoicer-user 与本验签实现共用；公开合成向量见
// testdata/wischoicer_wallet_consent_vectors.json，签发方的单测应逐条复用）：
//
//   - 令牌：base64url(payload).base64url(signature)。base64url 用 RFC 4648 的 URL 安全字母表，
//     不带填充，末尾填充位必须为零。
//   - payload：紧凑 UTF-8 JSON 对象，恰好六个字段，键名按规范拼写且大小写敏感（不接受 CONSENTID、
//     consentid 等变体）。consentId、productCode、taskRef 是非空字符串；
//     accountId、maxWalletAmount、expiresAt 是正整数，不能写成字符串、小数或指数。字段顺序由签发方
//     按技术方案的文档顺序固定（consentId、productCode、accountId、taskRef、maxWalletAmount、expiresAt）；
//     验签不依赖顺序，因为签名覆盖的是收到的第一段本身。
//   - 单位：accountId 是托管账户在 new-api 的用户号；maxWalletAmount 是 new-api 内部额度，即钱包的
//     原生最小单位（common.QuotaPerUnit 每 500000 记 1 美元），不是分；expiresAt 是 Unix 秒。
//   - 有效期：now >= expiresAt 即拒绝。十分钟寿命由签发方保证，令牌里没有签发时间。
//   - 密钥：以订阅积分发放令牌的 current、next 两个槽各自为 HMAC-SHA256 密钥，对固定用途标签
//     wischoicer:wallet-consent:v1 派生出 32 字节的独立二进制密钥。用途标签把这把密钥与发放接口
//     本身的凭据隔开，不新增密钥配置。
//   - 签名：HMAC-SHA256(密钥 = 派生密钥, 消息 = 第一段的 ASCII 字节)，再按同样的 base64url 编码。
//   - 槽：current 为空时拒绝一切令牌，与发放接口「current 为权威」同口径；current 非空时两个槽
//     各派生一把密钥并各验一次，轮换过渡期新旧槽签发的令牌都有效。

const (
	// walletConsentPurposeLabel 是密钥派生的固定用途标签，同时充当令牌格式的版本号。
	walletConsentPurposeLabel = "wischoicer:wallet-consent:v1"
	// walletConsentTokenMaxLen 限制解码前的令牌长度；六个字段的合法上限之和远小于它。
	walletConsentTokenMaxLen = 2048
	// walletConsentIDMaxLen、walletConsentProductMaxLen、walletConsentRequestMaxLen 与消费表的列宽一致。
	walletConsentIDMaxLen      = 64
	walletConsentProductMaxLen = 32
	walletConsentRequestMaxLen = 64
	// 主键 / 唯一约束冲突的驱动错误码。MySQL 的 1062 是主键或唯一索引重复，PostgreSQL 的 23505
	// 是唯一约束冲突；SQLite 的扩展结果码 1555 是主键冲突，2067 是唯一约束冲突
	// （SQLITE_CONSTRAINT_PRIMARYKEY / SQLITE_CONSTRAINT_UNIQUE）。
	mysqlDuplicateEntry        = 1062
	postgresUniqueViolation    = "23505"
	sqliteConstraintPrimaryKey = 1555
	sqliteConstraintUnique     = 2067
)

var (
	// ErrWalletConsentInvalid 表示令牌结构或字段不合法。对外错误码建议 WALLET_CONSENT_INVALID，下同。
	ErrWalletConsentInvalid = errors.New("wallet consent invalid")
	// ErrWalletConsentSignatureInvalid 表示签名不匹配任何已配置的槽。WALLET_CONSENT_SIGNATURE_INVALID。
	ErrWalletConsentSignatureInvalid = errors.New("wallet consent signature invalid")
	// ErrWalletConsentExpired 表示验签或消费时已到 expiresAt。WALLET_CONSENT_EXPIRED。
	ErrWalletConsentExpired = errors.New("wallet consent expired")
	// ErrWalletConsentAccountMismatch 表示令牌账户与调用方给出的账户不一致，含调用方未给账户。
	// WALLET_CONSENT_ACCOUNT_MISMATCH。
	ErrWalletConsentAccountMismatch = errors.New("wallet consent account mismatch")
	// ErrWalletConsentProductMismatch 表示产品短码不一致，含调用方未给产品。WALLET_CONSENT_PRODUCT_MISMATCH。
	ErrWalletConsentProductMismatch = errors.New("wallet consent product mismatch")
	// ErrWalletConsentTaskMismatch 表示任务标识不一致，含调用方未给任务标识。WALLET_CONSENT_TASK_MISMATCH。
	ErrWalletConsentTaskMismatch = errors.New("wallet consent task mismatch")
	// ErrWalletConsentLimitExceeded 表示本次钱包补差超过令牌上限，授权未被消费。WALLET_CONSENT_LIMIT_EXCEEDED。
	ErrWalletConsentLimitExceeded = errors.New("wallet consent limit exceeded")
	// ErrWalletConsentReplayed 表示授权编号已被消费，本次插入撞主键。WALLET_CONSENT_REPLAYED。
	ErrWalletConsentReplayed = errors.New("wallet consent already consumed")
	// ErrWalletConsentTxRequired 表示调用方传入的句柄不在事务里。这是接线错误，不是授权失败。
	ErrWalletConsentTxRequired = errors.New("wallet consent consumption requires a transaction")
)

// WischoicerWalletConsent 是一次性授权在 new-api 的消费事实。授权编号就是主键，
// 所以同一个授权在这里至多一行；user 对账按 (user_id, product_code, consumed_at) 增量读取。
type WischoicerWalletConsent struct {
	ConsentID    string `json:"consent_id" gorm:"column:consent_id;type:varchar(64);primaryKey"`
	ProductCode  string `json:"product_code" gorm:"type:varchar(32);not null;index:idx_wwc_user,priority:2"`
	UserID       int    `json:"user_id" gorm:"not null;index:idx_wwc_user,priority:1"`
	WalletAmount int64  `json:"wallet_amount" gorm:"type:bigint;not null"`
	RequestID    string `json:"request_id" gorm:"type:varchar(64);not null"`
	ConsumedAt   int64  `json:"consumed_at" gorm:"type:bigint;not null;index:idx_wwc_user,priority:3"`
}

func (WischoicerWalletConsent) TableName() string { return "wischoicer_wallet_consents" }

// WalletConsentBinding 是调用方对本次请求的独立预期值：账户、产品、任务。三个值都必须由调用方
// 显式给出：空值不等于令牌里的任何合法取值，所以一律按不匹配拒绝。不得从令牌反填，
// 也不得用服务端随机生成的请求号充当 taskRef。
type WalletConsentBinding struct {
	AccountID   int
	ProductCode string
	TaskRef     string
}

// WalletConsent 是一枚验签通过的授权，只能由 VerifyWalletConsent 产生。字段不导出，
// 调用方改不了上限与绑定，也就无法伪造一枚「已验签」的授权交给 ConsumeWalletConsent。
type WalletConsent struct {
	consentID       string
	productCode     string
	accountID       int64
	maxWalletAmount int64
	expiresAt       int64
}

// ConsentID 返回 user 签发的授权编号，供日志与对账使用。
func (c *WalletConsent) ConsentID() string { return c.consentID }

// MaxWalletAmount 返回钱包一侧的累计扣减上限，单位是内部额度。预占与结算补扣的累计额
// 都受它封顶，触顶后的差额记入未覆盖、不追扣。
func (c *WalletConsent) MaxWalletAmount() int64 { return c.maxWalletAmount }

// walletConsentPayload 是令牌第一段解出的六个字段。
type walletConsentPayload struct {
	ConsentID       string `json:"consentId"`
	ProductCode     string `json:"productCode"`
	AccountID       int64  `json:"accountId"`
	TaskRef         string `json:"taskRef"`
	MaxWalletAmount int64  `json:"maxWalletAmount"`
	ExpiresAt       int64  `json:"expiresAt"`
}

// VerifyWalletConsent 验签一枚单次授权令牌并核对它与本次请求的绑定。纯函数：不读写数据库，
// 不打印令牌。检查顺序固定为 结构、签名、过期、绑定，签名不过时不解析载荷。
// now 由调用方传入（生产传 time.Now()）。
func VerifyWalletConsent(token string, binding WalletConsentBinding, now time.Time) (*WalletConsent, error) {
	payloadSegment, signatureSegment, ok := strings.Cut(token, ".")
	if !ok || len(token) > walletConsentTokenMaxLen || payloadSegment == "" || signatureSegment == "" ||
		strings.Contains(signatureSegment, ".") {
		return nil, ErrWalletConsentInvalid
	}
	payload, err := base64.RawURLEncoding.Strict().DecodeString(payloadSegment)
	if err != nil {
		return nil, ErrWalletConsentInvalid
	}
	signature, err := base64.RawURLEncoding.Strict().DecodeString(signatureSegment)
	if err != nil || len(signature) != sha256.Size {
		return nil, ErrWalletConsentInvalid
	}
	if !walletConsentSignatureValid(signature, payloadSegment) {
		return nil, ErrWalletConsentSignatureInvalid
	}
	var claims walletConsentPayload
	if common.UnmarshalStrict(payload, &claims) != nil || common.AssertJSONObjectNoDuplicateKeys(payload) != nil ||
		!walletConsentPayloadKeysValid(payload) ||
		!walletConsentTextValid(claims.ConsentID, walletConsentIDMaxLen) ||
		!walletConsentTextValid(claims.ProductCode, walletConsentProductMaxLen) ||
		// taskRef 不落库，只受令牌总长约束。
		!walletConsentTextValid(claims.TaskRef, walletConsentTokenMaxLen) ||
		claims.AccountID <= 0 || claims.MaxWalletAmount <= 0 || claims.ExpiresAt <= 0 {
		return nil, ErrWalletConsentInvalid
	}
	if now.Unix() >= claims.ExpiresAt {
		return nil, ErrWalletConsentExpired
	}
	switch {
	case claims.AccountID != int64(binding.AccountID):
		return nil, ErrWalletConsentAccountMismatch
	case claims.ProductCode != binding.ProductCode:
		return nil, ErrWalletConsentProductMismatch
	case claims.TaskRef != binding.TaskRef:
		return nil, ErrWalletConsentTaskMismatch
	}
	return &WalletConsent{
		consentID:       claims.ConsentID,
		productCode:     claims.ProductCode,
		accountID:       claims.AccountID,
		maxWalletAmount: claims.MaxWalletAmount,
		expiresAt:       claims.ExpiresAt,
	}, nil
}

// walletConsentPayloadKeysValid 要求顶层键集合恰好是契约里的六个规范拼写，大小写敏感。
// encoding/json 匹配字段名时不区分大小写，UnmarshalStrict 与 AssertJSONObjectNoDuplicateKeys
// （按原样比较）都不会拒绝 {"consentId":"A","CONSENTID":"B"} 或全小写 consentid，而跨语言签发方
// 按原样比较键名；不补这一步会让键写法偏差被静默接受，甚至由后面的变体覆盖规范键。
func walletConsentPayloadKeysValid(payload []byte) bool {
	var keys map[string]json.RawMessage
	const payloadKeyCount = 6
	if common.Unmarshal(payload, &keys) != nil || len(keys) != payloadKeyCount {
		return false
	}
	for _, key := range []string{"consentId", "productCode", "accountId", "taskRef", "maxWalletAmount", "expiresAt"} {
		if _, ok := keys[key]; !ok {
			return false
		}
	}
	return true
}

// walletConsentSignatureValid 用 current、next 两个槽各自派生的密钥验签，恒时比较。
// current 为空时不接受任何令牌；next 只在非空时参与。两槽各算完 MAC 后按位或聚合，命中
// current 也不跳过 next，与仓内双槽鉴权口径一致（middleware/wischoicer_billing_auth.go）。
func walletConsentSignatureValid(signature []byte, payloadSegment string) bool {
	current := common.WischoicerSubscriptionGrantToken
	if current == "" {
		return false
	}
	matchCur := walletConsentSlotMatches(current, signature, payloadSegment)
	matchNext := 0
	if next := common.WischoicerSubscriptionGrantTokenNext; next != "" {
		matchNext = walletConsentSlotMatches(next, signature, payloadSegment)
	}
	return (matchCur | matchNext) == 1
}

// walletConsentSlotMatches 用槽密钥按用途标签派生独立密钥计算 HMAC-SHA256，并与签名恒时比较；
// 命中返回 1，否则返回 0。
func walletConsentSlotMatches(slotSecret string, signature []byte, payloadSegment string) int {
	derived := hmac.New(sha256.New, []byte(slotSecret))
	_, _ = derived.Write([]byte(walletConsentPurposeLabel))
	mac := hmac.New(sha256.New, derived.Sum(nil))
	_, _ = mac.Write([]byte(payloadSegment))
	return subtle.ConstantTimeCompare(signature, mac.Sum(nil))
}

// walletConsentTextValid 要求标识类字段非空、不含控制字符、不超过 maxRunes 个字符。
// 这些值会进日志或落 VARCHAR 列：控制字符会被用来伪造日志行，超长在三库上的表现不一致。
func walletConsentTextValid(text string, maxRunes int) bool {
	if text == "" || utf8.RuneCountInString(text) > maxRunes {
		return false
	}
	return strings.IndexFunc(text, func(r rune) bool { return r < 0x20 || r == 0x7f }) < 0
}

// ConsumeWalletConsent 在调用方的事务里登记一次授权消费。它只向传入的 tx 写一行，不提交也不回滚：
// 与预占共用事务，预占事务失败时这一行随之消失，同一个授权之后仍可消费。
//
// walletAmount 是本次预占从钱包补差的真实额度，必须为正且不超过令牌上限；缺口不为正时什么都不写，
// 返回 false，授权保持可用。同一个授权编号是主键，已消费过的授权再次插入即冲突，并发时恰有一个
// 事务成功。调用方收到 ErrWalletConsentReplayed 后必须回滚整个事务（PostgreSQL 的事务此时已中止）。
// 只有主键或唯一约束冲突才算重放，其它数据库故障原样返回。
func ConsumeWalletConsent(tx *gorm.DB, consent *WalletConsent, walletAmount int, requestID string, now time.Time) (bool, error) {
	if consent == nil || consent.consentID == "" {
		return false, ErrWalletConsentInvalid
	}
	if walletAmount <= 0 {
		return false, nil
	}
	if tx == nil || tx.Statement == nil {
		return false, ErrWalletConsentTxRequired
	}
	if _, ok := tx.Statement.ConnPool.(gorm.TxCommitter); !ok {
		return false, ErrWalletConsentTxRequired
	}
	if now.Unix() >= consent.expiresAt {
		return false, ErrWalletConsentExpired
	}
	if !walletConsentTextValid(requestID, walletConsentRequestMaxLen) {
		return false, ErrWalletConsentInvalid
	}
	if int64(walletAmount) > consent.maxWalletAmount {
		return false, ErrWalletConsentLimitExceeded
	}
	row := WischoicerWalletConsent{
		ConsentID:    consent.consentID,
		ProductCode:  consent.productCode,
		UserID:       int(consent.accountID),
		WalletAmount: int64(walletAmount),
		RequestID:    requestID,
		ConsumedAt:   now.Unix(),
	}
	if err := tx.Create(&row).Error; err != nil {
		if isWalletConsentReplay(err) {
			return false, ErrWalletConsentReplayed
		}
		return false, err
	}
	common.SysLog(common.LogText("wischoicer wallet consent consumed: consent_id=%s product_code=%s user_id=%d wallet_amount=%d request_id=%s",
		row.ConsentID, row.ProductCode, row.UserID, row.WalletAmount, row.RequestID))
	return true, nil
}

// isWalletConsentReplay 只认三种数据库的主键 / 唯一约束冲突：按驱动错误类型判断，不看错误文本，
// 也不把死锁、锁等待超时、连接中断等故障当成重放。生产连接把驱动错误包进 *databaseError，
// errors.As 与 errors.Is 会沿 Unwrap 取到被包装的原因。
func isWalletConsentReplay(err error) bool {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		return mysqlErr.Number == mysqlDuplicateEntry
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code == postgresUniqueViolation
	}
	var sqliteErr *sqlitedriver.Error
	if errors.As(err, &sqliteErr) {
		code := sqliteErr.Code()
		return code == sqliteConstraintPrimaryKey || code == sqliteConstraintUnique
	}
	return errors.Is(err, gorm.ErrDuplicatedKey)
}
