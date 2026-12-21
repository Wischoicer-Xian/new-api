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
// carry other.task_id but no request id). The request id index serves the
// first lookup. The fallback only runs while the task's settlement logs are
// not already addressable by request id, and only inside a window around the
// task's lifetime (see getTaskLogsWithoutRequestID), so a receipt read never
// has to scan the whole logs table.
func GetTaskBillingLogs(task *Task) ([]*Log, error) {
	if task == nil {
		return nil, nil
	}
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
			owned = append(owned, lg)
		}
	}
	// 结算 / 退款日志已经按 request_id 找到了：不存在更早的无 request_id 日志要找，
	// 回退查询可以跳过。
	for _, lg := range owned {
		if taskSettlementLogAddressed(lg) {
			return owned, nil
		}
	}
	legacy, err := getTaskLogsWithoutRequestID(task)
	if err != nil {
		return nil, err
	}
	// 回退查到的是没有 request_id 的行，与按 request_id 找到的不会重合。
	owned = append(owned, legacy...)
	sort.SliceStable(owned, func(i, j int) bool {
		if owned[i].CreatedAt != owned[j].CreatedAt {
			return owned[i].CreatedAt < owned[j].CreatedAt
		}
		return owned[i].Id < owned[j].Id
	})
	return owned, nil
}

// taskSettlementLogAddressed reports whether a log is a settlement-stage log
// that was found through an index (a refund log, or a difference settle log
// with actual_quota). One such log proves the task's settlement was written by
// a version that addresses its logs, so the unaddressed fallback is pointless.
func taskSettlementLogAddressed(lg *Log) bool {
	if lg == nil {
		return false
	}
	if lg.Type == LogTypeRefund {
		return true
	}
	otherMap, _ := common.StrToMap(lg.Other)
	_, isDifference := otherMap["actual_quota"]
	return isDifference
}

func logNamesTask(lg *Log, taskID string) bool {
	otherMap, _ := common.StrToMap(lg.Other)
	return common.WischoicerMapString(otherMap, "task_id") == taskID
}

// legacyTaskLogWindowSeconds bounds the fallback lookup of a task without a
// finish_time (a bulk failure does not set it): it is swept by the 72 h timeout
// pass, which writes the refund log. A task with a finish_time wrote its logs
// right after finishing, so a minutes-level slack is enough; the created_at
// range lets the query use a created_at index instead of scanning the logs
// table.
const legacyTaskLogWindowSeconds = 73 * 60 * 60

// legacyTaskLogFinishSlackSeconds bounds the fallback lookup after a task's
// finish_time.
const legacyTaskLogFinishSlackSeconds = 10 * 60

// legacyTaskLogSlackSeconds covers the seconds-level skew between the task
// row's timestamps and the log's created_at.
const legacyTaskLogSlackSeconds = 60

// getTaskLogsWithoutRequestID finds the logs the previous version wrote
// without a request id: other.task_id still names the task. The match is a
// LIKE on the JSON text inside a created_at window around the task's lifetime
// (the index serves the range; the LIKE is evaluated only on those rows),
// followed by an exact check. The LIKE goes through buildLogLikeCondition, the
// convention every other LIKE on logs follows: the log database's dialect
// decides the escaping (ClickHouse escapes "_" with a backslash and takes no
// ESCAPE clause; the other engines use ESCAPE '!'), so task_xxx ids do not
// match one extra character per underscore on any engine. Task ids with
// characters that would need escaping beyond that skip the fallback lookup,
// and so does a task with no submit time to bound the window with.
func getTaskLogsWithoutRequestID(task *Task) ([]*Log, error) {
	if task.TaskID == "" || task.SubmitTime <= 0 || strings.ContainsAny(task.TaskID, "%\\'\"!") {
		return nil, nil
	}
	query, err := legacyTaskLogQuery(task)
	if err != nil {
		return nil, err
	}
	var rows []*Log
	if err := query.Find(&rows).Error; err != nil {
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

// legacyTaskLogQuery is the fallback lookup of getTaskLogsWithoutRequestID
// before it runs. The window starts at the submit time (the submit log is
// written then) and ends ten minutes after a task with a finish_time wrote its
// logs; a task without a finish_time is swept by the 72 h timeout pass.
func legacyTaskLogQuery(task *Task) (*gorm.DB, error) {
	var until int64
	if task.FinishTime > 0 {
		until = max(task.FinishTime, task.SubmitTime) + legacyTaskLogFinishSlackSeconds
	} else {
		until = task.SubmitTime + legacyTaskLogWindowSeconds
	}
	since := task.SubmitTime - legacyTaskLogSlackSeconds
	condition, pattern, err := buildLogLikeCondition("other", `%"task_id":"`+task.TaskID+`"%`)
	if err != nil {
		return nil, err
	}
	return LOG_DB.Where("type IN ? AND user_id = ? AND created_at >= ? AND created_at <= ? AND (request_id = '' OR request_id IS NULL) AND "+condition,
		[]int{LogTypeConsume, LogTypeRefund}, task.UserId, since, until, pattern).
		Order("created_at ASC").Order("id ASC").Limit(500), nil
}

// GetTaskBillingStageLedgers returns every ledger row of a task, oldest first.
// The image task pipeline (pipeline I) records its reserve / settle / refund
// stages here, and its receipt reads them directly.
func GetTaskBillingStageLedgers(taskDBID int64) ([]*TaskBillingLedger, error) {
	var ledgers []*TaskBillingLedger
	err := DB.Where("task_db_id = ?", taskDBID).Order("id ASC").Find(&ledgers).Error
	return ledgers, err
}
