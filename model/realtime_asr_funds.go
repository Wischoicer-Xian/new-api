package model

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

type asrFunding struct {
	id                       int // 0 为永久钱包
	period, until, available int64
}
type asrAccount struct {
	user                    User
	token                   Token
	walletDelta, tokenDelta int64 // 正数减少可用额度，负数释放
	userGen                 *string
	tokenGen                string
}

func (a *asrAccount) lock(tx *gorm.DB, c ASRConfig) error {
	if err := lockForUpdate(tx.Unscoped()).Select("id", "status", "group", "quota", "setting", "deleted_at").First(&a.user, c.OwnerID).Error; err != nil {
		return err
	}
	if err := lockForUpdate(tx.Unscoped()).Where("id=? AND user_id=?", c.TokenID, c.OwnerID).First(&a.token).Error; err != nil {
		return err
	}
	return nil
}

// 新许可按托管账户、令牌、订阅共同约束。授权失效后仍允许按原路径释放。
func (a *asrAccount) sources(tx *gorm.DB, c ASRConfig, now int64) ([]asrFunding, error) {
	u, t := a.user, a.token
	if u.DeletedAt.Valid || u.Status != common.UserStatusEnabled || u.Group != c.Group ||
		t.DeletedAt.Valid || t.Status != common.TokenStatusEnabled && t.Status != common.TokenStatusExhausted ||
		t.StrictQuotaCap || t.ExpiredTime != -1 && t.ExpiredTime <= now/1000 ||
		t.Group != "" && t.Group != c.Group || t.ModelLimitsEnabled && !t.GetModelLimitsMap()[c.Model] {
		return nil, ErrASRRevoked
	}
	var ident WischoicerIdentity
	if err := tx.Where("user_id=? AND token_id=? AND revoked_at=0", u.Id, t.Id).Take(&ident).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrASRRevoked
		}
		return nil, err
	}
	if !ValidCloudID(ident.CloudID) || !strings.HasPrefix(ident.CloudID, "p:"+c.ProductCode+":") || ident.UserGroup != c.Group {
		return nil, ErrASRRevoked
	}
	var active int64
	if err := tx.Model(&Channel{}).Where("id=? AND status=?", c.ChannelID, common.ChannelStatusEnabled).Count(&active).Error; err != nil {
		return nil, err
	}
	if active != 1 {
		return nil, ErrASRRevoked
	}
	var subs []UserSubscription
	if err := lockForUpdate(tx).Where("user_id=? AND status=? AND start_time<=? AND end_time>?", u.Id, "active", now/1000, now/1000).Order("end_time,id").Find(&subs).Error; err != nil {
		return nil, err
	}
	pref := common.NormalizeBillingPreference(u.GetSetting().BillingPreference)
	wallet := asrFunding{available: max(0, int64(u.Quota)), until: math.MaxInt64}
	if pref == "wallet_only" {
		return []asrFunding{wallet}, nil
	}
	var funds []asrFunding
	overflow := pref != "subscription_only"
	for _, p := range subs {
		// 限试点产品按期发放的固定额度，自动重置计划不能挪用上一期预占。
		if p.AmountTotal <= 0 || p.AmountUsed < 0 || p.NextResetTime != 0 || p.EndTime > math.MaxInt64/1000 {
			return nil, ErrASRUnavailable
		}
		if !p.AllowWalletOverflow {
			overflow = false
		}
		funds = append(funds, asrFunding{p.Id, p.LastResetTime, p.EndTime * 1000, max(0, p.AmountTotal-p.AmountUsed)})
	}
	if pref == "wallet_first" {
		return append([]asrFunding{wallet}, funds...), nil
	}
	if overflow {
		funds = append(funds, wallet)
	}
	return funds, nil
}

// 单个物理流的金额转换集中在 common，累计进位不逐帧重置。
func asrCost(n, rate, tail int64, hold bool) (int64, error) {
	if n < 0 || rate <= 0 || rate >= common.MaxQuota/5 || tail < 0 || tail >= asrHz {
		return 0, ErrASRInvalid
	}
	if n == 0 {
		return 0, nil
	}
	// 先用十进制计算，损坏的样本数也不能在额度检查前溢出。
	value := decimal.NewFromInt(n).Mul(decimal.NewFromInt(rate)).Add(decimal.NewFromInt(tail)).Div(decimal.NewFromInt(asrHz))
	if hold {
		value = value.Ceil()
	}
	q, clamp := common.QuotaFromDecimalChecked(value)
	if clamp != nil {
		return 0, clamp
	}
	result := int64(q)
	if tail >= asrHz/2 {
		result--
	}
	if result < 0 {
		return 0, ErrASRInvalid
	}
	return result, nil
}

func (a *asrAccount) apply(tx *gorm.DB, amounts map[int]int64, periods map[int]int64, now int64) error {
	for id, d := range amounts {
		if d == 0 {
			continue
		}
		if _, err := common.QuotaFromDecimalStrict(decimal.NewFromInt(d)); err != nil {
			return err
		}
		if id == 0 {
			q := tx.Unscoped().Model(&User{}).Where("id=?", a.user.Id)
			if d > 0 {
				q = q.Where("quota >= ?", d)
			} else {
				// 退回不能挤占已受理的充值容量。
				reserved, err := sumActiveReservedQuotaTx(tx, a.user.Id)
				if err != nil {
					return err
				}
				if int64(a.user.Quota) > common.MaxWalletQuota+d-int64(reserved) {
					return ErrASRUnavailable
				}
			}
			r := q.Update("quota", gorm.Expr("quota - ?", d))
			if r.Error != nil {
				return r.Error
			}
			if r.RowsAffected != 1 {
				return ErrASRUnavailable
			}
			a.walletDelta += d
		} else {
			q := tx.Model(&UserSubscription{}).Where("id=? AND user_id=? AND last_reset_time=?", id, a.user.Id, periods[id])
			if d > 0 {
				q = q.Where("status=? AND start_time<=? AND end_time>? AND amount_total-amount_used>=?", "active", now/1000, now/1000, d)
			} else {
				q = q.Where("amount_used >= ?", -d)
			}
			r := q.UpdateColumn("amount_used", gorm.Expr("amount_used + ?", d))
			if r.Error != nil {
				return r.Error
			}
			if r.RowsAffected != 1 {
				return ErrASRUnavailable
			}
		}
		a.tokenDelta += d
	}
	d := a.tokenDelta
	if d == 0 {
		return nil
	}
	if !a.token.UnlimitedQuota && d > 0 && int64(a.token.RemainQuota) < d {
		return ErrASRToken
	}
	if d < 0 && int64(a.token.UsedQuota) < -d {
		return ErrASRUnavailable
	}
	fields := map[string]any{"remain_quota": gorm.Expr("remain_quota - ?", d), "used_quota": gorm.Expr("used_quota + ?", d), "accessed_time": now / 1000}
	if d < 0 && a.token.Status == common.TokenStatusExhausted && !a.token.DeletedAt.Valid && (a.token.ExpiredTime == -1 || a.token.ExpiredTime > now/1000) && int64(a.token.RemainQuota) > d {
		fields["status"] = common.TokenStatusEnabled
	}
	r := tx.Unscoped().Model(&Token{}).Where("id=? AND user_id=?", a.token.Id, a.user.Id).Updates(fields)
	if r.Error != nil {
		return r.Error
	}
	if r.RowsAffected != 1 {
		return ErrASRUnavailable
	}
	if common.RedisEnabled {
		walletID := 0
		if a.walletDelta != 0 {
			walletID = a.user.Id
		}
		a.userGen, a.tokenGen = settlementCacheGenerations(walletID, &SettlementToken{ID: a.token.Id, Key: a.token.Key})
		if walletID != 0 && a.userGen == nil {
			return ErrASRUnavailable
		}
	}
	return nil
}

// 提交回执缺失时不能重放增量。只使发生变动的旧代计数或无代次的初始快照失效，
// 其他请求已从主库重新装载并使用的新代计数须保留。
const asrInvalidateGeneration = `
if redis.call('HEXISTS', KEYS[1], 'BatchQuota') == 1 then return 0 end
local current = redis.call('HGET', KEYS[1], 'QuotaGeneration')
if current and current ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1])
`

func (a *asrAccount) invalidateCache() {
	if !common.RedisEnabled || a.tokenDelta == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	invalidate := func(key, generation, kind string, id int) {
		if err := common.RDB.Eval(ctx, asrInvalidateGeneration, []string{key}, generation).Err(); err != nil {
			common.SysError(common.LogText("ASR quota cache invalidation failed: %s", quotaCacheObject(kind, id)))
		}
	}
	if a.userGen != nil {
		invalidate(getUserCacheKey(a.user.Id), *a.userGen, "wallet", a.user.Id)
	}
	invalidate(getTokenCacheKey(a.token.Key), a.tokenGen, "token", a.token.Id)
}

func (a *asrAccount) syncCache() error {
	if !common.RedisEnabled || a.tokenDelta == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	failed := false
	if a.userGen != nil {
		if err := common.RDB.Eval(ctx, settleWalletCacheScript, []string{getUserCacheKey(a.user.Id)}, -a.walletDelta, a.user.Id, userCacheSchemaVersion, *a.userGen).Err(); err != nil {
			common.SysError(common.LogText("ASR quota cache synchronization failed: %s", quotaCacheObject("wallet", a.user.Id)))
			failed = true
		}
	}
	if a.tokenGen != "" {
		if err := common.RDB.Eval(ctx, matchQuotaGeneration+tokenQuotaDeltaScript, []string{getTokenCacheKey(a.token.Key)}, -a.tokenDelta, a.token.Id, common.GetTimestamp(), a.tokenGen).Err(); err != nil {
			common.SysError(common.LogText("ASR quota cache synchronization failed: %s", quotaCacheObject("token", a.token.Id)))
			failed = true
		}
	}
	if failed {
		a.invalidateCache()
		return ErrASRUnavailable
	}
	return nil
}
