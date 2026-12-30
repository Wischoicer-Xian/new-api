package router

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestDirectOperationRouteBoundary(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	account := model.User{Username: "routefixture", Group: "default", Role: common.RoleCommonUser, Status: common.UserStatusEnabled, Quota: 100}
	require.NoError(t, model.DB.Create(&account).Error)
	makeKey := func(owner int, hidden, strict bool) model.Token {
		key, err := common.GenerateKey()
		require.NoError(t, err)
		token := model.Token{UserId: owner, Key: key, Hidden: hidden, StrictQuotaCap: strict, Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: !strict, RemainQuota: 100}
		require.NoError(t, model.DB.Create(&token).Error)
		return token
	}
	normal := makeKey(account.Id, true, false)
	child := makeKey(account.Id, false, true)
	id := model.WischoicerIdentity{CloudID: "p:lcqa:0000000000008000", UserID: account.Id, TokenID: normal.Id, QuotaWriteMode: model.QuotaWriteDirect, UserGroup: "default"}
	require.NoError(t, model.DB.Create(&id).Error)
	require.NoError(t, model.DB.Create(&model.DirectQuotaAccount{UserID: account.Id}).Error)
	_, system, err := id.Resolve(model.DB)
	require.NoError(t, err)
	require.True(t, system.Hidden)
	ordinary := model.User{Username: "unrelated", AffCode: "other", Group: "default", Status: common.UserStatusEnabled, Quota: 80}
	require.NoError(t, model.DB.Create(&ordinary).Error)
	inherited := makeKey(ordinary.Id, true, true)
	call := func(r http.Handler, method, path string, token model.Token) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(`{"model":"fixture","input":"synthetic"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-"+token.Key)
		response := httptest.NewRecorder()
		r.ServeHTTP(response, req)
		return response
	}
	real := gin.New()
	SetRelayRouter(real)
	SetTaskRouter(real)
	SetTaskPluginProtocolRouter(real)
	for _, path := range []string{"/v1/tasks/demo", "/v1/tasks/_auto", "/v1/videos", "/v1/images/generations", "/v1/audio/transcriptions", "/v1/responses/compact", "/v1/completions", "/v1/messages"} {
		out := call(real, http.MethodPost, path, normal)
		require.Equal(t, http.StatusForbidden, out.Code, path)
		require.Contains(t, out.Body.String(), service.ErrDirectRouteUnsupported.Error())
	}
	for _, path := range []string{"/v1/realtime", "/v1/responses"} {
		require.Equal(t, http.StatusForbidden, call(real, http.MethodGet, path, normal).Code, path)
	}
	for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
		require.Equal(t, http.StatusForbidden, call(real, http.MethodPost, path, child).Code)
	}
	// 下游只计到达次数，不调用外部服务。原单读取仍需鉴权，不能因为令牌类型被新调用策略拦住。
	chain := gin.New()
	reached := 0
	pass := func(c *gin.Context) { reached++; c.Status(http.StatusNoContent) }
	chain.POST("/v1/chat/completions", middleware.TokenAuth(), pass)
	chain.POST("/v1/tasks/:key", middleware.TokenAuth(), pass)
	chain.POST("/v1/responses", middleware.TokenAuth(), func(c *gin.Context) {
		if c.Query("fixture") == "task" {
			c.Set(jsplugin.ContextKeyPinnedEndpoint, jsplugin.PinnedEndpoint{})
		}
		c.Next()
	}, middleware.TaskPluginEndpointOnly(middleware.RequireNonDirectRelay), pass)
	chain.GET("/v1/requests/:request_id/receipt", middleware.TokenAuth(), pass)
	chain.GET("/v1/tasks/:key/receipt", middleware.TokenAuth(), pass)
	chain.GET("/v1/task-submits/receipt", middleware.TokenAuth(), pass)
	for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
		require.Equal(t, http.StatusNoContent, call(chain, http.MethodPost, path, normal).Code)
	}
	require.Equal(t, http.StatusForbidden, call(chain, http.MethodPost, "/v1/responses?fixture=task", normal).Code)
	for _, path := range []string{"/v1/tasks/new", "/v1/responses?fixture=task", "/v1/chat/completions"} {
		require.Equal(t, http.StatusNoContent, call(chain, http.MethodPost, path, inherited).Code)
	}
	for _, path := range []string{"/v1/requests/example/receipt", "/v1/tasks/taskid/receipt", "/v1/task-submits/receipt"} {
		require.Equal(t, http.StatusNoContent, call(chain, http.MethodGet, path, child).Code)
	}
	chain.POST("/v1/image-tasks/:task_id/cancel", middleware.TokenAuth(), pass)
	chain.GET("/v1/image-tasks/:task_id/result", middleware.TokenAuth(), pass)
	require.Equal(t, http.StatusNoContent, call(chain, http.MethodPost, "/v1/image-tasks/existing/cancel", normal).Code)
	require.Equal(t, http.StatusNoContent, call(chain, http.MethodGet, "/v1/image-tasks/existing/result", normal).Code)
	chain.POST("/playground", func(c *gin.Context) { c.Set("id", account.Id); c.Next() }, middleware.RequireNonDirectRelay, pass)
	require.Equal(t, http.StatusForbidden, call(chain, http.MethodPost, "/playground", normal).Code)
	chain.GET("/v1/responses/:response_id", middleware.TokenAuth(), pass)
	chain.GET("/v1/videos/:task_id", middleware.TokenAuth(), pass)
	chain.HEAD("/v1/videos/:task_id/content", middleware.TokenAuth(), pass)
	for _, token := range []model.Token{normal, inherited} {
		require.Equal(t, http.StatusNoContent, call(chain, http.MethodGet, "/v1/responses/existing", token).Code)
		require.Equal(t, http.StatusNoContent, call(chain, http.MethodGet, "/v1/videos/existing", token).Code)
		require.Equal(t, http.StatusNoContent, call(chain, http.MethodHead, "/v1/videos/existing/content", token).Code)
	}
	require.Equal(t, 16, reached)
	var count int64
	require.NoError(t, model.DB.Model(&model.DirectOperation{}).Count(&count).Error)
	require.Zero(t, count)
	for _, original := range []model.User{account, ordinary} {
		var current model.User
		require.NoError(t, model.DB.First(&current, original.Id).Error)
		require.Equal(t, original.Quota, current.Quota)
	}
}
