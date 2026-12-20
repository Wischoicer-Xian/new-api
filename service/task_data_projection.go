package service

import (
	"bytes"
	"context"
	neturl "net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
)

const (
	// maxProjectedImageTaskDataBytes bounds task.Data for one task-plugin
	// image operation. Polling and artifact retrieval only need small URLs.
	maxProjectedImageTaskDataBytes = 64 << 10
	maxProjectedImageTaskURLLen    = 4096
	maxProjectedImageTaskScalarLen = 256
)

type projectedImageTaskDetail struct {
	Data []projectedImageTaskEntry `json:"data"`
}

type projectedImageTaskEntry struct {
	DownloadURL string `json:"download_url"`
}

// projectedImageTaskData lists every field persisted for a task-plugin image
// operation. Polling and artifact retrieval read only these fields.
type projectedImageTaskData struct {
	Model       string                    `json:"model,omitempty"`
	RequestID   string                    `json:"requestId,omitempty"`
	StoredImage bool                      `json:"storedImage,omitempty"`
	Images      []string                  `json:"images,omitempty"`
	Detail      *projectedImageTaskDetail `json:"detail,omitempty"`
}

// ProjectTaskPluginImageData projects the stored snapshot of a task-plugin
// image operation (the generate/edit actions) to the minimal fields polling
// and artifact retrieval read. The upstream response body itself (prompt
// echoes, inline base64 and data: URLs, status envelopes) is never persisted.
// Other tasks keep their bytes unchanged.
func ProjectTaskPluginImageData(ctx context.Context, task *model.Task, action string, raw []byte) []byte {
	trimmed := bytes.TrimSpace(raw)
	if !isTaskPluginImageAction(task, action) || len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return raw
	}
	var source map[string]any
	if err := common.Unmarshal(raw, &source); err != nil || source == nil {
		logger.LogWarn(ctx, common.LogText("task %s image task data is not a JSON object; dropped %d bytes", task.TaskID, len(raw)))
		return []byte("{}")
	}
	projected := projectedImageTaskData{
		Model:     projectedImageTaskString(source["model"]),
		RequestID: projectedImageTaskString(source["requestId"]),
	}
	if stored, ok := source["storedImage"].(bool); ok && stored {
		projected.StoredImage = true
	}
	budget := maxProjectedImageTaskDataBytes
	exhausted, validEntries := false, 0
	if detail, ok := source["detail"].(map[string]any); ok {
		if entries, ok := detail["data"].([]any); ok {
			for _, value := range entries {
				entry, ok := value.(map[string]any)
				if !ok {
					continue
				}
				text, ok := entry["download_url"].(string)
				if !ok {
					continue
				}
				url := projectedImageTaskURL(text)
				if url == "" {
					continue
				}
				validEntries++
				if exhausted || len(url)+1 > budget {
					exhausted = true
					continue
				}
				budget -= len(url) + 1
				if projected.Detail == nil {
					projected.Detail = &projectedImageTaskDetail{}
				}
				projected.Detail.Data = append(projected.Detail.Data, projectedImageTaskEntry{DownloadURL: url})
			}
		}
	}
	if values, ok := source["images"].([]any); ok {
		for _, value := range values {
			text, ok := value.(string)
			if !ok {
				continue
			}
			url := projectedImageTaskURL(text)
			if url == "" {
				continue
			}
			validEntries++
			if exhausted || len(url)+1 > budget {
				exhausted = true
				continue
			}
			budget -= len(url) + 1
			projected.Images = append(projected.Images, url)
		}
	}
	encoded, err := common.Marshal(projected)
	if err != nil {
		logger.LogWarn(ctx, common.LogText("task %s image task data projection failed; dropped %d bytes", task.TaskID, len(raw)))
		return []byte("{}")
	}
	if len(encoded) > maxProjectedImageTaskDataBytes {
		return truncateProjectedImageTaskData(ctx, task.TaskID, projected, len(raw), validEntries)
	}
	logger.LogDebug(ctx, "task %s image task data projected original_bytes=%d projected_bytes=%d",
		task.TaskID, len(raw), len(encoded))
	return encoded
}

func isTaskPluginImageAction(task *model.Task, action string) bool {
	if task == nil || task.PrivateData.Execution == nil || task.PrivateData.Execution.TaskPlugin == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case constant.TaskActionGenerate, "edit":
		return true
	default:
		return false
	}
}

func projectedImageTaskString(value any) string {
	text, ok := value.(string)
	if !ok {
		return ""
	}
	text = strings.TrimSpace(text)
	if text == "" || len(text) > maxProjectedImageTaskScalarLen || strings.ContainsAny(text, "\r\n\t") {
		return ""
	}
	return text
}

func projectedImageTaskURL(value string) string {
	url := strings.TrimSpace(value)
	if url == "" || len(url) > maxProjectedImageTaskURLLen {
		return ""
	}
	for i := range len(url) {
		if code := url[i]; code <= 0x20 || code == 0x7f {
			return ""
		}
	}
	parsed, err := neturl.Parse(url)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ""
	}
	return url
}

func truncateProjectedImageTaskData(ctx context.Context, taskID string, projected projectedImageTaskData, originalBytes, validEntries int) []byte {
	originalDetail, originalImages := 0, len(projected.Images)
	if projected.Detail != nil {
		originalDetail = len(projected.Detail.Data)
	}
	encodeWith := func(detailCount, imageCount int) ([]byte, bool) {
		candidate := projectedImageTaskData{
			Model: projected.Model, RequestID: projected.RequestID, StoredImage: projected.StoredImage,
		}
		if detailCount > 0 {
			candidate.Detail = &projectedImageTaskDetail{Data: projected.Detail.Data[:detailCount]}
		}
		if imageCount > 0 {
			candidate.Images = projected.Images[:imageCount]
		}
		encoded, err := common.Marshal(candidate)
		if err != nil || len(encoded) > maxProjectedImageTaskDataBytes {
			return nil, false
		}
		return encoded, true
	}
	base, ok := encodeWith(0, 0)
	if !ok {
		return []byte("{}")
	}
	largestFitting := func(limit int, try func(int) ([]byte, bool)) (int, []byte) {
		low, high, best, bestEncoded := 0, limit, 0, base
		for low <= high {
			mid := (low + high) / 2
			if encoded, ok := try(mid); ok {
				best, bestEncoded, low = mid, encoded, mid+1
			} else {
				high = mid - 1
			}
		}
		return best, bestEncoded
	}
	detailCount := originalDetail
	if _, ok := encodeWith(detailCount, 0); !ok {
		detailCount, _ = largestFitting(originalDetail, func(count int) ([]byte, bool) {
			return encodeWith(count, 0)
		})
	}
	imageCount, encoded := largestFitting(originalImages, func(count int) ([]byte, bool) {
		return encodeWith(detailCount, count)
	})
	logger.LogWarn(ctx, common.LogText(
		"task %s image task data exceeded %d bytes (original=%d); kept=%d bytes dropped_entries=%d",
		taskID, maxProjectedImageTaskDataBytes, originalBytes, len(encoded),
		validEntries-detailCount-imageCount,
	))
	return encoded
}
