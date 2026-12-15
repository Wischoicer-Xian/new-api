package model

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

// TaskArtifactBlob durably stores one task artifact so retrieval survives the
// upstream download URL expiring. Rows are keyed by (task_id, artifact_key):
// a repeated terminal poll or a restarted worker converges on the same bytes
// instead of downloading and storing a second copy.
//
// The content column is separated from Task.PrivateData so the task row and
// its public DTO never carry artifact bytes.
type TaskArtifactBlob struct {
	ID          int64  `json:"id" gorm:"primary_key;AUTO_INCREMENT"`
	TaskID      string `json:"task_id" gorm:"type:varchar(64);uniqueIndex:uk_task_artifact,priority:1"`
	ArtifactKey string `json:"artifact_key" gorm:"type:varchar(128);uniqueIndex:uk_task_artifact,priority:2"`
	MimeType    string `json:"mime_type" gorm:"type:varchar(100)"`
	SizeBytes   int64  `json:"size_bytes"`
	SHA256      string `json:"sha256" gorm:"type:varchar(64)"`
	Content     []byte `json:"-" gorm:"type:bytes"`
	CreatedAt   int64  `json:"created_at" gorm:"index"`
}

// ErrTaskArtifactBlobConflict reports that the same artifact was stored twice
// with different content. The caller must keep the first copy and surface the
// anomaly instead of silently overwriting a delivered artifact.
var ErrTaskArtifactBlobConflict = errors.New("task artifact blob already exists with different content")

func GetTaskArtifactBlob(taskID, artifactKey string) (*TaskArtifactBlob, error) {
	var blob TaskArtifactBlob
	if err := DB.Where("task_id = ? AND artifact_key = ?", taskID, artifactKey).First(&blob).Error; err != nil {
		return nil, err
	}
	return &blob, nil
}

// CreateTaskArtifactBlob inserts one artifact and treats the unique index as
// the idempotency fence. The same digest is a benign replay; a different one
// is a conflict because a delivered artifact must never change underneath a
// client that already downloaded it.
func CreateTaskArtifactBlob(blob *TaskArtifactBlob) (created bool, stored *TaskArtifactBlob, err error) {
	if blob == nil {
		return false, nil, errors.New("create task artifact blob: nil blob")
	}
	txErr := DB.Transaction(func(tx *gorm.DB) error {
		var existing TaskArtifactBlob
		lookup := tx.Where("task_id = ? AND artifact_key = ?", blob.TaskID, blob.ArtifactKey).First(&existing)
		if lookup.Error == nil {
			stored = &existing
			if existing.SHA256 != blob.SHA256 {
				return ErrTaskArtifactBlobConflict
			}
			created = false
			return nil
		}
		if !errors.Is(lookup.Error, gorm.ErrRecordNotFound) {
			return lookup.Error
		}
		if err := tx.Create(blob).Error; err != nil {
			return err
		}
		created = true
		stored = blob
		return nil
	})
	if txErr != nil {
		return false, nil, txErr
	}
	return created, stored, nil
}

// DeleteExpiredTaskArtifacts removes artifacts whose owning task reached a
// terminal state before cutoffUnix. It returns the number of deleted rows.
func DeleteExpiredTaskArtifacts(ctx context.Context, cutoffUnix int64) (int64, error) {
	if cutoffUnix <= 0 {
		return 0, errors.New("delete expired task artifacts: cutoff must be positive")
	}
	result := DB.WithContext(ctx).Where(
		"task_id IN (?)",
		DB.Model(&Task{}).Select("task_id").Where(
			"status IN ? AND finish_time < ?",
			[]TaskStatus{TaskStatusSuccess, TaskStatusFailure},
			cutoffUnix,
		),
	).Delete(&TaskArtifactBlob{})
	return result.RowsAffected, result.Error
}
