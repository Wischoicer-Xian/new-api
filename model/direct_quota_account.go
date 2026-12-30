package model

// DirectQuotaAccount 只记录即时托管账户的本地用户编号，独立于可撤销的身份映射。
// 仅开户事务可写入。标记只能阻止误入继承路径，不能授予消费权限。
type DirectQuotaAccount struct {
	UserID int `json:"-" gorm:"primaryKey;autoIncrement:false"`
}
