package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

// LogTaskConsumption 记录任务消费日志和统计信息（仅记录，不涉及实际扣费）。
// 实际扣费已由 BillingSession（PreConsumeBilling + SettleBilling）完成。
// task 非 nil 时（异步视频 submit），写入 task_id 与 submit 阶段冻结的归因快照，
// billing_stage=submit，保证后续 settle/refund 能复用同一份归因。
func LogTaskConsumption(c *gin.Context, info *relaycommon.RelayInfo, task *model.Task) {
	tokenName := c.GetString("token_name")
	logContent := fmt.Sprintf("操作 %s", info.Action)
	// 支持任务仅按次计费
	if common.StringsContains(constant.TaskPricePatches, info.OriginModelName) {
		logContent = fmt.Sprintf("%s，按次计费", logContent)
	} else {
		var contents []string
		if otherRatios := info.PriceData.OtherRatios(); len(otherRatios) > 0 {
			for key, ra := range otherRatios {
				if 1.0 != ra {
					contents = append(contents, fmt.Sprintf("%s: %.2f", key, ra))
				}
			}
		}
		if snap := info.TieredBillingSnapshot; snap != nil {
			for key, value := range snap.UsageFacts {
				contents = append(contents, fmt.Sprintf("%s: %v", key, value))
			}
		}
		if len(contents) > 0 {
			logContent = fmt.Sprintf("%s, 计算参数：%s", logContent, strings.Join(contents, ", "))
		}
	}
	other := TaskConsumptionOther(c, info, task)
	model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{
		ChannelId:    info.ChannelId,
		ModelName:    info.OriginModelName,
		TokenName:    tokenName,
		Quota:        info.PriceData.Quota,
		Content:      []*common.Message{common.NewMessage(logContent)},
		TokenId:      info.TokenId,
		Group:        info.UsingGroup,
		Other:        other,
		BillingStage: common.WischoicerStageSubmit,
	})
	model.UpdateUserUsedQuotaAndRequestCount(info.UserId, info.PriceData.Quota)
	model.UpdateChannelUsedQuota(info.ChannelId, info.PriceData.Quota)
}

// TaskConsumptionOther records the same provider, validated usage and pricing
// snapshot for a completed task and a channel-test quote. Quoting a test must
// not increment the user's or channel's usage counters.
func TaskConsumptionOther(c *gin.Context, info *relaycommon.RelayInfo, task *model.Task) *model.LogOther {
	other := model.NewLogOther()
	other.SetPublic("is_task", true)
	other.SetPublic("request_path", c.Request.URL.Path)
	if taskDeliveredInline(c, task) {
		other.SetPublic("task_sync", true)
	}
	other.SetPublic("model_price", info.PriceData.ModelPrice)
	if info.PriceData.ModelRatio > 0 {
		other.SetPublic("model_ratio", info.PriceData.ModelRatio)
	}
	other.SetPublic("group_ratio", info.PriceData.GroupRatioInfo.GroupRatio)
	if info.PriceData.GroupRatioInfo.HasSpecialRatio {
		other.SetPublic("user_group_ratio", info.PriceData.GroupRatioInfo.GroupSpecialRatio)
	}
	if info.IsModelMapped {
		other.SetPublic("is_model_mapped", true)
		other.SetPublic("upstream_model_name", info.UpstreamModelName)
	}
	// WIS-499 submit 日志：带 task_id（new-api 诊断用）+ provider_task_id（上游真实任务 ID，
	// 非 task_xxx）+ 冻结归因快照；billing_stage=submit。
	billingStage := common.WischoicerStageSubmit
	if task != nil {
		other.SetPublic("task_id", task.TaskID)
		// provider_task_id 取上游真实 ID；空则不写，details 返 null（不拿 task_xxx 冒充）。
		if upstreamID := task.PrivateData.UpstreamTaskID; upstreamID != "" {
			other.SetPublic("provider_task_id", upstreamID)
		}
		if attr := task.PrivateData.Wischoicer; attr != nil && attr.IsAttributed() {
			other.SetPublic("wischoicer", attr.ToOtherMap(billingStage))
		}
	}
	// develop 合入：计费饱和度审计钩子（quota clamp 落 other.admin_info.quota_saturation），
	// 与上方 WIS-502 归因块正交，两侧均保留。
	if snap := info.TieredBillingSnapshot; snap != nil {
		other.SetPublic("billing_mode", "tiered_expr")
		other.SetPublic("expr_b64", base64.StdEncoding.EncodeToString([]byte(snap.ExprString)))
		other.SetPublic("matched_tier", snap.EstimatedTier)
		if len(snap.UsageFacts) > 0 {
			other.SetPublic("usage_facts", snap.UsageFacts)
		}
		setTaskImageCount(other, snap.UsageFacts["image_count"])
	} else {
		setTaskImageCount(other, info.PriceData.OtherRatios()["image_count"])
	}
	appendTaskLogInfo(task, other)
	attachQuotaSaturation(c, info, other)
	if len(info.RequestPluginSteps) > 0 {
		other.SetAdmin("request_plugins", info.RequestPluginSteps)
	}
	appendRequestPluginRecord(info, other)
	if info.IsChannelTest {
		other.SetPublic("is_channel_test", true)
		AppendTaskPluginContextAuditInfo(c, other)
	}
	if info.TaskPriceSource != "" {
		other.SetAdmin("task_price_source", info.TaskPriceSource)
		other.SetAdmin("task_price_model", info.TaskPriceModel)
	}
	return other
}

// SnapshotTaskAttribution 冻结异步任务 submit 阶段的业务归因与请求链路 ID 到 task.PrivateData。
// 在 task.Insert 前调用；归因经 model.ResolveWischoicerAttribution 解析（缺企业头时要先确认
// 付费 Key 属主，未确认则不冻结），链路 ID 从 gin.Context 取（此时上游 upstream_request_id
// 已写入 ctx）。供 settle/refund 复用，复用时不再校验。
func SnapshotTaskAttribution(task *model.Task, c *gin.Context) {
	if task == nil || c == nil {
		return
	}
	if attr := model.ResolveWischoicerAttribution(c); attr != nil {
		task.PrivateData.Wischoicer = attr
	}
	task.PrivateData.SubmitRequestId = c.GetString(common.RequestIdKey)
	task.PrivateData.SubmitUpstreamRequestId = c.GetString(common.UpstreamRequestIdKey)
}

// ---------------------------------------------------------------------------
// 异步任务计费辅助函数
// ---------------------------------------------------------------------------

// resolveTokenKey 通过 TokenId 运行时获取令牌 Key（用于 Redis 缓存操作）。
// 如果令牌已被删除或查询失败，返回空字符串。
func resolveTokenKey(ctx context.Context, tokenId int, taskID string) string {
	token, err := model.GetTokenById(tokenId)
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("获取令牌 key 失败 (tokenId=%d, task=%s): %s", tokenId, taskID, err.Error()))
		return ""
	}
	return token.Key
}

// taskIsSubscription 判断任务是否通过订阅计费。
func taskIsSubscription(task *model.Task) bool {
	return task.PrivateData.BillingSource == BillingSourceSubscription && task.PrivateData.SubscriptionId > 0
}

// TaskUsesDirectBilling 复用预扣时核实的账户模式，补扣时主库异常也不会把技术失败误报为缺额。
func TaskUsesDirectBilling(info *relaycommon.RelayInfo) bool {
	if session, ok := info.Billing.(*BillingSession); ok {
		return session.direct
	}
	direct, err := model.DirectQuotaForBilling(info.UserId, info.TokenId)
	return err == nil && direct
}

// ReviewTaskSubmitFunding 将提交时结算未确认的任务转为待核，防止终态按未证实的预扣额扣退。
func ReviewTaskSubmitFunding(task *model.Task, preQuota int) {
	ledger, err := model.EnsureTaskTerminalLedger(task.ID, preQuota)
	if err != nil {
		common.SysError(fmt.Sprintf("task_settlement_manual_review: task_db_id=%d reason=submit_ledger_unavailable", task.ID))
		return
	}
	plan := &model.TaskTerminalPlan{
		Schema: "wis.task_terminal_settlement/1", Phase: model.TaskTerminalPhaseSubmit,
		Kind: model.TaskTerminalKindRecalc, PreQuota: preQuota, FinalQuota: task.Quota,
		FundingStep: model.TaskTerminalFundingStepMoving, FundingAttempt: ledger.AttemptCount,
	}
	if !sendTaskTerminalPendingToReview(context.Background(), ledger, plan, task,
		model.TaskTerminalReasonSubmitSettlementFailed, "submit funding was not confirmed") {
		common.SysError(fmt.Sprintf("task_settlement_manual_review: task_db_id=%d ledger_id=%d reason=submit_review_failed", task.ID, ledger.ID))
	}
}

// 继承账户仍分步调整资金和令牌。直接账户在资金事务内同时写回任务额度。
func settleTaskFunding(task *model.Task, finalQuota int) (direct, changed bool, err error) {
	direct, err = model.TaskUsesDirectQuota(task)
	if err != nil {
		return false, false, err
	}
	if !direct {
		err = taskAdjustFunding(task, finalQuota-task.Quota)
		return false, err == nil, err
	}
	if task.PrivateData.StrictQuotaCap {
		if err := verifyTaskHoldOwner(task); err != nil {
			return true, false, err
		}
	}
	changed, err = model.SettleDirectTaskQuota(task, finalQuota)
	return true, changed, err
}

func verifyTaskHoldOwner(task *model.Task) error {
	hold, err := model.FindTokenQuotaHold(strictTaskHoldID(task))
	if err != nil {
		return err
	}
	if hold != nil && (hold.UserId != task.UserId || hold.TokenId != task.PrivateData.TokenId ||
		hold.Source != model.TokenQuotaHoldSourceTask ||
		hold.RequestId != "" && task.PrivateData.SubmitRequestId != "" && hold.RequestId != task.PrivateData.SubmitRequestId) {
		return errors.New("task token quota hold owner mismatch")
	}
	return nil
}

// taskAdjustFunding 调整任务的资金来源（钱包或订阅），delta > 0 表示扣费，delta < 0 表示退还。
func taskAdjustFunding(task *model.Task, delta int) error {
	if taskIsSubscription(task) {
		_, err := model.SettleUserSubscriptionDelta(task.PrivateData.SubscriptionId, int64(delta))
		return err
	}
	if delta > 0 {
		return model.DecreaseUserQuota(task.UserId, delta, false)
	}
	return model.RefundUserQuota(task.UserId, -delta)
}

// taskAdjustTokenQuota 调整任务的令牌额度，delta > 0 表示扣费，delta < 0 表示退还。
// 需要通过 resolveTokenKey 运行时获取 key（不从 PrivateData 中读取）。
func taskAdjustTokenQuota(ctx context.Context, task *model.Task, delta int) {
	if task.PrivateData.TokenId <= 0 || delta == 0 {
		return
	}
	tokenKey := resolveTokenKey(ctx, task.PrivateData.TokenId, task.TaskID)
	if tokenKey == "" {
		return
	}
	var err error
	if delta > 0 {
		err = model.DecreaseTokenQuota(task.PrivateData.TokenId, tokenKey, delta)
	} else {
		err = model.IncreaseTokenQuota(task.PrivateData.TokenId, tokenKey, -delta)
	}
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("调整令牌额度失败 (delta=%d, task=%s): %s", delta, task.TaskID, err.Error()))
	}
}

// taskBillingOther 从 task 的 BillingContext 构建日志 Other 字段。
func taskBillingOther(task *model.Task) *model.LogOther {
	other := model.NewLogOther()
	// 前端列表按 is_task 选择任务档位渲染分支,缺失会把差额/退款日志误判成普通 relay 动态计费
	other.SetPublic("is_task", true)
	if bc := task.PrivateData.BillingContext; bc != nil {
		other.SetPublic("model_price", bc.ModelPrice)
		if bc.ModelRatio > 0 {
			other.SetPublic("model_ratio", bc.ModelRatio)
		}
		other.SetPublic("group_ratio", bc.GroupRatio)
		if priceData := taskBillingContextPriceData(bc); priceData != nil {
			for k, v := range priceData.OtherRatios() {
				if !other.SetPublic(k, v) {
					common.SysError("task billing other ratio key rejected: " + k)
				}
			}
		}
		if snap := bc.TieredSnapshot; snap != nil {
			other.SetPublic("billing_mode", "tiered_expr")
			other.SetPublic("expr_b64", base64.StdEncoding.EncodeToString([]byte(snap.ExprString)))
			other.SetPublic("matched_tier", snap.EstimatedTier)
			if len(snap.UsageFacts) > 0 {
				other.SetPublic("usage_facts", snap.UsageFacts)
			}
			setTaskImageCount(other, snap.UsageFacts["image_count"])
		} else if priceData := taskBillingContextPriceData(bc); priceData != nil {
			setTaskImageCount(other, priceData.OtherRatios()["image_count"])
		}
	}
	props := task.Properties
	if props.UpstreamModelName != "" && props.UpstreamModelName != props.OriginModelName {
		other.SetPublic("is_model_mapped", true)
		other.SetPublic("upstream_model_name", props.UpstreamModelName)
	}
	// WIS-499：异步 settle/refund 复用 submit 阶段冻结的归因快照，保证同一 biz_task_id
	// 全链路归因一致；并把 submit 阶段原始链路 ID 复用到 wischoicer 内，供 details 在
	// settle/refund 日志上回填（无快照则不写，details 返 null）。
	if attr := task.PrivateData.Wischoicer; attr != nil && attr.IsAttributed() {
		w := attr.ToOtherMap("")
		if task.PrivateData.SubmitRequestId != "" {
			w["request_id"] = task.PrivateData.SubmitRequestId
		}
		if task.PrivateData.SubmitUpstreamRequestId != "" {
			w["upstream_request_id"] = task.PrivateData.SubmitUpstreamRequestId
		}
		other.SetPublic("wischoicer", w)
	}
	// provider_task_id = 上游真实任务 ID（submit 阶段冻结于 task.PrivateData.UpstreamTaskID），
	// settle/refund 复用同一份快照；空则不写，details 返 null。不与 new-api 的 task_xxx 混淆。
	if upstreamID := task.PrivateData.UpstreamTaskID; upstreamID != "" {
		other.SetPublic("provider_task_id", upstreamID)
	}
	appendTaskLogInfo(task, other)
	return other
}

// setTaskImageCount publishes the billed image quantity of an image task as
// other.image_count, the same field the HTTP image relay writes, so the log
// detail shows one "billable image count" regardless of the serving path. The
// value is a host-validated count fact (at most dto.MaxImageN), never a quota.
func setTaskImageCount(other *model.LogOther, value any) {
	count, ok := value.(float64)
	if !ok || count < 0 || count > float64(dto.MaxImageN) {
		return
	}
	other.SetPublic("image_count", common.QuotaRound(count))
}

// taskDeliveredInline reports whether the submitting HTTP request itself
// returns the task deliverable: the upstream completed immediately, or the
// request came through the synchronous OpenAI Images protocol, where the host
// waits for an asynchronous upstream task before answering. The usage log
// presents such requests as synchronous instead of as asynchronous jobs.
func taskDeliveredInline(c *gin.Context, task *model.Task) bool {
	if task != nil && (task.Status == model.TaskStatusSuccess || task.Status == model.TaskStatusFailure) {
		return true
	}
	pinnedValue, exists := c.Get(jsplugin.ContextKeyPinnedEndpoint)
	if !exists {
		return false
	}
	pinned, ok := pinnedValue.(jsplugin.PinnedEndpoint)
	return ok && pinned.Protocol == jsplugin.ProtocolOpenAIImage
}

func appendTaskLogInfo(task *model.Task, other *model.LogOther) {
	if task == nil || other == nil {
		return
	}
	if task.TaskID != "" {
		other.SetPublic("task_id", task.TaskID)
	}
	if task.PrivateData.ResultDiscarded {
		// The result was delivered inline and the upstream snapshot was not
		// persisted, so no artifact can be retrieved for this task.
		other.SetPublic("result_discarded", true)
	}
	if task.PrivateData.Execution != nil {
		AppendTaskPluginAuditInfo(other, task.PrivateData.Execution.TaskPlugin)
	}
	if task.PrivateData.UpstreamTaskID == "" && task.PrivateData.NodeName == "" {
		return
	}
	if task.PrivateData.UpstreamTaskID != "" {
		other.SetRoot("upstream_task_id", task.PrivateData.UpstreamTaskID)
	}
	if task.PrivateData.NodeName != "" {
		other.SetRoot("node_name", task.PrivateData.NodeName)
	}
}

func taskBillingContextPriceData(bc *model.TaskBillingContext) *types.PriceData {
	if bc == nil || len(bc.OtherRatios) == 0 {
		return nil
	}
	priceData := &types.PriceData{}
	if !priceData.ReplaceOtherRatios(bc.OtherRatios) {
		return nil
	}
	return priceData
}

// taskModelName 从 BillingContext 或 Properties 中获取模型名称。
func taskModelName(task *model.Task) string {
	if bc := task.PrivateData.BillingContext; bc != nil && bc.OriginModelName != "" {
		return bc.OriginModelName
	}
	return task.Properties.OriginModelName
}

// RefundTaskQuota 统一的任务失败退款逻辑。
// 当异步任务失败时，将预扣的 quota 退还给用户（支持钱包和订阅），并退还令牌额度。
// 返回资金来源是否已成功退还；失败时保留 quota，供显式重试或人工对账。
func RefundTaskQuota(ctx context.Context, task *model.Task, reason string) bool {
	if task == nil || task.Quota < 0 {
		return false
	}
	quota := task.Quota
	if quota == 0 {
		return true
	}

	// 1. 退还资金来源（钱包或订阅）
	direct, changed, err := settleTaskFunding(task, 0)
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("退还资金来源失败 task %s: %s", task.TaskID, err.Error()))
		return false
	}
	if !changed {
		task.Quota = 0
		return true
	}

	// 2. 退还令牌额度
	// 受限子 Key 只走一次 hold 释放：hold 在途时由它全额退回，不叠加 taskAdjustTokenQuota。
	switch refundStrictTaskTokenQuota(task) {
	case strictTaskTokenSettledEarlier:
		// 提交结果未知时 hold 已按预扣结算过，与资金侧一致；现在资金退了，子 Key 也要退。
		taskAdjustTokenQuota(ctx, task, -quota)
	case strictTaskTokenNotHeld:
		if !direct {
			taskAdjustTokenQuota(ctx, task, -quota)
		}
	}

	// 3. 回减预扣时累计的用户和渠道用量，请求次数保持不变。
	model.UpdateUserUsedQuota(task.UserId, -quota)
	model.UpdateChannelUsedQuota(task.ChannelId, -quota)

	// 4. 记录日志
	other := taskBillingOther(task)
	other.SetPublic("task_id", task.TaskID)
	other.SetPublic("reason", reason)
	// refund 日志带上提交时的请求 ID：按 logs.request_id 索引能查到一个任务的全部日志。
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		UserId:       task.UserId,
		LogType:      model.LogTypeRefund,
		Content:      nil,
		ChannelId:    task.ChannelId,
		ModelName:    taskModelName(task),
		Quota:        quota,
		TokenId:      task.PrivateData.TokenId,
		Group:        task.Group,
		Other:        other,
		RequestId:    task.PrivateData.SubmitRequestId,
		BillingStage: common.WischoicerStageRefund,
	})

	// 5. 直接账户的原单已随资金提交。继承账户仍在退款完成后清除持久化标记。
	// 回写失败必须显式告警，避免漏掉潜在的重复退款风险。
	task.Quota = 0
	if !direct {
		if err := task.UpdateQuota(); err != nil {
			logger.LogError(ctx, fmt.Sprintf("退款成功但清除 task quota 失败 task %s: %s", task.TaskID, err.Error()))
		}
	}
	return true
}

// RecalculateTaskQuota 通用的异步差额结算。
// actualQuota 是任务完成后的实际应扣额度，与预扣额度 (task.Quota) 做差额结算。
// reason 用于日志记录（例如 "token重算" 或 "adaptor调整"）。
// clamps 可选：若计算 actualQuota 时发生额度饱和，将其记入日志 admin_info（仅管理员可见）。
func RecalculateTaskQuota(ctx context.Context, task *model.Task, actualQuota int, reason *common.Message, clamps ...*common.QuotaClamp) {
	if task == nil || actualQuota < 0 || task.Quota < 0 {
		return
	}
	preConsumedQuota := task.Quota
	strictCap := task.PrivateData.StrictQuotaCap
	// 受限子 Key 已按最大可能费用全额预扣：终态只退不追，禁止把余额扣成负数。
	if strictCap && actualQuota > preConsumedQuota {
		logger.LogWarn(ctx, fmt.Sprintf("strict token quota cap: task %s actual %d exceeds reserve %d, tokenId=%d",
			task.TaskID, actualQuota, preConsumedQuota, task.PrivateData.TokenId))
		actualQuota = preConsumedQuota
	}
	quotaDelta := actualQuota - preConsumedQuota

	if quotaDelta == 0 {
		logger.LogInfo(ctx, fmt.Sprintf("任务 %s 预扣费准确（%s，%s）",
			task.TaskID, logger.LogQuota(actualQuota), reason.Error()))
		// 资金不动，但受限子 Key 的在途预占仍要在终态释放并留下这笔实际消费。
		settleStrictTaskTokenQuota(task, actualQuota)
		return
	}

	logger.LogInfo(ctx, fmt.Sprintf("任务 %s 差额结算：delta=%s（实际：%s，预扣：%s，%s）",
		task.TaskID,
		logger.LogQuota(quotaDelta),
		logger.LogQuota(actualQuota),
		logger.LogQuota(preConsumedQuota),
		reason.Error(),
	))

	// 调整资金来源
	direct, changed, err := settleTaskFunding(task, actualQuota)
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("差额结算资金调整失败 task %s: %s", task.TaskID, err.Error()))
		return
	}
	if !changed {
		task.Quota = actualQuota
		return
	}

	// 调整令牌额度
	// 受限子 Key 只走一次 hold 释放：释放时原子留下实际消费，不叠加 taskAdjustTokenQuota。
	if !direct && !strictCap {
		taskAdjustTokenQuota(ctx, task, quotaDelta)
	}

	task.Quota = actualQuota
	if !direct {
		if err := task.UpdateQuota(); err != nil {
			logger.LogError(ctx, fmt.Sprintf("差额结算回写 quota 失败 task %s: %s", task.TaskID, err.Error()))
		}
	}
	if strictCap {
		settleStrictTaskTokenQuota(task, actualQuota)
	}
	// 提交阶段已经累计过一次请求；结算阶段只调整最终用量，不能再次增加请求次数。
	model.UpdateUserUsedQuota(task.UserId, quotaDelta)
	model.UpdateChannelUsedQuota(task.ChannelId, quotaDelta)

	var logType int
	var logQuota int
	var billingStage string
	if quotaDelta > 0 {
		logType = model.LogTypeConsume
		logQuota = quotaDelta
		billingStage = common.WischoicerStageSettle
	} else {
		logType = model.LogTypeRefund
		logQuota = -quotaDelta
		billingStage = common.WischoicerStageRefund
	}
	other := taskBillingOther(task)
	other.SetPublic("task_id", task.TaskID)
	other.SetPublic("pre_consumed_quota", preConsumedQuota)
	other.SetPublic("actual_quota", actualQuota)
	for _, clamp := range clamps {
		attachQuotaSaturationToOther(other, clamp)
	}
	// settle / refund 日志带上提交时的请求 ID：按 logs.request_id 索引能查到一个任务的全部日志。
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		UserId:       task.UserId,
		LogType:      logType,
		Content:      []*common.Message{reason},
		ChannelId:    task.ChannelId,
		ModelName:    taskModelName(task),
		Quota:        logQuota,
		TokenId:      task.PrivateData.TokenId,
		Group:        task.Group,
		Other:        other,
		NodeName:     task.PrivateData.NodeName,
		RequestId:    task.PrivateData.SubmitRequestId,
		BillingStage: billingStage,
	})
}

// RecalculateTaskQuotaByTokens 根据实际 token 消耗重新计费（异步差额结算）。
// 当任务成功且返回了 totalTokens 时，根据模型倍率和分组倍率重新计算实际扣费额度，
// 与预扣费的差额进行补扣或退还。支持钱包和订阅计费来源。
func RecalculateTaskQuotaByTokens(ctx context.Context, task *model.Task, totalTokens int) bool {
	if totalTokens <= 0 {
		return false
	}

	modelName := taskModelName(task)

	// 获取模型价格和倍率
	modelRatio, hasRatioSetting, _ := ratio_setting.GetModelRatio(modelName)
	// 只有配置了倍率(非固定价格)时才按 token 重新计费
	if !hasRatioSetting || modelRatio <= 0 {
		return false
	}

	// 获取用户和组的倍率信息
	group := task.Group
	if group == "" {
		user, err := model.GetUserById(task.UserId, false)
		if err == nil {
			group = user.Group
		}
	}
	if group == "" {
		return false
	}

	groupRatio := ratio_setting.GetGroupRatio(group)
	userGroupRatio, hasUserGroupRatio := ratio_setting.GetGroupGroupRatio(group, group)

	var finalGroupRatio float64
	if hasUserGroupRatio {
		finalGroupRatio = userGroupRatio
	} else {
		finalGroupRatio = groupRatio
	}

	// 计算 OtherRatios 乘积（视频折扣、时长等）
	otherMultiplier := 1.0
	if priceData := taskBillingContextPriceData(task.PrivateData.BillingContext); priceData != nil {
		otherMultiplier = priceData.OtherRatioMultiplier()
	}

	// 计算实际应扣费额度: totalTokens * modelRatio * groupRatio * otherMultiplier（饱和转换，防止溢出成负数）
	actualQuota, clamp := common.QuotaFromFloatChecked(float64(totalTokens) * modelRatio * finalGroupRatio * otherMultiplier)

	reason := common.NewMessage(fmt.Sprintf("token重算：tokens=%d, modelRatio=%.2f, groupRatio=%.2f, otherMultiplier=%.4f", totalTokens, modelRatio, finalGroupRatio, otherMultiplier))
	RecalculateTaskQuota(ctx, task, actualQuota, reason, clamp)
	return true
}

// EvaluateTaskCompletionUsage evaluates actual facts against the frozen task
// expression. It neither mutates the snapshot nor moves funds: synchronous
// submission and polling have different persistence and settlement barriers.
func EvaluateTaskCompletionUsage(snap *billingexpr.BillingSnapshot, facts map[string]any) (billingexpr.TieredResult, map[string]any, error) {
	if snap == nil {
		return billingexpr.TieredResult{}, nil, fmt.Errorf("task billing snapshot is missing")
	}
	usage := make(map[string]any, len(snap.UsageFacts)+len(facts))
	maps.Copy(usage, snap.UsageFacts)
	maps.Copy(usage, facts)
	result, err := billingexpr.ComputeTieredQuotaWithRequest(snap, billingexpr.TokenParams{}, billingexpr.RequestInput{Usage: usage})
	if err == nil && (result.ActualQuotaBeforeGroup < 0 || math.IsNaN(result.ActualQuotaBeforeGroup)) {
		err = fmt.Errorf("task completion expression produced an invalid cost")
	}
	return result, usage, err
}

// strictTaskTokenOutcome 是受限子 Key 在异步任务终态时子 Key 侧的处理结果。
type strictTaskTokenOutcome int

const (
	// strictTaskTokenNotHeld 表示没有在途 hold 可释放，且调用方没有按非受限 Key 走增量扣减的义务。
	strictTaskTokenNotHeld strictTaskTokenOutcome = iota
	// strictTaskTokenByHold 表示本次由 hold 的 CAS 释放完成了子 Key 侧的结算。
	strictTaskTokenByHold
	// strictTaskTokenSettledEarlier 表示 hold 此前已按实际消费结算过（提交结果未知时按预扣结算）。
	strictTaskTokenSettledEarlier
	// strictTaskTokenAlreadyReturned 表示 hold 此前已由退款或孤儿回收退回、释放记录已过 7 天保留期，
	// 或本次释放 / 查询失败；这些情形一律不能再动子 Key 余额。
	strictTaskTokenAlreadyReturned
)

func strictTaskHoldID(task *model.Task) string {
	if task == nil {
		return ""
	}
	if holdID := task.PrivateData.PublicTaskID; holdID != "" {
		return holdID
	}
	if task.TaskID != "" {
		return task.TaskID
	}
	return task.PrivateData.SubmitRequestId
}

// settleStrictTaskTokenQuota 把受限子 Key 的在途预占在任务终态释放，并在同一事务里留下实际消费。
// 是否受限只看任务提交时的快照（TaskPrivateData.StrictQuotaCap），终态不回读令牌行：
// 回读一旦失败，受限任务就会被当成普通任务叠加增量，与 hold 的释放一起变成双退。
// 非受限 Key 返回 strictTaskTokenNotHeld，调用方照旧走 taskAdjustTokenQuota。
func settleStrictTaskTokenQuota(task *model.Task, actualQuota int) strictTaskTokenOutcome {
	if task == nil || !task.PrivateData.StrictQuotaCap {
		return strictTaskTokenNotHeld
	}
	holdID := strictTaskHoldID(task)
	if holdID == "" {
		return strictTaskTokenNotHeld
	}
	holdQuota, credited, released, err := model.SettleTokenQuotaHold(holdID, actualQuota, model.TokenQuotaHoldReleasedBySettle)
	if err != nil {
		// hold 仍在途：留给扫表或重试释放，这里绝不改用增量扣减，否则两处都会动余额。
		logger.LogError(nil, fmt.Sprintf("failed to settle strict token quota hold task=%s holdId=%s: %s", task.TaskID, holdID, err.Error()))
		return strictTaskTokenAlreadyReturned
	}
	if !released {
		// 终态兜底会再调一次：此前已按实际消费结算过是正常重放；此前已被退款或孤儿回收退回，
		// 则这一笔实际消费没有留在子 Key 上，需要能被排查到。
		releasedBy, found, readErr := model.TokenQuotaHoldReleaseReason(holdID)
		if readErr == nil && found && releasedBy != model.TokenQuotaHoldReleasedBySettle {
			logger.LogWarn(nil, fmt.Sprintf("strict token quota hold was already returned before task settlement task=%s holdId=%s releasedBy=%s",
				task.TaskID, holdID, releasedBy))
		}
		return strictTaskTokenAlreadyReturned
	}
	logger.LogInfo(nil, fmt.Sprintf("strict token quota hold settled task=%s holdId=%s hold=%d charged=%d refunded=%d",
		task.TaskID, holdID, holdQuota, holdQuota-credited, credited))
	return strictTaskTokenByHold
}

// refundStrictTaskTokenQuota 是失败 / 超时退款时的子 Key 侧处理。
// 快照为受限且 holdId 非空时，只有「此前按预扣结算过」才允许叠加一次增量退款；
// hold 已退回、释放记录已清理或查询失败都 fail-closed，绝不把「查不到 hold」当成普通 Key 再退一笔。
func refundStrictTaskTokenQuota(task *model.Task) strictTaskTokenOutcome {
	if task == nil || !task.PrivateData.StrictQuotaCap {
		return strictTaskTokenNotHeld
	}
	holdID := strictTaskHoldID(task)
	if holdID == "" {
		return strictTaskTokenNotHeld
	}
	_, _, released, err := model.SettleTokenQuotaHold(holdID, 0, model.TokenQuotaHoldReleasedByRefund)
	if err != nil {
		logger.LogError(nil, fmt.Sprintf("failed to refund strict token quota hold task=%s holdId=%s: %s", task.TaskID, holdID, err.Error()))
		return strictTaskTokenAlreadyReturned
	}
	if released {
		return strictTaskTokenByHold
	}
	releasedBy, found, err := model.TokenQuotaHoldReleaseReason(holdID)
	if err != nil {
		logger.LogError(nil, fmt.Sprintf("failed to read strict token quota hold task=%s holdId=%s: %s", task.TaskID, holdID, err.Error()))
		return strictTaskTokenAlreadyReturned
	}
	if found && releasedBy == model.TokenQuotaHoldReleasedBySettle {
		return strictTaskTokenSettledEarlier
	}
	if !found {
		// 释放记录在 7 天保留期后被清理：子 Key 已由退款 / 孤儿回收退回过，不能再按普通 Key 增发。
		logger.LogWarn(nil, fmt.Sprintf("strict token quota hold release record is gone before task refund task=%s holdId=%s",
			task.TaskID, holdID))
	}
	return strictTaskTokenAlreadyReturned
}

// SettleStrictQuotaHoldForUnknownSubmit 在提交结果未知、资金侧保留预扣等人工核对时，
// 让受限子 Key 的 hold 按同一笔预扣结算，两侧口径一致；之后人工决定退款时再一并退回。
func SettleStrictQuotaHoldForUnknownSubmit(relayInfo *relaycommon.RelayInfo) {
	if relayInfo == nil || !relayInfo.TokenStrictQuotaCap || relayInfo.StrictQuotaHoldID == "" || relayInfo.Billing == nil {
		return
	}
	preConsumed := relayInfo.Billing.GetPreConsumedQuota()
	_, _, released, err := model.SettleTokenQuotaHold(relayInfo.StrictQuotaHoldID, preConsumed, model.TokenQuotaHoldReleasedBySettle)
	if err != nil {
		logger.LogError(nil, fmt.Sprintf("failed to settle strict token quota hold for unknown submit holdId=%s: %s", relayInfo.StrictQuotaHoldID, err.Error()))
		return
	}
	if !released {
		logger.LogWarn(nil, fmt.Sprintf("strict token quota hold is no longer active at unknown submit holdId=%s", relayInfo.StrictQuotaHoldID))
	}
}
