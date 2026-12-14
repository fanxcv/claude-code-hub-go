package forward

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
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

// chatJSONProbeCap 是测试沿用的门控前缀字节上限（生产中由 StreamOptions.prebufferByteCap 解析）。
const chatJSONProbeCap = DefaultPrebufferByteCap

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
	Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读合成正文失败: %v", err)
	}
	if got := response.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q，期望 text/event-stream", got)
	}
	if got := response.Header.Get("Content-Length"); got != "" {
		t.Fatalf("Content-Length 必须抹掉（正文长度已变），实际 %q", got)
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
	Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)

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
			Deps{}.adaptChatJSONStream(response, tc.plan, chatJSONProbeCap)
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
	Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)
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
		{name: "上限 1024 字节", limit: 1024},
		{name: "上限 8 字节", limit: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &countingBody{Reader: strings.NewReader(payload)}
			response := &dial.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       body,
			}
			Deps{Limits: Limits{MaxResponseBytes: tc.limit}}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)

			// 先做一次小缓冲 Read 触发惰性分档，再量「已从源读走多少」：读前 body.read 恒为 0，
			// 原来的断言因此永真（空断言）。探查预算 = min(正文上限, 门控前缀上限)+1。
			first := make([]byte, 1)
			n, err := response.Body.Read(first)
			if err != nil {
				t.Fatalf("首次 Read 失败: %v", err)
			}
			if limit := tc.limit + 1; int64(body.read) > limit {
				t.Fatalf("读取了 %d 字节，超过上限 %d（正文上限 %d）", body.read, limit, tc.limit)
			}
			if body.read == 0 {
				t.Fatal("首次 Read 没有触发探查")
			}
			rest, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("读正文失败: %v", err)
			}
			got := string(first[:n]) + string(rest)
			if got != payload {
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
	Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)
	options := StreamOptions{}.gateOptions(gate.FamilyOpenAIChat, &AttemptOutcome{}, func() {})
	result, err := gate.Run(context.Background(), response.Body, options)
	if err != nil {
		t.Fatalf("门控拒绝了合成帧: %v", err)
	}
	if joined := bytes.Join(result.Prefix, nil); !strings.Contains(string(joined), "PONG") {
		t.Fatalf("门控前缀丢了正文：%q", joined)
	}
}

// TestAdaptChatJSONStreamSilentBodyTimeout 钉住「分档不得早于门控」：上游一个字节都还没发时，
// 包装正文必须立即返回（不预读），由门控的有界读驱动首次真正 Read 并覆盖静默期。
//
// 否则同步预读会把静默超时挡在门外：门控迟至读返回才启动计时，供应商静默被记成 502，
// 而它应当是 524（与提交后的静默超时同一归因）。
func TestAdaptChatJSONStreamSilentBodyTimeout(t *testing.T) {
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close(); _ = reader.Close() })
	response := &dial.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       reader,
	}

	adapted := make(chan struct{})
	go func() {
		defer close(adapted)
		Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)
	}()
	select {
	case <-adapted:
	case <-time.After(500 * time.Millisecond):
		_ = reader.Close()
		t.Fatal("adaptChatJSONStream 在无字节正文上阻塞：预读必须留给门控驱动的首次 Read")
	}

	options := StreamOptions{IdleTimeoutFor: func(int64) time.Duration { return 20 * time.Millisecond }}.
		gateOptions(gate.FamilyOpenAIChat, &AttemptOutcome{}, func() {})
	gateStarted := time.Now()
	_, err := gate.Run(context.Background(), response.Body, options)
	gateElapsed := time.Since(gateStarted)
	// 门控已返回：关闭正文即释放仍挂在源读上的门控 goroutine，且不得等那次读结束。
	closeStarted := time.Now()
	_ = response.Body.Close()
	if closeElapsed := time.Since(closeStarted); closeElapsed > 160*time.Millisecond {
		t.Fatalf("Close 等了 %v 才返回（未立刻中止源）", closeElapsed)
	}

	if err == nil {
		t.Fatal("无字节正文必须由静默超时拒绝")
	}
	var precommit *gate.PrecommitError
	if !errors.As(err, &precommit) || precommit.Reason != gate.FailIdleTimeout {
		t.Fatalf("门控失败 = %v，期望 FailIdleTimeout", err)
	}
	if gateElapsed > 160*time.Millisecond {
		t.Fatalf("门控等了 %v 才判静默超时（静默期被预读挡在门外）", gateElapsed)
	}
	failure := Deps{}.gateFailure(err, chatJSONPlan(), &AttemptOutcome{})
	if failure.StatusCode != 524 || failure.Category != CategoryProviderError {
		t.Fatalf("静默超时归因 = %d/%s，期望 524/CategoryProviderError", failure.StatusCode, failure.Category)
	}
}

// TestAdaptChatJSONStreamWhitespaceSplitChunk 钉住「首片只有空白、下片才是完整 JSON」：
// 首个非空白字节必须跨片继续找（仍只在有限窗口内），不能因为首片是空白就放过兼容。
func TestAdaptChatJSONStreamWhitespaceSplitChunk(t *testing.T) {
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close(); _ = reader.Close() })
	response := &dial.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "Content-Length": []string{"1024"}},
		Body:       reader,
	}
	go func() {
		_, _ = writer.Write([]byte("\r\n"))
		time.Sleep(10 * time.Millisecond)
		_, _ = writer.Write([]byte(chatJSONPlainPONG))
		_ = writer.Close()
	}()
	Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读合成正文失败: %v", err)
	}
	want := "data: " + chatJSONPlainPONG + "\n\ndata: [DONE]\n\n"
	if string(body) != want {
		t.Fatalf("空白拆片后没有兼容成 Chat SSE：%q", body)
	}
	if got := response.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q，期望 text/event-stream", got)
	}
}

// failAfterFirstReadBody 在首次 Read 交回完整载荷与一个错误，记录源被读的次数。
//
// 分档撞到的 EOF / 读错误都必须就地交回，不得为了「再看一眼」重读源：那会把一次
// 传输失败换成第二次读的结果，错误被洗掉、字节也可能对不上。
type failAfterFirstReadBody struct {
	payload []byte
	err     error
	calls   int
}

func (b *failAfterFirstReadBody) Read(buffer []byte) (int, error) {
	b.calls++
	if b.calls > 1 {
		return 0, io.EOF
	}
	return copy(buffer, b.payload), b.err
}

func (b *failAfterFirstReadBody) Close() error { return nil }

// TestAdaptChatJSONStreamDoesNotRereadAfterError 钉住「已遇到的 EOF / 非 EOF 错误不重读」：
// 源只被读一次；EOF 时仍可完成转换，非 EOF 错误时保持原字节与错误（不伪装成正常流）。
func TestAdaptChatJSONStreamDoesNotRereadAfterError(t *testing.T) {
	errBoom := errors.New("upstream read failed")
	t.Run("EOF", func(t *testing.T) {
		body := &failAfterFirstReadBody{payload: []byte(chatJSONPlainPONG), err: io.EOF}
		response := &dial.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: body}
		Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)

		got, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatalf("读正文失败: %v", err)
		}
		if body.calls != 1 {
			t.Fatalf("源被读 %d 次，遇到 EOF 后不得重读", body.calls)
		}
		if want := "data: " + chatJSONPlainPONG + "\n\ndata: [DONE]\n\n"; string(got) != want {
			t.Fatalf("EOF 同批到达时没完成转换：%q", got)
		}
	})
	t.Run("非EOF错误", func(t *testing.T) {
		body := &failAfterFirstReadBody{payload: []byte(chatJSONPlainPONG), err: errBoom}
		response := &dial.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: body}
		Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)

		got, err := io.ReadAll(response.Body)
		if !errors.Is(err, errBoom) {
			t.Fatalf("错误 = %v，期望原样交回 %v", err, errBoom)
		}
		if body.calls != 1 {
			t.Fatalf("源被读 %d 次，遇到读错误后不得重读", body.calls)
		}
		if string(got) != chatJSONPlainPONG {
			t.Fatalf("未成功转换必须保持原字节：%q", got)
		}
		if got := response.Header.Get("Content-Type"); got != "application/json" {
			t.Fatalf("未成功转换不得改头：%q", got)
		}
	})
}

// TestAdaptChatJSONStreamDoesNotConvertOversizedEOF 钉住正文上限优先于 EOF 同到：
// 首读就交回 Chat JSON 与 io.EOF 时，超过 MaxResponseBytes 也不得改写。修复前 EOF
// 让超限判断整段跳过，8 字节上限仍会把整个正文折成 SSE。
func TestAdaptChatJSONStreamDoesNotConvertOversizedEOF(t *testing.T) {
	body := &failAfterFirstReadBody{payload: []byte(chatJSONPlainPONG), err: io.EOF}
	response := &dial.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: body}
	Deps{Limits: Limits{MaxResponseBytes: 8}}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)

	got, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读正文失败: %v", err)
	}
	if body.calls != 1 {
		t.Fatalf("源被读 %d 次，EOF 同批到达后不得重读", body.calls)
	}
	if strings.Contains(string(got), "data: ") {
		t.Fatalf("超过正文上限仍被改写成 SSE：%q", got)
	}
	if !bytes.HasPrefix([]byte(chatJSONPlainPONG), got) {
		t.Fatalf("回放字节不是原正文前缀：%q", got)
	}
	if got := response.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("超限不得改头：%q", got)
	}
}

// closeCountingBody 记录源被关闭的次数，用于钉住「成功转换与 Close 共用一次关源」。
type closeCountingBody struct {
	io.Reader
	mu     sync.Mutex
	closes int
}

func (b *closeCountingBody) Read(buffer []byte) (int, error) { return b.Reader.Read(buffer) }

func (b *closeCountingBody) Close() error {
	b.mu.Lock()
	b.closes++
	b.mu.Unlock()
	return nil
}

func (b *closeCountingBody) closeCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closes
}

// TestAdaptChatJSONStreamClosesUpstreamOnce 钉住「转换成功后再 Body.Close 不得二次关源」：
// 转换完成时就已读尽上游并在内部关闭一次，外层 Close 必须走同一次关源。
func TestAdaptChatJSONStreamClosesUpstreamOnce(t *testing.T) {
	body := &closeCountingBody{Reader: strings.NewReader(chatJSONPlainPONG)}
	response := &dial.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: body}
	Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)
	if _, err := io.ReadAll(response.Body); err != nil {
		t.Fatalf("读合成正文失败: %v", err)
	}
	if got := body.closeCount(); got != 1 {
		t.Fatalf("转换读完后源被关 %d 次，期望恰好 1 次", got)
	}

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = response.Body.Close()
		}()
	}
	wg.Wait()
	if got := body.closeCount(); got != 1 {
		t.Fatalf("成功后并发 Close 把源关了 %d 次，期望恰好 1 次", got)
	}
}

// chatJSONChunk 是脚本化正文的一片：data 与 err 同批交回（模拟 EOF 随末片到达）。
type chatJSONChunk struct {
	data []byte
	err  error
}

// chunkedBody 按脚本交回分片，记录 Read 次数；脚本用完后返回错误（而不是 EOF），
// 以便「回放后又去读源」被测试抓住。
type chunkedBody struct {
	chunks []chatJSONChunk
	calls  int
}

func (b *chunkedBody) Read(buffer []byte) (int, error) {
	b.calls++
	if b.calls > len(b.chunks) {
		return 0, errors.New("源在终止片之后又被读取")
	}
	chunk := b.chunks[b.calls-1]
	return copy(buffer, chunk.data), chunk.err
}

func (b *chunkedBody) Close() error { return nil }

// TestAdaptChatJSONStreamReplaysSplitEOFTail 钉住「EOF 与末片同到后不得回放完再读源」：
// 首片 "{"、次片 "}" 带 io.EOF，正文不是完整补全；回放 "{}" 之后必须用记住的 EOF 收尾，
// 不能再读一次已终止的源（修复前 io.ReadAll 吃掉 EOF，回放后重读会引出第二段错误）。
func TestAdaptChatJSONStreamReplaysSplitEOFTail(t *testing.T) {
	body := &chunkedBody{chunks: []chatJSONChunk{
		{data: []byte("{")},
		{data: []byte("}"), err: io.EOF},
	}}
	response := &dial.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: body}
	Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)

	got, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("回放不得引出读错误: %v", err)
	}
	if string(got) != "{}" {
		t.Fatalf("回放正文 = %q，期望 {}", got)
	}
	if body.calls != 2 {
		t.Fatalf("源被读 %d 次，EOF 随末片到达后不得重读", body.calls)
	}
	if got := response.Header.Get("Content-Type"); got != "application/json" {
		t.Fatalf("未成功转换不得改头：%q", got)
	}
}

// TestAdaptChatJSONStreamProbeBoundAfterSmallRead 钉住惰性探查的实际上界：
// 首次小缓冲 Read 驱动分档后，从源读走的字节不得超过 min(正文上限, 门控前缀上限)+1；
// 超限不改写，剩余字节原样透传。
func TestAdaptChatJSONStreamProbeBoundAfterSmallRead(t *testing.T) {
	payload := chatJSONPlainPONG + strings.Repeat("x", 64<<10)
	cases := []struct {
		name      string
		limit     int64
		probeCap  int
		wantBound int64
	}{
		{name: "门控前缀上限更小", limit: 0, probeCap: 16, wantBound: 17},
		{name: "正文上限更小", limit: 24, probeCap: chatJSONProbeCap, wantBound: 25},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := &countingBody{Reader: strings.NewReader(payload)}
			response := &dial.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: body}
			Deps{Limits: Limits{MaxResponseBytes: tc.limit}}.adaptChatJSONStream(response, chatJSONPlan(), tc.probeCap)

			first := make([]byte, 1)
			n, err := response.Body.Read(first)
			if err != nil {
				t.Fatalf("首次 Read 失败: %v", err)
			}
			if int64(body.read) > tc.wantBound {
				t.Fatalf("首次 Read 后从源读走 %d 字节，超过探查上界 %d", body.read, tc.wantBound)
			}
			if body.read == 0 {
				t.Fatal("首次 Read 没有触发探查")
			}
			rest, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("读正文失败: %v", err)
			}
			if got := string(first[:n]) + string(rest); got != payload {
				t.Fatalf("超限正文被截断或改写：读回 %d 字节，期望 %d", len(got), len(payload))
			}
			if got := response.Header.Get("Content-Type"); got != "application/json" {
				t.Fatalf("超限不得改头：%q", got)
			}
		})
	}
}
