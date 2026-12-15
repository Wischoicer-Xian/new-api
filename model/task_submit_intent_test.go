package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/glebarez/sqlite"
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
	created, stored, err = CreateOrGetTaskSubmitIntent(replayed)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, intent.ID, stored.ID)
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
	assert.Equal(t, TaskSubmitIntentStateUnknown, loaded.State)
	assert.Equal(t, "upstream_timeout", loaded.FailureCategory)
}

func TestTaskSubmitIntentAcceptedKeyStaysBoundToOriginalHash(t *testing.T) {
	setupTaskSubmitIntentTestDB(t)

	_, stored, err := CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-a"})
	require.NoError(t, err)
	require.NoError(t, MarkTaskSubmitIntentAccepted(stored.ID, "task_public", "upstream_private"))

	_, _, err = CreateOrGetTaskSubmitIntent(&TaskSubmitIntent{OwnerUserID: 1, Operation: "op", IdempotencyKey: "key-1", RequestHash: "hash-b"})
	assert.ErrorIs(t, err, ErrTaskSubmitIntentConflict)
}
