package dataplane

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
	"github.com/fanxcv/claude-code-hub-go/go/internal/specialsettings"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// 响应侧方言回译的验收钉子（不依赖数据库）。
//
// 四条用例来自切换矩阵的原始证据：入站方言与上游
// 方言不同时，客户端必须收到**自己的**方言；同方言时必须逐字节透传（不得引入重框）。

// conversionCandidates 提供「指定类型 + 是否开转换」的候选。
type conversionCandidates struct {
	url          string
	providerType convert.ProviderType
	conversion   bool
}

func (f conversionCandidates) Candidate(
	_ context.Context,
	selection pctx.ProviderSelection,
	_ SelectionFacts,
) (*forward.Candidate, route.Result, error) {
	return &forward.Candidate{
		Provider: forward.Provider{
			ID:   selection.ProviderID,
			Name: selection.Name,
			Type: f.providerType,
			URL:  f.url,
			Key:  "fake-upstream-key",
		},
		ConversionEnabled: f.conversion,
	}, route.Result{}, nil
}

func (f conversionCandidates) Failover(context.Context, SelectionFacts) (*forward.Candidate, route.Result, error) {
	return nil, route.Result{}, nil
}

// newConversionHandler 装配一个「入站任意方言 → 指定类型上游」的数据面。
func newConversionHandler(
	t *testing.T,
	upstreamURL string,
	providerType convert.ProviderType,
	conversion bool,
) http.Handler {
	t.Helper()
	return newConversionHandlerWithPlaceholder(t, upstreamURL, providerType, conversion, false)
}

// newConversionHandlerWithPlaceholder 同上，另可打开占位思考签名
// （CCH_THINKING_SIGNATURE_PLACEHOLDER）；默认装配保持关闭，避免既有用例被隐式改行为。
func newConversionHandlerWithPlaceholder(
	t *testing.T,
	upstreamURL string,
	providerType convert.ProviderType,
	conversion bool,
	placeholderThinkingSignature bool,
) http.Handler {
	t.Helper()
	dialClient, err := dial.New(dial.Options{})
	if err != nil {
		t.Fatalf("拨号器构造失败: %v", err)
	}
	auth := fakeAuth{
		user: guard.User{ID: 1, Name: "甲", IsEnabled: true},
		key:  guard.Key{ID: 2, Name: "k", UserID: 1},
	}
	handler, err := New(Options{
		Logger: logx.New(nil),
		Base: guard.Deps{
			Auth:           auth,
			Users:          auth,
			Settings:       settingsWithUpstreamPassthrough{},
			Sensitive:      fakeEmptySource{},
			Filters:        fakeEmptySource{},
			Provider:       fakeProvider{selection: pctx.ProviderSelection{ProviderID: 7, Name: "假供应商", Type: string(providerType)}},
			MessageContext: &fakeMessageWriter{},
		},
		Candidates: conversionCandidates{url: upstreamURL, providerType: providerType, conversion: conversion},
		Settlers: func(*RequestState) Settler {
			return &fakeSettler{}
		},
		Forward:                      forward.Deps{Dial: dialClient},
		Stream:                       forward.StreamOptions{Budget: gate.DefaultBudget()},
		PlaceholderThinkingSignature: placeholderThinkingSignature,
	})
	if err != nil {
		t.Fatalf("数据面构造失败: %v", err)
	}
	return handler
}

// responsesNonStreamBody 是上游（codex / Responses 方言）的非流式响应。
const responsesNonStreamBody = `{"id":"resp_1","object":"response","status":"completed","model":"gpt-5.6",` +
	`"output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed",` +
	`"content":[{"type":"output_text","text":"你好","annotations":[]}]}],` +
	`"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}`

// TestCrossDialectNonStreamRewritesBody 钉住 `data.messages.nonstream` / `data.chat.nonstream`：
// 入站 Anthropic、上游 Responses，客户端必须收到 Anthropic 形状（而不是上游的 Responses 形状）。
func TestCrossDialectNonStreamRewritesBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, responsesNonStreamBody)
	}))
	defer upstream.Close()

	handler := newConversionHandler(t, upstream.URL, convert.ProviderCodex, true)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gpt-5.6","max_tokens":16,"messages":[{"role":"user","content":"x"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "fake-client-key")
	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，收到 %d（%s）", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	for _, marker := range []string{`"type":"message"`, `"stop_reason":"end_turn"`, `"content":[{"type":"text","text":"你好"}]`} {
		if !strings.Contains(body, marker) {
			t.Fatalf("客户端应收到 Anthropic 形状（缺 %s），收到 %s", marker, body)
		}
	}
	if strings.Contains(body, `"object":"response"`) {
		t.Fatalf("正文泄漏了上游 Responses 方言：%s", body)
	}
	if got := recorder.Header().Get("Content-Type"); !strings.Contains(got, "application/json") {
		t.Fatalf("正文已重写，媒体类型应为 JSON，收到 %q", got)
	}
}

// TestCrossDialectStreamReframesSSE 钉住 `data.messages.stream` / `data.chat.stream`：
// 上游 Responses SSE 必须逐帧重框为客户端方言，且终止事件按目标线产出。
func TestCrossDialectStreamReframesSSE(t *testing.T) {
	upstreamSSE := "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}` + "\n\n" +
		"event: response.output_item.added\n" +
		`data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_0","type":"message","content":[]}}` + "\n\n" +
		"event: response.content_part.added\n" +
		`data: {"type":"response.content_part.added","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}` + "\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"msg_0","delta":"你好"}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":5,"total_tokens":8}}}` + "\n\n"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, upstreamSSE)
	}))
	defer upstream.Close()

	handler := newConversionHandler(t, upstream.URL, convert.ProviderCodex, true)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gpt-5.6","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"x"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "fake-client-key")
	handler.ServeHTTP(recorder, request)

	body := recorder.Body.String()
	if !strings.Contains(body, "event: message_start") {
		t.Fatalf("首帧应为 Anthropic 的 message_start，收到 %s", body)
	}
	if !strings.Contains(body, "event: message_stop") {
		t.Fatalf("终止事件应为 Anthropic 的 message_stop，收到 %s", body)
	}
	if strings.Contains(body, "response.output_text.delta") {
		t.Fatalf("流里泄漏了上游 Responses 方言：%s", body)
	}
	if !strings.Contains(body, `"text_delta","text":"你好"`) {
		t.Fatalf("增量文本应被重框为 text_delta，收到 %s", body)
	}
}

// TestGateOffCrossDialectStreamDeliversSSEContentType 钉住「门控关闭时惰性 JSON→SSE 适配的交付头」。
//
// 客户端要流、上游 Chat 线却回完整 application/json：forward 的兼容读取器要等首次 Read
// 才把上游头改成 SSE，而泵在那之前已经 WriteHeader——修复前客户端收到 SSE 正文却拿着
// application/json 的响应头。此处同时钉住参数保留（charset 不丢）与终态正常完成。
func TestGateOffCrossDialectStreamDeliversSSEContentType(t *testing.T) {
	const chatJSONPONGBody = `{"id":"chatcmpl-pong","object":"chat.completion","created":1730000000,` +
		`"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"PONG"},` +
		`"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":7,"total_tokens":19}}`

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, chatJSONPONGBody)
	}))
	defer upstream.Close()

	handler := newConversionHandler(t, upstream.URL, convert.ProviderOpenAICompatible, true).(*Handler)
	handler.options.Base.Settings = streamGateOffSettings{}
	settler := &fakeSettler{}
	handler.options.Settlers = func(*RequestState) Settler { return settler }
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gpt-5.6","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"x"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "fake-client-key")
	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，收到 %d（%s）", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Result().Header.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
		t.Fatalf("正文是 SSE，交付头也必须是 SSE（参数保留），收到 %q", got)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "PONG") {
		t.Fatalf("客户端没收到 PONG：%s", body)
	}
	if !strings.Contains(body, "event: message_stop") {
		t.Fatalf("客户端没收到 Anthropic 终止事件：%s", body)
	}
	settler.mu.Lock()
	outcomes := append([]forward.StreamOutcome(nil), settler.stream...)
	settler.mu.Unlock()
	if len(outcomes) != 1 {
		t.Fatalf("终态应结算一次，实际 %d 次", len(outcomes))
	}
	if outcomes[0].Kind != forward.TerminalCompleted {
		t.Fatalf("终态应为正常完成，实际 %q（%v）", outcomes[0].Kind, outcomes[0].Err)
	}
}

// streamGateOffSettings 是「门控关闭 + 上游错误透传」的设置桩：
// 惰性 JSON→SSE 适配只在门控不预读时才暴露「头已发出」的时序。
type streamGateOffSettings struct{}

func (streamGateOffSettings) FindSystemSettings(context.Context) (*store.SystemSettings, error) {
	return &store.SystemSettings{PassThroughUpstreamErrorMessage: true, StreamGateMode: "off"}, nil
}

// TestSameDialectResponseStaysByteIdentical 钉住「同方言零改动」：
// 计划未施加转换时绝不建立转换器，正文与头部逐字节保持上游原样（native 直通是既有行为）。
func TestSameDialectResponseStaysByteIdentical(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream-Marker", "kept")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, responsesNonStreamBody)
	}))
	defer upstream.Close()

	// providerType 取 codex，与 /v1/responses 同线：无转换计划，故不得触碰正文。
	handler := newConversionHandler(t, upstream.URL, convert.ProviderCodex, true)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(`{"model":"gpt-5.6","input":"x"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "fake-client-key")
	handler.ServeHTTP(recorder, request)

	if got := recorder.Body.String(); got != responsesNonStreamBody {
		t.Fatalf("同方言必须逐字节透传\n got: %s\nwant: %s", got, responsesNonStreamBody)
	}
	if got := recorder.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("同方言不得改写媒体类型，收到 %q", got)
	}
	if got := recorder.Header().Get("X-Upstream-Marker"); got != "kept" {
		t.Fatalf("同方言不得丢掉上游头部，收到 %q", got)
	}
}

// settingsWithUpstreamPassthrough 是与**生产口径**一致的设置桩：
// pass_through_upstream_error_message 打开（生产值，也是 Node 的 DEFAULT_SETTINGS）。
//
// 为何不能沿用零值 fakeSettings：零值等于「显式关闭」，会让所有上游错误消息被换成状态码
// 通用文案（Node error-handler.ts:121-158 的两态），于是「错误体不进方言回译」这条钉子
// 会被错误消息的形态变化掩盖。两态本身由 TestFailoverStatusForPassThroughSwitch 覆盖。
type settingsWithUpstreamPassthrough struct{}

func (settingsWithUpstreamPassthrough) FindSystemSettings(context.Context) (*store.SystemSettings, error) {
	return &store.SystemSettings{PassThroughUpstreamErrorMessage: true}, nil
}

// TestNonSuccessResponseIsNotConverted 钉住「非 2xx 不转换」：错误体不进方言回译。
//
// 注意与转换职责的边界：上游错误体本身会由既有错误路径（与 Node 同口径）重新整形并保留
// 原文消息，那不是本层的行为；本测试只钉「不额外把错误体译成客户端方言」。
func TestNonSuccessResponseIsNotConverted(t *testing.T) {
	const errorBody = `{"object":"response","status":"failed","error":{"message":"上游拒绝"}}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, errorBody)
	}))
	defer upstream.Close()

	handler := newConversionHandler(t, upstream.URL, convert.ProviderCodex, true)
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gpt-5.6","max_tokens":16,"messages":[{"role":"user","content":"x"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "fake-client-key")
	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("上游状态码应透传，收到 %d（%s）", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "上游拒绝") {
		t.Fatalf("上游错误消息应保留，收到 %s", body)
	}
	if strings.Contains(body, `"stop_reason"`) || strings.Contains(body, `"content"`) {
		t.Fatalf("错误体被方言回译成了客户端响应形状：%s", body)
	}
}

// TestResponseConversionSkipsOpaqueEncoding 钉住「压缩态不转换」：解不开的字节喂给编解码器
// 只会产出垃圾，故一律原样透传。
func TestResponseConversionSkipsOpaqueEncoding(t *testing.T) {
	conversion := newResponseConversion(&forward.Plan{
		Conversion: &convert.ConversionPlan{
			ClientProtocol: convert.ProtocolAnthropicMessages,
			TargetProtocol: convert.ProtocolOpenAIResponses,
		},
	}, convert.FormatClaude, "gpt-5.6", false, false)
	if conversion == nil {
		t.Fatal("开了转换的计划应能建出转换器")
	}
	header := http.Header{"Content-Encoding": []string{"gzip"}}
	if !hasOpaqueContentEncoding(header) {
		t.Fatal("gzip 应被判为不可转换")
	}
	if hasOpaqueContentEncoding(http.Header{"Content-Encoding": []string{"identity"}}) {
		t.Fatal("identity 不应被判为不可转换")
	}
}

// TestCrossDialectStreamIsIncremental 钉住「重框不得整流缓冲」。
//
// 与既有 `TestStreamDeliversEventsIncrementally` 同形，但上游方言与客户端方言不同：转换层一旦
// 攒齐整流再输出，首帧就会等到上游结束才到达——TTFT 与内存两条不变量同时失效，故必须钉住。
func TestCrossDialectStreamIsIncremental(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		// 决定性内容帧：门控只在看到真实内容时才提交（中性帧会让客户端等不到响应头）。
		_, _ = io.WriteString(w, "event: response.created\n"+
			`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","output":[]}}`+"\n\n")
		_, _ = io.WriteString(w, "event: response.output_text.delta\n"+
			`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"msg_0","delta":"甲"}`+"\n\n")
		flusher.Flush()
		<-release
		_, _ = io.WriteString(w, "event: response.completed\n"+
			`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":5}}}`+"\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	handler := newConversionHandler(t, upstream.URL, convert.ProviderCodex, true)
	server := httptest.NewServer(handler)
	defer server.Close()

	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/messages",
		strings.NewReader(`{"model":"gpt-5.6","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", "fake-client-key")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("状态码应为 200，收到 %d", response.StatusCode)
	}

	type readResult struct {
		text string
		err  error
	}
	read := make(chan readResult, 1)
	go func() {
		buffer := make([]byte, 256)
		count, readErr := response.Body.Read(buffer)
		read <- readResult{text: string(buffer[:count]), err: readErr}
	}()

	select {
	case result := <-read:
		if result.err != nil && !errors.Is(result.err, io.EOF) {
			t.Fatalf("读首块失败: %v", result.err)
		}
		if !strings.Contains(result.text, "message_start") {
			t.Fatalf("首块应已是客户端方言的帧，收到 %q", result.text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("首帧未在上游释放前到达：重框把整流缓冲了")
	}
	close(release)

	rest, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读余下帧失败: %v", err)
	}
	if !strings.Contains(string(rest), "message_stop") {
		t.Fatalf("余下帧应含 message_stop，收到 %q", string(rest))
	}
}

// TestCrossDialectNonStreamInjectsPlaceholderSignature 钉住整条接线：Options 上的
// PlaceholderThinkingSignature 必须一路走到响应编码器，让 Anthropic 客户端收到带签名的思考块。
//
// 为什么在数据面这一层再钉一次：convert 层的用例只能证明「给了开关就会补」，证明不了
// 「开关从装配层传到了编码器」——而生产中这个开关曾经就因为只读了一半条件而恒闭。
func TestCrossDialectNonStreamInjectsPlaceholderSignature(t *testing.T) {
	const chatBody = `{"id":"c1","object":"chat.completion","model":"deepseek-v4-flash",` +
		`"choices":[{"index":0,"message":{"role":"assistant","reasoning_content":"先想一下","content":"答案"},` +
		`"finish_reason":"stop"}]}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, chatBody)
	}))
	defer upstream.Close()

	const requestBody = `{"model":"deepseek-v4-flash","max_tokens":16,"messages":[{"role":"user","content":"x"}]}`

	t.Run("开关开：思考块带占位签名", func(t *testing.T) {
		handler := newConversionHandlerWithPlaceholder(
			t, upstream.URL, convert.ProviderOpenAICompatible, true, true)
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(requestBody))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Api-Key", "fake-client-key")
		handler.ServeHTTP(recorder, request)

		if recorder.Code != http.StatusOK {
			t.Fatalf("状态码应为 200，收到 %d（%s）", recorder.Code, recorder.Body.String())
		}
		body := recorder.Body.String()
		if !strings.Contains(body, `"type":"thinking"`) {
			t.Fatalf("客户端应收到 thinking 块：%s", body)
		}
		if !strings.Contains(body, `"signature":"`+convert.PlaceholderThinkingSignature()+`"`) {
			t.Fatalf("thinking 块应带占位签名：%s", body)
		}
	})

	t.Run("开关关：回退为丢弃思考块", func(t *testing.T) {
		handler := newConversionHandlerWithPlaceholder(
			t, upstream.URL, convert.ProviderOpenAICompatible, true, false)
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(requestBody))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Api-Key", "fake-client-key")
		handler.ServeHTTP(recorder, request)

		if recorder.Code != http.StatusOK {
			t.Fatalf("状态码应为 200，收到 %d（%s）", recorder.Code, recorder.Body.String())
		}
		body := recorder.Body.String()
		if strings.Contains(body, `"type":"thinking"`) {
			t.Fatalf("开关关闭时不应产出 thinking 块：%s", body)
		}
		if strings.Contains(body, convert.PlaceholderThinkingSignature()) {
			t.Fatalf("开关关闭时不应出现占位签名：%s", body)
		}
	})
}

// chatNonStreamBody 是上游（openai-chat 方言）的非流式响应。
//
// `choices[0].logprobs` 刻意留着：它在 Anthropic 线没有承载位，回译时必须记一条
// direction=response 的损失（见 TestResponseConversionPinsOutputBytesAndLoss）。
const chatNonStreamBody = `{"id":"c1","object":"chat.completion","model":"gpt-5.6",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"你好"},` +
	`"finish_reason":"stop","logprobs":{"content":[]}}],` +
	`"usage":{"prompt_tokens":3,"completion_tokens":5}}`

// chatAsAnthropicBody 是 chatNonStreamBody 回译成 Anthropic 线后的**逐字节**黄金样本。
const chatAsAnthropicBody = `{"type":"message","id":"c1","role":"assistant","model":"gpt-5.6",` +
	`"content":[{"type":"text","text":"你好"}],"stop_reason":"end_turn",` +
	`"stop_sequence":null,"usage":{"input_tokens":3,"output_tokens":5}}`

// responseDeliverySpy 记下「审计回调发生时」客户端已收到的字节与 flush 次数。
type responseDeliverySpy struct {
	*httptest.ResponseRecorder
	flushes int
}

func (s *responseDeliverySpy) Flush() {
	s.flushes++
	s.ResponseRecorder.Flush()
}

// plainResponseWriter 有意不实现 http.Flusher：交付路径不得因此失败或漏审计。
type plainResponseWriter struct {
	header http.Header
	status int
	body   []byte
}

func (w *plainResponseWriter) Header() http.Header    { return w.header }
func (w *plainResponseWriter) WriteHeader(status int) { w.status = status }
func (w *plainResponseWriter) Write(payload []byte) (int, error) {
	w.body = append(w.body, payload...)
	return len(payload), nil
}

// brokenResponseWriter 模拟「正文写出前客户端已断开」：头与 flush 仍可观察，写正文必失败。
type brokenResponseWriter struct {
	header  http.Header
	status  int
	flushes int
}

func (w *brokenResponseWriter) Header() http.Header    { return w.header }
func (w *brokenResponseWriter) WriteHeader(status int) { w.status = status }
func (w *brokenResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("客户端已断开")
}
func (w *brokenResponseWriter) Flush() { w.flushes++ }

// newChatUpstream 起一个按固定正文作答的 chat 方言上游。
func newChatUpstream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

// newNonStreamConversionRequest 是「Anthropic 入站、上游 chat 方言」的非流式请求。
func newNonStreamConversionRequest() *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gpt-5.6","max_tokens":16,"messages":[{"role":"user","content":"x"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "fake-client-key")
	return request
}

// assertShortAuditDeadline 钉住审计写入的耗时上界：有截止时间且落在 1s 内。
func assertShortAuditDeadline(t *testing.T, ctx context.Context) {
	t.Helper()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Error("落库上下文必须有截止时间")
		return
	}
	if remaining := time.Until(deadline); remaining <= 0 || remaining > time.Second {
		t.Errorf("落库上下文上界应在 (0, 1s]，实际 %v", remaining)
	}
}

// TestResponseConversionPinsOutputBytesAndLoss 钉住非流式回译的三件事：
//
//  1. 输出字节与黄金样本**逐字节**相同（正文由 AppendCompact 直出，不经 string 中转）；
//  2. 回译的 Decode/Encode 损失进审计（direction=response），不再被丢弃；
//  3. 审计在**交付之后**：回调进来时正文已完整写出并 flush 过，上下文带 1s 上界。
//
// 为何要钉：此前结算与回译各解一遍同一份字节，而回译那条路把 `DecodeResult.Loss` 与
// `EncodeResult.Loss` 直接扔了——响应侧丢了什么在生产上完全不可见。而审计若在首字节前
// 同步写，一次卡在 DB 上的 UPDATE 就会把整个响应拖在写头之前。
func TestResponseConversionPinsOutputBytesAndLoss(t *testing.T) {
	upstream := newChatUpstream(t, chatNonStreamBody)
	handler := newConversionHandler(t, upstream.URL, convert.ProviderOpenAICompatible, true).(*Handler)
	var appended []byte
	appends := 0
	delivered := &responseDeliverySpy{ResponseRecorder: httptest.NewRecorder()}
	handler.options.ResponseFix.AppendSpecialSettings = func(ctx context.Context, _ int64, entries []byte) error {
		appends++
		appended = entries
		if got := delivered.Body.String(); got != chatAsAnthropicBody {
			t.Errorf("审计回调时正文应已完整交付\n got: %s\nwant: %s", got, chatAsAnthropicBody)
		}
		if delivered.flushes != 1 {
			t.Errorf("有损失的非流式响应应在审计前 flush 一次，实际 %d 次", delivered.flushes)
		}
		if ctx.Err() != nil {
			t.Errorf("落库上下文不得沿用已取消的请求上下文：%v", ctx.Err())
		}
		assertShortAuditDeadline(t, ctx)
		return nil
	}
	handler.ServeHTTP(delivered, newNonStreamConversionRequest())

	if delivered.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，收到 %d（%s）", delivered.Code, delivered.Body.String())
	}
	if got := delivered.Body.String(); got != chatAsAnthropicBody {
		t.Fatalf("回译输出必须与黄金样本逐字节相同\n got: %s\nwant: %s", got, chatAsAnthropicBody)
	}
	if appends != 1 {
		t.Fatalf("响应侧损失应恰好追加一次（不重复），实际 %d 次", appends)
	}
	entries := decodeEntries(t, appended)
	if len(entries) != 1 {
		t.Fatalf("一次回译只该落一条响应侧损失条目，实际 %v", entryTypes(entries))
	}
	entry := entries[0]
	for key, want := range map[string]any{
		"type":           specialsettings.TypeProtocolConversionLoss,
		"scope":          "request",
		"direction":      "response",
		"hit":            true,
		"clientProtocol": "anthropic-messages",
		"targetProtocol": "openai-chat",
		"total":          float64(1),
	} {
		if entry[key] != want {
			t.Errorf("字段 %s 应为 %v，实际 %v（全条目 %v）", key, want, entry[key], entry)
		}
	}
	groups, ok := entry["groups"].([]any)
	if !ok || len(groups) != 1 {
		t.Fatalf("应聚合成一组，实际 %v", entry["groups"])
	}
	group, _ := groups[0].(map[string]any)
	if group["capability"] != convert.LossUnknownFieldContent || group["action"] != string(convert.LossDropped) {
		t.Errorf("choices[0].logprobs 跨线应记为 %s/dropped，实际 %v", convert.LossUnknownFieldContent, group)
	}
	// detail 不进审计：逐条展开会把请求数据搬进审计列（见 specialsettings.ConversionLossEntry）。
	if strings.Contains(string(appended), "logprobs") {
		t.Errorf("detail 不得进审计条目：%s", appended)
	}
}

// TestResponseConversionLossAuditAfterFailedDelivery 钉住「正文写失败也照写审计且能结束」。
//
// 客户端断开时正文写不出去，而这恰是响应侧损失最需要留痕的时候：审计仍在最后一次
// write/flush 之后追加一次，请求正常结束（不因交付失败重试或挂住）。
func TestResponseConversionLossAuditAfterFailedDelivery(t *testing.T) {
	upstream := newChatUpstream(t, chatNonStreamBody)
	handler := newConversionHandler(t, upstream.URL, convert.ProviderOpenAICompatible, true).(*Handler)
	appends := 0
	handler.options.ResponseFix.AppendSpecialSettings = func(context.Context, int64, []byte) error {
		appends++
		return nil
	}
	writer := &brokenResponseWriter{header: http.Header{}}

	handler.ServeHTTP(writer, newNonStreamConversionRequest())

	if appends != 1 {
		t.Fatalf("写失败时仍应追加一次响应侧损失，实际 %d 次", appends)
	}
	if writer.flushes != 1 {
		t.Errorf("写失败后仍应在审计前尝试 flush，实际 %d 次", writer.flushes)
	}
}

// TestResponseConversionLossAuditWithoutFlusher 钉住「writer 不支持 flush 时照常交付与审计」。
func TestResponseConversionLossAuditWithoutFlusher(t *testing.T) {
	upstream := newChatUpstream(t, chatNonStreamBody)
	handler := newConversionHandler(t, upstream.URL, convert.ProviderOpenAICompatible, true).(*Handler)
	appends := 0
	handler.options.ResponseFix.AppendSpecialSettings = func(context.Context, int64, []byte) error {
		appends++
		return nil
	}
	writer := &plainResponseWriter{header: http.Header{}}

	handler.ServeHTTP(writer, newNonStreamConversionRequest())

	if writer.status != http.StatusOK {
		t.Fatalf("状态码应为 200，收到 %d", writer.status)
	}
	if got := string(writer.body); got != chatAsAnthropicBody {
		t.Fatalf("不支持 flush 的 writer 仍应收到完整回译正文\n got: %s\nwant: %s", got, chatAsAnthropicBody)
	}
	if appends != 1 {
		t.Fatalf("不支持 flush 的 writer 仍应追加一次响应侧损失，实际 %d 次", appends)
	}
}

// TestResponseConversionLossAuditSurvivesCanceledRequest 钉住「客户端已取消也照写审计」。
func TestResponseConversionLossAuditSurvivesCanceledRequest(t *testing.T) {
	appends := 0
	handler := &Handler{
		options: Options{ResponseFix: ResponseFixWiring{
			AppendSpecialSettings: func(ctx context.Context, _ int64, _ []byte) error {
				appends++
				if ctx.Err() != nil {
					t.Errorf("落库上下文不得沿用已取消的请求上下文：%v", ctx.Err())
				}
				assertShortAuditDeadline(t, ctx)
				return nil
			},
		}},
		logger: logx.New(nil),
	}
	state := requestStateWithRowID(t, 4321)
	state.Format = convert.FormatClaude
	delivered := &responseDeliverySpy{ResponseRecorder: httptest.NewRecorder()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	handler.writeForwardResult(delivered, ctx, &forward.StreamResult{Result: forward.Result{
		Plan: &forward.Plan{
			Protocol: convert.ProtocolOpenAIChat,
			Conversion: &convert.ConversionPlan{
				ClientProtocol: convert.ProtocolAnthropicMessages,
				TargetProtocol: convert.ProtocolOpenAIChat,
			},
		},
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       []byte(chatNonStreamBody),
	}}, state)

	if appends != 1 {
		t.Fatalf("客户端取消时仍应追加一次响应侧损失，实际 %d 次", appends)
	}
	if got := delivered.Body.String(); got != chatAsAnthropicBody {
		t.Fatalf("回译输出必须与黄金样本逐字节相同\n got: %s\nwant: %s", got, chatAsAnthropicBody)
	}
}

// TestResponseConversionLossAuditBoundedByShortTimeout 钉住「审计写入慢也拖不住请求」。
func TestResponseConversionLossAuditBoundedByShortTimeout(t *testing.T) {
	upstream := newChatUpstream(t, chatNonStreamBody)
	handler := newConversionHandler(t, upstream.URL, convert.ProviderOpenAICompatible, true).(*Handler)
	appends := 0
	handler.options.ResponseFix.AppendSpecialSettings = func(ctx context.Context, _ int64, _ []byte) error {
		appends++
		<-ctx.Done()
		return ctx.Err()
	}
	delivered := &responseDeliverySpy{ResponseRecorder: httptest.NewRecorder()}
	started := time.Now()

	handler.ServeHTTP(delivered, newNonStreamConversionRequest())

	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("审计写入卡住时必须由 1s 上界截断，实际耗时 %v", elapsed)
	}
	if appends != 1 {
		t.Fatalf("慢写也只该尝试一次，实际 %d 次", appends)
	}
	if got := delivered.Body.String(); got != chatAsAnthropicBody {
		t.Fatalf("审计慢写不得影响已交付正文\n got: %s\nwant: %s", got, chatAsAnthropicBody)
	}
}

// TestResponseConversionSkipsFlushWithoutLoss 钉住「无损与原生都不额外 flush、不写审计」。
//
// flush 只为「有损失时先把小响应送出去、再等审计」而存在：给无损/原生流量加 flush 会把
// 压缩包装器从「攒够再压」打成直通，属于本次接缝之外的交付变化。
func TestResponseConversionSkipsFlushWithoutLoss(t *testing.T) {
	upstream := newChatUpstream(t, chatCleanNonStreamBody)
	handler := newConversionHandler(t, upstream.URL, convert.ProviderOpenAICompatible, true).(*Handler)
	appends := 0
	handler.options.ResponseFix.AppendSpecialSettings = func(context.Context, int64, []byte) error {
		appends++
		return nil
	}
	delivered := &responseDeliverySpy{ResponseRecorder: httptest.NewRecorder()}

	handler.ServeHTTP(delivered, newNonStreamConversionRequest())

	if delivered.Body.String() == chatCleanNonStreamBody {
		t.Fatal("前置不成立：无损样本也必须真的走了跨线回译")
	}
	if delivered.flushes != 0 {
		t.Errorf("无损回译不得额外 flush，实际 %d 次", delivered.flushes)
	}
	if appends != 0 {
		t.Errorf("零损失不得追加审计，实际 %d 次", appends)
	}
}

// TestResponseConversionNativeDeliveryDoesNotFlush 钉住原生直通不因本次接缝新增 flush。
func TestResponseConversionNativeDeliveryDoesNotFlush(t *testing.T) {
	appends := 0
	handler := &Handler{
		options: Options{ResponseFix: ResponseFixWiring{
			AppendSpecialSettings: func(context.Context, int64, []byte) error {
				appends++
				return nil
			},
		}},
		logger: logx.New(nil),
	}
	body := []byte(`{"id":"msg_1","type":"message","role":"assistant","content":[],"model":"claude-sonnet-4-5"}`)
	delivered := &responseDeliverySpy{ResponseRecorder: httptest.NewRecorder()}

	handler.writeForwardResult(delivered, context.Background(), &forward.StreamResult{Result: forward.Result{
		Plan:       &forward.Plan{Protocol: convert.ProtocolAnthropicMessages},
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       body,
	}}, requestStateWithRowID(t, 4321))

	if got := delivered.Body.String(); got != string(body) {
		t.Fatalf("原生直通应逐字节交付，收到 %s", got)
	}
	if delivered.flushes != 0 || appends != 0 {
		t.Errorf("原生直通不得 flush 或写转换损失审计，实际 flush=%d appends=%d", delivered.flushes, appends)
	}
}

// chatCleanNonStreamBody 是 chatNonStreamBody 去掉 logprobs（唯一响应侧损失来源）的样本。
const chatCleanNonStreamBody = `{"id":"c1","object":"chat.completion","model":"gpt-5.6",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"你好"},` +
	`"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":3,"completion_tokens":5}}`

// TestResponseConversionReParsesAfterFixerRewrite 钉住「修复器改过字节则重解」。
//
// 上游正文带 UTF-8 BOM：原始字节不是合法 JSON（解析必失败），修复器剥掉 BOM 之后才可解。
// 若交付路径复用修复前那份解析结果，客户端会收到**未回译**的 chat 方言正文——这正是
// 「原始字节计量、修复在转换前、改字节则重解」三条纪律的合流点。
func TestResponseConversionReParsesAfterFixerRewrite(t *testing.T) {
	raw := append([]byte{0xef, 0xbb, 0xbf}, []byte(chatNonStreamBody)...)
	if parseNonStreamBody(&forward.Plan{Protocol: convert.ProtocolOpenAIChat}, raw).decoded != nil {
		t.Fatal("前置不成立：带 BOM 的正文不应可解（否则本用例证明不了重解）")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	}))
	defer upstream.Close()

	handler := newConversionHandler(t, upstream.URL, convert.ProviderOpenAICompatible, true).(*Handler)
	handler.options.Base.Settings = conversionFixSettings{}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"gpt-5.6","max_tokens":16,"messages":[{"role":"user","content":"x"}]}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "fake-client-key")
	handler.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，收到 %d（%s）", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Body.String(); got != chatAsAnthropicBody {
		t.Fatalf("修复后的正文必须重解并回译\n got: %s\nwant: %s", got, chatAsAnthropicBody)
	}
}

// conversionFixSettings 是「上游错误透传 + 响应修复器开启」的设置桩（生产默认口径）。
type conversionFixSettings struct{}

func (conversionFixSettings) FindSystemSettings(context.Context) (*store.SystemSettings, error) {
	settings := enabledResponseFixSettings(`{}`)
	settings.PassThroughUpstreamErrorMessage = true
	return settings, nil
}

// TestNonStreamFactsIsReusedByResponseConversion 钉住「同一请求只解析一次」。
//
// 结算与交付此前各解一遍同一份字节（nonStreamFacts / applyNonStream）。本用例钉住三件事：
//   - 结算写下的解析结果就是交付复用的那一份（同一指针，没有第二次解析）；
//   - 账务口径取上游正文里的原值：客户端模型名不得兜底成「上游实际模型」；
//   - 字节一旦不同（修复器改过正文）就必须重解，不得拿旧结果回译新字节。
func TestNonStreamFactsIsReusedByResponseConversion(t *testing.T) {
	plan := &forward.Plan{
		Protocol: convert.ProtocolOpenAIChat,
		Conversion: &convert.ConversionPlan{
			ClientProtocol: convert.ProtocolAnthropicMessages,
			TargetProtocol: convert.ProtocolOpenAIChat,
		},
	}
	state := &RequestState{Model: "claude-sonnet-4-5"}
	settler := &storeSettler{state: state, logger: logx.New(nil)}
	body := []byte(chatNonStreamBody)
	result := &forward.Result{Plan: plan, Body: body, StatusCode: http.StatusOK}

	usage, model := settler.nonStreamFacts(result)
	if usage == nil || model != "gpt-5.6" {
		t.Fatalf("账务应取上游正文里的用量与模型名，收到 usage=%+v model=%q", usage, model)
	}
	if state.nonStream == nil {
		t.Fatal("结算必须把解析结果留在请求状态上")
	}
	parse := state.nonStreamParseFor(plan, body)
	if parse != state.nonStream {
		t.Fatal("同一份字节必须复用结算的解析结果（不得为交付再解一次）")
	}
	if _, got := parse.facts(); got != model {
		t.Errorf("复用同一份解析时模型名应一致：%q vs %q", got, model)
	}
	fixed := append([]byte(" "), body...)
	if state.nonStreamParseFor(plan, fixed) == state.nonStream {
		t.Fatal("字节变了必须重解，否则会把修复前的内容回译出去")
	}
}

// TestNonStreamFactsNotRetainedForNativeResponse 钉住「原生直通不留解析」。
//
// 原生流量不建回译转换器，结算若仍把完整解析挂在请求状态上，整棵响应树会白驻留到
// 请求结束——这正是「同一份只解一次」带来的副作用。原始账务取值不得因此变化。
func TestNonStreamFactsNotRetainedForNativeResponse(t *testing.T) {
	state := &RequestState{}
	settler := &storeSettler{state: state, logger: logx.New(nil)}
	result := &forward.Result{
		Plan:       &forward.Plan{Protocol: convert.ProtocolOpenAIChat},
		Body:       []byte(chatNonStreamBody),
		StatusCode: http.StatusOK,
	}

	usage, model := settler.nonStreamFacts(result)
	if usage == nil || usage.InputTokens == nil || *usage.InputTokens != 3 || model != "gpt-5.6" {
		t.Fatalf("原始结算取值不得变化，收到 usage=%+v model=%q", usage, model)
	}
	if state.nonStream != nil {
		t.Fatal("原生直通不得把解析结果留在请求状态上（无回译下家，纯驻留）")
	}
}

// TestResponseConversionReleasesParseAfterDelivery 钉住「跨线解析只服务本次交付」。
//
// 结算留下的解析结果在交付复用后必须解除引用：否则整棵响应树会随请求状态驻留，
// 比不复用只多不少。回译输出仍须与黄金样本逐字节相同（复用不得改坏工具名/模型）。
func TestResponseConversionReleasesParseAfterDelivery(t *testing.T) {
	plan := &forward.Plan{
		Protocol: convert.ProtocolOpenAIChat,
		Conversion: &convert.ConversionPlan{
			ClientProtocol: convert.ProtocolAnthropicMessages,
			TargetProtocol: convert.ProtocolOpenAIChat,
		},
	}
	body := []byte(chatNonStreamBody)
	state := &RequestState{Format: convert.FormatClaude, Model: "claude-sonnet-4-5"}
	settler := &storeSettler{state: state, logger: logx.New(nil)}
	if usage, _ := settler.nonStreamFacts(&forward.Result{Plan: plan, Body: body, StatusCode: http.StatusOK}); usage == nil {
		t.Fatal("前置不成立：跨线回译应解出用量")
	}
	if state.nonStream == nil {
		t.Fatal("前置不成立：跨线回译应把解析结果留给交付")
	}

	handler := newConversionHandler(t, "http://127.0.0.1:1", convert.ProviderOpenAICompatible, true).(*Handler)
	recorder := httptest.NewRecorder()
	handler.writeForwardResult(recorder, context.Background(), &forward.StreamResult{Result: forward.Result{
		Plan:       plan,
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       body,
	}}, state)

	if got := recorder.Body.String(); got != chatAsAnthropicBody {
		t.Fatalf("跨线回译输出必须与黄金样本逐字节相同\n got: %s\nwant: %s", got, chatAsAnthropicBody)
	}
	if state.nonStream != nil {
		t.Fatal("交付消费后必须解除解析引用，不得随请求状态驻留")
	}
}
