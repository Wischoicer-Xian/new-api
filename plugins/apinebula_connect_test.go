package plugins_test

import (
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	builtinplugins "github.com/QuantumNous/new-api/plugins"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func loadApiNebulaConnect(t *testing.T) *jsplugin.LoadedPlugin {
	t.Helper()
	source, err := builtinplugins.Source("apinebula-connect")
	require.NoError(t, err)
	plugin, err := jsplugin.NewRegistry().RegisterFactory(source, jsplugin.Options{Key: "apinebula-connect"})
	require.NoError(t, err)
	return plugin
}

func callApiNebula(t *testing.T, plugin *jsplugin.LoadedPlugin, hook string, args ...any) any {
	t.Helper()
	value, err := plugin.Engine.Call(t.Context(), hook, args...)
	require.NoError(t, err)
	return decodePluginValue(t, value)
}

func decodeApiNebulaList(t *testing.T, value any) []any {
	t.Helper()
	encoded, err := common.Marshal(value)
	require.NoError(t, err)
	var decoded []any
	require.NoError(t, common.Unmarshal(encoded, &decoded))
	return decoded
}

func apiNebulaRequestContext(operation string) map[string]any {
	return map[string]any{
		"baseUrl":       "https://apinebula.example",
		"apiKey":        "test-key",
		"model":         "apinebula-gpt-image-2",
		"upstreamModel": "gpt-image-2",
		"requestBody": map[string]any{
			"model":     "apinebula-gpt-image-2",
			"operation": operation,
			"prompt":    "a quiet mountain lake",
		},
	}
}

func TestApiNebulaConnectGenerateAndEdit(t *testing.T) {
	plugin := loadApiNebulaConnect(t)
	assert.Equal(t, "https://img-api.apinebula.cc", plugin.Meta.BaseURL)

	baseContext := apiNebulaRequestContext("generate")
	baseContext["requestBody"].(map[string]any)["quality"] = "high"
	descriptor := callApiNebula(t, plugin, "buildSubmitRequest", baseContext).(map[string]any)
	assert.Equal(t, "https://apinebula.example/v1/image-tasks/generations", descriptor["url"])
	assert.Equal(t, map[string]any{
		"model":   "gpt-image-2",
		"prompt":  "a quiet mountain lake",
		"quality": "high",
	}, descriptor["body"])
	assert.Contains(t, plugin.Meta.Models, "apinebula-gpt-image-2.6")
	assert.Equal(t, "Bearer test-key", descriptor["headers"].(map[string]any)["Authorization"])
	usage := callApiNebula(t, plugin, "extractUsage", baseContext).(map[string]any)
	assert.Equal(t, map[string]any{"image_count": float64(1), "operation": "generate"}, usage)

	editContext := apiNebulaRequestContext("edit")
	editContext["requestBody"].(map[string]any)["images"] = []any{
		map[string]any{"image_url": "https://images.example/first.png"},
		map[string]any{"image_url": "https://images.example/second.png"},
	}
	descriptor = callApiNebula(t, plugin, "buildSubmitRequest", editContext).(map[string]any)
	assert.Equal(t, "https://apinebula.example/v1/image-tasks/edits", descriptor["url"])
	body := descriptor["body"].(map[string]any)
	assert.Equal(t, "edit", descriptor["action"])
	assert.Equal(t, "gpt-image-2", body["model"])
	assert.Equal(t, []any{
		map[string]any{"image_url": "https://images.example/first.png"},
		map[string]any{"image_url": "https://images.example/second.png"},
	}, body["images"])
	usage = callApiNebula(t, plugin, "extractUsage", editContext).(map[string]any)
	assert.Equal(t, map[string]any{"image_count": float64(1), "operation": "edit"}, usage)
}

func TestApiNebulaConnectRejectsInvalidRequests(t *testing.T) {
	plugin := loadApiNebulaConnect(t)
	nineImages := make([]any, 0, 9)
	for index := 1; index <= 9; index++ {
		nineImages = append(nineImages, map[string]any{"image_url": "https://images.example/" + strconv.Itoa(index) + ".png"})
	}
	tests := []struct {
		name string
		body map[string]any
	}{
		{"missing operation", map[string]any{"model": "apinebula-gpt-image-2", "prompt": "a lake"}},
		{"empty prompt", map[string]any{"model": "apinebula-gpt-image-2", "operation": "generate"}},
		{"unsupported quality", map[string]any{"model": "apinebula-gpt-image-2", "operation": "generate", "prompt": "a lake", "quality": "ultra"}},
		{"multiple outputs", map[string]any{"model": "apinebula-gpt-image-2", "operation": "generate", "prompt": "a lake", "n": 2}},
		{"unsupported size", map[string]any{"model": "apinebula-gpt-image-2", "operation": "generate", "prompt": "a lake", "size": "1536x1024"}},
		{"generation with images", map[string]any{
			"model": "apinebula-gpt-image-2", "operation": "generate", "prompt": "a lake",
			"images": []any{map[string]any{"image_url": "https://images.example/a.png"}},
		}},
		{"edit without images", map[string]any{"model": "apinebula-gpt-image-2", "operation": "edit", "prompt": "add snow"}},
		{"edit image without url", map[string]any{
			"model": "apinebula-gpt-image-2", "operation": "edit", "prompt": "add snow",
			"images": []any{map[string]any{"image_url": ""}},
		}},
		{"edit image with unsafe scheme", map[string]any{
			"model": "apinebula-gpt-image-2", "operation": "edit", "prompt": "add snow",
			"images": []any{map[string]any{"image_url": "file:///etc/passwd"}},
		}},
		{"edit with too many images", map[string]any{
			"model": "apinebula-gpt-image-2", "operation": "edit", "prompt": "add snow", "images": nineImages,
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
				"baseUrl": "https://apinebula.example", "apiKey": "test-key", "model": "apinebula-gpt-image-2", "upstreamModel": "gpt-image-2", "requestBody": test.body,
			})
			require.Error(t, err)
		})
	}
	_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", map[string]any{
		"baseUrl": "https://apinebula.example", "apiKey": "test-key", "model": "apinebula-gpt-image-2", "upstreamModel": "gpt-image-2",
		"requestBody": map[string]any{"model": "another-model", "operation": "generate", "prompt": "a lake"},
	})
	require.Error(t, err)
}

func TestApiNebulaConnectParsesTasksAndArtifacts(t *testing.T) {
	plugin := loadApiNebulaConnect(t)
	submitted := callApiNebula(t, plugin, "parseSubmitResponse", map[string]any{}, map[string]any{
		"statusCode": 200,
		"body":       map[string]any{"task_id": "upstream-1", "id": "upstream-1", "status": "queued"},
	}).(map[string]any)
	assert.Equal(t, "upstream-1", submitted["taskId"])

	_, conflicting := plugin.Engine.Call(t.Context(), "parseSubmitResponse", map[string]any{}, map[string]any{
		"statusCode": 200,
		"body":       map[string]any{"task_id": "upstream-1", "id": "upstream-2"},
	})
	require.Error(t, conflicting)

	_, rejected := plugin.Engine.Call(t.Context(), "parseSubmitResponse", map[string]any{}, map[string]any{
		"statusCode": 200,
		"body":       map[string]any{"task_id": "upstream-1", "status": "failed", "error": map[string]any{"message": "prompt rejected"}},
	})
	require.Error(t, rejected)

	queryContext := map[string]any{"baseUrl": "https://apinebula.example", "apiKey": "test-key", "taskId": "upstream/1"}
	descriptor := callApiNebula(t, plugin, "buildQueryRequest", queryContext).(map[string]any)
	assert.Equal(t, "https://apinebula.example/v1/image-tasks/upstream%2F1?detail=true", descriptor["url"])

	tests := []struct {
		name   string
		body   map[string]any
		status string
	}{
		{"queued", map[string]any{"status": "waiting"}, "QUEUED"},
		{"running", map[string]any{"status": "in_progress"}, "IN_PROGRESS"},
		{"failed", map[string]any{"status": "failed", "error": map[string]any{"message": "provider rejected prompt"}}, "FAILURE"},
		{"unknown", map[string]any{"status": "mystery"}, "UNKNOWN"},
		{"completed without image", map[string]any{"status": "completed"}, "UNKNOWN"},
		{"completed with non-array detail", map[string]any{
			"status": "completed", "detail": map[string]any{"data": "invalid"},
		}, "UNKNOWN"},
		{"completed with two images", map[string]any{
			"status": "completed",
			"detail": map[string]any{"data": []any{
				map[string]any{"download_url": "https://cdn.example/a.png"},
				map[string]any{"download_url": "https://cdn.example/b.png"},
			}},
		}, "SUCCESS"},
		{"edit completed with three images", map[string]any{
			"status": "completed",
			"detail": map[string]any{"data": []any{
				map[string]any{"download_url": "https://cdn.example/a.png"},
				map[string]any{"download_url": "https://cdn.example/b.png"},
				map[string]any{"download_url": "https://cdn.example/c.png"},
			}},
		}, "SUCCESS"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "edit completed with three images" {
				result := callApiNebula(t, plugin, "parseTaskResult", apiNebulaRequestContext("edit"), test.body, map[string]any{"status": 200}).(map[string]any)
				assert.Equal(t, test.status, result["status"])
				return
			}
			result := callApiNebula(t, plugin, "parseTaskResult", queryContext, test.body, map[string]any{"status": 200}).(map[string]any)
			assert.Equal(t, test.status, result["status"])
		})
	}

	completed := map[string]any{
		"status": "completed",
		"detail": map[string]any{"data": []any{map[string]any{"download_url": "https://cdn.example/result.png"}}},
	}
	result := callApiNebula(t, plugin, "parseTaskResult", queryContext, completed, map[string]any{"status": 200}).(map[string]any)
	assert.Equal(t, "SUCCESS", result["status"])
	artifactsValue, err := plugin.Engine.Call(t.Context(), "listArtifacts", map[string]any{
		"taskId": "task_public", "status": "SUCCESS", "action": "generate", "data": completed, "producerVersion": "1.0.0",
	})
	require.NoError(t, err)
	artifacts := decodeApiNebulaList(t, artifactsValue)
	require.Len(t, artifacts, 1)
	assert.Equal(t, map[string]any{"key": "image", "type": "image"}, artifacts[0])
	content := callApiNebula(t, plugin, "buildContentRequest", map[string]any{
		"artifactKey": "image", "data": completed, "upstreamTaskId": "upstream-1",
		"clientRequest": map[string]any{"method": "GET", "headers": map[string]any{}},
	}).(map[string]any)
	assert.Equal(t, "https://cdn.example/result.png", content["url"])
	assert.Equal(t, true, content["credentialless"])
	edited := map[string]any{
		"status": "completed",
		"detail": map[string]any{"data": []any{
			map[string]any{"download_url": "https://cdn.example/1.png"},
			map[string]any{"download_url": "https://cdn.example/2.png"},
			map[string]any{"download_url": "https://cdn.example/3.png"},
		}},
	}
	artifactsValue, err = plugin.Engine.Call(t.Context(), "listArtifacts", map[string]any{
		"taskId": "task_edit", "status": "SUCCESS", "action": "edit", "data": edited, "producerVersion": "1.1.1",
	})
	require.NoError(t, err)
	assert.Len(t, decodeApiNebulaList(t, artifactsValue), 3)
	content = callApiNebula(t, plugin, "buildContentRequest", map[string]any{
		"artifactKey": "image-3", "data": edited, "clientRequest": map[string]any{"method": "GET", "headers": map[string]any{}},
	}).(map[string]any)
	assert.Equal(t, "https://cdn.example/3.png", content["url"])

	normalizedContext := apiNebulaRequestContext("generate")
	normalizedContext["baseUrl"] = "https://apinebula.example///"
	normalized := callApiNebula(t, plugin, "buildSubmitRequest", normalizedContext).(map[string]any)
	assert.Equal(t, "https://apinebula.example/v1/image-tasks/generations", normalized["url"])
}
