package convert

import (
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
			status := stopReasonToResponses(testCase.reason, true)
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
	if status := stopReasonToResponses(StopEndTurn, true); status.Status != "completed" {
		t.Fatalf("end_turn 应为 completed，实际 %q", status.Status)
	}
}

// chatResponseWithArgs 造一个 finish_reason=length 的 chat 上游响应；arguments 已是 JSON 字符串字面量。
func chatResponseWithArgs(arguments string) string {
	return `{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,` +
		`"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_9","type":"function",` +
		`"function":{"name":"f","arguments":` + arguments + `}}]},"finish_reason":"length"}]}`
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
