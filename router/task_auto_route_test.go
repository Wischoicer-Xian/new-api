package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestAutoSubmitRouteUsesNativeDistribution drives the registered route with
// the real TokenAuth. Distribution sets the model and channel context before
// RelayTask, and enforces the token's model limit on this entry too.
func TestAutoSubmitRouteUsesNativeDistribution(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	require.NoError(t, i18n.Init())
	model.InitCol()

	source, err := os.ReadFile("../wis-plugins/apinebula-connect/plugin.js")
	require.NoError(t, err)
	plugin, err := pluginruntime.DefaultRegistry.Register(string(source), pluginruntime.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pluginruntime.DefaultRegistry.Unregister(plugin.Meta.Key)) })

	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{},
		&model.ChannelRevision{}, &model.Task{}, &model.TaskArtifactBlob{}, &model.TaskSubmitIntent{},
		&model.Log{}, &model.WischoicerRechargeCredit{}, &model.UserSubscription{}, &model.TokenQuotaHold{}))
	previousDB, previousLogDB := model.DB, model.LOG_DB
	model.DB, model.LOG_DB = database, database
	previousMemoryCache, previousBatchUpdate, previousLogConsume, previousRedis := common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled
	common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled = false, false, false, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled = previousMemoryCache, previousBatchUpdate, previousLogConsume, previousRedis
	})
	previousExpr := billing_setting.GetPluginBillingExprCopy()
	config.UpdateConfigFromMap(config.GlobalConfig.Get("billing_setting"), map[string]string{
		"plugin_billing_expr": fmt.Sprintf(`{%q:"0.02"}`, billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gpt-image-2.6")),
	})
	t.Cleanup(func() {
		encoded, err := common.Marshal(previousExpr)
		require.NoError(t, err)
		config.UpdateConfigFromMap(config.GlobalConfig.Get("billing_setting"), map[string]string{"plugin_billing_expr": string(encoded)})
	})
	require.NoError(t, database.Create(&model.User{Id: 7, Username: "auto-route", Group: "default", Quota: 1_000_000, Status: common.UserStatusEnabled}).Error)
	// TokenAuth derives the token key from the first hyphen-separated segment.
	require.NoError(t, database.Create(&model.Token{Id: 1, UserId: 7, Key: "open", Name: "open", Status: common.TokenStatusEnabled,
		ExpiredTime: -1, UnlimitedQuota: true}).Error)
	require.NoError(t, database.Create(&model.Token{Id: 2, UserId: 7, Key: "limited", Name: "limited", Status: common.TokenStatusEnabled,
		ExpiredTime: -1, UnlimitedQuota: true, ModelLimitsEnabled: true, ModelLimits: "another-model"}).Error)

	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		assert.Equal(t, "Bearer sk-test", r.Header.Get("Authorization"))
		var body struct {
			Model  string `json:"model"`
			Prompt string `json:"prompt"`
		}
		require.NoError(t, common.DecodeJson(r.Body, &body))
		assert.Equal(t, "gpt-image-2.6", body.Model)
		_, _ = io.WriteString(w, `{"task_id":"vendor-auto","status":"queued"}`)
	}))
	t.Cleanup(upstream.Close)

	channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "auto", Key: "sk-test", BaseURL: &upstream.URL,
		Status: common.ChannelStatusEnabled, Models: "gpt-image-2.6", Group: "default"}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: plugin.Meta.Key})
	require.NoError(t, database.Create(&channel).Error)
	require.NoError(t, database.Create(&model.Ability{Group: "default", Model: "gpt-image-2.6", ChannelId: channel.Id, Enabled: true}).Error)
	revision, err := model.CreateChannelRevision(model.ChannelRevisionCreate{
		ChannelID: channel.Id, Endpoint: upstream.URL, CredentialRef: fmt.Sprintf("channel:%d", channel.Id), AdapterVersion: "task-plugin/v1",
	})
	require.NoError(t, err)
	require.NoError(t, database.Model(&model.Channel{}).Where("id = ?", channel.Id).UpdateColumn("task_channel_revision_id", revision.ID).Error)
	restoreStore := service.SetTaskArtifactStoreForTest(service.NewDatabaseArtifactStore())
	t.Cleanup(restoreStore)

	engine := gin.New()
	SetTaskRouter(engine)
	post := func(key string) (int, string) {
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks/_auto",
			strings.NewReader(`{"model":"gpt-image-2.6","operation":"generate","prompt":"a lake"}`))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+key)
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, request)
		return recorder.Code, recorder.Body.String()
	}

	code, body := post("open")
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, `"status":"queued"`)
	assert.Contains(t, body, `"model":"gpt-image-2.6"`)
	assert.Equal(t, int32(1), upstreamCalls.Load(), "the upstream accepted one submission")
	var task model.Task
	require.NoError(t, database.First(&task).Error)
	assert.Equal(t, "vendor-auto", task.PrivateData.UpstreamTaskID)

	code, body = post("limited")
	require.Equal(t, http.StatusForbidden, code, body)
	assert.Contains(t, body, "This token has no access to model gpt-image-2.6")
	assert.Equal(t, int32(1), upstreamCalls.Load(), "a forbidden token must not reach the upstream")
}

// TestAutoSubmitRouteDoesNotRequireArtifactStorageForAsyncSubmissions keeps the
// default TASK_ARTIFACT_STORE_MODE=upstream behavior of the native task entry.
func TestAutoSubmitRouteDoesNotRequireArtifactStorageForAsyncSubmissions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	require.NoError(t, i18n.Init())
	model.InitCol()
	source, err := os.ReadFile("../wis-plugins/apinebula-connect/plugin.js")
	require.NoError(t, err)
	plugin, err := pluginruntime.DefaultRegistry.Register(string(source), pluginruntime.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pluginruntime.DefaultRegistry.Unregister(plugin.Meta.Key)) })
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{},
		&model.ChannelRevision{}, &model.Task{}, &model.TaskArtifactBlob{}, &model.TaskSubmitIntent{},
		&model.Log{}, &model.WischoicerRechargeCredit{}, &model.UserSubscription{}, &model.TokenQuotaHold{}))
	previousDB, previousLogDB := model.DB, model.LOG_DB
	model.DB, model.LOG_DB = database, database
	previousMemoryCache, previousBatchUpdate, previousLogConsume, previousRedis := common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled
	common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled = false, false, false, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled = previousMemoryCache, previousBatchUpdate, previousLogConsume, previousRedis
	})
	previousExpr := billing_setting.GetPluginBillingExprCopy()
	config.UpdateConfigFromMap(config.GlobalConfig.Get("billing_setting"), map[string]string{
		"plugin_billing_expr": fmt.Sprintf(`{%q:"0.02"}`, billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gpt-image-2.6")),
	})
	t.Cleanup(func() {
		encoded, err := common.Marshal(previousExpr)
		require.NoError(t, err)
		config.UpdateConfigFromMap(config.GlobalConfig.Get("billing_setting"), map[string]string{"plugin_billing_expr": string(encoded)})
	})
	require.NoError(t, database.Create(&model.User{Id: 7, Username: "async", Group: "default", Quota: 1_000_000, Status: common.UserStatusEnabled}).Error)
	require.NoError(t, database.Create(&model.Token{Id: 1, UserId: 7, Key: "open", Name: "open", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		_, _ = io.WriteString(w, `{"task_id":"vendor-async","status":"queued"}`)
	}))
	t.Cleanup(upstream.Close)
	channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "async", Key: "sk-test", BaseURL: &upstream.URL,
		Status: common.ChannelStatusEnabled, Models: "gpt-image-2.6", Group: "default"}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: plugin.Meta.Key})
	require.NoError(t, database.Create(&channel).Error)
	require.NoError(t, database.Create(&model.Ability{Group: "default", Model: "gpt-image-2.6", ChannelId: channel.Id, Enabled: true}).Error)
	revision, err := model.CreateChannelRevision(model.ChannelRevisionCreate{
		ChannelID: channel.Id, Endpoint: upstream.URL, CredentialRef: fmt.Sprintf("channel:%d", channel.Id), AdapterVersion: "task-plugin/v1",
	})
	require.NoError(t, err)
	require.NoError(t, database.Model(&model.Channel{}).Where("id = ?", channel.Id).UpdateColumn("task_channel_revision_id", revision.ID).Error)
	restoreStore := service.SetTaskArtifactStoreForTest(service.DisabledArtifactStoreForTest())
	t.Cleanup(restoreStore)

	engine := gin.New()
	SetTaskRouter(engine)
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/_auto",
		strings.NewReader(`{"model":"gpt-image-2.6","operation":"generate","prompt":"a lake"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer open")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, request)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.Equal(t, int32(1), upstreamCalls.Load())
}

// TestAutoSubmitRouteMultipartEdit drives the CW client shape through the
// registered _auto route: bare string fields, a JSON string images field,
// the same file named both by __fileRef and by an images file part.
func TestAutoSubmitRouteMultipartEdit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	require.NoError(t, i18n.Init())
	model.InitCol()

	source, err := os.ReadFile("../wis-plugins/apinebula-connect/plugin.js")
	require.NoError(t, err)
	plugin, err := pluginruntime.DefaultRegistry.Register(string(source), pluginruntime.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pluginruntime.DefaultRegistry.Unregister(plugin.Meta.Key)) })

	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&model.WischoicerIdentity{}, &model.DirectQuotaAccount{}, &model.DirectOperation{}, &model.ASRGroup{}, &model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{},
		&model.ChannelRevision{}, &model.Task{}, &model.TaskArtifactBlob{}, &model.TaskSubmitIntent{},
		&model.Log{}, &model.WischoicerRechargeCredit{}, &model.UserSubscription{}, &model.TokenQuotaHold{}))
	previousDB, previousLogDB := model.DB, model.LOG_DB
	model.DB, model.LOG_DB = database, database
	previousMemoryCache, previousBatchUpdate, previousLogConsume, previousRedis := common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled
	common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled = false, false, false, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled = previousMemoryCache, previousBatchUpdate, previousLogConsume, previousRedis
	})
	previousExpr := billing_setting.GetPluginBillingExprCopy()
	config.UpdateConfigFromMap(config.GlobalConfig.Get("billing_setting"), map[string]string{
		"plugin_billing_expr": fmt.Sprintf(`{%q:"0.02"}`, billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gpt-image-2.6")),
	})
	t.Cleanup(func() {
		encoded, err := common.Marshal(previousExpr)
		require.NoError(t, err)
		config.UpdateConfigFromMap(config.GlobalConfig.Get("billing_setting"), map[string]string{"plugin_billing_expr": string(encoded)})
	})
	require.NoError(t, database.Create(&model.User{Id: 7, Username: "multipart", Group: "default", Quota: 1_000_000, Status: common.UserStatusEnabled}).Error)
	require.NoError(t, database.Create(&model.Token{Id: 1, UserId: 7, Key: "open", Name: "open", Status: common.TokenStatusEnabled,
		ExpiredTime: -1, UnlimitedQuota: true}).Error)

	var upstreamCalls atomic.Int32
	var upstreamBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		upstreamBody, _ = io.ReadAll(r.Body)
		_, _ = io.WriteString(w, `{"task_id":"vendor-multipart","status":"queued"}`)
	}))
	t.Cleanup(upstream.Close)

	channel := model.Channel{
		Type: constant.ChannelTypeTaskPlugin, Name: "multipart", Key: "sk-test",
		BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled, Models: "gpt-image-2.6", Group: "default",
	}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: plugin.Meta.Key})
	require.NoError(t, database.Create(&channel).Error)
	require.NoError(t, database.Create(&model.Ability{Group: "default", Model: "gpt-image-2.6", ChannelId: channel.Id, Enabled: true}).Error)
	revision, err := model.CreateChannelRevision(model.ChannelRevisionCreate{
		ChannelID: channel.Id, Endpoint: upstream.URL, CredentialRef: fmt.Sprintf("channel:%d", channel.Id), AdapterVersion: "task-plugin/v1",
	})
	require.NoError(t, err)
	require.NoError(t, database.Model(&model.Channel{}).Where("id = ?", channel.Id).UpdateColumn("task_channel_revision_id", revision.ID).Error)
	restoreStore := service.SetTaskArtifactStoreForTest(service.NewDatabaseArtifactStore())
	t.Cleanup(restoreStore)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.SetBoundary("wischoicer0123456789abcdef0123456789abcdef"))
	require.NoError(t, writer.WriteField("model", "gpt-image-2.6"))
	require.NoError(t, writer.WriteField("operation", "edit"))
	require.NoError(t, writer.WriteField("prompt", "a lake"))
	require.NoError(t, writer.WriteField("images", `[{"image_url":"{{SECRET_kkgoujxr}}","__fileRef":"request_file:images"}]`))
	part, err := writer.CreateFormFile("images", "ref_0.png")
	require.NoError(t, err)
	_, err = part.Write([]byte("png-bytes"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	engine := gin.New()
	SetTaskRouter(engine)
	send := func(idempotencyKey string) (int, string) {
		upstreamBody = nil
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks/_auto", strings.NewReader(body.String()))
		request.Header.Set("Content-Type", writer.FormDataContentType())
		request.Header.Set("Authorization", "Bearer open")
		request.Header.Set("Idempotency-Key", idempotencyKey)
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, request)
		return recorder.Code, recorder.Body.String()
	}
	code, response := send("r13-multipart-1")
	require.Equal(t, http.StatusOK, code, response)
	assert.Equal(t, int32(1), upstreamCalls.Load())
	var sent struct {
		Images []map[string]string `json:"images"`
		Model  string              `json:"model"`
	}
	require.NoError(t, json.Unmarshal(upstreamBody, &sent))
	assert.Equal(t, "gpt-image-2.6", sent.Model)
	require.Len(t, sent.Images, 1, "the same file must not be sent twice: %s", string(upstreamBody))
	assert.Equal(t, "data:image/png;base64,cG5nLWJ5dGVz", sent.Images[0]["image_url"])

	code, response = send("r13-multipart-1")
	require.Equal(t, http.StatusOK, code, response)
	assert.Equal(t, int32(1), upstreamCalls.Load(), "an idempotent replay must not call the upstream twice")

	badRequest := httptest.NewRequest(http.MethodPost, "/v1/tasks/_auto",
		strings.NewReader(`{"model":"gpt-image-2.6","operation":"edit","prompt":"x","images":[{"image_url":"{{SECRET_kkgoujxr}}","__fileRef":"ref_0"}]}`))
	badRequest.Header.Set("Content-Type", "application/json")
	badRequest.Header.Set("Authorization", "Bearer open")
	badRecorder := httptest.NewRecorder()
	engine.ServeHTTP(badRecorder, badRequest)
	require.Equal(t, http.StatusBadRequest, badRecorder.Code, badRecorder.Body.String())
	assert.Contains(t, badRecorder.Body.String(), "invalid file reference")
	assert.Equal(t, int32(1), upstreamCalls.Load())
}
