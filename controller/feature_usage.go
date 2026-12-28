package controller

import (
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
)

// WIS-499 §4 费用明细 user-self 聚合查询接口。
//
// 公共规则：鉴权沿用 Authorization + New-Api-User（middleware.UserAuth，userId 在 c["id"]）；
// 时间 Unix 秒闭区间；单次窗口 ≤ 92 天；分页 p(1-based) + page_size(默认 20，最大 100)；
// cost_rmb = quota / 500000；聚合 quota 用净值（consume 正 / refund 负）；
// request_count 只计 billing_stage in (request, submit)。

const (
	featureUsageDefaultPageSize = 20
	featureUsageMaxPageSize     = 100
)

// parseFeatureUsageRange 解析并校验时间窗口。返回 (start, end, ok)。
func parseFeatureUsageRange(c *gin.Context) (int64, int64, bool) {
	start, _ := strconv.ParseInt(c.Query("start_timestamp"), 10, 64)
	end, _ := strconv.ParseInt(c.Query("end_timestamp"), 10, 64)
	if start <= 0 || end <= 0 {
		common.ApiErrorMsg(c, "start_timestamp 和 end_timestamp 必填")
		return 0, 0, false
	}
	if start > end {
		common.ApiErrorMsg(c, "start_timestamp 不能晚于 end_timestamp")
		return 0, 0, false
	}
	if end-start > model.FeatureUsageMaxWindowSeconds {
		common.ApiErrorMsg(c, "查询窗口不得超过 92 天")
		return 0, 0, false
	}
	return start, end, true
}

// queryTokenID 解析内部只读入口的 token_id 过滤；出现即必须为正整数，防止非法值
// 退化成「不过滤」而拿到整个企业托管户下所有子 Key 的流水。
func queryTokenID(c *gin.Context) (int, bool) {
	raw := c.Query("token_id")
	if raw == "" {
		return 0, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "token_id 必须为正整数"})
		return 0, false
	}
	return v, true
}

// queryLogID 解析内部只读入口的 log_id 精确过滤；出现即必须为正整数，避免退化成返回全部日志。
func queryLogID(c *gin.Context) (int64, bool) {
	raw := c.Query("log_id")
	if raw == "" {
		return 0, true
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "log_id 必须为正整数"})
		return 0, false
	}
	return v, true
}

// parseFeatureUsagePaging 解析分页参数。
func parseFeatureUsagePaging(c *gin.Context) (int, int) {
	page, _ := strconv.Atoi(c.Query("p"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(c.Query("page_size"))
	if pageSize < 1 {
		pageSize = featureUsageDefaultPageSize
	}
	if pageSize > featureUsageMaxPageSize {
		pageSize = featureUsageMaxPageSize
	}
	return page, pageSize
}

// GetFeatureUsageSummary GET /api/log/self/feature-usage/summary（RFC §4.1）。
func GetFeatureUsageSummary(c *gin.Context) {
	userId := c.GetInt("id")
	start, end, ok := parseFeatureUsageRange(c)
	if !ok {
		return
	}
	featureCode := c.Query("feature_code")
	if featureCode == "uncategorized" {
		common.ApiErrorMsg(c, "summary 不支持 uncategorized，请传真实 feature_code")
		return
	}
	if featureCode != "" && !common.WischoicerIsKnownFeatureCode(featureCode) {
		common.ApiErrorMsg(c, "未知的 feature_code")
		return
	}
	result, err := model.GetFeatureUsageSummary(userId, start, end, model.FeatureUsageSummaryFilter{
		FeatureCode:   featureCode,
		BizTaskID:     c.Query("biz_task_id"),
		TaskKeyword:   c.Query("task_keyword"),
		OperationCode: c.Query("operation_code"),
	})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, result)
}

// GetFeatureUsageTasks GET /api/log/self/feature-usage/tasks（RFC §4.2）。
func GetFeatureUsageTasks(c *gin.Context) {
	featureUsageTasks(c, false)
}

// GetManagedFeatureUsageTasks serves /api/internal/wischoicer/fees/:id/tasks.
// Only the managed fee-read mount honors token_id and include_unattributed.
func GetManagedFeatureUsageTasks(c *gin.Context) {
	featureUsageTasks(c, true)
}

func featureUsageTasks(c *gin.Context, managed bool) {
	userId := c.GetInt("id")
	start, end, ok := parseFeatureUsageRange(c)
	if !ok {
		return
	}
	featureCode := c.Query("feature_code")
	if !managed && featureCode != "" && !common.WischoicerIsKnownFeatureCode(featureCode) {
		common.ApiErrorMsg(c, "未知的 feature_code")
		return
	}
	if featureCode == "uncategorized" {
		common.ApiErrorMsg(c, "tasks 不支持 uncategorized")
		return
	}
	tokenID := 0
	includeUnattributed := false
	if managed {
		var ok bool
		tokenID, ok = queryTokenID(c)
		if !ok {
			return
		}
		includeUnattributed = c.Query("include_unattributed") == "true"
	}
	page, pageSize := parseFeatureUsagePaging(c)
	result, err := model.GetFeatureUsageTasks(userId, start, end, model.FeatureUsageTasksFilter{
		FeatureCode:         featureCode,
		BizTaskID:           c.Query("biz_task_id"),
		TaskKeyword:         c.Query("task_keyword"),
		OperationCode:       c.Query("operation_code"),
		TokenID:             tokenID,
		IncludeUnattributed: includeUnattributed,
		SplitByToken:        managed && c.Query("split_by_token") == "true",
	}, page, pageSize)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, result)
}

// GetFeatureUsageDetails GET /api/log/self/feature-usage/details（RFC §4.3）。
func GetFeatureUsageDetails(c *gin.Context) {
	featureUsageDetails(c, false, false)
}

// GetManagedFeatureUsageDetails serves the fee-read mount
// /api/internal/wischoicer/fees/:id/details. It is the customer-facing details
// list plus the request chain ids (WIS #83 / #88): the fee reader deduplicates
// by provider receipt id, and the self endpoint keeps cropping those ids
// (WIS-514).
func GetManagedFeatureUsageDetails(c *gin.Context) {
	featureUsageDetails(c, true, true)
}

// feeReadUsageDetailItem is the fee-read projection of one detail item.
type feeReadUsageDetailItem struct {
	model.FeatureUsageDetailItem
	ModelName         string  `json:"model_name"`
	RequestID         *string `json:"request_id"`
	UpstreamRequestID *string `json:"upstream_request_id"`
}

func featureUsageDetails(c *gin.Context, withRequestChain, managed bool) {
	userId := c.GetInt("id")
	start, end, ok := parseFeatureUsageRange(c)
	if !ok {
		return
	}
	featureCode := c.Query("feature_code")
	// details 允许传 uncategorized；其他值必须是已知 feature_code。
	if featureCode != "" && featureCode != "uncategorized" && !common.WischoicerIsKnownFeatureCode(featureCode) {
		common.ApiErrorMsg(c, "未知的 feature_code")
		return
	}
	tokenID := 0
	includeUnattributed := false
	logID := int64(0)
	if managed {
		var ok bool
		tokenID, ok = queryTokenID(c)
		if !ok {
			return
		}
		includeUnattributed = c.Query("include_unattributed") == "true"
		var okLog bool
		logID, okLog = queryLogID(c)
		if !okLog {
			return
		}
	}
	page, pageSize := parseFeatureUsagePaging(c)
	result, err := model.GetFeatureUsageDetails(userId, start, end, model.FeatureUsageDetailsFilter{
		FeatureCode:         featureCode,
		BizTaskID:           c.Query("biz_task_id"),
		TaskKeyword:         c.Query("task_keyword"),
		OperationCode:       c.Query("operation_code"),
		TokenID:             tokenID,
		IncludeUnattributed: includeUnattributed,
		LogID:               logID,
	}, page, pageSize)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	if !withRequestChain {
		common.ApiSuccess(c, result)
		return
	}
	items := make([]feeReadUsageDetailItem, 0, len(result.Items))
	for _, item := range result.Items {
		items = append(items, feeReadUsageDetailItem{
			FeatureUsageDetailItem: item,
			ModelName:              item.ModelName,
			RequestID:              item.RequestID,
			UpstreamRequestID:      item.UpstreamRequestID,
		})
	}
	common.ApiSuccess(c, gin.H{
		"page": result.Page, "page_size": result.PageSize, "total": result.Total, "items": items,
	})
}

// GetFeatureUsageAnalytics GET /api/log/self/feature-usage/analytics（WIS-523）。
// 与 summary/tasks/details 不同：feature_code 不按静态枚举校验——动态/未来 feature 也要能查，
// 未命中返回空结果而非报错。time_granularity 空 → 后端按窗口自动推断。
func GetFeatureUsageAnalytics(c *gin.Context) {
	userId := c.GetInt("id")
	start, end, ok := parseFeatureUsageRange(c)
	if !ok {
		return
	}
	granularity := c.Query("time_granularity")
	switch granularity {
	case "", model.FeatureUsageGranularityHour, model.FeatureUsageGranularityDay, model.FeatureUsageGranularityWeek:
	default:
		common.ApiErrorMsg(c, "time_granularity 仅支持 hour/day/week")
		return
	}
	result, err := model.GetFeatureUsageAnalytics(userId, start, end, granularity, model.FeatureUsageAnalyticsFilter{
		FeatureCode:   c.Query("feature_code"),
		BizTaskID:     c.Query("biz_task_id"),
		TaskKeyword:   c.Query("task_keyword"),
		OperationCode: c.Query("operation_code"),
	})
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, result)
}
