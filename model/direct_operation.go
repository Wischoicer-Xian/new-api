package model

import "errors"

// DirectOperation 只记录普通生成的资金与执行状态。模型输入、输出和凭证不会入表。
// 操作号在同一托管账户、不同令牌之间也只能成功登记一次。
type DirectOperation struct {
	ID                int64  `gorm:"primaryKey"`
	UserID            int    `gorm:"not null;uniqueIndex:uq_direct_op,priority:1"`
	OperationID       string `gorm:"size:64;not null;uniqueIndex:uq_direct_op,priority:2"`
	TokenID           int    `gorm:"not null"`
	SystemTokenID     int
	CloudID           string `gorm:"size:64"`
	RequestID         string `gorm:"size:64;not null;uniqueIndex:uq_direct_request"`
	Model             string `gorm:"size:256"`
	Funding           string `gorm:"size:16"`
	SubscriptionID    int    `gorm:"index:idx_direct_period,priority:1"`
	Period            int64  `gorm:"index:idx_direct_period,priority:2"`
	SubscriptionTotal int64
	SubscriptionUsed  int64
	LogState          string `gorm:"size:16;index:idx_direct_log"`
	RecoveryAfter     int64
	Reserved          int
	Charged           int
	Applied           int
	PolicyOverflow    float64 `json:"-"` // 仅在违规费取整超过计量上限时保存原始数值，便于中断后恢复审计。
	UsageOverflowOp   string  `gorm:"size:16" json:"-"`
	UsageOverflow     float64 `json:"-"` // 普通计量封顶前的数值，仅用于管理员审计，不参与扣款。
	ExpiredRelease    int
	Uncovered         int
	PeriodChanged     bool
	Disposition       string `gorm:"size:24"`
	ReviewActorID     int
	ReviewEvidence    string `gorm:"size:64" json:"-"`
	ReviewedAt        int64
	Trusted           bool
	Unlimited         bool
	State             string `gorm:"size:16;not null;index:idx_direct_due,priority:1"`
	Fence             string `gorm:"size:64" json:"-"`
	LeaseUntil        int64  `gorm:"index:idx_direct_due,priority:2"`
	ChannelID         int
	Billable          bool
	CreatedAt         int64 `gorm:"autoCreateTime:false"`
	UpdatedAt         int64 `gorm:"autoUpdateTime:false"`
}

// NetCharge 只对已结原单有意义。过期未用额度与未获支付的差额均不计入用户净扣。
func (op DirectOperation) NetCharge() int { return min(op.Charged, op.Applied) }

const (
	DirectRejected = "rejected"
	DirectReserved = "reserved"
	DirectSending  = "sending"
	DirectSettling = "settling"
	DirectReview   = "review"
	DirectSettled  = "settled"
	DirectRefunded = "refunded"
)

var (
	ErrDirectOperationToken     = errors.New("direct operation token limit")
	ErrDirectOperationFunds     = errors.New("direct operation insufficient funds")
	ErrDirectOperationInvalid   = errors.New("direct operation ownership or state invalid")
	ErrDirectOperationDuplicate = errors.New("direct operation already registered")
)
