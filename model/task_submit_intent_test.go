package model

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func setupTaskSubmitIntentTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB := DB
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&TaskSubmitIntent{}))
	DB = database
	t.Cleanup(func() {
		DB = previousDB
		_ = sqlDB.Close()
	})
	return database
}

func TestCreateOrGetTaskSubmitIntentSameHashReplays(t *testing.T) {
	setupTaskSubmitIntentTestDB(t)

	intent := &TaskSubmitIntent{OwnerUserID: 1, Operation: "apinebula-gpt-image-2:submit", IdempotencyKey: "key-1", RequestHash: "hash-a"}
	created, stored, err := CreateOrGetTaskSubmitIntent(intent)
	require.NoError(t, err)
	assert.True(t, created)
	require.NotNil(t, stored)
	assert.Equal(t, TaskSubmitIntentStateRecording, stored.State)

	replayed := &TaskSubmitIntent{OwnerUserID: 1, Operation: "apinebula-gpt-image-2:submit", IdempotencyKey: "key-1", RequestHash: "hash-a"}
	_, _, err = CreateOrGetTaskSubmitIntent(replayed)
	require.ErrorIs(t, err, ErrTaskSubmitIntentPending)
}

func TestCreateOrGetTaskSubmitIntentDifferentHashConflicts(t *testing.T) {
	setupTaskSubmitIntentTestDB(t)

	_, _, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-a"})
	require.NoError(t, err)
	created, _, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-b"})
	assert.False(t, created)
	assert.ErrorIs(t, err, ErrTaskSubmitIntentConflict)
}

func TestCreateOrGetTaskSubmitIntentRequiresIdentity(t *testing.T) {
	setupTaskSubmitIntentTestDB(t)

	_, _, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-a"})
	assert.Error(t, err)
	_, _, err = CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, IdempotencyKey: "key-1", RequestHash: "hash-a"})
	assert.Error(t, err)
	_, _, err = CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", RequestHash: "hash-a"})
	assert.Error(t, err)
}

func TestMarkTaskSubmitIntentAcceptedAndOutcome(t *testing.T) {
	db := setupTaskSubmitIntentTestDB(t)

	_, stored, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-a"})
	require.NoError(t, err)
	require.NoError(t, MarkTaskSubmitIntentAccepted(stored.ID, "task_public", "upstream_private"))

	var loaded TaskSubmitIntent
	require.NoError(t, db.First(&loaded, stored.ID).Error)
	assert.Equal(t, TaskSubmitIntentStateAccepted, loaded.State)
	assert.Equal(t, "task_public", loaded.PublicTaskID)
	assert.Equal(t, "upstream_private", loaded.UpstreamTaskID)

	require.NoError(t, MarkTaskSubmitIntentOutcome(stored.ID, TaskSubmitIntentStateUnknown, "upstream_timeout"))
	require.NoError(t, db.First(&loaded, stored.ID).Error)
	assert.Equal(t, TaskSubmitIntentStateAccepted, loaded.State)
	assert.Empty(t, loaded.FailureCategory)
}

func TestTaskSubmitIntentAcceptedKeyStaysBoundToOriginalHash(t *testing.T) {
	setupTaskSubmitIntentTestDB(t)

	_, stored, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-a"})
	require.NoError(t, err)
	require.NoError(t, MarkTaskSubmitIntentAccepted(stored.ID, "task_public", "upstream_private"))

	_, _, err = CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-b"})
	assert.ErrorIs(t, err, ErrTaskSubmitIntentConflict)
}

func TestTaskSubmitIntentRecoverableStates(t *testing.T) {
	db := setupTaskSubmitIntentTestDB(t)
	intent := &TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-a"}
	_, first, err := CreateOrGetTaskSubmitIntent(intent)
	require.NoError(t, err)
	require.NoError(t, MarkTaskSubmitIntentOutcome(first.ID, TaskSubmitIntentStateUnknown, "timeout"))
	_, _, err = CreateOrGetTaskSubmitIntent(intent)
	require.ErrorIs(t, err, ErrTaskSubmitIntentPending)
	intent = &TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-2", RequestHash: "hash-b"}
	_, second, err := CreateOrGetTaskSubmitIntent(intent)
	require.NoError(t, err)
	require.NoError(t, MarkTaskSubmitIntentOutcome(second.ID, TaskSubmitIntentStateRejected, "local"))
	created, rejected, err := CreateOrGetTaskSubmitIntent(intent)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, TaskSubmitIntentStateRecording, rejected.State)
	var count int64
	require.NoError(t, db.Model(&TaskSubmitIntent{}).Count(&count).Error)
	assert.Equal(t, int64(2), count)
}

// 回收一条被拒绝的意向：令牌换成这次提交的令牌，回执时间窗也从这次提交起算。
func TestCreateOrGetTaskSubmitIntentReclaimsRejectedForTheNewToken(t *testing.T) {
	db := setupTaskSubmitIntentTestDB(t)
	const old = int64(100)
	_, first, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-a", TokenId: 11})
	require.NoError(t, err)
	require.NoError(t, MarkTaskSubmitIntentOutcome(first.ID, TaskSubmitIntentStateRejected, "local"))
	require.NoError(t, db.Model(&TaskSubmitIntent{}).Where("id = ?", first.ID).Updates(map[string]any{
		"created_at": old, "public_task_id": "stale_public", "upstream_task_id": "stale_upstream",
	}).Error)

	created, reclaimed, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-a", TokenId: 22})
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, first.ID, reclaimed.ID, "the rejected intent row is reused")

	var stored TaskSubmitIntent
	require.NoError(t, db.First(&stored, first.ID).Error)
	assert.Equal(t, TaskSubmitIntentStateRecording, stored.State)
	assert.Equal(t, 22, stored.TokenId, "the reusing token owns the receipt lookup")
	assert.Greater(t, stored.CreatedAt, old, "the receipt lookback starts with this submission")
	assert.Empty(t, stored.PublicTaskID)
	assert.Empty(t, stored.UpstreamTaskID)
	assert.Empty(t, stored.FailureCategory)
}

func TestInlineArtifactConflictRollsBackTask(t *testing.T) {
	db := setupTaskSubmitIntentTestDB(t)
	require.NoError(t, db.AutoMigrate(&Task{}, &TaskArtifactBlob{}))
	task := &Task{TaskID: "task_inline", Status: TaskStatusSuccess, Platform: "apinebula-connect"}
	blob := TaskArtifactBlob{TaskID: task.TaskID, ArtifactKey: "image"}
	require.NoError(t, db.Create(&blob).Error)
	blob.ID = 0
	_, intent, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "inline", RequestHash: "hash-a"})
	require.NoError(t, err)
	require.Error(t, task.InsertWithArtifact(t.Context(), intent, &blob))
	var stored TaskSubmitIntent
	require.NoError(t, db.First(&stored, intent.ID).Error)
	assert.Equal(t, TaskSubmitIntentStateRecording, stored.State)
	var count int64
	require.NoError(t, db.Model(&Task{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestTaskIntentAndTaskCommitAtomically(t *testing.T) {
	db := setupTaskSubmitIntentTestDB(t)
	require.NoError(t, db.AutoMigrate(&Task{}))
	_, intent, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-a"})
	require.NoError(t, err)
	task := &Task{TaskID: "task_atomic", Status: TaskStatusSubmitted, Platform: "apinebula-connect"}
	task.PrivateData.UpstreamTaskID = "upstream"
	require.NoError(t, task.InsertWithIntent(t.Context(), intent))
	var count int64
	require.NoError(t, db.Model(&Task{}).Count(&count).Error)
	assert.Equal(t, int64(1), count)
	_, replay, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-a"})
	require.NoError(t, err)
	assert.Equal(t, TaskSubmitIntentStateAccepted, replay.State)
	assert.Equal(t, "task_atomic", replay.PublicTaskID)
	duplicate := &Task{TaskID: "task_rollback"}
	require.ErrorIs(t, duplicate.InsertWithIntent(t.Context(), intent), ErrTaskSubmitIntentConflict)
	require.NoError(t, db.Model(&Task{}).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}
