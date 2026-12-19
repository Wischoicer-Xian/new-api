package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// StoredArtifactRef describes a persisted artifact object. No reference is
// produced until a concrete storage backend is implemented.
type StoredArtifactRef struct {
	Backend   string
	Bucket    string
	ObjectKey string
	MimeType  string
	Size      int64
}

// TaskArtifactStore is the persistence boundary for generated artifact bytes.
// types.TaskArtifact is re-exported by relay/channel as channel.TaskArtifact.
type TaskArtifactStore interface {
	Enabled() bool
	Resolve(task *model.Task, artifactKey string) (*StoredArtifactRef, error)
	Persist(ctx context.Context, task *model.Task, artifact types.TaskArtifact, content io.Reader) (*StoredArtifactRef, error)
	Serve(c *gin.Context, task *model.Task, ref *StoredArtifactRef) error
}

var ErrTaskArtifactStoreDisabled = errors.New("task artifact store is disabled")

type disabledArtifactStore struct{}

func (disabledArtifactStore) Enabled() bool {
	return false
}

func (disabledArtifactStore) Resolve(*model.Task, string) (*StoredArtifactRef, error) {
	return nil, nil
}

func (disabledArtifactStore) Persist(context.Context, *model.Task, types.TaskArtifact, io.Reader) (*StoredArtifactRef, error) {
	return nil, ErrTaskArtifactStoreDisabled
}

func (disabledArtifactStore) Serve(*gin.Context, *model.Task, *StoredArtifactRef) error {
	return ErrTaskArtifactStoreDisabled
}

var taskArtifactStore TaskArtifactStore = &disabledArtifactStore{}

// InitTaskArtifactStore selects the artifact backend from the startup
// configuration. It must run after the environment is loaded (godotenv and
// common.InitEnv) so values written to .env take effect; package init runs
// before main and would silently fall back to upstream mode.
func InitTaskArtifactStore() {
	config := system_setting.LoadTaskArtifactStoreConfig()
	if config.Mode == system_setting.TaskArtifactStoreModeDatabase {
		taskArtifactStore = &databaseArtifactStore{}
	} else {
		taskArtifactStore = &disabledArtifactStore{}
	}
}

// GetTaskArtifactStore returns the process-wide artifact storage backend. This
// release returns the configured backend or the disabled implementation.
func GetTaskArtifactStore() TaskArtifactStore {
	return taskArtifactStore
}

// SetTaskArtifactStoreForTest replaces the process-wide backend. It exists so
// tests can exercise persistence and serving without process environment
// mutation; production code must configure the store through init.
func SetTaskArtifactStoreForTest(store TaskArtifactStore) func() {
	previous := taskArtifactStore
	taskArtifactStore = store
	return func() { taskArtifactStore = previous }
}

// DisabledArtifactStoreForTest returns the default upstream-only backend.
func DisabledArtifactStoreForTest() TaskArtifactStore { return &disabledArtifactStore{} }

// NewDatabaseArtifactStore returns the database-backed artifact store.
func NewDatabaseArtifactStore() TaskArtifactStore {
	return &databaseArtifactStore{}
}

// databaseArtifactStore persists artifact bytes in the primary database. It
// trades storage cost for a retrieval path that survives upstream URL expiry
// and needs no additional service or credentials.
type databaseArtifactStore struct{}

func (databaseArtifactStore) Enabled() bool { return true }

func (databaseArtifactStore) Resolve(task *model.Task, artifactKey string) (*StoredArtifactRef, error) {
	blob, err := model.GetTaskArtifactBlob(task.TaskID, artifactKey)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &StoredArtifactRef{
		Backend: system_setting.TaskArtifactStoreModeDatabase, ObjectKey: artifactKey,
		MimeType: blob.MimeType, Size: blob.SizeBytes,
	}, nil
}

func (databaseArtifactStore) Persist(ctx context.Context, task *model.Task, artifact types.TaskArtifact, content io.Reader) (*StoredArtifactRef, error) {
	blob, err := prepareArtifactBlob(task.TaskID, artifact.Key, content)
	if err != nil {
		return nil, err
	}
	_, stored, err := model.CreateTaskArtifactBlob(blob)
	if err != nil {
		return nil, err
	}
	return &StoredArtifactRef{
		Backend: system_setting.TaskArtifactStoreModeDatabase, ObjectKey: artifact.Key,
		MimeType: stored.MimeType, Size: stored.SizeBytes,
	}, nil
}

// IsInlineImageURL reports whether a task result carries a finished picture
// inline, as opposed to a proxy or remote URL.
func IsInlineImageURL(rawURL string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "data:image/")
}

func PrepareInlineImage(taskID, rawURL string) (*model.TaskArtifactBlob, error) {
	reader, ok := taskArtifactInlineData(rawURL)
	if !ok || !GetTaskArtifactStore().Enabled() {
		return nil, errors.New("inline images require a data URL and artifact storage")
	}
	return prepareArtifactBlob(taskID, "image", reader)
}

func prepareArtifactBlob(taskID, key string, content io.Reader) (*model.TaskArtifactBlob, error) {
	body, err := io.ReadAll(io.LimitReader(content, constant.TaskArtifactMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read task artifact: %w", err)
	}
	if int64(len(body)) > constant.TaskArtifactMaxBytes {
		return nil, fmt.Errorf("task artifact exceeds %d bytes", constant.TaskArtifactMaxBytes)
	}
	if len(body) == 0 {
		return nil, errors.New("task artifact is empty")
	}
	mimeType, err := validateTaskArtifactBytes(body)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(body)
	return &model.TaskArtifactBlob{
		TaskID: taskID, ArtifactKey: key, MimeType: mimeType,
		SizeBytes: int64(len(body)), SHA256: hex.EncodeToString(digest[:]), Content: body, CreatedAt: common.GetTimestamp(),
	}, nil
}

func (databaseArtifactStore) Serve(c *gin.Context, task *model.Task, ref *StoredArtifactRef) error {
	blob, err := model.GetTaskArtifactBlob(task.TaskID, ref.ObjectKey)
	if err != nil {
		return err
	}
	c.Header("Content-Length", strconv.FormatInt(blob.SizeBytes, 10))
	c.Header("Cache-Control", "private, no-store")
	c.Data(http.StatusOK, blob.MimeType, blob.Content)
	return nil
}

func validateTaskArtifactBytes(body []byte) (string, error) {
	sniffed := http.DetectContentType(body)
	sniffed = strings.TrimSpace(strings.ToLower(strings.Split(sniffed, ";")[0]))
	if !strings.HasPrefix(sniffed, "image/") {
		return "", fmt.Errorf("task artifact bytes are %q, not an image", sniffed)
	}
	return sniffed, nil
}
