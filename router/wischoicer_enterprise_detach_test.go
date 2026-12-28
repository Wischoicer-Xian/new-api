package router

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

// TestEnterpriseDetachPersonalCredentials 钉住 #115 AC3/AC4：自建普通 Key 停用且缓存失效，
// 系统 Key 与受管子 Key 保持原权限，第三方绑定 / Passkey / 邮箱 / 个人访问令牌全部清理，
// 余额、分组与 wischoicer_identities 映射不动，重复调用幂等。
func TestEnterpriseDetachPersonalCredentials(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, model.DB.AutoMigrate(
		&model.User{}, &model.Token{}, &model.WischoicerIdentity{},
		&model.UserOAuthBinding{}, &model.PasskeyCredential{}, &model.UserAccessToken{},
		&model.ExternalIdentityClaim{},
		&model.TwoFA{}, &model.TwoFABackupCode{}, &model.UserSession{}, &model.AuthFlow{},
	))
	gin.SetMode(gin.TestMode)

	const cloudID = "1234567890abcdef"
	const password = "detach-password"

	systemToken, err := model.ProvisionWischoicer(cloudID, "detach-owner", password, model.ManagedGroup, false)
	require.NoError(t, err)
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	require.NoError(t, err)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", systemToken.UserId).Update("password", string(hash)).Error)
	t.Cleanup(func() {
		model.DB.Where("cloud_id = ?", cloudID).Delete(&model.WischoicerIdentity{})
		model.DB.Unscoped().Where("user_id = ?", systemToken.UserId).Delete(&model.Token{})
		model.DB.Unscoped().Delete(&model.User{}, systemToken.UserId)
	})
	userID := systemToken.UserId

	ordinary := model.Token{UserId: userID, Key: "sk-detach-ordinary", Status: common.TokenStatusEnabled, Name: "自建普通 Key"}
	// 受管子 Key 属于独立成员托管身份，主账号的迁移不得触碰。
	subOwner, err := model.ProvisionWischoicer("u:aaaaaaaaaaaaaaaa", "detach-member", password, model.ManagedGroup, false)
	require.NoError(t, err)
	t.Cleanup(func() {
		model.DB.Where("cloud_id = ?", "u:aaaaaaaaaaaaaaaa").Delete(&model.WischoicerIdentity{})
		model.DB.Unscoped().Where("user_id = ?", subOwner.UserId).Delete(&model.Token{})
		model.DB.Unscoped().Delete(&model.User{}, subOwner.UserId)
	})
	subKey := model.Token{UserId: subOwner.UserId, Key: "sk-detach-subkey", Status: common.TokenStatusEnabled, Name: "受管子 Key", Hidden: true}
	require.NoError(t, model.DB.Create(&ordinary).Error)
	require.NoError(t, model.DB.Create(&subKey).Error)
	require.NoError(t, model.DB.Create(&model.UserOAuthBinding{UserId: userID, ProviderId: 7, ProviderUserId: "oauth-sub"}).Error)
	require.NoError(t, model.DB.Create(&model.PasskeyCredential{UserID: userID, CredentialID: "passkey-detach", PublicKey: "pk"}).Error)
	require.NoError(t, model.DB.Create(&model.UserAccessToken{UserId: userID, Name: "pat", TokenHash: "pat-detach-hash", TokenHint: "pat"}).Error)
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", userID).Updates(map[string]any{
		"email": "owner@example.com", "github_id": "gh-1", "quota": 123456, "used_quota": 789,
	}).Error)

	secret := "wischoicer-identity-route-test-secret-32"
	t.Setenv("WISCHOICER_IDENTITY_TOKEN", secret)
	engine := gin.New()
	SetApiRouter(engine)
	body := `{"cloud_id":"` + cloudID + `","user_id":` + strconv.Itoa(userID) + `,"token_id":` + strconv.Itoa(systemToken.Id) + `}`

	for range 2 {
		req := httptest.NewRequest(http.MethodPost, "/api/internal/wischoicer/identity/enterprise-detach", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Wischoicer-Identity-Token", secret)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	}

	var updated model.User
	require.NoError(t, model.DB.First(&updated, userID).Error)
	assert.Empty(t, updated.Email)
	assert.Empty(t, updated.GitHubId)
	assert.Nil(t, updated.AccessToken)
	assert.Equal(t, "ent_"+cloudID, updated.Username, "企业托管户应改名为 ent_<org_id> 腾出自然人用户名")
	assert.True(t, common.ValidatePasswordAndHash(password, updated.Password))
	assert.Equal(t, 123456, updated.Quota)
	assert.Equal(t, 789, updated.UsedQuota)
	assert.Equal(t, model.ManagedGroup, updated.Group)

	var ordinaryAfter, systemAfter, subAfter model.Token
	require.NoError(t, model.DB.First(&ordinaryAfter, ordinary.Id).Error)
	require.NoError(t, model.DB.First(&systemAfter, systemToken.Id).Error)
	require.NoError(t, model.DB.First(&subAfter, subKey.Id).Error)
	assert.Equal(t, common.TokenStatusDisabled, ordinaryAfter.Status, "自建普通 Key 必须停用")
	assert.Equal(t, common.TokenStatusEnabled, systemAfter.Status, "系统 Key 保持原权限")
	assert.Equal(t, common.TokenStatusEnabled, subAfter.Status, "受管子 Key 保持原权限")

	var bindings int64
	require.NoError(t, model.DB.Model(&model.UserOAuthBinding{}).Where("user_id = ?", userID).Count(&bindings).Error)
	assert.Zero(t, bindings)
	var passkeys int64
	require.NoError(t, model.DB.Unscoped().Model(&model.PasskeyCredential{}).Where("user_id = ?", userID).Count(&passkeys).Error)
	assert.Zero(t, passkeys)
	var pats int64
	require.NoError(t, model.DB.Model(&model.UserAccessToken{}).Where("user_id = ?", userID).Count(&pats).Error)
	assert.Zero(t, pats)
}
