package service

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectUsageSettlement(t *testing.T) {
	const progress = `{"type":"response.in_progress","response":{"status":"in_progress","usage":{"input_tokens":5}}}`
	const cached = `{"type":"response.in_progress","response":{"usage":{"input_tokens":5,"input_tokens_details":{"cached_tokens":3}}}}`
	operation_setting.SetToolPriceForTest("direct_usage_tool", 3000/common.QuotaPerUnit)
	t.Cleanup(func() { operation_setting.DeleteToolPriceForTest("direct_usage_tool") })
	for _, tc := range []struct {
		name, body            string
		stream, waive, review bool
		charge                int
	}{
		{name: "处理中缺用量", body: `{"status":"in_progress","output":[]}`, review: true},
		{name: "处理中仅有阶段用量", body: `{"status":"in_progress","usage":{"input_tokens":5}}`, review: true},
		{name: "排队中不能免扣", body: `{"status":"queued","usage":{"total_tokens":0}}`, waive: true, review: true},
		{name: "已完成但缺用量", body: `{"status":"completed","output":[]}`, review: true},
		{name: "空对象不能证明零用量", body: `{"status":"completed","usage":{}}`, review: true},
		{name: "空内层快照", body: `{"status":"completed","usage":{"billing_usage":{}}}`, review: true},
		{name: "已完成且明确为零", body: `{"status":"completed","usage":{"input_tokens":0,"output_tokens":0}}`},
		{name: "按实际输入结算", body: `{"status":"completed","usage":{"input_tokens":7,"output_tokens":0}}`, charge: 7},
		{name: "明确免扣", body: `{"status":"failed","output":[]}`, waive: true},
		{name: "仅收到启动事件", stream: true, body: `{"type":"response.in_progress","response":{"status":"in_progress"}}`, review: true},
		{name: "处理中仅有输入快照后断流", stream: true, body: progress, review: true},
		{name: "阶段输出计数不证明已发内容", stream: true, body: `{"type":"response.created","response":{"usage":{"input_tokens":5,"output_tokens":2}}}`, review: true},
		{name: "阶段快照后完成但未报告用量", stream: true, body: progress + "\n" + `{"type":"response.completed","response":{"status":"completed"}}`, review: true},
		{name: "终态更新输入计数", stream: true, body: progress + "\n" + `{"type":"response.done","response":{"status":"completed","usage":{"input_tokens":7,"output_tokens":0}}}`, charge: 7},
		{name: "终态只报输出时沿用输入和缓存", stream: true, body: cached + "\n" + `{"type":"response.completed","response":{"usage":{"output_tokens":2}}}`, charge: 4},
		{name: "原生终态仅有输出", stream: true, body: progress + "\n" + `{"type":"response.completed","response":{"usage":{"billing_usage":{"source":"oai_responses","openai_usage":{"output_tokens":2}}}}}`, charge: 7},
		{name: "原生终态仅有输出并撤销早期缓存", stream: true, body: cached + "\n" + `{"type":"response.completed","response":{"usage":{"billing_usage":{"source":"oai_responses","openai_usage":{"output_tokens":2,"input_tokens_details":{"cached_tokens":0}}}}}}`, charge: 7},
		{name: "文本后终态只撤销早期缓存", stream: true, body: cached + "\n" + `{"type":"response.output_text.delta","delta":"hello"}` + "\n" + `{"type":"response.completed","response":{"usage":{"input_tokens_details":{"cached_tokens":0}}}}`, charge: 6},
		{name: "仅修正缓存不证明实际消费", stream: true, body: cached + "\n" + `{"type":"response.completed","response":{"usage":{"input_tokens_details":{"cached_tokens":0}}}}`, review: true},
		{name: "终态只报输出并清零缓存", stream: true, body: cached + "\n" + `{"type":"response.completed","response":{"usage":{"output_tokens":2,"input_tokens_details":{"cached_tokens":0}}}}`, charge: 7},
		{name: "终态明确零覆盖阶段快照", stream: true, body: progress + "\n" + `{"type":"response.completed","response":{"usage":{"input_tokens":0,"output_tokens":0}}}`},
		{name: "已有文本后断流", stream: true, body: progress + "\n" + `{"type":"response.output_text.delta","delta":"hello"}`, charge: 6},
		{name: "工具已完成后断流", stream: true, body: progress + "\n" + `{"type":"response.output_item.done","item":{"type":"function_call","name":"direct_usage_tool","status":"completed"}}`, charge: 3},
		{name: "阶段快照后明确免扣", stream: true, body: progress + "\n" + `{"type":"response.failed","response":{"status":"failed"}}`, waive: true},
		{name: "流式完成但未报告用量", stream: true, body: `{"type":"response.completed","response":{"status":"completed"}}`, review: true},
		{name: "流式终态明确为零", stream: true, body: `{"type":"response.completed","response":{"status":"completed","usage":{"total_tokens":0}}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19401)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"fixture","input":"test"}`))
			ctx.Request.Header.Set(directOperationHeader, strings.Repeat("a", 64))
			info.RelayFormat, info.RelayMode = types.RelayFormatOpenAIResponses, relayconstant.RelayModeResponses
			info.Request = &dto.OpenAIResponsesRequest{Model: info.OriginModelName}
			info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"}
			info.ChannelSetting.NoChargeEmptyFailure = tc.waive
			info.PriceData.CompletionRatio = 1
			info.PriceData.ModelRatio, info.PriceData.GroupRatioInfo.GroupRatio = 1, 1
			info.StartTime, info.IsStream = time.Now(), tc.stream
			info.SetEstimatePromptTokens(9)
			require.Nil(t, PreConsumeBilling(ctx, 20, info))
			require.NoError(t, MarkDirectSending(info))

			var usage *dto.Usage
			if tc.stream {
				info.StreamStatus = relaycommon.NewStreamStatus()
				info.StreamStatus.RequireTerminal()
				acc := NewResponsesUsageAccumulator(info)
				for frame := range strings.SplitSeq(tc.body, "\n") {
					_, err := acc.Decode(frame)
					require.NoError(t, err)
				}
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
				usage = acc.Finish()
			} else {
				var response dto.OpenAIResponsesResponse
				require.NoError(t, common.UnmarshalJsonStr(tc.body, &response))
				ObserveResponsesJSON(info, &response, []byte(tc.body))
				usage = info.Generation.Usage
			}
			PostTextConsumeQuota(ctx, info, usage, nil)
			receipt := operationReceiptFor(t, info)
			if tc.review {
				require.Equal(t, ReceiptStateManualReview, receipt.State)
				assert.True(t, receipt.NeedsReview)
				assert.False(t, receipt.Final)
				assert.False(t, receipt.Authoritative)
				assert.Nil(t, receipt.NetChargedQuota)
				// 迟到的结算或清理不能解冻已交给人工核实的预扣。
				require.NoError(t, info.Billing.Settle(0))
				info.Billing.Refund(ctx)
				assert.True(t, operationReceiptFor(t, info).NeedsReview)
				assert.Equal(t, 80, getUserQuota(t, info.UserId))
				assert.Equal(t, 80, getTokenRemainQuota(t, info.TokenId))
				var count int64
				require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("request_id = ? AND type = ?", info.RequestId, model.LogTypeConsume).Count(&count).Error)
				assert.Zero(t, count)
				return
			}
			require.True(t, receipt.Final && receipt.Authoritative)
			require.NotNil(t, receipt.NetChargedQuota)
			assert.Equal(t, tc.charge, *receipt.NetChargedQuota)
			assert.Equal(t, 100-tc.charge, getUserQuota(t, info.UserId))
			assert.Equal(t, 100-tc.charge, getTokenRemainQuota(t, info.TokenId))
		})
	}
}

func TestDirectUsageChatFallback(t *testing.T) {
	for _, tc := range []struct {
		name, raw          string
		unfinished, review bool
		charge             int
	}{
		{name: "空响应只有本地输入估算", unfinished: true, review: true},
		{name: "真正完成且明确零用量", raw: `{"prompt_tokens":0,"completion_tokens":0}`},
		{name: "上游报告仅输入", raw: `{"prompt_tokens":7}`, charge: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, info := operationFixture(t, 19402)
			info.ChannelMeta = &relaycommon.ChannelMeta{}
			info.PriceData.ModelRatio, info.PriceData.GroupRatioInfo.GroupRatio = 1, 1
			info.StartTime = time.Now()
			info.SetEstimatePromptTokens(9)
			require.Nil(t, PreConsumeBilling(ctx, 20, info))
			require.NoError(t, MarkDirectSending(info))
			var usage dto.Usage
			if tc.raw != "" {
				require.NoError(t, common.UnmarshalJsonStr(tc.raw, &usage))
			}
			ObserveChatUsage(info, &usage, ojson.Parse(tc.raw))
			info.Generation.JSONUnfinished = tc.unfinished
			// Chat 适配器在观察原始响应后，可能给下游补上本地估算值。
			if usage.PromptTokens == 0 {
				usage.PromptTokens = info.GetEstimatePromptTokens()
			}
			PostTextConsumeQuota(ctx, info, &usage, nil)
			receipt := operationReceiptFor(t, info)
			if tc.review {
				assert.True(t, receipt.NeedsReview)
				assert.Equal(t, 80, getUserQuota(t, info.UserId))
				return
			}
			require.True(t, receipt.Final && receipt.Authoritative)
			assert.Equal(t, 100-tc.charge, getUserQuota(t, info.UserId))
		})
	}
}

func TestDirectUsageKeepsInheritedBilling(t *testing.T) {
	setupAccountQuotaSettlement(t)
	common.BatchUpdateEnabled = false
	ctx := newBillingTestContext(t)
	info := seedAccountQuotaSettlement(t, 19403, 100, model.QuotaWriteInherit)
	info.ChannelMeta = &relaycommon.ChannelMeta{}
	info.RelayFormat, info.RelayMode = types.RelayFormatOpenAIResponses, relayconstant.RelayModeResponses
	info.PriceData.ModelRatio, info.PriceData.GroupRatioInfo.GroupRatio = 1, 1
	info.StartTime, info.ForcePreConsume = time.Now(), true
	info.SetEstimatePromptTokens(9)
	require.Nil(t, PreConsumeBilling(ctx, 20, info))
	require.Equal(t, 80, getUserQuota(t, info.UserId))
	const raw = `{"status":"in_progress","output":[]}`
	var response dto.OpenAIResponsesResponse
	require.NoError(t, common.UnmarshalJsonStr(raw, &response))
	ObserveResponsesJSON(info, &response, []byte(raw))
	PostTextConsumeQuota(ctx, info, info.Generation.Usage, nil)
	assert.Equal(t, 100, getUserQuota(t, info.UserId))
	assert.Equal(t, 100, getTokenRemainQuota(t, info.TokenId))

	// 普通账户保留累积阶段计数的规则。
	info = seedAccountQuotaSettlement(t, 19404, 100, model.QuotaWriteInherit)
	info.ChannelMeta = &relaycommon.ChannelMeta{}
	info.RelayFormat, info.RelayMode = types.RelayFormatOpenAIResponses, relayconstant.RelayModeResponses
	info.PriceData.ModelRatio, info.PriceData.GroupRatioInfo.GroupRatio = 1, 1
	info.StartTime, info.ForcePreConsume, info.IsStream = time.Now(), true, true
	require.Nil(t, PreConsumeBilling(ctx, 20, info))
	info.StreamStatus = relaycommon.NewStreamStatus()
	info.StreamStatus.RequireTerminal()
	acc := NewResponsesUsageAccumulator(info)
	_, err := acc.Decode(`{"type":"response.in_progress","response":{"status":"in_progress","usage":{"input_tokens":5}}}`)
	require.NoError(t, err)
	info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	PostTextConsumeQuota(ctx, info, acc.Finish(), nil)
	assert.Equal(t, 95, getUserQuota(t, info.UserId))
	assert.Equal(t, 95, getTokenRemainQuota(t, info.TokenId))
	var count int64
	require.NoError(t, model.DB.Model(&model.DirectOperation{}).Count(&count).Error)
	assert.Zero(t, count)
}
