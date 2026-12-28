package router

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// 回执路由（WIS #83 / #88 N2）的注册与鉴权：三条路由挂在 TokenAuth 下，路径与设计一致。
func TestSetReceiptRouterRegistersThreeRoutes(t *testing.T) {
	engine := gin.New()

	SetReceiptRouter(engine)

	type route struct{ method, path string }
	var got []route
	for _, item := range engine.Routes() {
		got = append(got, route{method: item.Method, path: item.Path})
	}
	assert.ElementsMatch(t, []route{
		{method: http.MethodGet, path: "/v1/tasks/:key/receipt"},
		{method: http.MethodGet, path: "/v1/requests/:request_id/receipt"},
		{method: http.MethodGet, path: "/v1/task-submits/receipt"},
	}, got)
}

// §2.10 第 20 条：令牌停用后读不到回执（TokenAuth 既有行为），回执体不外泄。
func TestReceiptRoutes_DisabledTokenIsUnauthorized(t *testing.T) {
	require.NoError(t, i18n.Init())
	previousDB, previousRedis, previousMemory := model.DB, common.RedisEnabled, common.MemoryCacheEnabled
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	// TokenAuth reads the token key through the dialect-specific column name.
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	model.InitCol()
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	model.DB = database
	t.Cleanup(func() {
		model.DB = previousDB
		common.RedisEnabled, common.MemoryCacheEnabled = previousRedis, previousMemory
		common.SetDatabaseTypes(previousMain, previousLog)
		model.InitCol()
	})
	require.NoError(t, database.AutoMigrate(&model.User{}, &model.Token{}, &model.Task{}))
	require.NoError(t, database.Create(&model.User{Id: 6101, Username: "receipt-disabled-user", AffCode: "rcpt3",
		Status: common.UserStatusEnabled, Group: "default", Quota: 10_000}).Error)
	require.NoError(t, database.Create(&model.Token{Id: 7101, UserId: 6101, Key: "receiptdisabledtokenkey",
		Name: "receipt-disabled", Status: common.TokenStatusDisabled, ExpiredTime: -1, RemainQuota: 100}).Error)
	require.NoError(t, database.Create(&model.Task{TaskID: "task_receipt_disabled", UserId: 6101, Status: model.TaskStatusSuccess, Group: "default",
		PrivateData: model.TaskPrivateData{SettlementVersion: model.TaskSettlementVersion, TokenId: 7101}}).Error)

	engine := gin.New()
	SetReceiptRouter(engine)
	for _, target := range []string{
		"/v1/tasks/task_receipt_disabled/receipt",
		"/v1/requests/20261220120000000000000000req00001/receipt",
		"/v1/task-submits/receipt?idempotency_key=key",
	} {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, target, nil)
		request.Header.Set("Authorization", "Bearer receiptdisabledtokenkey")
		engine.ServeHTTP(recorder, request)

		assert.Equal(t, http.StatusUnauthorized, recorder.Code, target)
		assert.NotContains(t, recorder.Body.String(), "settlement", target)
	}
}
