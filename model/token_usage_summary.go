package model

import (
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// 按 token 查询时间区间实际净消费（只读，不含周期业务语义）
// ---------------------------------------------------------------------------

// TokenUsageMaxWindowSeconds 与既有费用明细聚合查询保持同一个窗口上限。
const TokenUsageMaxWindowSeconds = FeatureUsageMaxWindowSeconds

// TokenUsageSummary 是某把令牌在 [startTimestamp, endTimestamp] 内的净消费视图。
// 消费与退款都按日志记录时间归属；退款以正数计，净额 = 消费 - 退款。
// RequestCount 计消费日志数，RefundCount 计退款日志数。
type TokenUsageSummary struct {
	TokenId            int   `json:"tokenId"`
	StartTimestamp     int64 `json:"startTimestamp"`
	EndTimestamp       int64 `json:"endTimestamp"`
	GrossConsumedQuota int   `json:"grossConsumedQuota"`
	RefundedQuota      int   `json:"refundedQuota"`
	NetConsumedQuota   int   `json:"netConsumedQuota"`
	RequestCount       int64 `json:"requestCount"`
	RefundCount        int64 `json:"refundCount"`
}

type tokenUsageSummaryRow struct {
	GrossConsumedQuota int64 `gorm:"column:gross_consumed_quota"`
	RefundedQuota      int64 `gorm:"column:refunded_quota"`
	RequestCount       int64 `gorm:"column:request_count"`
	RefundCount        int64 `gorm:"column:refund_count"`
}

// tokenUsageSummaryQuery 按 (token_id, created_at) 复合索引取日志，在库里做一次聚合，
// 不把日志行拉到 Go 层，也不扫全表。归属由 GetTokenUsageSummary 在 tokens 表上校验，
// 这里的 user_id 只是纵深防御的过滤条件，不进索引前导列：
// 否则 PostgreSQL 会去挑单列 user_id 索引，区间过滤退回逐行判断。
func tokenUsageSummaryQuery(tx *gorm.DB, userID, tokenID int, start, end int64) *gorm.DB {
	return tx.Model(&Log{}).
		Select(`COALESCE(SUM(CASE WHEN type = ? THEN quota ELSE 0 END), 0) AS gross_consumed_quota,
	COALESCE(SUM(CASE WHEN type = ? THEN quota ELSE 0 END), 0) AS refunded_quota,
	COALESCE(SUM(CASE WHEN type = ? THEN 1 ELSE 0 END), 0) AS request_count,
	COALESCE(SUM(CASE WHEN type = ? THEN 1 ELSE 0 END), 0) AS refund_count`,
			LogTypeConsume, LogTypeRefund, LogTypeConsume, LogTypeRefund).
		Where("token_id = ? AND created_at >= ? AND created_at <= ? AND type IN ? AND user_id = ?",
			tokenID, start, end, []int{LogTypeConsume, LogTypeRefund}, userID)
}

// GetTokenUsageSummary 只认调用方自己名下的令牌，被管理员隐藏的令牌按不存在处理。
// 令牌停用、过期或软删后仍可查：软删行要用 Unscoped 读，
// 鉴权不依赖 TokenAuthReadOnly，也不用令牌自身的 Key。
func GetTokenUsageSummary(userID, tokenID int, start, end int64) (*TokenUsageSummary, error) {
	if userID <= 0 || tokenID <= 0 || start <= 0 || end <= 0 || start > end ||
		end-start > TokenUsageMaxWindowSeconds {
		return nil, ErrTokenQuotaAdjustmentInvalid
	}
	if !common.LogConsumeEnabled {
		return nil, ErrTokenUsageLogDisabled
	}
	var token Token
	err := DB.Unscoped().Select("id", "user_id", "hidden").
		Where("id = ? AND user_id = ?", tokenID, userID).First(&token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) || err == nil && token.Hidden {
		return nil, ErrTokenQuotaAdjustmentNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("resolve token for usage summary: %w", err)
	}
	var row tokenUsageSummaryRow
	if err := tokenUsageSummaryQuery(LOG_DB, userID, tokenID, start, end).Scan(&row).Error; err != nil {
		return nil, fmt.Errorf("aggregate token usage summary: %w", err)
	}
	return &TokenUsageSummary{
		TokenId: tokenID, StartTimestamp: start, EndTimestamp: end,
		GrossConsumedQuota: int(row.GrossConsumedQuota), RefundedQuota: int(row.RefundedQuota),
		NetConsumedQuota: int(row.GrossConsumedQuota - row.RefundedQuota),
		RequestCount:     row.RequestCount, RefundCount: row.RefundCount,
	}, nil
}
