package convert

import (
	"strings"
	"testing"
)

// 本文件钉住「显式终态优先于工具兜底」。
//
// 上游因长度截断 / 内容过滤结束时，响应里可能仍有工具块（参数可能只有半截）。此时三线出口
// 必须报截断 / 过滤，不得报 tool_use / tool_calls / completed——客户端按 stop_reason 决定
// 是否执行工具，报成功就会拿半截参数去执行。兜底本身不变：正常收尾（end_turn）但响应里确有
// 工具块时，仍报 tool_use / tool_calls（见 stop_reason_tooluse_test.go）。
//
// 另一面：半截 JSON 参数不得被渲染成合法的空工具（`input:{}` 看起来像一次成功的无参调用），
// 而合法的空参数（`{}` / 缺省）必须照旧可用。

func TestStopReasonExplicitBeatsToolFallback(t *testing.T) {
	cases := []struct {
		name       string
		reason     StopReason
		anthropic  string
		chat       string
		status     string
		incomplete string
	}{
		{
			name: "max_tokens", reason: StopMaxTokens,
			anthropic: "max_tokens", chat: "length",
			status: "incomplete", incomplete: "max_output_tokens",
		},
		{
			name: "content_filter", reason: StopContentFilte,
			anthropic: "refusal", chat: "content_filter",
			status: "incomplete", incomplete: "content_filter",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := stopReasonToAnthropic(testCase.reason, true); got != testCase.anthropic {
				t.Fatalf("anthropic stop_reason 应为 %q，实际 %q", testCase.anthropic, got)
			}
			if got := stopReasonToOpenAIChat(testCase.reason, true); got != testCase.chat {
				t.Fatalf("chat finish_reason 应为 %q，实际 %q", testCase.chat, got)
			}
			status := stopReasonToResponses(testCase.reason)
			if status.Status != testCase.status {
				t.Fatalf("responses status 应为 %q，实际 %q", testCase.status, status.Status)
			}
			reason := ""
			if status.IncompleteDetails != nil {
				reason, _ = status.IncompleteDetails.StringField("reason")
			}
			if reason != testCase.incomplete {
				t.Fatalf("incomplete_details.reason 应为 %q，实际 %q", testCase.incomplete, reason)
			}
		})
	}

	// 兜底保留：正常收尾但确有工具块。
	if got := stopReasonToAnthropic(StopEndTurn, true); got != "tool_use" {
		t.Fatalf("end_turn + 工具块应兜底为 tool_use，实际 %q", got)
	}
	if got := stopReasonToOpenAIChat(StopEndTurn, true); got != "tool_calls" {
		t.Fatalf("end_turn + 工具块应兜底为 tool_calls，实际 %q", got)
	}
	if status := stopReasonToResponses(StopEndTurn); status.Status != "completed" {
		t.Fatalf("end_turn 应为 completed，实际 %q", status.Status)
	}
}

// chatToolCallsResponse 造一个指定 finish_reason 与工具调用的 chat 上游响应；arguments 已是 JSON 字符串字面量。
func chatToolCallsResponse(finishReason string, calls ...[2]string) string {
	toolCalls := make([]string, 0, len(calls))
	for _, call := range calls {
		toolCalls = append(toolCalls, `{"id":"`+call[0]+`","type":"function","function":`+
			`{"name":"f","arguments":`+call[1]+`}}`)
	}
	return `{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":null,"tool_calls":[` + strings.Join(toolCalls, ",") + `]},` +
		`"finish_reason":"` + finishReason + `"}]}`
}

// chatResponseWithArgs 造一个 finish_reason=length 的 chat 上游响应；arguments 已是 JSON 字符串字面量。
func chatResponseWithArgs(arguments string) string {
	return chatToolCallsResponse("length", [2]string{"call_9", arguments})
}

func anthropicToolUseInputs(t *testing.T, body *Value) []*Value {
	t.Helper()
	inputs := []*Value{}
	for _, block := range body.ArrayField("content") {
		if kind, _ := block.StringField("type"); kind != "tool_use" {
			continue
		}
		inputs = append(inputs, block.ObjectField("input"))
	}
	return inputs
}

func TestAnthropicResponseAtLimitHalfArgsNotToolUse(t *testing.T) {
	ctx := ConvertCtx{ClientFormat: FormatClaude, TargetProto: ProtocolOpenAIChat}

	decoded, ok := DecodeResponse(ProtocolOpenAIChat, mustParsePayload(t, chatResponseWithArgs(jsonString(`{"city":"`))), ctx)
	if !ok {
		t.Fatal("chat 线无响应解码器")
	}
	encoded, ok := EncodeResponse(ProtocolAnthropicMessages, decoded.Value, ctx)
	if !ok {
		t.Fatal("anthropic 线无响应编码器")
	}

	if reason := anthropicStopReasonOf(t, encoded.Body.MarshalCompact()); reason != "max_tokens" {
		t.Fatalf("截断的工具调用应报 max_tokens，实际 %q：%s", reason, string(encoded.Body.MarshalCompact()))
	}
	if inputs := anthropicToolUseInputs(t, encoded.Body); len(inputs) != 0 {
		t.Fatalf("半截 JSON 不得渲染成合法空工具，实际 %d 个 tool_use：%s",
			len(inputs), string(encoded.Body.MarshalCompact()))
	}
	dropped := false
	for _, entry := range encoded.Loss.Entries {
		if entry.Capability == LossUnknownFieldTool && entry.Action == LossDropped {
			dropped = true
		}
	}
	if !dropped {
		t.Fatalf("丢弃半截工具调用必须记一条 tool 类丢弃损失：%+v", encoded.Loss.Entries)
	}

	// 合法空参不破：`{}` 与缺省（空串）都必须照旧渲染成 input:{}。
	for _, arguments := range []string{`{}`, ``, `{"city":"sf"}`} {
		decoded, ok := DecodeResponse(ProtocolOpenAIChat, mustParsePayload(t, chatResponseWithArgs(jsonString(arguments))), ctx)
		if !ok {
			t.Fatal("chat 线无响应解码器")
		}
		encoded, ok := EncodeResponse(ProtocolAnthropicMessages, decoded.Value, ctx)
		if !ok {
			t.Fatal("anthropic 线无响应编码器")
		}
		inputs := anthropicToolUseInputs(t, encoded.Body)
		if len(inputs) != 1 {
			t.Fatalf("合法参数 %q 应保留 tool_use，实际 %d 个：%s",
				arguments, len(inputs), string(encoded.Body.MarshalCompact()))
		}
		if inputs[0] == nil {
			t.Fatalf("合法参数 %q 的 tool_use 必须带 input 对象：%s", arguments, string(encoded.Body.MarshalCompact()))
		}
		if arguments == `{"city":"sf"}` {
			if city, _ := inputs[0].StringField("city"); city != "sf" {
				t.Fatalf("合法参数应原样解码，实际 %s", string(inputs[0].MarshalCompact()))
			}
		}
	}
}

// hasDroppedToolInputLoss 报告结果里是否记了一条「工具输入被丢弃」的损失。
func hasDroppedToolInputLoss(result EncodeResult) bool {
	for _, entry := range result.Loss.Entries {
		if entry.Capability == LossUnknownFieldTool && entry.Action == LossDropped {
			return true
		}
	}
	return false
}

// TestAnthropicResponseAtLimitToolCallsWithoutDeliverableTool 钉住：上游 finish_reason=tool_calls 但没有任何
// 可交付工具时，Anthropic 出口不得宣称 tool_use（StopToolUse 字面会绕过兜底）。
func TestAnthropicResponseAtLimitToolCallsWithoutDeliverableTool(t *testing.T) {
	ctx := ConvertCtx{ClientFormat: FormatClaude, TargetProto: ProtocolOpenAIChat}
	cases := []struct {
		name       string
		upstream   string
		wantReason string
		wantLoss   bool
	}{
		{
			name:       "half-args",
			upstream:   chatToolCallsResponse("tool_calls", [2]string{"call_9", jsonString(`{"city":"`)}),
			wantReason: "max_tokens",
			wantLoss:   true,
		},
		{
			name:       "no-tool-block",
			upstream:   chatToolCallsResponse("tool_calls"),
			wantReason: "max_tokens",
		},
		{
			name:       "content-filter-wins",
			upstream:   chatToolCallsResponse("content_filter", [2]string{"call_9", jsonString(`{"city":"`)}),
			wantReason: "refusal",
			wantLoss:   true,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			decoded, ok := DecodeResponse(ProtocolOpenAIChat, mustParsePayload(t, testCase.upstream), ctx)
			if !ok {
				t.Fatal("chat 线无响应解码器")
			}
			encoded, ok := EncodeResponse(ProtocolAnthropicMessages, decoded.Value, ctx)
			if !ok {
				t.Fatal("anthropic 线无响应编码器")
			}
			body := encoded.Body.MarshalCompact()
			if inputs := anthropicToolUseInputs(t, encoded.Body); len(inputs) != 0 {
				t.Fatalf("没有可交付工具时不得渲染 tool_use，实际 %d 个：%s", len(inputs), string(body))
			}
			if reason := anthropicStopReasonOf(t, body); reason != testCase.wantReason {
				t.Fatalf("stop_reason 应为 %q，实际 %q：%s", testCase.wantReason, reason, string(body))
			}
			if dropped := hasDroppedToolInputLoss(encoded); dropped != testCase.wantLoss {
				t.Fatalf("丢弃半截工具输入的记损应为 %v，实际 %v：%+v", testCase.wantLoss, dropped, encoded.Loss.Entries)
			}
		})
	}
}

// TestAnthropicResponseAtLimitToolCallsMixedArgsKeepsValidTool 钉住：坏参数只丢那一块，合法工具照旧交付并报 tool_use。
func TestAnthropicResponseAtLimitToolCallsMixedArgsKeepsValidTool(t *testing.T) {
	ctx := ConvertCtx{ClientFormat: FormatClaude, TargetProto: ProtocolOpenAIChat}
	decoded, ok := DecodeResponse(ProtocolOpenAIChat, mustParsePayload(t, chatToolCallsResponse("tool_calls",
		[2]string{"call_bad", jsonString(`{"city":"`)},
		[2]string{"call_ok", jsonString(`{"city":"sf"}`)})), ctx)
	if !ok {
		t.Fatal("chat 线无响应解码器")
	}
	encoded, ok := EncodeResponse(ProtocolAnthropicMessages, decoded.Value, ctx)
	if !ok {
		t.Fatal("anthropic 线无响应编码器")
	}
	body := encoded.Body.MarshalCompact()
	toolUses := 0
	for _, block := range encoded.Body.ArrayField("content") {
		if kind, _ := block.StringField("type"); kind != "tool_use" {
			continue
		}
		toolUses++
		if id, _ := block.StringField("id"); id != "call_ok" {
			t.Fatalf("应保留合法工具的 id=call_ok，实际 %q：%s", id, string(body))
		}
		if name, _ := block.StringField("name"); name != "f" {
			t.Fatalf("应保留合法工具的名字 f，实际 %q：%s", name, string(body))
		}
		input := block.ObjectField("input")
		if input == nil {
			t.Fatalf("合法工具必须带 input 对象：%s", string(body))
		}
		if city, _ := input.StringField("city"); city != "sf" {
			t.Fatalf("合法工具参数应原样保留，实际 %s", string(input.MarshalCompact()))
		}
	}
	if toolUses != 1 {
		t.Fatalf("应恰好交付 1 个合法 tool_use，实际 %d 个：%s", toolUses, string(body))
	}
	if reason := anthropicStopReasonOf(t, body); reason != "tool_use" {
		t.Fatalf("仍有合法工具时应报 tool_use，实际 %q：%s", reason, string(body))
	}
	if !hasDroppedToolInputLoss(encoded) {
		t.Fatalf("丢弃半截工具调用必须记一条 tool 类丢弃损失：%+v", encoded.Loss.Entries)
	}
}

func TestResponsesResponseAtLimitWithToolCallNotCompleted(t *testing.T) {
	ctx := ConvertCtx{ClientFormat: FormatResponse, TargetProto: ProtocolOpenAIChat}
	decoded, ok := DecodeResponse(ProtocolOpenAIChat, mustParsePayload(t, chatResponseWithArgs(jsonString(`{"city":"`))), ctx)
	if !ok {
		t.Fatal("chat 线无响应解码器")
	}
	encoded, ok := EncodeResponse(ProtocolOpenAIResponses, decoded.Value, ctx)
	if !ok {
		t.Fatal("responses 线无响应编码器")
	}
	body := encoded.Body
	if status, _ := body.StringField("status"); status != "incomplete" {
		t.Fatalf("截断的工具调用应报 incomplete，实际 %q：%s", status, string(body.MarshalCompact()))
	}
	details := body.ObjectField("incomplete_details")
	if details == nil {
		t.Fatalf("incomplete 必须带 incomplete_details：%s", string(body.MarshalCompact()))
	}
	if reason, _ := details.StringField("reason"); reason != "max_output_tokens" {
		t.Fatalf("incomplete_details.reason 应为 max_output_tokens，实际 %q", reason)
	}
}

func responsesStreamFinal(t *testing.T, out string) (string, *Value) {
	t.Helper()
	frames := parseOutFrames(t, out)
	for index := len(frames) - 1; index >= 0; index-- {
		event := frames[index].frame.Event
		if event == "response.completed" || event == "response.incomplete" || event == "response.failed" {
			return event, frames[index].data.ObjectField("response")
		}
	}
	t.Fatalf("响应流缺终止事件：%s", out)
	return "", nil
}

func TestStopReasonAtLimitStreamWithToolCall(t *testing.T) {
	input := sseFrame("", `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":null}}]}`) +
		sseFrame("", `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"f","arguments":"{\"city\":"}}]}}]}`) +
		sseFrame("", `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`) +
		"data: [DONE]\n\n"

	out := runCrossScene(t, ProtocolOpenAIChat, ProtocolAnthropicMessages, input, 0, false)
	if reason := streamAnthropicStopReasonOf(t, out); reason != "max_tokens" {
		t.Fatalf("流式截断的工具调用应报 max_tokens，实际 %q\n%s", reason, out)
	}

	out = runCrossScene(t, ProtocolOpenAIChat, ProtocolOpenAIResponses, input, 0, false)
	event, response := responsesStreamFinal(t, out)
	if event != "response.incomplete" {
		t.Fatalf("流式截断应出 response.incomplete，实际 %q\n%s", event, out)
	}
	if status, _ := response.StringField("status"); status != "incomplete" {
		t.Fatalf("status 应为 incomplete，实际 %q\n%s", status, out)
	}
	details := response.ObjectField("incomplete_details")
	if details == nil {
		t.Fatalf("incomplete 必须带 incomplete_details：%s", out)
	}
	if reason, _ := details.StringField("reason"); reason != "max_output_tokens" {
		t.Fatalf("incomplete_details.reason 应为 max_output_tokens，实际 %q\n%s", reason, out)
	}
}
