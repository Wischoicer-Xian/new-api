package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"strings"
	"testing"
)

func TestManagedIdentityOwnership(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
	const uid = "abdef12345678901"
	const name = "managed-isolation"
	const password = "original-long-password-kept"
	token, err := ProvisionWischoicer(uid, name, password)
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id = ?", uid).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, token.Id)
		DB.Unscoped().Delete(&User{}, token.UserId)
	})
	require.True(t, token.Hidden)
	require.Empty(t, token.Group)
	var user User
	require.NoError(t, DB.First(&user, token.UserId).Error)
	assert.Equal(t, ManagedGroup, user.Group)
	assert.Equal(t, common.RoleCommonUser, user.Role)
	assert.True(t, common.ValidatePasswordAndHash(password, user.Password))
	retry, err := ProvisionWischoicer(uid, name, password)
	require.NoError(t, err)
	assert.Equal(t, token.Id, retry.Id)
	_, err = ProvisionWischoicer("abdef12345678902", name, password)
	assert.ErrorIs(t, err, ErrIdentityConflict)
	_, err = ProvisionWischoicer(uid, name, "different-password")
	assert.ErrorIs(t, err, ErrIdentityConflict)
	require.NoError(t, DB.Model(&user).Update("role", common.RoleAdminUser).Error)
	_, err = ProvisionWischoicer(uid, name, password)
	assert.ErrorIs(t, err, ErrIdentityConflict)
}

func TestManagedSignupLimits(t *testing.T) {
	assert.True(t, ValidSignup(strings.Repeat("中", 20), strings.Repeat("x", 64)))
	assert.False(t, ValidSignup(strings.Repeat("中", 21), "abcdefgh"))
	assert.False(t, ValidSignup("ab", "1234567"))
	assert.False(t, ValidSignup("ab", strings.Repeat("中", 25)))
	assert.True(t, ValidSignup("ab", strings.Repeat("中", 24)))
	assert.False(t, ValidSignup("ab", strings.Repeat("x", 65)))
}

func TestManagedIdentityRollsBackIfOwnerWriteFails(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}))
	const name = "rollback-owner"
	const uid = "abd00123456789ab"
	const hook = "test:reject_identity"
	require.NoError(t, DB.Callback().Create().Before("gorm:create").Register(hook, func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*WischoicerIdentity); ok {
			tx.AddError(ErrIdentityConflict)
		}
	}))
	t.Cleanup(func() { DB.Callback().Create().Remove(hook) })
	var before, after int64
	require.NoError(t, DB.Model(&Token{}).Count(&before).Error)
	token, err := ProvisionWischoicer(uid, name, "not-a-user-secret")
	require.ErrorIs(t, err, ErrIdentityConflict)
	require.Nil(t, token)
	require.NoError(t, DB.Model(&Token{}).Count(&after).Error)
	assert.Equal(t, before, after, "no hidden token after rollback")
	require.NoError(t, DB.Model(&User{}).Where("username=?", name).Count(&after).Error)
	assert.Zero(t, after, "no orphan user after rollback")
}

func TestManagedCredentialsRequireOwnership(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&User{}, &Token{}, &WischoicerIdentity{}, &UserAccessToken{}))
	const cloud = "1234567890abcdef"
	token, err := ProvisionWischoicer(cloud, "managed-update", "original-password")
	require.NoError(t, err)
	t.Cleanup(func() {
		DB.Where("cloud_id=?", cloud).Delete(&WischoicerIdentity{})
		DB.Unscoped().Delete(&Token{}, token.Id)
		DB.Unscoped().Delete(&User{}, token.UserId)
	})
	id := WischoicerIdentity{CloudID: cloud, TokenID: token.Id, UserID: token.UserId}
	wrong := id
	wrong.TokenID++
	require.Error(t, wrong.UpdateCredentials("", true))
	require.Error(t, id.UpdateCredentials("short", false))
	require.NoError(t, id.UpdateCredentials("changed-password", false))
	u, _, err := id.Resolve(DB)
	require.NoError(t, err)
	require.True(t, common.ValidatePasswordAndHash("changed-password", u.Password))
	require.NoError(t, id.UpdateCredentials("", true))
	require.NoError(t, id.UpdateCredentials("", true))
	require.Error(t, id.UpdateCredentials("another-password", false))
	require.NoError(t, DB.First(&token, token.Id).Error)
	require.Equal(t, common.TokenStatusDisabled, token.Status)
}
