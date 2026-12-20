package service

import (
	"bytes"
	"context"
	neturl "net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
)

const (
	// maxProjectedImageTaskDataBytes bounds the encoded JSON task.Data for one
	// task-plugin image operation. Polling and artifact retrieval only need
	// small URLs.
	maxProjectedImageTaskDataBytes = 64 << 10
	maxProjectedImageTaskURLLen    = 4096
	maxProjectedImageTaskScalarLen = 256

	// Task-plugin image actions are the generate/edit contract shared with
	// wis-plugins/apinebula-connect usageSchema.operation. They stay local on
	// purpose: constant.TaskActionGenerate is a legacy video alias that
	// NormalizeTaskAction maps to image_to_video.
	imageTaskPluginGenerateAction = "generate"
	imageTaskPluginEditAction     = "edit"
)

const (
	imageURLDropInvalid  = "invalid_url"
	imageURLDropOverlong = "overlong_url"
)

type imageTaskDataDropCounts struct {
	DetailInvalidURL  int
	DetailOverlongURL int
	DetailOversize    int
	ImagesInvalidURL  int
	ImagesOverlongURL int
	ImagesOversize    int
}

func (c imageTaskDataDropCounts) anyDropped() bool {
	return c.DetailInvalidURL > 0 || c.DetailOverlongURL > 0 || c.DetailOversize > 0 ||
		c.ImagesInvalidURL > 0 || c.ImagesOverlongURL > 0 || c.ImagesOversize > 0
}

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
//
// URLs that fail validation or do not fit the size cap are dropped; a fixed
// Warn line reports counts by reason without quoting any URL. The task keeps
// its outcome, so a dropped detail entry simply has no artifact.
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
	exhausted := false
	drops := imageTaskDataDropCounts{}
	validDetail, validImages := 0, 0
	if detail, ok := source["detail"].(map[string]any); ok {
		if entries, ok := detail["data"].([]any); ok {
			for _, value := range entries {
				entry, ok := value.(map[string]any)
				if !ok {
					drops.DetailInvalidURL++
					continue
				}
				text, ok := entry["download_url"].(string)
				if !ok {
					drops.DetailInvalidURL++
					continue
				}
				url, reason := projectedImageTaskURL(text)
				if reason == imageURLDropOverlong {
					drops.DetailOverlongURL++
					continue
				}
				if reason != "" {
					drops.DetailInvalidURL++
					continue
				}
				validDetail++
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
				drops.ImagesInvalidURL++
				continue
			}
			url, reason := projectedImageTaskURL(text)
			if reason == imageURLDropOverlong {
				drops.ImagesOverlongURL++
				continue
			}
			if reason != "" {
				drops.ImagesInvalidURL++
				continue
			}
			validImages++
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
	keptDetail, keptImages := 0, len(projected.Images)
	if projected.Detail != nil {
		keptDetail = len(projected.Detail.Data)
	}
	if len(encoded) > maxProjectedImageTaskDataBytes {
		encoded, keptDetail, keptImages = truncateProjectedImageTaskData(projected)
	}
	drops.DetailOversize = validDetail - keptDetail
	drops.ImagesOversize = validImages - keptImages
	if drops.anyDropped() {
		logger.LogWarn(ctx, common.LogText(
			"task %s image task data dropped entries: detail_invalid_url=%d detail_overlong_url=%d detail_oversize=%d images_invalid_url=%d images_overlong_url=%d images_oversize=%d original_bytes=%d kept_bytes=%d",
			task.TaskID, drops.DetailInvalidURL, drops.DetailOverlongURL, drops.DetailOversize,
			drops.ImagesInvalidURL, drops.ImagesOverlongURL, drops.ImagesOversize, len(raw), len(encoded)))
	} else {
		logger.LogDebug(ctx, "task %s image task data projected original_bytes=%d projected_bytes=%d",
			task.TaskID, len(raw), len(encoded))
	}
	return encoded
}

func isTaskPluginImageAction(task *model.Task, action string) bool {
	if task == nil || task.PrivateData.Execution == nil || task.PrivateData.Execution.TaskPlugin == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(action)) {
	case imageTaskPluginGenerateAction, imageTaskPluginEditAction:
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

// projectedImageTaskURL keeps the strict absolute http(s) URL rule used at
// persistence time. It returns the URL or a fixed drop reason.
func projectedImageTaskURL(value string) (string, string) {
	url := strings.TrimSpace(value)
	if len(url) > maxProjectedImageTaskURLLen {
		return "", imageURLDropOverlong
	}
	for i := range len(url) {
		if code := url[i]; code <= 0x20 || code == 0x7f {
			return "", imageURLDropInvalid
		}
	}
	parsed, err := neturl.Parse(url)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", imageURLDropInvalid
	}
	return url, ""
}

// truncateProjectedImageTaskData keeps the longest prefix of detail entries
// and then images that fits the size cap, and reports how many of each stay.
func truncateProjectedImageTaskData(projected projectedImageTaskData) ([]byte, int, int) {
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
		return []byte("{}"), 0, 0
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
	return encoded, detailCount, imageCount
}
