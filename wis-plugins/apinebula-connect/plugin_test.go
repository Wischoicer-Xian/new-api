package apinebulaconnect

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/QuantumNous/new-api/pluginkit"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testKey = "wis-apinebula-connect"

func loadPlugin(t *testing.T) *pluginkit.LoadedPlugin {
	t.Helper()
	source, err := os.ReadFile("plugin.js")
	require.NoError(t, err)
	plugin, err := pluginkit.CompilePlugin(string(source), pluginkit.Options{Key: testKey})
	require.NoError(t, err)
	return plugin
}

func call(t *testing.T, plugin *pluginkit.LoadedPlugin, hook string, args ...any) any {
	t.Helper()
	value, err := plugin.Engine.Call(t.Context(), hook, args...)
	require.NoError(t, err)
	return value
}

func context(model, upstream string, body map[string]any) map[string]any {
	body["model"] = model
	return map[string]any{
		"baseUrl":       "https://apinebula.example",
		"apiKey":        "test-key",
		"model":         model,
		"upstreamModel": upstream,
		"publicTaskId":  "task_public",
		"requestBody":   body,
	}
}

func descriptor(t *testing.T, plugin *pluginkit.LoadedPlugin, ctx map[string]any) map[string]any {
	t.Helper()
	value := call(t, plugin, "buildSubmitRequest", ctx)
	result, ok := value.(map[string]any)
	require.True(t, ok, "%T", value)
	return result
}

func asMap(t *testing.T, value any) map[string]any {
	t.Helper()
	result, ok := value.(map[string]any)
	require.True(t, ok, "%T", value)
	return result
}

func TestPluginManifestAndRelayRoutes(t *testing.T) {
	plugin := loadPlugin(t)
	assert.Equal(t, "2.2.0", plugin.Meta.Version)
	assert.Equal(t, "https://apinebula.cc", plugin.Meta.BaseURL)
	assert.Contains(t, plugin.Meta.AllowedHosts, "apinebula.cc")
	assert.Contains(t, plugin.Meta.AllowedHosts, "img-api.apinebula.cc")
	assert.NotContains(t, plugin.Meta.Models, "apinebula-gpt-image-2")
	assert.NotContains(t, plugin.Meta.Models, "apinebula-gpt-image-2.6")
	assert.Contains(t, plugin.Meta.Models, "gpt-image-2.6")
	require.NotNil(t, plugin.Meta.ImageCapabilities)
	assert.Equal(t, []string{"generate", "edit"}, plugin.Meta.ImageCapabilities.Operations)
	paths := make([]string, 0, len(plugin.Meta.Relay))
	for _, route := range plugin.Meta.Relay {
		paths = append(paths, route.IncomingPath)
	}
	assert.Equal(t, []string{"/v1/models", "/v1/images/generations", "/v1/images/edits", "/v1beta/models/{model}:generateContent"}, paths)
	config := dto.AdvancedCustomConfig{Routes: plugin.Meta.Relay}
	for _, path := range []string{"/v1beta/models/gemini-3.1-flash-image:generateContent", "/v1beta/models/gemini-3.1-flash-image:streamGenerateContent"} {
		_, found := config.MatchPath(path)
		assert.True(t, found, path)
	}
	require.NoError(t, pluginkit.ValidateV1Meta(plugin.Meta))
}

func TestOneKilobyteModelUsesAsyncTaskWithAspectSize(t *testing.T) {
	plugin := loadPlugin(t)
	ctx := context("gpt-image-2.6", "gpt-image-2.6", map[string]any{
		"operation": "generate", "prompt": "a lake", "aspect_ratio": "16:9", "quality": "high",
	})
	result := descriptor(t, plugin, ctx)
	assert.Equal(t, "https://apinebula.example/v1/image-tasks/generations", result["url"])
	assert.Equal(t, map[string]any{
		"model": "gpt-image-2.6", "prompt": "a lake", "size": "1536x864", "quality": "high",
	}, asMap(t, result["body"]))
	assert.Equal(t, "Bearer test-key", asMap(t, result["headers"])["Authorization"])
	assert.Equal(t, "generate", result["action"])
	usage := asMap(t, call(t, plugin, "extractUsage", ctx))
	assert.Equal(t, int64(1), usage["image_count"])
	parsed := asMap(t, call(t, plugin, "parseSubmitResponse", ctx, map[string]any{
		"body": map[string]any{
			"task_id": "vendor-1", "id": "vendor-1", "object": "image.task", "status": "queued",
			"prompt": "private prompt echo", "created_at": 1, "extra": "raw-upstream-field",
			"images": []any{"data:image/png;base64,aGVsbG8=", "https://cdn.example/inline.png"},
			"detail": map[string]any{"response_format": "url", "data": []any{
				map[string]any{"download_url": "https://cdn.example/1.png", "b64_json": "aGVsbG8="},
				map[string]any{"download_url": "data:image/png;base64,aGVsbG8="},
			}},
		},
	}))
	assert.Equal(t, "vendor-1", parsed["taskId"])
	asyncTaskData := asMap(t, parsed["taskData"])
	assert.Equal(t, map[string]any{
		"model":  "gpt-image-2.6",
		"images": []any{"https://cdn.example/inline.png"},
		"detail": map[string]any{"data": []any{map[string]any{"download_url": "https://cdn.example/1.png"}}},
	}, asyncTaskData)
	encodedTaskData, err := json.Marshal(asyncTaskData)
	require.NoError(t, err)
	assert.NotContains(t, string(encodedTaskData), "private prompt echo")
	assert.NotContains(t, string(encodedTaskData), "data:image")
	assert.NotContains(t, string(encodedTaskData), "raw-upstream-field")
	assert.NotContains(t, string(encodedTaskData), "b64_json")
	assert.Equal(t, "IN_PROGRESS", asMap(t, call(t, plugin, "parseTaskResult", ctx, map[string]any{"status": "running"}))["status"])
	assert.Equal(t, "SUCCESS", asMap(t, call(t, plugin, "parseTaskResult", ctx, map[string]any{
		"status": "completed", "detail": map[string]any{"data": []any{map[string]any{"download_url": "https://cdn.example/1.png"}}},
	}))["status"])
}

func TestFourKilobyteModelFixesSizeAndQuality(t *testing.T) {
	plugin := loadPlugin(t)
	ctx := context("gpt-image-2.6-flare", "gpt-image-2.6-flare", map[string]any{
		"operation": "generate", "prompt": "a lake", "aspect_ratio": "1:1", "size": "1024x1024",
	})
	result := descriptor(t, plugin, ctx)
	assert.Equal(t, "https://apinebula.example/v1/image-tasks/generations", result["url"])
	assert.Equal(t, map[string]any{
		"model": "gpt-image-2.6-flare", "prompt": "a lake", "size": "3840x2160", "quality": "high",
	}, asMap(t, result["body"]))
}

func TestExplicitSizeIsAllowedAndUnknownAspectPassesThrough(t *testing.T) {
	plugin := loadPlugin(t)
	ctx := context("gpt-image-2.6", "gpt-image-2.6", map[string]any{
		"operation": "generate", "prompt": "a lake", "size": "1536x1024", "aspect_ratio": "21:9",
	})
	assert.Equal(t, "1536x1024", asMap(t, descriptor(t, plugin, ctx)["body"])["size"])
}

func TestGeminiNativeSubmitAndImmediateArtifact(t *testing.T) {
	plugin := loadPlugin(t)
	ctx := context("gemini-3.1-flash-image", "gemini-3.1-flash-image", map[string]any{
		"operation": "generate", "prompt": "a lake", "aspect_ratio": "16:9", "quality": "high",
	})
	result := descriptor(t, plugin, ctx)
	assert.Equal(t, "https://apinebula.example/v1beta/models/gemini-3.1-flash-image:generateContent", result["url"])
	body := asMap(t, result["body"])
	config := asMap(t, body["generationConfig"])
	imageConfig := asMap(t, config["imageConfig"])
	assert.Equal(t, "2K", imageConfig["imageSize"])
	assert.Equal(t, "16:9", imageConfig["aspectRatio"])
	assert.Equal(t, []any{"IMAGE"}, config["responseModalities"])
	parts := asMap(t, (asMap(t, (body["contents"].([]any))[0])))["parts"].([]any)
	assert.Equal(t, "a lake", asMap(t, parts[0])["text"])

	reply := map[string]any{
		"responseId": "vendor-gemini-1",
		"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{
			map[string]any{"inlineData": map[string]any{"mimeType": "image/png", "data": "aGVsbG8="}},
		}}}},
	}
	parsed := asMap(t, call(t, plugin, "parseSubmitResponse", ctx, map[string]any{"body": reply}))
	assert.Equal(t, "task_public", parsed["taskId"])
	assert.Equal(t, map[string]any{
		"storedImage": true, "requestId": "vendor-gemini-1", "model": "gemini-3.1-flash-image",
	}, asMap(t, parsed["taskData"]))
	encodedTaskData, err := json.Marshal(parsed["taskData"])
	require.NoError(t, err)
	assert.NotContains(t, string(encodedTaskData), "aGVsbG8")
	assert.NotContains(t, string(encodedTaskData), "a lake")
	immediate := asMap(t, parsed["immediate"])
	assert.Equal(t, "SUCCESS", immediate["status"])
	assert.Equal(t, "data:image/png;base64,aGVsbG8=", immediate["url"])
	assert.Equal(t, []any{map[string]any{"key": "image", "type": "image"}}, call(t, plugin, "listArtifacts", map[string]any{
		"status": "SUCCESS", "data": asMap(t, parsed["taskData"]),
	}))
}

func TestGeminiEditAcceptsFileReferencesAndInlineData(t *testing.T) {
	plugin := loadPlugin(t)
	// A reference is used once even when both the images entry and ctx.files
	// name the same uploaded file.
	entry := map[string]any{"image_url": "https://oss.example/a.png", "dataUrl": "data:image/png;base64,aGVsbG8=", "__fileRef": "request_file:images"}
	ctx := context("gemini-3.1-flash-image", "gemini-3.1-flash-image", map[string]any{
		"operation": "edit", "prompt": "change", "images": []any{entry},
	})
	ctx["files"] = []any{map[string]any{"ref": "request_file:images", "field": "images", "filename": "ref_0.png", "mimeType": "image/png", "size": 5}}
	result := descriptor(t, plugin, ctx)
	parts := asMap(t, (asMap(t, (asMap(t, result["body"])["contents"].([]any))[0])))["parts"].([]any)
	require.Len(t, parts, 2)
	inline := asMap(t, asMap(t, parts[1])["inlineData"])
	assert.Equal(t, "image/png", inline["mimeType"])
	assert.Equal(t, map[string]any{"__fileRef": "request_file:images", "encoding": "base64", "maxBytes": int64(20 << 20)}, inline["data"])

	// A multipart text field arrives as a JSON string, not an array.
	jsonField := context("gemini-3.1-flash-image", "gemini-3.1-flash-image", map[string]any{
		"operation": "edit", "prompt": "change", "images": `[{"image_url":"https://oss.example/a.png","__fileRef":"request_file:images"}]`,
	})
	jsonField["files"] = ctx["files"]
	result = descriptor(t, plugin, jsonField)
	parts = asMap(t, (asMap(t, (asMap(t, result["body"])["contents"].([]any))[0])))["parts"].([]any)
	require.Len(t, parts, 2)
	assert.Equal(t, inline, asMap(t, asMap(t, parts[1])["inlineData"]))

	inlineOnly := context("gemini-3.1-flash-image", "gemini-3.1-flash-image", map[string]any{
		"operation": "edit", "prompt": "change", "images": []any{map[string]any{"image_url": "https://oss.example/a.png", "dataUrl": "data:image/png;base64,aGVsbG8="}},
	})
	result = descriptor(t, plugin, inlineOnly)
	parts = asMap(t, (asMap(t, (asMap(t, result["body"])["contents"].([]any))[0])))["parts"].([]any)
	assert.Equal(t, "aGVsbG8=", asMap(t, asMap(t, parts[1])["inlineData"])["data"])
}

func TestRejectsInvalidFileReferences(t *testing.T) {
	plugin := loadPlugin(t)
	for _, input := range []any{
		map[string]any{"image_url": "https://oss.example/a.png", "__fileRef": "ref_0"},
		map[string]any{"image_url": "https://oss.example/a.png", "__fileRef": "request_file:images#2"},
		map[string]any{"image_url": "https://oss.example/a.png", "__fileRef": "request_file:mask"},
	} {
		ctx := context("gemini-3.1-flash-image", "gemini-3.1-flash-image", map[string]any{
			"operation": "edit", "prompt": "change", "images": []any{input},
		})
		ctx["files"] = []any{map[string]any{"ref": "request_file:images", "field": "images", "filename": "ref_0.png", "mimeType": "image/png", "size": 5}}
		_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", ctx)
		require.ErrorContains(t, err, "invalid file reference")
	}
}

func TestRejectsInvalidRequests(t *testing.T) {
	plugin := loadPlugin(t)
	cases := []map[string]any{
		{"operation": "generate", "prompt": "a lake", "n": 2},
		{"operation": "generate", "prompt": "a lake", "aspect_ratio": "7:2"},
		{"operation": "edit", "prompt": "a lake"},
		{"operation": "generate", "prompt": "a lake", "images": []any{}},
	}
	for _, body := range cases {
		_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", context("gpt-image-2.6", "gpt-image-2.6", body))
		require.Error(t, err, "%v", body)
	}
	_, err := plugin.Engine.Call(t.Context(), "parseSubmitResponse",
		context("gemini-3.1-flash-image", "gemini-3.1-flash-image", map[string]any{"operation": "generate", "prompt": "a lake"}),
		map[string]any{"body": map[string]any{"candidates": []any{}}})
	require.ErrorContains(t, err, "no image")
}

func TestBuildQueryAndArtifactLocators(t *testing.T) {
	plugin := loadPlugin(t)
	query := asMap(t, call(t, plugin, "buildQueryRequest", map[string]any{
		"baseUrl": "https://apinebula.example", "apiKey": "key", "taskId": "vendor/1",
	}))
	assert.Equal(t, "https://apinebula.example/v1/image-tasks/vendor%2F1?detail=true", query["url"])
	assert.Equal(t, "Bearer key", asMap(t, query["headers"])["Authorization"])
	content := asMap(t, call(t, plugin, "buildContentRequest", map[string]any{
		"artifactKey": "image-2", "clientRequest": map[string]any{"method": "GET"},
		"data": map[string]any{"detail": map[string]any{"data": []any{
			map[string]any{"download_url": "https://cdn.example/1.png"},
			map[string]any{"download_url": "https://cdn.example/2.png"},
		}}},
	}))
	assert.Equal(t, "https://cdn.example/2.png", content["url"])
	assert.Equal(t, true, content["credentialless"])
	encoded, err := json.Marshal(plugin.Meta.Relay)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), "/v1beta/models/{model}:generateContent")
}
