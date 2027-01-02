package model

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	QuotaWriteInherit      = "inherit"
	QuotaWriteDirect       = "direct"
	directQuotaProductsEnv = "WISCHOICER_DIRECT_QUOTA_PRODUCT_CODES"
)

var errQuotaWriteMode = errors.New("quota account ownership or write mode unavailable")

// 开户名单只决定新映射。已有映射由同一主库中的不可变记录决定，
// 绝不能用运行时名单、转写开关、模型、展示分组或请求中的归因标签反推。
var quotaProductCode = regexp.MustCompile("^[a-z0-9]{1,6}$")

func directQuotaProduct(code string) bool {
	return code != "ws" && code != "entws" && quotaProductCode.MatchString(code)
}

func parseDirectQuotaProducts(raw string) (map[string]struct{}, error) {
	products := make(map[string]struct{})
	if raw == "" {
		return products, nil
	}
	for code := range strings.SplitSeq(raw, ",") {
		if !directQuotaProduct(code) {
			return nil, errQuotaWriteMode
		}
		if _, exists := products[code]; exists {
			return nil, errQuotaWriteMode
		}
		products[code] = struct{}{}
	}
	return products, nil
}

func newQuotaWriteMode(cloudID string) (string, error) {
	if !ValidCloudID(cloudID) {
		return "", ErrInvalidIdentity
	}
	product, ok := strings.CutPrefix(cloudID, "p:")
	if !ok {
		return QuotaWriteInherit, nil
	}
	code, _, _ := strings.Cut(product, ":")
	raw := os.Getenv(directQuotaProductsEnv)
	products, err := parseDirectQuotaProducts(raw)
	if err != nil {
		// 错误配置不影响未列出的产品，也不能把意图启用的账户按默认模式开出。
		for part := range strings.SplitSeq(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(part), code) {
				return "", err
			}
		}
	}
	if _, selected := products[code]; selected {
		return QuotaWriteDirect, nil
	}
	return QuotaWriteInherit, nil
}

// UsesDirectQuota 仅判断资金写入方式。账号是否允许新消费仍由各入口独立核验，
// 撤销权限不能把已发生消费的退款或收尾重新放进批量队列。
func (id WischoicerIdentity) UsesDirectQuota() bool {
	product, ok := strings.CutPrefix(id.CloudID, "p:")
	code, _, _ := strings.Cut(product, ":")
	return ok && id.QuotaWriteMode == QuotaWriteDirect && id.UserID > 0 && id.TokenID > 0 &&
		ValidCloudID(id.CloudID) && directQuotaProduct(code)
}

// quotaOwner 是归属核实的唯一结果对象，契约如下（wischoicer-workspace #360）：
//   - 入口：包外只经 DirectQuotaForBilling（新支出准入：即时且未撤销）与 TaskUsesDirectQuota
//     （任务收尾的写账方式，撤销后原单仍归即时），不暴露归属表结构。
//   - 贯穿：单个资金操作只核实一次，结果随 quotaOwner 传给各步骤；需要事务内复验的步骤用
//     activeQuotaScope 把复验并进同一条 SQL。跨请求、后台恢复任务不共享单次结论。
//   - 不变：行锁顺序、缓存代次、ErrSettlementCommitUnknown 的禁止重放、报价字段与 fail-closed
//     （映射损坏、名单冲突、归属变更、撤销一律拒绝，不按继承账户回落）不得随收敛改动。
//
// 只复用同一主库已经核实的不可变归属。开户和映射同时提交，已有用户
// 不会原地改为其他产品账户。未查到实际用户或令牌、查询失败、事务内
// 未提交的结果均不入缓存。固定槽位冲突仅导致重新查询。
type quotaOwner struct {
	db              *gorm.DB
	userID, tokenID int
	direct          bool
	cloudID         string
	systemTokenID   int
}

var (
	quotaUsers  [4096]atomic.Pointer[quotaOwner]
	quotaTokens [4096]atomic.Pointer[quotaOwner]
)

// directQuotaForAccount 不缓存凭证、余额和授权状态。已软删的令牌仍可
// 核对原单，子令牌的资金归属以主库里的用户编号为准。
func directQuotaForAccount(db *gorm.DB, userID, tokenID int) (bool, error) {
	owner, err := resolveQuotaOwner(db, userID, tokenID)
	return owner.direct, err
}

func resolveQuotaOwner(db *gorm.DB, userID, tokenID int) (quotaOwner, error) {
	return lookupQuotaOwner(db, userID, tokenID, false)
}

// changeWalletQuota 是钱包余额「加/减」共用的统一入口：先核实一次归属，
// 之后把已核实的 quotaOwner 贯穿到即时主库写入或继承批量队列，不再重复查归属。
// delta 与余额变化同号；credit=true 走容量守卫（即原 db=true），仅即时账户加额使用。
func (owner quotaOwner) changeWalletQuota(delta int, credit, db bool) error {
	if owner.userID <= 0 {
		return errQuotaWriteMode
	}
	if owner.direct {
		if delta == 0 {
			return nil
		}
		counter := captureDirectQuotaCache(owner.userID, nil)
		err := settlementTransaction(func(tx *gorm.DB) error {
			if credit {
				return CreditUserQuotaTx(nil, tx, owner.userID, delta)
			}
			if delta > 0 {
				return increaseUserQuota(tx, owner.userID, delta)
			}
			return applyUserQuotaDelta(tx, owner.userID, delta)
		})
		counter.finish(int64(delta), err)
		return err
	}
	if !db && common.BatchUpdateEnabled {
		if err := owner.enqueueQuota(delta, 0); err != nil {
			return err
		}
		if cacheErr := cacheIncrUserQuota(owner.userID, int64(delta)); cacheErr != nil {
			common.SysLog(common.LogText("failed to sync wallet quota cache: %s", cacheErr.Error()))
		}
		return nil
	}
	if delta > 0 {
		if credit {
			if err := CreditUserQuota(owner.userID, delta); err != nil {
				return err
			}
		} else if err := increaseUserQuota(DB, owner.userID, delta); err != nil {
			return err
		}
		if cacheErr := cacheIncrUserQuota(owner.userID, int64(delta)); cacheErr != nil {
			common.SysLog(common.LogText("failed to increase user quota cache: %s", cacheErr.Error()))
		}
		return nil
	}
	if err := decreaseUserQuota(owner.userID, -delta); err != nil {
		return err
	}
	if cacheErr := cacheDecrUserQuota(owner.userID, int64(-delta)); cacheErr != nil {
		common.SysLog(common.LogText("failed to decrease user quota: %s", cacheErr.Error()))
	}
	return nil
}

// 只有随后会在同一条 SQL 内再次核对账户的操作才能用缓存定位目标。
// 其他资金操作（包括无 HTTP 上下文的收尾）仍按主库核实直接账户。
func lookupQuotaOwner(db *gorm.DB, userID, tokenID int, guardedSQL bool) (quotaOwner, error) {
	if db == nil || userID < 0 || tokenID < 0 || (userID == 0 && tokenID == 0) {
		return quotaOwner{}, errQuotaWriteMode
	}
	slot := &quotaUsers[userID%len(quotaUsers)]
	if tokenID > 0 {
		slot = &quotaTokens[tokenID%len(quotaTokens)]
	}
	known := slot.Load()
	if known != nil && known.db == db && known.tokenID == tokenID && (tokenID != 0 || known.userID == userID) {
		owner := known
		if userID > 0 && owner.userID != userID {
			return quotaOwner{}, errQuotaWriteMode
		}
		if !owner.direct || guardedSQL {
			return *owner, nil
		}
	} else {
		known = nil
	}
	var row struct {
		WischoicerIdentity
		OwnerID int
	}
	query := db.Table(db.NamingStrategy.TableName("User")+" AS u").Select("u.id AS owner_id, w.user_id, w.cloud_id, w.token_id, w.quota_write_mode").
		Joins("LEFT JOIN "+db.NamingStrategy.TableName("WischoicerIdentity")+" AS w ON w.user_id = u.id").Where("u.id = ?", userID)
	if tokenID > 0 {
		query = db.Table(db.NamingStrategy.TableName("Token")+" AS t").Select("t.user_id AS owner_id, w.user_id, w.cloud_id, w.token_id, w.quota_write_mode").
			Joins("LEFT JOIN "+db.NamingStrategy.TableName("WischoicerIdentity")+" AS w ON w.user_id = t.user_id").Where("t.id = ?", tokenID)
	}
	r := query.Scan(&row)
	if r.Error != nil {
		return quotaOwner{}, r.Error
	}
	if r.RowsAffected != 1 || row.OwnerID <= 0 || (userID > 0 && userID != row.OwnerID) {
		return quotaOwner{}, errQuotaWriteMode
	}
	direct := row.UsesDirectQuota()
	if row.UserID != 0 && row.QuotaWriteMode != QuotaWriteInherit && !direct {
		return quotaOwner{}, errQuotaWriteMode
	}
	// 无映射和继承映射都可能来自即时账户的映射损坏。只有独立开户记录或
	// 已有原单能阻止回退。普通账户也可以有隐藏令牌，不能据此推断归属。
	if !direct {
		var blocked bool
		account := db.Model(&DirectQuotaAccount{}).Select("1").Where("user_id=?", row.OwnerID)
		operation := db.Table(db.NamingStrategy.TableName("DirectOperation")).Select("1").Where("user_id=?", row.OwnerID)
		stream := db.Table(db.NamingStrategy.TableName("RealtimeAsrGroup")).Select("1").Where("owner_id=?", row.OwnerID)
		if err := db.Raw("SELECT EXISTS (?) OR EXISTS (?) OR EXISTS (?)", account, operation, stream).Scan(&blocked).Error; err != nil {
			return quotaOwner{}, err
		}
		if blocked {
			return quotaOwner{}, errQuotaWriteMode
		}
	}
	owner := quotaOwner{db: db, userID: row.OwnerID, tokenID: tokenID, direct: direct}
	if direct {
		owner.cloudID = row.CloudID
		owner.systemTokenID = row.TokenID
	}
	if known != nil && *known != owner {
		return quotaOwner{}, errQuotaWriteMode
	}
	if known == nil && db == DB && db.Statement.ConnPool == db.Config.ConnPool {
		slot.Store(&owner)
	}
	return owner, nil
}

// 直接账户的余额读取、额度检查和扣减与归属检查合并。直接标记、
// 账户、系统令牌或撤销状态发生变化时不能按缓存决定开支。
func (owner quotaOwner) activeQuotaScope(db *gorm.DB) *gorm.DB {
	identity := db.Session(&gorm.Session{NewDB: true}).Table(db.NamingStrategy.TableName("WischoicerIdentity")).Select("1").
		Where("user_id = ? AND token_id = ? AND cloud_id = ? AND quota_write_mode = ? AND revoked_at = 0",
			owner.userID, owner.systemTokenID, owner.cloudID, QuotaWriteDirect)
	return db.Where("EXISTS (?)", identity)
}
