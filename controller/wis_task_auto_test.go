package controller

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

const wisImagePluginKey = "wis-apinebula-connect"

// registerWisImagePlugin loads the external plugin source into the live
// registry the same way the native upload endpoint does, then restores the
// override layer on cleanup.
func registerWisImagePlugin(t *testing.T) *pluginruntime.LoadedPlugin {
	t.Helper()
	source, err := os.ReadFile("../wis-plugins/apinebula-connect/plugin.js")
	require.NoError(t, err)
	loaded, err := pluginruntime.DefaultRegistry.Register(string(source), pluginruntime.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pluginruntime.DefaultRegistry.Unregister(loaded.Meta.Key)) })
	return loaded
}

func setPluginBillingExpr(t *testing.T, expression string) {
	t.Helper()
	previous := billing_setting.GetPluginBillingExprCopy()
	config.UpdateConfigFromMap(config.GlobalConfig.Get("billing_setting"), map[string]string{"plugin_billing_expr": expression})
	encoded, err := common.Marshal(previous)
	require.NoError(t, err)
	t.Cleanup(func() {
		config.UpdateConfigFromMap(config.GlobalConfig.Get("billing_setting"), map[string]string{"plugin_billing_expr": string(encoded)})
	})
}

func swapNativeTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	database := openNativeRouteTestDB(t)
	previousDB, previousLogDB := model.DB, model.LOG_DB
	model.DB, model.LOG_DB = database, database
	previousMemoryCache, previousBatchUpdate, previousLogConsume, previousRedis := common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled
	common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled = false, false, false, false
	t.Cleanup(func() {
		// Drain the fire-and-forget quota notifications before swapping back the
		// process-wide state they read (model.DB, common.*Enabled): otherwise the
		// async reads race with these writes under -race.
		service.WaitQuotaNotifyTasks()
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.RedisEnabled = previousMemoryCache, previousBatchUpdate, previousLogConsume, previousRedis
	})
	return database
}

// TestWisAutoSubmitResolvesModelAndPreservesNativeInvariants drives the new
// entry through the real middleware chain and asserts the same pricing,
// idempotency-intent and multi-key binding state as the legacy entry.
func TestWisAutoSubmitResolvesModelAndPreservesNativeInvariants(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	plugin := registerWisImagePlugin(t)
	database := swapNativeTestDB(t)
	setPluginBillingExpr(t, fmt.Sprintf(`{%q:"0.02"}`, billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gpt-image-2.6")))
	require.NoError(t, database.Create(&model.User{Id: 7, Username: "auto-user", Group: "default", Quota: 1_000_000}).Error)
	require.NoError(t, database.AutoMigrate(&model.TaskSubmitIntent{}))

	var submitCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/image-tasks/generations":
			submitCalls.Add(1)
			assert.Equal(t, "Bearer sk-test", r.Header.Get("Authorization"))
			var body struct {
				Model  string `json:"model"`
				Prompt string `json:"prompt"`
				Size   string `json:"size"`
			}
			require.NoError(t, common.DecodeJson(r.Body, &body))
			assert.Equal(t, "gpt-image-2.6", body.Model)
			assert.Equal(t, "a lake", body.Prompt)
			assert.Equal(t, "1536x864", body.Size)
			_, _ = io.WriteString(w, `{"task_id":"vendor-auto-1","status":"queued"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	channel := model.Channel{
		Type: constant.ChannelTypeTaskPlugin, Name: "auto-channel", Key: "sk-test\nsk-spare",
		ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling},
		BaseURL:     &upstream.URL, Status: common.ChannelStatusEnabled, Models: "gpt-image-2.6", Group: "default",
	}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: plugin.Meta.Key})
	require.NoError(t, database.Create(&channel).Error)
	revision, err := model.CreateChannelRevision(model.ChannelRevisionCreate{
		ChannelID: channel.Id, Endpoint: upstream.URL, CredentialRef: fmt.Sprintf("channel:%d", channel.Id), AdapterVersion: "task-plugin/v1",
	})
	require.NoError(t, err)
	channel.TaskChannelRevisionID = revision.ID
	require.NoError(t, database.Model(&channel).UpdateColumn("task_channel_revision_id", revision.ID).Error)
	restoreStore := service.SetTaskArtifactStoreForTest(service.NewDatabaseArtifactStore())
	t.Cleanup(restoreStore)
	previousAdaptor := service.GetTaskAdaptorFunc
	service.GetTaskAdaptorFunc = func(platform constant.TaskPlatform) service.TaskPollingAdaptor { return relay.GetTaskAdaptor(platform) }
	t.Cleanup(func() { service.GetTaskAdaptorFunc = previousAdaptor })

	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/_auto",
		strings.NewReader(`{"model":"gpt-image-2.6","operation":"generate","prompt":"a lake","aspect_ratio":"16:9"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Idempotency-Key", "auto-submit-1")
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = request
	c.Set("auto_task_plugin_key", "")
	common.SetContextKey(c, constant.ContextKeyUserId, 7)
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUserQuota, 1_000_000)
	common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, true)

	ResolveAutoTaskPluginKey()(c)
	require.False(t, c.IsAborted(), recorder.Body.String())
	require.Equal(t, plugin.Meta.Key, c.Param("key"))
	middleware.PrepareTaskPluginSubmit()(c)
	require.False(t, c.IsAborted(), recorder.Body.String())
	require.Equal(t, plugin.Meta.Key, c.GetString("expected_task_plugin_key"))
	require.Nil(t, middleware.SetupContextForSelectedChannel(c, &channel, "gpt-image-2.6"))

	billing := &reservingBilling{nativeRouteBilling{userID: 7}}
	info := &relaycommon.RelayInfo{
		UserId: 7, UserGroup: "default", UsingGroup: "default", UserQuota: 1_000_000, TokenGroup: "default",
		OriginModelName: "gpt-image-2.6", Billing: billing,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeTaskPlugin, ChannelIsMultiKey: true, ChannelId: channel.Id,
			ChannelBaseUrl: upstream.URL, ApiKey: "sk-test", UpstreamModelName: "gpt-image-2.6",
			ChannelRevisionID: revision.ID,
		},
		TaskRelayInfo: &relaycommon.TaskRelayInfo{Action: c.GetString("task_action"), PublicTaskID: "task_auto_public", LockedChannel: &channel},
	}
	outcome, taskErr := executeTaskSubmissionWith(c, info, relay.RelayTaskSubmit)
	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	presentTaskSubmission(c, outcome)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "task_auto_public", gjson.Get(recorder.Body.String(), "task_id").Str)
	assert.Equal(t, int32(1), submitCalls.Load())
	assert.Equal(t, 10_000, outcome.Task.Quota, "expression price must reserve once")
	assert.Contains(t, billing.events, "reserve")

	var persisted model.Task
	require.NoError(t, database.Where("task_id = ?", "task_auto_public").First(&persisted).Error)
	assert.Equal(t, constant.TaskPlatform(plugin.Meta.Key), persisted.Platform)
	assert.Equal(t, "vendor-auto-1", persisted.PrivateData.UpstreamTaskID)
	assert.NotEmpty(t, persisted.PrivateData.SubmitKeyDigest, "multi-key channel binds the submitting key")
	assert.JSONEq(t, fmt.Sprintf(`{"model":%q}`, info.OriginModelName), string(persisted.Data),
		"_auto submit snapshot keeps only the model, not the upstream response")
	assert.NotContains(t, string(persisted.Data), "vendor-auto-1")
	assert.NotContains(t, string(persisted.Data), `"status"`)
	var intent model.TaskSubmitIntent
	require.NoError(t, database.First(&intent).Error)
	assert.Equal(t, "task_auto_public", intent.PublicTaskID)
	assert.Equal(t, model.TaskSubmitIntentStateAccepted, intent.State)
}

// TestWisAutoSubmitRejectsUnknownModel proves the entry does not bypass the
// native plugin lookup or start billable work.
func TestWisAutoSubmitRejectsUnknownModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	registerWisImagePlugin(t)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/tasks/_auto", strings.NewReader(`{"model":"unknown-image","operation":"generate","prompt":"lake"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	ResolveAutoTaskPluginKey()(c)
	require.True(t, c.IsAborted())
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	assert.Contains(t, recorder.Body.String(), "task plugin not found")
}

// TestWisImageModelsFiltersUnpricedModels checks the readiness endpoint.
// TestWisImageModelsOnlyDeclaresPluginCapabilities guards the readiness
// endpoint against publishing constant capabilities for another task plugin.
func TestWisImageModelsOnlyDeclaresPluginCapabilities(t *testing.T) {
	gin.SetMode(gin.TestMode)
	plugin := registerWisImagePlugin(t)
	database := swapNativeTestDB(t)
	require.NoError(t, database.AutoMigrate(&model.Ability{}, &model.Channel{}))
	previousPrices := ratio_setting.ModelPrice2JSONString()
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"wan2.6-image":0.03}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices)) })
	channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "ali", Key: "sk-ali",
		Status: common.ChannelStatusEnabled, Models: "wan2.6-image", Group: "default"}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: "alibaba"})
	require.NoError(t, database.Create(&channel).Error)
	require.NoError(t, database.Create(&model.Ability{Group: "default", Model: "wan2.6-image", ChannelId: channel.Id, Enabled: true}).Error)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/image-models", nil)
	common.SetContextKey(c, constant.ContextKeyUserId, 7)
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
	ListWisImageModels(c)
	require.Equal(t, http.StatusOK, recorder.Code)
	assert.Empty(t, gjson.Get(recorder.Body.String(), "data").Array(), recorder.Body.String())
	assert.Equal(t, plugin.Meta.ImageCapabilities.Operations, []string{"generate", "edit"})
}

func TestWisImageModelsFiltersUnpricedModels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	plugin := registerWisImagePlugin(t)
	database := swapNativeTestDB(t)
	previousPrices := ratio_setting.ModelPrice2JSONString()
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices)) })
	setPluginBillingExpr(t, fmt.Sprintf(`{%q:"fixed(0.03)", %q:"0.02", %q:"u(\"image_count\") * 0.02"}`,
		billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gpt-image-2.6-flare"),
		billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gpt-image-2.6"),
		billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gemini-3.1-flash-image")))

	require.NoError(t, database.AutoMigrate(&model.Ability{}, &model.Channel{}))
	channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "image-ready", Key: "sk-test",
		Status: common.ChannelStatusEnabled,
		Models: "gpt-image-2.6,gpt-image-2.6-flare,gemini-3.1-flash-image,gpt-image-2.6-sunburst", Group: "default"}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: plugin.Meta.Key})
	require.NoError(t, database.Create(&channel).Error)
	for _, name := range channel.GetModels() {
		require.NoError(t, database.Create(&model.Ability{Group: "default", Model: name, ChannelId: channel.Id, Enabled: true}).Error)
	}
	restoreStore := service.SetTaskArtifactStoreForTest(service.NewDatabaseArtifactStore())
	t.Cleanup(restoreStore)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/image-models", nil)
	common.SetContextKey(c, constant.ContextKeyUserId, 7)
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
	ListWisImageModels(c)
	require.Equal(t, http.StatusOK, recorder.Code)
	body := recorder.Body.String()
	assert.Equal(t, []string{"gemini-3.1-flash-image", "gpt-image-2.6"}, []string{
		gjson.Get(body, "data.0.id").Str, gjson.Get(body, "data.1.id").Str,
	})
	assert.Equal(t, 2, len(gjson.Get(body, "data").Array()))
	assert.Equal(t, []string{"generate", "edit"}, []string{
		gjson.Get(body, "data.0.supported_operations.0").Str, gjson.Get(body, "data.0.supported_operations.1").Str,
	})
	assert.True(t, gjson.Get(body, "data.0.supports_aspect_ratio").Bool())
	assert.Equal(t, "1024x1024", gjson.Get(body, "data.0.default_size").Str)
	assert.Equal(t, "1024x1024", gjson.Get(body, "data.1.default_size").Str)
	assert.Equal(t, 7, len(gjson.Get(body, "data.0.supported_aspect_ratios").Array()))
	assert.Equal(t, plugin.Meta.Key, gjson.Get(body, "data.1.plugin_key").Str)
}

// TestWisImageModelsReadinessConditions pins the channel, storage and alias
// conditions of the readiness endpoint to observable responses.
func TestWisImageModelsReadinessConditions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	plugin := registerWisImagePlugin(t)
	database := swapNativeTestDB(t)
	require.NoError(t, database.AutoMigrate(&model.Ability{}, &model.Channel{}))
	setPluginBillingExpr(t, fmt.Sprintf(`{%q:"0.02", %q:"0.02", %q:"0.02", %q:"0.02"}`,
		billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gpt-image-2.6"),
		billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gpt-image-2.6-flare"),
		billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gemini-3.1-flash-image"),
		billing_setting.PluginBillingExprKey(plugin.Meta.Key, "brand-poster")))
	mapping := `{"brand-poster":"gpt-image-2.6"}`
	channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "ready", Key: "sk-test",
		Status: common.ChannelStatusEnabled, ModelMapping: &mapping, Group: "default",
		Models: "gpt-image-2.6,gpt-image-2.6-flare,gemini-3.1-flash-image,brand-poster"}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: plugin.Meta.Key})
	require.NoError(t, database.Create(&channel).Error)
	for _, name := range channel.GetModels() {
		require.NoError(t, database.Create(&model.Ability{Group: "default", Model: name, ChannelId: channel.Id, Enabled: true}).Error)
	}
	model.InitChannelCache()

	list := func() string {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/image-models", nil)
		common.SetContextKey(c, constant.ContextKeyUserId, 7)
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
		ListWisImageModels(c)
		require.Equal(t, http.StatusOK, recorder.Code)
		return recorder.Body.String()
	}
	restoreStore := service.SetTaskArtifactStoreForTest(service.NewDatabaseArtifactStore())
	body := list()
	assert.ElementsMatch(t, []string{"brand-poster", "gemini-3.1-flash-image", "gpt-image-2.6", "gpt-image-2.6-flare"},
		[]string{gjson.Get(body, "data.0.id").Str, gjson.Get(body, "data.1.id").Str, gjson.Get(body, "data.2.id").Str, gjson.Get(body, "data.3.id").Str})
	assert.Equal(t, "3840x2160", gjson.Get(body, `data.#(id=="gpt-image-2.6-flare").default_size`).Str)
	assert.Equal(t, "1024x1024", gjson.Get(body, `data.#(id=="brand-poster").default_size`).Str)
	restoreStore()
	assert.NotContains(t, list(), "gemini-3.1-flash-image", "synchronous models need artifact storage")
	restoreStore = service.SetTaskArtifactStoreForTest(service.NewDatabaseArtifactStore())
	t.Cleanup(restoreStore)
	require.NoError(t, database.Model(&model.Channel{}).Where("id = ?", channel.Id).Update("status", common.ChannelStatusManuallyDisabled).Error)
	assert.Empty(t, gjson.Get(list(), "data").Array(), "a disabled channel is not ready")
}

// TestWisImmediateImageArtifactIsAtomicallyStored checks that a submit
// descriptor declaring an inline image result gets the atomic artifact write.
func TestWisImmediateImageArtifactIsAtomicallyStored(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	plugin := registerWisImagePlugin(t)
	database := swapNativeTestDB(t)
	setPluginBillingExpr(t, fmt.Sprintf(`{%q:"0.02"}`, billing_setting.PluginBillingExprKey(plugin.Meta.Key, "gemini-3.1-flash-image")))
	require.NoError(t, database.Create(&model.User{Id: 7, Username: "gemini-user", Group: "default", Quota: 1_000_000}).Error)
	pngBytes := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{42}, 1<<20)...)
	encoded := base64.StdEncoding.EncodeToString(pngBytes)
	var submitCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/models/gemini-3.1-flash-image:generateContent":
			submitCalls.Add(1)
			assert.NotEmpty(t, r.Header.Get("User-Agent"))
			reply := map[string]any{"responseId": "gemini-1", "candidates": []any{map[string]any{
				"content": map[string]any{"parts": []any{
					map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": encoded}},
				}},
			}}}
			payload, err := common.Marshal(reply)
			require.NoError(t, err)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	channel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "gemini", Key: "sk-test",
		BaseURL: &upstream.URL, Status: common.ChannelStatusEnabled, Models: "gemini-3.1-flash-image", Group: "default"}
	channel.SetSetting(dto.ChannelSettings{TaskPluginKey: plugin.Meta.Key})
	require.NoError(t, database.Create(&channel).Error)
	restoreStore := service.SetTaskArtifactStoreForTest(service.NewDatabaseArtifactStore())
	t.Cleanup(restoreStore)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/tasks/_auto",
		strings.NewReader(`{"model":"gemini-3.1-flash-image","operation":"generate","prompt":"lake"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(c, constant.ContextKeyUserId, 7)
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUserQuota, 1_000_000)
	common.SetContextKey(c, constant.ContextKeyChannelIsMultiKey, false)
	ResolveAutoTaskPluginKey()(c)
	require.False(t, c.IsAborted(), recorder.Body.String())
	middleware.PrepareTaskPluginSubmit()(c)
	require.False(t, c.IsAborted(), recorder.Body.String())
	require.Nil(t, middleware.SetupContextForSelectedChannel(c, &channel, "gemini-3.1-flash-image"))
	billing := &reservingBilling{nativeRouteBilling{userID: 7}}
	info := &relaycommon.RelayInfo{
		UserId: 7, UserGroup: "default", UsingGroup: "default", UserQuota: 1_000_000, TokenGroup: "default",
		OriginModelName: "gemini-3.1-flash-image", Billing: billing,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: constant.ChannelTypeTaskPlugin, ChannelId: channel.Id,
			ChannelBaseUrl: upstream.URL, ApiKey: "sk-test", UpstreamModelName: "gemini-3.1-flash-image",
		},
		TaskRelayInfo: &relaycommon.TaskRelayInfo{Action: c.GetString("task_action"), PublicTaskID: "task_gemini_public", LockedChannel: &channel},
	}
	outcome, taskErr := executeTaskSubmissionWith(c, info, relay.RelayTaskSubmit)
	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	assert.Equal(t, model.TaskStatus(model.TaskStatusSuccess), outcome.Task.Status)
	assert.Equal(t, 10_000, outcome.Task.Quota)
	blob, err := model.GetTaskArtifactBlob("task_gemini_public", "image")
	require.NoError(t, err)
	assert.Equal(t, pngBytes, blob.Content)
	assert.Equal(t, "image/png", blob.MimeType)
	artifacts, err := relay.GetTaskAdaptor(outcome.Task.Platform).(relaychannel.TaskArtifactProvider).ListArtifacts(outcome.Task)
	require.NoError(t, err)
	require.Len(t, artifacts, 1)
}

func registerWisAigasPlugin(t *testing.T) *pluginruntime.LoadedPlugin {
	t.Helper()
	source, err := os.ReadFile("../wis-plugins/aigas-connect/plugin.js")
	require.NoError(t, err)
	loaded, err := pluginruntime.DefaultRegistry.Register(string(source), pluginruntime.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pluginruntime.DefaultRegistry.Unregister(loaded.Meta.Key)) })
	return loaded
}

// TestWisAutoAndImageModelsSupportSharedModelProviders verifies that activating
// aigas-connect alongside apinebula-connect preserves routing and discovery for
// shared model names (e.g. gpt-image-2.6) by channel availability and priority,
// and exposes AIGAS-only image families (seedream-*, mj-imagine) without
// leaking video or audio models.
func TestWisAutoAndImageModelsSupportSharedModelProviders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service.InitHttpClient()
	nebula := registerWisImagePlugin(t)
	aigas := registerWisAigasPlugin(t)
	database := swapNativeTestDB(t)
	require.NoError(t, database.AutoMigrate(&model.Ability{}))
	setPluginBillingExpr(t, fmt.Sprintf(`{%q:"0.02"}`,
		billing_setting.PluginBillingExprKey(nebula.Meta.Key, "gpt-image-2.6"),
	))
	require.NoError(t, database.Create(&model.User{Id: 7, Username: "shared-user", Group: "default", Quota: 1_000_000}).Error)

	nebulaBase := "https://apinebula.example"
	nebulaCh := model.Channel{
		Type: constant.ChannelTypeTaskPlugin, Name: "nebula-only", Key: "sk-nebula",
		BaseURL: &nebulaBase, Status: common.ChannelStatusEnabled,
		Models: "gpt-image-2.6", Group: "default",
	}
	nebulaCh.SetSetting(dto.ChannelSettings{TaskPluginKey: nebula.Meta.Key})
	require.NoError(t, database.Create(&nebulaCh).Error)
	require.NoError(t, database.Create(&model.Ability{Group: "default", Model: "gpt-image-2.6", ChannelId: nebulaCh.Id, Enabled: true}).Error)
	model.InitChannelCache()

	// 1. /v1/tasks/image-models must still list gpt-image-2.6 via apinebula-connect
	// even though aigas-connect sorts first alphabetically.
	list := func() string {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/image-models", nil)
		common.SetContextKey(c, constant.ContextKeyUserId, 7)
		common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
		common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")
		ListWisImageModels(c)
		require.Equal(t, http.StatusOK, recorder.Code)
		return recorder.Body.String()
	}
	restoreStore := service.SetTaskArtifactStoreForTest(service.NewDatabaseArtifactStore())
	t.Cleanup(restoreStore)

	body := list()
	assert.Equal(t, nebula.Meta.Key, gjson.Get(body, `data.#(id=="gpt-image-2.6").plugin_key`).Str)

	// 2. /v1/tasks/_auto admits apinebula-connect channel and rebinds PinnedPlugin
	// from candidates[0] (aigas-connect) to apinebula-connect when selected.
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/tasks/_auto",
		strings.NewReader(`{"model":"gpt-image-2.6","operation":"generate","prompt":"lake"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(c, constant.ContextKeyUserId, 7)
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	common.SetContextKey(c, constant.ContextKeyTokenGroup, "default")

	ResolveAutoTaskPluginKey()(c)
	require.False(t, c.IsAborted(), recorder.Body.String())
	middleware.PrepareTaskPluginSubmit()(c)
	require.False(t, c.IsAborted(), recorder.Body.String())

	// Identity filter must admit both candidate plugins.
	constraints := service.GetChannelConstraints(c)
	okNebula, _ := model.ChannelSatisfiesFilters(&nebulaCh, "gpt-image-2.6", constraints.Filters)
	assert.True(t, okNebula, "apinebula-connect channel must pass identity filter for shared model")

	require.Nil(t, middleware.SetupContextForSelectedChannel(c, &nebulaCh, "gpt-image-2.6"))
	assert.Equal(t, nebula.Meta.Key, c.GetString("task_plugin_key"))
	assert.Equal(t, nebula.Meta.Key, c.GetString("expected_task_plugin_key"))
	pinnedVal, exists := c.Get(pluginruntime.ContextKeyPinnedPlugin)
	require.True(t, exists)
	pinned := pinnedVal.(pluginruntime.PinnedPlugin)
	assert.Equal(t, nebula.Meta.Key, pinned.Plugin.Meta.Key)
	assert.Len(t, pinned.Candidates, 2, "candidates must be preserved for retries")

	// 3. Adding an enabled + priced aigas-connect channel exposes seedream-* and mj-imagine,
	// while keeping video/audio models out of /v1/tasks/image-models.
	setPluginBillingExpr(t, fmt.Sprintf(`{%q:"0.02",%q:"0.03",%q:"0.25",%q:"0.45",%q:"2.8"}`,
		billing_setting.PluginBillingExprKey(nebula.Meta.Key, "gpt-image-2.6"),
		billing_setting.PluginBillingExprKey(aigas.Meta.Key, "gpt-image-2.6"),
		billing_setting.PluginBillingExprKey(aigas.Meta.Key, "seedream-5.5-2k"),
		billing_setting.PluginBillingExprKey(aigas.Meta.Key, "mj-imagine"),
		billing_setting.PluginBillingExprKey(aigas.Meta.Key, "sd-2.6-flash-720-fixed"),
	))
	aigasBase := "https://aigasapi.com"
	aigasCh := model.Channel{
		Type: constant.ChannelTypeTaskPlugin, Name: "aigas-channel", Key: "sk-aigas",
		BaseURL: &aigasBase, Status: common.ChannelStatusEnabled,
		Models: "gpt-image-2.6,seedream-5.5-2k,mj-imagine,sd-2.6-flash-720-fixed,seed-tts-3", Group: "default",
	}
	aigasCh.SetSetting(dto.ChannelSettings{TaskPluginKey: aigas.Meta.Key})
	require.NoError(t, database.Create(&aigasCh).Error)
	for _, m := range aigasCh.GetModels() {
		require.NoError(t, database.Create(&model.Ability{Group: "default", Model: m, ChannelId: aigasCh.Id, Enabled: true}).Error)
	}
	model.InitChannelCache()

	// Switching back to aigas-connect channel on retry also works.
	require.Nil(t, middleware.SetupContextForSelectedChannel(c, &aigasCh, "gpt-image-2.6"))
	assert.Equal(t, aigas.Meta.Key, c.GetString("task_plugin_key"))

	bodyWithAigas := list()
	var ids []string
	for _, item := range gjson.Get(bodyWithAigas, "data").Array() {
		ids = append(ids, item.Get("id").Str)
	}
	assert.ElementsMatch(t, []string{"gpt-image-2.6", "mj-imagine", "seedream-5.5-2k"}, ids)
	assert.Equal(t, aigas.Meta.Key, gjson.Get(bodyWithAigas, `data.#(id=="seedream-5.5-2k").plugin_key`).Str)
	assert.Equal(t, aigas.Meta.Key, gjson.Get(bodyWithAigas, `data.#(id=="mj-imagine").plugin_key`).Str)
}
