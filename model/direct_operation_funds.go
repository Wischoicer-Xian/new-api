package model

import (
	"database/sql"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
)

type directOperationAccount struct {
	identity WischoicerIdentity
	user     User
	token    Token
}

// 先锁身份，和撤销入口串行化。资金行沿用钱包、令牌、订阅的锁顺序。
func lockDirectOperationAccount(tx *gorm.DB, op *DirectOperation) (directOperationAccount, error) {
	var a directOperationAccount
	if tx == nil || op == nil || op.UserID <= 0 || op.TokenID <= 0 {
		return a, ErrDirectOperationInvalid
	}
	if err := lockForUpdate(tx).Where("user_id = ?", op.UserID).Take(&a.identity).Error; err != nil {
		return a, directOperationOwnershipError(err)
	}
	if !a.identity.UsesDirectQuota() ||
		op.SystemTokenID != 0 && op.SystemTokenID != a.identity.TokenID || op.CloudID != "" && op.CloudID != a.identity.CloudID {
		return a, ErrDirectOperationInvalid
	}
	if err := lockForUpdate(tx).Select("id", "quota", "status").Take(&a.user, "id = ?", op.UserID).Error; err != nil {
		return a, directOperationOwnershipError(err)
	}
	if err := lockForUpdate(tx.Unscoped()).Select("id", "user_id", "status", "expired_time", "deleted_at",
		"remain_quota", "used_quota", "unlimited_quota", "strict_quota_cap", "model_limits_enabled", "model_limits").
		Take(&a.token, "id = ? AND user_id = ?", op.TokenID, op.UserID).Error; err != nil {
		return a, directOperationOwnershipError(err)
	}
	return a, nil
}

func directOperationOwnershipError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrDirectOperationInvalid
	}
	return err
}

func (a *directOperationAccount) authorize(model string, now int64) error {
	token := a.token
	if a.identity.RevokedAt != 0 || a.user.Status != common.UserStatusEnabled || token.DeletedAt.Valid ||
		token.Status != common.TokenStatusEnabled || token.ExpiredTime != -1 && token.ExpiredTime < now || token.StrictQuotaCap {
		return ErrDirectOperationInvalid
	}
	if token.ModelLimitsEnabled {
		limits := token.GetModelLimitsMap()
		if !limits[model] && !limits[ratio_setting.FormatMatchingModelName(model)] && !limits[ratio_setting.RoutingMatchModelName(model)] {
			return ErrDirectOperationInvalid
		}
	}
	return nil
}

func (a *directOperationAccount) checkTokenReserve(amount int) error {
	if !a.token.UnlimitedQuota && a.token.RemainQuota < amount {
		return ErrDirectOperationToken
	}
	return nil
}

// DirectWalletTrusted 只决定是否免预扣。钱包仍须覆盖估价，未知令牌不能推定为不限额。
func DirectWalletTrusted(wallet int, token *Token, threshold float64) bool {
	return token != nil && threshold > 0 && float64(wallet) > threshold &&
		(token.UnlimitedQuota || float64(token.RemainQuota) > threshold)
}

// reserveOperationFunds 只改资金及令牌余额。操作记录由调用方在同一事务中写入。
func reserveOperationFunds(tx *gorm.DB, op *DirectOperation, amount int, preference string, trustThreshold float64) error {
	if amount < 0 || amount > common.MaxQuota {
		return ErrDirectOperationInvalid
	}
	a, err := lockDirectOperationAccount(tx, op)
	if err != nil {
		return err
	}
	now, err := asrNow(tx)
	if err != nil {
		return err
	}
	if err := a.authorize(op.Model, now/1000); err != nil {
		return err
	}
	if err := a.checkTokenReserve(1); err != nil {
		return err
	}

	pref := common.NormalizeBillingPreference(preference)
	walletAvailable := a.user.Quota > 0 && a.user.Quota >= amount
	useWallet := pref == "wallet_only" || pref == "wallet_first" && walletAvailable
	var sub *UserSubscription
	reserved := amount
	if !useWallet {
		// 零估价仍要选中有余额的资金来源，但仅在产生实际用量后计费。
		var walletOverflow bool
		sub, walletOverflow, err = a.selectSubscription(tx, pref, max(amount, 1), now/1000)
		if err != nil {
			return err
		}
		if sub == nil {
			if pref != "subscription_first" || !walletOverflow {
				return ErrDirectOperationFunds
			}
			useWallet = true
		}
	}

	next := *op
	next.SystemTokenID = a.identity.TokenID
	next.CloudID = a.identity.CloudID
	next.Unlimited = a.token.UnlimitedQuota
	next.Trusted = false
	if useWallet {
		if !walletAvailable {
			return ErrDirectOperationFunds
		}
		next.Funding, next.SubscriptionID, next.Period = "wallet", 0, 0
		// 阈值和余额使用主库锁定值比较，钱包必须先能覆盖初始估算。
		if DirectWalletTrusted(a.user.Quota, &a.token, trustThreshold) {
			reserved = 0
			next.Trusted = true
		}
		if err := a.checkTokenReserve(reserved); err != nil {
			return err
		}
	} else {
		next.Funding, next.SubscriptionID, next.Period = "subscription", sub.Id, sub.LastResetTime
	}

	if err := a.applyFunds(tx, sub, reserved, reserved, false); err != nil {
		return err
	}
	next.setReservedFunds(reserved, sub)
	*op = next
	return nil
}

// 资金与令牌都扣款成功后，直接取本次锁定订阅的扣后快照。钱包不带订阅数据。
func (op *DirectOperation) setReservedFunds(amount int, sub *UserSubscription) {
	op.Reserved = amount
	if sub == nil {
		op.SubscriptionTotal, op.SubscriptionUsed = 0, 0
		return
	}
	op.SubscriptionTotal, op.SubscriptionUsed = sub.AmountTotal, sub.AmountUsed
}

func (a *directOperationAccount) selectSubscription(tx *gorm.DB, preference string, amount int, now int64) (*UserSubscription, bool, error) {
	var subs []UserSubscription
	if err := lockForUpdate(tx).Where("user_id = ? AND status = ? AND start_time <= ? AND end_time > ?", a.user.Id, "active", now, now).
		Order("end_time ASC, id ASC").Find(&subs).Error; err != nil {
		return nil, false, err
	}
	if len(subs) > 0 || preference != "subscription_first" {
		// 保留现行优先级。不能因令牌本身额度不足而改用钱包。
		if err := a.checkTokenReserve(amount); err != nil {
			return nil, false, err
		}
	}
	if len(subs) == 0 {
		return nil, true, nil
	}
	allowWallet := true
	lockedAt, err := asrNow(tx)
	if err != nil {
		return nil, false, err
	}
	now = lockedAt / 1000
	// 等待订阅行锁期间令牌可能到期。
	if a.token.ExpiredTime != -1 && a.token.ExpiredTime < now {
		return nil, false, ErrDirectOperationInvalid
	}
	for i := range subs {
		sub := &subs[i]
		if sub.EndTime <= now {
			continue
		}
		allowWallet = allowWallet && sub.AllowWalletOverflow
		var plan SubscriptionPlan
		// 直接读取同一事务的套餐，避免在主库行锁期间访问套餐缓存。
		if err := tx.Take(&plan, "id = ?", sub.PlanId).Error; err != nil {
			return nil, false, err
		}
		if err := maybeResetUserSubscriptionWithPlanTx(tx, sub, &plan, now); err != nil {
			return nil, false, err
		}
		if err := validateDirectOperationPeriod(sub, sub.LastResetTime, now); err != nil {
			return nil, false, err
		}
		if subscriptionOperationAllowance(sub) >= int64(amount) {
			return sub, allowWallet, nil
		}
	}
	return nil, allowWallet, nil
}

func subscriptionOperationAllowance(sub *UserSubscription) int64 {
	limit := sub.AmountTotal
	if limit <= 0 {
		limit = math.MaxInt64
	}
	return max(limit-max(sub.AmountUsed, 0), 0)
}

// GetDirectSubscriptionsForQuote 按实际预扣顺序只读推算订阅余额，首张足额即止。
// 全部不足时保留所有候选，供报价判断钱包回退资格。
func GetDirectSubscriptionsForQuote(userID, required int) ([]SubscriptionSummary, error) {
	nowMS, err := asrNow(DB)
	if err != nil {
		return nil, err
	}
	now := nowMS / 1000
	rows, err := DB.Table(DB.NamingStrategy.TableName("UserSubscription")+" AS s").
		Select("s.*, p.id AS reset_plan_id, p.quota_reset_period, p.quota_reset_custom_seconds").
		Joins("LEFT JOIN "+DB.NamingStrategy.TableName("SubscriptionPlan")+" AS p ON p.id = s.plan_id").
		Where("s.user_id = ? AND s.status = ? AND s.start_time <= ? AND s.end_time > ?", userID, "active", now, now).
		Order("s.end_time ASC, s.id ASC").Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	need := int64(max(required, 1))
	var subs []SubscriptionSummary
	for rows.Next() {
		var row struct {
			UserSubscription
			ResetPlanID             int
			QuotaResetPeriod        string
			QuotaResetCustomSeconds int64
		}
		if err := DB.ScanRows(rows, &row); err != nil {
			return nil, err
		}
		if row.ResetPlanID == 0 {
			return nil, ErrDirectOperationInvalid
		}
		sub := &row.UserSubscription
		// 与 maybeResetUserSubscriptionWithPlanTx 共用周期边界。报价只需判断是否已跨过
		// 第一个边界，即使跨了多期，当前可用额也只恢复一次。
		if sub.NextResetTime <= now {
			base := sub.LastResetTime
			if base <= 0 {
				base = sub.StartTime
			}
			plan := SubscriptionPlan{QuotaResetPeriod: row.QuotaResetPeriod, QuotaResetCustomSeconds: row.QuotaResetCustomSeconds}
			next := calcNextResetTime(time.Unix(base, 0), &plan, sub.EndTime)
			if next > 0 && next <= now {
				sub.AmountUsed = 0
			} else if sub.NextResetTime > 0 {
				return nil, ErrDirectOperationInvalid
			}
		}
		subs = append(subs, SubscriptionSummary{Subscription: sub})
		if subscriptionOperationAllowance(sub) >= need {
			break
		}
	}
	return subs, rows.Err()
}

func lockDirectOperationSubscription(tx *gorm.DB, op *DirectOperation) (*UserSubscription, error) {
	if op.SystemTokenID <= 0 || op.CloudID == "" || op.Reserved < 0 || op.Reserved > common.MaxQuota {
		return nil, ErrDirectOperationInvalid
	}
	switch op.Funding {
	case "wallet":
		if op.SubscriptionID != 0 || op.Period != 0 {
			return nil, ErrDirectOperationInvalid
		}
		return nil, nil
	case "subscription":
		if op.SubscriptionID <= 0 || op.Period < 0 {
			return nil, ErrDirectOperationInvalid
		}
		var sub UserSubscription
		if err := lockForUpdate(tx).Take(&sub, "id = ? AND user_id = ?", op.SubscriptionID, op.UserID).Error; err != nil {
			return nil, directOperationOwnershipError(err)
		}
		return &sub, nil
	default:
		return nil, ErrDirectOperationInvalid
	}
}

func validateDirectOperationPeriod(sub *UserSubscription, period, now int64) error {
	if sub != nil && (sub.LastResetTime != period || sub.Status != "active" || sub.StartTime > now || sub.EndTime <= now ||
		sub.NextResetTime > 0 && sub.NextResetTime <= now) {
		return ErrDirectOperationInvalid
	}
	return nil
}

// validateOperationFunds 复核已预扣的归属和有效期。已占满的余额不需要再覆盖同一笔消费。
func validateOperationFunds(tx *gorm.DB, op *DirectOperation) error {
	a, err := lockDirectOperationAccount(tx, op)
	if err != nil {
		return err
	}
	sub, err := lockDirectOperationSubscription(tx, op)
	if err != nil {
		return err
	}
	if err := a.validateReservation(tx, op, sub); err != nil {
		return err
	}
	if op.Reserved > 0 {
		return nil
	}
	// 零估价和高余额免预扣都没有占款。沿用本事务锁定的原资金及令牌，
	// 只复核仍有可用额，不重新选款、追加预扣或要求免预扣余额再次覆盖估价。
	if err := a.checkTokenReserve(1); err != nil {
		return err
	}
	if sub == nil && a.user.Quota <= 0 || sub != nil && subscriptionOperationAllowance(sub) == 0 {
		return ErrDirectOperationFunds
	}
	return nil
}

func (a *directOperationAccount) validateReservation(tx *gorm.DB, op *DirectOperation, sub *UserSubscription) error {
	now, err := asrNow(tx)
	if err != nil {
		return err
	}
	if err := a.authorize(op.Model, now/1000); err != nil {
		return err
	}
	if a.token.UnlimitedQuota != op.Unlimited {
		return ErrDirectOperationInvalid
	}
	return validateDirectOperationPeriod(sub, op.Period, now/1000)
}

// changeOperationFunds 只处理差额。调用方持有原操作记录的锁并负责状态推进。
func changeOperationFunds(tx *gorm.DB, op *DirectOperation, target int, final bool) error {
	if target < 0 || target > common.MaxQuota {
		return ErrDirectOperationInvalid
	}
	a, err := lockDirectOperationAccount(tx, op)
	if err != nil {
		return err
	}
	sub, err := lockDirectOperationSubscription(tx, op)
	if err != nil {
		return err
	}
	delta := target - op.Reserved
	fundingDelta := delta
	periodChanged := sub != nil && sub.LastResetTime != op.Period
	if !final {
		if err := a.validateReservation(tx, op, sub); err != nil {
			return err
		}
		if delta <= 0 {
			return nil
		}
		if err := a.checkTokenReserve(delta); err != nil {
			return err
		}
	} else if periodChanged {
		// 旧期预留是最后一次资金变动，不能向新一期补扣、退款或改走钱包。
		fundingDelta = 0
	} else if sub != nil {
		fundingDelta, err = directSubscriptionSettlementDelta(sub, delta)
		if err != nil {
			return err
		}
	}
	if err := a.applyFunds(tx, sub, fundingDelta, delta, final); err != nil {
		return err
	}
	if final {
		op.Charged = target
		op.Applied = op.Reserved + fundingDelta
		op.PeriodChanged = periodChanged
		// 未覆盖部分不再追扣。只有切期后未用的旧额度才属于失效释放。
		net := op.NetCharge()
		op.Uncovered = op.Charged - net
		op.ExpiredRelease = 0
		if periodChanged {
			op.ExpiredRelease = op.Applied - net
		}
	} else {
		op.setReservedFunds(target, sub)
	}
	return nil
}

// 同周期即使已到期也能按原单结清，令牌始终按完整计量调整。
func directSubscriptionSettlementDelta(sub *UserSubscription, delta int) (int, error) {
	// 与普通订阅结算一致，补扣以剩余额度为限，退款最多退到本期用量为零。
	actual := min(max(int64(delta), -max(sub.AmountUsed, 0)), subscriptionOperationAllowance(sub))
	if actual == int64(delta) {
		return delta, nil
	}
	// 只有实际变动小于请求差额时才转换，绝对值严格小于单请求上界。
	return common.QuotaFromFloatStrict(float64(actual))
}

// 钱包允许结算欠额。订阅资金封顶不影响普通令牌的完整计量。
func (a *directOperationAccount) applyFunds(tx *gorm.DB, sub *UserSubscription, fundingDelta, tokenDelta int, final bool) error {
	if tokenDelta == 0 {
		return nil
	}
	d := int64(tokenDelta)
	remain, used := int64(a.token.RemainQuota), int64(a.token.UsedQuota)
	if d > 0 && (remain < math.MinInt64+d || used > math.MaxInt64-d) ||
		d < 0 && (remain > math.MaxInt64+d || used < math.MinInt64-d) {
		return ErrWischoicerQuotaOverflow
	}

	switch {
	case sub != nil:
		if !final && subscriptionOperationAllowance(sub) < int64(fundingDelta) {
			return ErrDirectOperationFunds
		}
		if fundingDelta != 0 {
			if err := postConsumeUserSubscriptionDeltaTx(tx, sub, int64(fundingDelta)); err != nil {
				return err
			}
		}
	case fundingDelta > 0 && !final:
		ok, err := reserveUserQuotaDB(tx, a.user.Id, fundingDelta)
		if err != nil {
			return err
		}
		if !ok {
			return ErrDirectOperationFunds
		}
	case fundingDelta > 0:
		if int64(a.user.Quota) < math.MinInt64+int64(fundingDelta) {
			return ErrWischoicerQuotaOverflow
		}
		if err := applyUserQuotaDelta(tx, a.user.Id, -fundingDelta); err != nil {
			return err
		}
	default:
		// 按原退款路径保护已受理充值容量，软上限拒绝时仍守存储硬界。
		err := CreditUserQuotaTx(nil, tx, a.user.Id, -fundingDelta)
		if errors.Is(err, ErrWischoicerQuotaCapacityExceeded) {
			err = refundUserQuotaDirectWithStorageCapTx(tx, a.user.Id, -fundingDelta)
		}
		if err != nil {
			return err
		}
	}
	return applyTokenQuotaDelta(tx.Unscoped().Where("user_id = ?", a.user.Id), a.token.Id, -tokenDelta)
}

func subscriptionResetTransactionOptions() []*sql.TxOptions {
	if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		// 套餐查询可能先于订阅行锁。锁定订阅后读取当时已提交的操作，避免反向取操作锁。
		return []*sql.TxOptions{{Isolation: sql.LevelReadCommitted}}
	}
	return nil
}

// 调用者已锁定订阅。只拦截会清空用量但保留同一周期编号的手工重置。
func checkDirectOperationsBeforeSubscriptionReset(tx *gorm.DB, subs []UserSubscription, plan *SubscriptionPlan, now int64, advanceResetTime bool) error {
	samePeriod := make(map[int64][]int)
	for _, sub := range subs {
		if advanceResetTime {
			period := int64(0)
			if calcNextResetTime(time.Unix(now, 0), plan, sub.EndTime) > 0 {
				period = now
			}
			if period != sub.LastResetTime {
				continue
			}
		}
		samePeriod[sub.LastResetTime] = append(samePeriod[sub.LastResetTime], sub.Id)
	}
	if len(samePeriod) == 0 {
		return nil
	}
	// 旧测试可能只建订阅表。先查目录，避免 PostgreSQL 因缺表而中止事务。
	tables, err := tx.Migrator().GetTables()
	if err != nil {
		return err
	}
	if !slices.Contains(tables, tx.NamingStrategy.TableName("DirectOperation")) {
		return nil
	}
	states := []string{DirectReserved, DirectSending, DirectReview, DirectSettling}
	for period, ids := range samePeriod {
		for batch := range slices.Chunk(ids, 500) {
			// 手工重置在读已提交下先锁订阅。外层结算可以先锁操作，双方不反向等待。
			q := tx.Select("id").Where("subscription_id IN ? AND period = ? AND state IN ?", batch, period, states)
			var op DirectOperation
			r := q.Limit(1).Find(&op)
			if r.Error != nil {
				return r.Error
			}
			if r.RowsAffected != 0 {
				return ErrDirectOperationInvalid
			}
		}
	}
	return nil
}
