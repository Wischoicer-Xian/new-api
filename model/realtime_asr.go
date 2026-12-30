package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relay/asrlive"
	"gorm.io/gorm"
)

// ASR 以组控制授权，只有分路原单计费。表中时间统一为 Unix 毫秒。
type ASRGroup struct {
	ID               int64  `gorm:"primaryKey"`
	GroupRequestID   string `gorm:"size:80;unique;not null"`
	OwnerID          int    `gorm:"uniqueIndex:uq_asr_op;uniqueIndex:uq_asr_epoch;index:idx_asr_owner"`
	TokenID          int
	ProductCode      string `gorm:"size:6;uniqueIndex:uq_asr_op;uniqueIndex:uq_asr_epoch"`
	OperationID      string `gorm:"size:128"`
	OperationKey     string `gorm:"size:64;uniqueIndex:uq_asr_op;not null"`
	IntentDigest     string `gorm:"size:64"`
	RunID            string `gorm:"size:128"`
	RunKey           string `gorm:"size:64;uniqueIndex:uq_asr_epoch;not null"`
	Epoch            int64  `gorm:"uniqueIndex:uq_asr_epoch"`
	SourceMask       int
	State            string `gorm:"size:16;index:idx_asr_lease;index:idx_asr_owner"`
	WorkerID         string `gorm:"size:64"`
	Fence            string `gorm:"size:64"`
	LeaseUntil       int64  `gorm:"index:idx_asr_lease"`
	RecoveryAfter    int64
	RecoveryAttempts int
	GrantSeq         int64
	GrantUntil       int64
	GrantDigest      string `gorm:"size:64"`
	StopReason       string `gorm:"size:48"`
	QuotaSaturation  string `gorm:"type:text" json:"-"`
	Revision         int64
	CreatedAt        int64 `gorm:"autoCreateTime:false"`
	UpdatedAt        int64 `gorm:"autoUpdateTime:false"`
	ClosedAt         int64
}

func (ASRGroup) TableName() string { return "realtime_asr_groups" }

// 业务标识按原始字节区分大小写。索引用定长小写十六进制，避免依赖各库的默认排序规则。
func asrExactKey(id string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(id))) }

func (g *ASRGroup) BeforeCreate(tx *gorm.DB) error {
	// 在建组事务内锁定原账户，与硬删串行。身份预检后若已有删除先提交，不再插入空组。
	if g.State == "pending" {
		if err := lockForUpdate(tx).Select("id").Take(&User{}, "id = ?", g.OwnerID).Error; err != nil {
			return err
		}
	}
	g.OperationKey, g.RunKey = asrExactKey(g.OperationID), asrExactKey(g.RunID)
	return nil
}

type ASRStream struct {
	ID                                                                int64  `gorm:"primaryKey"`
	GroupID                                                           int64  `gorm:"uniqueIndex:uq_asr_source"`
	RequestID                                                         string `gorm:"size:80;unique;not null"`
	Source                                                            string `gorm:"size:8;uniqueIndex:uq_asr_source"`
	UpstreamID                                                        string `gorm:"size:128"`
	ChannelID                                                         int
	Model, UpstreamModel                                              string `gorm:"size:128"`
	GroupName                                                         string `gorm:"size:64"`
	PriceVersion                                                      string `gorm:"size:64"`
	PriceKey                                                          string `gorm:"size:64"`
	QuotaPerSecond, UnitSamples                                       int64
	PricingSnapshot, Attribution                                      string `gorm:"type:text"`
	AuthorizedEnd, DurableEnd, Reserved, Charged, Released, Uncovered int64
	State                                                             string `gorm:"size:16"`
	Revision                                                          int64
	ProjectionState                                                   string `gorm:"size:16;index:idx_asr_project"`
	BillingBasis                                                      string `gorm:"size:24"`
	BilledSeconds                                                     int64
	NeedsReview                                                       bool
	ReviewFrom, ReviewThrough                                         int64
	ReviewActorID                                                     int
	ReviewEvidence                                                    string `gorm:"size:64" json:"-"`
	ReviewedAt                                                        int64
	ProjectionKey                                                     string `gorm:"size:100"`
	NextRetryAt                                                       int64  `gorm:"index:idx_asr_project"`
	RetryCount                                                        int
	CreatedAt                                                         int64 `gorm:"autoCreateTime:false"`
	UpdatedAt                                                         int64 `gorm:"autoUpdateTime:false"`
	ClosedAt                                                          int64
}

func (ASRStream) TableName() string { return "realtime_asr_streams" }

type ASRSegment struct {
	ID                                                   int64  `gorm:"primaryKey"`
	StreamID                                             int64  `gorm:"uniqueIndex:uq_asr_part;uniqueIndex:uq_asr_start"`
	SegmentSeq                                           int64  `gorm:"uniqueIndex:uq_asr_part"`
	FundingType                                          string `gorm:"size:16"`
	SubscriptionID                                       int    `gorm:"index:idx_asr_period"`
	FundingPeriod                                        int64  `gorm:"index:idx_asr_period"`
	FundingUntil, HourStart                              int64
	StartSample                                          int64 `gorm:"uniqueIndex:uq_asr_start"`
	AuthorizedEnd, ConfirmedEnd, FractionIn, FractionOut int64
	Reserved, Charged, Released, Uncovered               int64
	State                                                string `gorm:"size:16"`
	CreatedAt                                            int64  `gorm:"autoCreateTime:false"`
	UpdatedAt                                            int64  `gorm:"autoUpdateTime:false"`
	SettledAt, Revision                                  int64
}

func (ASRSegment) TableName() string { return "realtime_asr_segments" }

type ASRConfig struct {
	Quote                                                   ASRQuote
	OwnerID, TokenID, ChannelID                             int
	ProductCode, Group, Model, GroupRequestID, PriceVersion string
	QuotaPerSecond, UnitSamples                             int64
	AllowSingle                                             bool
}
type ASRStore struct {
	cfg   ASRConfig
	fence string
}

func NewASRStore(c ASRConfig) *ASRStore { return &ASRStore{cfg: c, fence: common.GetUUID()} }

var (
	ErrASRInvalid     = errors.New("INVALID_ARGUMENT")
	ErrASRNotFound    = errors.New("NOT_FOUND")
	ErrASRConflict    = errors.New("CONFLICT")
	ErrASRRevoked     = errors.New("ACCESS_REVOKED")
	ErrASRCredits     = errors.New("CREDITS_EXHAUSTED")
	ErrASRToken       = errors.New("TOKEN_LIMIT")
	ErrASRUnavailable = errors.New("UNAVAILABLE")
	asrID             = regexp.MustCompile(`^[A-Za-z0-9_:.~-]{1,128}$`)
	asrProduct        = regexp.MustCompile(`^[a-z0-9]{1,6}$`)
)

const (
	asrHz     int64 = 16000
	asrWindow       = 5 * asrHz
	asrHour         = 3600000
)

func (c ASRConfig) Valid() bool {
	return c.OwnerID > 0 && c.TokenID > 0 && c.ChannelID > 0 &&
		asrID.MatchString(c.GroupRequestID) && len(c.GroupRequestID) <= 72 &&
		asrProduct.MatchString(c.ProductCode) && c.Group != "" && len(c.Group) <= 64 &&
		c.Model == "qwen3-asr-flash-realtime" && asrID.MatchString(c.PriceVersion) &&
		len(c.PriceVersion) <= 64 && c.UnitSamples > 0 && c.UnitSamples <= asrWindow &&
		c.QuotaPerSecond > 0 && c.QuotaPerSecond < common.MaxQuota/5 && c.Quote.supports(c.QuotaPerSecond)
}

// LookupASRIdentity 核对系统令牌与产品托管关系。查单和原单收尾各自判断仍需满足的权限。
func LookupASRIdentity(db *gorm.DB, ownerID, tokenID int, productCode string) (WischoicerIdentity, error) {
	if db == nil {
		return WischoicerIdentity{}, ErrASRUnavailable
	}
	if ownerID <= 0 || tokenID <= 0 || !directQuotaProduct(productCode) {
		return WischoicerIdentity{}, ErrASRRevoked
	}
	var ids []WischoicerIdentity
	err := db.Select("cloud_id", "user_id", "token_id", "revoked_at", "user_group", "quota_write_mode").
		Where("user_id = ? OR token_id = ?", ownerID, tokenID).Limit(2).Find(&ids).Error
	if err != nil {
		return WischoicerIdentity{}, err
	}
	if len(ids) != 1 {
		return WischoicerIdentity{}, ErrASRRevoked
	}
	id := ids[0]
	if id.UserID != ownerID || id.TokenID != tokenID ||
		!ValidCloudID(id.CloudID) || !strings.HasPrefix(id.CloudID, "p:"+productCode+":") {
		return WischoicerIdentity{}, ErrASRRevoked
	}
	return id, nil
}

func (c ASRConfig) requireDirectIdentity(db *gorm.DB) error {
	id, err := LookupASRIdentity(db, c.OwnerID, c.TokenID, c.ProductCode)
	if err != nil {
		return err
	}
	if id.RevokedAt != 0 || id.UserGroup != c.Group || !id.UsesDirectQuota() {
		return ErrASRRevoked
	}
	return nil
}

// 许可不能因事务阻塞而被延长。Postgres 的 NOW 是事务起点，这里读取当前时钟。
func asrNow(tx *gorm.DB) (int64, error) {
	query := "SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)"
	if common.UsingMainDatabase(common.DatabaseTypePostgreSQL) {
		query = "SELECT floor(extract(epoch FROM clock_timestamp())*1000)::bigint"
	}
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		query = "SELECT CAST(strftime('%s','now') AS INTEGER)*1000 + CAST(substr(strftime('%f','now'),4,3) AS INTEGER)"
	}
	var now int64
	if err := tx.Raw(query).Scan(&now).Error; err != nil {
		return 0, err
	}
	if now <= 0 {
		return 0, ErrASRUnavailable
	}
	return now, nil
}

func (s *ASRStore) Begin(ctx context.Context) error {
	c := s.cfg
	if !c.Valid() {
		return ErrASRInvalid
	}
	if DB == nil {
		return ErrASRUnavailable
	}
	db := DB.WithContext(ctx)
	if err := c.requireDirectIdentity(db); err != nil {
		return err
	}
	now, err := asrNow(db)
	if err != nil {
		return err
	}
	// 仅占握手号，不产生费用。保留不可与调用方操作号相撞的占位值。
	placeholder := "!" + c.GroupRequestID
	return db.Create(&ASRGroup{
		GroupRequestID: c.GroupRequestID, OwnerID: c.OwnerID, TokenID: c.TokenID,
		ProductCode: c.ProductCode, State: "pending", RunID: placeholder, OperationID: placeholder,
		Fence: s.fence, WorkerID: common.GetUUID(), Revision: 1, CreatedAt: now, UpdatedAt: now,
		LeaseUntil: now + 15000,
	}).Error
}

func (s *ASRStore) group(tx *gorm.DB) (ASRGroup, error) {
	var g ASRGroup
	c := s.cfg
	err := lockForUpdate(tx).Where("group_request_id=? AND owner_id=? AND token_id=? AND product_code=?", c.GroupRequestID, c.OwnerID, c.TokenID, c.ProductCode).Take(&g).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return g, ErrASRNotFound
	}
	if err != nil {
		return g, err
	}
	if g.GroupRequestID != c.GroupRequestID || g.ProductCode != c.ProductCode || g.Fence != s.fence {
		return g, ErrASRConflict
	}
	return g, nil
}

func asrSaveGroup(tx *gorm.DB, g *ASRGroup, now int64) error {
	g.UpdatedAt = now
	g.Revision++
	result := tx.Model(&ASRGroup{}).Where("id=? AND revision=? AND fence=?", g.ID, g.Revision-1, g.Fence).Select("*").Updates(g)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrASRConflict
	}
	return nil
}

func asrLines(tx *gorm.DB, g int64) ([]ASRStream, error) {
	var l []ASRStream
	err := tx.Where("group_id=?", g).Order("id").Find(&l).Error
	return l, err
}

func asrView(l []ASRStream) []asrlive.Stream {
	out := make([]asrlive.Stream, len(l))
	for i, v := range l {
		out[i] = asrlive.Stream{Source: v.Source, RequestID: v.RequestID, ThroughSample: v.AuthorizedEnd}
	}
	return out
}

func (s *ASRStore) Open(ctx context.Context, in asrlive.Open) ([]asrlive.Stream, error) {
	c := s.cfg
	if DB == nil || !c.Valid() {
		return nil, ErrASRUnavailable
	}
	if !asrID.MatchString(in.OperationID) || !asrID.MatchString(in.RunID) || in.Epoch <= 0 || in.Model != c.Model || in.SampleRate != 16000 || in.Channels != 1 || in.Format != "pcm" {
		return nil, ErrASRInvalid
	}
	mask := 0
	for _, src := range in.Sources {
		switch src {
		case "host":
			mask |= 1
		case "guest":
			mask |= 2
		default:
			return nil, ErrASRInvalid
		}
	}
	if !(mask == 3 && len(in.Sources) == 2 && in.SingleReason == "" || len(in.Sources) == 1 && in.SingleReason == "deviceFault" && c.AllowSingle) {
		return nil, ErrASRInvalid
	}
	var result []asrlive.Stream
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var owner User
		if err := lockForUpdate(tx).Select("id", "status").First(&owner, c.OwnerID).Error; err != nil {
			return err
		}
		if owner.Status != common.UserStatusEnabled {
			return ErrASRRevoked
		}
		if err := c.requireDirectIdentity(tx); err != nil {
			return err
		}
		g, err := s.group(tx)
		if err != nil {
			return err
		}
		now, err := asrNow(tx)
		if err != nil {
			return err
		}
		if g.State != "pending" || now >= g.LeaseUntil {
			return ErrASRConflict
		}
		var count int64
		runKey, opKey := asrExactKey(in.RunID), asrExactKey(in.OperationID)
		if err = tx.Model(&ASRGroup{}).
			Where("owner_id=? AND id<>? AND ((state IN ?) OR (run_key=? AND epoch>=?) OR operation_key=?)",
				c.OwnerID, g.ID, []string{"open", "preparing", "active"}, runKey, in.Epoch, opKey).
			Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return ErrASRConflict
		}
		// 前两组都仍在收尾时不建立第三组。最多两路可发送，最多四路在途。
		if err = tx.Model(&ASRGroup{}).Where("owner_id=? AND state=?", c.OwnerID, "draining").Count(&count).Error; err != nil {
			return err
		}
		if count >= 2 {
			return ErrASRConflict
		}
		g.OperationID, g.RunID, g.Epoch, g.SourceMask = in.OperationID, in.RunID, in.Epoch, mask
		g.RunKey, g.OperationKey = runKey, opKey
		g.IntentDigest = fmt.Sprintf("%d/%d/%d", mask, in.Epoch, c.ChannelID)
		g.State = "open"
		if err = asrSaveGroup(tx, &g, now); err != nil {
			return err
		}
		price, err := c.snapshot()
		if err != nil {
			return err
		}
		for _, src := range in.Sources {
			line := ASRStream{
				GroupID: g.ID, RequestID: "asr-" + common.NewRequestId(), Source: src, ChannelID: c.ChannelID,
				GroupName: c.Group, Model: c.Model, UpstreamModel: c.Model, PriceVersion: c.PriceVersion, PriceKey: asrExactKey(c.PriceVersion),
				QuotaPerSecond: c.QuotaPerSecond, UnitSamples: c.UnitSamples, PricingSnapshot: price,
				State: "open", CreatedAt: now, UpdatedAt: now, Revision: 1,
			}
			line.ProjectionKey = line.RequestID + "#request"
			if err = tx.Create(&line).Error; err != nil {
				return err
			}
			result = append(result, asrView([]ASRStream{line})[0])
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *ASRStore) BindSession(ctx context.Context, id, upstream string) error {
	if !asrID.MatchString(upstream) {
		return ErrASRInvalid
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		g, err := s.group(tx)
		if err != nil {
			return err
		}
		now, err := asrNow(tx)
		if err != nil {
			return err
		}
		if g.State != "preparing" || now >= g.LeaseUntil {
			return ErrASRRevoked
		}
		lines, err := asrLines(tx, g.ID)
		if err != nil {
			return err
		}
		var rowID int64
		for _, r := range lines {
			if r.UpstreamID == upstream {
				return ErrASRConflict
			}
			if r.RequestID == id && r.UpstreamID == "" {
				rowID = r.ID
			}
		}
		if rowID == 0 {
			return ErrASRConflict
		}
		q := tx.Model(&ASRStream{}).Where("id=? AND group_id=? AND upstream_id=?", rowID, g.ID, "").Update("upstream_id", upstream)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected != 1 {
			return ErrASRConflict
		}
		return nil
	})
}

func asrUTCFromMillis(ms int64) time.Time { return time.UnixMilli(ms).UTC() }
