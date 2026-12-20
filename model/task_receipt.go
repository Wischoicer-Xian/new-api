package model

import (
	"errors"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// 回执读取侧的只读查询（WIS #83 / #88 N2）。回执只读已有数据：台账、在途预占、
// 消费日志、提交意向。同步调用路径不为回执增加任何写入。

// FindTokenQuotaHold returns the hold with the id, or nil when no row holds it
// (never reserved, or removed after the released-hold retention period).
func FindTokenQuotaHold(holdID string) (*TokenQuotaHold, error) {
	if holdID == "" {
		return nil, nil
	}
	var hold TokenQuotaHold
	err := DB.Where("hold_id = ?", holdID).First(&hold).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &hold, nil
}

// FindSyncTokenQuotaHold returns the in-flight hold of one synchronous call.
// A task hold stores the submit request id as well, under source=task, so the
// source filter keeps a task hold from answering for a request.
func FindSyncTokenQuotaHold(requestID string) (*TokenQuotaHold, error) {
	if requestID == "" {
		return nil, nil
	}
	var hold TokenQuotaHold
	err := DB.Where("request_id = ? AND source = ?", requestID, TokenQuotaHoldSourceSync).Order("id ASC").First(&hold).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &hold, nil
}

// GetBillingLogsByRequestID returns the consume and refund logs that carry the
// request id. logs.request_id is indexed, so the lookup does not scan the table.
func GetBillingLogsByRequestID(requestID string) ([]*Log, error) {
	if requestID == "" {
		return nil, nil
	}
	var logs []*Log
	err := LOG_DB.Where("request_id = ? AND type IN ?", requestID, []int{LogTypeConsume, LogTypeRefund}).
		Order("created_at ASC").Order("id ASC").Find(&logs).Error
	return logs, err
}

// GetTaskBillingLogs returns the billing logs of one task: the logs written
// under the task's submit request id whose other.task_id names the task. The
// request id index serves the lookup; a task without a stored submit request id
// has no logs to return.
func GetTaskBillingLogs(task *Task) ([]*Log, error) {
	if task == nil || task.PrivateData.SubmitRequestId == "" {
		return nil, nil
	}
	logs, err := GetBillingLogsByRequestID(task.PrivateData.SubmitRequestId)
	if err != nil {
		return nil, err
	}
	owned := make([]*Log, 0, len(logs))
	for _, lg := range logs {
		if lg == nil {
			continue
		}
		otherMap, _ := common.StrToMap(lg.Other)
		if common.WischoicerMapString(otherMap, "task_id") == task.TaskID {
			owned = append(owned, lg)
		}
	}
	return owned, nil
}

// GetTaskBillingStageLedgers returns every ledger row of a task, oldest first.
// The image task pipeline (pipeline I) records its reserve / settle / refund
// stages here, and its receipt reads them directly.
func GetTaskBillingStageLedgers(taskDBID int64) ([]*TaskBillingLedger, error) {
	var ledgers []*TaskBillingLedger
	err := DB.Where("task_db_id = ?", taskDBID).Order("id ASC").Find(&ledgers).Error
	return ledgers, err
}
