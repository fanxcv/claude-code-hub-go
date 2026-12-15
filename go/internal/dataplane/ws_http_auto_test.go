package dataplane

import (
	"bytes"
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
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// wsHTTPAutoUpstream 是同时接受 WS 升级与普通 HTTP 的假 Responses 上游。
type wsHTTPAutoUpstream struct {
	server *httptest.Server
	mu     sync.Mutex
	conns  int
	frames []string
	http   int
	paths  []string
}

func newWSHTTPAutoUpstream(t *testing.T) *wsHTTPAutoUpstream {
	t.Helper()
	upstream := &wsHTTPAutoUpstream{}
	ctx, cancel := context.WithCancel(context.Background())
	upstream.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !websocketAcceptable(request) {
			body, _ := io.ReadAll(request.Body)
			upstream.mu.Lock()
			upstream.http++
			upstream.paths = append(upstream.paths, request.URL.Path)
			upstream.mu.Unlock()
			var fields map[string]any
			_ = json.Unmarshal(body, &fields)
			stream, _ := fields["stream"].(bool)
			if !stream {
				item, _ := json.Marshal(map[string]any{
					"id":     "msg_http",
					"type":   "message",
					"role":   "assistant",
					"status": "completed",
					"content": []any{map[string]any{
						"type": "output_text", "text": "http-reply", "annotations": []any{},
					}},
				})
				writer.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(writer).Encode(map[string]any{
					"id": "resp_http", "object": "response", "model": wsE2EModel,
					"status": "completed", "output": []json.RawMessage{item},
					"usage": map[string]int{"input_tokens": 3, "output_tokens": 1, "total_tokens": 4},
				})
				return
			}
			writer.Header().Set("Content-Type", "text/event-stream")
			for _, event := range wsNativeDeltaDPEvents("resp_http", "http-reply") {
				_, _ = fmt.Fprintf(writer, "data: %s\n\n", event)
			}
			return
		}
		conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		upstream.mu.Lock()
		upstream.conns++
		connID := upstream.conns
		upstream.mu.Unlock()
		defer conn.CloseNow()
		seq := 0
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			seq++
			upstream.mu.Lock()
			upstream.frames = append(upstream.frames, string(data))
			upstream.mu.Unlock()
			for _, event := range wsNativeDeltaDPEvents(
				fmt.Sprintf("resp_%d_%d", connID, seq),
				fmt.Sprintf("reply-%d-%d", connID, seq),
			) {
				if err := conn.Write(ctx, websocket.MessageText, []byte(event)); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(func() {
		cancel()
		upstream.server.Close()
	})
	return upstream
}

func websocketAcceptable(request *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(request.Header.Get("Upgrade")), "websocket")
}

func (u *wsHTTPAutoUpstream) snapshot() (int, []string, int, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.conns, append([]string(nil), u.frames...), u.http, append([]string(nil), u.paths...)
}

type wsHTTPAutoAuth struct {
	users map[string]guard.AuthResolution
}

func (a wsHTTPAutoAuth) ResolveAPIKey(_ context.Context, key string) (guard.AuthResolution, error) {
	resolution, ok := a.users[key]
	if !ok {
		return guard.AuthResolution{}, guard.ErrKeyNotFound
	}
	return resolution, nil
}

func (a wsHTTPAutoAuth) User(_ context.Context, id int64) (guard.User, error) {
	return guard.User{ID: id, Name: fmt.Sprintf("u%d", id), IsEnabled: true}, nil
}

func (wsHTTPAutoAuth) MarkUserExpired(context.Context, int64) error { return nil }

func wsHTTPAutoHeaders(sessionID string, turn int) http.Header {
	headers := http.Header{}
	if sessionID != "" {
		headers.Set("Session-Id", sessionID)
		headers.Set("Thread-Id", sessionID)
	}
	headers.Set("x-codex-turn-metadata", fmt.Sprintf(
		`{"session_id":%q,"thread_id":%q,"turn_id":"turn-%d","turn_started_at_unix_ms":%d}`,
		sessionID, sessionID, turn, 1700000000000+turn,
	))
	headers.Set("x-client-request-id", fmt.Sprintf("req-%d", turn))
	headers.Set("x-codex-window-id", fmt.Sprintf("window-%d", turn))
	return headers
}

func wsHTTPAutoPost(
	t *testing.T,
	serverURL string,
	authKey string,
	sessionID string,
	turn int,
	stream bool,
	input []json.RawMessage,
	extra http.Header,
) (int, []string) {
	t.Helper()
	requestBody := map[string]any{
		"model":            wsE2EModel,
		"stream":           stream,
		"store":            false,
		"instructions":     "be brief",
		"prompt_cache_key": "cache-key-session",
		"tools":            []any{map[string]any{"type": "function", "name": "demo", "parameters": map[string]any{"type": "object"}}},
		"reasoning":        map[string]any{"effort": "high"},
		"input":            input,
	}
	raw, err := json.Marshal(requestBody)
	if err != nil {
		t.Fatalf("编码请求正文失败: %v", err)
	}
	request, err := http.NewRequest(http.MethodPost, serverURL+"/v1/responses", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+authKey)
	request.Header.Set("x-api-key", authKey)
	for name, values := range wsHTTPAutoHeaders(sessionID, turn) {
		request.Header[name] = values
	}
	for name, values := range extra {
		request.Header[name] = values
	}
	client := &http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("HTTP 请求失败: %v", err)
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(response.Body)
	return response.StatusCode, wsHTTPAutoSSEEvents(string(payload))
}

func wsHTTPAutoSSEEvents(payload string) []string {
	events := []string{}
	for _, line := range strings.Split(payload, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "" || data == "[DONE]" {
			continue
		}
		events = append(events, data)
	}
	return events
}

func wsHTTPAutoCompleted(t *testing.T, events []string) (string, []json.RawMessage) {
	t.Helper()
	for _, event := range events {
		var frame struct {
			Type     string `json:"type"`
			Response struct {
				ID     string            `json:"id"`
				Output []json.RawMessage `json:"output"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(event), &frame) != nil || frame.Type != "response.completed" {
			continue
		}
		return frame.Response.ID, frame.Response.Output
	}
	t.Fatalf("SSE 中没有 response.completed: %v", events)
	return "", nil
}

func TestWSHTTPAutoStreamingHTTPReusesUpstreamWS(t *testing.T) {
	upstream := newWSHTTPAutoUpstream(t)
	handler, settler, _, _ := newWSE2EAssembly(t, &wsE2EUpstream{server: upstream.server}, wsE2EAssembly{
		providerType:     "codex",
		websocketEnabled: true,
	})
	auth := wsHTTPAutoAuth{users: map[string]guard.AuthResolution{
		"key-a": {User: guard.User{ID: 1, Name: "u1", IsEnabled: true}, Key: guard.Key{ID: 2, Name: "k1", UserID: 1}},
		"key-b": {User: guard.User{ID: 1, Name: "u1", IsEnabled: true}, Key: guard.Key{ID: 3, Name: "k2", UserID: 1}},
	}}
	handler.options.Base.Auth = auth
	handler.options.Base.Users = auth
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	sessionA := "01a0918e-dd36-7501-a899-ad015221dec9"
	sessionB := "01a0918e-dd36-7501-a899-ad015221deca"
	history := []json.RawMessage{wsNativeDeltaDPUser("turn 1")}
	var lastOutput []json.RawMessage
	for turn := 1; turn <= 3; turn++ {
		if turn > 1 {
			history = append(history, lastOutput...)
			history = append(history, wsNativeDeltaDPUser(fmt.Sprintf("turn %d", turn)))
		}
		status, events := wsHTTPAutoPost(t, server.URL, "key-a", sessionA, turn, true, history, nil)
		if status != http.StatusOK {
			t.Fatalf("第 %d 轮 HTTP 状态码 = %d，事件=%v", turn, status, events)
		}
		_, lastOutput = wsHTTPAutoCompleted(t, events)
		items := wsReuseWaitChainItems(t, settler, turn, 0)
		info := wsReuseLookupInfo(t, items, forward.ReasonResponsesWSAttempted)
		if info["clientTransport"] != "http" {
			t.Fatalf("第 %d 轮 clientTransport 应为 http，得到 %v", turn, info["clientTransport"])
		}
		if info["upstreamWsConnected"] != true {
			t.Fatalf("第 %d 轮应连接上游 WS: %v", turn, info)
		}
		if turn > 1 && info["upstreamWsReused"] != true {
			t.Fatalf("第 %d 轮应复用同一上游 WS: %v", turn, info)
		}
	}

	conns, frames, httpHits, _ := upstream.snapshot()
	if conns != 1 || httpHits != 0 {
		t.Fatalf("三轮 HTTP SSE 应只握手 1 次 WS、0 次 HTTP，实际 WS=%d HTTP=%d", conns, httpHits)
	}
	if len(frames) != 3 {
		t.Fatalf("上游应收到 3 帧，实际 %d", len(frames))
	}
	if _, has := wsNativeDeltaDPFrameMap(t, frames[0])["previous_response_id"]; has {
		t.Fatalf("首轮必须全量发送: %s", frames[0])
	}
	for index := 1; index < 3; index++ {
		fields := wsNativeDeltaDPFrameMap(t, frames[index])
		if got := wsNativeDeltaDPFrameString(t, fields, "previous_response_id"); got == "" {
			t.Fatalf("第 %d 轮应为增量: %s", index+1, frames[index])
		}
		if items := wsNativeDeltaDPFrameInput(t, fields); len(items) != 1 {
			t.Fatalf("第 %d 轮增量 input 应只有 1 项，实际 %d", index+1, len(items))
		}
	}

	// 不同会话、不同鉴权 key 都不得复用会话 A 的 socket。
	for _, step := range []struct {
		name      string
		authKey   string
		sessionID string
		wantConns int
	}{
		{name: "不同会话新建连接", authKey: "key-a", sessionID: sessionB, wantConns: 2},
		{name: "不同 key 新建连接", authKey: "key-b", sessionID: sessionA, wantConns: 3},
		{name: "原会话原 key 仍复用", authKey: "key-a", sessionID: sessionA, wantConns: 3},
	} {
		status, events := wsHTTPAutoPost(t, server.URL, step.authKey, step.sessionID, 1, true, []json.RawMessage{wsNativeDeltaDPUser(step.name)}, nil)
		if status != http.StatusOK {
			t.Fatalf("%s: HTTP 状态码 = %d，事件=%v", step.name, status, events)
		}
		_, _ = wsHTTPAutoCompleted(t, events)
		gotConns, _, _, _ := upstream.snapshot()
		if gotConns != step.wantConns {
			t.Fatalf("%s: 上游 WS 连接数 = %d，期望 %d", step.name, gotConns, step.wantConns)
		}
	}

	// 没有标准会话头的请求（即使带可伪造的内部头）必须回原 HTTP 路线。
	_, currentFrames, _, _ := upstream.snapshot()
	beforeFrames := len(currentFrames)
	status, events := wsHTTPAutoPost(t, server.URL, "key-a", "", 1, true,
		[]json.RawMessage{wsNativeDeltaDPUser("no session")},
		http.Header{
			"x-cch-responses-ws-session": []string{"forged-session"},
			"x-cch-client-transport":     []string{"http"},
		},
	)
	if status != http.StatusOK {
		t.Fatalf("无会话 HTTP 回退状态码 = %d，事件=%v", status, events)
	}
	_, _ = wsHTTPAutoCompleted(t, events)
	conns, frames, httpHits, paths := upstream.snapshot()
	if conns != 3 || len(frames) != beforeFrames {
		t.Fatalf("无会话请求不得触发 WS: conns=%d frames=%d（原 %d）", conns, len(frames), beforeFrames)
	}
	if httpHits != 1 || len(paths) != 1 || paths[0] != "/v1/responses" {
		t.Fatalf("无会话请求应回原 HTTP /v1/responses: hits=%d paths=%v", httpHits, paths)
	}
}

func TestWSHTTPAutoNonStreamAndChatStayOnHTTP(t *testing.T) {
	upstream := newWSHTTPAutoUpstream(t)
	handler, _, _, _ := newWSE2EAssembly(t, &wsE2EUpstream{server: upstream.server}, wsE2EAssembly{
		providerType:     "codex",
		websocketEnabled: true,
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	sessionID := "01a0918e-dd36-7501-a899-ad015221dec9"
	status, _ := wsHTTPAutoPost(t, server.URL, wsE2EKey, sessionID, 1, false,
		[]json.RawMessage{wsNativeDeltaDPUser("non-stream")}, nil)
	if status != http.StatusOK {
		t.Fatalf("非流式 /v1/responses 状态码 = %d", status)
	}

	body := `{"model":"` + wsE2EModel + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("构造 Chat 请求失败: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+wsE2EKey)
	for name, values := range wsHTTPAutoHeaders(sessionID, 2) {
		request.Header[name] = values
	}
	response, err := (&http.Client{Timeout: 10 * time.Second}).Do(request)
	if err != nil {
		t.Fatalf("Chat 请求失败: %v", err)
	}
	_, _ = io.ReadAll(response.Body)
	_ = response.Body.Close()

	conns, _, httpHits, _ := upstream.snapshot()
	if conns != 0 {
		t.Fatalf("非流式与 Chat 入口不得触发上游 WS，实际握手 %d 次", conns)
	}
	if httpHits < 2 {
		t.Fatalf("非流式与 Chat 应走原 HTTP 路线，实际 HTTP 次数 %d", httpHits)
	}
}

func TestWSHTTPAutoEligibilityMatrix(t *testing.T) {
	on := hedgeTestSettings{settings: store.SystemSettings{EnableOpenAIResponsesWebsocket: true}}
	off := hedgeTestSettings{settings: store.SystemSettings{EnableOpenAIResponsesWebsocket: false}}
	newContext := func(mutate func(*pctx.Context)) *pctx.Context {
		headers := http.Header{
			"Content-Type": []string{"application/json"},
			"Session-Id":   []string{"01a0918e-dd36-7501-a899-ad015221dec9"},
			"Thread-Id":    []string{"01a0918e-dd36-7501-a899-ad015221dec9"},
		}
		pc, err := pctx.New(pctx.Init{
			Method: http.MethodPost, Path: "/v1/responses", Headers: headers,
		})
		if err != nil {
			t.Fatalf("构造 pctx 失败: %v", err)
		}
		pc.SetAuth(pctx.AuthState{KeyID: 2, UserID: 1, APIKey: "sk-test"})
		if mutate != nil {
			mutate(pc)
		}
		return pc
	}
	provider := forward.Provider{ID: 159, Type: convert.ProviderCodex}
	onJudge := wsEligibility(on)
	offJudge := wsEligibility(off)

	if !onJudge(context.Background(), newContext(nil), provider) {
		t.Fatal("已认证且带标准会话头的流式 HTTP /v1/responses 应具备资格")
	}
	if onJudge(context.Background(), newContext(func(pc *pctx.Context) {
		pc.SetAuth(pctx.AuthState{APIKey: "sk-test"})
	}), provider) {
		t.Fatal("鉴权身份为空不得触发")
	}
	if onJudge(context.Background(), newContext(func(pc *pctx.Context) {
		pc.SetHeader("Session-Id", "")
		pc.SetHeader("Thread-Id", "")
		pc.SetHeader("x-cch-responses-ws-session", "forged")
	}), provider) {
		t.Fatal("无标准会话头不得用内部头触发")
	}
	if onJudge(context.Background(), newContext(func(pc *pctx.Context) {
		pc.SetHeader("Content-Type", "multipart/form-data; boundary=x")
	}), provider) {
		t.Fatal("multipart 不得触发")
	}
	compactPC, _ := pctx.New(pctx.Init{
		Method: http.MethodPost, Path: "/v1/responses/compact", Headers: http.Header{
			"Content-Type": []string{"application/json"},
			"Session-Id":   []string{"01a0918e-dd36-7501-a899-ad015221dec9"},
			"Thread-Id":    []string{"01a0918e-dd36-7501-a899-ad015221dec9"},
		},
	})
	compactPC.SetAuth(pctx.AuthState{KeyID: 2, UserID: 1, APIKey: "sk-test"})
	if onJudge(context.Background(), compactPC, provider) {
		t.Fatal("/v1/responses/compact 不得触发")
	}
	if onJudge(context.Background(), newContext(nil), forward.Provider{ID: 159, Type: convert.ProviderClaude}) {
		t.Fatal("非 Responses 供应商类型不得触发")
	}
	if offJudge(context.Background(), newContext(nil), provider) {
		t.Fatal("全局开关关闭时不得触发")
	}
}
