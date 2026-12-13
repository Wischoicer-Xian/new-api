package model

import (
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const ManagedGroup = "知言云策"

var (
	ErrIdentityConflict = errors.New("identity conflict")
	ErrInvalidIdentity  = errors.New("invalid identity")
	cloudIDPattern      = regexp.MustCompile("^[0-9a-f]{16}$")
)

type WischoicerIdentity struct {
	CloudID   string `json:"cloud_id" gorm:"type:varchar(16);primaryKey"`
	UserID    int    `json:"user_id" gorm:"not null;uniqueIndex"`
	TokenID   int    `json:"token_id" gorm:"not null;uniqueIndex"`
	CreatedAt int64  `json:"-"`
	RevokedAt int64  `json:"-" gorm:"not null;default:0"`
}

func ValidSignup(username, password string) bool {
	n := utf8.RuneCountInString(username)
	return utf8.ValidString(username) && n >= 2 && n <= 20 && username == strings.TrimSpace(username) && validSignupPassword(password)
}

func validSignupPassword(password string) bool {
	return strings.TrimSpace(password) != "" && common.ValidateNewAccountPassword(password) == nil &&
		utf8.RuneCountInString(password) <= 64 && len(password) <= 72
}

func (id *WischoicerIdentity) Resolve(tx *gorm.DB) (*User, *Token, error) {
	if !cloudIDPattern.MatchString(id.CloudID) || id.UserID <= 0 || id.TokenID <= 0 {
		return nil, nil, ErrInvalidIdentity
	}
	var owner WischoicerIdentity
	if err := tx.Where("cloud_id = ? AND user_id = ? AND token_id = ?", id.CloudID, id.UserID, id.TokenID).First(&owner).Error; err != nil {
		return nil, nil, err
	}
	var user User
	if err := tx.First(&user, id.UserID).Error; err != nil {
		return nil, nil, err
	}
	if owner.RevokedAt != 0 || user.Status != common.UserStatusEnabled || user.Role != common.RoleCommonUser || user.Group != ManagedGroup {
		return nil, nil, ErrIdentityConflict
	}
	var token Token
	if err := tx.Where("id = ? AND user_id = ?", id.TokenID, id.UserID).First(&token).Error; err != nil {
		return nil, nil, err
	}
	if !token.Hidden || token.Status != common.TokenStatusEnabled || token.Group != "" || token.ExpiredTime != -1 || token.Key == "" {
		return nil, nil, ErrIdentityConflict
	}
	return &user, &token, nil
}

func ProvisionWischoicer(cloudID, username, password string) (*Token, error) {
	if !cloudIDPattern.MatchString(cloudID) || !ValidSignup(username, password) {
		return nil, ErrInvalidIdentity
	}
	var result *Token
	err := DB.Transaction(func(tx *gorm.DB) error {
		var existing WischoicerIdentity
		err := tx.Where("cloud_id = ?", cloudID).First(&existing).Error
		if err == nil {
			user, token, err := existing.Resolve(tx)
			if err != nil {
				return err
			}
			if user.Username != username || !common.ValidatePasswordAndHash(password, user.Password) {
				return ErrIdentityConflict
			}
			result = token
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		var count int64
		if err = tx.Unscoped().Model(&User{}).Where("LOWER(username) = LOWER(?) OR LOWER(email) = LOWER(?)", username, username).Count(&count).Error; err != nil {
			return err
		}
		if count != 0 {
			return ErrIdentityConflict
		}
		user := User{Username: username, DisplayName: username, Password: password, Group: ManagedGroup, Role: common.RoleCommonUser, Status: common.UserStatusEnabled}
		if err = user.InsertWithTx(tx, 0); err != nil {
			return err
		}
		key, err := common.GenerateKey()
		if err != nil {
			return err
		}
		now := common.GetTimestamp()
		result = &Token{UserId: user.Id, Key: key, Status: common.TokenStatusEnabled, Hidden: true, Name: "知言云策系统账号", UnlimitedQuota: true, ExpiredTime: -1, CreatedTime: now, AccessedTime: now}
		if err = tx.Create(result).Error; err != nil {
			return err
		}
		return tx.Create(&WischoicerIdentity{CloudID: cloudID, UserID: user.Id, TokenID: result.Id}).Error
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (id *WischoicerIdentity) UpdateCredentials(password string, revoke bool) error {
	if !revoke && !validSignupPassword(password) {
		return ErrInvalidIdentity
	}
	err := DB.Transaction(func(tx *gorm.DB) error {
		var owner WischoicerIdentity
		if err := lockForUpdate(tx).Where("cloud_id=? AND user_id=? AND token_id=?", id.CloudID, id.UserID, id.TokenID).First(&owner).Error; err != nil {
			return err
		}
		if revoke && owner.RevokedAt > 0 {
			return nil
		}
		user, _, err := owner.Resolve(tx)
		if err != nil {
			return err
		}
		changes := map[string]any{}
		if revoke {
			if err := tx.Model(&owner).Update("revoked_at", common.GetTimestamp()).Error; err != nil {
				return err
			}
			if err := tx.Model(&Token{}).Where("user_id = ?", id.UserID).Update("status", common.TokenStatusDisabled).Error; err != nil {
				return err
			}
			if _, err := DeleteUserAccessTokensWithTx(tx, id.UserID); err != nil {
				return err
			}
			changes["status"] = common.UserStatusDisabled
			changes["access_token"] = nil
		} else {
			if common.ValidatePasswordAndHash(password, user.Password) {
				return nil
			}
			hash, err := common.HashAccountPassword(password)
			if err != nil {
				return err
			}
			changes["password"] = hash
		}
		if _, err := IncrementUserAuthVersionWithTx(tx, id.UserID); err != nil {
			return err
		}
		result := tx.Model(&User{}).Where("id=? AND role=? AND status=?", id.UserID, common.RoleCommonUser, common.UserStatusEnabled).Updates(changes)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrIdentityConflict
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := PublishUserAuthCache(id.UserID); err != nil {
		return err
	}
	if revoke {
		return InvalidateUserTokensCache(id.UserID)
	}
	return nil
}
