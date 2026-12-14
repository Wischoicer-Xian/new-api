package service

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
)

// aliImageSubmitResponse is the subset of the DashScope async submit response
// the adapter consumes. output.task_id is the durable handle; output.task_status
// is informational (the adapter always polls rather than trusting it).
type aliImageSubmitResponse struct {
	RequestID string `json:"request_id"`
	Output    struct {
		TaskID     string `json:"task_id"`
		TaskStatus string `json:"task_status"`
	Message    string `json:"message"`
	} `json:"output"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// aliImagePollResponse is the subset of the DashScope task query response the
// adapter consumes. output.task_status drives the state machine; on SUCCEEDED
// output.choices[0].message.content[0].image carries the temporary result URL.
type aliImagePollResponse struct {
	Output struct {
		TaskID     string `json:"task_id"`
		TaskStatus string `json:"task_status"`
		Message    string `json:"message"`
		Choices    []struct {
			Message struct {
				Content []struct {
					Image string `json:"image"`
				} `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	} `json:"output"`
	Usage struct {
		ImageCount int `json:"image_count"`
	} `json:"usage"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// aliImageAdapter implements ImageTaskAdapter for Alibaba Cloud Model Studio
// (DashScope). Generation and edit are both async_task: submit returns a task
// id and the processor polls GET /api/v1/tasks/{id} until a terminal status.
// DashScope exposes no public cancel endpoint, so Cancel returns
// ErrCancelUnsupported and the processor drains by polling (§7.5).
//
// The submit request sets X-DashScope-Async: enable, which is what selects the
// asynchronous task protocol for the image-generation service. The same service
// answers synchronously when the header is absent, so omitting it would make
// Submit block for the whole generation and never yield a task id.
type aliImageAdapter struct{}

// aliImageHTTPClient resolves the HTTP client for one request from the frozen
// proxy. Production uses the proxy-aware relay client; tests override this seam
// to route requests at an httptest server.
var aliImageHTTPClient = defaultAliImageHTTPClient

func defaultAliImageHTTPClient(proxyURL string) (*http.Client, error) {
	return GetHttpClientWithProxy(proxyURL)
}

func init() {
	registerImageAdapter(constant.ImageAdapterVersionAliImage, &aliImageAdapter{})
}

// aliImagePathFor returns the upstream submit path for one operation. Both
// operations post to the same DashScope service; edit differs only in carrying
// input images (mapped by buildAliImageSubmitBody).
func aliImagePathFor(operation ImageOperation) (string, error) {
	switch operation {
	case ImageOperationGeneration, ImageOperationEdit:
		return "/api/v1/services/aigc/image-generation/generation", nil
	default:
		return "", fmt.Errorf("ali image: unsupported operation %q", operation)
	}
}

func (a *aliImageAdapter) Submit(ctx context.Context, rev *model.ChannelRevision, credential string, req ImageProviderRequest) (string, error) {
	path, err := aliImagePathFor(req.Operation)
	if err != nil {
		return "", err
	}
	body, err := buildAliImageSubmitBody(req)
	if err != nil {
		return "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, joinAliImageURL(rev.Endpoint, path), bytes.NewReader(body))
	if err != nil {
		return "", networkSubmitError(ImageProviderStageSubmit, err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+credential)
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	// X-DashScope-Async selects the task protocol; without it the same service
	// answers synchronously and never returns a task id.
	httpReq.Header.Set("X-DashScope-Async", "enable")

	resp, err := doAliImage(ctx, rev, httpReq, ImageProviderStageSubmit)
	if err != nil {
		return "", err
	}
	respBody, netErr := readBodyClose(resp, func(e error) *ImageProviderError {
		return networkSubmitError(ImageProviderStageSubmit, e)
	})
	if netErr != nil {
		return "", netErr
	}
	var parsed aliImageSubmitResponse
	parseErr := common.Unmarshal(respBody, &parsed)
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		message := aliImageErrorMessage(parsed.Code, parsed.Message, parsed.Output.Message)
		if message == "" {
			message = http.StatusText(resp.StatusCode)
		}
		return "", classifySubmitHTTP(resp.StatusCode, aliImageTaskIDPresent(parsed.Output.TaskID), message)
	}
	if parseErr != nil {
		return "", &ImageProviderError{
			Kind: ImageErrSubmissionUnknown, Stage: ImageProviderStageSubmit,
			Status: resp.StatusCode, UpstreamMessage: "unparseable submit response",
			Err: parseErr,
		}
	}
	if classified := classifySubmitHTTP(resp.StatusCode, aliImageTaskIDPresent(parsed.Output.TaskID), aliImageErrorMessage(parsed.Code, parsed.Message, parsed.Output.Message)); classified != nil {
		return "", classified
	}
	return strings.TrimSpace(parsed.Output.TaskID), nil
}

func (a *aliImageAdapter) Poll(ctx context.Context, rev *model.ChannelRevision, credential string, upstreamTaskID string) (ImageAdapterPollOutcome, error) {
	if upstreamTaskID == "" {
		return ImageAdapterPollOutcome{}, &ImageProviderError{
			Kind: ImageErrManualReview, Stage: ImageProviderStagePoll,
			UpstreamMessage: "poll attempted with empty upstream task id",
		}
	}
	pollURL := joinAliImageURL(rev.Endpoint, fmt.Sprintf("/api/v1/tasks/%s", url.PathEscape(upstreamTaskID)))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, pollURL, nil)
	if err != nil {
		return ImageAdapterPollOutcome{}, networkPollError(err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+credential)
	httpReq.Header.Set("Accept", "application/json")

	resp, err := doAliImage(ctx, rev, httpReq, ImageProviderStagePoll)
	if err != nil {
		return ImageAdapterPollOutcome{}, err
	}
	respBody, netErr := readBodyClose(resp, networkPollError)
	if netErr != nil {
		return ImageAdapterPollOutcome{}, netErr
	}
	var parsed aliImagePollResponse
	parseErr := common.Unmarshal(respBody, &parsed)
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		message := aliImageErrorMessage(parsed.Code, parsed.Message, parsed.Output.Message)
		if message == "" {
			message = http.StatusText(resp.StatusCode)
		}
		return ImageAdapterPollOutcome{}, classifyPollHTTP(resp.StatusCode, message)
	}
	if parseErr != nil {
		return ImageAdapterPollOutcome{}, &ImageProviderError{
			Kind: ImageErrRetryablePoll, Stage: ImageProviderStagePoll,
			Status: resp.StatusCode, UpstreamMessage: "unparseable poll response",
			Err: parseErr,
		}
	}
	if classified := classifyPollHTTP(resp.StatusCode, aliImageErrorMessage(parsed.Code, parsed.Message, parsed.Output.Message)); classified != nil {
		return ImageAdapterPollOutcome{}, classified
	}
	if normalizeAliImageStatus(parsed.Output.TaskStatus) == aliImageStatusUnknown {
		return ImageAdapterPollOutcome{}, &ImageProviderError{
			Kind: ImageErrManualReview, Stage: ImageProviderStagePoll,
			Status: resp.StatusCode, UpstreamMessage: fmt.Sprintf("unknown provider task status %q", parsed.Output.TaskStatus),
		}
	}
	return foldAliImageStatus(parsed), nil
}

func (a *aliImageAdapter) Cancel(ctx context.Context, rev *model.ChannelRevision, credential string, upstreamTaskID string) error {
	// DashScope documents no cancel endpoint for image-generation tasks.
	// Returning the sentinel makes the processor drain by polling (§7.5).
	return ErrCancelUnsupported
}

// doAliImage resolves the HTTP client from the frozen proxy and executes the
// request, mapping transport errors onto the stage's network classifier.
func doAliImage(ctx context.Context, rev *model.ChannelRevision, httpReq *http.Request, stage ImageProviderStage) (*http.Response, error) {
	client, err := aliImageHTTPClient(rev.Proxy)
	if err != nil {
		if stage == ImageProviderStagePoll {
			return nil, networkPollError(err)
		}
		return nil, networkSubmitError(stage, err)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		if stage == ImageProviderStagePoll {
			return nil, networkPollError(err)
		}
		return nil, networkSubmitError(stage, err)
	}
	return resp, nil
}

// foldAliImageStatus maps the DashScope task_status vocabulary onto the
// normalized poll outcome. Non-terminal upstream states fold onto running;
// SUCCEEDED onto completed (with the first image URL); FAILED/CANCELED onto
// failed (with the error message).
func foldAliImageStatus(parsed aliImagePollResponse) ImageAdapterPollOutcome {
	switch normalizeAliImageStatus(parsed.Output.TaskStatus) {
	case aliImageStatusCompleted:
		out := ImageAdapterPollOutcome{Status: ImagePollCompleted}
		for _, choice := range parsed.Output.Choices {
			for _, part := range choice.Message.Content {
				if part.Image != "" {
					out.DownloadURL = part.Image
					return out
				}
			}
		}
		return out
	case aliImageStatusFailed:
		return ImageAdapterPollOutcome{
			Status:  ImagePollFailed,
			Message: aliImageErrorMessage(parsed.Code, parsed.Message, parsed.Output.Message),
		}
	default:
		return ImageAdapterPollOutcome{Status: ImagePollRunning}
	}
}

type aliImageStatusKind int

const (
	aliImageStatusUnknown aliImageStatusKind = iota
	aliImageStatusRunning
	aliImageStatusCompleted
	aliImageStatusFailed
)

// normalizeAliImageStatus upper-cases and trims the raw status, then folds the
// documented vocabulary onto one of four kinds. An unrecognized value stays
// unknown so Poll can fail closed into manual_review rather than polling an
// unsupported protocol state forever.
func normalizeAliImageStatus(status string) aliImageStatusKind {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "PENDING", "RUNNING", "QUEUED", "SCHEDULING":
		return aliImageStatusRunning
	case "SUCCEEDED", "SUCCESS":
		return aliImageStatusCompleted
	case "FAILED", "CANCELED", "CANCELLED", "UNKNOWN":
		return aliImageStatusFailed
	default:
		return aliImageStatusUnknown
	}
}

// aliImageErrorMessage picks the most specific non-empty error text from a
// DashScope error envelope. DashScope reports top-level code/message for
// transport-level failures and output.message for task-level failures.
func aliImageErrorMessage(code, message, outputMessage string) string {
	for _, candidate := range []string{outputMessage, message} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			if code != "" {
				return code + ": " + trimmed
			}
			return trimmed
		}
	}
	return ""
}

func aliImageTaskIDPresent(taskID string) bool {
	return strings.TrimSpace(taskID) != ""
}

// buildAliImageSubmitBody marshals the normalized request onto the DashScope
// image-generation JSON body. The service takes input.messages (one user
// message with one text part plus optional image parts) and parameters.n = 1.
func buildAliImageSubmitBody(req ImageProviderRequest) ([]byte, error) {
	content := make([]map[string]string, 0, 1+len(req.Images))
	for _, imageURL := range req.Images {
		content = append(content, map[string]string{"image": imageURL})
	}
	content = append(content, map[string]string{"text": req.Prompt})
	body := map[string]any{
		"model": req.Model,
		"input": map[string]any{
			"messages": []map[string]any{
				{"role": "user", "content": content},
			},
		},
		"parameters": map[string]any{"n": 1},
	}
	encoded, err := common.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("ali image: marshal submit body: %w", err)
	}
	return encoded, nil
}

// joinAliImageURL concatenates a frozen endpoint with a path, tolerating a
// trailing slash on the endpoint. An empty endpoint is rejected by the caller's
// revision validation; this helper only normalizes the join.
func joinAliImageURL(endpoint, path string) string {
	return strings.TrimRight(endpoint, "/") + path
}
