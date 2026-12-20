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
	ID          int64  `json:"id" gorm:"primary_key;AUTO_INCREMENT"`
	OwnerUserID int    `json:"owner_user_id" gorm:"uniqueIndex:uk_task_submit_intent,priority:1;index:idx_task_submit_intent_receipt,priority:1"`
	Operation   string `json:"operation" gorm:"type:varchar(64);uniqueIndex:uk_task_submit_intent,priority:2"`
	// TokenId is the token that submitted the request. The submit receipt
	// resolves an idempotency key to its owner token through it. Rows written
	// before the column existed hold 0 and belong to no token.
	TokenId         int    `json:"token_id" gorm:"index:idx_task_submit_intent_receipt,priority:4"`
	IdempotencyKey  string `json:"idempotency_key" gorm:"type:varchar(191);uniqueIndex:uk_task_submit_intent,priority:3;index:idx_task_submit_intent_receipt,priority:2"`
	RequestHash     string `json:"request_hash" gorm:"type:varchar(64)"`
	State           string `json:"state" gorm:"type:varchar(30);index"`
	PublicTaskID    string `json:"public_task_id" gorm:"type:varchar(64);index"`
	UpstreamTaskID  string `json:"upstream_task_id" gorm:"type:varchar(191);index"`
	FailureCategory string `json:"failure_category" gorm:"type:varchar(64)"`
	CreatedAt       int64  `json:"created_at" gorm:"index;index:idx_task_submit_intent_receipt,priority:3"`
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
		// 回收一条被拒的意向重新使用：令牌可能换了（同用户另一个子 Key），回执时间窗也
		// 从这一次提交起算，所以 token_id 与 created_at 都跟着这次提交走。
		now := common.GetTimestamp()
		claim := DB.Model(stored).Where("state = ?", TaskSubmitIntentStateRejected).Updates(map[string]any{
			"state": TaskSubmitIntentStateRecording, "failure_category": "", "token_id": intent.TokenId,
			"public_task_id": "", "upstream_task_id": "", "created_at": now, "updated_at": now,
		})
		if claim.Error != nil {
			return false, nil, claim.Error
		}
		if claim.RowsAffected != 1 {
			return false, stored, ErrTaskSubmitIntentPending
		}
		stored.State, stored.FailureCategory = TaskSubmitIntentStateRecording, ""
		stored.TokenId, stored.PublicTaskID, stored.UpstreamTaskID = intent.TokenId, "", ""
		stored.CreatedAt, stored.UpdatedAt = now, now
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

// FindTaskSubmitIntentByPublicTaskID returns the accepted intent that created a
// task, or nil. The task receipt reads the client's idempotency key from it.
func FindTaskSubmitIntentByPublicTaskID(publicTaskID string) (*TaskSubmitIntent, error) {
	if publicTaskID == "" {
		return nil, nil
	}
	var row TaskSubmitIntent
	err := DB.Where("public_task_id = ? AND state = ?", publicTaskID, TaskSubmitIntentStateAccepted).Order("id DESC").Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

// AttachTaskSubmitIntentHoldRef keeps holdRef on an unknown intent: the public
// task id pre-allocated for the submission, which is also the strict sub-key
// hold id. No task row exists for an unknown intent, and the submit receipt
// reads the hold's status and amount through this reference.
func AttachTaskSubmitIntentHoldRef(intentID int64, holdRef string) error {
	if holdRef == "" {
		return nil
	}
	return DB.Model(&TaskSubmitIntent{}).Where("id = ? AND state = ?", intentID, TaskSubmitIntentStateUnknown).
		Update("public_task_id", holdRef).Error
}

// TaskSubmitIntentReceiptLookbackSeconds bounds the submit receipt's lookup:
// an intent older than a week is no longer resolved by its idempotency key.
const TaskSubmitIntentReceiptLookbackSeconds = 7 * 24 * 60 * 60

// FindTaskSubmitIntentsByIdempotencyKey returns the intents a user created with
// one idempotency key within the receipt lookback window. The receipt index
// (owner, key, created_at, token_id) serves the lookup.
func FindTaskSubmitIntentsByIdempotencyKey(userID int, idempotencyKey string, since int64) ([]*TaskSubmitIntent, error) {
	var intents []*TaskSubmitIntent
	err := DB.Where("owner_user_id = ? AND idempotency_key = ? AND created_at >= ?", userID, idempotencyKey, since).
		Order("id ASC").Find(&intents).Error
	return intents, err
}
