package service

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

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
