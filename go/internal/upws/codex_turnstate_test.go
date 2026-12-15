package upws

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
)

func codexTurnStateWSBinding(providerID int64, credential, account, target, thread, turn string) *dial.TurnStateBinding {
	return dial.NewTurnStateBinding(dial.TurnStateInput{
		UserID:     4401,
		KeyID:      5502,
		ProviderID: providerID,
		Credential: credential,
		AccountHeaders: map[string]string{
			"chatgpt-account-id": account,
		},
		Target: target,
		Thread: thread,
		Turn:   turn,
	})
}

func codexTurnStateWSRequest(endpoint string, binding *dial.TurnStateBinding, clientState string) Request {
	headers := http.Header{"Authorization": []string{"Bearer sk-test"}}
	if clientState != "" {
		headers.Set(dial.CodexTurnStateHeader, clientState)
	}
	return Request{
		EndpointURL: endpoint,
		Headers:     headers,
		Body:        []byte(`{"model":"gpt-5-codex","stream":true}`),
		SessionID:   "sess-turn-state",
		ProviderID:  1,
		EndpointID:  10,
		TurnState:   binding,
	}
}

func codexTurnStateWSDial(t *testing.T, dialer *Dialer, ctx context.Context, req Request) Outcome {
	t.Helper()
	outcome := dialer.DialWS(ctx, req)
	if outcome.Response == nil {
		t.Fatalf("WS 建连应成功，得到 reason=%q err=%v", outcome.Reason, outcome.Err)
	}
	if _, err := io.Copy(io.Discard, outcome.Response.Body); err != nil {
		t.Fatalf("读取合成 SSE 失败: %v", err)
	}
	if err := outcome.Response.Body.Close(); err != nil {
		t.Fatalf("关闭合成响应失败: %v", err)
	}
	return outcome
}

func TestCodexTurnStateWSHandshakeReconnectAndIsolation(t *testing.T) {
	var mu sync.Mutex
	var handshakes []http.Header
	var upgrades atomic.Int64
	var rejectNext atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		handshakes = append(handshakes, request.Header.Clone())
		index := len(handshakes)
		mu.Unlock()
		if rejectNext.CompareAndSwap(true, false) {
			writer.Header().Set(dial.CodexTurnStateHeader, "rejected-state")
			writer.WriteHeader(http.StatusUnauthorized)
			return
		}
		upgrades.Add(1)
		writer.Header().Set(dial.CodexTurnStateHeader, fmt.Sprintf("ws-state-%d", index))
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

	target := server.URL + "/v1/responses"
	bindingA := codexTurnStateWSBinding(1, "sk-a", "acct-a", target, "thread-a", "turn-1")
	if bindingA == nil {
		t.Fatal("应构造出有效轮次状态隔离键")
	}
	dialer := New(Options{ConnectTimeout: 2 * time.Second, HeadersTimeout: 2 * time.Second, BodyIdleTimeout: 2 * time.Second})
	requestA := codexTurnStateWSRequest(target, bindingA, "client-leak")

	sessionCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sessionCtx = WithSession(sessionCtx)
	first := codexTurnStateWSDial(t, dialer, sessionCtx, requestA)
	if first.Reused {
		t.Fatalf("首次连接不应标记复用: %+v", first)
	}
	reused := codexTurnStateWSDial(t, dialer, sessionCtx, requestA)
	if !reused.Reused {
		t.Fatalf("同一入口会话的后续轮次应复用已有 socket: %+v", reused)
	}
	if got := upgrades.Load(); got != 1 {
		t.Fatalf("复用不应重新握手，握手数 = %d", got)
	}

	reconnected := codexTurnStateWSDial(t, dialer, context.Background(), requestA)
	if reconnected.Reused {
		t.Fatalf("新入口连接应新建握手: %+v", reconnected)
	}
	reconnectedUpdated := codexTurnStateWSDial(t, dialer, context.Background(), requestA)
	if reconnectedUpdated.Reused {
		t.Fatalf("无会话槽的请求应为新连接: %+v", reconnectedUpdated)
	}

	bindingTurn2 := codexTurnStateWSBinding(1, "sk-a", "acct-a", target, "thread-a", "turn-2")
	requestTurn2 := codexTurnStateWSRequest(target, bindingTurn2, "ws-state-1")
	codexTurnStateWSDial(t, dialer, context.Background(), requestTurn2)

	bindingAccountB := codexTurnStateWSBinding(2, "sk-b", "acct-b", target, "thread-a", "turn-1")
	requestAccountB := codexTurnStateWSRequest(target, bindingAccountB, "ws-state-1")
	codexTurnStateWSDial(t, dialer, context.Background(), requestAccountB)

	// 握手被拒的响应头不得被记录。
	rejectBinding := codexTurnStateWSBinding(3, "sk-reject", "acct-reject", target, "thread-reject", "turn-reject")
	requestReject := codexTurnStateWSRequest(target, rejectBinding, "")
	rejectNext.Store(true)
	rejectOutcome := dialer.DialWS(context.Background(), requestReject)
	if rejectOutcome.Response != nil {
		t.Fatal("401 握手不应返回成功响应")
	}
	codexTurnStateWSDial(t, dialer, context.Background(), requestReject)

	mu.Lock()
	got := append([]http.Header(nil), handshakes...)
	mu.Unlock()
	if len(got) != 7 {
		t.Fatalf("握手/请求次数 = %d，期望 7", len(got))
	}
	wants := map[int]string{
		// index 0: first handshake, client-supplied header stripped
		0: "",
		// index 1: reconnect after first successful handshake (state ws-state-1)
		1: "ws-state-1",
		// index 2: next new connection after response 2 recorded ws-state-2
		2: "ws-state-2",
		// index 3: new turn, no old state; client-supplied header stripped
		3: "",
		// index 4: another account, no state; client-supplied header stripped
		4: "",
		// index 5: rejected handshake with a response header; not recorded
		5: "",
		// index 6: retry after rejected handshake still has no state
		6: "",
	}
	for index, want := range wants {
		if value := got[index].Get(dial.CodexTurnStateHeader); value != want {
			t.Fatalf("第 %d 次握手 header = %q，期望 %q", index+1, value, want)
		}
	}
	if value := got[0].Get(strings.ToLower(dial.CodexTurnStateHeader)); value != "" {
		t.Fatalf("客户端原始头不应透传: %q", value)
	}
}
