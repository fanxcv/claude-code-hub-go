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

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
)

type toolRecallCapture struct {
	body     string
	length   int64
	auth     string
	encoding string
}

func resetToolRecallTest(t *testing.T) {
	t.Helper()
	toolRecallDefault.reset()
	t.Cleanup(toolRecallDefault.reset)
}

func toolRecallTestPctx(t *testing.T, userID, keyID int64, session string) *pctx.Context {
	t.Helper()
	pc, err := pctx.New(pctx.Init{
		Method:  "POST",
		Path:    "/v1/chat/completions",
		Headers: newClientHeaders("content-type", "application/json"),
	})
	if err != nil {
		t.Fatalf("构造 pctx 失败: %v", err)
	}
	if userID > 0 && keyID > 0 {
		pc.SetAuth(pctx.AuthState{UserID: userID, KeyID: keyID, APIKey: "sk-client"})
	}
	if session != "" {
		pc.SetStableSession(session)
	}
	pc.SetPersistDebugArtifacts(true)
	return pc
}

func toolRecallChatFacts(body string) PlanFacts {
	model := ""
	var parsed struct {
		Model string `json:"model"`
	}
	if json.Unmarshal([]byte(body), &parsed) == nil {
		model = parsed.Model
	}
	if model == "" {
		model = "tool-recall-model"
	}
	return PlanFacts{Client: ClientRequest{
		Method:  "POST",
		Path:    "/v1/chat/completions",
		Headers: newClientHeaders("content-type", "application/json"),
		Format:  convert.FormatOpenAI,
		Model:   model,
		Body:    []byte(body),
		HasBody: true,
	}}
}

func toolRecallChatCandidate(id int64, url, key string) *Candidate {
	return &Candidate{Provider: Provider{
		ID:               id,
		Name:             "chat-upstream",
		Type:             convert.ProviderOpenAICompatible,
		Key:              key,
		URL:              url,
		MaxRetryAttempts: intPointer(1),
	}}
}

func toolRecallForward(t *testing.T, pc *pctx.Context, candidate *Candidate, body string) (*Result, error) {
	t.Helper()
	deps := Deps{Dial: newTestDial(t), Facts: toolRecallChatFacts(body), Limits: Limits{RetryDelay: time.Millisecond}}
	return Forward(context.Background(), pc, candidate, deps)
}

func toolRecallForwardStream(t *testing.T, pc *pctx.Context, candidate *Candidate, body string) (*StreamResult, error) {
	t.Helper()
	deps := Deps{Dial: newTestDial(t), Facts: toolRecallChatFacts(body), Limits: Limits{RetryDelay: time.Millisecond}}
	return ForwardStream(context.Background(), pc, candidate, deps, StreamOptions{Format: convert.FormatOpenAI})
}

func readToolRecallBody(t *testing.T, r *http.Request) string {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("读取上游请求正文失败: %v", err)
	}
	return string(body)
}

func toolRecallAssistantMessage(callID, name, args, reasoning string) string {
	id, _ := json.Marshal(callID)
	fnName, _ := json.Marshal(name)
	argsJSON, _ := json.Marshal(args)
	message := fmt.Sprintf(`{"role":"assistant","content":null,"tool_calls":[{"id":%s,"type":"function","function":{"name":%s,"arguments":%s}}]}`,
		id, fnName, argsJSON)
	if reasoning != "" {
		value, _ := json.Marshal(reasoning)
		message = strings.TrimSuffix(message, "}") + `,"reasoning_content":` + string(value) + "}"
	}
	return message
}

func toolRecallToolMessage(callID string) string {
	id, _ := json.Marshal(callID)
	return fmt.Sprintf(`{"role":"tool","tool_call_id":%s,"content":"result"}`, id)
}

func toolRecallChatBody(model, assistant, tool string) string {
	parts := []string{`{"role":"user","content":"go"}`, assistant}
	if tool != "" {
		parts = append(parts, tool)
	}
	return fmt.Sprintf(`{"model":%q,"messages":[%s]}`, model, strings.Join(parts, ","))
}

func TestToolRecallStreamFragmentsAndReplay(t *testing.T) {
	resetToolRecallTest(t)
	var mu sync.Mutex
	var captures []toolRecallCapture
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readToolRecallBody(t, r)
		mu.Lock()
		index := len(captures)
		captures = append(captures, toolRecallCapture{
			body:     body,
			length:   r.ContentLength,
			auth:     r.Header.Get("Authorization"),
			encoding: r.Header.Get("Accept-Encoding"),
		})
		mu.Unlock()
		if index == 0 {
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			chunks := []string{
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"step \"}}]}\n\n",
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"one\"}}]}\n\n",
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_stream\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\"}}]}}]}\n\n",
				"data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"x\\\"}\"}}]}}]}\n\n",
				"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n",
				"data: [DONE]\n\n",
			}
			for _, chunk := range chunks {
				_, _ = w.Write([]byte(chunk))
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			}
			return
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-2","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(server.Close)

	pc := toolRecallTestPctx(t, 7, 11, "sess-stream-1")
	candidate := toolRecallChatCandidate(21, server.URL, "sk-upstream-secret")
	firstBody := `{"model":"tool-recall-model","stream":true,"messages":[{"role":"user","content":"go"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}}]}`
	result, err := toolRecallForwardStream(t, pc, candidate, firstBody)
	if err != nil {
		t.Fatalf("首轮流式请求失败: %v", err)
	}
	if result.Stream == nil {
		t.Fatal("首轮应返回流")
	}
	if _, outcome := consumeStream(t, result.Stream); outcome.Kind != TerminalCompleted {
		t.Fatalf("首轮终态 = %q (%v)", outcome.Kind, outcome.Err)
	}

	secondBody := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_stream", "lookup", `{"q":"x"}`, ""),
		toolRecallToolMessage("call_stream"))
	pc2 := toolRecallTestPctx(t, 7, 11, "sess-stream-1")
	forwarded, err := toolRecallForward(t, pc2, candidate, secondBody)
	if err != nil {
		t.Fatalf("次轮请求失败: %v", err)
	}
	if string(forwarded.Body) != `{"id":"chatcmpl-2","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}` {
		t.Fatalf("响应正文被改写: %s", forwarded.Body)
	}
	mu.Lock()
	if len(captures) != 2 {
		mu.Unlock()
		t.Fatalf("上游捕获次数 = %d", len(captures))
	}
	second := captures[1]
	mu.Unlock()
	if !strings.Contains(second.body, `"reasoning_content":"step one"`) {
		t.Fatalf("次轮未补回 reasoning_content: %s", second.body)
	}
	if second.length != int64(len(second.body)) {
		t.Fatalf("ContentLength = %d，实际 %d", second.length, len(second.body))
	}
	if second.auth != "Bearer sk-upstream-secret" {
		t.Fatalf("鉴权头丢失: %q", second.auth)
	}
	if second.encoding != "identity" {
		t.Fatalf("Accept-Encoding 语义变化: %q", second.encoding)
	}
	if !strings.Contains(second.body, `"tool_calls":[{"id":"call_stream","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]`) {
		t.Fatalf("原有 tool_calls 被改写: %s", second.body)
	}

	thirdBody := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_stream", "lookup", `{"q":"x"}`, "client-kept"),
		toolRecallToolMessage("call_stream"))
	pc3 := toolRecallTestPctx(t, 7, 11, "sess-stream-1")
	if _, err := toolRecallForward(t, pc3, candidate, thirdBody); err != nil {
		t.Fatalf("客户端自带字段请求失败: %v", err)
	}
	mu.Lock()
	third := captures[2]
	mu.Unlock()
	if third.body != thirdBody {
		t.Fatalf("客户端已有非空字段时正文不应改动:\n got: %s\nwant: %s", third.body, thirdBody)
	}

	emptyBody := strings.Replace(thirdBody, `"reasoning_content":"client-kept"`, `"reasoning_content":""`, 1)
	if _, err := toolRecallForward(t, toolRecallTestPctx(t, 7, 11, "sess-stream-1"), candidate, emptyBody); err != nil {
		t.Fatalf("空字段回填请求失败: %v", err)
	}
	mu.Lock()
	emptyCaptured := captures[3].body
	mu.Unlock()
	if strings.Count(emptyCaptured, `"reasoning_content"`) != 1 || !strings.Contains(emptyCaptured, `"reasoning_content":"step one"`) {
		t.Fatalf("空字段应被原字段替换且不产生重复键: %s", emptyCaptured)
	}
}

func TestToolRecallNonStreamRecordsAndDiscardsIncomplete(t *testing.T) {
	resetToolRecallTest(t)
	var mu sync.Mutex
	var captures []toolRecallCapture
	var mode int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readToolRecallBody(t, r)
		mu.Lock()
		captures = append(captures, toolRecallCapture{body: body, length: r.ContentLength})
		current := mode
		mu.Unlock()
		switch current {
		case 0:
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"reasoning_content":"nonstream-reason","tool_calls":[{"id":"call_ns","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"x\"}"}}]},"finish_reason":"tool_calls"}]}`))
		case 1:
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\",\"reasoning_content\":\"cut-reason\",\"tool_calls\":[{\"index\":0,\"id\":\"call_cut\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\\\"x\\\"}\"}}]}}]}\n\n"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		default:
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
		}
	}))
	t.Cleanup(server.Close)

	pc := toolRecallTestPctx(t, 7, 11, "sess-ns-1")
	candidate := toolRecallChatCandidate(21, server.URL, "sk-upstream-secret")
	firstBody := `{"model":"tool-recall-model","messages":[{"role":"user","content":"go"}]}`
	if _, err := toolRecallForward(t, pc, candidate, firstBody); err != nil {
		t.Fatalf("非流式首轮失败: %v", err)
	}
	nextBody := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_ns", "lookup", `{"q":"x"}`, ""),
		toolRecallToolMessage("call_ns"))
	if _, err := toolRecallForward(t, toolRecallTestPctx(t, 7, 11, "sess-ns-1"), candidate, nextBody); err != nil {
		t.Fatalf("非流式次轮失败: %v", err)
	}
	mu.Lock()
	restored := captures[1].body
	mu.Unlock()
	if !strings.Contains(restored, `"reasoning_content":"nonstream-reason"`) {
		t.Fatalf("非流式未补回字段: %s", restored)
	}

	mu.Lock()
	mode = 1
	mu.Unlock()
	streamBody := `{"model":"tool-recall-model","stream":true,"messages":[{"role":"user","content":"go"}]}`
	cutResult, err := toolRecallForwardStream(t, toolRecallTestPctx(t, 7, 11, "sess-cut-1"), candidate, streamBody)
	if err != nil {
		t.Fatalf("未结束流请求失败: %v", err)
	}
	_, _ = consumeStream(t, cutResult.Stream)
	mu.Lock()
	mode = 2
	mu.Unlock()
	cutNext := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_cut", "lookup", `{"q":"x"}`, ""),
		toolRecallToolMessage("call_cut"))
	if _, err := toolRecallForward(t, toolRecallTestPctx(t, 7, 11, "sess-cut-1"), candidate, cutNext); err != nil {
		t.Fatalf("未结束流后的次轮失败: %v", err)
	}
	mu.Lock()
	afterCut := captures[len(captures)-1].body
	mu.Unlock()
	if strings.Contains(afterCut, "cut-reason") {
		t.Fatalf("未结束流不应被记录: %s", afterCut)
	}
}

func TestToolRecallCanceledStreamIsNotRecorded(t *testing.T) {
	resetToolRecallTest(t)
	release := make(chan struct{})
	defer close(release)
	var mu sync.Mutex
	var captures []toolRecallCapture
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readToolRecallBody(t, r)
		mu.Lock()
		index := len(captures)
		captures = append(captures, toolRecallCapture{body: body})
		mu.Unlock()
		if index == 0 {
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\",\"reasoning_content\":\"cancel-reason\",\"tool_calls\":[{\"index\":0,\"id\":\"call_cancel\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\\\"x\\\"}\"}}]}}]}\n\n"))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			<-release
			return
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(server.Close)

	pc := toolRecallTestPctx(t, 7, 11, "sess-cancel-1")
	candidate := toolRecallChatCandidate(21, server.URL, "sk-upstream-secret")
	streamBody := `{"model":"tool-recall-model","stream":true,"messages":[{"role":"user","content":"go"}]}`
	result, err := toolRecallForwardStream(t, pc, candidate, streamBody)
	if err != nil {
		t.Fatalf("取消流请求失败: %v", err)
	}
	if _, err := result.Stream.Read(make([]byte, 1024)); err != nil {
		t.Fatalf("读取首块失败: %v", err)
	}
	result.Stream.ClientCancel(nil)
	<-result.Stream.completion

	next := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_cancel", "lookup", `{"q":"x"}`, ""),
		toolRecallToolMessage("call_cancel"))
	if _, err := toolRecallForward(t, toolRecallTestPctx(t, 7, 11, "sess-cancel-1"), candidate, next); err != nil {
		t.Fatalf("取消后的次轮失败: %v", err)
	}
	mu.Lock()
	after := captures[len(captures)-1].body
	mu.Unlock()
	if strings.Contains(after, "cancel-reason") {
		t.Fatalf("取消的流不应被记录: %s", after)
	}
}

func TestToolRecallScopeAndPairingIsolation(t *testing.T) {
	resetToolRecallTest(t)
	var mu sync.Mutex
	var captures []toolRecallCapture
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readToolRecallBody(t, r)
		mu.Lock()
		index := len(captures)
		captures = append(captures, toolRecallCapture{body: body, length: r.ContentLength})
		mu.Unlock()
		if index == 0 {
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"scope-reason\",\"tool_calls\":[{\"index\":0,\"id\":\"call_scope\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\\\"x\\\"}\"}}]}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(server.Close)

	candidate := toolRecallChatCandidate(21, server.URL, "sk-upstream-secret")
	firstBody := `{"model":"tool-recall-model","stream":true,"messages":[{"role":"user","content":"go"}]}`
	first, err := toolRecallForwardStream(t, toolRecallTestPctx(t, 7, 11, "sess-scope-1"), candidate, firstBody)
	if err != nil {
		t.Fatalf("首轮流式失败: %v", err)
	}
	_, _ = consumeStream(t, first.Stream)

	baseAssistant := toolRecallAssistantMessage("call_scope", "lookup", `{"q":"x"}`, "")
	baseTool := toolRecallToolMessage("call_scope")
	baseBody := toolRecallChatBody("tool-recall-model", baseAssistant, baseTool)
	run := func(pc *pctx.Context, cand *Candidate, body string) string {
		t.Helper()
		if _, err := toolRecallForward(t, pc, cand, body); err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		return captures[len(captures)-1].body
	}

	otherSession := run(toolRecallTestPctx(t, 7, 11, "sess-scope-2"), candidate, baseBody)
	if strings.Contains(otherSession, "scope-reason") {
		t.Fatalf("跨会话不应补回: %s", otherSession)
	}
	otherAuth := run(toolRecallTestPctx(t, 8, 11, "sess-scope-1"), candidate, baseBody)
	if strings.Contains(otherAuth, "scope-reason") {
		t.Fatalf("跨用户不应补回: %s", otherAuth)
	}
	anonymousPC := toolRecallTestPctx(t, 0, 0, "sess-scope-1")
	anonymous := run(anonymousPC, candidate, baseBody)
	if strings.Contains(anonymous, "scope-reason") {
		t.Fatalf("匿名请求不应补回: %s", anonymous)
	}
	noRetainPC := toolRecallTestPctx(t, 7, 11, "sess-scope-1")
	noRetainPC.SetPersistDebugArtifacts(false)
	noRetain := run(noRetainPC, candidate, baseBody)
	if strings.Contains(noRetain, "scope-reason") {
		t.Fatalf("不允许保留策略下不应补回: %s", noRetain)
	}
	otherModelBody := toolRecallChatBody("other-model", baseAssistant, baseTool)
	otherModel := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), candidate, otherModelBody)
	if strings.Contains(otherModel, "scope-reason") {
		t.Fatalf("不同模型不应补回: %s", otherModel)
	}
	otherProvider := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), toolRecallChatCandidate(22, server.URL, "sk-upstream-secret"), baseBody)
	if strings.Contains(otherProvider, "scope-reason") {
		t.Fatalf("不同供应商不应补回: %s", otherProvider)
	}
	otherCredential := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), toolRecallChatCandidate(21, server.URL, "sk-other-credential"), baseBody)
	if strings.Contains(otherCredential, "scope-reason") {
		t.Fatalf("不同凭据不应补回: %s", otherCredential)
	}
	otherIDBody := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_other", "lookup", `{"q":"x"}`, ""), toolRecallToolMessage("call_other"))
	if got := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), candidate, otherIDBody); strings.Contains(got, "scope-reason") {
		t.Fatalf("不同 call id 不应补回: %s", got)
	}
	wrongNameBody := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_scope", "other", `{"q":"x"}`, ""), baseTool)
	if got := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), candidate, wrongNameBody); strings.Contains(got, "scope-reason") {
		t.Fatalf("不同工具名不应补回: %s", got)
	}
	wrongArgsBody := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_scope", "lookup", `{"q":"y"}`, ""), baseTool)
	if got := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), candidate, wrongArgsBody); strings.Contains(got, "scope-reason") {
		t.Fatalf("不同工具参数不应补回: %s", got)
	}
	orphanBody := `{"model":"tool-recall-model","messages":[{"role":"user","content":"go"}` + "," + baseAssistant + "," + baseTool + `,{"role":"tool","tool_call_id":"call_extra","content":"orphan"}]}`
	if got := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), candidate, orphanBody); strings.Contains(got, "scope-reason") {
		t.Fatalf("孤立结果不应补回: %s", got)
	}
	unpairedBody := toolRecallChatBody("tool-recall-model", baseAssistant, "")
	if got := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), candidate, unpairedBody); strings.Contains(got, "scope-reason") {
		t.Fatalf("异常配对不应补回: %s", got)
	}
	ownBody := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_scope", "lookup", `{"q":"x"}`, "client-owned"), baseTool)
	own := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), candidate, ownBody)
	if !strings.Contains(own, "client-owned") || strings.Contains(own, "scope-reason") {
		t.Fatalf("已有非空字段被覆盖: %s", own)
	}
	control := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), candidate, baseBody)
	if !strings.Contains(control, `"reasoning_content":"scope-reason"`) {
		t.Fatalf("匹配请求应补回: %s", control)
	}
	if toolRecallDefault.diagCount("orphan_tool_result") == 0 || toolRecallDefault.diagCount("unpaired_tool_calls") == 0 || toolRecallDefault.diagCount("call_mismatch") == 0 {
		t.Fatalf("异常/错配应有脱敏计数: %+v", toolRecallDefault.diag)
	}
	toolRecallDefault.mu.Lock()
	toolRecallDefault.now = func() time.Time { return time.Now().Add(toolRecallTTL + time.Minute) }
	toolRecallDefault.mu.Unlock()
	expired := run(toolRecallTestPctx(t, 7, 11, "sess-scope-1"), candidate, baseBody)
	if strings.Contains(expired, "scope-reason") {
		t.Fatalf("过期条目不应补回: %s", expired)
	}
}

func TestToolRecallHedgeWinnerOnly(t *testing.T) {
	resetToolRecallTest(t)
	release := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
	defer closeRelease()
	var mu sync.Mutex
	var loserBodies, winnerBodies []string
	loserServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readToolRecallBody(t, r)
		mu.Lock()
		index := len(loserBodies)
		loserBodies = append(loserBodies, body)
		mu.Unlock()
		if index == 0 {
			<-release
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"loser-reason\",\"tool_calls\":[{\"index\":0,\"id\":\"call_loser\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\\\"x\\\"}\"}}]}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(loserServer.Close)
	winnerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readToolRecallBody(t, r)
		mu.Lock()
		index := len(winnerBodies)
		winnerBodies = append(winnerBodies, body)
		mu.Unlock()
		if index == 0 {
			w.Header().Set("content-type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"winner-reason\",\"tool_calls\":[{\"index\":0,\"id\":\"call_winner\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\\\"x\\\"}\"}}]}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(winnerServer.Close)

	harness := newHedgeHarness(t)
	harness.pc = toolRecallTestPctx(t, 7, 11, "sess-hedge-1")
	harness.withRequestID(1)
	harness.deps.Facts = toolRecallChatFacts(`{"model":"tool-recall-model","stream":true,"messages":[{"role":"user","content":"go"}]}`)
	harness.options.Format = convert.FormatOpenAI
	initial := &Candidate{Provider: Provider{
		ID:                          31,
		Name:                        "loser",
		Type:                        convert.ProviderOpenAICompatible,
		Key:                         "sk-upstream-secret",
		URL:                         loserServer.URL,
		MaxRetryAttempts:            intPointer(1),
		FirstByteTimeoutStreamingMS: 1,
	}}
	second := &Candidate{Provider: Provider{
		ID:               32,
		Name:             "winner",
		Type:             convert.ProviderOpenAICompatible,
		Key:              "sk-upstream-secret",
		URL:              winnerServer.URL,
		MaxRetryAttempts: intPointer(1),
	}}
	harness.setSelect([]*Candidate{second})
	biller := newBillRecorder()
	harness.withBillLosers(biller)
	result, err := runHedgeWithThreshold(t, harness, initial)
	if err != nil {
		t.Fatalf("竞速请求失败: %v", err)
	}
	if result.Provider.ID != 32 {
		t.Fatalf("胜者 = %d", result.Provider.ID)
	}
	_, _ = consumeStream(t, result.Stream)
	closeRelease()
	select {
	case <-biller.done:
	case <-time.After(5 * time.Second):
		t.Fatal("等待输家引流超时")
	}

	loserNext := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_loser", "lookup", `{"q":"x"}`, ""),
		toolRecallToolMessage("call_loser"))
	if _, err := toolRecallForward(t, toolRecallTestPctx(t, 7, 11, "sess-hedge-1"), toolRecallChatCandidate(31, loserServer.URL, "sk-upstream-secret"), loserNext); err != nil {
		t.Fatalf("回放输家请求失败: %v", err)
	}
	winnerNext := toolRecallChatBody("tool-recall-model",
		toolRecallAssistantMessage("call_winner", "lookup", `{"q":"x"}`, ""),
		toolRecallToolMessage("call_winner"))
	if _, err := toolRecallForward(t, toolRecallTestPctx(t, 7, 11, "sess-hedge-1"), toolRecallChatCandidate(32, winnerServer.URL, "sk-upstream-secret"), winnerNext); err != nil {
		t.Fatalf("回放胜者请求失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(loserBodies) != 2 || len(winnerBodies) != 2 {
		t.Fatalf("回放请求数 = loser:%d winner:%d", len(loserBodies), len(winnerBodies))
	}
	if strings.Contains(loserBodies[1], "loser-reason") {
		t.Fatalf("竞速败者不应被恢复: %s", loserBodies[1])
	}
	if !strings.Contains(winnerBodies[1], `"reasoning_content":"winner-reason"`) {
		t.Fatalf("竞速胜者应被恢复: %s", winnerBodies[1])
	}
}
