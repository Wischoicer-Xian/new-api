package service

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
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

func captureWarnOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	common.LogWriterMu.Lock()
	previous := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &output
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = previous
		common.LogWriterMu.Unlock()
	})
	return &output
}

func TestProjectTaskPluginImageDataKeepsOnlyPollingAndArtifactFields(t *testing.T) {
	output := captureWarnOutput(t)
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
	warn := output.String()
	assert.Contains(t, warn, "task task_projection_fields image task data dropped entries:")
	assert.Contains(t, warn, "detail_invalid_url=1")
	assert.Contains(t, warn, "images_invalid_url=2")
	assert.NotContains(t, warn, "data:image")
	assert.NotContains(t, warn, "https://cdn.example/")
}

func TestProjectTaskPluginImageDataActionVocabulary(t *testing.T) {
	raw := []byte(`{"prompt":"keep","detail":{"data":[{"download_url":"https://cdn.example/1.png"}]}}`)
	want := `{"detail":{"data":[{"download_url":"https://cdn.example/1.png"}]}}`
	task := imageTaskWithPluginExecution("task_action_vocabulary", "generate")
	for _, action := range []string{"generate", "edit", "EDIT", " edit ", "Generate"} {
		projected := ProjectTaskPluginImageData(context.Background(), task, action, raw)
		assert.JSONEq(t, want, string(projected), "action=%q must project", action)
	}
	for _, action := range []string{"image_to_video", "text_to_image", "image_to_image", "remix", "edti", ""} {
		projected := ProjectTaskPluginImageData(context.Background(), task, action, raw)
		assert.Equal(t, raw, projected, "action=%q must stay untouched", action)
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

func TestProjectTaskPluginImageDataDropsInvalidURLsWithWarn(t *testing.T) {
	output := captureWarnOutput(t)
	task := imageTaskWithPluginExecution("task_projection_urls", "generate")
	overlong := "https://cdn.example/" + strings.Repeat("b", 4096) + ".png"
	raw := []byte(`{
		"images":["https://cdn.example/inline.png","ftp://cdn.example/inline-ftp.png"],
		"detail":{"data":[
			{"download_url":"https://cdn.example/ok.png"},
			{"download_url":"http://cdn.example/plain.png"},
			{"download_url":"ftp://cdn.example/ftp.png"},
			{"download_url":"file://cdn.example/file.png"},
			{"download_url":"//cdn.example/proto-relative.png"},
			{"download_url":"https://cdn.example/space here.png"},
			{"download_url":` + strconv.Quote(overlong) + `},
			{"download_url":"data:image/png;base64,aGVsbG8="},
			{"download_url":123},
			{"other":"missing-download-url"}
		]}
	}`)
	projected := ProjectTaskPluginImageData(context.Background(), task, "generate", raw)
	assert.JSONEq(t, `{
		"images":["https://cdn.example/inline.png"],
		"detail":{"data":[{"download_url":"https://cdn.example/ok.png"},{"download_url":"http://cdn.example/plain.png"}]}
	}`, string(projected))
	warn := output.String()
	assert.Contains(t, warn, "task task_projection_urls image task data dropped entries: detail_invalid_url=7 detail_overlong_url=1 detail_oversize=0 images_invalid_url=1 images_overlong_url=0 images_oversize=0")
	for _, dropped := range []string{"ftp://", "file://", "proto-relative", "space here", overlong, "data:image", "missing-download-url"} {
		assert.NotContains(t, warn, dropped)
	}
}

func TestProjectTaskPluginImageDataBoundsOversizedInput(t *testing.T) {
	output := captureWarnOutput(t)
	task := imageTaskWithPluginExecution("task_projection_oversize", "generate")
	long := strings.Repeat("a", 1024)
	entries := make([]string, 0, 80)
	for i := range 80 {
		entries = append(entries, `{"download_url":"https://cdn.example/`+long+`-`+strconv.Itoa(i)+`.png"}`)
	}
	raw := []byte(`{"model":"image-model","detail":{"data":[` + strings.Join(entries, ",") + `]}}`)
	projected := ProjectTaskPluginImageData(context.Background(), task, "generate", raw)
	assert.LessOrEqual(t, len(projected), 64<<10)
	var parsed map[string]any
	require.NoError(t, common.Unmarshal(projected, &parsed))
	require.Equal(t, "image-model", parsed["model"])
	detail := parsed["detail"].(map[string]any)
	data := detail["data"].([]any)
	require.NotEmpty(t, data)
	assert.Equal(t, "https://cdn.example/"+long+"-0.png", data[0].(map[string]any)["download_url"])
	lastURL := data[len(data)-1].(map[string]any)["download_url"].(string)
	assert.Equal(t, "https://cdn.example/"+long+"-"+strconv.Itoa(len(data)-1)+".png", lastURL,
		"truncation keeps a contiguous prefix of detail entries")
	warn := output.String()
	assert.Contains(t, warn, "detail_oversize="+strconv.Itoa(80-len(data)))
	assert.Contains(t, warn, "detail_invalid_url=0 detail_overlong_url=0")
	assert.NotContains(t, warn, long)

	output.Reset()
	hugeURL := `{"images":["https://cdn.example/` + strings.Repeat("c", 4096) + `"],
		"detail":{"data":[{"download_url":"https://cdn.example/only.png"}]}}`
	assert.JSONEq(t,
		`{"detail":{"data":[{"download_url":"https://cdn.example/only.png"}]}}`,
		string(ProjectTaskPluginImageData(context.Background(), task, "generate", []byte(hugeURL))),
	)
	assert.Contains(t, output.String(), "images_overlong_url=1")
	assert.NotContains(t, output.String(), strings.Repeat("c", 64))

	output.Reset()
	assert.Equal(t, []byte("{}"), ProjectTaskPluginImageData(context.Background(), task, "generate", []byte(`not-json`)))
	assert.Equal(t, []byte("{}"), ProjectTaskPluginImageData(context.Background(), task, "generate", []byte(`["array"]`)))
	assert.Contains(t, output.String(), "task task_projection_oversize image task data is not a JSON object; dropped 8 bytes")
	assert.Contains(t, output.String(), "task task_projection_oversize image task data is not a JSON object; dropped 9 bytes")
}

func TestProjectTaskPluginImageDataLogsBudgetDropAndKeepsPrefix(t *testing.T) {
	output := captureWarnOutput(t)
	task := imageTaskWithPluginExecution("task_projection_budget", "generate")
	const urlLen = 4096
	prefix := "https://cdn.example/"
	urls := make([]string, 0, 17)
	entries := make([]string, 0, 17)
	for i := range 17 {
		suffix := fmt.Sprintf("-%02d.png", i)
		url := prefix + strings.Repeat("b", urlLen-len(prefix)-len(suffix)) + suffix
		require.Len(t, url, urlLen)
		urls = append(urls, url)
		entries = append(entries, fmt.Sprintf(`{"download_url":%q}`, url))
	}
	raw := []byte(`{"detail":{"data":[` + strings.Join(entries, ",") + `]}}`)
	projected := ProjectTaskPluginImageData(context.Background(), task, "generate", raw)
	assert.LessOrEqual(t, len(projected), 64<<10)
	var parsed map[string]any
	require.NoError(t, common.Unmarshal(projected, &parsed))
	data := parsed["detail"].(map[string]any)["data"].([]any)
	require.Len(t, data, 15, "15 full-length URLs fit the 64 KiB budget")
	for i, entry := range data {
		assert.Equal(t, urls[i], entry.(map[string]any)["download_url"], "kept detail entry %d", i)
	}
	warn := output.String()
	assert.Contains(t, warn, "task task_projection_budget image task data dropped entries: detail_invalid_url=0 detail_overlong_url=0 detail_oversize=2 images_invalid_url=0 images_overlong_url=0 images_oversize=0")
	assert.Contains(t, warn, "original_bytes="+strconv.Itoa(len(raw)))
	assert.Contains(t, warn, "kept_bytes="+strconv.Itoa(len(projected)))
	assert.NotContains(t, warn, strings.Repeat("b", 64))
}

func TestBatchTaskPollingProjectsImageTaskData(t *testing.T) {
	for _, action := range []string{"generate", "edit"} {
		t.Run(action, func(t *testing.T) {
			truncate(t)
			const channelID = 9001
			seedTaskPollingChannel(t, channelID, true)
			upstreamID := "upstream-batch-" + action
			task := imageTaskWithPluginExecution("task_batch_image_"+action, action)
			task.UserId = 1
			task.ChannelId = channelID
			task.Progress = "30%"
			task.UpdatedAt = time.Now().Unix()
			task.CreatedAt = time.Now().Unix()
			task.PrivateData.UpstreamTaskID = upstreamID
			require.NoError(t, model.DB.Create(task).Error)
			adaptor := &batchPollingAdaptor{results: map[string]*BatchTaskResult{
				upstreamID: {
					TaskInfo: relaycommon.TaskInfo{TaskID: upstreamID, Status: model.TaskStatusSuccess, Progress: "100%"},
					Data: map[string]any{
						"id": upstreamID, "status": "completed", "prompt": "private prompt echo",
						"detail": map[string]any{"data": []any{
							map[string]any{"download_url": "https://cdn.example/" + action + ".png", "b64_json": "aGVsbG8="},
						}},
					},
				},
			}}
			require.NoError(t, UpdateBatchTasks(context.Background(), adaptor,
				map[int][]string{channelID: {upstreamID}},
				map[string]*model.Task{upstreamID: task},
			))
			var persisted model.Task
			require.NoError(t, model.DB.First(&persisted, task.ID).Error)
			assert.EqualValues(t, model.TaskStatusSuccess, persisted.Status)
			assert.JSONEq(t, fmt.Sprintf(`{"detail":{"data":[{"download_url":"https://cdn.example/%s.png"}]}}`, action),
				string(persisted.Data))
		})
	}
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
