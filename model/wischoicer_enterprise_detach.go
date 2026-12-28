package model

import (
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// DetachEnterprisePersonalCredentials 把存量企业主 New API 账户转为企业托管户（#115 T10）：
//   - 将原账户用户名改名为 ent_<org_id>（20 字符，幂等）以腾出自然人用户名给后续同名个人账户开户；
//   - 停用该账户自建的普通 API Key（hidden=false），保留系统 Key（hidden=true）与受管子 Key 原权限，
//     历史消费记录与日志一行不删；同步清 token / 用户认证缓存，使旧普通 Key 立即无法扣费。
//   - 解除全部第三方登录绑定、Passkey、个人邮箱与邮箱找回渠道，撤销个人访问令牌与会话；
//     不触碰余额 quota / used_quota、用户分组、系统 Key 与 wischoicer_identities 映射。
//
// 内部入口独占（X-Wischoicer-Identity-Token），幂等：重复调用只补做尚未清理的部分。
// 不使用 User.delete / HardDelete——那会删除用户本体与系统 Key。
func DetachEnterprisePersonalCredentials(cloudID string, userID int, tokenID int) error {
	orgID := strings.TrimPrefix(cloudID, "e:")
	if !legacyCloudIDPattern.MatchString(orgID) || userID <= 0 || tokenID <= 0 {
		return ErrInvalidIdentity
	}
	targetUsername := "ent_" + orgID
	var touchedTokens []Token
	err := DB.Transaction(func(tx *gorm.DB) error {
		var owner WischoicerIdentity
		if err := lockForUpdate(tx).Where("cloud_id = ? AND user_id = ? AND token_id = ?", cloudID, userID, tokenID).First(&owner).Error; err != nil {
			return err
		}
		var user User
		if err := tx.First(&user, userID).Error; err != nil {
			return err
		}
		if user.Role != common.RoleCommonUser {
			return ErrIdentityConflict
		}
		if user.Username != targetUsername {
			var occupied int64
			if err := tx.Unscoped().Model(&User{}).Where("username = ? AND id <> ?", targetUsername, userID).Count(&occupied).Error; err != nil {
				return err
			}
			if occupied > 0 {
				return ErrIdentityConflict
			}
		}
		if err := tx.Unscoped().Select("id", commonKeyCol).
			Where("user_id = ? AND hidden = false AND status <> ?", userID, common.TokenStatusDisabled).
			Find(&touchedTokens).Error; err != nil {
			return err
		}
		if len(touchedTokens) > 0 {
			if err := tx.Model(&Token{}).
				Where("user_id = ? AND hidden = false AND status <> ?", userID, common.TokenStatusDisabled).
				Update("status", common.TokenStatusDisabled).Error; err != nil {
				return err
			}
		}
		if _, err := DeleteUserAccessTokensWithTx(tx, userID); err != nil {
			return err
		}
		if err := deleteUserOAuthBindingsByUserId(tx, userID); err != nil {
			return err
		}
		if err := releaseAllExternalIdentitiesWithTx(tx, userID); err != nil {
			return err
		}
		for _, model := range []any{
			&PasskeyCredential{},
			&TwoFABackupCode{},
			&TwoFA{},
			&UserSession{},
			&AuthFlow{},
		} {
			if err := tx.Unscoped().Where("user_id = ?", userID).Delete(model).Error; err != nil {
				return err
			}
		}
		changes := map[string]any{
			"username":                   targetUsername,
			"email":                      "",
			"github_id":                  "",
			"discord_id":                 "",
			"oidc_id":                    "",
			"wechat_id":                  "",
			"telegram_id":                "",
			"linux_do_id":                "",
			"access_token":               nil,
			"access_token_created_at":    nil,
		}
		if err := tx.Model(&User{}).Where("id = ?", userID).Updates(changes).Error; err != nil {
			return err
		}
		if _, err := IncrementUserAuthVersionWithTx(tx, userID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrInvalidIdentity
		}
		return err
	}
	if err := PublishUserAuthCache(userID); err != nil {
		return err
	}
	if err := InvalidateUserTokensCache(userID); err != nil {
		return err
	}
	_, _ = RevokeAllUserSessions(userID, "enterprise_personal_credentials_detached")
	return nil
}
