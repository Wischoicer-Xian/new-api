package controller

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/QuantumNous/new-api/common"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

// 回执路由（WIS #83 / #88 N2）。三条路由共用一个响应结构，回答「这笔钱结清了没」：
//
//	GET /v1/tasks/{task_id}/receipt                  异步任务
//	GET /v1/requests/{request_id}/receipt            同步调用（request_id 取响应头 X-Oneapi-Request-Id）
//	GET /v1/task-submits/receipt?idempotency_key=…   提交结果未知的提交
//
// 都支持 ?require=terminal|settled：不满足时返回 409，而不是 200 加一个未决的状态。
// 归属按令牌校验：任务、同步调用与提交意向都只认发起它的令牌。

const (
	receiptRequireTerminal = "terminal"
	receiptRequireSettled  = "settled"
	receiptMaxTaskIDLength = 191
)

var receiptRequestIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// receiptErrorStatus maps every receipt error code to its HTTP status.
var receiptErrorStatus = map[string]int{
	service.ReceiptErrTaskNotFound:            http.StatusNotFound,
	service.ReceiptErrTaskNotOwnedByToken:     http.StatusForbidden,
	service.ReceiptErrTaskNotTerminal:         http.StatusConflict,
	service.ReceiptErrTaskNotSettled:          http.StatusConflict,
	service.ReceiptErrRequestNotFound:         http.StatusNotFound,
	service.ReceiptErrReceiptUnavailable:      http.StatusNotFound,
	service.ReceiptErrInvalidRequest:          http.StatusBadRequest,
	service.ReceiptErrIdempotencyKeyAmbiguous: http.StatusConflict,
	service.ReceiptErrQueryFailed:             http.StatusInternalServerError,
}

var receiptErrorMessage = map[string]string{
	service.ReceiptErrTaskNotFound:            "The subject does not exist or is not visible to this token",
	service.ReceiptErrTaskNotOwnedByToken:     "The subject was submitted by another token",
	service.ReceiptErrTaskNotTerminal:         "The subject has not reached a terminal state",
	service.ReceiptErrTaskNotSettled:          "The settlement is not final",
	service.ReceiptErrRequestNotFound:         "No record exists for this request id",
	service.ReceiptErrReceiptUnavailable:      "No receipt is available for this subject",
	service.ReceiptErrInvalidRequest:          "The request is invalid",
	service.ReceiptErrIdempotencyKeyAmbiguous: "The idempotency key matches more than one submission",
	service.ReceiptErrQueryFailed:             "Failed to read the receipt",
}

// GetTaskReceipt handles GET /v1/tasks/:key/receipt.
func GetTaskReceipt(c *gin.Context) {
	taskID := strings.TrimSpace(c.Param("key"))
	require, ok := parseReceiptRequire(c)
	if !ok {
		return
	}
	if taskID == "" || len(taskID) > receiptMaxTaskIDLength {
		writeReceiptError(c, service.ReceiptErrInvalidRequest)
		return
	}
	task, exists, err := model.GetTaskForReceipt(c.GetInt("id"), taskID)
	if err != nil {
		writeReceiptError(c, service.ReceiptErrQueryFailed)
		return
	}
	// 不存在与属于别的用户统一为 404，不暴露存在性。
	if !exists || task == nil {
		writeReceiptError(c, service.ReceiptErrTaskNotFound)
		return
	}
	if task.PrivateData.TokenId != c.GetInt("token_id") {
		writeReceiptError(c, service.ReceiptErrTaskNotOwnedByToken)
		return
	}
	// 任务由带幂等键的提交意向创建时，把当时的幂等键带上；查不到或属于别的令牌就留空。
	idempotencyKey := ""
	if intent, err := model.FindTaskSubmitIntentByPublicTaskID(task.TaskID); err == nil && intent != nil && intent.TokenId == c.GetInt("token_id") {
		idempotencyKey = intent.IdempotencyKey
	} else if err != nil {
		// 查询失败时静默留空会让调用方以为这次提交没带幂等键；留一条 Warn 好回查。
		logger.LogWarn(c.Request.Context(), common.LogText("task receipt: submit intent lookup for task %s failed, idempotency_key is empty: %v", task.TaskID, err))
	}
	receipt, code, err := service.BuildTaskReceipt(task, idempotencyKey)
	presentReceipt(c, receipt, code, err, require)
}

// GetRequestReceipt handles GET /v1/requests/:request_id/receipt.
func GetRequestReceipt(c *gin.Context) {
	requestID := strings.TrimSpace(c.Param("request_id"))
	require, ok := parseReceiptRequire(c)
	if !ok {
		return
	}
	if !receiptRequestIDPattern.MatchString(requestID) {
		writeReceiptError(c, service.ReceiptErrInvalidRequest)
		return
	}
	receipt, code, err := service.BuildRequestReceipt(c.GetInt("id"), c.GetInt("token_id"), requestID)
	presentReceipt(c, receipt, code, err, require)
}

// GetTaskSubmitReceipt handles GET /v1/task-submits/receipt?idempotency_key=<key>.
// The key travels in the query string because it may contain "/".
func GetTaskSubmitReceipt(c *gin.Context) {
	require, ok := parseReceiptRequire(c)
	if !ok {
		return
	}
	key := strings.TrimSpace(c.Query("idempotency_key"))
	if key == "" || len(key) > taskdto.MaxIdempotencyKeyLen {
		writeReceiptError(c, service.ReceiptErrInvalidRequest)
		return
	}
	receipt, code, err := service.BuildSubmitReceipt(c.GetInt("id"), c.GetInt("token_id"), key, common.GetTimestamp())
	presentReceipt(c, receipt, code, err, require)
}

func parseReceiptRequire(c *gin.Context) (string, bool) {
	switch require := strings.TrimSpace(c.Query("require")); require {
	case "", receiptRequireTerminal, receiptRequireSettled:
		return require, true
	default:
		writeReceiptError(c, service.ReceiptErrInvalidRequest)
		return "", false
	}
}

// presentReceipt writes a receipt or its error. Without require, an existing
// subject always answers 200 and the state is in settlement.state.
func presentReceipt(c *gin.Context, receipt *service.TaskReceipt, code string, err error, require string) {
	if err != nil {
		common.SysError(common.LogText("task receipt query failed: %s", err.Error()))
		code = service.ReceiptErrQueryFailed
	}
	if code != "" {
		writeReceiptError(c, code)
		return
	}
	if require == receiptRequireTerminal && !service.ReceiptIsTerminal(receipt) {
		writeReceiptError(c, service.ReceiptErrTaskNotTerminal)
		return
	}
	if require == receiptRequireSettled && !receipt.Settlement.Final {
		writeReceiptError(c, service.ReceiptErrTaskNotSettled)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, receipt)
}

// writeReceiptError answers with the OpenAI-style error envelope the relay
// routes use. Callers that are not new-api treat every non-200 as undecided.
func writeReceiptError(c *gin.Context, code string) {
	message, ok := receiptErrorMessage[code]
	if !ok {
		code, message = service.ReceiptErrQueryFailed, receiptErrorMessage[service.ReceiptErrQueryFailed]
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(receiptErrorStatus[code], gin.H{
		"error": gin.H{
			"code":    code,
			"message": message,
			"type":    "invalid_request_error",
		},
	})
}
