package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokenAuthDeniesCrossGroupSystemKeys(t *testing.T) {
	setupDashboardAuthMiddlewareTest(t)
	model.InitCol()
	require.NoError(t, i18n.Init())
	require.NoError(t, model.DB.AutoMigrate(&model.Token{}))
	ownerGroup, grantGroup := "grant-test-owner", "grant-test-workstation"
	oldRatios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() { assert.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldRatios)) })
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"grant-test-owner":1,"grant-test-workstation":1}`))
	owner := model.User{Username: "grant-test-user", Password: "test-password", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: ownerGroup, AffCode: "grant-test-code"}
	require.NoError(t, model.DB.Create(&owner).Error)
	keys := []*model.Token{
		{Key: strings.Repeat("a", 48), UserId: owner.Id, Group: grantGroup, Hidden: true, ExpiredTime: -1, UnlimitedQuota: true},
		{Key: strings.Repeat("b", 48), UserId: owner.Id, Group: grantGroup, Hidden: true, ExpiredTime: -1, UnlimitedQuota: true},
		{Key: strings.Repeat("c", 48), UserId: owner.Id, Group: ownerGroup, ExpiredTime: -1, UnlimitedQuota: true},
		{Key: strings.Repeat("d", 48), UserId: owner.Id, Group: grantGroup, Hidden: true, ExpiredTime: 1, UnlimitedQuota: true},
	}
	for _, key := range keys {
		require.NoError(t, model.DB.Create(key).Error)
	}
	request := func(key *model.Token) *httptest.ResponseRecorder {
		router := gin.New()
		router.GET("/v1/models", TokenAuth(), func(c *gin.Context) {
			c.String(http.StatusOK, common.GetContextKeyString(c, constant.ContextKeyUsingGroup))
		})
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer sk-"+key.Key)
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		return res
	}
	assert.Equal(t, http.StatusForbidden, request(keys[0]).Code)
	assert.Equal(t, http.StatusForbidden, request(keys[1]).Code)
	assert.Equal(t, ownerGroup, request(keys[2]).Body.String())
	assert.Equal(t, http.StatusUnauthorized, request(keys[3]).Code)
}
