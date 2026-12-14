package forward

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
)

// 本文件钉住「跨协议请求要流、OpenAI Chat 上游却回完整 JSON」的兼容路径。
//
// 修复前的形态：门控把裸 JSON 当字节前缀提交，随后的 SSE 转换按帧解析，一帧都读不出来
// ——客户端收到空正文的 200。修复后正文在门控之前被改写成上游 Chat 线的 SSE，
// 门控、观测、转换与结算全部走既有路径。

const chatJSONPlainPONG = `{"id":"chatcmpl-pong","object":"chat.completion","created":1730000000,` +
	`"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"PONG"},` +
	`"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":7,"total_tokens":19}}`

const chatJSONWithTools = `{"id":"chatcmpl-tools","object":"chat.completion","created":1730000000,` +
	`"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"PONG",` +
	`"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Shanghai\"}"}}]},` +
	`"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":7,"total_tokens":19}}`

// chatJSONPlan 是一份跨协议计划：客户端要流，上游正文属 Chat 线。
func chatJSONPlan() *Plan {
	return &Plan{
		Protocol:     convert.ProtocolOpenAIChat,
		ClientStream: true,
		Conversion: &convert.ConversionPlan{
			ClientProtocol: convert.ProtocolAnthropicMessages,
			TargetProtocol: convert.ProtocolOpenAIChat,
		},
	}
}

func chatJSONResponse(contentType string, body string) *dial.Response {
	return &dial.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{contentType}, "Content-Length": []string{"1024"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

// TestAdaptChatJSONStreamWrapsCompleteChatCompletion 钉住「完整 Chat JSON -> 上游 Chat SSE」。
func TestAdaptChatJSONStreamWrapsCompleteChatCompletion(t *testing.T) {
	response := chatJSONResponse("application/json", chatJSONWithTools)
	Deps{}.adaptChatJSONStream(response, chatJSONPlan())

	if got := response.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q，期望 text/event-stream", got)
	}
	if got := response.Header.Get("Content-Length"); got != "" {
		t.Fatalf("Content-Length 必须抹掉（正文长度已变），实际 %q", got)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读合成正文失败: %v", err)
	}
	// 一帧载原始 JSON（message / tool_calls / finish_reason / usage 一字不改），一帧收尾。
	want := "data: " + chatJSONWithTools + "\n\ndata: [DONE]\n\n"
	if string(body) != want {
		t.Fatalf("合成 SSE = %q，期望 %q", body, want)
	}
}

// TestAdaptChatJSONStreamCompactsMultilinePayload 钉住多行 JSON 必须压成单行 data：
// SSE 里换行即帧边界，原样带进去会把一帧拆成两帧，正文与用量都会丢。
func TestAdaptChatJSONStreamCompactsMultilinePayload(t *testing.T) {
	pretty := "{\n  \"id\": \"chatcmpl-1\",\n  \"object\": \"chat.completion\",\n" +
		"  \"choices\": [\n    {\"index\": 0, \"message\": {\"role\": \"assistant\", \"content\": \"PONG\"},\n" +
		"     \"finish_reason\": \"stop\"}\n  ],\n  \"usage\": {\"prompt_tokens\": 12, \"completion_tokens\": 7}\n}\n"
	response := chatJSONResponse("application/json", pretty)
	Deps{}.adaptChatJSONStream(response, chatJSONPlan())

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读合成正文失败: %v", err)
	}
	if strings.Count(string(body), "data: ") != 2 {
		t.Fatalf("应恰好两帧（载荷 + [DONE]），实际 %q", body)
	}
	payload, done, ok := strings.Cut(string(body), "\n\n")
	if !ok || done != "data: [DONE]\n\n" {
		t.Fatalf("收尾帧不是 [DONE]：%q", body)
	}
	if strings.Contains(strings.TrimPrefix(payload, "data: "), "\n") {
		t.Fatalf("载荷里仍有换行，会被拆成多帧：%q", payload)
	}
	if !strings.Contains(payload, `"content":"PONG"`) || !strings.Contains(payload, `"prompt_tokens":12`) {
		t.Fatalf("压缩后的载荷丢了字段：%q", payload)
	}
}

// countingBody 记录被读走的字节数，用于钉住「不读无限正文」与「正常 SSE 一个字节都不读」。
type countingBody struct {
	io.Reader
	read int
}

func (b *countingBody) Read(buffer []byte) (int, error) {
	n, err := b.Reader.Read(buffer)
	b.read += n
	return n, err
}

func (b *countingBody) Close() error { return nil }

// TestAdaptChatJSONStreamLeavesNonCompletePayloadsUntouched 钉住「只认真实完整的 Chat JSON」：
// 其余形态原样交回，一个字节都不改，门控与失败规则仍按原样裁决。
func TestAdaptChatJSONStreamLeavesNonCompletePayloadsUntouched(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
		plan        *Plan
	}{
		{name: "同线透传不经过本路径", contentType: "application/json", body: chatJSONPlainPONG, plan: &Plan{Protocol: convert.ProtocolOpenAIChat, ClientStream: true}},
		{name: "非流请求不经过本路径", contentType: "application/json", body: chatJSONPlainPONG, plan: &Plan{Protocol: convert.ProtocolOpenAIChat, Conversion: chatJSONPlan().Conversion}},
		{name: "上游线不是 Chat", contentType: "application/json", body: chatJSONPlainPONG, plan: &Plan{Protocol: convert.ProtocolOpenAIResponses, ClientStream: true, Conversion: chatJSONPlan().Conversion}},
		{name: "上游错误体", contentType: "application/json", body: `{"error":{"message":"boom","type":"invalid_request_error"}}`, plan: chatJSONPlan()},
		{name: "增量形状", contentType: "application/json", body: `{"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"PONG"}}]}`, plan: chatJSONPlan()},
		{name: "误标成 JSON 的 SSE", contentType: "application/json", body: "data: {\"choices\":[{\"delta\":{\"content\":\"PONG\"}}]}\n\ndata: [DONE]\n\n", plan: chatJSONPlan()},
		{name: "非 JSON 正文", contentType: "text/plain", body: "not json at all", plan: chatJSONPlan()},
		{name: "空正文", contentType: "application/json", body: "", plan: chatJSONPlan()},
		{name: "数组正文", contentType: "application/json", body: `[{"choices":[{"message":{"content":"PONG"}}]}]`, plan: chatJSONPlan()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := chatJSONResponse(tc.contentType, tc.body)
			Deps{}.adaptChatJSONStream(response, tc.plan)
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("读正文失败: %v", err)
			}
			if string(body) != tc.body {
				t.Fatalf("正文被改动了：%q，期望 %q", body, tc.body)
			}
			if got := response.Header.Get("Content-Type"); got != tc.contentType {
				t.Fatalf("Content-Type 被改动：%q，期望 %q", got, tc.contentType)
			}
		})
	}
}

// TestAdaptChatJSONStreamNonSSEDoesNotReadDeclaredSSE 钉住「正常 SSE 不被缓冲」：
// Content-Type 已声明 SSE 时本路径不得从正文读走一个字节。
func TestAdaptChatJSONStreamNonSSEDoesNotReadDeclaredSSE(t *testing.T) {
	body := &countingBody{Reader: strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"PONG\"}}]}\n\n")}
	response := &dial.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}
	Deps{}.adaptChatJSONStream(response, chatJSONPlan())
	if body.read != 0 {
		t.Fatalf("声明的 SSE 被读了 %d 字节，必须零读取", body.read)
	}
}

// TestAdaptChatJSONStreamBoundsOversizedBody 钉住「不读无限正文」：超过既有正文上限时
// 停止读取并原样交回，已读字节一个不丢。
func TestAdaptChatJSONStreamBoundsOversizedBody(t *testing.T) {
	payload := chatJSONPlainPONG + strings.Repeat("x", 64<<10)
	for _, tc := range []struct {
		name  string
		limit int64
	}{
		{name: "上限大于分档窗口", limit: 1024},
		{name: "上限小于分档窗口", limit: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countingBody{Reader: strings.NewReader(payload)}
			response := &dial.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       body,
			}
			Deps{Limits: Limits{MaxResponseBytes: tc.limit}}.adaptChatJSONStream(response, chatJSONPlan())

			if limit := tc.limit + chatJSONSniffBytes + 1; int64(body.read) > limit {
				t.Fatalf("读取了 %d 字节，超过上限 %d（正文上限 %d）", body.read, limit, tc.limit)
			}
			got, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("读正文失败: %v", err)
			}
			if string(got) != payload {
				t.Fatalf("超限正文被截断或改写：读回 %d 字节，期望 %d", len(got), len(payload))
			}
		})
	}
}

// chatJSONStreamServer 是返回完整 Chat JSON（Content-Type 为 application/json）的假上游。
func chatJSONStreamServer(t *testing.T, body string) string {
	t.Helper()
	server := fakeServer(t, http.StatusOK, body)
	return server.URL
}

// chatJSONCandidate 是「跨协议转换已开启」的 openai-compatible 候选。
func chatJSONCandidate(url string, thresholdMS int) *Candidate {
	return &Candidate{
		Provider: Provider{
			ID:                          1,
			Name:                        "供应商甲",
			Type:                        convert.ProviderOpenAICompatible,
			Key:                         "sk-test",
			URL:                         url,
			MaxRetryAttempts:            intPointer(1),
			FirstByteTimeoutStreamingMS: thresholdMS,
		},
		ConversionEnabled: true,
	}
}

// convertChatStreamTo 用数据面同一条管道把上游 Chat SSE 回译成客户端方言。
func convertChatStreamTo(t *testing.T, upstream []byte, client convert.WireProtocol, format convert.ClientFormat) string {
	t.Helper()
	pipe, ok := convert.NewStreamPipe(convert.ProtocolOpenAIChat, client, convert.ConvertCtx{
		ClientFormat: format,
		TargetProto:  convert.ProtocolOpenAIChat,
		Model:        "claude-sonnet-4-5-20250929",
		Stream:       true,
	})
	if !ok {
		t.Fatalf("构造 %s 回译管道失败", client)
	}
	return string(pipe.Push(upstream)) + string(pipe.Flush())
}

// TestGateStreamAttemptChatJSONStreamDeliversPONG 是串行路径的端到端判据：
// 跨协议流式请求 + 上游完整 Chat JSON -> 门控提交 -> 客户端（Messages / Responses）
// 收到 PONG 与 12/7 用量，终态为正常完成。
func TestGateStreamAttemptChatJSONStreamDeliversPONG(t *testing.T) {
	for _, tc := range []struct {
		name     string
		client   convert.WireProtocol
		format   convert.ClientFormat
		terminal string
	}{
		{name: "Messages", client: convert.ProtocolAnthropicMessages, format: convert.FormatClaude, terminal: "event: message_stop"},
		{name: "Responses", client: convert.ProtocolOpenAIResponses, format: convert.FormatResponse, terminal: "event: response.completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := chatJSONStreamServer(t, chatJSONPlainPONG)
			settler := newCountingSettler()
			deps := Deps{Dial: newTestDial(t), Facts: newStreamFacts(), Limits: Limits{RetryDelay: time.Millisecond}}

			result, err := ForwardStream(context.Background(), newTestPctx(t), chatJSONCandidate(url, 0), deps,
				StreamOptions{Format: tc.format, Settle: settler})
			if err != nil {
				t.Fatalf("ForwardStream 失败: %v", err)
			}
			if result.Stream == nil {
				t.Fatal("完整 Chat JSON 应当被兼容成流并提交")
			}
			if !result.Stream.attempt.Gated {
				t.Fatal("兼容后的 SSE 应经过门控")
			}

			received, outcome := consumeStream(t, result.Stream)
			if !strings.Contains(string(received), "data: ") || !strings.Contains(string(received), `"content":"PONG"`) {
				t.Fatalf("交付字节不是 Chat SSE（正文会随转换丢失）：%q", received)
			}
			if got := result.Stream.attempt.Header.Get("Content-Type"); got != "text/event-stream" {
				t.Fatalf("交付给客户端的 Content-Type = %q，期望 text/event-stream", got)
			}
			if outcome.Kind != TerminalCompleted {
				t.Fatalf("终态 = %q，期望 %q（%v）", outcome.Kind, TerminalCompleted, outcome.Err)
			}
			if !outcome.Observation.UsageSeen {
				t.Fatal("上游 usage 必须被观测到（否则少计费）")
			}
			if got := outcome.Observation.Usage; got.InputTokens == nil || *got.InputTokens != 12 ||
				got.OutputTokens == nil || *got.OutputTokens != 7 {
				t.Fatalf("用量 = %+v，期望输入 12 / 输出 7", got)
			}

			clientBytes := convertChatStreamTo(t, received, tc.client, tc.format)
			if !strings.Contains(clientBytes, "PONG") {
				t.Fatalf("%s 客户端没收到 PONG：%q", tc.name, clientBytes)
			}
			if !strings.Contains(clientBytes, `"input_tokens":12`) || !strings.Contains(clientBytes, `"output_tokens":7`) {
				t.Fatalf("%s 客户端没收到 12/7 用量：%q", tc.name, clientBytes)
			}
			if !strings.Contains(clientBytes, tc.terminal) {
				t.Fatalf("%s 客户端没收到正常终止标记 %q：%q", tc.name, tc.terminal, clientBytes)
			}
		})
	}
}

// TestHedgeChatJSONStreamDeliversPONG 钉住竞速路径同款兼容：竞速的每次 attempt 拿响应头
// 之后同样先兼容再门控，胜者交付的字节与终态与串行一致。
func TestHedgeChatJSONStreamDeliversPONG(t *testing.T) {
	url := chatJSONStreamServer(t, chatJSONPlainPONG)
	harness := newHedgeHarness(t)

	result, err := ForwardStreamHedge(context.Background(), harness.pc, chatJSONCandidate(url, 5000),
		harness.deps, harness.options, harness.cfg)
	if err != nil {
		t.Fatalf("ForwardStreamHedge 失败: %v", err)
	}
	if result.Stream == nil {
		t.Fatal("完整 Chat JSON 应当被兼容成流并提交")
	}
	if !result.Stream.attempt.Gated {
		t.Fatal("兼容后的 SSE 应经过门控")
	}
	received, outcome := consumeStream(t, result.Stream)
	if !strings.Contains(string(received), `"content":"PONG"`) {
		t.Fatalf("交付字节不是 Chat SSE（正文会随转换丢失）：%q", received)
	}
	if got := result.Stream.attempt.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("交付给客户端的 Content-Type = %q，期望 text/event-stream", got)
	}
	if outcome.Kind != TerminalCompleted {
		t.Fatalf("终态 = %q，期望 %q（%v）", outcome.Kind, TerminalCompleted, outcome.Err)
	}
	if got := outcome.Observation.Usage; got.InputTokens == nil || *got.InputTokens != 12 ||
		got.OutputTokens == nil || *got.OutputTokens != 7 {
		t.Fatalf("用量 = %+v，期望输入 12 / 输出 7", got)
	}
}

// TestChatJSONStreamKeepsUpstreamErrorFailure 钉住「错误不被洗白」：2xx 的上游错误体
// 没有 choices[].message，不得被当成完整补全兼容成成功流，仍按门控错误失败。
func TestChatJSONStreamKeepsUpstreamErrorFailure(t *testing.T) {
	url := chatJSONStreamServer(t, `{"error":{"message":"boom","type":"invalid_request_error"}}`)
	deps := Deps{Dial: newTestDial(t), Facts: newStreamFacts(), Limits: Limits{RetryDelay: time.Millisecond}}

	result, err := ForwardStream(context.Background(), newTestPctx(t), chatJSONCandidate(url, 0), deps,
		StreamOptions{Format: convert.FormatClaude})
	if err == nil {
		t.Fatal("上游错误体必须失败，不得被兼容成成功流")
	}
	if result != nil && result.Stream != nil {
		_, _ = consumeStream(t, result.Stream)
		t.Fatal("错误体不得被提交为流")
	}
	failure := asFailure(t, err)
	if failure.StatusCode != http.StatusBadGateway {
		t.Fatalf("失败状态码 = %d，期望 502（门控错误）", failure.StatusCode)
	}
	if !strings.Contains(failure.Message, "gate") {
		t.Fatalf("失败归因 = %q，期望门控错误", failure.Message)
	}
}

// asFailure 取出 *Failure（不是该类型即测试失败）。
func asFailure(t *testing.T, err error) *Failure {
	t.Helper()
	failure := &Failure{}
	if !errors.As(err, &failure) {
		t.Fatalf("错误不是 *Failure：%v", err)
	}
	return failure
}

// 断言门控本身也接受合成帧（避免只测了字节形态却没接回门控）。
func TestAdaptChatJSONStreamFeedsGate(t *testing.T) {
	response := chatJSONResponse("application/json", chatJSONPlainPONG)
	Deps{}.adaptChatJSONStream(response, chatJSONPlan())
	options := StreamOptions{}.gateOptions(gate.FamilyOpenAIChat, &AttemptOutcome{}, func() {})
	result, err := gate.Run(context.Background(), response.Body, options)
	if err != nil {
		t.Fatalf("门控拒绝了合成帧: %v", err)
	}
	if joined := bytes.Join(result.Prefix, nil); !strings.Contains(string(joined), "PONG") {
		t.Fatalf("门控前缀丢了正文：%q", joined)
	}
}
