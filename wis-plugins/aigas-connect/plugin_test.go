package aigasconnect

import (
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/pluginkit"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testKey = "aigas-connect"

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

func callPath(t *testing.T, plugin *pluginkit.LoadedPlugin, exportName string, members []string, args ...any) any {
	t.Helper()
	value, err := plugin.Engine.CallPath(t.Context(), exportName, members, args...)
	require.NoError(t, err)
	return value
}

func submitCtx(model, upstream string, body map[string]any) map[string]any {
	body["model"] = model
	return map[string]any{
		"baseUrl":       "https://aigasapi.com",
		"apiKey":        "test-key",
		"model":         model,
		"upstreamModel": upstream,
		"publicTaskId":  "task_public_001",
		"requestBody":   body,
	}
}

func asMap(t *testing.T, value any) map[string]any {
	t.Helper()
	out, ok := value.(map[string]any)
	require.True(t, ok, "expected map[string]any, got %T", value)
	return out
}

func TestManifestProfilesProtocolsAndCapabilities(t *testing.T) {
	plugin := loadPlugin(t)
	assert.Equal(t, "aigas-connect", plugin.Meta.Key)
	assert.Equal(t, "https://aigasapi.com", plugin.Meta.BaseURL)
	assert.Equal(t, []string{"aigasapi.com", "oss.aigasapi.com"}, plugin.Meta.AllowedHosts)
	assert.Len(t, plugin.Meta.Models, 113)
	assert.Contains(t, plugin.Meta.Models, "gpt-image-2.6")
	assert.Contains(t, plugin.Meta.Models, "seedream-5.5-2k")
	assert.Contains(t, plugin.Meta.Models, "mj-imagine")
	assert.Contains(t, plugin.Meta.Models, "sd-2.6-flash-720-fixed")
	assert.Contains(t, plugin.Meta.Models, "doubao-seedance-2-0-260128")
	assert.Contains(t, plugin.Meta.Models, "seed-tts-3")
	assert.Contains(t, plugin.Meta.Models, "seed-audio-1.5")

	// /v1/models relay is a management route so it does not mark models as relayed.
	require.Len(t, plugin.Meta.Relay, 1)
	assert.Equal(t, dto.AdvancedCustomRoute{IncomingPath: "/v1/models", UpstreamPath: "/v1/models"}, plugin.Meta.Relay[0])
	assert.False(t, plugin.Meta.RelaysModel("gpt-image-2.6"))

	// Image capabilities cover CW discovery.
	require.NotNil(t, plugin.Meta.ImageCapabilities)
	assert.Equal(t, []string{"generate", "edit"}, plugin.Meta.ImageCapabilities.Operations)
	assert.Equal(t, "1024x1024", plugin.Meta.ImageCapabilities.DefaultSize)
	assert.Equal(t, "3840x2160", plugin.Meta.ImageCapabilities.DefaultSizeFor("gpt-image-2pro-4k"))

	// Usage profiles map cleanly by modality.
	imgSchema, _ := plugin.Meta.UsageForModels("seedream-5.5-2k")
	assert.Contains(t, imgSchema, "image_count")
	assert.Contains(t, imgSchema, "operation")

	vidSchema, _ := plugin.Meta.UsageForModels("sd-2.6-flash-720-fixed")
	assert.Contains(t, vidSchema, "video_count")
	assert.Contains(t, vidSchema, "seconds")
	assert.Contains(t, vidSchema, "task_type")

	ttsSchema, _ := plugin.Meta.UsageForModels("seed-tts-3")
	assert.Contains(t, ttsSchema, "text_units")

	// The five token-priced text models that overlap image/video endpoint flags
	// must be declared for /v1/models sync but excluded from video protocol binding.
	for _, name := range []string{"MiniMax-M4", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.3-astra", "deepseek-v4.1-flash-vip"} {
		assert.Contains(t, plugin.Meta.Models, name)
		assert.NotContains(t, plugin.Meta.Protocols[0].Models, name)
	}

	audioSchema, _ := plugin.Meta.UsageForModels("seed-audio-1.5")
	assert.Contains(t, audioSchema, "audio_count")

	// Video models bind to openai_video host protocol.
	require.Len(t, plugin.Meta.Protocols, 1)
	assert.Equal(t, "openai_video", plugin.Meta.Protocols[0].Name)
	assert.Len(t, plugin.Meta.Protocols[0].Models, 89)
	assert.Contains(t, plugin.Meta.Protocols[0].Models, "sd-2.6-flash-720-fixed")
}

func TestImageGenerateEditStateArtifactsAndBilling(t *testing.T) {
	plugin := loadPlugin(t)

	// 1. Text-to-image with aspect_ratio mapping and out_task_id.
	ctx := submitCtx("gpt-image-2.6", "gpt-image-2.6", map[string]any{
		"operation":    "generate",
		"prompt":       "a cinematic sunset",
		"aspect_ratio": "16:9",
		"quality":      "high", // accepted for CW compat, not forwarded as OpenAI-only value
	})
	desc := asMap(t, call(t, plugin, "buildSubmitRequest", ctx))
	assert.Equal(t, "https://aigasapi.com/v1/images/generations/async", desc["url"])
	assert.Equal(t, "generate", desc["action"])
	assert.Equal(t, map[string]any{
		"model":           "gpt-image-2.6",
		"prompt":          "a cinematic sunset",
		"n":               int64(1),
		"response_format": "url",
		"out_task_id":     "task_public_001",
		"size":            "1536x864",
	}, desc["body"])
	assert.Equal(t, map[string]any{"image_count": int64(1), "operation": "generate"}, call(t, plugin, "extractUsage", ctx))
	assert.Nil(t, call(t, plugin, "extractUsage", map[string]any{"usagePurpose": "billing_ratios"}))

	// 2. CW multipart-enriched edit preserves image_url alongside __fileRef.
	editCtx := submitCtx("seedream-5.5-2k", "seedream-5.5-2k", map[string]any{
		"operation": "edit",
		"prompt":    "change sky to night",
		"quality":   "hd",
		"images":    `[{"image_url":"https://oss.wischoicer.com/ref.png","__fileRef":"request_file:images#0","mimeType":"image/png"}]`,
	})
	editDesc := asMap(t, call(t, plugin, "buildSubmitRequest", editCtx))
	assert.Equal(t, "https://aigasapi.com/v1/images/generations/async", editDesc["url"])
	assert.Equal(t, "edit", editDesc["action"])
	editBody := asMap(t, editDesc["body"])
	assert.Equal(t, []any{"https://oss.wischoicer.com/ref.png"}, editBody["images"])
	assert.Equal(t, "hd", editBody["quality"])

	// 3. Submit response persists kind in state; query uses image endpoint.
	submitted := asMap(t, call(t, plugin, "parseSubmitResponse", editCtx, map[string]any{
		"statusCode": 200,
		"body":       map[string]any{"id": "task_aigas_1", "task_id": "task_aigas_1", "status": "queued"},
	}))
	assert.Equal(t, "task_aigas_1", submitted["taskId"])
	assert.Equal(t, map[string]any{"kind": "image"}, submitted["state"])

	queryDesc := asMap(t, call(t, plugin, "buildQueryRequest", map[string]any{
		"baseUrl": "https://aigasapi.com",
		"apiKey":  "test-key",
		"taskId":  "task_aigas_1",
		"state":   submitted["state"],
	}))
	assert.Equal(t, "https://aigasapi.com/v1/images/generations/task_aigas_1", queryDesc["url"])

	// 4. Poll completion stores URLs in state so artifacts survive task.Data projection.
	completedBody := map[string]any{
		"status":     "completed",
		"result_url": "https://oss.aigasapi.com/1.png",
		"data": map[string]any{
			"data": []any{
				map[string]any{"url": "https://oss.aigasapi.com/1.png"},
				map[string]any{"url": "https://oss.aigasapi.com/2.png"},
			},
		},
	}
	parsed := asMap(t, call(t, plugin, "parseTaskResult", map[string]any{"state": submitted["state"]}, completedBody))
	assert.Equal(t, "SUCCESS", parsed["status"])
	assert.Equal(t, "https://oss.aigasapi.com/1.png", parsed["url"])
	assert.Equal(t, map[string]any{
		"kind": "image",
		"urls": []any{"https://oss.aigasapi.com/1.png", "https://oss.aigasapi.com/2.png"},
	}, parsed["state"])

	// Simulate stripped task.Data after ProjectTaskPluginImageData: state still serves artifacts.
	artifacts := call(t, plugin, "listArtifacts", map[string]any{
		"status": "SUCCESS",
		"action": "edit",
		"data":   map[string]any{"model": "seedream-5.5-2k"},
		"state":  parsed["state"],
	})
	assert.Equal(t, []any{
		map[string]any{"key": "image", "type": "image"},
		map[string]any{"key": "image-2", "type": "image"},
	}, artifacts)

	contentReq := asMap(t, call(t, plugin, "buildContentRequest", map[string]any{
		"artifactKey":   "image-2",
		"data":          map[string]any{},
		"state":         parsed["state"],
		"clientRequest": map[string]any{"method": "GET"},
	}))
	assert.Equal(t, map[string]any{
		"url":            "https://oss.aigasapi.com/2.png",
		"method":         "GET",
		"credentialless": true,
	}, contentReq)

	// 5. Completion usage counts real image payloads (handles split/payload-less shapes).
	settled := call(t, plugin, "extractUsageOnComplete",
		map[string]any{"action": "edit", "state": parsed["state"]},
		map[string]any{"status": "SUCCESS"},
		map[string]any{
			"data": map[string]any{
				"data": []any{
					map[string]any{"url": "https://oss.aigasapi.com/1.png"},
					map[string]any{"b64_json": "AAAA"},
					map[string]any{"revised_prompt": "only text, no payload"},
				},
			},
		},
	)
	assert.Equal(t, map[string]any{"image_count": int64(1), "operation": "edit"}, settled)

	// 6. Bounding invariants on n.
	for _, badN := range []any{0, -1, 129, 1.5, "abc"} {
		_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("gpt-image-2.6", "gpt-image-2.6", map[string]any{
			"operation": "generate", "prompt": "x", "n": badN,
		}))
		assert.Error(t, err, "bad n=%v", badN)
	}
}

func TestTextOverlapModelsRejectImageVideoTasksButSyncModels(t *testing.T) {
	plugin := loadPlugin(t)
	for _, name := range []string{"MiniMax-M4", "gpt-6.2-astra", "gpt-6.2-sol", "gpt-6.3-astra", "deepseek-v4.1-flash-vip"} {
		ctx := submitCtx(name, name, map[string]any{"operation": "generate", "prompt": "a lake"})
		_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", ctx)
		assert.ErrorContains(t, err, "must use a text channel")
		assert.Nil(t, call(t, plugin, "extractUsage", ctx))
		_, err = plugin.Engine.CallPath(t.Context(), "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
			"model": name,
			"body":  map[string]any{"kind": "json", "value": map[string]any{"model": name, "prompt": "a drone shot"}},
		})
		assert.ErrorContains(t, err, "must use a text channel")
	}
}

func TestVideoSubmitCompatProtocolAndArtifacts(t *testing.T) {
	plugin := loadPlugin(t)

	// 1. CW videoclone Seedance payload (metadata.content + return_last_frame + mirrored image fields).
	cwSeedance := submitCtx("doubao-seedance-2-0-260128", "doubao-seedance-2-0-260128", map[string]any{
		"prompt":          "camera pans across beach",
		"duration":        5,
		"image":           "https://oss.wischoicer.com/base.png",
		"input_reference": "https://oss.wischoicer.com/base.png",
		"input":           map[string]any{"media": "https://oss.wischoicer.com/base.png"},
		"metadata": map[string]any{
			"content": []any{
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://oss.wischoicer.com/base.png"}, "role": "reference_image"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://oss.wischoicer.com/frame1.png"}, "role": "reference_image"},
			},
			"return_last_frame": true,
		},
	})
	desc := asMap(t, call(t, plugin, "buildSubmitRequest", cwSeedance))
	assert.Equal(t, "https://aigasapi.com/v1/videos", desc["url"])
	assert.Equal(t, "image_to_video", desc["action"])
	body := asMap(t, desc["body"])
	assert.Equal(t, "doubao-seedance-2-0-260128", body["model"])
	assert.Equal(t, int64(5), body["duration"])
	assert.Equal(t, true, body["return_last_frame"])
	assert.Equal(t, "task_public_001", body["out_task_id"])
	assert.NotContains(t, body, "image")
	assert.NotContains(t, body, "input")
	assert.NotContains(t, body, "metadata")
	assert.Equal(t, []any{
		map[string]any{"type": "image", "role": "reference", "url": "https://oss.wischoicer.com/base.png"},
		map[string]any{"type": "image", "role": "reference", "url": "https://oss.wischoicer.com/frame1.png"},
	}, body["references"])
	assert.Equal(t, map[string]any{"video_count": int64(1), "seconds": int64(5), "task_type": "generate"}, call(t, plugin, "extractUsage", cwSeedance))

	// 2. Generic CW videoclone payload (dedupes image / input_reference / input.media).
	cwGeneric := submitCtx("sd-2.6-flash-720-fixed", "sd-2.6-flash-720-fixed", map[string]any{
		"prompt":          "product spin",
		"image":           "https://oss.wischoicer.com/item.png",
		"input_reference": "https://oss.wischoicer.com/item.png",
		"input":           map[string]any{"media": "https://oss.wischoicer.com/item.png"},
	})
	genBody := asMap(t, asMap(t, call(t, plugin, "buildSubmitRequest", cwGeneric))["body"])
	assert.Equal(t, []any{
		map[string]any{"type": "image", "role": "reference", "url": "https://oss.wischoicer.com/item.png"},
	}, genBody["references"])

	// 3. openai_video protocol decode + render + last_frame artifact.
	decoded := asMap(t, callPath(t, plugin, "protocols", []string{"openai_video", "decodeRequest"}, map[string]any{
		"model": "kling-4.5-1080",
		"body": map[string]any{
			"kind":  "json",
			"value": map[string]any{"model": "kling-4.5-1080", "prompt": "a drone shot", "seconds": 8},
		},
	}))
	assert.Equal(t, "submit", decoded["kind"])
	assert.Equal(t, "text_to_video", decoded["action"])

	pollParsed := asMap(t, call(t, plugin, "parseTaskResult",
		map[string]any{"state": map[string]any{"kind": "video"}},
		map[string]any{
			"status":   "completed",
			"progress": 100,
			"metadata": map[string]any{
				"url":            "https://oss.aigasapi.com/res.mp4",
				"last_frame_url": "https://oss.aigasapi.com/last.png",
			},
		},
	))
	assert.Equal(t, "SUCCESS", pollParsed["status"])
	assert.Equal(t, []any{
		map[string]any{"key": "video", "type": "video"},
		map[string]any{"key": "last-frame", "type": "image"},
	}, call(t, plugin, "listArtifacts", map[string]any{"status": "SUCCESS", "state": pollParsed["state"]}))

	rendered := asMap(t, callPath(t, plugin, "protocols", []string{"openai_video", "render"}, map[string]any{}, map[string]any{
		"task_id":     "task_gw_public_9",
		"status":      "SUCCESS",
		"progress":    "100%",
		"created_at":  int64(1785288000),
		"finished_at": int64(1785288072),
		"properties":  map[string]any{"origin_model_name": "kling-4.5-1080"},
		"state":       pollParsed["state"],
		"data":        map[string]any{"id": "upstream_private_id"},
	}))
	assert.Equal(t, "task_gw_public_9", rendered["id"])
	assert.Equal(t, "completed", rendered["status"])
	assert.Equal(t, int64(100), rendered["progress"])
	assert.Equal(t, map[string]any{"last_frame_url": "https://oss.aigasapi.com/last.png"}, rendered["metadata"])

	// 4. Reject invalid video duration and reference rules.
	for _, bad := range []map[string]any{
		{"prompt": "x", "duration": 0},
		{"prompt": "x", "duration": 3601},
		{"prompt": "x", "task_type": "generate", "direction": "after"},
		{"prompt": "x", "references": []any{map[string]any{"type": "image", "role": "last_frame", "url": "https://a.com/1.png"}}},
		{"prompt": "x", "references": []any{map[string]any{"type": "image", "role": "reference", "url": "https://a.com/1.png"}}, "images": []any{"https://a.com/2.png"}},
	} {
		_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("kling-4.5-1080", "kling-4.5-1080", bad))
		assert.Error(t, err, "bad video body=%v", bad)
	}
}

func TestAudioSubmitQueryArtifactsAndValidation(t *testing.T) {
	plugin := loadPlugin(t)

	// 1. seed-tts-3: requires voice_id, computes text_units = ceil(chars/1000).
	ttsPrompt := strings.Repeat("你", 1001)
	ttsCtx := submitCtx("seed-tts-3", "seed-tts-3", map[string]any{
		"prompt":   ttsPrompt,
		"voice_id": "7595874500562915867",
	})
	ttsDesc := asMap(t, call(t, plugin, "buildSubmitRequest", ttsCtx))
	assert.Equal(t, "https://aigasapi.com/v1/audio/generations", ttsDesc["url"])
	assert.Equal(t, "audio_generate", ttsDesc["action"])
	assert.Equal(t, map[string]any{"text_units": int64(2)}, call(t, plugin, "extractUsage", ttsCtx))

	// HTTP 202 submit + query + completed audio artifact.
	submitted := asMap(t, call(t, plugin, "parseSubmitResponse", ttsCtx, map[string]any{
		"statusCode": 202,
		"body":       map[string]any{"id": "task_audio_1", "status": "queued"},
	}))
	assert.Equal(t, "task_audio_1", submitted["taskId"])
	assert.Equal(t, map[string]any{"kind": "audio"}, submitted["state"])

	q := asMap(t, call(t, plugin, "buildQueryRequest", map[string]any{
		"baseUrl": "https://aigasapi.com",
		"apiKey":  "test-key",
		"taskId":  "task_audio_1",
		"state":   submitted["state"],
	}))
	assert.Equal(t, "https://aigasapi.com/v1/audio/generations/task_audio_1", q["url"])

	done := asMap(t, call(t, plugin, "parseTaskResult",
		map[string]any{"state": submitted["state"]},
		map[string]any{"status": "completed", "url": "https://oss.aigasapi.com/speech.mp3"},
	))
	assert.Equal(t, "SUCCESS", done["status"])
	assert.Equal(t, []any{map[string]any{"key": "audio", "type": "audio"}},
		call(t, plugin, "listArtifacts", map[string]any{"status": "SUCCESS", "state": done["state"]}))
	assert.Equal(t, map[string]any{
		"url":            "https://oss.aigasapi.com/speech.mp3",
		"method":         "GET",
		"credentialless": true,
	}, call(t, plugin, "buildContentRequest", map[string]any{
		"artifactKey":   "audio",
		"state":         done["state"],
		"clientRequest": map[string]any{"method": "GET"},
	}))

	// 2. seed-audio-1.5: accepts video + audio references, rejects image + video mix.
	genCtx := submitCtx("seed-audio-1.5", "seed-audio-1.5", map[string]any{
		"prompt": "Narrate @1 with voice @2",
		"references": []any{
			map[string]any{"type": "video", "role": "reference", "url": "https://oss.wischoicer.com/v.mp4"},
			map[string]any{"type": "audio", "role": "reference", "url": "https://oss.wischoicer.com/a.wav"},
		},
	})
	assert.Equal(t, map[string]any{"audio_count": int64(1)}, call(t, plugin, "extractUsage", genCtx))
	assert.Equal(t, "audio_generate", asMap(t, call(t, plugin, "buildSubmitRequest", genCtx))["action"])

	_, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("seed-tts-3", "seed-tts-3", map[string]any{"prompt": "hi"}))
	assert.Error(t, err, "missing voice_id must fail")

	_, err = plugin.Engine.Call(t.Context(), "buildSubmitRequest", submitCtx("seed-audio-1.5", "seed-audio-1.5", map[string]any{
		"prompt": "bad mix",
		"references": []any{
			map[string]any{"type": "image", "role": "reference", "url": "https://oss.wischoicer.com/i.png"},
			map[string]any{"type": "video", "role": "reference", "url": "https://oss.wischoicer.com/v.mp4"},
		},
	}))
	assert.Error(t, err, "image cannot mix with video")
}
