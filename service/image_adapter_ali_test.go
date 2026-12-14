package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// aliImageTestServer returns an httptest server whose handler dispatches on the
// request path to return canned DashScope fixtures. The handler records the
// submit body and the async header so tests can assert the wire shape.
type aliImageTestServer struct {
	server         *httptest.Server
	lastBody       string
	lastAuth       string
	lastAsync      string
	pollCount      int
	pollStatuses   []string
	submitTaskID   string
	submitStatus   int
	failedImageURL string
}

func newAliImageTestServer(t *testing.T) *aliImageTestServer {
	t.Helper()
	ts := &aliImageTestServer{submitTaskID: "task_alifix001", submitStatus: http.StatusOK}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/services/aigc/image-generation/generation", func(w http.ResponseWriter, r *http.Request) {
		ts.capture(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(ts.submitStatus)
		if ts.submitStatus != http.StatusOK {
			_, _ = w.Write([]byte(`{"code":"InvalidParameter","message":"size is outside the model's pixel and aspect-ratio limits","request_id":"req_fail"}`))
			return
		}
		_, _ = w.Write([]byte(`{"request_id":"req_ok","output":{"task_id":"` + ts.submitTaskID + `","task_status":"PENDING"}}`))
	})
	mux.HandleFunc("/api/v1/tasks/", func(w http.ResponseWriter, r *http.Request) {
		ts.pollCount++
		ts.lastAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		status := "RUNNING"
		if len(ts.pollStatuses) > 0 {
			idx := ts.pollCount - 1
			if idx >= len(ts.pollStatuses) {
				idx = len(ts.pollStatuses) - 1
			}
			status = ts.pollStatuses[idx]
		}
		switch status {
		case "SUCCEEDED":
			_, _ = w.Write([]byte(`{"request_id":"req_poll","output":{"task_id":"task_alifix001","task_status":"SUCCEEDED","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":[{"image":"` + ts.failedImageURL + `","type":"image"}]}}]},"usage":{"image_count":1}}`))
		case "FAILED":
			_, _ = w.Write([]byte(`{"request_id":"req_poll","output":{"task_id":"task_alifix001","task_status":"FAILED","message":"content policy violation"}}`))
		default:
			_, _ = w.Write([]byte(`{"request_id":"req_poll","output":{"task_id":"task_alifix001","task_status":"` + status + `"}}`))
		}
	})
	ts.server = httptest.NewServer(mux)
	t.Cleanup(ts.server.Close)
	return ts
}

func (ts *aliImageTestServer) capture(r *http.Request) {
	ts.lastAuth = r.Header.Get("Authorization")
	ts.lastAsync = r.Header.Get("X-DashScope-Async")
	if r.Body != nil {
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		ts.lastBody = string(buf[:n])
	}
}

func useAliImageTestClient(t *testing.T, ts *aliImageTestServer) {
	t.Helper()
	original := aliImageHTTPClient
	aliImageHTTPClient = func(string) (*http.Client, error) { return ts.server.Client(), nil }
	t.Cleanup(func() { aliImageHTTPClient = original })
}

func aliRevision(t *testing.T, ts *aliImageTestServer) *model.ChannelRevision {
	t.Helper()
	return &model.ChannelRevision{
		Endpoint: ts.server.URL, CredentialRef: "channel:1",
		AdapterVersion: constant.ImageAdapterVersionAliImage,
	}
}

func TestAliImageAdapter_Submit_SendsAsyncHeaderAndTaskBody(t *testing.T) {
	ts := newAliImageTestServer(t)
	useAliImageTestClient(t, ts)
	adapter := &aliImageAdapter{}

	taskID, err := adapter.Submit(context.Background(), aliRevision(t, ts), "sk-test",
		ImageProviderRequest{Operation: ImageOperationGeneration, Model: "wan2.7-image", Prompt: "a cat"})

	require.NoError(t, err)
	assert.Equal(t, "task_alifix001", taskID)
	assert.Equal(t, "Bearer sk-test", ts.lastAuth)
	// Without X-DashScope-Async the service answers synchronously and never
	// yields a task id, which would strand every execution in manual_review.
	assert.Equal(t, "enable", ts.lastAsync)

	var body struct {
		Model      string `json:"model"`
		Input      struct {
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Text  string `json:"text"`
					Image string `json:"image"`
				} `json:"content"`
			} `json:"messages"`
		} `json:"input"`
		Parameters struct {
			N int `json:"n"`
		} `json:"parameters"`
	}
	require.NoError(t, json.Unmarshal([]byte(ts.lastBody), &body))
	assert.Equal(t, "wan2.7-image", body.Model)
	assert.Equal(t, 1, body.Parameters.N, "each execution is a single image task")
	require.Len(t, body.Input.Messages, 1)
	assert.Equal(t, "user", body.Input.Messages[0].Role)
	require.Len(t, body.Input.Messages[0].Content, 1)
	assert.Equal(t, "a cat", body.Input.Messages[0].Content[0].Text)
}

func TestAliImageAdapter_Submit_EditCarriesImagesBeforePrompt(t *testing.T) {
	ts := newAliImageTestServer(t)
	useAliImageTestClient(t, ts)
	adapter := &aliImageAdapter{}

	_, err := adapter.Submit(context.Background(), aliRevision(t, ts), "sk-test",
		ImageProviderRequest{
			Operation: ImageOperationEdit, Model: "wan2.7-image", Prompt: "make it blue",
			Images: []string{"https://example.com/ref.png"},
		})

	require.NoError(t, err)
	var body struct {
		Input struct {
			Messages []struct {
				Content []map[string]string `json:"content"`
			} `json:"messages"`
		} `json:"input"`
	}
	require.NoError(t, json.Unmarshal([]byte(ts.lastBody), &body))
	require.Len(t, body.Input.Messages, 1)
	content := body.Input.Messages[0].Content
	require.Len(t, content, 2)
	// Images precede the single text prompt so the reference image is read
	// before the instruction, matching the documented message shape.
	assert.Equal(t, "https://example.com/ref.png", content[0]["image"])
	assert.Equal(t, "make it blue", content[1]["text"])
}

func TestAliImageAdapter_Submit_Rejects4xxAsPreSubmitSafe(t *testing.T) {
	ts := newAliImageTestServer(t)
	ts.submitStatus = http.StatusBadRequest
	useAliImageTestClient(t, ts)
	adapter := &aliImageAdapter{}

	_, err := adapter.Submit(context.Background(), aliRevision(t, ts), "sk-test",
		ImageProviderRequest{Operation: ImageOperationGeneration, Model: "wan2.7-image", Prompt: "a cat"})

	providerErr := AsImageProviderError(err)
	require.NotNil(t, providerErr)
	assert.Equal(t, ImageErrPreSubmitSafe, providerErr.Kind)
	assert.Equal(t, http.StatusBadRequest, providerErr.Status)
	assert.Contains(t, providerErr.UpstreamMessage, "InvalidParameter")
	assert.Contains(t, providerErr.UpstreamMessage, "pixel and aspect-ratio")
}

func TestAliImageAdapter_Submit_2xxWithoutTaskIDIsSubmissionUnknown(t *testing.T) {
	ts := newAliImageTestServer(t)
	ts.submitTaskID = ""
	useAliImageTestClient(t, ts)
	adapter := &aliImageAdapter{}

	_, err := adapter.Submit(context.Background(), aliRevision(t, ts), "sk-test",
		ImageProviderRequest{Operation: ImageOperationGeneration, Model: "wan2.7-image", Prompt: "a cat"})

	providerErr := AsImageProviderError(err)
	require.NotNil(t, providerErr)
	assert.Equal(t, ImageErrSubmissionUnknown, providerErr.Kind)
}

func TestAliImageAdapter_Poll_RunningThenCompletedYieldsFirstImageURL(t *testing.T) {
	ts := newAliImageTestServer(t)
	ts.failedImageURL = "https://dashscope-fixture.oss.example.com/result_0.png"
	ts.pollStatuses = []string{"PENDING", "RUNNING", "SUCCEEDED"}
	useAliImageTestClient(t, ts)
	adapter := &aliImageAdapter{}

	outcome, err := adapter.Poll(context.Background(), aliRevision(t, ts), "sk-test", "task_alifix001")
	require.NoError(t, err)
	assert.Equal(t, ImagePollRunning, outcome.Status)

	outcome, err = adapter.Poll(context.Background(), aliRevision(t, ts), "sk-test", "task_alifix001")
	require.NoError(t, err)
	assert.Equal(t, ImagePollRunning, outcome.Status)

	outcome, err = adapter.Poll(context.Background(), aliRevision(t, ts), "sk-test", "task_alifix001")
	require.NoError(t, err)
	assert.Equal(t, ImagePollCompleted, outcome.Status)
	assert.Equal(t, ts.failedImageURL, outcome.DownloadURL)
}

func TestAliImageAdapter_Poll_FailedSurfacesProviderMessage(t *testing.T) {
	ts := newAliImageTestServer(t)
	ts.pollStatuses = []string{"FAILED"}
	useAliImageTestClient(t, ts)
	adapter := &aliImageAdapter{}

	outcome, err := adapter.Poll(context.Background(), aliRevision(t, ts), "sk-test", "task_alifix001")

	require.NoError(t, err)
	assert.Equal(t, ImagePollFailed, outcome.Status)
	assert.Contains(t, outcome.Message, "content policy violation")
}

func TestAliImageAdapter_Poll_UnknownStatusRoutesToManualReview(t *testing.T) {
	ts := newAliImageTestServer(t)
	ts.pollStatuses = []string{"SOME_FUTURE_STATE"}
	useAliImageTestClient(t, ts)
	adapter := &aliImageAdapter{}

	_, err := adapter.Poll(context.Background(), aliRevision(t, ts), "sk-test", "task_alifix001")

	providerErr := AsImageProviderError(err)
	require.NotNil(t, providerErr)
	assert.Equal(t, ImageErrManualReview, providerErr.Kind)
	assert.Contains(t, providerErr.UpstreamMessage, "SOME_FUTURE_STATE")
}

func TestAliImageAdapter_Poll_EmptyTaskIDIsManualReview(t *testing.T) {
	adapter := &aliImageAdapter{}

	_, err := adapter.Poll(context.Background(), &model.ChannelRevision{}, "sk-test", "")

	providerErr := AsImageProviderError(err)
	require.NotNil(t, providerErr)
	assert.Equal(t, ImageErrManualReview, providerErr.Kind)
}

func TestAliImageAdapter_Poll_4xxIsManualReview(t *testing.T) {
	ts := newAliImageTestServer(t)
	ts.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"TaskNotFound","message":"task not found"}`))
	})
	useAliImageTestClient(t, ts)
	adapter := &aliImageAdapter{}

	_, err := adapter.Poll(context.Background(), aliRevision(t, ts), "sk-test", "task_alifix001")

	providerErr := AsImageProviderError(err)
	require.NotNil(t, providerErr)
	assert.Equal(t, ImageErrManualReview, providerErr.Kind)
	assert.Equal(t, http.StatusNotFound, providerErr.Status)
}

func TestAliImageAdapter_CancelIsUnsupported(t *testing.T) {
	adapter := &aliImageAdapter{}

	err := adapter.Cancel(context.Background(), &model.ChannelRevision{}, "sk-test", "task_alifix001")

	assert.ErrorIs(t, err, ErrCancelUnsupported)
}

// Regression guard for the disjoint-protocol design: registering the Ali async
// adapter must NOT make the sync /v1/images/* path fail-closed, because that
// path is still served by the alibaba task plugin. A false negative here would
// surface as "async-only image provider" on a model that works synchronously.
func TestAliImageAdapter_SyncPathStaysServableByPlugin(t *testing.T) {
	assert.True(t, ApiTypeSupportsSyncImageForPath(constant.APITypeAli, "/v1/images/generations"),
		"sync generation must stay servable by the alibaba task plugin")
	assert.True(t, ApiTypeSupportsSyncImageForPath(constant.APITypeAli, "/v1/images/edits"),
		"sync edit must stay servable by the alibaba task plugin")
	// ApiNebula has no external sync path, so it must still be rejected.
	assert.False(t, ApiTypeSupportsSyncImageForPath(constant.APITypeApiNebula, "/v1/images/generations"),
		"async-only adapters must stay fail-closed")
}

func TestAliImageAdapter_RegisteredInCapabilityRegistry(t *testing.T) {
	caps, ok := ImageAdapterCapabilities(constant.APITypeAli)
	require.True(t, ok)
	require.NotNil(t, caps)
	assert.Equal(t, []ImageExecutionMode{ImageExecutionAsyncTask}, caps.ImageTaskExecutionSupport(ImageOperationGeneration))
	assert.Equal(t, []ImageExecutionMode{ImageExecutionAsyncTask}, caps.ImageTaskExecutionSupport(ImageOperationEdit))

	version, ok := ImageAdapterVersion(constant.APITypeAli)
	require.True(t, ok)
	assert.Equal(t, constant.ImageAdapterVersionAliImage, version)

	adapter, ok := ResolveImageTaskAdapter(version)
	require.True(t, ok, "the adapter implementation must be registered under its version label")
	assert.IsType(t, &aliImageAdapter{}, adapter)
}
