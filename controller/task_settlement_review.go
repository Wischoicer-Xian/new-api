package controller

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
)

// 结算台账人工核对入口（WIS #83 / #88 N2，仅 root）。
//
// 终态结算转 manual_review 后，资金是否已动无法由程序判定。这两个端点只记录
// 操作者核对后的结论，不自动动钱：
//
//	funds_handled   人工确认资金已处理完毕，并声明最终的净实扣（net_quota）→ 台账置 applied，回执随之 final
//	funds_untouched 人工确认资金没动过   → 台账置回 pending，交给兜底扫描执行
//
// 提交即终态的行（phase=submit）没有扫描能执行的方案，只能用 funds_handled 收口。
// 发现入口：日志里的固定 key task_settlement_manual_review / task_settlement_review_pending，
// 处置入口是下面的列表端点。

const (
	taskSettlementReviewDefaultPageSize = 50
	taskSettlementReviewMaxPageSize     = 200
	taskSettlementReviewNoteMaxRunes    = 500
	taskSettlementReviewBodyMaxBytes    = 4 << 10
)

type taskSettlementResolutionRequest struct {
	Decision string `json:"decision"`
	// NetQuota 是 funds_handled 必填的净实扣（new-api 内部额度单位）。
	NetQuota *int   `json:"net_quota"`
	Note     string `json:"note"`
}

// ListTaskSettlementReviews handles GET /api/task-settlement-reviews.
func ListTaskSettlementReviews(c *gin.Context) {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(c.DefaultQuery("pageSize", strconv.Itoa(taskSettlementReviewDefaultPageSize)))
	if pageSize < 1 {
		pageSize = taskSettlementReviewDefaultPageSize
	}
	if pageSize > taskSettlementReviewMaxPageSize {
		pageSize = taskSettlementReviewMaxPageSize
	}
	ledgers, total, err := model.ListTaskTerminalLedgersForReview(page, pageSize)
	if err != nil {
		common.ApiErrorStatus(c, http.StatusInternalServerError, err)
		return
	}
	items := make([]map[string]any, 0, len(ledgers))
	for _, ledger := range ledgers {
		plan, decodeErr := model.DecodeTaskTerminalPlan(ledger.BillingSnapshot)
		planUnreadable := decodeErr != nil || plan == nil
		if planUnreadable {
			// 一条坏行不能让整个列表接口失败：标出来，操作者照样能看到台账与任务字段。
			plan = &model.TaskTerminalPlan{Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseTerminal,
				ReviewReason: model.TaskTerminalReasonPlanUnreadable}
		}
		item := map[string]any{
			"ledgerId":       ledger.ID,
			"taskDbId":       ledger.TaskDBID,
			"state":          ledger.State,
			"quota":          ledger.QuotaAmount,
			"reason":         plan.ReviewReason,
			"lastError":      ledger.LastError,
			"phase":          plan.Phase,
			"planKind":       plan.Kind,
			"preQuota":       plan.PreQuota,
			"finalQuota":     plan.FinalQuota,
			"fundingStep":    plan.FundingStepFor(ledger.AttemptCount),
			"planUnreadable": planUnreadable,
			"attempts":       ledger.AttemptCount,
			"createdAt":      ledger.CreatedAt,
			"updatedAt":      ledger.UpdatedAt,
		}
		task, err := model.GetTaskForSettlement(ledger.TaskDBID)
		switch {
		case err != nil:
			common.SysError(common.LogText("task settlement review list: load task %d failed: %s", ledger.TaskDBID, err.Error()))
		case task == nil:
			item["taskMissing"] = true
		default:
			username, _ := model.GetUsernameById(task.UserId, false)
			item["taskId"], item["userId"], item["username"] = task.TaskID, task.UserId, username
			item["taskStatus"], item["taskQuota"] = task.Status, task.Quota
		}
		items = append(items, item)
	}
	common.ApiSuccess(c, gin.H{"page": page, "pageSize": pageSize, "total": total, "items": items})
}

// ResolveTaskSettlementReview handles POST /api/task-settlement-reviews/:id/resolutions.
// It records the operator's conclusion and the audit entry; the money step
// itself is never run here.
func ResolveTaskSettlementReview(c *gin.Context) {
	ledgerID, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || ledgerID <= 0 {
		common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("invalid settlement ledger id"))
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, taskSettlementReviewBodyMaxBytes)
	var req taskSettlementResolutionRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("invalid request body"))
		return
	}
	req.Decision, req.Note = strings.TrimSpace(req.Decision), strings.TrimSpace(req.Note)
	if req.Decision != model.TaskTerminalReviewDecisionFundsHandled && req.Decision != model.TaskTerminalReviewDecisionFundsUntouched {
		common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("decision must be funds_handled or funds_untouched"))
		return
	}
	if len([]rune(req.Note)) > taskSettlementReviewNoteMaxRunes {
		common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("note is too long"))
		return
	}
	netQuota := 0
	if req.Decision == model.TaskTerminalReviewDecisionFundsHandled {
		if req.NetQuota == nil {
			common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("net_quota is required with funds_handled"))
			return
		}
		netQuota = *req.NetQuota
		if netQuota < 0 || netQuota > common.MaxQuota {
			common.ApiErrorStatus(c, http.StatusBadRequest, errors.New("net_quota is out of range"))
			return
		}
	}
	ledger, err := model.GetTaskTerminalLedgerByID(ledgerID)
	if err != nil {
		common.ApiErrorStatus(c, http.StatusInternalServerError, err)
		return
	}
	if ledger == nil {
		common.ApiErrorStatus(c, http.StatusNotFound, errors.New("settlement ledger row not found"))
		return
	}
	resolution := &model.TaskTerminalManualResolution{
		Decision: req.Decision, Note: req.Note, AdminID: c.GetInt("id"), ResolvedAt: common.GetTimestamp(),
	}
	resolved, err := model.ResolveTaskTerminalLedgerReview(ledgerID, req.Decision, netQuota, resolution, common.GetTimestamp())
	if err != nil {
		switch {
		case errors.Is(err, model.ErrTaskTerminalSubmitPhaseManualOnly):
			common.ApiErrorStatus(c, http.StatusConflict, errors.New("a submit-stage settlement can only be closed as funds_handled"))
		case errors.Is(err, model.ErrTaskTerminalFundingAlreadyMoved):
			common.ApiErrorStatus(c, http.StatusConflict, errors.New("the settlement already moved funds; close it as funds_handled"))
		case errors.Is(err, model.ErrTaskTerminalFundingStarted):
			common.ApiErrorStatus(c, http.StatusConflict, errors.New("the funding step of this attempt started and its outcome is unknown; close it as funds_handled"))
		case errors.Is(err, model.ErrTaskTerminalSweepCannotExecute):
			common.ApiErrorStatus(c, http.StatusConflict, errors.New("the sweep has no settlement it can execute for this row; close it as funds_handled"))
		default:
			common.ApiErrorStatus(c, http.StatusInternalServerError, err)
		}
		return
	}
	if !resolved {
		common.ApiErrorStatus(c, http.StatusConflict, errors.New("the settlement is no longer waiting for review"))
		return
	}
	recordManageAudit(c, "task_settlement_review.resolve", map[string]any{
		"ledger_id": ledgerID, "task_db_id": ledger.TaskDBID, "decision": req.Decision, "net_quota": netQuota, "note": req.Note,
	})
	state := model.BillingStatePending
	if req.Decision == model.TaskTerminalReviewDecisionFundsHandled {
		state = model.BillingStateApplied
	}
	common.SysLog(common.LogText("task settlement review resolved: ledger_id=%d task_db_id=%d decision=%s admin_id=%d",
		ledgerID, ledger.TaskDBID, req.Decision, c.GetInt("id")))
	common.ApiSuccess(c, gin.H{"ledgerId": ledgerID, "state": state})
}
