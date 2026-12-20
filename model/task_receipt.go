package model

import (
	"errors"
	"sort"
	"strings"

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
// under the task's submit request id whose other.task_id names the task, plus
// the unaddressed logs the previous version wrote on settle / refund (they
// carry other.task_id but no request id). The request id index serves the first
// lookup; the second only looks at unaddressed consume / refund logs of the
// task's user, which exist only for tasks settled before request ids were
// recorded on those logs.
func GetTaskBillingLogs(task *Task) ([]*Log, error) {
	if task == nil {
		return nil, nil
	}
	seen := map[int]bool{}
	var owned []*Log
	if task.PrivateData.SubmitRequestId != "" {
		logs, err := GetBillingLogsByRequestID(task.PrivateData.SubmitRequestId)
		if err != nil {
			return nil, err
		}
		for _, lg := range logs {
			if lg == nil || !logNamesTask(lg, task.TaskID) {
				continue
			}
			seen[lg.Id] = true
			owned = append(owned, lg)
		}
	}
	legacy, err := getTaskLogsWithoutRequestID(task)
	if err != nil {
		return nil, err
	}
	for _, lg := range legacy {
		if lg == nil || seen[lg.Id] {
			continue
		}
		owned = append(owned, lg)
	}
	sort.SliceStable(owned, func(i, j int) bool {
		if owned[i].CreatedAt != owned[j].CreatedAt {
			return owned[i].CreatedAt < owned[j].CreatedAt
		}
		return owned[i].Id < owned[j].Id
	})
	return owned, nil
}

func logNamesTask(lg *Log, taskID string) bool {
	otherMap, _ := common.StrToMap(lg.Other)
	return common.WischoicerMapString(otherMap, "task_id") == taskID
}

// getTaskLogsWithoutRequestID finds the logs the previous version wrote
// without a request id: other.task_id still names the task. The match is a
// LIKE on the JSON text followed by an exact check. Task ids made of the
// characters below need no escape; anything else skips the fallback lookup.
func getTaskLogsWithoutRequestID(task *Task) ([]*Log, error) {
	if task.TaskID == "" || strings.ContainsAny(task.TaskID, "%\\'\"") {
		return nil, nil
	}
	pattern := `%"task_id":"` + task.TaskID + `"%`
	var rows []*Log
	err := LOG_DB.Where("type IN ? AND user_id = ? AND (request_id = '' OR request_id IS NULL) AND other LIKE ?",
		[]int{LogTypeConsume, LogTypeRefund}, task.UserId, pattern).
		Order("created_at ASC").Order("id ASC").Limit(500).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	owned := make([]*Log, 0, len(rows))
	for _, lg := range rows {
		if lg != nil && logNamesTask(lg, task.TaskID) {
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
