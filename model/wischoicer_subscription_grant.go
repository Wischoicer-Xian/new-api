package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	// WischoicerCreditGrantPlanTitle 是外部产品订阅积分发放共用的内部哨兵计划标题。
	// enabled=false 不对商店展示，reset=never，upgrade/downgrade_group 留空防止改写托管户分组。
	WischoicerCreditGrantPlanTitle = "__wischoicer_product_credit_grant__"
	wischoicerGrantPlanAnchorID    = 1

	WischoicerGrantStatusGranted = "GRANTED"
	WischoicerGrantStatusVoided  = "VOIDED"

	WischoicerGrantSubscriptionSource = "wischoicer_grant"
)

var (
	ErrWischoicerGrantNotFound        = errors.New("wischoicer subscription grant not found")
	ErrWischoicerGrantConflict        = errors.New("wischoicer subscription grant conflict")
	ErrWischoicerGrantInvalidArgument = errors.New("wischoicer subscription grant invalid argument")
	ErrWischoicerGrantInconsistent    = errors.New("wischoicer subscription grant inconsistent")
)

// WischoicerGrantPlanAnchor 通过固定主键（id=1）保证内部哨兵计划在三库下严格单例，
// 避免 SubscriptionPlan.title 无唯一索引时并发创建重复计划，也避免 MySQL 8 GORM 二次迁移单列 uniqueIndex 的 Error 1091。
type WischoicerGrantPlanAnchor struct {
	Id     int `json:"id" gorm:"primaryKey;autoIncrement:false"`
	PlanId int `json:"plan_id" gorm:"not null"`
}

func (WischoicerGrantPlanAnchor) TableName() string { return "wischoicer_grant_plan_anchors" }

// WischoicerSubscriptionGrant 记录外部产品经 C-TOC-002 发放的限时订阅积分幂等回执。
// UserSubscriptionId 使用普通索引避免 MySQL 8 二次 AutoMigrate 触发 Error 1091，唯一性由同事务复合唯一键保证。
type WischoicerSubscriptionGrant struct {
	Id                  int    `json:"id"`
	ProductCode         string `json:"product_code" gorm:"type:varchar(32);not null;uniqueIndex:uk_wis_sub_grant_key,priority:1"`
	GrantKey            string `json:"grant_key" gorm:"type:varchar(128);not null;uniqueIndex:uk_wis_sub_grant_key,priority:2"`
	CloudId             string `json:"cloud_id" gorm:"type:varchar(64);not null"`
	UserId              int    `json:"user_id" gorm:"not null;index:idx_wis_sub_grant_user"`
	UserSubscriptionId  int    `json:"user_subscription_id" gorm:"not null;index:idx_wis_sub_grant_sub_id"`
	AmountTotal         int64  `json:"amount_total" gorm:"type:bigint;not null"`
	StartTime           int64  `json:"start_time" gorm:"type:bigint;not null"`
	EndTime             int64  `json:"end_time" gorm:"type:bigint;not null"`
	AllowWalletOverflow bool   `json:"allow_wallet_overflow" gorm:"not null;default:true"`
	Status              string `json:"status" gorm:"type:varchar(16);not null"`
	Reason              string `json:"reason" gorm:"type:varchar(255);default:''"`
	CreatedAt           int64  `json:"created_at" gorm:"type:bigint;not null"`
	VoidedAt            int64  `json:"voided_at" gorm:"type:bigint;not null;default:0"`
	// TimelineVersion 是最近一次窗口调整所带的 user 时间轴版本；只接受更大的版本（workspace #332）。
	// 0 表示发放后从未调整过。
	TimelineVersion int64 `json:"timeline_version" gorm:"type:bigint;not null;default:0"`
}

func (WischoicerSubscriptionGrant) TableName() string { return "wischoicer_subscription_grants" }

type WischoicerSubscriptionGrantRequest struct {
	CloudId             string
	UserId              int
	ProductCode         string
	GrantKey            string
	AmountQuota         int64
	StartTime           int64
	EndTime             int64
	AllowWalletOverflow bool
	Reason              string
}

type WischoicerSubscriptionGrantView struct {
	ProductCode    string `json:"product_code"`
	GrantKey       string `json:"grant_key"`
	SubscriptionId int    `json:"subscription_id"`
	Status         string `json:"status"`
	Duplicate      bool   `json:"duplicate"`
	AlreadyVoided  bool   `json:"already_voided"`
	AmountTotal    int64  `json:"amount_total"`
	AmountUsed     int64  `json:"amount_used"`
	StartTime      int64  `json:"start_time"`
	EndTime        int64  `json:"end_time"`
	VoidedAt       int64  `json:"voided_at"`
	// 新增字段按 WAC-301 / WAC-503 用 camelCase；上面的 snake_case 是存量，已登记例外，只减不增。
	TimelineVersion int64 `json:"timelineVersion"`
}

type ManagedSubscriptionBucket struct {
	SubscriptionId      int    `json:"subscription_id"`
	GrantKey            string `json:"grant_key"`
	Total               int64  `json:"total"`
	Used                int64  `json:"used"`
	Remaining           int64  `json:"remaining"`
	StartTime           int64  `json:"start_time"`
	EndTime             int64  `json:"end_time"`
	AllowWalletOverflow bool   `json:"allow_wallet_overflow"`
}

type ManagedSubscriptionBalanceSnapshot struct {
	ActiveTotal       int64                       `json:"active_total"`
	ActiveUsed        int64                       `json:"active_used"`
	ActiveRemaining   int64                       `json:"active_remaining"`
	EarliestExpiresAt int64                       `json:"earliest_expires_at"`
	Buckets           []ManagedSubscriptionBucket `json:"buckets"`
}

// SafeAddInt64 执行带溢出检测的 int64 非负/常规加法。
func SafeAddInt64(a, b int64) (int64, bool) {
	if b > 0 && a > math.MaxInt64-b {
		return 0, false
	}
	if b < 0 && a < math.MinInt64-b {
		return 0, false
	}
	return a + b, true
}

func validateSentinelPlan(plan *SubscriptionPlan) error {
	if plan == nil {
		return fmt.Errorf("%w: sentinel plan missing", ErrWischoicerGrantInconsistent)
	}
	if plan.Title != WischoicerCreditGrantPlanTitle ||
		plan.Enabled ||
		plan.QuotaResetPeriod != SubscriptionResetNever ||
		plan.DurationUnit != SubscriptionDurationCustom ||
		plan.CustomSeconds != 86400 ||
		(plan.AllowBalancePay == nil || *plan.AllowBalancePay) ||
		(plan.AllowWalletOverflow == nil || !*plan.AllowWalletOverflow) ||
		plan.UpgradeGroup != "" ||
		plan.DowngradeGroup != "" {
		return fmt.Errorf("%w: sentinel plan attributes corrupted", ErrWischoicerGrantInconsistent)
	}
	return nil
}

func ensureWischoicerGrantPlanTx(tx *gorm.DB) (*SubscriptionPlan, error) {
	var anchor WischoicerGrantPlanAnchor
	err := tx.Where("id = ?", wischoicerGrantPlanAnchorID).First(&anchor).Error
	if err == nil {
		var plan SubscriptionPlan
		if qerr := tx.Where("id = ?", anchor.PlanId).First(&plan).Error; qerr != nil {
			if errors.Is(qerr, gorm.ErrRecordNotFound) {
				return nil, ErrWischoicerGrantInconsistent
			}
			return nil, qerr
		}
		if verr := validateSentinelPlan(&plan); verr != nil {
			return nil, verr
		}
		return &plan, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}

	// 兼容旧数据：若已存在同标题哨兵计划则先校验再绑定锚点，避免重复插入。
	var plan SubscriptionPlan
	qerr := tx.Where("title = ?", WischoicerCreditGrantPlanTitle).Order("id asc").First(&plan).Error
	if errors.Is(qerr, gorm.ErrRecordNotFound) {
		allowOverflow := true
		allowBalance := false
		plan = SubscriptionPlan{
			Title:               WischoicerCreditGrantPlanTitle,
			Subtitle:            "Internal sentinel plan for Wischoicer product credit grants",
			DurationUnit:        SubscriptionDurationCustom,
			DurationValue:       1,
			CustomSeconds:       86400,
			Enabled:             false,
			AllowBalancePay:     &allowBalance,
			AllowWalletOverflow: &allowOverflow,
			UpgradeGroup:        "",
			DowngradeGroup:      "",
			TotalAmount:         0,
			QuotaResetPeriod:    SubscriptionResetNever,
		}
		if cerr := tx.Create(&plan).Error; cerr != nil {
			return nil, cerr
		}
		// SubscriptionPlan.Enabled 的 gorm tag 为 default:true，GORM Create 会省略 false 零值而落成 true。
		if uerr := tx.Model(&plan).Update("enabled", false).Error; uerr != nil {
			return nil, uerr
		}
		plan.Enabled = false
	} else if qerr != nil {
		return nil, qerr
	} else {
		if verr := validateSentinelPlan(&plan); verr != nil {
			return nil, verr
		}
	}

	anchor = WischoicerGrantPlanAnchor{Id: wischoicerGrantPlanAnchorID, PlanId: plan.Id}
	if cerr := tx.Create(&anchor).Error; cerr != nil {
		// 并发冲突返回错误，外层事务整体回滚（不留孤儿哨兵计划）并重试读取胜出者锚点。
		return nil, cerr
	}
	return &plan, nil
}

func buildGrantView(grant *WischoicerSubscriptionGrant, sub *UserSubscription, duplicate bool, alreadyVoided bool) *WischoicerSubscriptionGrantView {
	amountUsed := int64(0)
	if sub != nil {
		amountUsed = sub.AmountUsed
	}
	return &WischoicerSubscriptionGrantView{
		ProductCode:     grant.ProductCode,
		GrantKey:        grant.GrantKey,
		SubscriptionId:  grant.UserSubscriptionId,
		Status:          grant.Status,
		Duplicate:       duplicate,
		AlreadyVoided:   alreadyVoided,
		AmountTotal:     grant.AmountTotal,
		AmountUsed:      amountUsed,
		StartTime:       grant.StartTime,
		EndTime:         grant.EndTime,
		VoidedAt:        grant.VoidedAt,
		TimelineVersion: grant.TimelineVersion,
	}
}

func grantRequestMatchesExisting(existing *WischoicerSubscriptionGrant, req WischoicerSubscriptionGrantRequest) bool {
	return existing.UserId == req.UserId &&
		existing.CloudId == req.CloudId &&
		existing.AmountTotal == req.AmountQuota &&
		existing.StartTime == req.StartTime &&
		existing.EndTime == req.EndTime &&
		existing.AllowWalletOverflow == req.AllowWalletOverflow
}

func loadExistingGrantView(db *gorm.DB, existing *WischoicerSubscriptionGrant, req WischoicerSubscriptionGrantRequest) (*WischoicerSubscriptionGrantView, error) {
	if !grantRequestMatchesExisting(existing, req) {
		return nil, ErrWischoicerGrantConflict
	}
	var sub UserSubscription
	if err := db.Where("id = ?", existing.UserSubscriptionId).First(&sub).Error; err != nil {
		return nil, fmt.Errorf("%w: user subscription lookup: %v", ErrWischoicerGrantInconsistent, err)
	}
	return buildGrantView(existing, &sub, true, false), nil
}

// GrantWischoicerSubscription 幂等发放限时订阅积分（绑定单例内部哨兵计划，不改写用户分组）。
func GrantWischoicerSubscription(ctx context.Context, req WischoicerSubscriptionGrantRequest) (*WischoicerSubscriptionGrantView, error) {
	req.ProductCode = strings.TrimSpace(req.ProductCode)
	req.GrantKey = strings.TrimSpace(req.GrantKey)
	req.CloudId = strings.TrimSpace(req.CloudId)
	req.Reason = strings.TrimSpace(req.Reason)
	if len(req.Reason) > 255 {
		req.Reason = req.Reason[:255]
	}
	now := GetDBTimestamp()
	if req.ProductCode == "" || len(req.ProductCode) > 32 ||
		req.GrantKey == "" || len(req.GrantKey) > 128 ||
		req.CloudId == "" || req.UserId <= 0 ||
		req.AmountQuota <= 0 || req.EndTime <= req.StartTime || req.EndTime <= now {
		return nil, ErrWischoicerGrantInvalidArgument
	}
	if common.WischoicerMaxUserQuota > 0 && req.AmountQuota > common.WischoicerMaxUserQuota {
		return nil, ErrWischoicerGrantInvalidArgument
	}

	db := DB
	if ctx != nil {
		db = db.WithContext(ctx)
	}

	var result *WischoicerSubscriptionGrantView
	var err error
	for attempt := 0; attempt < 8; attempt++ {
		// 先无锁查重，避免多路并发对不存在的 (product_code, grant_key) 加 FOR UPDATE 间隙锁触发 InnoDB 1213 死锁。
		var pre WischoicerSubscriptionGrant
		qerr := db.Where("product_code = ? AND grant_key = ?", req.ProductCode, req.GrantKey).First(&pre).Error
		if qerr == nil {
			return loadExistingGrantView(db, &pre, req)
		}
		if !errors.Is(qerr, gorm.ErrRecordNotFound) {
			return nil, qerr
		}

		err = db.Transaction(func(tx *gorm.DB) error {
			plan, err := ensureWischoicerGrantPlanTx(tx)
			if err != nil {
				return err
			}

			sub := UserSubscription{
				UserId:              req.UserId,
				PlanId:              plan.Id,
				AmountTotal:         req.AmountQuota,
				AmountUsed:          0,
				StartTime:           req.StartTime,
				EndTime:             req.EndTime,
				Status:              "active",
				Source:              WischoicerGrantSubscriptionSource,
				UpgradeGroup:        "",
				PrevUserGroup:       "",
				DowngradeGroup:      "",
				AllowWalletOverflow: req.AllowWalletOverflow,
			}
			if err := tx.Create(&sub).Error; err != nil {
				return err
			}
			if !req.AllowWalletOverflow {
				if err := tx.Model(&sub).Update("allow_wallet_overflow", false).Error; err != nil {
					return err
				}
				sub.AllowWalletOverflow = false
			}

			grant := WischoicerSubscriptionGrant{
				ProductCode:         req.ProductCode,
				GrantKey:            req.GrantKey,
				CloudId:             req.CloudId,
				UserId:              req.UserId,
				UserSubscriptionId:  sub.Id,
				AmountTotal:         req.AmountQuota,
				StartTime:           req.StartTime,
				EndTime:             req.EndTime,
				AllowWalletOverflow: req.AllowWalletOverflow,
				Status:              WischoicerGrantStatusGranted,
				Reason:              req.Reason,
				CreatedAt:           now,
				VoidedAt:            0,
			}
			if err := tx.Create(&grant).Error; err != nil {
				return err
			}
			if !req.AllowWalletOverflow {
				if err := tx.Model(&grant).Update("allow_wallet_overflow", false).Error; err != nil {
					return err
				}
				grant.AllowWalletOverflow = false
			}
			result = buildGrantView(&grant, &sub, false, false)
			return nil
		})
		if err == nil {
			return result, nil
		}
		if isWischoicerDuplicateKeyErr(err) {
			var existing WischoicerSubscriptionGrant
			if qerr := db.Where("product_code = ? AND grant_key = ?", req.ProductCode, req.GrantKey).First(&existing).Error; qerr == nil {
				return loadExistingGrantView(db, &existing, req)
			} else if !errors.Is(qerr, gorm.ErrRecordNotFound) {
				return nil, qerr
			}
			// 可能是哨兵计划锚点 PK 并发冲突导致回滚，直接重试读取已提交的锚点。
			continue
		}
		if isWischoicerDeadlockErr(err) {
			continue
		}
		return nil, err
	}
	return nil, err
}

func isWischoicerDuplicateKeyErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate entry") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "primary key")
}

func isWischoicerDeadlockErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "deadlock") || strings.Contains(msg, "error 1213") || strings.Contains(msg, "40p01")
}

// GetWischoicerSubscriptionGrant 回查单笔发放回执及最新消耗量。
func GetWischoicerSubscriptionGrant(ctx context.Context, productCode, grantKey string) (*WischoicerSubscriptionGrantView, error) {
	productCode = strings.TrimSpace(productCode)
	grantKey = strings.TrimSpace(grantKey)
	if productCode == "" || grantKey == "" {
		return nil, ErrWischoicerGrantInvalidArgument
	}
	db := DB
	if ctx != nil {
		db = db.WithContext(ctx)
	}
	var grant WischoicerSubscriptionGrant
	if err := db.Where("product_code = ? AND grant_key = ?", productCode, grantKey).First(&grant).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrWischoicerGrantNotFound
		}
		return nil, err
	}
	var sub UserSubscription
	if err := db.Where("id = ?", grant.UserSubscriptionId).First(&sub).Error; err != nil {
		return nil, fmt.Errorf("%w: user subscription lookup: %v", ErrWischoicerGrantInconsistent, err)
	}
	return buildGrantView(&grant, &sub, false, false), nil
}

// VoidWischoicerSubscriptionGrant 幂等作废单笔发放（置 cancelled/VOIDED，已消耗不倒扣）。
func VoidWischoicerSubscriptionGrant(ctx context.Context, productCode, grantKey, reason string) (*WischoicerSubscriptionGrantView, error) {
	productCode = strings.TrimSpace(productCode)
	grantKey = strings.TrimSpace(grantKey)
	reason = strings.TrimSpace(reason)
	if len(reason) > 255 {
		reason = reason[:255]
	}
	if productCode == "" || grantKey == "" {
		return nil, ErrWischoicerGrantInvalidArgument
	}
	db := DB
	if ctx != nil {
		db = db.WithContext(ctx)
	}
	now := GetDBTimestamp()
	var result *WischoicerSubscriptionGrantView
	err := db.Transaction(func(tx *gorm.DB) error {
		var grant WischoicerSubscriptionGrant
		if err := lockForUpdate(tx).
			Where("product_code = ? AND grant_key = ?", productCode, grantKey).
			First(&grant).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrWischoicerGrantNotFound
			}
			return err
		}
		var sub UserSubscription
		if err := lockForUpdate(tx).Where("id = ?", grant.UserSubscriptionId).First(&sub).Error; err != nil {
			return fmt.Errorf("%w: user subscription lookup: %v", ErrWischoicerGrantInconsistent, err)
		}
		if grant.Status == WischoicerGrantStatusVoided {
			result = buildGrantView(&grant, &sub, false, true)
			return nil
		}
		if sub.Status == "active" {
			if err := tx.Model(&UserSubscription{}).Where("id = ?", sub.Id).Update("status", "cancelled").Error; err != nil {
				return err
			}
			sub.Status = "cancelled"
		}
		updates := map[string]any{
			"status":    WischoicerGrantStatusVoided,
			"voided_at": now,
		}
		if reason != "" {
			updates["reason"] = reason
			grant.Reason = reason
		}
		if err := tx.Model(&WischoicerSubscriptionGrant{}).Where("id = ?", grant.Id).Updates(updates).Error; err != nil {
			return err
		}
		grant.Status = WischoicerGrantStatusVoided
		grant.VoidedAt = now
		result = buildGrantView(&grant, &sub, false, false)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// WischoicerGrantWindowRequest 是一次窗口调整：把指定发放桶的起止时间设为调用方给出的值。
type WischoicerGrantWindowRequest struct {
	ProductCode     string
	GrantKey        string
	StartTime       int64
	EndTime         int64
	TimelineVersion int64
}

// WischoicerGrantWindowResult 里 Applied 为 false 时 TimelineVersion 是桶上已记录的版本，本次没有写入。
type WischoicerGrantWindowResult struct {
	Applied         bool
	TimelineVersion int64
	StartTime       int64
	EndTime         int64
}

// AdjustWischoicerSubscriptionGrantWindow 按时间轴版本设置一个发放桶的窗口（workspace #332）。
// 窗口永远由 user 计算，new-api 从不自行顺延；同一个事务里更新发放记录与它对应的订阅行的起止时间。
//
// 契约：
//   - 只在入参版本大于桶上记录的版本时写入；相同或更旧的版本不写库，返回 applied=false 与已记录的版本。
//     重试与乱序因此都是空操作，不会把窗口延长两次。裁决是一条带 timeline_version < ? 条件的 UPDATE。
//   - 不要求 endTime 晚于当前时刻：暂停时把桶收窄到暂停时刻，终点已经成为过去。
//   - endTime <= startTime 表示停用这个窗口：所有活跃判定都要求 start_time <= now < end_time，
//     这样的窗口永不命中，余额不动，也仍可用更大的版本重新打开。
//   - 已作废（VOIDED）的桶不调整，返回 applied=false：作废是终态，窗口调整不得让它复活。
//   - 订阅行若因窗口曾被收窄到过去而被过期巡检置为 expired，新窗口重新覆盖当前时刻时恢复为 active；
//     cancelled 是管理员作废的终态，不恢复。
//   - 回查走现有的发放 GET 接口：data.startTime / endTime / timelineVersion 是最后生效的那组值。
//
// 与 user 的接缝（#340 / #341）：调整生效后，user 侧该桶非终态的 PENDING 占位行的起止时间必须同步成
// 同一组值，否则占位行按原起止重试发放会被判为参数不一致（409 GRANT_CONFLICT）。同理，原发放请求按
// 原起止重放也会得到 409，调用方重试前应先回查。本接口不校验三元组，与作废接口同一信任级。
func AdjustWischoicerSubscriptionGrantWindow(ctx context.Context, req WischoicerGrantWindowRequest) (*WischoicerGrantWindowResult, error) {
	req.ProductCode = strings.TrimSpace(req.ProductCode)
	req.GrantKey = strings.TrimSpace(req.GrantKey)
	if req.ProductCode == "" || len(req.ProductCode) > 32 || req.GrantKey == "" || len(req.GrantKey) > 128 ||
		req.StartTime <= 0 || req.EndTime < 0 || req.TimelineVersion <= 0 {
		return nil, ErrWischoicerGrantInvalidArgument
	}

	db := DB
	if ctx != nil {
		db = db.WithContext(ctx)
	}
	// 先无锁读一次只为确认发放键存在：不存在时直接返回，不为它开写事务。版本与状态的裁决只做在下面那条
	// 带 timeline_version < ? 条件的 UPDATE 里，不在这里先读后比较——无锁读到的值可能已经过期。
	var grant WischoicerSubscriptionGrant
	if err := db.Where("product_code = ? AND grant_key = ?", req.ProductCode, req.GrantKey).First(&grant).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrWischoicerGrantNotFound
		}
		return nil, err
	}

	var result *WischoicerGrantWindowResult
	var err error
	for range wischoicerVersionedWriteAttempts {
		result = nil
		// 时间戳必须在事务外取：GetDBTimestamp 走全局 DB，单连接池下在事务里再取连接会自锁。
		now := GetDBTimestamp()
		err = db.Transaction(func(tx *gorm.DB) error {
			res := tx.Model(&WischoicerSubscriptionGrant{}).
				Where("id = ? AND status = ? AND timeline_version < ?", grant.Id, WischoicerGrantStatusGranted, req.TimelineVersion).
				Updates(map[string]any{
					"start_time":       req.StartTime,
					"end_time":         req.EndTime,
					"timeline_version": req.TimelineVersion,
				})
			if res.Error != nil {
				return res.Error
			}
			var locked WischoicerSubscriptionGrant
			if err := tx.Where("id = ?", grant.Id).First(&locked).Error; err != nil {
				return err
			}
			if res.RowsAffected != 1 {
				result = &WischoicerGrantWindowResult{Applied: false, TimelineVersion: locked.TimelineVersion}
				return nil
			}
			// 锁序与作废一致：发放记录 → 订阅行。发放记录已被上面的 UPDATE 锁住，这里再锁订阅行。
			var sub UserSubscription
			if err := lockForUpdate(tx).Where("id = ?", locked.UserSubscriptionId).First(&sub).Error; err != nil {
				return fmt.Errorf("%w: user subscription lookup: %v", ErrWischoicerGrantInconsistent, err)
			}
			updates := map[string]any{
				"start_time": req.StartTime,
				"end_time":   req.EndTime,
			}
			if sub.Status == "expired" && req.EndTime > req.StartTime && req.EndTime > now {
				updates["status"] = "active"
			}
			if err := tx.Model(&UserSubscription{}).Where("id = ?", sub.Id).Updates(updates).Error; err != nil {
				return err
			}
			result = &WischoicerGrantWindowResult{
				Applied:         true,
				TimelineVersion: req.TimelineVersion,
				StartTime:       req.StartTime,
				EndTime:         req.EndTime,
			}
			return nil
		})
		if !isWischoicerRetryableWriteConflict(err) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// GetManagedSubscriptionBalanceSnapshot 查询某用户当前生效（active 且 start_time <= now < end_time）的订阅额度汇总与分桶。
func GetManagedSubscriptionBalanceSnapshot(ctx context.Context, userId int, now int64) (*ManagedSubscriptionBalanceSnapshot, error) {
	snapshot := &ManagedSubscriptionBalanceSnapshot{
		Buckets: []ManagedSubscriptionBucket{},
	}
	if userId <= 0 {
		return snapshot, nil
	}
	db := DB
	if ctx != nil {
		db = db.WithContext(ctx)
	}
	var subs []UserSubscription
	if err := db.Where("user_id = ? AND status = ? AND start_time <= ? AND end_time > ?", userId, "active", now, now).
		Order("end_time asc, id asc").
		Find(&subs).Error; err != nil {
		return nil, err
	}
	if len(subs) == 0 {
		return snapshot, nil
	}

	subIDs := make([]int, 0, len(subs))
	for _, s := range subs {
		subIDs = append(subIDs, s.Id)
	}
	var grants []WischoicerSubscriptionGrant
	if err := db.Select("user_subscription_id", "grant_key").
		Where("user_subscription_id IN ?", subIDs).
		Find(&grants).Error; err != nil {
		return nil, err
	}
	grantKeyBySub := make(map[int]string, len(grants))
	for _, g := range grants {
		grantKeyBySub[g.UserSubscriptionId] = g.GrantKey
	}

	for _, s := range subs {
		remain := s.AmountTotal - s.AmountUsed
		if remain < 0 {
			remain = 0
		}
		if s.AmountTotal > 0 {
			var ok bool
			if snapshot.ActiveTotal, ok = SafeAddInt64(snapshot.ActiveTotal, s.AmountTotal); !ok {
				return nil, ErrWischoicerGrantInconsistent
			}
			if snapshot.ActiveUsed, ok = SafeAddInt64(snapshot.ActiveUsed, s.AmountUsed); !ok {
				return nil, ErrWischoicerGrantInconsistent
			}
			if snapshot.ActiveRemaining, ok = SafeAddInt64(snapshot.ActiveRemaining, remain); !ok {
				return nil, ErrWischoicerGrantInconsistent
			}
		}
		if snapshot.EarliestExpiresAt == 0 || s.EndTime < snapshot.EarliestExpiresAt {
			snapshot.EarliestExpiresAt = s.EndTime
		}
		snapshot.Buckets = append(snapshot.Buckets, ManagedSubscriptionBucket{
			SubscriptionId:      s.Id,
			GrantKey:            grantKeyBySub[s.Id],
			Total:               s.AmountTotal,
			Used:                s.AmountUsed,
			Remaining:           remain,
			StartTime:           s.StartTime,
			EndTime:             s.EndTime,
			AllowWalletOverflow: s.AllowWalletOverflow,
		})
	}
	return snapshot, nil
}
