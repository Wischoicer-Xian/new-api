package service

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/samber/lo"
)

// ResponsesUsageAccumulator owns the accounting facts for one Responses stream.
// HTTP SSE and WebSocket transports feed the same events into it, then settle
// Finish's usage through the normal text billing path, including interrupted
// streams. Observe and Finish must be called by the same stream owner.
type ResponsesUsageAccumulator struct {
	info         *relaycommon.RelayInfo
	usage        *dto.Usage
	outputText   strings.Builder
	buffered     *bufferedResponseDeltas
	tools        responsesToolUsage
	started      bool
	finished     bool
	terminalZero bool
	// 即时账户的阶段输入和缓存明细只用于补充终态计量或已收到的输出。
	stagedInput *dto.Usage
	// OutputEstimated distinguishes a local stream count from a reported
	// snapshot when the terminal response omitted usage.
	OutputEstimated bool
}

func NewResponsesUsageAccumulator(info *relaycommon.RelayInfo) *ResponsesUsageAccumulator {
	return &ResponsesUsageAccumulator{info: info, usage: &dto.Usage{}}
}

// Buffered streams can supply answer text only in output_item.done. Keep the
// other generated deltas separate so replacing the answer never loses them.
type bufferedResponseDeltas struct {
	reasoning strings.Builder
	other     strings.Builder
}

func NewBufferedResponsesUsageAccumulator(info *relaycommon.RelayInfo) *ResponsesUsageAccumulator {
	a := NewResponsesUsageAccumulator(info)
	a.buffered = &bufferedResponseDeltas{}
	return a
}

// Decode 先记录原始 Responses 事件再交给转换器。WebSocket 已解析外层信封，
// 直接调用同一个 Observe，不能根据转换器补出的 completed 事件结算。
func (a *ResponsesUsageAccumulator) Decode(data string) (*dto.ResponsesStreamResponse, error) {
	var event dto.ResponsesStreamResponse
	if err := common.UnmarshalJsonStr(data, &event); err != nil {
		return nil, err
	}
	a.Observe(&event, common.StringToByteSlice(data))
	return &event, nil
}

// ObserveResponsesJSON 在下游转换前记录原生用量、工具调用和输出。
// 后台请求可以在 queued 或 in_progress 阶段返回空的 output。
func ObserveResponsesJSON(info *relaycommon.RelayInfo, response *dto.OpenAIResponsesResponse, raw []byte) {
	info.ObserveResponseModel(response.Model)
	status := response.StatusString()
	info.Generation.JSONUnfinished = status == "" || status == "failed" || status == "incomplete"
	info.Generation.HasOutput = UsageHasOutputTokens(response.Usage) || responsesHaveOutputItems(response, raw, "output.")
	if responsesRejected(response) {
		info.PerformanceBusinessRejection = true
	}
	// 即时原单只接受最终结果。排队和处理中返回的快照可能还会变化。
	direct := operationSession(info) != nil
	if direct && (status == "queued" || status == "in_progress") {
		info.Generation.Usage = nil
		return
	}
	info.Generation.Usage = &dto.Usage{}
	ApplyResponsesUsage(info.Generation.Usage, response.Usage)
	if response.Usage != nil {
		observeOpenAIUsageFields(&info.Generation.OpenAIFields, info.Generation.Usage, ojson.GetBytes(raw, "usage"))
		EstimateForwardedOutput(info, info.Generation.Usage, func() string {
			return relayconvert.ExtractOutputTextFromResponses(response)
		})
	}
	if direct && !hasUsageCounts(info.Generation.Usage) &&
		(status != "completed" || !reportedZeroUsage(ojson.GetBytes(raw, "usage"))) {
		info.Generation.Usage = nil
	}
	var tools responsesToolUsage
	tools.observeTerminal(info, response, raw)
}

// Responses 的 output_item.done 和末帧 output 是同一批调用的两种表示。
// 只保存调用身份，不保留参数、搜索结果或图片内容。JSON 也走同一套计数。
type responsesToolUsage struct {
	images    relaycommon.ImageGenerationCallCounter
	byID      map[string]*responsesCall
	byIndex   map[int]*responsesCall
	counts    map[string]*responsesCallCount
	committed bool
}

func (t *responsesToolUsage) observeItem(info *relaycommon.RelayInfo, item *dto.ResponsesOutput, index *int, terminal bool) {
	if item == nil || t.committed {
		return
	}
	switch item.Type {
	case dto.ResponsesOutputTypeImageGenerationCall:
		t.images.Observe(item, index)
		return
	case dto.BuildInCallWebSearchCall:
		if !info.ShouldCountResponsesWebSearch(item) {
			return
		}
	case dto.BuildInCallFunctionCall, dto.BuildInCallToolUse:
		if item.Name == "" {
			return
		}
		fallthrough
	case dto.BuildInCallFileSearchCall:
		if item.Status != "" && item.Status != "completed" {
			return
		}
	default:
		return
	}

	call := t.identify(item, index)
	if terminal && call.terminal || !terminal && call.done {
		return // 同一批事件内重放
	}
	if t.counts == nil {
		t.counts = make(map[string]*responsesCallCount)
	}
	key := item.Type + "\x00" + item.Name
	count := t.counts[key]
	if count == nil {
		count = &responsesCallCount{}
		t.counts[key] = count
	}
	// done 和末帧各自能证明一批调用。缺 ID 时两边按同名次数配对；
	// 不同的明确 ID 即使出现在相同序号也不能合并（末帧可能省略前面的项）。
	before := max(count.done, count.terminal, count.identified)
	if !call.identified && (call.id != "" || call.callID != "") {
		call.identified = true
		count.identified++
	}
	if terminal {
		call.terminal = true
		count.terminal++
	} else {
		call.done = true
		count.done++
	}
	if max(count.done, count.terminal, count.identified) > before {
		info.CountBillableToolCall(item.Type, item.Name)
	}
}

type responsesCallCount struct {
	done, terminal, identified int
}

type responsesCall struct {
	id, callID, kind, name     string
	done, terminal, identified bool
}

// identify 只关联身份。added 帧通常同时携带 id 和 call_id，后续帧可能各用其一。
func (t *responsesToolUsage) identify(item *dto.ResponsesOutput, index *int) *responsesCall {
	if t.byID == nil {
		t.byID = make(map[string]*responsesCall)
		t.byIndex = make(map[int]*responsesCall)
	}
	call := t.byID["id:"+item.ID]
	if call == nil {
		call = t.byID["call:"+item.CallId]
	}
	positioned := index != nil && *index >= 0
	if call == nil && positioned {
		if prev := t.byIndex[*index]; prev != nil && !prev.terminal && prev.kind == item.Type && prev.name == item.Name &&
			(prev.id == "" || item.ID == "" || prev.id == item.ID) &&
			(prev.callID == "" || item.CallId == "" || prev.callID == item.CallId) {
			call = prev
		}
	}
	if call == nil {
		call = &responsesCall{kind: item.Type, name: item.Name}
	}
	if item.ID != "" {
		call.id = item.ID
		t.byID["id:"+item.ID] = call
	}
	if item.CallId != "" {
		call.callID = item.CallId
		t.byID["call:"+item.CallId] = call
	}
	if positioned {
		t.byIndex[*index] = call
	}
	return call
}

func (t *responsesToolUsage) observeTerminal(info *relaycommon.RelayInfo, response *dto.OpenAIResponsesResponse, raw []byte) {
	if response != nil && !t.committed {
		for i := range response.Output {
			t.observeItem(info, &response.Output[i], &i, true)
		}
	}
	// Vendor counts (including an explicit zero) override all item evidence.
	info.ApplyVendorToolUsage(raw)
	if !t.committed {
		t.images.Commit(info)
		t.committed = true
	}
}

func responsesRejected(response *dto.OpenAIResponsesResponse) bool {
	if response == nil || response.IncompleteDetails == nil {
		return false
	}
	switch response.IncompleteDetails.Reason {
	case "content_filter", "safety", "content_policy_violation":
		return true
	}
	return false
}

func responsesEventHasOutput(event *dto.ResponsesStreamResponse, raw []byte) bool {
	if event.Delta != "" || lo.FromPtr(event.Text) != "" || lo.FromPtr(event.Arguments) != "" || lo.FromPtr(event.Input) != "" {
		return true
	}
	if event.Type == "response.image_generation_call.partial_image" || event.Type == "response.refusal.done" ||
		event.Part != nil && event.Part.Text != "" {
		return true
	}
	if item := event.Item; item != nil && (responsesItemHasOutput(item) ||
		item.Type == "reasoning" && ojson.GetBytes(raw, "item.encrypted_content").Str != "") {
		return true
	}
	return responsesHaveOutputItems(event.Response, raw, "response.output.")
}

func responsesHaveOutputItems(response *dto.OpenAIResponsesResponse, raw []byte, path string) bool {
	if response == nil {
		return false
	}
	for i := range response.Output {
		item := &response.Output[i]
		// The converter DTO omits opaque reasoning. Inspect its presence
		// on the wire without storing it or copying it into another format.
		if responsesItemHasOutput(item) || item.Type == "reasoning" &&
			ojson.GetBytes(raw, path+strconv.Itoa(i)+".encrypted_content").Str != "" {
			return true
		}
	}
	return false
}

// Message and reasoning items may start as empty placeholders. A tool call
// already carries output before the first argument delta arrives.
func responsesItemHasOutput(item *dto.ResponsesOutput) bool {
	switch item.Type {
	case "message", "reasoning":
		for _, part := range item.Content {
			if part.Text != "" || part.Type == "refusal" || len(part.Annotations) > 0 {
				return true
			}
		}
		for _, part := range item.Summary {
			if part.Text != "" {
				return true
			}
		}
		return false
	case dto.ResponsesOutputTypeImageGenerationCall:
		return item.Result != ""
	case dto.BuildInCallWebSearchCall, dto.BuildInCallFileSearchCall:
		// 仅声明搜索正在准备，尚未执行且没有实际输出。
		return item.Status == "completed" || ojson.GetBytes(item.Action, "type").Str != "" ||
			ojson.GetBytes(item.Queries, "0").Exists() || ojson.GetBytes(item.Results, "0").Exists()
	default:
		return item.Type != ""
	}
}

func (a *ResponsesUsageAccumulator) observeUsage(event *dto.ResponsesStreamResponse, raw []byte) {
	src := event.Response.Usage
	if src == nil {
		return
	}
	rawUsage := ojson.GetBytes(raw, "response.usage")
	if operationSession(a.info) != nil {
		status := event.Response.StatusString()
		if !event.IsTerminal() || status == "queued" || status == "in_progress" {
			// 阶段快照可能被后续计数修正。只保留输入及缓存明细，输出须由正文或终态证明。
			if a.stagedInput == nil {
				a.stagedInput = &dto.Usage{}
			}
			ApplyResponsesUsage(a.stagedInput, &dto.Usage{InputTokens: src.InputTokens,
				InputTokensDetails: src.InputTokensDetails, PromptCacheHitTokens: src.PromptCacheHitTokens})
			observeOpenAIUsageFields(&a.info.Generation.OpenAIFields, a.stagedInput, rawUsage)
			return
		}
		if event.Type == "response.completed" || event.Type == "response.done" {
			a.terminalZero = (status == "" || status == "completed") && reportedZeroUsage(rawUsage)
		}
		if a.stagedInput != nil {
			// 保留原生终态的独立计数。仅修正缓存的末帧也要覆盖阶段快照，
			// 否则后续用实际输出补计时会再次套用早期的缓存折扣。
			if v := reportedCacheRead(rawUsage); v.Exists() && v.Num == 0 {
				clearCacheRead(a.stagedInput)
			}
			if src.InputTokens > 0 || src.OutputTokens > 0 || src.BillingUsage != nil && dto.HasOpenAIUsageTokens(src.BillingUsage.OpenAIUsage) {
				dto.MergeUsageNonZero(a.usage, a.stagedInput)
				a.stagedInput = nil
			}
		}
	}
	a.info.Generation.HasOutput = a.info.Generation.HasOutput || UsageHasOutputTokens(src)
	ApplyResponsesUsage(a.usage, src)
	observeOpenAIUsageFields(&a.info.Generation.OpenAIFields, a.usage, rawUsage)
}

// Observe feeds one decoded stream event. raw is the same event's wire bytes;
// the vendor tool-usage reader runs on it once, at the terminal event.
func (a *ResponsesUsageAccumulator) Observe(event *dto.ResponsesStreamResponse, raw []byte) {
	if a == nil || event == nil || a.finished {
		return
	}
	if event.Response != nil {
		a.info.ObserveResponseModel(event.Response.Model)
		a.observeUsage(event, raw)
	}
	a.started = true
	ObserveResponsesOutcome(a.info, event)
	a.info.Generation.HasOutput = a.info.Generation.HasOutput || responsesEventHasOutput(event, raw)
	if responsesRejected(event.Response) {
		a.info.PerformanceBusinessRejection = true
	}
	if event.IsTerminal() {
		if event.Response != nil && a.outputText.Len() == 0 && (a.buffered == nil || event.IsFailure() && a.buffered.reasoning.Len() == 0) {
			// Some upstreams carry the output only on the terminal event.
			a.outputText.WriteString(relayconvert.ExtractOutputTextFromResponses(event.Response))
		}
		a.tools.observeTerminal(a.info, event.Response, raw)
		return
	}
	switch event.Type {
	case "response.output_text.delta":
		a.outputText.WriteString(event.Delta)
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if a.buffered != nil {
			a.buffered.reasoning.WriteString(event.Delta)
		} else {
			a.outputText.WriteString(event.Delta)
		}
	case "response.function_call_arguments.delta", "response.refusal.delta":
		if a.buffered != nil {
			a.buffered.other.WriteString(event.Delta)
		} else {
			a.outputText.WriteString(event.Delta)
		}
	case dto.ResponsesOutputTypeItemAdded, dto.ResponsesOutputTypeItemDone:
		item := event.Item
		if item != nil && item.ID == "" && event.ItemID != "" {
			withID := *item
			withID.ID = event.ItemID
			item = &withID
		}
		if event.Type == dto.ResponsesOutputTypeItemDone {
			a.tools.observeItem(a.info, item, event.OutputIndex, false)
		} else if item != nil && item.ID != "" && item.CallId != "" {
			a.tools.identify(item, event.OutputIndex)
		}
	}
}

// Finish 为断流等缺少输出计数的情况补算已收到的内容。估算只用于计费，不改写上游事件。
func (a *ResponsesUsageAccumulator) Finish() *dto.Usage {
	return a.FinishBuffered(nil)
}

// FinishBuffered uses the assembled output only for a missing-usage estimate.
// A message can arrive solely in output_item.done, or in both deltas and done.
// Keep raw counters and tool accounting independent of the converted response.
func (a *ResponsesUsageAccumulator) FinishBuffered(buffered *dto.OpenAIResponsesResponse) *dto.Usage {
	if a.finished {
		return a.usage
	}
	a.finished = true
	// A final image item can already have reached the client before the stream
	// disconnects, so completed tool usage is retained even without a terminal.
	if !a.tools.committed {
		a.tools.images.Commit(a.info)
	}
	if a.usage.CompletionTokens == 0 {
		output := a.outputText.String()
		if d := a.buffered; d != nil {
			if answer := relayconvert.ExtractAssistantTextFromResponses(buffered); answer != "" {
				output = answer
			}
			if output == "" && d.reasoning.Len() == 0 {
				output = relayconvert.ExtractReasoningTextFromResponses(buffered)
			}
			output = d.reasoning.String() + output + d.other.String()
		}
		if output != "" {
			a.usage.CompletionTokens = tokenkit.Count(a.info.GetUpstreamModelName(), output)
			a.OutputEstimated = true
			if native, ok := usageFromBillingUsage(a.usage); ok {
				a.usage.BillingUsage = native.BillingUsage
			}
		}
	}
	// 其他账户沿用收到事件后补算输入的规则。即时请求仅收到启动事件不能确认消费，
	// 明确的终态零用量也不能被输入估算覆盖。
	direct := operationSession(a.info) != nil
	billsPrompt := a.usage.CompletionTokens != 0 || (!direct && a.started && !a.info.StreamStatus.ResponseFailed())
	if a.usage.PromptTokens == 0 && billsPrompt {
		if a.stagedInput != nil && a.stagedInput.PromptTokens > 0 && !a.terminalZero {
			dto.MergeUsageNonZero(a.usage, a.stagedInput)
		} else {
			a.usage.PromptTokens = a.info.GetEstimatePromptTokens()
		}
	}
	a.usage.TotalTokens = a.usage.PromptTokens + a.usage.CompletionTokens
	a.info.Generation.Usage = a.usage
	if direct && !a.terminalZero && !hasUsageCounts(a.usage) {
		a.info.Generation.Usage = nil
	}
	return a.usage
}

// ObserveResponsesOutcome records the protocol outcome of one Responses event
// on the stream status for health classification. Only codes and types are
// kept; messages never leave the event.
func ObserveResponsesOutcome(info *relaycommon.RelayInfo, event *dto.ResponsesStreamResponse) {
	if info == nil || info.StreamStatus == nil || event == nil {
		return
	}
	if kind := event.FailureType(); kind != "" {
		if kind == dto.ResponsesEventCancelled {
			info.StreamStatus.MarkCancelled()
			return
		}
		code, errorType := event.Code, ""
		if event.Response != nil {
			if oaiErr := event.Response.GetOpenAIError(); oaiErr != nil {
				if oaiErr.Code != nil {
					code = fmt.Sprint(oaiErr.Code)
				}
				errorType = oaiErr.Type
			}
		}
		info.StreamStatus.MarkFailed(code, errorType, 0)
		return
	}
	responseStatus := event.Response.StatusString()
	switch {
	case event.Type == "response.incomplete" || responseStatus == "incomplete":
		reason := ""
		if event.Response != nil && event.Response.IncompleteDetails != nil {
			reason = event.Response.IncompleteDetails.Reason
		}
		info.StreamStatus.MarkIncomplete(reason)
	case event.Type == "response.completed" || event.Type == "response.done" || responseStatus == "completed":
		info.StreamStatus.MarkCompleted()
	}
}

func ApplyResponsesUsage(dst *dto.Usage, src *dto.Usage) {
	if dst == nil || src == nil {
		return
	}
	incoming := relayconvert.NormalizeResponsesUsage(src)
	if src.InputTokensDetails != nil {
		inputDetails := src.InputTokensDetails.Clone()
		incoming.InputTokensDetails = &inputDetails
	}
	if src.OutputTokensDetails != nil {
		incoming.CompletionTokenDetails = *src.OutputTokensDetails
	}
	incoming.PromptCacheHitTokens = src.PromptCacheHitTokens
	dto.MergeUsageNonZero(dst, incoming)
	outputDetails := dst.CompletionTokenDetails
	if outputDetails != (dto.OutputTokenDetails{}) {
		dst.OutputTokensDetails = &outputDetails
	}
}
