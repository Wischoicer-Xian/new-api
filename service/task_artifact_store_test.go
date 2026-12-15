package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type artifactPersistTestAdaptor struct {
	artifacts []types.TaskArtifact
	baseURL   string
}

func (a *artifactPersistTestAdaptor) Init(*relaycommon.RelayInfo) {}

func (a *artifactPersistTestAdaptor) FetchTask(string, string, *model.Task, string) (*http.Response, error) {
	return nil, errors.New("not used")
}

func (a *artifactPersistTestAdaptor) ParseTaskResult(*model.Task, *http.Response, []byte) (*relaycommon.TaskInfo, error) {
	return nil, errors.New("not used")
}

func (a *artifactPersistTestAdaptor) AdjustBillingOnComplete(*model.Task, *relaycommon.TaskInfo) int {
	return 0
}

func (a *artifactPersistTestAdaptor) ListArtifacts(*model.Task) ([]types.TaskArtifact, error) {
	return a.artifacts, nil
}

func (a *artifactPersistTestAdaptor) BuildArtifactContentRequest(_ context.Context, task *model.Task, artifactKey, _ string, _ map[string]string) (*TaskArtifactContentRequest, error) {
	return &TaskArtifactContentRequest{Method: http.MethodGet, URL: a.baseURL + "/" + task.TaskID + "/" + artifactKey}, nil
}

// The database backend only accepts images. Video and audio outputs must be
// skipped by the persistence step so they keep streaming through the proxy
// path instead of failing every poll until the sweep refunds a task the
// provider already billed.
func TestPersistTaskArtifactsSkipsNonImageArtifacts(t *testing.T) {
	setupTaskArtifactStoreTestDB(t)
	restoreStore := SetTaskArtifactStoreForTest(&databaseArtifactStore{})
	t.Cleanup(restoreStore)

	var downloads int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n" + strings.Repeat("a", 32)))
	}))
	t.Cleanup(server.Close)
	restoreClient := SetTaskArtifactHTTPClientForTest(server.Client())
	t.Cleanup(restoreClient)

	task := &model.Task{TaskID: "task_persist_media_mix", UserId: 1, Status: model.TaskStatusSuccess}
	adaptor := &artifactPersistTestAdaptor{baseURL: server.URL, artifacts: []types.TaskArtifact{
		{Key: "video-main", Type: "video", MimeType: "video/mp4"},
		{Key: "audio-main", Type: "audio", MimeType: "audio/mpeg"},
		{Key: "image", Type: "image", MimeType: "image/png"},
	}}

	require.NoError(t, persistTaskArtifacts(context.Background(), adaptor, task))
	assert.Equal(t, 1, downloads, "only the image artifact should be downloaded")
	for _, key := range []string{"video-main", "audio-main"} {
		ref, err := GetTaskArtifactStore().Resolve(task, key)
		require.NoError(t, err)
		assert.Nil(t, ref, "%s must not be persisted", key)
	}
	ref, err := GetTaskArtifactStore().Resolve(task, "image")
	require.NoError(t, err)
	require.NotNil(t, ref)
}

func setupTaskArtifactStoreTestDB(t *testing.T) {
	t.Helper()
	previousDB := model.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.TaskArtifactBlob{}))
	model.DB = db
	t.Cleanup(func() {
		sqlDB.Close()
		model.DB = previousDB
	})
}

func TestDisabledTaskArtifactStoreHasNoStorageBehavior(t *testing.T) {
	store := GetTaskArtifactStore()
	require.NotNil(t, store)
	assert.False(t, store.Enabled())

	task := &model.Task{TaskID: "task-disabled-store"}
	ref, err := store.Resolve(task, "video")
	require.NoError(t, err)
	assert.Nil(t, ref)

	ref, err = store.Persist(t.Context(), task, types.TaskArtifact{Key: "video", Type: "video"}, strings.NewReader("content"))
	assert.Nil(t, ref)
	assert.ErrorIs(t, err, ErrTaskArtifactStoreDisabled)
	assert.ErrorIs(t, store.Serve(&gin.Context{}, task, &StoredArtifactRef{Backend: "s3"}), ErrTaskArtifactStoreDisabled)
	assert.Same(t, store, GetTaskArtifactStore())
}

var _ TaskArtifactStore = disabledArtifactStore{}

func TestDatabaseTaskArtifactStorePersistsAndServes(t *testing.T) {
	setupTaskArtifactStoreTestDB(t)
	store := &databaseArtifactStore{}
	task := &model.Task{TaskID: "task-artifact-store"}
	png := []byte("\x89PNG\r\n\x1a\nfake-image-bytes")

	ref, err := store.Persist(t.Context(), task, types.TaskArtifact{Key: "image", Type: "image"}, bytes.NewReader(png))
	require.NoError(t, err)
	assert.Equal(t, system_setting.TaskArtifactStoreModeDatabase, ref.Backend)
	assert.Equal(t, "image", ref.ObjectKey)
	assert.Equal(t, int64(len(png)), ref.Size)

	ref, err = store.Resolve(task, "image")
	require.NoError(t, err)
	require.NotNil(t, ref)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	require.NoError(t, store.Serve(ctx, task, ref))
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, png, recorder.Body.Bytes())

	otherPNG := append([]byte("\x89PNG\r\n\x1a\nother-image-bytes"), make([]byte, 512)...)
	_, err = store.Persist(t.Context(), task, types.TaskArtifact{Key: "image", Type: "image"}, bytes.NewReader(otherPNG))
	require.ErrorIs(t, err, model.ErrTaskArtifactBlobConflict)
}

func TestDatabaseTaskArtifactStoreRejectsNonImage(t *testing.T) {
	setupTaskArtifactStoreTestDB(t)
	store := &databaseArtifactStore{}
	task := &model.Task{TaskID: "task-artifact-invalid"}
	_, err := store.Persist(t.Context(), task, types.TaskArtifact{Key: "image", Type: "image"}, strings.NewReader("<html>not an image</html>"))
	require.Error(t, err)
}
