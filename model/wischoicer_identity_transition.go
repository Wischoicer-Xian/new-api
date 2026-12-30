package model

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// WIS-1086（RFC v4 P1-1）T10 原子主体转换：wischoicer_identity_transitions 以
// cloud_id 唯一定位主体阶段，绑定三元组与最近一次操作的凭据。终态记录不随
// 批次或缓存过期清除；迟到请求、重绑、阶段不符一律拒绝（同锁拒绝迟到个人请求）。
const (
	// TransitionPhasePersonal / TransitionPhaseEnterprise 是唯一接受的两个主体
	// 阶段。phase 只限定批准的目标组（个人 default、企业 知言云策），请求传入
	// 其它分组一律 400，不做隐式映射。
	TransitionPhasePersonal   = "PERSONAL"
	TransitionPhaseEnterprise = "ENTERPRISE"
	// TransitionPersonalTargetGroup 是批准的个人目标组；企业目标组即 ManagedGroup。
	TransitionPersonalTargetGroup = "default"
	// WischoicerTransitionProtocol 是 200 响应回显的协议标识，调用方据此拒绝
	// 旧实例的 404 / HTML / 重定向响应（RFC v4 发布核对）。
	WischoicerTransitionProtocol = "T10_ATOMIC_V4"
	// transitionOperationIDMaxLen 限制 operation_id 列宽；调用方传 UUID。
	transitionOperationIDMaxLen = 64
)

// WischoicerIdentityTransition 主体阶段持久化。cloud_id 是主键（一个主体最多
// 一行阶段）；user_id / token_id 与三元组绑定，重绑后的旧三元组在身份行锁处
// 404，阶段行不参与匹配。
type WischoicerIdentityTransition struct {
	CloudID     string `json:"cloud_id" gorm:"type:varchar(64);primaryKey"`
	UserID      int    `json:"user_id" gorm:"not null;index"`
	TokenID     int    `json:"token_id" gorm:"not null"`
	Phase       string `json:"phase" gorm:"type:varchar(16);not null"`
	OperationID string `json:"operation_id" gorm:"type:varchar(64);not null"`
	TargetGroup string `json:"target_group" gorm:"type:varchar(64);not null"`
	AuthVersion int64  `json:"auth_version" gorm:"bigint;not null;default:0"`
	CreatedAt   int64  `json:"created_at" gorm:"bigint;not null;default:0"`
	UpdatedAt   int64  `json:"updated_at" gorm:"bigint;not null;default:0"`
}

func (WischoicerIdentityTransition) TableName() string { return "wischoicer_identity_transitions" }

var (
	// ErrIdentityNotFound 表示三元组查不到身份行（含重绑后的旧三元组）。
	ErrIdentityNotFound = errors.New("identity not found")
	// ErrStalePersonalTransition 表示主体已确认企业终态后收到个人请求，
	// 包括曾成功旧操作的重放（RFC v4：无条件 409）。
	ErrStalePersonalTransition = errors.New("stale personal transition")
	// ErrMigrationCachePending 表示数据库事务已提交，但提交后缓存发布未确认：
	// 调用方按 503 处理且不得落本地；同操作重放只重验并补发布，不重复升版。
	ErrMigrationCachePending = errors.New("migration committed but cache publish not confirmed")
)

// PinnedTokenDetail 是 409 PINNED_TOKEN_GROUP 的 details[] 条目：只列 token id
// 与分组，绝不含 Key（RFC v2 §2）。
type PinnedTokenDetail struct {
	TokenID   int    `json:"tokenId"`
	UserGroup string `json:"userGroup"`
}

// PinnedTokenGroupError 携带阻断 Key 清单的 409 错误。
type PinnedTokenGroupError struct {
	Details []PinnedTokenDetail
}

func (e *PinnedTokenGroupError) Error() string {
	return fmt.Sprintf("pinned token group: %d token(s)", len(e.Details))
}

// ManagedIdentityMigrationResult 是 PUT 的回显数据；ID 保持字符串域与请求一致。
type ManagedIdentityMigrationResult struct {
	CloudID          string
	UserID           int
	TokenID          int
	Phase            string
	OperationID      string
	TargetGroup      string
	PreviousGroup    string
	AuthVersion      int64
	IsChanged        bool
	EnterpriseDetach bool
}

func transitionTargetGroup(phase string) (string, bool) {
	switch phase {
	case TransitionPhasePersonal:
		return TransitionPersonalTargetGroup, true
	case TransitionPhaseEnterprise:
		return ManagedGroup, true
	}
	return "", false
}

// validTransitionOperationID 收紧 operation_id：非空、可打印、限长。UUID 格式
// 由调用方（user 侧）生成，这里只挡明显非法值。
func validTransitionOperationID(operationID string) bool {
	if operationID == "" || len(operationID) > transitionOperationIDMaxLen || !utf8.ValidString(operationID) {
		return false
	}
	return strings.TrimSpace(operationID) == operationID && strings.IndexFunc(operationID, func(r rune) bool {
		return r < 0x20 || r == 0x7f
	}) < 0
}

// pinnedTokensOnGroup 查「可用且钉在指定分组」的自建 Key：未软删、hidden=false、
// 启用且未过期、group 等于该用户当前分组。空分组（跟随用户）、异组、auto、
// hidden、停用、过期、软删都不阻断（RFC v2 §2 pinned 口径）。group 是保留字，
// 按方言引号引用（commonGroupCol 由 InitCol 按库型设置）。
func pinnedTokensOnGroup(tx *gorm.DB, userID int, group string, now int64) ([]PinnedTokenDetail, error) {
	var tokens []Token
	err := tx.Where(fmt.Sprintf("user_id = ? AND hidden = false AND status = ? AND %s = ? "+
		"AND (expired_time = -1 OR expired_time > ?)", commonGroupCol),
		userID, common.TokenStatusEnabled, group, now).
		Order("id ASC").Limit(64).Find(&tokens).Error
	if err != nil {
		return nil, err
	}
	details := make([]PinnedTokenDetail, 0, len(tokens))
	for _, token := range tokens {
		details = append(details, PinnedTokenDetail{TokenID: token.Id, UserGroup: token.Group})
	}
	return details, nil
}

// twoTableGroupsConsistent 校验阶段行与两表实际分组一致：阶段落库后两表被外部
// 改动（人工改组、订阅升组等）即视为阶段与实际数据冲突，拒绝重放。
func twoTableGroupsConsistent(user *User, identity *WischoicerIdentity, target string) bool {
	return user.Group == target && identity.UserGroup == target
}

// MigrateManagedIdentity 是 T10 主体转换的唯一入口（RFC v4 P1-1/P1-2）。
//
// 锁序：身份行 → 用户行（与 UpdateCredentials、detach 一致）。锁内读取阶段行，
// 先判当前阶段再判重放；并发首次写由 cloud_id 主键兜底，已有行用旧阶段与旧
// 操作做 CAS，影响行数异常整笔回滚。SQLite 无 FOR UPDATE，写冲突回滚后由
// 调用方重试收敛（单写者模型下冲突方失败，不会双写）。
//
// 个人分支只置两表个人组，实际改组才升版；仍拦可用且钉住原组的自建 Key。
// 企业分支在同一事务完成剥离（改名、停普通 Key、删 PAT、清绑定与会话）、
// 两表企业组、一次升版与企业终态；即使原组已是企业组也完成首次剥离。
func MigrateManagedIdentity(cloudID string, userID, tokenID int, operationID, phase, userGroup string) (*ManagedIdentityMigrationResult, error) {
	// 只处理 T10 原始裸键：不对 u:、e:、p: 复合键执行转换（RFC v4）。
	if !legacyCloudIDPattern.MatchString(cloudID) || userID <= 0 || tokenID <= 0 {
		return nil, ErrInvalidIdentity
	}
	if !validTransitionOperationID(operationID) {
		return nil, ErrInvalidIdentity
	}
	target, ok := transitionTargetGroup(phase)
	if !ok || userGroup != target {
		// phase 与批准目标组不符：拒绝（配置口径固定的「停跑」对客形态）。
		return nil, ErrInvalidIdentity
	}

	result := &ManagedIdentityMigrationResult{
		CloudID:     cloudID,
		UserID:      userID,
		TokenID:     tokenID,
		Phase:       phase,
		OperationID: operationID,
		TargetGroup: target,
	}
	err := DB.Transaction(func(tx *gorm.DB) error {
		// 1. 锁身份行：三元组不匹配（缺失或重绑）一律 404。
		var owner WischoicerIdentity
		if err := lockForUpdate(tx).
			Where("cloud_id = ? AND user_id = ? AND token_id = ?", cloudID, userID, tokenID).
			First(&owner).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrIdentityNotFound
			}
			return err
		}
		if owner.RevokedAt != 0 {
			return ErrIdentityConflict
		}
		// 2. 锁用户行并复核 Resolve（身份、用户态、系统 Key 全部过一遍）。
		if err := lockForUpdate(tx).Select("*").Where("id = ?", userID).First(&User{}).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrIdentityConflict
			}
			return err
		}
		user, _, err := owner.Resolve(tx)
		if err != nil {
			return ErrIdentityConflict
		}
		result.PreviousGroup = user.Group
		now := common.GetTimestamp()

		// 3. 锁内读阶段行，先判阶段再判重放。
		var record WischoicerIdentityTransition
		readErr := tx.Where("cloud_id = ?", cloudID).First(&record).Error
		hasRecord := false
		switch {
		case errors.Is(readErr, gorm.ErrRecordNotFound):
		case readErr != nil:
			return readErr
		default:
			hasRecord = true
		}

		if hasRecord {
			// 先判当前阶段，再判重放（RFC v4）。
			if record.Phase == TransitionPhaseEnterprise && phase == TransitionPhasePersonal {
				// 企业终态后收到个人请求：无条件 409，包括曾成功旧操作的重放。
				return ErrStalePersonalTransition
			}
			sameOperation := record.OperationID == operationID &&
				record.UserID == userID && record.TokenID == tokenID &&
				record.TargetGroup == target
			if phase == TransitionPhaseEnterprise && record.Phase == TransitionPhasePersonal {
				// PERSONAL 阶段的新企业操作：原子推进到 ENTERPRISE（见下方
				// advanceToEnterprise），不得被「不同操作」检查挡住。
			} else if !sameOperation {
				// 不同操作不得覆盖已确认记录；同操作异参同样拒绝。
				return ErrIdentityConflict
			} else {
				// 幂等确认：校验现态后不重写、不重复剥离、不重复升版。
				if !twoTableGroupsConsistent(user, &owner, record.TargetGroup) {
					return ErrIdentityConflict
				}
				result.AuthVersion = record.AuthVersion
				result.IsChanged = false
				return nil
			}
		}

		if phase == TransitionPhasePersonal {
			// 首次个人转换：即使目标组已相同也记阶段；实际改组才升版。
			if user.Group != target {
				pins, err := pinnedTokensOnGroup(tx, userID, user.Group, now)
				if err != nil {
					return err
				}
				if len(pins) > 0 {
					return &PinnedTokenGroupError{Details: pins}
				}
			}
			if user.Group != target {
				if err := tx.Model(&User{}).
					Where("id = ? AND role = ? AND status = ?", userID, common.RoleCommonUser, common.UserStatusEnabled).
					Update("group", target).Error; err != nil {
					return err
				}
			}
			if owner.UserGroup != target {
				if err := tx.Model(&WischoicerIdentity{}).
					Where("cloud_id = ?", cloudID).
					Update("user_group", target).Error; err != nil {
					return err
				}
			}
			var version int64
			if user.Group != target || owner.UserGroup != target {
				// 实际改组才升版（重放确认时不重复升版）。
				v, err := IncrementUserAuthVersionWithTx(tx, userID)
				if err != nil {
					return err
				}
				version = v
			} else {
				version = user.AuthVersion
			}
			record = WischoicerIdentityTransition{
				CloudID:     cloudID,
				UserID:      userID,
				TokenID:     tokenID,
				Phase:       TransitionPhasePersonal,
				OperationID: operationID,
				TargetGroup: target,
				AuthVersion: version,
				CreatedAt:   now,
				UpdatedAt:   now,
			}
			if err := tx.Create(&record).Error; err != nil {
				return err
			}
			result.AuthVersion = version
			result.IsChanged = user.Group != target
			return nil
		}

		// 首次企业转换（或 PERSONAL 阶段原子推进）：同一事务完成剥离、两表
		// 企业组、一次升版与企业终态；任一步失败整体回滚。剥离步骤不升版
		//（bumpAuthVersion=false），整个企业转换只随置组升一次版。
		touched, err := detachEnterprisePersonalCredentialsWithTx(tx, cloudID, userID, tokenID, false)
		if err != nil {
			return err
		}
		result.EnterpriseDetach = true
		if user.Group != target || owner.UserGroup != target {
			if err := tx.Model(&User{}).
				Where("id = ? AND role = ? AND status = ?", userID, common.RoleCommonUser, common.UserStatusEnabled).
				Update("group", target).Error; err != nil {
				return err
			}
			if err := tx.Model(&WischoicerIdentity{}).
				Where("cloud_id = ?", cloudID).
				Update("user_group", target).Error; err != nil {
				return err
			}
		}
		version, err := IncrementUserAuthVersionWithTx(tx, userID)
		if err != nil {
			return err
		}
		if hasRecord {
			// PERSONAL 阶段原子推进：CAS 把旧阶段行改成企业终态（旧阶段与旧
			// 操作做条件写，影响行数异常整笔回滚——RFC v4）。
			cas := tx.Model(&WischoicerIdentityTransition{}).
				Where("cloud_id = ? AND phase = ? AND operation_id = ?", cloudID, record.Phase, record.OperationID).
				Updates(map[string]any{
					"phase":        TransitionPhaseEnterprise,
					"operation_id": operationID,
					"target_group": target,
					"auth_version": version,
					"updated_at":   now,
				})
			if cas.Error != nil {
				return cas.Error
			}
			if cas.RowsAffected != 1 {
				return ErrIdentityConflict
			}
		} else {
			record = WischoicerIdentityTransition{
				CloudID:     cloudID,
				UserID:      userID,
				TokenID:     tokenID,
				Phase:       TransitionPhaseEnterprise,
				OperationID: operationID,
				TargetGroup: target,
				AuthVersion: version,
				CreatedAt:   now,
				UpdatedAt:   now,
			}
			if err := tx.Create(&record).Error; err != nil {
				return err
			}
		}
		result.AuthVersion = version
		// 企业终态下的 isChanged 按两表任一实际写入计（含首次剥离的凭据清理）。
		result.IsChanged = user.Group != target || owner.UserGroup != target || len(touched) > 0
		result.PreviousGroup = user.Group
		return nil
	})
	if err != nil {
		// SQLite 无 FOR UPDATE：唯一键冲突 / 写锁冲突按原样上抛，调用方重放收敛。
		return nil, err
	}

	// 提交后处理（RFC v3 PR-B）：无论是否变组都清托管组缓存并发布用户认证缓存；
	// 发布未确认返回 503（库内已变，调用方不得落本地），同操作重放补发布。
	invalidateManagedGroupsCache()
	if err := PublishUserAuthCache(userID); err != nil {
		return result, ErrMigrationCachePending
	}
	if result.EnterpriseDetach {
		// 企业分支还须失效用户令牌缓存，未确认同样 503。
		if err := InvalidateUserTokensCache(userID); err != nil {
			return result, ErrMigrationCachePending
		}
	}
	if result.IsChanged {
		// 变组时独立尝试撤会话：缓存发布报错也不跳过；失败记 Warn 并告警，
		// 发布成功仍回 200。重放不全撤，以免踢掉变组后新登录的会话。
		if _, err := RevokeAllUserSessions(userID, "wischoicer_managed_group_changed"); err != nil {
			common.SysError(common.LogText("wischoicer identity migration: revoke sessions failed "+
				"(alarm): cloud_id=%s user_id=%d err=%s", cloudID, userID, err.Error()))
		}
		common.SysLog(common.LogText("wischoicer identity migration: group changed cloud_id=%s "+
			"user_id=%d from=%s to=%s operation_id=%s phase=%s", cloudID, userID,
			result.PreviousGroup, result.TargetGroup, operationID, phase))
	}
	return result, nil
}

// GetManagedIdentityMigration 是同路径只读 GET：返回当前阶段、最近操作与实际
// 两表分组。三元组须与本地匹配（缺失或重绑 404）；已撤销身份拒绝只读对账
// 与 PUT 同口径。无阶段记录时 phase / operationId 为空串、authVersion 为 0。
func GetManagedIdentityMigration(cloudID string, userID, tokenID int) (*ManagedIdentityMigrationResult, error) {
	if !legacyCloudIDPattern.MatchString(cloudID) || userID <= 0 || tokenID <= 0 {
		return nil, ErrInvalidIdentity
	}
	var owner WischoicerIdentity
	err := DB.Where("cloud_id = ? AND user_id = ? AND token_id = ?", cloudID, userID, tokenID).First(&owner).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrIdentityNotFound
	}
	if err != nil {
		return nil, err
	}
	if owner.RevokedAt != 0 {
		return nil, ErrIdentityConflict
	}
	var user User
	if err := DB.First(&user, userID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrIdentityConflict
		}
		return nil, err
	}
	result := &ManagedIdentityMigrationResult{
		CloudID:       cloudID,
		UserID:        userID,
		TokenID:       tokenID,
		PreviousGroup: user.Group,
		TargetGroup:   owner.UserGroup,
	}
	var record WischoicerIdentityTransition
	readErr := DB.Where("cloud_id = ?", cloudID).First(&record).Error
	switch {
	case errors.Is(readErr, gorm.ErrRecordNotFound):
	case readErr != nil:
		return nil, readErr
	default:
		if record.UserID != userID || record.TokenID != tokenID {
			// 阶段行与三元组不符：阶段与实际数据冲突。
			return nil, ErrIdentityConflict
		}
		result.Phase = record.Phase
		result.OperationID = record.OperationID
		result.TargetGroup = record.TargetGroup
		result.AuthVersion = record.AuthVersion
	}
	return result, nil
}
