package service

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func imageTaskWithPluginExecution(taskID, action string) *model.Task {
	return &model.Task{
		TaskID:   taskID,
		Platform: constant.TaskPlatform("apinebula-connect"),
		Action:   action,
		Status:   model.TaskStatusInProgress,
		Data:     []byte(`{}`),
		PrivateData: model.TaskPrivateData{
			UpstreamTaskID: "upstream-" + taskID,
			Execution: &model.TaskExecutionSnapshot{
				TaskPlugin: &model.TaskPluginSnapshot{
					Key: "wis-apinebula-connect", Name: "ApiNebula", Version: "2.2.0", APIVersion: 1,
				},
			},
		},
	}
}

func TestProjectTaskPluginImageDataKeepsOnlyPollingAndArtifactFields(t *testing.T) {
	task := imageTaskWithPluginExecution("task_projection_fields", "generate")
	raw := []byte(`{
		"id":"upstream-1","object":"image.task","model":"image-model","status":"completed",
		"created_at":1700000000,"completed_at":1700000005,"prompt":"private prompt echo","negative_prompt":"hidden",
		"error":{"message":"upstream echo"},"extra":"raw-upstream-field",
		"images":["data:image/png;base64,aGVsbG8=","https://cdn.example/inline.png",123],
		"storedImage":true,"requestId":"req-sync-1",
		"detail":{"response_format":"url","extra":"discard","data":[
			{"download_url":"https://cdn.example/1.png","b64_json":"aGVsbG8=","url":"https://cdn.example/echo.png"},
			{"download_url":"data:image/png;base64,aGVsbG8="},
			{"download_url":"https://cdn.example/2.png"}
		]}
	}`)
	projected := ProjectTaskPluginImageData(context.Background(), task, "generate", raw)
	assert.JSONEq(t, `{
		"model":"image-model","requestId":"req-sync-1","storedImage":true,
		"images":["https://cdn.example/inline.png"],
		"detail":{"data":[{"download_url":"https://cdn.example/1.png"},{"download_url":"https://cdn.example/2.png"}]}
	}`, string(projected))
	for _, forbidden := range []string{
		"private prompt echo", "data:image", "aGVsbG8", "raw-upstream-field", "b64_json",
		"response_format", `"object"`, `"status"`, "created_at", "upstream echo",
	} {
		assert.NotContains(t, string(projected), forbidden)
	}
}

func TestProjectTaskPluginImageDataLeavesOtherTasksUntouched(t *testing.T) {
	raw := []byte(`{"prompt":"keep","detail":{"data":[{"download_url":"https://cdn.example/1.png"}]}}`)
	cases := []struct {
		name   string
		task   *model.Task
		action string
	}{
		{"nil task", nil, "generate"},
		{"non-plugin task", &model.Task{TaskID: "task_go", Action: "generate"}, "generate"},
		{"plugin video task", imageTaskWithPluginExecution("task_video", "image_to_video"), "image_to_video"},
		{"plugin task without image action", imageTaskWithPluginExecution("task_other", ""), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, raw, ProjectTaskPluginImageData(context.Background(), tc.task, tc.action, raw))
		})
	}
}

func TestProjectTaskPluginImageDataBoundsOversizedInput(t *testing.T) {
	task := imageTaskWithPluginExecution("task_projection_oversize", "generate")
	long := strings.Repeat("a", 1024)
	entries := make([]string, 0, 80)
	for i := range 80 {
		entries = append(entries, `{"download_url":"https://cdn.example/`+long+`-`+strconv.Itoa(i)+`.png"}`)
	}
	raw := []byte(`{"model":"image-model","detail":{"data":[` + strings.Join(entries, ",") + `]}}`)
	projected := ProjectTaskPluginImageData(context.Background(), task, "generate", raw)
	assert.LessOrEqual(t, len(projected), maxProjectedImageTaskDataBytes)
	var parsed map[string]any
	require.NoError(t, common.Unmarshal(projected, &parsed))
	require.Equal(t, "image-model", parsed["model"])
	detail := parsed["detail"].(map[string]any)
	data := detail["data"].([]any)
	require.NotEmpty(t, data)
	assert.True(t, strings.HasPrefix(data[0].(map[string]any)["download_url"].(string), "https://cdn.example/"))

	hugeURL := `{"images":["https://cdn.example/` + strings.Repeat("a", maxProjectedImageTaskURLLen) + `"],
		"detail":{"data":[{"download_url":"https://cdn.example/only.png"}]}}`
	assert.JSONEq(t,
		`{"detail":{"data":[{"download_url":"https://cdn.example/only.png"}]}}`,
		string(ProjectTaskPluginImageData(context.Background(), task, "generate", []byte(hugeURL))),
	)
	assert.Equal(t, []byte("{}"), ProjectTaskPluginImageData(context.Background(), task, "generate", []byte(`not-json`)))
	assert.Equal(t, []byte("{}"), ProjectTaskPluginImageData(context.Background(), task, "generate", []byte(`["array"]`)))
}

func TestBatchTaskPollingProjectsImageTaskData(t *testing.T) {
	truncate(t)
	const channelID = 9001
	seedTaskPollingChannel(t, channelID, true)
	task := imageTaskWithPluginExecution("task_batch_image", "generate")
	task.UserId = 1
	task.ChannelId = channelID
	task.Progress = "30%"
	task.UpdatedAt = time.Now().Unix()
	task.CreatedAt = time.Now().Unix()
	task.PrivateData.UpstreamTaskID = "upstream-batch-image"
	require.NoError(t, model.DB.Create(task).Error)
	adaptor := &batchPollingAdaptor{results: map[string]*BatchTaskResult{
		"upstream-batch-image": {
			TaskInfo: relaycommon.TaskInfo{TaskID: "upstream-batch-image", Status: model.TaskStatusSuccess, Progress: "100%"},
			Data: map[string]any{
				"id": "upstream-batch-image", "status": "completed", "prompt": "private prompt echo",
				"detail": map[string]any{"data": []any{
					map[string]any{"download_url": "https://cdn.example/batch.png", "b64_json": "aGVsbG8="},
				}},
			},
		},
	}}
	require.NoError(t, UpdateBatchTasks(context.Background(), adaptor,
		map[int][]string{channelID: {"upstream-batch-image"}},
		map[string]*model.Task{"upstream-batch-image": task},
	))
	var persisted model.Task
	require.NoError(t, model.DB.First(&persisted, task.ID).Error)
	assert.EqualValues(t, model.TaskStatusSuccess, persisted.Status)
	assert.JSONEq(t, `{"detail":{"data":[{"download_url":"https://cdn.example/batch.png"}]}}`, string(persisted.Data))
}

func TestBuildTaskPluginViewReadsLegacyTaskDataShape(t *testing.T) {
	legacy := []byte(`{"id":"upstream-legacy","object":"image.task","model":"image-model","status":"completed","prompt":"private prompt echo","detail":{"response_format":"url","data":[{"download_url":"https://cdn.example/legacy.png"}]}}`)
	task := imageTaskWithPluginExecution("task_legacy_view", "generate")
	task.Status = model.TaskStatusSuccess
	task.Data = legacy
	view, err := BuildTaskPluginView(task)
	require.NoError(t, err)
	data, ok := view.Data.(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "image-model", data["model"])
	detail := data["detail"].(map[string]any)
	assert.Len(t, detail["data"].([]any), 1)
	assert.Equal(t, string(legacy), string(task.Data), "read paths do not rewrite legacy snapshots")
}
