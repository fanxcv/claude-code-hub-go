package convert

import (
	"testing"
)

// 本文件钉住 Anthropic 出口的 tool_result 形状。
//
// Chat / Responses 历史里同一轮的多个工具结果必须收进**一条** user 消息（Anthropic 要求
// tool_result 成组出现在 user 消息里），但每个结果各自成块：各自的 tool_use_id、内容、
// is_error 与媒体块。改前 mergeRenderableItems 把它们并成一块——第二个结果的 ID 与 is_error
// 被丢弃、内容被拼到第一个 ID 下，上游据此无法把结果对回工具调用。
//
// 相邻的普通 user 消息仍不得合并：合并会改变正文的消息边界与内容拼接结果（见
// request.openai-responses.string-content 语料钉住的「两条相邻 user 不得并成一条」）。

func toolResultBlockText(t *testing.T, block *Value) string {
	t.Helper()
	if kind, _ := block.StringField("type"); kind != "tool_result" {
		t.Fatalf("应为 tool_result 块，实际 %q：%s", kind, string(block.MarshalCompact()))
	}
	content := block.ArrayField("content")
	if len(content) != 1 {
		t.Fatalf("纯文本工具结果应只有一段内容，实际 %d 段：%s", len(content), string(block.MarshalCompact()))
	}
	if kind, _ := content[0].StringField("type"); kind != "text" {
		t.Fatalf("内容段应为 text，实际 %q：%s", kind, string(block.MarshalCompact()))
	}
	text, _ := content[0].StringField("text")
	return text
}

func assertPlainToolResult(t *testing.T, block *Value, wantID string, wantText string) {
	t.Helper()
	if got, _ := block.StringField("tool_use_id"); got != wantID {
		t.Fatalf("tool_use_id 应为 %q，实际 %q：%s", wantID, got, string(block.MarshalCompact()))
	}
	if got := toolResultBlockText(t, block); got != wantText {
		t.Fatalf("tool_use_id=%s 的内容应为 %q，实际 %q", wantID, wantText, got)
	}
	if _, present := block.Get("is_error"); present {
		t.Fatalf("无错误标记的结果不得写 is_error：%s", string(block.MarshalCompact()))
	}
}

func TestAnthropicToolResultsFromChatStaySeparate(t *testing.T) {
	ctx := ConvertCtx{ClientFormat: FormatOpenAI, TargetProto: ProtocolOpenAIChat, Model: "m"}
	body := `{"model":"m","messages":[` +
		`{"role":"user","content":"查两个"},` +
		`{"role":"assistant","content":null,"tool_calls":[` +
		`{"id":"call_a","type":"function","function":{"name":"weather","arguments":"{\"city\":\"sf\"}"}},` +
		`{"id":"call_b","type":"function","function":{"name":"clock","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"call_a","content":"AAA"},` +
		`{"role":"tool","tool_call_id":"call_b","content":"BBB"},` +
		`{"role":"user","content":"继续"}]}`

	decoded, ok := DecodeRequest(ProtocolOpenAIChat, mustParsePayload(t, body), ctx)
	if !ok {
		t.Fatal("chat 正文必须能解码")
	}
	encoded, ok := EncodeRequest(ProtocolAnthropicMessages, decoded.Value, ctx)
	if !ok {
		t.Fatal("anthropic 目标必须能编码")
	}

	messages := encoded.Body.ArrayField("messages")
	if len(messages) != 4 {
		t.Fatalf("应为 4 条消息（user / assistant / 一条含两个 tool_result 的 user / 后续 user），实际 %d：%s",
			len(messages), string(encoded.Body.MarshalCompact()))
	}
	results := messages[2].ArrayField("content")
	if len(results) != 2 {
		t.Fatalf("同一轮两个工具结果应各自成块（共 2 块），实际 %d 块：%s",
			len(results), string(encoded.Body.MarshalCompact()))
	}
	assertPlainToolResult(t, results[0], "call_a", "AAA")
	assertPlainToolResult(t, results[1], "call_b", "BBB")

	// 后续普通 user 消息必须自成一条，不得被并进 tool_result 那条。
	if role, _ := messages[3].StringField("role"); role != "user" {
		t.Fatalf("最后一条应为 user，实际 %q", role)
	}
	last := messages[3].ArrayField("content")
	if len(last) != 1 {
		t.Fatalf("后续 user 应保持独立一条（1 块），实际 %d 块：%s", len(last), string(encoded.Body.MarshalCompact()))
	}
	if text, _ := last[0].StringField("text"); text != "继续" {
		t.Fatalf("后续 user 正文应为 %q，实际 %q", "继续", text)
	}
}

func TestAnthropicToolResultsFromResponsesKeepMediaOwnership(t *testing.T) {
	const imageData = "iVBORw0KGgoAAAANSUhEUg=="
	ctx := ConvertCtx{ClientFormat: FormatResponse, TargetProto: ProtocolOpenAIResponses, Model: "m"}
	body := `{"model":"m","input":[` +
		`{"role":"user","content":[{"type":"input_text","text":"看两个"}]},` +
		`{"type":"function_call","call_id":"call_a","name":"shot","arguments":"{}"},` +
		`{"type":"function_call","call_id":"call_b","name":"clock","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_a","output":[` +
		`{"type":"input_text","text":"AAA"},` +
		`{"type":"input_image","image_url":"data:image/png;base64,` + imageData + `"}]},` +
		`{"type":"function_call_output","call_id":"call_b","output":"BBB"}],` +
		`"tools":[{"type":"function","name":"shot","parameters":{"type":"object"}},` +
		`{"type":"function","name":"clock","parameters":{"type":"object"}}]}`

	decoded, ok := DecodeRequest(ProtocolOpenAIResponses, mustParsePayload(t, body), ctx)
	if !ok {
		t.Fatal("responses 正文必须能解码")
	}
	encoded, ok := EncodeRequest(ProtocolAnthropicMessages, decoded.Value, ctx)
	if !ok {
		t.Fatal("anthropic 目标必须能编码")
	}

	messages := encoded.Body.ArrayField("messages")
	if len(messages) != 3 {
		t.Fatalf("应为 3 条消息（user / assistant / 一条含两个 tool_result 的 user），实际 %d：%s",
			len(messages), string(encoded.Body.MarshalCompact()))
	}
	results := messages[2].ArrayField("content")
	if len(results) != 2 {
		t.Fatalf("同一轮两个工具结果应各自成块（共 2 块），实际 %d 块：%s",
			len(results), string(encoded.Body.MarshalCompact()))
	}

	// 第一个结果：文本 + 图，图必须留在它自己的 tool_result 里。
	if got, _ := results[0].StringField("tool_use_id"); got != "call_a" {
		t.Fatalf("第一块 tool_use_id 应为 call_a，实际 %q：%s", got, string(encoded.Body.MarshalCompact()))
	}
	first := results[0].ArrayField("content")
	if len(first) != 2 {
		t.Fatalf("call_a 的结果应含文本与图两段，实际 %d 段：%s", len(first), string(encoded.Body.MarshalCompact()))
	}
	if kind, _ := first[0].StringField("type"); kind != "text" {
		t.Fatalf("call_a 第一段应为 text，实际 %q", kind)
	}
	if text, _ := first[0].StringField("text"); text != "AAA" {
		t.Fatalf("call_a 文本应为 AAA，实际 %q", text)
	}
	if kind, _ := first[1].StringField("type"); kind != "image" {
		t.Fatalf("call_a 第二段应为 image，实际 %q：%s", kind, string(results[0].MarshalCompact()))
	}
	source := first[1].ObjectField("source")
	if source == nil {
		t.Fatalf("图必须带 source：%s", string(results[0].MarshalCompact()))
	}
	if data, _ := source.StringField("data"); data != imageData {
		t.Fatalf("图像字节应留在 call_a 名下，实际 %q", data)
	}

	// 第二个结果只有文本，不得被并进第一个（更不得继承那张图）。
	assertPlainToolResult(t, results[1], "call_b", "BBB")
}

func TestAnthropicToolResultsKeepPerResultError(t *testing.T) {
	request := &Request{
		Model: "m",
		Items: []Item{
			{Kind: ItemMessage, Role: "user", Blocks: []Block{textBlock("跑两个")}},
			{Kind: ItemToolResult, ToolCallID: "call_a", IsError: true, Blocks: []Block{textBlock("AAA")}},
			{Kind: ItemToolResult, ToolCallID: "call_b", Blocks: []Block{textBlock("BBB")}},
		},
	}
	ctx := ConvertCtx{ClientFormat: FormatClaude, TargetProto: ProtocolAnthropicMessages, Model: "m"}
	encoded, ok := EncodeRequest(ProtocolAnthropicMessages, request, ctx)
	if !ok {
		t.Fatal("anthropic 目标必须能编码")
	}

	messages := encoded.Body.ArrayField("messages")
	if len(messages) != 2 {
		t.Fatalf("两个工具结果应收进一条 user 消息，实际 %d 条：%s",
			len(messages), string(encoded.Body.MarshalCompact()))
	}
	results := messages[1].ArrayField("content")
	if len(results) != 2 {
		t.Fatalf("应有两个独立 tool_result 块，实际 %d 块：%s",
			len(results), string(encoded.Body.MarshalCompact()))
	}
	if got, _ := results[0].StringField("tool_use_id"); got != "call_a" {
		t.Fatalf("第一块 tool_use_id 应为 call_a，实际 %q", got)
	}
	if isError, present := results[0].Get("is_error"); !present {
		t.Fatalf("call_a 是错误结果，必须写 is_error：%s", string(results[0].MarshalCompact()))
	} else if flag, _ := isError.Bool(); !flag {
		t.Fatalf("is_error 应为 true：%s", string(results[0].MarshalCompact()))
	}
	assertPlainToolResult(t, results[1], "call_b", "BBB")

	// 编码不得改写共享入参：条目数、ID、块数、错误位都必须原样。
	if len(request.Items) != 3 {
		t.Fatalf("编码改写了入参条目数：%d", len(request.Items))
	}
	if len(request.Items[1].Blocks) != 1 || request.Items[1].ToolCallID != "call_a" || !request.Items[1].IsError {
		t.Fatalf("编码改写了第一个工具结果：%+v", request.Items[1])
	}
	if len(request.Items[2].Blocks) != 1 || request.Items[2].ToolCallID != "call_b" || request.Items[2].IsError {
		t.Fatalf("编码改写了第二个工具结果：%+v", request.Items[2])
	}

	// 同一份入参再编码一次，结果必须逐字节一致（有写回则第二次会带出重复块）。
	again, ok := EncodeRequest(ProtocolAnthropicMessages, request, ctx)
	if !ok {
		t.Fatal("anthropic 目标必须能再次编码")
	}
	if got, want := string(again.Body.MarshalCompact()), string(encoded.Body.MarshalCompact()); got != want {
		t.Fatalf("重复编码结果不一致，说明入参被改写：\n第一次 %s\n第二次 %s", want, got)
	}
}
