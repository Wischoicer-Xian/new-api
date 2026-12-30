package model

import (
	"errors"
	"fmt"
	"strconv"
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
// 一行阶段）；user_id / token_id 记录登记时的三元组：重绑后带旧三元组的请求在
// 身份行锁处 404，带新三元组的请求则因阶段行仍是旧三元组而 409（阶段与实际
// 数据冲突）。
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
	// ErrMigrationCachePending 表示数据库事务已提交，但提交后的缓存动作（用户
	// 认证缓存发布 / 令牌缓存失效）有未确认项，错误链带出各项原因：调用方按
	// 503 处理且不得落本地；同操作重放只重验并补缓存，不重复升版。
	ErrMigrationCachePending = errors.New("migration committed but cache publish not confirmed")
)

// PinnedTokenDetail 是 409 PINNED_TOKEN_GROUP 的 details[] 条目：只列 token id
// （字符串域，与端点其余 ID 同域）与分组，绝不含 Key（RFC v2 §2）。
type PinnedTokenDetail struct {
	TokenID   string `json:"tokenId"`
	UserGroup string `json:"userGroup"`
}

// PinnedTokenGroupError 携带阻断 Key 清单的 409 错误。
type PinnedTokenGroupError struct {
	Details []PinnedTokenDetail
}

func (e *PinnedTokenGroupError) Error() string {
	return fmt.Sprintf("pinned token group: %d token(s)", len(e.Details))
}

// ManagedIdentityMigrationResult 是 PUT / GET 的回显数据；ID 保持字符串域与
// 请求一致。Phase 是阶段行的已确认阶段；IdentityGroup 是
// wischoicer_identities.user_group 的实际落库值（区别于 TargetGroup 这个操作
// 目标：GET 在两表被外部改动后仍回实际分组）。EnterpriseDetach 只说明本次
// 调用是否实际执行了企业剥离（重放确认为 false）——提交后是否失效令牌缓存
// 按 Phase 判定，不看它。
type ManagedIdentityMigrationResult struct {
	CloudID          string
	UserID           int
	TokenID          int
	Phase            string
	OperationID      string
	TargetGroup      string
	IdentityGroup    string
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
		details = append(details, PinnedTokenDetail{TokenID: strconv.Itoa(token.Id), UserGroup: token.Group})
	}
	return details, nil
}

// twoTableGroupsConsistent 校验两表实际分组是否都等于阶段行的登记目标：阶段落库后
// 两表被外部改动（人工改组、订阅升组等）即视为阶段与实际数据冲突。
func twoTableGroupsConsistent(user *User, identity *WischoicerIdentity, target string) bool {
	return user.Group == target && identity.UserGroup == target
}

// MigrateManagedIdentity 是 T10 主体转换的唯一入口（RFC v4 P1-1/P1-2）。
//
// 锁序：身份行 → 用户行（与 UpdateCredentials、detach 一致）。锁内读取阶段行，
// 先判当前阶段（企业终态后的个人请求无条件拒绝），再校验登记与现态自洽
// （登记阶段合法、登记目标符合该阶段、两表实际值等于登记目标、阶段行三元组即
// 当前三元组），之后才分流重放或推进；并发首次写由 cloud_id 主键兜底，已有行用
// 旧阶段与旧操作做 CAS，影响行数异常整笔回滚。SQLite 无 FOR UPDATE，写冲突回滚
// 后由调用方重试收敛（单写者模型下冲突方失败，不会双写）。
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
			// 身份、用户态、系统 Key 不符是 409；数据库读失败原样上抛，由调用方按
			// 503 重放收敛——折叠成 409 会被当成终态冲突。
			if errors.Is(err, ErrInvalidIdentity) || errors.Is(err, ErrIdentityConflict) ||
				errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrIdentityConflict
			}
			return err
		}
		result.PreviousGroup = user.Group
		now := common.GetTimestamp()

		// 3. 锁内读阶段行：有记录时先判阶段、再校验登记与现态自洽，最后分流。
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
			// 登记与现态必须自洽，重放与推进共用同一道闸（RFC v4 兜底行：阶段不符、
			// 重绑 → 拒绝且零写入）。Resolve 只证明两表彼此一致，不证明它们符合已
			// 登记的阶段，所以逐项校验：登记阶段合法、登记目标符合该阶段、两表
			// 实际分组都等于登记目标、阶段行三元组即当前三元组（身份行已锁，等价于
			// 按旧三元组做 CAS）。缺一即冲突，推进分支不得在冲突的现态上剥离。
			if registeredTarget, ok := transitionTargetGroup(record.Phase); !ok ||
				record.TargetGroup != registeredTarget ||
				!twoTableGroupsConsistent(user, &owner, record.TargetGroup) ||
				record.UserID != userID || record.TokenID != tokenID {
				return ErrIdentityConflict
			}
			sameOperation := record.OperationID == operationID && record.TargetGroup == target
			if phase == TransitionPhaseEnterprise && record.Phase == TransitionPhasePersonal &&
				record.OperationID != operationID {
				// PERSONAL 阶段的新企业操作：原子推进到 ENTERPRISE（见下方企业
				// 分支），不得被「不同操作不得覆盖」检查挡住。
			} else if !sameOperation {
				// 不同操作不得覆盖已确认记录；同操作异参（含沿用原操作 ID 换
				// 阶段）同样拒绝。
				return ErrIdentityConflict
			} else {
				// 幂等确认：现态已在上面校验，不重写、不重复剥离、不重复升版。
				// 回显与提交后动作都以阶段行的已确认阶段为准。
				result.Phase = record.Phase
				result.AuthVersion = record.AuthVersion
				result.IsChanged = false
				result.IdentityGroup = owner.UserGroup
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
			identityGroup := owner.UserGroup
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
				identityGroup = target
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
			result.IdentityGroup = identityGroup
			return nil
		}

		// 首次企业转换（或 PERSONAL 阶段原子推进）：同一事务完成剥离、两表
		// 企业组、一次升版与企业终态；任一步失败整体回滚。剥离步骤不升版
		//（bumpAuthVersion=false），整个企业转换只随置组升一次版。
		if _, err := detachEnterprisePersonalCredentialsWithTx(tx, cloudID, userID, tokenID, false); err != nil {
			return err
		}
		result.EnterpriseDetach = true
		identityGroup := owner.UserGroup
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
			identityGroup = target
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
		// 企业终态转换（非重放）一律视为变更：剥离（改名、停普通 Key、删 PAT、
		// 清绑定与会话）即使两表早已是企业组、无自建 Key 也实际执行了，且升版
		// 已发生，调用方必须按变更处理。
		result.IsChanged = true
		result.PreviousGroup = user.Group
		result.IdentityGroup = identityGroup
		return nil
	})
	if err != nil {
		// SQLite 无 FOR UPDATE：唯一键冲突 / 写锁冲突按原样上抛，调用方重放收敛。
		return nil, err
	}

	// 提交后处理（RFC v3 PR-B 保留条款、RFC v4 P1-2）：提交后动作各自独立尝试、
	// 互不短路——清托管组缓存；发布用户认证缓存；已确认处于企业终态时失效用户
	// 令牌缓存；变组时撤会话。缓存链路的未确认项汇总后返回 503 语义（库内已
	// 变，调用方不得落本地，同操作重放补缓存且不重复升版）；撤会话独立于缓存
	// 链路，发布报错也不跳过，其自身失败只记 Warn 告警、不影响成败判定（重放
	// 不重撤，以免踢掉变组后新登录的会话）。
	invalidateManagedGroupsCache()
	var unconfirmed error
	if err := PublishUserAuthCache(userID); err != nil {
		unconfirmed = errors.Join(unconfirmed, fmt.Errorf("publish user auth cache: %w", err))
	}
	if result.Phase == TransitionPhaseEnterprise {
		// 按已确认的企业阶段决定，不依赖本次是否执行剥离：企业同操作重放
		// 不重做剥离，但令牌缓存失效未确认时同样要补做并返回 503。
		if err := InvalidateUserTokensCache(userID); err != nil {
			unconfirmed = errors.Join(unconfirmed, fmt.Errorf("invalidate user tokens cache: %w", err))
		}
	}
	if result.IsChanged {
		if _, err := RevokeAllUserSessions(userID, "wischoicer_managed_group_changed"); err != nil {
			common.SysWarn(common.LogText("wischoicer identity migration: revoke sessions failed "+
				"(alarm): cloud_id=%s user_id=%d err=%s", cloudID, userID, err.Error()))
		}
		common.SysLog(common.LogText("wischoicer identity migration: group changed cloud_id=%s "+
			"user_id=%d from=%s to=%s operation_id=%s phase=%s", cloudID, userID,
			result.PreviousGroup, result.TargetGroup, operationID, phase))
	}
	if unconfirmed != nil {
		return result, fmt.Errorf("%w: %w", ErrMigrationCachePending, unconfirmed)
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
		IdentityGroup: owner.UserGroup,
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
		// TargetGroup 是操作目标（最近一次批准的目标组）；IdentityGroup 保持
		// 身份表实际落库值——两表被外部改动后 GET 仍回真实分组。
		result.TargetGroup = record.TargetGroup
		result.AuthVersion = record.AuthVersion
	}
	return result, nil
}
