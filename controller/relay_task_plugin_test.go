package controller

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaykitdto "github.com/QuantumNous/new-api/relaykit/dto"
	kittypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

type taskSubmissionTestBilling struct {
	events     *[]string
	settleErr  error
	reserveErr error
	onSettle   func()
	refunds    int
}

func (b *taskSubmissionTestBilling) Settle(int) error {
	*b.events = append(*b.events, "settle")
	if b.onSettle != nil {
		b.onSettle()
	}
	return b.settleErr
}

func (b *taskSubmissionTestBilling) Refund(*gin.Context) {
	*b.events = append(*b.events, "refund")
	b.refunds++
}

func (b *taskSubmissionTestBilling) NeedsRefund() bool        { return b.refunds == 0 }
func (b *taskSubmissionTestBilling) GetPreConsumedQuota() int { return 0 }
func (b *taskSubmissionTestBilling) Reserve(int) error {
	*b.events = append(*b.events, "reserve")
	return b.reserveErr
}

func (b *taskSubmissionTestBilling) ReserveBeforeSubmit(quota int) error { return b.Reserve(quota) }

func TestPresentTaskSubmissionUsesNativePresenterAfterPersistence(t *testing.T) {
	plugin, err := pluginruntime.CompilePlugin(`
export const meta = {apiVersion:1,key:"presenter-test",name:"Presenter",version:"1.0.0",author:{name:"Test"},models:["model"],fetchMode:"per_task",routes:[{method:"POST",path:"/vendor/jobs",type:"submit",decode:"decode",render:"created"}]};
export const native = {decode:function(ctx){return {kind:"submit",model:"model",requestBody:ctx.body.value};},created:function(ctx,task){return {data:{task_id:task.task_id},upstream:task.data};}};
export function buildSubmitRequest(){return {}} export function parseSubmitResponse(){return {taskId:"upstream"}} export function buildQueryRequest(){return {}} export function parseTaskResult(){return {status:"SUCCESS"}}
`, pluginruntime.Options{})
	require.NoError(t, err)
	priceData := types.PriceData{}
	priceData.AddOtherRatio("seconds", 5)
	task := &model.Task{TaskID: "task_public", SubmitTime: 123}
	task.SetData(map[string]any{"task_id": "upstream_private"})
	outcome := &taskSubmissionOutcome{
		Result:    &relay.TaskSubmitResult{},
		Task:      task,
		RelayInfo: &relaycommon.RelayInfo{PriceData: priceData},
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/vendor/jobs", strings.NewReader(`{"model":"model"}`))
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{Plugin: plugin, Route: plugin.Meta.Routes[0]})
	c.Set(pluginruntime.ContextKeyRouteRequest, pluginruntime.RouteRequestContext{Path: "/vendor/jobs", Method: http.MethodPost, Body: map[string]any{"kind": "json", "value": map[string]any{"model": "model"}}})

	presentTaskSubmission(c, outcome)

	assert.JSONEq(t, `{
		"data":{"task_id":"task_public"},
		"upstream":{"task_id":"upstream_private"}
	}`, recorder.Body.String())
	assert.JSONEq(t, `{"seconds":5}`, recorder.Header().Get("X-New-Api-Other-Ratios"))
}

// The submit presenter may answer with the vendor's status; a native route that
// already relayed the vendor's event stream gets nothing more.
func TestPresentTaskSubmissionHonorsReplyWrapperAndRelayedStreams(t *testing.T) {
	plugin, err := pluginruntime.CompilePlugin(`
export const meta = {apiVersion:1,key:"accepted-test",name:"Accepted",version:"1.0.0",author:{name:"Test"},models:["model"],fetchMode:"per_task",routes:[{method:"POST",path:"/vendor/jobs",type:"submit",decode:"decode",render:"created"}]};
export const native = {decode:function(ctx){return {kind:"submit",model:"model",requestBody:ctx.body.value};},created:function(ctx,task){return {__status:202,__body:{id:task.task_id}};}};
export function buildSubmitRequest(){return {}} export function parseSubmitResponse(){return {taskId:"upstream"}} export function buildQueryRequest(){return {}} export function parseTaskResult(){return {status:"SUCCESS"}}
`, pluginruntime.Options{})
	require.NoError(t, err)
	present := func(recorder *httptest.ResponseRecorder, written bool) {
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/vendor/jobs", strings.NewReader(`{"model":"model"}`))
		c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{Plugin: plugin, Route: plugin.Meta.Routes[0]})
		c.Set(pluginruntime.ContextKeyRouteRequest, pluginruntime.RouteRequestContext{Path: "/vendor/jobs", Method: http.MethodPost, Body: map[string]any{"kind": "json", "value": map[string]any{"model": "model"}}})
		if written {
			_, _ = c.Writer.WriteString("data: {}\n\n")
		}
		presentTaskSubmission(c, &taskSubmissionOutcome{Result: &relay.TaskSubmitResult{}, Task: &model.Task{TaskID: "task_public"}, RelayInfo: &relaycommon.RelayInfo{}})
	}

	accepted := httptest.NewRecorder()
	present(accepted, false)
	assert.Equal(t, http.StatusAccepted, accepted.Code)
	assert.JSONEq(t, `{"id":"task_public"}`, accepted.Body.String())

	streamed := httptest.NewRecorder()
	present(streamed, true)
	assert.Equal(t, "data: {}\n\n", streamed.Body.String())
}

func TestPresentTaskSubmissionFallbackUsesPersistedPublicID(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	outcome := &taskSubmissionOutcome{
		Result:    &relay.TaskSubmitResult{},
		Task:      &model.Task{TaskID: "task_persisted", SubmitTime: 456},
		RelayInfo: &relaycommon.RelayInfo{OriginModelName: "video-model"},
	}

	presentTaskSubmission(c, outcome)

	assert.JSONEq(t, `{
		"id":"task_persisted",
		"task_id":"task_persisted",
		"status":"queued",
		"model":"video-model",
		"created_at":456
	}`, recorder.Body.String())
}

func TestPresentTaskSubmissionUsesHostOpenAIVideoCreateReceipt(t *testing.T) {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(pluginruntime.ContextKeyPinnedEndpoint, pluginruntime.PinnedEndpoint{
		Protocol:  "openai_video",
		Operation: pluginruntime.HostProtocolOperation{Name: "create"},
	})
	task := &model.Task{
		TaskID:     "task_public",
		Status:     model.TaskStatusSubmitted,
		Progress:   "0%",
		CreatedAt:  456,
		Properties: model.Properties{OriginModelName: "video-model"},
	}
	outcome := &taskSubmissionOutcome{Result: &relay.TaskSubmitResult{}, Task: task, RelayInfo: &relaycommon.RelayInfo{}}

	presentTaskSubmission(c, outcome)

	assert.JSONEq(t, `{"id":"task_public","object":"video","model":"video-model","status":"queued","progress":0,"created_at":456}`, recorder.Body.String())
	assert.NotContains(t, recorder.Body.String(), "task_id")
}

func TestExecuteTaskSubmissionRefundsWhenInsertFails(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, false, &events)
	_ = database
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "task_insert_failed", taskErr.Code)
	// The channel fence runs inside the insert step, so a missing table can
	// fail before the INSERT itself; either way the task must be refunded.
	assert.Contains(t, events, "reserve")
	assert.Contains(t, events, "refund")
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

// A replay of an accepted intent returns the original task without touching
// the upstream or the billing session again.
func TestExecuteTaskSubmissionIdempotentReplaySkipsUpstreamAndRefund(t *testing.T) {
	previousLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })
	events := make([]string, 0, 4)
	database := setupTaskSubmissionDatabase(t, true, &events)
	migrateTaskFixtureTables(t, database, &model.TaskSubmitIntent{})
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)
	info.Action = "submit"

	calls := 0
	submit := func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		calls++
		return &relay.TaskSubmitResult{UpstreamTaskID: "upstream_private", Platform: constant.TaskPlatform("plugin")}, nil
	}

	c.Request.Header.Set("Idempotency-Key", "replay-key")
	outcome, taskErr := executeTaskSubmissionWith(c, info, submit)
	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	assert.Equal(t, 1, calls)

	// Second request: fresh billing session, same key and body.
	events = nil
	billing2 := &taskSubmissionTestBilling{events: &events}
	info2 := taskSubmissionRelayInfo(billing2)
	info2.Action = "submit"
	c2 := taskSubmissionTestContext()
	c2.Request.Header.Set("Idempotency-Key", "replay-key")
	outcome2, taskErr := executeTaskSubmissionWith(c2, info2, submit)
	require.Nil(t, taskErr)
	require.NotNil(t, outcome2)
	assert.Equal(t, 1, calls, "replay must not submit to upstream again")
	assert.Equal(t, "task_public", outcome2.Task.TaskID)
	assert.Zero(t, billing2.refunds, "replay never reserved quota, nothing to refund")
	assert.Empty(t, events, "replay must not reserve, insert or settle")
}

// The same key carrying a different body is a client error, never a second
// provider request.
func TestExecuteTaskSubmissionIdempotencyConflictRejectsDifferentBody(t *testing.T) {
	previousLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })
	events := make([]string, 0, 4)
	database := setupTaskSubmissionDatabase(t, true, &events)
	migrateTaskFixtureTables(t, database, &model.TaskSubmitIntent{})
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)
	info.Action = "submit"

	calls := 0
	submit := func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		calls++
		return &relay.TaskSubmitResult{UpstreamTaskID: "upstream_private", Platform: constant.TaskPlatform("plugin")}, nil
	}

	c.Request.Header.Set("Idempotency-Key", "conflict-key")
	_, taskErr := executeTaskSubmissionWith(c, info, submit)
	require.Nil(t, taskErr)
	assert.Equal(t, 1, calls)

	c2 := taskSubmissionTestContext()
	c2.Request = httptest.NewRequest(http.MethodPost, "/plugin/submit", strings.NewReader(`{"prompt":"different"}`))
	c2.Request.Header.Set("Idempotency-Key", "conflict-key")
	info2 := taskSubmissionRelayInfo(&taskSubmissionTestBilling{events: &events})
	info2.Action = "submit"
	_, taskErr = executeTaskSubmissionWith(c2, info2, submit)
	require.NotNil(t, taskErr)
	assert.Equal(t, "idempotency_conflict", taskErr.Code)
	assert.Equal(t, 1, calls, "conflict must not submit to upstream")
}

// An intent whose submit may have reached the provider is recorded as unknown;
// a replay with the same key must stay blocked instead of creating a second
// billable task.
func TestExecuteTaskSubmissionUnknownOutcomeBlocksReplay(t *testing.T) {
	previousLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })
	events := make([]string, 0, 4)
	database := setupTaskSubmissionDatabase(t, true, &events)
	migrateTaskFixtureTables(t, database, &model.TaskSubmitIntent{})
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)
	info.Action = "submit"

	calls := 0
	submit := func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		calls++
		return nil, &dto.TaskError{Code: "upstream_timeout", Message: "timeout", StatusCode: http.StatusGatewayTimeout, LocalError: false}
	}

	c.Request.Header.Set("Idempotency-Key", "unknown-key")
	_, taskErr := executeTaskSubmissionWith(c, info, submit)
	require.NotNil(t, taskErr)
	assert.Equal(t, 1, calls)
	assert.Zero(t, billing.refunds)

	var stored model.TaskSubmitIntent
	require.NoError(t, database.Where("idempotency_key = ?", "unknown-key").First(&stored).Error)
	assert.Equal(t, model.TaskSubmitIntentStateUnknown, stored.State)

	c2 := taskSubmissionTestContext()
	c2.Request.Header.Set("Idempotency-Key", "unknown-key")
	info2 := taskSubmissionRelayInfo(&taskSubmissionTestBilling{events: &events})
	info2.Action = "submit"
	calls = 0
	_, taskErr = executeTaskSubmissionWith(c2, info2, submit)
	require.NotNil(t, taskErr)
	assert.Equal(t, "idempotency_pending", taskErr.Code)
	assert.Zero(t, calls, "unknown outcome must block automatic resubmission")
}

// A definitive 4xx from the provider means no billable work was created, so
// the reservation must be refunded and the same key may be retried.
func TestExecuteTaskSubmissionProviderRejectedRefunds(t *testing.T) {
	previousLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })
	events := make([]string, 0, 4)
	database := setupTaskSubmissionDatabase(t, true, &events)
	migrateTaskFixtureTables(t, database, &model.TaskSubmitIntent{})
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)
	info.Action = "submit"

	calls := 0
	submit := func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		calls++
		return nil, &dto.TaskError{Code: "plugin_submit_response_rejected", Message: "rate limited", StatusCode: http.StatusTooManyRequests, LocalError: true}
	}

	c.Request.Header.Set("Idempotency-Key", "rejected-key")
	_, taskErr := executeTaskSubmissionWith(c, info, submit)
	require.NotNil(t, taskErr)
	assert.Equal(t, 1, calls)
	assert.Equal(t, 1, billing.refunds, "a provider rejection must refund the reservation")

	var stored model.TaskSubmitIntent
	require.NoError(t, database.Where("idempotency_key = ?", "rejected-key").First(&stored).Error)
	assert.Equal(t, model.TaskSubmitIntentStateRejected, stored.State)

	// The rejected intent can be reclaimed by the same key.
	submitOK := func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		calls++
		return &relay.TaskSubmitResult{UpstreamTaskID: "upstream_retry", Platform: constant.TaskPlatform("plugin")}, nil
	}
	c2 := taskSubmissionTestContext()
	c2.Request.Header.Set("Idempotency-Key", "rejected-key")
	info2 := taskSubmissionRelayInfo(&taskSubmissionTestBilling{events: &events})
	info2.Action = "submit"
	_, taskErr = executeTaskSubmissionWith(c2, info2, submitOK)
	assert.Nil(t, taskErr)
	assert.Equal(t, 2, calls)
}

func TestExecuteTaskSubmissionSettlementFailureStaysDurableAndWritesNothing(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events, settleErr: errors.New("settlement failed")}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "task_billing_settlement_failed", taskErr.Code)
	assert.Equal(t, []string{"reserve", "insert", "settle"}, events)
	assert.Zero(t, billing.refunds)
	var count int64
	require.NoError(t, database.Model(&model.Task{}).Where("task_id = ?", "task_public").Count(&count).Error)
	assert.Equal(t, int64(1), count)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionPersistsPinnedPluginProvenance(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, true, &events)
	previousLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })

	c := taskSubmissionTestContext()
	c.Set(common.RequestIdKey, "request-public")
	c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{
		Generation: &pluginruntime.RoutingGeneration{Number: 42},
		Plugin: &pluginruntime.LoadedPlugin{Meta: pluginruntime.Meta{
			Key:        "document-parser",
			Name:       "Document Parser",
			Version:    "1.2.3",
			APIVersion: 1,
			Author: pluginruntime.AuthorMeta{
				Name: "Community Author",
				URL:  "https://plugins.example/author",
			},
		}},
	})
	billing := &taskSubmissionTestBilling{events: &events}
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream-private",
			Platform:       constant.TaskPlatform("document-parser"),
		}, nil
	})

	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	require.NotNil(t, outcome.Task.PrivateData.Execution)
	require.NotNil(t, outcome.Task.PrivateData.Execution.TaskPlugin)
	assert.Equal(t, "request-public", outcome.Task.PrivateData.Execution.RequestID)
	assert.Equal(t, "/plugin/submit", outcome.Task.PrivateData.Execution.RequestPath)
	assert.Equal(t, "1.2.3", outcome.Task.PrivateData.Execution.TaskPlugin.Version)
	assert.Equal(t, uint64(42), outcome.Task.PrivateData.Execution.TaskPlugin.Generation)
	require.NotNil(t, outcome.Task.PrivateData.Execution.TaskPlugin.Author)
	assert.Equal(t, "Community Author", outcome.Task.PrivateData.Execution.TaskPlugin.Author.Name)
	assert.Equal(t, "https://plugins.example/author", outcome.Task.PrivateData.Execution.TaskPlugin.Author.URL)

	var stored model.Task
	require.NoError(t, database.Where("task_id = ?", "task_public").First(&stored).Error)
	require.NotNil(t, stored.PrivateData.Execution)
	require.NotNil(t, stored.PrivateData.Execution.TaskPlugin)
	assert.Equal(t, "document-parser", stored.PrivateData.Execution.TaskPlugin.Key)
	require.NotNil(t, stored.PrivateData.Execution.TaskPlugin.Author)
	assert.Equal(t, "Community Author", stored.PrivateData.Execution.TaskPlugin.Author.Name)
	assert.Equal(t, "upstream-private", stored.PrivateData.UpstreamTaskID)
}

// A submit route declaring retainResult: false persists the task row for
// billing but never writes the upstream snapshot for an immediate terminal
// result, while the in-memory task still carries it for the presenter. An
// asynchronous result on the same route is retained because polling and
// retrieval depend on it.
func TestExecuteTaskSubmissionHonorsRouteRetainResult(t *testing.T) {
	retainFalse := false
	for _, tc := range []struct {
		name          string
		immediate     *relaycommon.TaskInfo
		wantDiscarded bool
	}{
		{"immediate success is discarded", &relaycommon.TaskInfo{Status: model.TaskStatusSuccess, Progress: "100%"}, true},
		{"immediate failure is discarded", &relaycommon.TaskInfo{Status: model.TaskStatusFailure, Reason: "rejected"}, true},
		{"asynchronous result is retained", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := make([]string, 0, 3)
			database, _ := openTaskDialectDatabase(t, &model.Task{}, &model.User{}, &model.Channel{}, &model.Ability{})
			previousDB := model.DB
			model.DB = database
			t.Cleanup(func() { model.DB = previousDB })
			require.NoError(t, database.Create(&model.Channel{Id: 1, Type: constant.ChannelTypeTaskPlugin, Key: "test-key", Name: "plugin"}).Error)
			previousLogConsumeEnabled := common.LogConsumeEnabled
			common.LogConsumeEnabled = false
			t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })

			c := taskSubmissionTestContext()
			c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{
				Plugin: &pluginruntime.LoadedPlugin{Meta: pluginruntime.Meta{Key: "sync-images"}},
				Route:  pluginruntime.Route{Method: http.MethodPost, Path: "/sync/images", Type: pluginruntime.RouteTypeSubmit, RetainResult: &retainFalse},
			})
			info := taskSubmissionRelayInfo(&taskSubmissionTestBilling{events: &events})
			upstream := []byte(`{"data":[{"url":"https://cdn.example/a.png"}]}`)

			outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				return &relay.TaskSubmitResult{
					UpstreamTaskID: "task_public",
					Platform:       constant.TaskPlatform("sync-images"),
					TaskData:       upstream,
					Immediate:      tc.immediate,
				}, nil
			})
			require.Nil(t, taskErr)
			require.NotNil(t, outcome)
			assert.JSONEq(t, string(upstream), string(outcome.Task.Data), "presenter keeps the in-memory snapshot")
			assert.Equal(t, tc.wantDiscarded, outcome.Task.PrivateData.ResultDiscarded)
			assert.Equal(t, !tc.wantDiscarded, outcome.Task.ResultRetrievable())

			var stored model.Task
			require.NoError(t, database.Where("task_id = ?", "task_public").First(&stored).Error)
			assert.Equal(t, tc.wantDiscarded, stored.PrivateData.ResultDiscarded)
			var nullCount int64
			require.NoError(t, database.Model(&model.Task{}).Where("task_id = ? AND data IS NULL", "task_public").Count(&nullCount).Error)
			if tc.wantDiscarded {
				assert.Equal(t, int64(1), nullCount, "snapshot column must stay NULL")
				artifacts, err := projectTaskArtifacts(&stored)
				require.NoError(t, err)
				assert.Empty(t, artifacts)
			} else {
				assert.Equal(t, int64(0), nullCount)
				assert.JSONEq(t, string(upstream), string(stored.Data))
			}
			listed := model.TaskGetAllUserTask(1, 0, 10, model.SyncTaskQueryParams{})
			require.Len(t, listed, 1)
			assert.Empty(t, listed[0].Data, "task lists never select the snapshot column")
		})
	}
}

// A task-plugin image submission persists the projected snapshot, not the raw
// upstream reply, even when the plugin still returns the whole response body.
// Both image actions (generate and edit) share the same gate.
func TestExecuteTaskSubmissionProjectsImageTaskData(t *testing.T) {
	for _, action := range []string{"generate", "edit"} {
		t.Run(action, func(t *testing.T) {
			events := make([]string, 0, 3)
			database := setupTaskSubmissionDatabase(t, true, &events)
			previousLogConsumeEnabled := common.LogConsumeEnabled
			common.LogConsumeEnabled = false
			t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })
			c := taskSubmissionTestContext()
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{
				Plugin: &pluginruntime.LoadedPlugin{Meta: pluginruntime.Meta{Key: "wis-apinebula-connect", Version: "2.2.0", APIVersion: 1}},
			})
			info := taskSubmissionRelayInfo(&taskSubmissionTestBilling{events: &events})
			info.Action = action
			upstream := []byte(`{
				"task_id":"upstream-private","id":"upstream-private","object":"image.task","status":"queued",
				"prompt":"private prompt echo","extra":"raw-upstream-field",
				"images":["data:image/png;base64,aGVsbG8=","https://cdn.example/inline.png"],
				"detail":{"response_format":"url","data":[
					{"download_url":"https://cdn.example/1.png","b64_json":"aGVsbG8="},
					{"download_url":"data:image/png;base64,aGVsbG8="}
				]}
			}`)

			outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				return &relay.TaskSubmitResult{
					UpstreamTaskID: "upstream-private",
					Platform:       constant.TaskPlatform("wis-apinebula-connect"),
					TaskData:       upstream,
				}, nil
			})

			require.Nil(t, taskErr)
			require.NotNil(t, outcome)
			want := `{"images":["https://cdn.example/inline.png"],"detail":{"data":[{"download_url":"https://cdn.example/1.png"}]}}`
			assert.JSONEq(t, want, string(outcome.Task.Data))
			var stored model.Task
			require.NoError(t, database.Where("task_id = ?", "task_public").First(&stored).Error)
			assert.JSONEq(t, want, string(stored.Data))
			assert.Equal(t, action, stored.Action)
			for _, forbidden := range []string{"private prompt echo", "data:image", "aGVsbG8", "raw-upstream-field", "upstream-private"} {
				assert.NotContains(t, string(stored.Data), forbidden)
			}
		})
	}
}

func TestExecuteTaskSubmissionRefundsCancellationBeforeDurableBarrier(t *testing.T) {
	events := make([]string, 0, 2)
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(requestContext)
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		cancel()
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "request_cancelled", taskErr.Code)
	assert.Equal(t, []string{"refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionDisconnectBeforeUpstreamAcceptanceSkipsSubmitAndRefunds(t *testing.T) {
	events := make([]string, 0, 1)
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	cancel()
	c.Request = c.Request.WithContext(requestContext)
	info := taskSubmissionRelayInfo(billing)
	submitted := false

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		submitted = true
		return nil, nil
	})

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "request_cancelled", taskErr.Code)
	assert.False(t, submitted)
	assert.Equal(t, []string{"refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionCallerCancellationDuringSubmitRefundsBeforeDurableBarrier(t *testing.T) {
	events := make([]string, 0, 1)
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events}
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(requestContext)
	info := taskSubmissionRelayInfo(billing)
	submitStarted := make(chan struct{})
	done := make(chan struct{})
	var outcome *taskSubmissionOutcome
	var taskErr *dto.TaskError

	go func() {
		defer close(done)
		outcome, taskErr = executeTaskSubmissionWith(c, info, func(c *gin.Context, _ *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
			close(submitStarted)
			<-c.Request.Context().Done()
			return nil, service.TaskErrorWrapperLocal(c.Request.Context().Err(), "do_request_failed", http.StatusInternalServerError)
		})
	}()
	select {
	case <-submitStarted:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "submission did not start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "submission did not stop after disconnect")
	}

	assert.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, "request_cancelled", taskErr.Code)
	assert.Equal(t, []string{"refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

func TestExecuteTaskSubmissionDisconnectAfterDurableInsertDoesNotRefund(t *testing.T) {
	events := make([]string, 0, 3)
	database := setupTaskSubmissionDatabase(t, true, &events)
	previousLogConsumeEnabled := common.LogConsumeEnabled
	common.LogConsumeEnabled = false
	t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsumeEnabled })
	c := taskSubmissionTestContext()
	requestContext, cancel := context.WithCancel(c.Request.Context())
	c.Request = c.Request.WithContext(requestContext)
	billing := &taskSubmissionTestBilling{
		events:   &events,
		onSettle: cancel,
	}
	info := taskSubmissionRelayInfo(billing)

	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{
			UpstreamTaskID: "upstream_private",
			Platform:       constant.TaskPlatform("plugin"),
		}, nil
	})

	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	assert.Equal(t, "task_public", outcome.Task.TaskID)
	assert.Equal(t, []string{"reserve", "insert", "settle"}, events)
	assert.Zero(t, billing.refunds)
	var count int64
	require.NoError(t, database.Model(&model.Task{}).Where("task_id = ?", "task_public").Count(&count).Error)
	assert.Equal(t, int64(1), count)
	assert.False(t, c.Writer.Written())
}

// disableTaskSubmissionQuotaReminders 关掉额度提醒，避免 gopool 后台任务读取夹具的全局状态。
// 默认站点开关为 true、提醒阈值为 1000，夹具的用户余额恰好落在阈值内。
func disableTaskSubmissionQuotaReminders(t *testing.T) {
	t.Helper()
	previous := common.QuotaRemindEnabled
	common.QuotaRemindEnabled = false
	t.Cleanup(func() {
		drainTaskSubmissionPool(t)
		common.QuotaRemindEnabled = previous
	})
}

// drainTaskSubmissionPool 等待 gopool 后台任务（缓存增量）跑完。
// 这些 goroutine 会读 model.DB 与 common.RedisEnabled 等全局状态，夹具在恢复它们前必须排空。
func drainTaskSubmissionPool(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return gopool.WorkerCount() == 0 }, 3*time.Second, 5*time.Millisecond,
		"gopool workers must finish before the fixture restores global state")
}

// setupTaskSubmissionDatabase opens the dialect selected by
// TEST_TASK_DB_DIALECT (SQLite in memory by default) and records every task
// INSERT in events so tests can assert the reserve → insert → settle order.
// Without migrate the task table does not exist and inserts fail.
func setupTaskSubmissionDatabase(t *testing.T, migrate bool, events *[]string) *gorm.DB {
	t.Helper()
	disableTaskSubmissionQuotaReminders(t)
	previousDB := model.DB
	var models []any
	if migrate {
		models = append(models, &model.Task{}, &model.Channel{}, &model.Ability{})
	}
	database, _ := openTaskDialectDatabase(t, models...)
	if migrate {
		// Task insert takes the channel fence and verifies the channel exists, so
		// the fixture needs a real row for the id the relay info references.
		require.NoError(t, database.Create(&model.Channel{Id: 1, Type: constant.ChannelTypeTaskPlugin, Key: "test-key", Name: "plugin"}).Error)
	}
	require.NoError(t, database.Callback().Create().Before("gorm:create").Register("test:task-submit-order", func(*gorm.DB) {
		*events = append(*events, "insert")
	}))
	model.DB = database
	t.Cleanup(func() {
		drainTaskSubmissionPool(t)
		model.DB = previousDB
	})
	return database
}

func taskSubmissionTestContext() *gin.Context {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/plugin/submit", strings.NewReader(`{}`))
	return c
}

func taskSubmissionRelayInfo(billing relaycommon.BillingSettler) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		UserId:          1,
		UsingGroup:      "default",
		OriginModelName: "plugin-model",
		Billing:         billing,
		TaskRelayInfo: &relaycommon.TaskRelayInfo{
			PublicTaskID:  "task_public",
			LockedChannel: &model.Channel{Id: 1, Type: constant.ChannelTypeTaskPlugin, Name: "plugin"},
		},
		ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 1, ChannelType: constant.ChannelTypeTaskPlugin},
	}
}

// Uses the real submit adaptor, expression evaluator, BillingSession, task row
// and consume log. Set TEST_TASK_DB_DIALECT plus TEST_MYSQL_DSN or
// TEST_POSTGRES_DSN to exercise the same contract on an external test database.
// Unique table prefixes keep the fixture isolated from all existing tables.
// openTaskDialectDatabase opens the engine selected by TEST_TASK_DB_DIALECT
// (default SQLite in memory; MySQL and PostgreSQL through TEST_MYSQL_DSN and
// TEST_POSTGRES_DSN) with a unique table prefix, migrates the given models and
// drops them on cleanup. It logs the engine version so database verification
// runs leave a record.
func openTaskDialectDatabase(t *testing.T, models ...any) (*gorm.DB, common.DatabaseType) {
	t.Helper()
	// A task stored already terminal records its settlement ledger row in the
	// same transaction as the task row, so every task fixture needs the table.
	models = append(models, &model.TaskBillingLedger{})
	dialect := common.DatabaseType(os.Getenv("TEST_TASK_DB_DIALECT"))
	var driver gorm.Dialector
	switch dialect {
	case "", common.DatabaseTypeSQLite:
		dialect = common.DatabaseTypeSQLite
		driver = sqlite.Open(":memory:")
	case common.DatabaseTypeMySQL:
		require.NotEmpty(t, os.Getenv("TEST_MYSQL_DSN"))
		driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
	case common.DatabaseTypePostgreSQL:
		require.NotEmpty(t, os.Getenv("TEST_POSTGRES_DSN"))
		driver = postgres.New(postgres.Config{DSN: os.Getenv("TEST_POSTGRES_DSN"), PreferSimpleProtocol: true})
	default:
		t.Fatalf("unsupported test dialect %q", dialect)
	}
	prefix := fmt.Sprintf("tsubmit_%d_", time.Now().UnixNano())
	db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: prefix}})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	if dialect == common.DatabaseTypeSQLite {
		// SQLite :memory: databases are private to each connection.
		sqlDB.SetMaxOpenConns(1)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(models...))
	// 计费查询也使用隔离前缀，不能创建或删除无前缀的共享托管表。
	identityTable := db.NamingStrategy.TableName("WischoicerIdentity")
	require.NoError(t, db.Table(identityTable).AutoMigrate(&model.WischoicerIdentity{}))
	require.NoError(t, db.AutoMigrate(&model.DirectQuotaAccount{}, &model.DirectOperation{}))
	groupTable := db.NamingStrategy.TableName("RealtimeAsrGroup")
	require.NoError(t, db.Table(groupTable).AutoMigrate(&model.ASRGroup{}))
	t.Cleanup(func() {
		require.NoError(t, db.Migrator().DropTable(groupTable, &model.DirectOperation{}, &model.DirectQuotaAccount{}, identityTable))
		require.NoError(t, db.Migrator().DropTable(models...))
		assertNoDialectFixtureTablesLeft(t, db, prefix)
	})
	var version string
	if dialect == common.DatabaseTypeSQLite {
		require.NoError(t, db.Raw("SELECT sqlite_version()").Scan(&version).Error)
	} else {
		require.NoError(t, db.Raw("SELECT version()").Scan(&version).Error)
	}
	t.Logf("database: %s %s", dialect, version)
	return db, dialect
}

// assertNoDialectFixtureTablesLeft guards the cleanup of openTaskDialectDatabase.
// Un-dropped prefixed tables are not just clutter: PostgreSQL index names are
// schema-scoped, so a leftover table keeps the name of uk_task_submit_intent
// and a later fixture's CREATE UNIQUE INDEX IF NOT EXISTS is silently skipped,
// leaving TestTaskIntentAndBlobDatabase without its unique constraint. Extra
// models migrated after openTaskDialectDatabase must go through
// migrateTaskFixtureTables so their tables are dropped before this check.
func assertNoDialectFixtureTablesLeft(t *testing.T, db *gorm.DB, prefix string) {
	t.Helper()
	tables, err := db.Migrator().GetTables()
	require.NoError(t, err)
	var left []string
	for _, table := range tables {
		if strings.HasPrefix(table, prefix) {
			left = append(left, table)
		}
	}
	require.Empty(t, left, "dialect fixture tables were left behind; migrate extra models through migrateTaskFixtureTables")
}

func TestTaskIntentAndBlobDatabase(t *testing.T) {
	db, dialect := openTaskDialectDatabase(t, &model.TaskSubmitIntent{}, &model.TaskArtifactBlob{})
	old := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = old })
	if dialect != common.DatabaseTypeSQLite {
		pool, err := db.DB()
		require.NoError(t, err)
		pool.SetMaxOpenConns(8)
	}
	results := make(chan error, 16)
	for range 16 {
		go func() {
			_, _, err := model.CreateOrGetTaskSubmitIntent(&model.TaskSubmitIntent{OwnerUserID: 1, Operation: "generate", IdempotencyKey: "request", RequestHash: "abc"})
			results <- err
		}()
	}
	winners := 0
	for range 16 {
		if err := <-results; err == nil {
			winners++
		} else {
			assert.ErrorIs(t, err, model.ErrTaskSubmitIntentPending)
		}
	}
	require.Equal(t, 1, winners)
	content := make([]byte, 1<<20)
	_, _, err := model.CreateTaskArtifactBlob(&model.TaskArtifactBlob{TaskID: "task_db", ArtifactKey: "image", Content: content})
	require.NoError(t, err)
	blob, err := model.GetTaskArtifactBlob("task_db", "image")
	require.NoError(t, err)
	require.Len(t, blob.Content, len(content))
}

func setupTaskBillingDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	db, dialect := openTaskDialectDatabase(
		t,
		&model.User{},
		&model.Channel{},
		&model.Task{},
		&model.Log{},
		&model.Token{},
		&model.SubscriptionPlan{},
		&model.UserSubscription{},
		&model.SubscriptionPreConsumeRecord{},
		&model.TaskSubmitIntent{},
		&model.WischoicerRechargeCredit{},
	)
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
	oldRedis, oldMemory, oldBatch, oldConsume, oldExport := common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(dialect, dialect)
	common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = false, false, false, true, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMain, oldLog)
		common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = oldRedis, oldMemory, oldBatch, oldConsume, oldExport
		_ = model.PurgeSubscriptionPlanCache()
	})

	return db
}

func TestImmediateTaskSettlementDatabase(t *testing.T) {
	db := setupTaskBillingDatabase(t)
	const expression = `u("units") == 7 ? tier("missing", u("missing") * 1.0) : u("units") == 8 ? tier("invalid", -1.0) : u("units") > 3 ? tier("bulk", u("units") * 0.01) : tier("small", u("units") * 0.01)`
	withTieredBillingConfig(t, map[string]string{"document-model": "tiered_expr"}, map[string]string{"document-model": expression})
	const source = `
export const meta={apiVersion:1,key:"generic-settlement",name:"Generic settlement",version:"1.0.0",author:{name:"Test"},models:["document-model"],fetchMode:"per_task",usageSchema:{units:{type:"number",unit:"count"}}};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/compile",body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:"vendor-job",taskData:resp.body,immediate:{status:resp.body.status,reason:"provider rejected job"}};}
export function extractUsage(){return {units:4};}
export function extractUsageOnComplete(ctx,result,body){return body.usage;}
export function parseTaskResult(){throw new Error("completed submissions must not poll");}
export function buildQueryRequest(){throw new Error("completed submissions must not poll");}
`
	plugin, err := pluginruntime.CompilePlugin(source, pluginruntime.Options{})
	require.NoError(t, err)
	for index, tc := range []struct {
		name, status string
		actual       any
		count        float64
	}{
		{"partial", "SUCCESS", 2, 2}, {"zero", "SUCCESS", 0, 0}, {"larger", "SUCCESS", 6, 6},
		{"invalid usage", "SUCCESS", -1, 4}, {"expression failure", "SUCCESS", 7, 4}, {"negative result", "SUCCESS", 8, 4}, {"missing usage", "SUCCESS", nil, 4}, {"failed", "FAILURE", 9, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				body := map[string]any{"status": tc.status}
				if tc.actual != nil {
					body["usage"] = map[string]any{"units": tc.actual}
				}
				encoded, err := common.Marshal(body)
				if err != nil {
					panic(err)
				}
				_, _ = w.Write(encoded)
			}))
			defer server.Close()
			initial := int(20 * common.QuotaPerUnit)
			user := model.User{Username: fmt.Sprintf("task_user_%d", index), AffCode: fmt.Sprintf("task_aff_%d", index), Quota: initial}
			require.NoError(t, db.Create(&user).Error)
			ch := model.Channel{Name: "test provider", Type: constant.ChannelTypeTaskPlugin}
			require.NoError(t, db.Create(&ch).Error)
			c := taskSubmissionTestContext()
			c.Set("group", "default")
			c.Set("username", user.Username)
			c.Set("task_request", map[string]any{"model": "document-model"})
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Plugin: plugin})
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "document-model")
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			common.SetContextKey(c, constant.ContextKeyChannelId, ch.Id)
			common.SetContextKey(c, constant.ContextKeyChannelType, ch.Type)
			info := taskSubmissionRelayInfo(nil)
			info.UserId = user.Id
			info.OriginModelName = "document-model"
			info.UserGroup = "default"
			info.UsingGroup = "default"
			info.IsPlayground = true
			info.UserSetting.BillingPreference = "wallet_only"
			info.PublicTaskID = model.GenerateTaskID()
			info.LockedChannel = &ch
			outcome, taskErr := executeTaskSubmission(c, info)
			require.Nil(t, taskErr)
			require.NotNil(t, outcome)
			want := common.QuotaRound(tc.count * 0.01 * common.QuotaPerUnit)
			assert.Equal(t, want, outcome.Result.Quota)
			assert.Equal(t, want, info.PriceData.Quota)
			var stored model.Task
			require.NoError(t, db.Where("task_id = ?", info.PublicTaskID).First(&stored).Error)
			assert.Equal(t, want, stored.Quota)
			assert.Equal(t, model.TaskStatus(tc.status), stored.Status)
			assert.Positive(t, stored.FinishTime)
			assert.Equal(t, float64(4), info.TieredBillingSnapshot.EstimatedQuotaBeforeGroup/(0.01*common.QuotaPerUnit))
			if tc.status == "SUCCESS" {
				assert.Equal(t, tc.count, stored.PrivateData.BillingContext.TieredSnapshot.UsageFacts["units"])
			}
			var updated model.User
			require.NoError(t, db.First(&updated, user.Id).Error)
			assert.Equal(t, initial-want, updated.Quota)
			assert.Equal(t, want, updated.UsedQuota)
			var logs []model.Log
			require.NoError(t, db.Where("user_id = ?", user.Id).Find(&logs).Error)
			require.Len(t, logs, 1)
			assert.Equal(t, want, logs[0].Quota)
			var other map[string]any
			require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
			if tc.status == "SUCCESS" {
				assert.Equal(t, tc.count, other["usage_facts"].(map[string]any)["units"])
			}
			assert.False(t, c.Writer.Written(), "presentation must follow persistence and settlement")
			require.NoError(t, info.Billing.Settle(want))
			info.Billing.Refund(c)
			require.NoError(t, db.First(&updated, user.Id).Error)
			assert.Equal(t, initial-want, updated.Quota, "terminal settlement is idempotent")
		})
	}
}

// TestProviderRejectionThroughRealAdapterRefunds exercises the real submission
// chain (compiled plugin, task adaptor, HTTP transport) against an upstream
// that answers a definitive 4xx. The submit-attempted flag is set by the
// transport before the request leaves, so a mock submit function would hide
// the regression this test locks: a provider refusal must still refund the
// reservation and leave the intent retryable under the same key.
func TestProviderRejectionThroughRealAdapterRefunds(t *testing.T) {
	require.NoError(t, i18n.Init())
	events := make([]string, 0, 4)
	previousPrices := ratio_setting.ModelPrice2JSONString()
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"reject-model":0.02}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices)) })
	db, dialect := openTaskDialectDatabase(t, &model.User{}, &model.Channel{}, &model.Ability{}, &model.Task{}, &model.TaskSubmitIntent{})
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
	oldRedis, oldMemory, oldBatch, oldConsume, oldExport := common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(dialect, dialect)
	common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = false, false, false, true, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMain, oldLog)
		common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = oldRedis, oldMemory, oldBatch, oldConsume, oldExport
	})

	const source = `
export const meta={apiVersion:1,key:"rejecting-provider",name:"Rejecting provider",version:"1.0.0",author:{name:"Test"},models:["reject-model"],fetchMode:"per_task",usageSchema:{units:{type:"number",unit:"count"}}};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/submit",body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:"vendor-job",taskData:resp.body};}
export function extractUsage(){return {units:1};}
export function parseTaskResult(){throw new Error("rejected submissions must not poll");}
export function buildQueryRequest(){throw new Error("rejected submissions must not poll");}
`
	plugin, err := pluginruntime.CompilePlugin(source, pluginruntime.Options{})
	require.NoError(t, err)

	for _, tc := range []struct {
		name       string
		status     int
		wantRefund bool
	}{
		{"bad request", http.StatusBadRequest, true},
		{"unauthorized", http.StatusUnauthorized, true},
		{"rate limited", http.StatusTooManyRequests, true},
		// A 5xx may arrive after the provider accepted the work, so the
		// reservation is kept and the intent blocks automatic replays.
		{"upstream error", http.StatusInternalServerError, false},
		{"bad gateway", http.StatusBadGateway, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"error":"provider refused"}`))
			}))
			defer server.Close()

			initial := int(20 * common.QuotaPerUnit)
			user := model.User{Username: "reject_user_" + fmt.Sprint(tc.status), AffCode: "reject_aff_" + fmt.Sprint(tc.status), Quota: initial}
			require.NoError(t, db.Create(&user).Error)
			ch := model.Channel{Name: "rejecting provider", Type: constant.ChannelTypeTaskPlugin}
			require.NoError(t, db.Create(&ch).Error)

			c := taskSubmissionTestContext()
			c.Request.Header.Set("Idempotency-Key", "reject-key-"+fmt.Sprint(tc.status))
			c.Set("group", "default")
			c.Set("username", user.Username)
			c.Set("task_request", map[string]any{"model": "reject-model"})
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Plugin: plugin})
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "reject-model")
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, server.URL)
			common.SetContextKey(c, constant.ContextKeyChannelId, ch.Id)
			common.SetContextKey(c, constant.ContextKeyChannelType, ch.Type)
			billing := &taskSubmissionTestBilling{events: &events}
			info := taskSubmissionRelayInfo(billing)
			info.UserId = user.Id
			info.OriginModelName = "reject-model"
			info.UserGroup = "default"
			info.UsingGroup = "default"
			info.IsPlayground = true
			info.UserSetting.BillingPreference = "wallet_only"
			info.PublicTaskID = model.GenerateTaskID()
			info.LockedChannel = &ch

			_, taskErr := executeTaskSubmissionWith(c, info, func(submitCtx *gin.Context, submitInfo *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				return relay.RelayTaskSubmit(submitCtx, submitInfo)
			})
			require.NotNil(t, taskErr)
			assert.Equal(t, tc.status, taskErr.StatusCode)
			assert.Equal(t, 1, calls, "a definitive refusal must not be retried on another channel")
			if tc.wantRefund {
				assert.Equal(t, 1, billing.refunds, "the provider's own refusal must refund the reservation")
			} else {
				assert.Zero(t, billing.refunds, "an ambiguous upstream failure must keep the reservation")
			}
			assert.True(t, c.GetBool(pluginruntime.ContextKeySubmitAttempted), "the transport must have marked the attempt")

			var stored model.TaskSubmitIntent
			require.NoError(t, db.Where("idempotency_key = ?", "reject-key-"+fmt.Sprint(tc.status)).First(&stored).Error)
			wantState := model.TaskSubmitIntentStateRejected
			if !tc.wantRefund {
				wantState = model.TaskSubmitIntentStateUnknown
			}
			assert.Equal(t, wantState, stored.State)
			var count int64
			require.NoError(t, db.Model(&model.Task{}).Where("task_id = ?", info.PublicTaskID).Count(&count).Error)
			assert.Zero(t, count, "a rejected submission must not leave a task row")
		})
	}
}

// TestStructuredProviderRejectionRefunds locks the fork rule that a
// structured native submit route still treats a provider 4xx as a definitive
// refusal: project the upstream error, refund the reservation, leave the intent
// retryable, and never replay the submission on another plugin.
func TestStructuredProviderRejectionRefunds(t *testing.T) {
	db := setupTaskBillingDatabase(t)
	previousRetries, previousDisable, previousLog := common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled
	common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = 1, false, false
	t.Cleanup(func() {
		common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = previousRetries, previousDisable, previousLog
	})
	service.InitHttpClient()
	withTieredBillingConfig(t, map[string]string{"document-model": "tiered_expr"}, map[string]string{"document-model": `tier("fixed",0.01)`})
	const source = `
export const meta={apiVersion:1,key:"reject-alpha",name:"Reject test",version:"1.0.0",author:{name:"Test"},models:["document-model"],fetchMode:"per_task",
routes:[{method:"POST",path:"/plugin/submit",type:"submit",decode:"create",render:"show",upstreamError:"structured"}]};
export const native={
  create(ctx){return {kind:"submit",model:ctx.body.value.model,requestBody:ctx.body.value};},
  show(ctx,task){return {id:task.task_id};},
  error(ctx,e){return {by:meta.key,upstream:e.upstream || null,message:e.message};}
};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/"+meta.key,body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:resp.body.id,taskData:resp.body};}
export function buildQueryRequest(){return {};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`
	registry := pluginruntime.NewRegistry()
	_, err := registry.Register(source, pluginruntime.Options{})
	require.NoError(t, err)
	gen := registry.Generation()
	candidates := gen.LookupDeclaredRoutes("POST", "/plugin/submit")
	require.Len(t, candidates, 1)

	initial := int(20 * common.QuotaPerUnit)
	user := model.User{Username: "structured_reject_user", AffCode: "structured_reject_aff", Quota: initial}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "structured-reject-token", RemainQuota: initial}
	require.NoError(t, db.Create(&token).Error)

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "9")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":123,"message":"provider-private"}`))
	}))
	defer server.Close()

	channel := model.Channel{Name: candidates[0].Plugin.Meta.Key, Type: constant.ChannelTypeTaskPlugin, Key: "test", BaseURL: &server.URL}
	channel.SetSetting(relaykitdto.ChannelSettings{TaskPluginKey: candidates[0].Plugin.Meta.Key})
	require.NoError(t, db.Create(&channel).Error)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/plugin/submit", strings.NewReader(`{"model":"document-model"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Idempotency-Key", "structured-reject-key")
	c.Set("group", "default")
	c.Set("username", user.Username)
	c.Set("id", user.Id)
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{Generation: gen, Plugin: candidates[0].Plugin, Route: candidates[0].Route, Candidates: candidates})
	middleware.PrepareTaskPluginRoute()(c)
	require.False(t, c.IsAborted(), rec.Body.String())
	require.Nil(t, middleware.SetupContextForSelectedChannel(c, &channel, "document-model"))

	events := make([]string, 0, 4)
	billing := &taskSubmissionTestBilling{events: &events}
	info := taskSubmissionRelayInfo(billing)
	info.RequestId = "structured-reject-req"
	info.UserId, info.TokenId, info.TokenKey = user.Id, token.Id, token.Key
	info.UserGroup, info.OriginModelName = "default", "document-model"
	info.UserSetting.BillingPreference = "wallet_only"
	info.PublicTaskID, info.LockedChannel = model.GenerateTaskID(), &channel
	outcome, taskErr := executeTaskSubmissionWith(c, info, func(ctx *gin.Context, ri *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return relay.RelayTaskSubmit(ctx, ri)
	})
	require.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, http.StatusUnauthorized, taskErr.StatusCode)
	assert.True(t, taskErr.ProviderRejected)
	require.NotNil(t, taskErr.Upstream)
	assert.Equal(t, http.StatusUnauthorized, taskErr.Upstream.Status)
	assert.Equal(t, "9", taskErr.Upstream.RetryAfter)
	assert.Equal(t, int32(1), calls.Load(), "a structured 4xx must not retry another plugin")
	assert.Equal(t, 1, billing.refunds, "a structured 4xx must refund the reservation")
	assert.Contains(t, events, "refund")

	var tasks int64
	require.NoError(t, db.Model(&model.Task{}).Where("user_id = ?", user.Id).Count(&tasks).Error)
	assert.Zero(t, tasks)
	respondTaskSubmissionError(c, taskErr)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	require.Eventually(t, func() bool {
		var updated model.User
		var updatedToken model.Token
		if db.First(&updated, user.Id).Error != nil || db.First(&updatedToken, token.Id).Error != nil {
			return false
		}
		return updated.Quota == initial && updated.UsedQuota == 0 && updatedToken.RemainQuota == initial && updatedToken.UsedQuota == 0
	}, 3*time.Second, 10*time.Millisecond)

	var intent model.TaskSubmitIntent
	require.NoError(t, db.Where("idempotency_key = ?", "structured-reject-key").First(&intent).Error)
	assert.Equal(t, model.TaskSubmitIntentStateRejected, intent.State)
}

// TestTLSHandshakeFailureLeavesIntentRetryable locks the WIS-964 fix for the
// cross-border link: a TLS handshake that never completes means the request
// was never written to the wire, so the provider cannot have accepted billable
// work. The intent must be rejected (retryable under the same key), not left
// unknown, and the reservation must be refunded.
func TestTLSHandshakeFailureLeavesIntentRetryable(t *testing.T) {
	require.NoError(t, i18n.Init())
	previousPrices := ratio_setting.ModelPrice2JSONString()
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"tls-model":0.02}`))
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices)) })
	db, dialect := openTaskDialectDatabase(t, &model.User{}, &model.Channel{}, &model.Ability{}, &model.Task{}, &model.TaskSubmitIntent{})
	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
	oldRedis, oldMemory, oldBatch, oldConsume, oldExport := common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(dialect, dialect)
	common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = false, false, false, true, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.SetDatabaseTypes(oldMain, oldLog)
		common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled, common.DataExportEnabled = oldRedis, oldMemory, oldBatch, oldConsume, oldExport
	})

	const source = `
export const meta={apiVersion:1,key:"tls-provider",name:"TLS provider",version:"1.0.0",author:{name:"Test"},models:["tls-model"],fetchMode:"per_task",usageSchema:{units:{type:"number",unit:"count"}}};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/submit",body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:"vendor-job",taskData:resp.body};}
export function extractUsage(){return {units:1};}
export function parseTaskResult(){throw new Error("rejected submissions must not poll");}
export function buildQueryRequest(){throw new Error("rejected submissions must not poll");}
`
	plugin, err := pluginruntime.CompilePlugin(source, pluginruntime.Options{})
	require.NoError(t, err)

	// The listener accepts TCP but never completes the TLS handshake, which is
	// exactly what a congested cross-border link looks like to the transport.
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{selfSignedCert(t)}})
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			// Hold the connection open without handshaking so the client's
			// TLSHandshakeTimeout fires.
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		}
	}()

	initial := int(20 * common.QuotaPerUnit)
	user := model.User{Username: "tls_user", AffCode: "tls_aff", Quota: initial}
	require.NoError(t, db.Create(&user).Error)
	ch := model.Channel{Name: "tls provider", Type: constant.ChannelTypeTaskPlugin}
	require.NoError(t, db.Create(&ch).Error)

	c := taskSubmissionTestContext()
	c.Request.Header.Set("Idempotency-Key", "tls-handshake-key")
	c.Set("group", "default")
	c.Set("username", user.Username)
	c.Set("task_request", map[string]any{"model": "tls-model"})
	c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Plugin: plugin})
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "tls-model")
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://"+listener.Addr().String())
	common.SetContextKey(c, constant.ContextKeyChannelId, ch.Id)
	common.SetContextKey(c, constant.ContextKeyChannelType, ch.Type)
	events := make([]string, 0, 4)
	billing := &taskSubmissionTestBilling{events: &events}
	info := taskSubmissionRelayInfo(billing)
	info.UserId = user.Id
	info.OriginModelName = "tls-model"
	info.UserGroup = "default"
	info.UsingGroup = "default"
	info.IsPlayground = true
	info.UserSetting.BillingPreference = "wallet_only"
	info.PublicTaskID = model.GenerateTaskID()
	info.LockedChannel = &ch

	_, taskErr := executeTaskSubmissionWith(c, info, func(submitCtx *gin.Context, submitInfo *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return relay.RelayTaskSubmit(submitCtx, submitInfo)
	})
	require.NotNil(t, taskErr)
	assert.False(t, c.GetBool(pluginruntime.ContextKeySubmitAttempted),
		"a TLS handshake failure must roll back the submit-attempt marker")
	assert.Equal(t, 1, billing.refunds, "a request that never left must refund the reservation")

	var stored model.TaskSubmitIntent
	require.NoError(t, db.Where("idempotency_key = ?", "tls-handshake-key").First(&stored).Error)
	assert.Equal(t, model.TaskSubmitIntentStateRejected, stored.State,
		"a handshake failure must leave the intent retryable, not unknown")
}

// selfSignedCert builds a throwaway certificate for the handshake-fixture.
func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoError(t, err)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestStructuredSubmitPreservesRetryPolicy(t *testing.T) {
	c := taskSubmissionTestContext()
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{
		Route: pluginruntime.Route{Type: pluginruntime.RouteTypeSubmit, UpstreamError: pluginruntime.RouteUpstreamErrorStructured},
	})
	for _, tc := range []struct {
		status           int
		providerRejected bool
		want             string
	}{
		{400, true, "stop"}, {401, true, "stop"}, {403, true, "stop"}, {408, true, "stop"}, {429, true, "stop"},
		{503, false, "retry"}, {504, false, "stop"}, {524, false, "stop"},
	} {
		taskErr := &dto.TaskError{
			StatusCode:       tc.status,
			ProviderRejected: tc.providerRejected,
			Upstream:         &dto.TaskUpstreamError{Status: tc.status},
		}
		assert.Equal(t, tc.want, decideTaskRetry(c, taskErr, 1).Action, tc.status)
		assert.Equal(t, "stop", decideTaskRetry(c, taskErr, 0).Action, tc.status)
	}
}

func TestAcceptedSubmitStreamNeverRetries(t *testing.T) {
	c := taskSubmissionTestContext()
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "task_accepted", Source: "system"}, decideTaskRetry(c, &dto.TaskError{StatusCode: 502, LocalError: true, NoRetry: true}, 3))
}

// A submit request that reached the transport may have been billed even when
// its reply never arrived, so an unset NoRetry must not replay the attempt.
func TestAttemptedSubmitNeverRetries(t *testing.T) {
	c := taskSubmissionTestContext()
	c.Set(pluginruntime.ContextKeySubmitAttempted, true)
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "task_accepted", Source: "system"},
		decideTaskRetry(c, &dto.TaskError{StatusCode: http.StatusBadGateway}, 3))
}

// Local task rejections carry a message but no cause; the response and the
// decision record must still be produced.
func TestRespondTaskSubmissionErrorWithoutCause(t *testing.T) {
	previousErrorLog := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = false
	t.Cleanup(func() { constant.ErrorLogEnabled = previousErrorLog })
	c := taskSubmissionTestContext()
	taskErr := &dto.TaskError{Code: "get_channel_failed", Message: "no channel", StatusCode: http.StatusServiceUnavailable, LocalError: true}
	require.NotPanics(t, func() { respondTaskSubmissionError(c, taskErr) })
	assert.Equal(t, http.StatusServiceUnavailable, c.Writer.Status())
	events := service.RequestPolicy(c).Events()
	require.Len(t, events, 1)
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "request_failed", Source: "system"}, events[0].Decision)
	assert.Equal(t, http.StatusServiceUnavailable, events[0].Status)
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"}, decideTaskRetry(c, &dto.TaskError{StatusCode: http.StatusForbidden, LocalError: true, Message: "billing"}, 2), "local errors stop once the status rules do not force a retry")
}

func TestExecuteTaskSubmissionRefundsWhenFinalReserveFails(t *testing.T) {
	events := []string{}
	setupTaskSubmissionDatabase(t, true, &events)
	billing := &taskSubmissionTestBilling{events: &events, reserveErr: errors.New("insufficient funds")}
	c := taskSubmissionTestContext()
	info := taskSubmissionRelayInfo(billing)
	outcome, taskErr := executeTaskSubmissionWith(c, info, func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		return &relay.TaskSubmitResult{Platform: "plugin", Quota: 600, Immediate: &relaycommon.TaskInfo{Status: "SUCCESS"}}, nil
	})
	require.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
	assert.Equal(t, []string{"reserve", "refund"}, events)
	assert.Equal(t, 1, billing.refunds)
	assert.False(t, c.Writer.Written())
}

// R2 回归（重要 3、变异 O / E）：受限子 Key 的异步任务只要已经落库且未到终态，在途预占就留到终态；
// 事件流已经转发给客户端的提交也一样，否则终态的差额退不回子 Key。只有立即终态的提交当场结算。
func TestExecuteTaskSubmissionRetainsStrictHoldUntilTerminal(t *testing.T) {
	for _, tc := range []struct {
		name              string
		streamRelayed     bool
		immediateTerminal bool
		wantRemain        int
		wantWallet        int
	}{
		{name: "durable task keeps the hold", wantRemain: 20, wantWallet: 920},
		{name: "relayed event stream still keeps the hold", streamRelayed: true, wantRemain: 20, wantWallet: 920},
		{name: "immediate terminal task settles now", immediateTerminal: true, wantRemain: 20, wantWallet: 920},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disableTaskSubmissionQuotaReminders(t)
			previousLogConsume := common.LogConsumeEnabled
			common.LogConsumeEnabled = false
			t.Cleanup(func() { common.LogConsumeEnabled = previousLogConsume })

			database, dialect := openTaskDialectDatabase(t, &model.User{}, &model.Token{}, &model.TokenQuotaHold{},
				&model.Task{}, &model.Channel{}, &model.Ability{}, &model.WischoicerRechargeCredit{})
			previousDB, previousLogDB := model.DB, model.LOG_DB
			previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
			previousRedis, previousMemoryCache := common.RedisEnabled, common.MemoryCacheEnabled
			model.DB, model.LOG_DB = database, database
			common.SetDatabaseTypes(dialect, dialect)
			common.RedisEnabled, common.MemoryCacheEnabled = false, false
			t.Cleanup(func() {
				drainTaskSubmissionPool(t)
				model.DB, model.LOG_DB = previousDB, previousLogDB
				common.SetDatabaseTypes(previousMain, previousLog)
				common.RedisEnabled, common.MemoryCacheEnabled = previousRedis, previousMemoryCache
			})

			const userID, tokenID, preConsumed = 7301, 7301, 80
			require.NoError(t, database.Create(&model.User{
				Id: userID, Username: "strict-task-user", Role: common.RoleCommonUser,
				Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1, Quota: 1000, AffCode: "AFF7301",
			}).Error)
			require.NoError(t, database.Create(&model.Token{
				Id: tokenID, UserId: userID, Key: "strict-task-key", Status: common.TokenStatusEnabled,
				ExpiredTime: -1, RemainQuota: 100, StrictQuotaCap: true,
			}).Error)
			require.NoError(t, database.Create(&model.Channel{Id: 1, Type: constant.ChannelTypeTaskPlugin, Key: "test-key", Name: "plugin"}).Error)

			info := taskSubmissionRelayInfo(nil)
			info.UserId, info.TokenId, info.TokenKey = userID, tokenID, "strict-task-key"
			info.RequestId = "req:strict-task-1"
			info.TokenStrictQuotaCap, info.StrictTokenRemainQuota = true, 100
			info.UserSetting = relaykitdto.UserSetting{BillingPreference: "wallet_only"}
			c := taskSubmissionTestContext()
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			// 与 service.PreConsumeBilling 一致：建好会话后挂到 relayInfo，控制器流程才会结算它。
			session, apiErr := service.NewBillingSession(c, info, preConsumed)
			require.Nil(t, apiErr)
			require.NotNil(t, session)
			info.Billing = session
			if tc.streamRelayed {
				_, err := c.Writer.WriteString("data: {\"type\":\"accepted\"}\n\n")
				require.NoError(t, err)
			}

			submit := func(*gin.Context, *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
				result := &relay.TaskSubmitResult{UpstreamTaskID: "upstream_private", Platform: constant.TaskPlatform("plugin"), Quota: preConsumed}
				if tc.immediateTerminal {
					result.Immediate = &relaycommon.TaskInfo{Status: model.TaskStatusSuccess}
				}
				return result, nil
			}
			outcome, taskErr := executeTaskSubmissionWith(c, info, submit)
			require.Nil(t, taskErr)
			require.NotNil(t, outcome)

			inFlight, err := model.GetTokenQuotaInFlight(userID, tokenID)
			require.NoError(t, err)
			if tc.immediateTerminal {
				assert.Zero(t, inFlight.InFlightQuota, "立即终态的提交当场结算")
			} else {
				require.Len(t, inFlight.Items, 1, "任务执行期必须仍有在途记录")
				assert.Equal(t, "task_public", inFlight.Items[0].HoldID, "预占用 PublicTaskID，终态才找得到")
				assert.Equal(t, model.TokenQuotaHoldSourceTask, inFlight.Items[0].Source)
				assert.Equal(t, preConsumed, inFlight.InFlightQuota)
			}
			assert.Equal(t, "task_public", outcome.Task.PrivateData.PublicTaskID)
			assert.True(t, outcome.Task.PrivateData.StrictQuotaCap, "提交时把策略位快照进任务")
			var stored model.Task
			require.NoError(t, database.Where("task_id = ?", "task_public").First(&stored).Error)
			assert.True(t, stored.PrivateData.StrictQuotaCap, "快照随任务行落库，终态不回读令牌行")
			var remain int
			require.NoError(t, database.Model(&model.Token{}).Where("id = ?", tokenID).Select("remain_quota").Scan(&remain).Error)
			assert.Equal(t, tc.wantRemain, remain)
			wallet, err := model.GetUserQuota(userID, false)
			require.NoError(t, err)
			assert.Equal(t, tc.wantWallet, wallet)

			if tc.immediateTerminal {
				return
			}
			// 终态：实际消费 30、预扣 80，差额 50 必须退回子 Key 与钱包，各只退一次。
			service.RecalculateTaskQuota(context.Background(), outcome.Task, 30, common.NewMessage("actual below reserve"))
			require.NoError(t, database.Model(&model.Token{}).Where("id = ?", tokenID).Select("remain_quota").Scan(&remain).Error)
			assert.Equal(t, 70, remain, "余额 20→70，事件流已转发的提交也必须退到差额")
			wallet, err = model.GetUserQuota(userID, false)
			require.NoError(t, err)
			assert.Equal(t, 970, wallet)
			inFlight, err = model.GetTokenQuotaInFlight(userID, tokenID)
			require.NoError(t, err)
			assert.Zero(t, inFlight.InFlightQuota, "终态释放在途预占")
		})
	}
}

// 令牌预扣失败属于本机校验拒绝：不发起上游请求、不触发重试、不归因成上游响应，也不写渠道错误日志或触发渠道自动禁用。
func TestTaskPreConsumeFailureIsLocalAndDoesNotRetryOrLogChannelError(t *testing.T) {
	db := setupTaskBillingDatabase(t)
	previousRetries, previousDisable, previousErrorLog := common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled
	common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = 2, true, true
	t.Cleanup(func() {
		common.RetryTimes, common.AutomaticDisableChannelEnabled, constant.ErrorLogEnabled = previousRetries, previousDisable, previousErrorLog
	})
	service.InitHttpClient()
	withTieredBillingConfig(t, map[string]string{"document-model": "tiered_expr"}, map[string]string{"document-model": `tier("fixed",0.01)`})

	const source = `
export const meta={apiVersion:1,key:"preconsume-local",name:"Preconsume local",version:"1.0.0",author:{name:"Test"},models:["document-model"],fetchMode:"per_task",
routes:[{method:"POST",path:"/plugin/preconsume",type:"submit",decode:"create",render:"show"}]};
export const native={
  create(ctx){return {kind:"submit",model:ctx.body.value.model,requestBody:ctx.body.value};},
  show(ctx,task){return {id:task.task_id};}
};
export function buildSubmitRequest(ctx){return {url:ctx.baseUrl+"/submit",body:ctx.requestBody};}
export function parseSubmitResponse(ctx,resp){return {taskId:resp.body.id,taskData:resp.body};}
export function buildQueryRequest(){return {};}
export function parseTaskResult(){return {status:"SUCCESS"};}
`
	registry := pluginruntime.NewRegistry()
	_, err := registry.Register(source, pluginruntime.Options{})
	require.NoError(t, err)
	gen := registry.Generation()
	candidates := gen.LookupDeclaredRoutes("POST", "/plugin/preconsume")
	require.Len(t, candidates, 1)

	var upstreamCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"should-not-run"}`))
	}))
	defer server.Close()

	user := model.User{Username: "preconsume_user", AffCode: "preconsume_u", Quota: int(20 * common.QuotaPerUnit)}
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "preconsume-exhausted-token", Name: "exhausted-key", RemainQuota: -17065, UnlimitedQuota: false}
	require.NoError(t, db.Create(&token).Error)
	channel := model.Channel{
		Name:    "upstream-channel",
		Type:    constant.ChannelTypeTaskPlugin,
		Key:     "test-key",
		Status:  common.ChannelStatusEnabled,
		AutoBan: common.GetPointer(1),
		BaseURL: &server.URL,
	}
	channel.SetSetting(relaykitdto.ChannelSettings{TaskPluginKey: candidates[0].Plugin.Meta.Key})
	require.NoError(t, db.Create(&channel).Error)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/plugin/preconsume", strings.NewReader(`{"model":"document-model"}`))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("group", "default")
	c.Set("username", user.Username)
	c.Set("id", user.Id)
	c.Set("token_id", token.Id)
	c.Set("token_name", token.Name)
	c.Set("original_model", "document-model")
	c.Set("auto_ban", true)
	c.Set(pluginruntime.ContextKeyPinnedRoute, pluginruntime.PinnedRoute{
		Generation: gen,
		Plugin:     candidates[0].Plugin,
		Route:      candidates[0].Route,
		Candidates: candidates,
	})
	middleware.PrepareTaskPluginRoute()(c)
	require.False(t, c.IsAborted(), rec.Body.String())
	require.Nil(t, middleware.SetupContextForSelectedChannel(c, &channel, "document-model"))

	info := taskSubmissionRelayInfo(nil)
	info.RequestId = "preconsume-local-req"
	info.UserId, info.TokenId, info.TokenKey = user.Id, token.Id, token.Key
	info.UserGroup, info.OriginModelName = "default", "document-model"
	info.UserSetting.BillingPreference = "wallet_only"
	info.PublicTaskID, info.LockedChannel = model.GenerateTaskID(), &channel

	outcome, taskErr := executeTaskSubmissionWith(c, info, relay.RelayTaskSubmit)
	require.Nil(t, outcome)
	require.NotNil(t, taskErr)
	assert.Equal(t, http.StatusForbidden, taskErr.StatusCode)
	assert.Equal(t, string(kittypes.ErrorCodePreConsumeTokenQuotaFailed), taskErr.Code)
	assert.True(t, taskErr.LocalError)
	assert.Contains(t, taskErr.Message, "token quota is not enough")
	assert.Zero(t, upstreamCalls.Load(), "预扣费失败不得向上游发请求")
	assert.Equal(t, 1, service.RequestPolicy(c).Attempts, "本机令牌额度不足不得重试")
	assert.Len(t, c.GetStringSlice("use_channel"), 1)

	events := service.RequestPolicy(c).Events()
	require.Len(t, events, 3)
	assert.Equal(t, service.PolicyDecision{Action: "attempt", Reason: "channel_selected", Source: "routing"}, events[0].Decision)
	assert.Equal(t, "local", events[1].ErrorSource)
	assert.Equal(t, string(kittypes.ErrorCodePreConsumeTokenQuotaFailed), events[1].ErrorCode)
	assert.Equal(t, service.PolicyDecision{Action: "failure", Reason: "local_rejection", Source: "local"}, events[1].Decision)
	assert.Equal(t, service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"}, events[2].Decision)
	assert.Equal(t, "unchanged", events[2].Health)

	var errorLogCount int64
	require.NoError(t, db.Model(&model.Log{}).Where("type = ?", model.LogTypeError).Count(&errorLogCount).Error)
	assert.Zero(t, errorLogCount, "本机预扣费失败不应写入渠道错误日志")

	var storedChannel model.Channel
	require.NoError(t, db.First(&storedChannel, channel.Id).Error)
	assert.Equal(t, common.ChannelStatusEnabled, storedChannel.Status)

	respondTaskSubmissionError(c, taskErr)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Len(t, service.RequestPolicy(c).Events(), 3, "已有终止决策时不重复追加终态事件")
}

func TestTaskErrorAdaptationAndRetryPolicy(t *testing.T) {
	previousAutoDisable := common.AutomaticDisableChannelEnabled
	common.AutomaticDisableChannelEnabled = true
	t.Cleanup(func() { common.AutomaticDisableChannelEnabled = previousAutoDisable })

	assert.Nil(t, service.TaskErrorFromAPIError(nil))
	assert.Nil(t, taskSubmissionAPIError(nil))

	nilCauseLocalErr := kittypes.NewErrorWithStatusCode(
		errors.New("placeholder"),
		kittypes.ErrorCodePreConsumeTokenQuotaFailed,
		http.StatusForbidden,
		kittypes.ErrOptionWithSkipRetry(),
	)
	nilCauseLocalErr.Err = nil

	for _, tc := range []struct {
		name           string
		taskErr        *dto.TaskError
		retryTimes     int
		wantLocal      bool
		wantSource     string
		wantCode       kittypes.ErrorCode
		wantDisable    bool
		wantDecision   service.PolicyDecision
		wantMsgContain string
	}{
		{
			name: "pre-consume token quota 403",
			taskErr: service.TaskErrorFromAPIError(kittypes.NewErrorWithStatusCode(
				errors.New("token quota is not enough, token remain quota: ＄-0.034130, need quota: ＄0.002764"),
				kittypes.ErrorCodePreConsumeTokenQuotaFailed,
				http.StatusForbidden,
				kittypes.ErrOptionWithSkipRetry(),
				kittypes.ErrOptionWithNoRecordErrorLog(),
			)),
			retryTimes:     2,
			wantLocal:      true,
			wantSource:     "local",
			wantCode:       kittypes.ErrorCodePreConsumeTokenQuotaFailed,
			wantDisable:    false,
			wantDecision:   service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
			wantMsgContain: "token quota is not enough",
		},
		{
			name: "pre-consume db 500 skip retry",
			taskErr: service.TaskErrorFromAPIError(kittypes.NewError(
				errors.New("database unavailable"),
				kittypes.ErrorCodeUpdateDataError,
				kittypes.ErrOptionWithSkipRetry(),
			)),
			retryTimes:   2,
			wantLocal:    true,
			wantSource:   "local",
			wantCode:     kittypes.ErrorCodeUpdateDataError,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
		},
		{
			name:         "TaskErrorFromAPIError handles nil inner Err",
			taskErr:      service.TaskErrorFromAPIError(nilCauseLocalErr),
			retryTimes:   1,
			wantLocal:    true,
			wantSource:   "local",
			wantCode:     kittypes.ErrorCodePreConsumeTokenQuotaFailed,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
		},
		{
			name: "TaskErrorFromAPIError preserves upstream error",
			taskErr: service.TaskErrorFromAPIError(kittypes.NewOpenAIError(
				errors.New("Permission denied"),
				kittypes.ErrorCodeBadResponseStatusCode,
				http.StatusForbidden,
			)),
			retryTimes:   1,
			wantLocal:    false,
			wantSource:   "upstream",
			wantCode:     kittypes.ErrorCodeBadResponseStatusCode,
			wantDisable:  true,
			wantDecision: service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"},
		},
		{
			name:         "local wrapper without NewAPIError stays local",
			taskErr:      &dto.TaskError{Code: "get_channel_failed", Message: "Permission denied", StatusCode: http.StatusForbidden, LocalError: true},
			retryTimes:   2,
			wantLocal:    true,
			wantSource:   "local",
			wantCode:     kittypes.ErrorCodeGetChannelFailed,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "stop", Reason: "local_rejection", Source: "system"},
		},
		{
			name:         "transport error keeps transport source",
			taskErr:      service.TaskErrorWrapper(errors.New("dial tcp timeout"), "do_request_failed", http.StatusInternalServerError),
			retryTimes:   1,
			wantLocal:    false,
			wantSource:   "transport",
			wantCode:     kittypes.ErrorCodeDoRequestFailed,
			wantDisable:  false,
			wantDecision: service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"},
		},
		{
			name:         "upstream 403 keeps upstream source and disable check",
			taskErr:      service.TaskErrorWrapper(errors.New("Permission denied"), "fail_to_fetch_task", http.StatusForbidden),
			retryTimes:   1,
			wantLocal:    false,
			wantSource:   "upstream",
			wantCode:     kittypes.ErrorCodeBadResponseStatusCode,
			wantDisable:  true,
			wantDecision: service.PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "system"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NotNil(t, tc.taskErr)
			assert.Equal(t, tc.wantLocal, tc.taskErr.LocalError)
			if tc.wantMsgContain != "" {
				assert.Contains(t, tc.taskErr.Message, tc.wantMsgContain)
			}

			apiErr := taskSubmissionAPIError(tc.taskErr)
			require.NotNil(t, apiErr)
			assert.Equal(t, tc.wantSource, service.RelayErrorSource(apiErr))
			assert.Equal(t, tc.wantCode, apiErr.GetErrorCode())
			assert.Equal(t, tc.wantDisable, service.ShouldDisableChannel(apiErr))

			c := taskSubmissionTestContext()
			assert.Equal(t, tc.wantDecision, decideTaskRetry(c, tc.taskErr, tc.retryTimes))
		})
	}
}
