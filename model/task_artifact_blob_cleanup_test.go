package model

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestDeleteExpiredTaskArtifacts(t *testing.T) {
	previousDB := DB
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := database.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, database.AutoMigrate(&Task{}, &TaskArtifactBlob{}))
	DB = database
	t.Cleanup(func() {
		DB = previousDB
		_ = sqlDB.Close()
	})

	now := int64(1_800_000_000)
	old := &Task{TaskID: "task_old", Status: TaskStatusSuccess, FinishTime: now - 10*24*3600}
	fresh := &Task{TaskID: "task_fresh", Status: TaskStatusSuccess, FinishTime: now - 3600}
	running := &Task{TaskID: "task_running", Status: TaskStatusSubmitted, FinishTime: 0}
	require.NoError(t, DB.Create(old).Error)
	require.NoError(t, DB.Create(fresh).Error)
	require.NoError(t, DB.Create(running).Error)
	for _, task := range []*Task{old, fresh, running} {
		require.NoError(t, DB.Create(&TaskArtifactBlob{
			TaskID: task.TaskID, ArtifactKey: "image", MimeType: "image/png",
			SizeBytes: 3, SHA256: "abc", Content: []byte("png"), CreatedAt: now,
		}).Error)
	}

	deleted, err := DeleteExpiredTaskArtifacts(context.Background(), now-7*24*3600)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)

	var remaining []TaskArtifactBlob
	require.NoError(t, DB.Order("task_id").Find(&remaining).Error)
	require.Len(t, remaining, 2)
	assert.Equal(t, "task_fresh", remaining[0].TaskID)
	assert.Equal(t, "task_running", remaining[1].TaskID)
}
