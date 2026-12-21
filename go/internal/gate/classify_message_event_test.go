package gate

import (
	"context"
	"strings"
	"testing"
)

// TestClassifyMessageEventFallback 钉住通用 SSE `event: message` 的归一规则：
// 仅在事件名为空或明确 message 时回退载荷顶层 type；未知事件保持中性，错误优先级不变。
func TestClassifyMessageEventFallback(t *testing.T) {
	cases := []struct {
		name   string
		family Family
		event  string
		data   string
		want   Verdict
	}{
		{
			name:   "responses message 包 response 文本增量",
			family: FamilyOpenAIResponses,
			event:  "message",
			data:   `{"type":"response.output_text.delta","delta":"hi"}`,
			want:   VerdictContent,
		},
		{
			name:   "anthropic message 包 content_block_delta",
			family: FamilyAnthropic,
			event:  "message",
			data:   `{"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`,
			want:   VerdictContent,
		},
		{
			name:   "responses message 包 response.error",
			family: FamilyOpenAIResponses,
			event:  "message",
			data:   `{"type":"response.error","error":{"code":"server_error"}}`,
			want:   VerdictError,
		},
		{
			name:   "responses message 包无 error 对象的 response.error",
			family: FamilyOpenAIResponses,
			event:  "message",
			data:   `{"type":"response.error"}`,
			want:   VerdictError,
		},
		{
			name:   "anthropic message 包 response.error 别名",
			family: FamilyAnthropic,
			event:  "message",
			data:   `{"type":"response.error","error":{"message":"x"}}`,
			want:   VerdictError,
		},
		{
			name:   "responses message 包 response.completed",
			family: FamilyOpenAIResponses,
			event:  "message",
			data:   `{"type":"response.completed","response":{"status":"completed"}}`,
			want:   VerdictTerminal,
		},
		{
			name:   "responses 未知事件即使载荷带 type 也保持中性",
			family: FamilyOpenAIResponses,
			event:  "custom.bridge",
			data:   `{"type":"response.output_text.delta","delta":"hi"}`,
			want:   VerdictNeutral,
		},
		{
			name:   "anthropic 未知事件即使载荷带 type 也保持中性",
			family: FamilyAnthropic,
			event:  "custom.bridge",
			data:   `{"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`,
			want:   VerdictNeutral,
		},
		{
			name:   "responses message 包未知载荷类型保持中性",
			family: FamilyOpenAIResponses,
			event:  "message",
			data:   `{"type":"response.custom.unknown","delta":"hi"}`,
			want:   VerdictNeutral,
		},
		{
			name:   "responses message 包非法 JSON 仍为 malformed",
			family: FamilyOpenAIResponses,
			event:  "message",
			data:   `{"type":`,
			want:   VerdictMalformed,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.family, tc.event, tc.data); got != tc.want {
				t.Fatalf("Classify = %q，期望 %q", got, tc.want)
			}
		})
	}

	completed := `{"type":"response.completed","response":{"status":"completed"}}`
	if kind := ClassifyTerminalKind(FamilyOpenAIResponses, "message", parseRecordMust(t, completed)); kind != TerminalComplete {
		t.Fatalf("message 包 completed 应为 TerminalComplete，实际 %q", kind)
	}
	if !IsCleanResponsesCompletion("message", completed) {
		t.Fatal("message 包干净 completed 应被识别为可透传完成")
	}
	incomplete := `{"type":"response.incomplete","response":{"status":"incomplete"}}`
	if !IsResponsesIncompleteCompletion("message", incomplete) {
		t.Fatal("message 包 incomplete 应被识别为可透传不完整终态")
	}
	if !IsRequestEchoFrame(FamilyOpenAIResponses, "message", `{"type":"response.created","response":{}}`) {
		t.Fatal("message 包请求回显帧应按载荷 type 识别")
	}
	if SemanticPayloadBytes(FamilyOpenAIResponses, "message", `{"type":"response.output_text.delta","delta":"hi"}`) != 2 {
		t.Fatal("message 包文本增量应计入语义字节")
	}
}

func parseRecordMust(t *testing.T, data string) map[string]any {
	t.Helper()
	record, ok := parseJSONRecord(data)
	if !ok {
		t.Fatalf("解析失败：%s", data)
	}
	return record
}

// TestRunCommitsOnGenericMessageContent 钉住门控实际提交点：上游以通用 event: message 承载
// response.output_text.delta 时，首个内容帧即提交，不再被当全中性帧烧穿预缓冲。
func TestRunCommitsOnGenericMessageContent(t *testing.T) {
	options := newOptions(FamilyOpenAIResponses)
	options.PrebufferEventCap = 8
	contentFrame := "event: message\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n"
	var builder strings.Builder
	for index := 0; index < options.PrebufferEventCap+4; index++ {
		builder.WriteString(contentFrame)
	}
	result, err := Run(context.Background(), strings.NewReader(builder.String()), options)
	if err != nil {
		t.Fatalf("message 包首正文应提交: %v", err)
	}
	if result.FramesSeen != 1 {
		t.Fatalf("应在首个内容帧提交，实得第 %d 帧", result.FramesSeen)
	}
	if !strings.Contains(string(result.PrefixBytes()), contentFrame) {
		t.Fatalf("前缀应含提交帧上游字节：%q", result.PrefixBytes())
	}
}

// TestRunRejectsGenericMessageErrorBeforeContent 钉住 message 包装不改变错误优先级。
func TestRunRejectsGenericMessageErrorBeforeContent(t *testing.T) {
	body := "event: message\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"\"}\n\n" +
		"event: message\ndata: {\"type\":\"response.error\",\"error\":{\"code\":\"server_error\"}}\n\n"
	_, err := Run(context.Background(), strings.NewReader(body), newOptions(FamilyOpenAIResponses))
	if err == nil {
		t.Fatal("message 包错误帧必须 fail-closed")
	}
	if !strings.Contains(err.Error(), "gate_error") {
		t.Fatalf("应为 gate_error，实际：%v", err)
	}
}
