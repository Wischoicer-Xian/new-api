package model

import (
	"errors"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// TaskSubmitIntent is the durable record that a business request intended to
// create one upstream task. It is written before the submit request reaches
// the transport, so a crash between "sent" and "task row stored" leaves a
// reviewable trail instead of an invisible provider charge.
//
// (owner, operation, key) is the idempotency namespace. A replay with the same
// request hash returns the original intent; a different hash is a conflict.
type TaskSubmitIntent struct {
	ID              int64  `json:"id" gorm:"primary_key;AUTO_INCREMENT"`
	OwnerUserID     int    `json:"owner_user_id" gorm:"uniqueIndex:uk_task_submit_intent,priority:1"`
	Operation       string `json:"operation" gorm:"type:varchar(64);uniqueIndex:uk_task_submit_intent,priority:2"`
	IdempotencyKey  string `json:"idempotency_key" gorm:"type:varchar(191);uniqueIndex:uk_task_submit_intent,priority:3"`
	RequestHash     string `json:"request_hash" gorm:"type:varchar(64)"`
	State           string `json:"state" gorm:"type:varchar(30);index"`
	PublicTaskID    string `json:"public_task_id" gorm:"type:varchar(64);index"`
	UpstreamTaskID  string `json:"upstream_task_id" gorm:"type:varchar(191);index"`
	FailureCategory string `json:"failure_category" gorm:"type:varchar(64)"`
	CreatedAt       int64  `json:"created_at" gorm:"index"`
	UpdatedAt       int64  `json:"updated_at"`
}

const (
	TaskSubmitIntentStateRecording = "recording"
	TaskSubmitIntentStateAccepted  = "accepted"
	TaskSubmitIntentStateRejected  = "rejected"
	TaskSubmitIntentStateUnknown   = "unknown"
)

var ErrTaskSubmitIntentConflict = errors.New("idempotency key reused with a different request")

var ErrTaskSubmitIntentPending = errors.New("the original request has no confirmed outcome; retry is blocked until it is reviewed")

// CreateOrGetTaskSubmitIntent writes the intent before any upstream call. A
// concurrent duplicate converges on the unique index; the loser re-reads the
// winner and reports a replay.
func CreateOrGetTaskSubmitIntent(intent *TaskSubmitIntent) (created bool, stored *TaskSubmitIntent, err error) {
	if intent == nil {
		return false, nil, errors.New("create task submit intent: nil intent")
	}
	intent.IdempotencyKey = strings.TrimSpace(intent.IdempotencyKey)
	if intent.IdempotencyKey == "" || intent.OwnerUserID == 0 || intent.Operation == "" {
		return false, nil, errors.New("create task submit intent: owner, operation and idempotency key are required")
	}
	lookup := func() (*TaskSubmitIntent, error) {
		var row TaskSubmitIntent
		err := DB.Where("owner_user_id = ? AND operation = ? AND idempotency_key = ?",
			intent.OwnerUserID, intent.Operation, intent.IdempotencyKey).Take(&row).Error
		return &row, err
	}
	stored, err = lookup()
	if errors.Is(err, gorm.ErrRecordNotFound) {
		intent.State = TaskSubmitIntentStateRecording
		intent.CreatedAt = common.GetTimestamp()
		intent.UpdatedAt = intent.CreatedAt
		insertErr := DB.Create(intent).Error
		if insertErr == nil {
			return true, intent, nil
		}
		// PostgreSQL aborts a transaction on duplicate insert. Read the winner outside it.
		stored, err = lookup()
		if err != nil {
			return false, nil, insertErr
		}
	}
	if err != nil {
		return false, nil, err
	}
	if stored.RequestHash != intent.RequestHash {
		return false, stored, ErrTaskSubmitIntentConflict
	}
	if stored.State == TaskSubmitIntentStateUnknown || stored.State == TaskSubmitIntentStateRecording {
		return false, stored, ErrTaskSubmitIntentPending
	}
	if stored.State == TaskSubmitIntentStateRejected {
		claim := DB.Model(stored).Where("state = ?", TaskSubmitIntentStateRejected).Updates(map[string]any{
			"state": TaskSubmitIntentStateRecording, "failure_category": "", "updated_at": common.GetTimestamp(),
		})
		if claim.Error != nil {
			return false, nil, claim.Error
		}
		if claim.RowsAffected != 1 {
			return false, stored, ErrTaskSubmitIntentPending
		}
		stored.State = TaskSubmitIntentStateRecording
		return true, stored, nil
	}
	return false, stored, nil
}

// MarkTaskSubmitIntentAccepted attaches the public task id once the task row
// is durable. The upstream id is private and stays out of client responses.
func MarkTaskSubmitIntentAccepted(intentID int64, publicTaskID, upstreamTaskID string) error {
	return acceptTaskIntent(DB, intentID, publicTaskID, upstreamTaskID)
}

func acceptTaskIntent(tx *gorm.DB, intentID int64, publicTaskID, upstreamTaskID string) error {
	result := tx.Model(&TaskSubmitIntent{}).Where("id = ? AND state = ?", intentID, TaskSubmitIntentStateRecording).Updates(map[string]any{
		"state":            TaskSubmitIntentStateAccepted,
		"public_task_id":   publicTaskID,
		"upstream_task_id": upstreamTaskID,
		"updated_at":       common.GetTimestamp(),
	})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrTaskSubmitIntentConflict
	}
	return nil
}

// MarkTaskSubmitIntentOutcome records a non-ambiguous local rejection or an
// unknown acceptance. Unknown must never be auto-retried or auto-refunded.
func MarkTaskSubmitIntentOutcome(intentID int64, state, category string) error {
	return DB.Model(&TaskSubmitIntent{}).Where("id = ? AND state = ?", intentID, TaskSubmitIntentStateRecording).Updates(map[string]any{
		"state":            state,
		"failure_category": category,
		"updated_at":       common.GetTimestamp(),
	}).Error
}
