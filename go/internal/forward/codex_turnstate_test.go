package forward

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/upws"
)

const codexTurnStateTestBody = `{"model":"gpt-5-codex","stream":true,"input":"ping","client_metadata":{"thread_id":%q,"turn_id":%q}}`

func codexTurnStateClientRequest(t *testing.T, userID, keyID int64, thread, turn, clientState string) ClientRequest {
	t.Helper()
	rawBody := fmt.Sprintf(codexTurnStateTestBody, thread, turn)
	headers := http.Header{}
	headers.Set("content-type", "application/json")
	if clientState != "" {
		headers.Set(dial.CodexTurnStateHeader, clientState)
	}
	var tree map[string]any
	if err := json.Unmarshal([]byte(rawBody), &tree); err != nil {
		t.Fatalf("解析测试正文失败: %v", err)
	}
	return ClientRequest{
		Method:  http.MethodPost,
		Path:    "/v1/responses",
		Headers: headers,
		Format:  convert.FormatResponse,
		Model:   "gpt-5-codex",
		Body:    []byte(rawBody),
		HasBody: true,
		UserID:  userID,
		KeyID:   keyID,
		Turn:    ExtractClientTurn(tree["client_metadata"], headers),
	}
}

func codexTurnStateTestProvider(id int64, key, account, baseURL string) Provider {
	return Provider{
		ID:   id,
		Name: fmt.Sprintf("codex-%d", id),
		Type: convert.ProviderCodex,
		Key:  key,
		URL:  baseURL,
		CustomHeaders: map[string]string{
			"chatgpt-account-id": account,
		},
	}
}

func codexTurnStateTestDial(t *testing.T) *dial.Client {
	t.Helper()
	client, err := dial.New(dial.Options{Transport: http.DefaultTransport})
	if err != nil {
		t.Fatalf("构造拨号器失败: %v", err)
	}
	return client
}

func codexTurnStateTestForward(t *testing.T, request ClientRequest, provider Provider) {
	t.Helper()
	method := request.Method
	if method == "" {
		method = http.MethodPost
	}
	path := request.Path
	if path == "" {
		path = "/v1/responses"
	}
	pc, err := pctx.New(pctx.Init{
		Method:  method,
		Path:    path,
		Headers: request.Headers,
		Body:    http.NoBody,
	})
	if err != nil {
		t.Fatalf("构造 pctx 失败: %v", err)
	}
	deps := Deps{
		Dial:   codexTurnStateTestDial(t),
		Facts:  PlanFacts{Client: request},
		Limits: Limits{RetryDelay: time.Millisecond},
	}
	result, err := Forward(context.Background(), pc, &Candidate{Provider: provider}, deps)
	if err != nil {
		t.Fatalf("Forward 失败: %v", err)
	}
	if result == nil || result.StatusCode != http.StatusOK {
		t.Fatalf("Forward 结果不符: %+v", result)
	}
}

func codexTurnStateTestPlan(t *testing.T, request ClientRequest, provider Provider) *Plan {
	t.Helper()
	plan, err := BuildPlan(PlanInput{Client: request, Target: Target{Provider: provider}})
	if err != nil {
		t.Fatalf("BuildPlan 失败: %v", err)
	}
	return plan
}

func TestCodexTurnStateHTTPRoundsAndIsolation(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		seen = append(seen, request.Header.Clone())
		count := len(seen)
		mu.Unlock()
		writer.Header().Set("content-type", "text/event-stream")
		writer.Header().Set(dial.CodexTurnStateHeader, fmt.Sprintf("state-%d", count))
		writer.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(writer, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\"}}\n\n")
	}))
	defer server.Close()

	const (
		userID = int64(9101)
		keyID  = int64(9202)
		thread = "turn-thread-1"
	)
	providerA := codexTurnStateTestProvider(8101, "sk-codex-a", "acct-a", server.URL)
	providerAAccount2 := codexTurnStateTestProvider(8101, "sk-codex-a", "acct-a2", server.URL)
	providerB := codexTurnStateTestProvider(8102, "sk-codex-b", "acct-b", server.URL)

	steps := []struct {
		name     string
		request  ClientRequest
		provider Provider
		want     string
	}{
		{"first", codexTurnStateClientRequest(t, userID, keyID, thread, "turn-1", ""), providerA, ""},
		{"same-turn", codexTurnStateClientRequest(t, userID, keyID, thread, "turn-1", ""), providerA, "state-1"},
		{"same-turn-updated", codexTurnStateClientRequest(t, userID, keyID, thread, "turn-1", "client-leak"), providerA, "state-2"},
		{"other-turn", codexTurnStateClientRequest(t, userID, keyID, thread, "turn-2", "state-3"), providerA, ""},
		{"other-thread", codexTurnStateClientRequest(t, userID, keyID, "turn-thread-2", "turn-1", "state-3"), providerA, ""},
		{"other-user", codexTurnStateClientRequest(t, userID+1, keyID, thread, "turn-1", "state-3"), providerA, ""},
		{"other-key", codexTurnStateClientRequest(t, userID, keyID+1, thread, "turn-1", "state-3"), providerA, ""},
		{"other-account", codexTurnStateClientRequest(t, userID, keyID, thread, "turn-1", "state-3"), providerB, ""},
		{"other-workspace", codexTurnStateClientRequest(t, userID, keyID, thread, "turn-1", "state-3"), providerAAccount2, ""},
		{"trusted-beats-client", codexTurnStateClientRequest(t, userID, keyID, thread, "turn-1", "client-leak"), providerA, "state-3"},
		{"no-evidence-for-new-turn", codexTurnStateClientRequest(t, userID, keyID, thread, "turn-3", "state-3"), providerA, ""},
	}
	for index, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			codexTurnStateTestForward(t, step.request, step.provider)
			mu.Lock()
			got := ""
			if index < len(seen) {
				got = seen[index].Get(dial.CodexTurnStateHeader)
			}
			mu.Unlock()
			if got != step.want {
				t.Fatalf("第 %d 次上游收到 %s = %q，期望 %q", index+1, dial.CodexTurnStateHeader, got, step.want)
			}
		})
	}
	mu.Lock()
	total := len(seen)
	mu.Unlock()
	if total != len(steps) {
		t.Fatalf("上游请求数 = %d，期望 %d", total, len(steps))
	}
}

func TestCodexTurnStateExtraction(t *testing.T) {
	cases := []struct {
		name     string
		metadata any
		headers  http.Header
		want     ClientTurnMetadata
	}{
		{
			name:     "client-metadata",
			metadata: map[string]any{"thread_id": "thread-a", "turn_id": "turn-a"},
			want:     ClientTurnMetadata{ThreadID: "thread-a", TurnID: "turn-a"},
		},
		{
			name: "nested-turn-metadata",
			metadata: map[string]any{
				"x-codex-turn-metadata": `{"thread_id":"thread-b","turn_id":"turn-b"}`,
			},
			want: ClientTurnMetadata{ThreadID: "thread-b", TurnID: "turn-b"},
		},
		{
			name:    "header-fallback",
			headers: http.Header{"X-Codex-Turn-Metadata": []string{`{"thread_id":"thread-c","turn_id":"turn-c"}`}},
			want:    ClientTurnMetadata{ThreadID: "thread-c", TurnID: "turn-c"},
		},
		{
			name:     "missing-turn",
			metadata: map[string]any{"thread_id": "thread-d"},
		},
		{
			name:     "invalid-whitespace",
			metadata: map[string]any{"thread_id": " thread ", "turn_id": "turn-e"},
		},
		{
			name:     "invalid-control",
			metadata: map[string]any{"thread_id": "thread\x01", "turn_id": "turn-f"},
		},
		{
			name:     "invalid-too-long",
			metadata: map[string]any{"thread_id": strings.Repeat("a", maxClientTurnIdentifier+1), "turn_id": "turn-g"},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := ExtractClientTurn(testCase.metadata, testCase.headers)
			if got != testCase.want {
				t.Fatalf("ExtractClientTurn = %+v，期望 %+v", got, testCase.want)
			}
		})
	}
}

func codexTurnStateReadResponse(t *testing.T, response *dial.Response) {
	t.Helper()
	if response == nil {
		t.Fatal("预期拿到响应")
	}
	if response.Body != nil {
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Fatalf("读取响应失败: %v", err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatalf("关闭响应失败: %v", err)
		}
	}
}

func codexTurnStateHTTPContext(t *testing.T, sessionID string) *pctx.Context {
	t.Helper()
	headers := http.Header{}
	headers.Set("content-type", "application/json")
	headers.Set("session-id", sessionID)
	headers.Set("thread-id", sessionID)
	headers.Set("x-session-id", sessionID)
	pc, err := pctx.New(pctx.Init{Method: http.MethodPost, Path: "/v1/responses", Headers: headers, Body: http.NoBody})
	if err != nil {
		t.Fatalf("构造 pctx 失败: %v", err)
	}
	pc.SetAuth(pctx.AuthState{UserID: 9501, KeyID: 9602})
	return pc
}

func TestCodexTurnStateHTTPWSSessionReuse(t *testing.T) {
	var mu sync.Mutex
	var handshakes []http.Header
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		handshakes = append(handshakes, request.Header.Clone())
		count := len(handshakes)
		mu.Unlock()
		writer.Header().Set(dial.CodexTurnStateHeader, fmt.Sprintf("http-ws-state-%d", count))
		conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			if _, _, err := conn.Read(request.Context()); err != nil {
				return
			}
			for _, frame := range []string{
				`{"type":"response.created","response":{"id":"resp_ws","model":"gpt-5-codex"}}`,
				`{"type":"response.output_text.delta","delta":"ok"}`,
				`{"type":"response.completed","response":{"usage":{"input_tokens":3,"output_tokens":1}}}`,
			} {
				if err := conn.Write(request.Context(), websocket.MessageText, []byte(frame)); err != nil {
					return
				}
			}
		}
	}))
	defer server.Close()

	provider := codexTurnStateTestProvider(8301, "sk-http-ws", "acct-http-ws", server.URL)
	deps := Deps{
		Dial:           codexTurnStateTestDial(t),
		WS:             upws.New(upws.Options{ConnectTimeout: 2 * time.Second, HeadersTimeout: 2 * time.Second, BodyIdleTimeout: 2 * time.Second}),
		WSHTTPSessions: upws.NewHTTPSessionPool(upws.HTTPSessionPoolOptions{MaxSessions: 4, IdleTTL: time.Minute}),
		WSEligible:     func(context.Context, *pctx.Context, Provider) bool { return true },
	}
	sessionOne := "sess-http-ws-1"
	requestTurn1 := codexTurnStateClientRequest(t, 9501, 9602, "http-ws-thread", "http-ws-turn-1", "client-leak")
	for _, name := range []string{"session-id", "thread-id", "x-session-id"} {
		requestTurn1.Headers.Set(name, sessionOne)
	}
	planTurn1 := codexTurnStateTestPlan(t, requestTurn1, provider)
	pcOne := codexTurnStateHTTPContext(t, sessionOne)
	if _, ok := HTTPResponsesSessionFor(pcOne); !ok {
		t.Fatal("HTTP Responses 会话条件应成立")
	}
	if !planTurn1.ClientStream {
		t.Fatal("测试计划应为流式")
	}

	run := func(pc *pctx.Context, plan *Plan) *AttemptOutcome {
		t.Helper()
		outcome := &AttemptOutcome{ProviderID: provider.ID, EndpointID: 11}
		response, _, failure := deps.wsAttemptChecked(context.Background(), pc, provider, plan, outcome)
		if failure != nil {
			t.Fatalf("HTTP→WS 尝试失败: %+v", failure)
		}
		if outcome.WS == nil || !outcome.WS.Connected {
			t.Fatalf("HTTP→WS 应连接成功: %+v", outcome.WS)
		}
		codexTurnStateReadResponse(t, response)
		return outcome
	}

	first := run(pcOne, planTurn1)
	if first.WS.Reused {
		t.Fatal("首轮 HTTP→WS 应为新建连接")
	}
	second := run(pcOne, planTurn1)
	if !second.WS.Reused {
		t.Fatal("同一 HTTP 会话的同轮请求应复用上游 WS 连接")
	}

	requestTurn2 := codexTurnStateClientRequest(t, 9501, 9602, "http-ws-thread", "http-ws-turn-2", "http-ws-state-1")
	for _, name := range []string{"session-id", "thread-id", "x-session-id"} {
		requestTurn2.Headers.Set(name, sessionOne)
	}
	planTurn2 := codexTurnStateTestPlan(t, requestTurn2, provider)
	third := run(pcOne, planTurn2)
	if !third.WS.Reused {
		t.Fatal("同一会话的下一轮不应因轮次绑定而重建连接")
	}

	sessionTwo := "sess-http-ws-2"
	requestReconnect := codexTurnStateClientRequest(t, 9501, 9602, "http-ws-thread", "http-ws-turn-1", "client-leak")
	for _, name := range []string{"session-id", "thread-id", "x-session-id"} {
		requestReconnect.Headers.Set(name, sessionTwo)
	}
	planReconnect := codexTurnStateTestPlan(t, requestReconnect, provider)
	pcTwo := codexTurnStateHTTPContext(t, sessionTwo)
	fourth := run(pcTwo, planReconnect)
	if fourth.WS.Reused {
		t.Fatal("新 HTTP 会话应重新握手")
	}

	mu.Lock()
	got := append([]http.Header(nil), handshakes...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("握手次数 = %d，期望 2", len(got))
	}
	if value := got[0].Get(dial.CodexTurnStateHeader); value != "" {
		t.Fatalf("首次握手不应带状态（客户端原始头已剥离），得到 %q", value)
	}
	if value := got[1].Get(dial.CodexTurnStateHeader); value != "http-ws-state-1" {
		t.Fatalf("新会话重连应带同一轮可信状态 http-ws-state-1，得到 %q", value)
	}
}

func TestCodexTurnStateWSHandshakeReconnectAndFallback(t *testing.T) {
	var mu sync.Mutex
	var handshakes []http.Header
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		handshakes = append(handshakes, request.Header.Clone())
		count := len(handshakes)
		mu.Unlock()
		if count == 1 {
			writer.Header().Set(dial.CodexTurnStateHeader, "ws-state-1")
		} else {
			writer.Header().Set(dial.CodexTurnStateHeader, "ws-state-2")
		}
		conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			if _, _, err := conn.Read(request.Context()); err != nil {
				return
			}
			for _, frame := range []string{
				`{"type":"response.created","response":{"id":"resp_ws","model":"gpt-5-codex"}}`,
				`{"type":"response.output_text.delta","delta":"ok"}`,
				`{"type":"response.completed","response":{"usage":{"input_tokens":3,"output_tokens":1}}}`,
			} {
				if err := conn.Write(request.Context(), websocket.MessageText, []byte(frame)); err != nil {
					return
				}
			}
		}
	}))
	defer server.Close()

	const (
		userID = int64(9301)
		keyID  = int64(9402)
		thread = "ws-turn-thread"
	)
	provider := codexTurnStateTestProvider(8201, "sk-ws-a", "acct-ws-a", server.URL)
	providerB := codexTurnStateTestProvider(8202, "sk-ws-b", "acct-ws-b", server.URL)

	requestTurn1 := codexTurnStateClientRequest(t, userID, keyID, thread, "turn-1", "client-leak")
	planTurn1 := codexTurnStateTestPlan(t, requestTurn1, provider)
	if planTurn1.Headers.Get(dial.CodexTurnStateHeader) != "" {
		t.Fatal("客户端原始 turn-state 不得留在计划头里")
	}
	deps := Deps{
		Dial:       codexTurnStateTestDial(t),
		WS:         upws.New(upws.Options{ConnectTimeout: 2 * time.Second, HeadersTimeout: 2 * time.Second, BodyIdleTimeout: 2 * time.Second}),
		WSEligible: func(context.Context, *pctx.Context, Provider) bool { return true },
	}
	wsPC := wsTestContext(t, "websocket")
	wsAttempt := func(plan *Plan, provider Provider) {
		t.Helper()
		outcome := &AttemptOutcome{ProviderID: provider.ID, EndpointID: 7}
		response, _, failure := deps.wsAttemptChecked(context.Background(), wsPC, provider, plan, outcome)
		if failure != nil {
			t.Fatalf("wsAttempt 失败: %+v", failure)
		}
		if outcome.WS == nil || !outcome.WS.Connected {
			t.Fatalf("wsAttempt 应连接成功: %+v", outcome.WS)
		}
		codexTurnStateReadResponse(t, response)
	}

	wsAttempt(planTurn1, provider)
	wsAttempt(planTurn1, provider)
	requestTurn2 := codexTurnStateClientRequest(t, userID, keyID, thread, "turn-2", "ws-state-2")
	planTurn2 := codexTurnStateTestPlan(t, requestTurn2, provider)
	wsAttempt(planTurn2, provider)
	requestOtherAccount := codexTurnStateClientRequest(t, userID, keyID, thread, "turn-1", "ws-state-1")
	planOtherAccount := codexTurnStateTestPlan(t, requestOtherAccount, providerB)
	wsAttempt(planOtherAccount, providerB)

	mu.Lock()
	got := append([]http.Header(nil), handshakes...)
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("握手次数 = %d，期望 4", len(got))
	}
	wants := []string{"", "ws-state-1", "", ""}
	for index, want := range wants {
		if value := got[index].Get(dial.CodexTurnStateHeader); value != want {
			t.Fatalf("第 %d 次握手 header = %q，期望 %q", index+1, value, want)
		}
	}

	t.Run("fallback-http", func(t *testing.T) {
		var fallbackMu sync.Mutex
		var httpHeaders []http.Header
		fallbackServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if strings.EqualFold(request.Header.Get("Upgrade"), "websocket") {
				writer.Header().Set(dial.CodexTurnStateHeader, "rejected-ws-state")
				writer.WriteHeader(http.StatusUnauthorized)
				return
			}
			fallbackMu.Lock()
			httpHeaders = append(httpHeaders, request.Header.Clone())
			count := len(httpHeaders)
			fallbackMu.Unlock()
			writer.Header().Set("content-type", "application/json")
			if count == 1 {
				writer.Header().Set(dial.CodexTurnStateHeader, "http-state-1")
			}
			writer.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(writer, `{"id":"resp_1","object":"response","status":"completed"}`)
		}))
		defer fallbackServer.Close()

		fallbackProvider := codexTurnStateTestProvider(8203, "sk-ws-fallback", "acct-ws-fallback", fallbackServer.URL)
		fallbackRequest := codexTurnStateClientRequest(t, userID, keyID, "fallback-thread", "fallback-turn", "")
		fallbackRequest.Body = []byte(strings.Replace(string(fallbackRequest.Body), `"stream":true`, `"stream":false`, 1))
		codexTurnStateTestForward(t, fallbackRequest, fallbackProvider)

		fallbackPlan := codexTurnStateTestPlan(t, fallbackRequest, fallbackProvider)
		fallbackOutcome := &AttemptOutcome{ProviderID: fallbackProvider.ID, EndpointID: 8}
		fallbackDeps := Deps{
			Dial:       codexTurnStateTestDial(t),
			WS:         upws.New(upws.Options{ConnectTimeout: 2 * time.Second, HeadersTimeout: 2 * time.Second, BodyIdleTimeout: 2 * time.Second}),
			WSEligible: func(context.Context, *pctx.Context, Provider) bool { return true },
			Facts:      PlanFacts{Client: fallbackRequest},
		}
		response, failure := fallbackDeps.executeStreamAttempt(context.Background(), wsTestContext(t, "websocket"),
			fallbackProvider, fallbackPlan, fallbackOutcome, StreamOptions{Format: convert.FormatResponse})
		if failure != nil {
			t.Fatalf("HTTP 回落尝试失败: %+v", failure)
		}
		if response == nil || response.Stream != nil {
			t.Fatalf("回落 HTTP 应返回非流式响应: %+v", response)
		}
		if fallbackOutcome.WS == nil || !fallbackOutcome.WS.DowngradedToHTTP {
			t.Fatalf("预期 WS 握手失败后回落 HTTP: %+v", fallbackOutcome.WS)
		}
		fallbackMu.Lock()
		httpCount := len(httpHeaders)
		var last http.Header
		if httpCount > 0 {
			last = httpHeaders[httpCount-1]
		}
		fallbackMu.Unlock()
		if httpCount != 2 {
			t.Fatalf("HTTP 请求数 = %d，期望 2", httpCount)
		}
		if value := last.Get(dial.CodexTurnStateHeader); value != "http-state-1" {
			t.Fatalf("WS 回落 HTTP 请求头 = %q，期望 %q", value, "http-state-1")
		}
	})
}

func TestCodexTurnState(t *testing.T) {
	t.Run("chat_http_path_strips_untrusted_turn_state", func(t *testing.T) {
		var mu sync.Mutex
		var seen http.Header
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			mu.Lock()
			seen = request.Header.Clone()
			mu.Unlock()
			writer.Header().Set("content-type", "application/json")
			writer.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(writer, `{"id":"chatcmpl_1","object":"chat.completion","created":1,"model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		}))
		defer server.Close()
		headers := http.Header{}
		headers.Set("content-type", "application/json")
		headers.Set(dial.CodexTurnStateHeader, "client-leak")
		headers.Set("x-custom-keep", "keep-me")
		body := []byte(`{"model":"gpt-4o-mini","stream":false,"messages":[{"role":"user","content":"ping"}]}`)
		request := ClientRequest{
			Method:  http.MethodPost,
			Path:    "/v1/chat/completions",
			Headers: headers,
			Format:  convert.FormatOpenAI,
			Model:   "gpt-4o-mini",
			Body:    body,
			HasBody: true,
			UserID:  9701,
			KeyID:   9802,
		}
		provider := Provider{
			ID:   8401,
			Name: "chat",
			Type: convert.ProviderOpenAICompatible,
			Key:  "sk-chat",
			URL:  server.URL,
			CustomHeaders: map[string]string{
				"x-codex-turn-state": "custom-leak",
				"x-provider-keep":    "provider-ok",
			},
		}
		codexTurnStateTestForward(t, request, provider)
		mu.Lock()
		gotState := seen.Get(dial.CodexTurnStateHeader)
		gotKeep := seen.Get("X-Custom-Keep")
		gotProviderKeep := seen.Get("X-Provider-Keep")
		mu.Unlock()
		if gotState != "" {
			t.Fatalf("非 Codex HTTP 出站不得透传未验证的 %s: %q", dial.CodexTurnStateHeader, gotState)
		}
		if gotKeep != "keep-me" || gotProviderKeep != "provider-ok" {
			t.Fatalf("其他客户端/供应商头不应受影响: client=%q provider=%q", gotKeep, gotProviderKeep)
		}
	})

	t.Run("all_plans_strip_untrusted_turn_state", func(t *testing.T) {
		headers := http.Header{}
		headers.Set("content-type", "application/json")
		headers["x-codex-turn-state"] = []string{"client-leak"}
		headers.Set("x-custom-keep", "keep-me")
		cases := []struct {
			name     string
			client   ClientRequest
			provider Provider
		}{
			{
				name: "claude",
				client: ClientRequest{
					Method: http.MethodPost, Path: "/v1/messages", Headers: headers,
					Format: convert.FormatClaude, Model: "claude-sonnet-4-5-20250929",
					Body: []byte(claudeRequestBody), HasBody: true,
				},
				provider: Provider{ID: 8402, Type: convert.ProviderClaude, Key: "sk-claude", URL: "https://claude.example.com"},
			},
			{
				name: "openai_chat",
				client: ClientRequest{
					Method: http.MethodPost, Path: "/v1/chat/completions", Headers: headers,
					Format: convert.FormatOpenAI, Model: "gpt-4o-mini",
					Body: []byte(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"ping"}]}`), HasBody: true,
				},
				provider: Provider{ID: 8403, Type: convert.ProviderOpenAICompatible, Key: "sk-chat", URL: "https://chat.example.com"},
			},
			{
				name: "gemini_passthrough",
				client: ClientRequest{
					Method: http.MethodPost, Path: "/v1beta/models/gemini-2.5-flash:generateContent", Headers: headers,
					Format: convert.FormatGemini, Model: "gemini-2.5-flash",
					Body: []byte(`{"contents":[]}`), HasBody: true,
				},
				provider: Provider{ID: 8404, Type: convert.ProviderGemini, Key: "sk-gemini", URL: "https://gemini.example.com"},
			},
		}
		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				plan, err := BuildPlan(PlanInput{Client: testCase.client, Target: Target{Provider: testCase.provider}})
				if err != nil {
					t.Fatalf("BuildPlan 失败: %v", err)
				}
				request := plan.Request()
				for _, outbound := range []http.Header{plan.Headers, request.Headers} {
					if got := outbound.Get(dial.CodexTurnStateHeader); got != "" {
						t.Fatalf("%s 出站计划透传了客户端 %s: %q", testCase.name, dial.CodexTurnStateHeader, got)
					}
					if got := outbound.Get("X-Custom-Keep"); got != "keep-me" {
						t.Fatalf("%s 出站计划丢了其他头: %q", testCase.name, got)
					}
				}
			})
		}
	})

	t.Run("codex_trusted_state_still_injected", func(t *testing.T) {
		var mu sync.Mutex
		var seen []http.Header
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			mu.Lock()
			seen = append(seen, request.Header.Clone())
			mu.Unlock()
			writer.Header().Set("content-type", "text/event-stream")
			writer.Header().Set(dial.CodexTurnStateHeader, "trusted-state")
			writer.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(writer, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\"}}\n\n")
		}))
		defer server.Close()
		provider := codexTurnStateTestProvider(8405, "sk-codex-keep", "acct-keep", server.URL)
		request := codexTurnStateClientRequest(t, 9901, 9912, "thread-keep", "turn-keep", "client-leak")
		codexTurnStateTestForward(t, request, provider)
		codexTurnStateTestForward(t, request, provider)
		mu.Lock()
		got := append([]http.Header(nil), seen...)
		mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("上游请求数 = %d，期望 2", len(got))
		}
		if value := got[0].Get(dial.CodexTurnStateHeader); value != "" {
			t.Fatalf("首次请求不应带客户端原始状态: %q", value)
		}
		if value := got[1].Get(dial.CodexTurnStateHeader); value != "trusted-state" {
			t.Fatalf("同一轮重试应注入可信状态 trusted-state，得到 %q", value)
		}
	})
}
