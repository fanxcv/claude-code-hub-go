package upws

import (
	"context"
	"encoding/json"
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

func codexTurnStateBindingUpstream(t *testing.T) (*httptest.Server, func() []http.Header, func(int) []string) {
	t.Helper()
	var mu sync.Mutex
	var handshakes []http.Header
	frames := map[int][]string{}
	var connSeq atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		handshakes = append(handshakes, request.Header.Clone())
		index := len(handshakes)
		mu.Unlock()
		writer.Header().Set(dial.CodexTurnStateHeader, fmt.Sprintf("up-state-%d", index))
		conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		connID := int(connSeq.Add(1))
		seq := 0
		for {
			_, data, err := conn.Read(request.Context())
			if err != nil {
				return
			}
			seq++
			mu.Lock()
			frames[connID] = append(frames[connID], string(data))
			mu.Unlock()
			respID := fmt.Sprintf("resp_%d_%d", connID, seq)
			for _, frame := range wsNativeDeltaEvents(respID, fmt.Sprintf("reply-%d-%d", connID, seq)) {
				if err := conn.Write(request.Context(), websocket.MessageText, []byte(frame)); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	return server,
		func() []http.Header {
			mu.Lock()
			defer mu.Unlock()
			out := make([]http.Header, len(handshakes))
			for i, header := range handshakes {
				out[i] = header.Clone()
			}
			return out
		},
		func(connID int) []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), frames[connID]...)
		}
}

func TestCodexTurnState(t *testing.T) {
	server, handshakes, framesOn := codexTurnStateBindingUpstream(t)
	dialer := newWSReuseTestDialer()
	endpoint := server.URL + "/v1/responses"
	bindingA := codexTurnStateWSBinding(7101, "sk-bind-a", "acct-bind-a", endpoint, "thread-bind", "turn-1")
	bindingB := codexTurnStateWSBinding(7101, "sk-bind-a", "acct-bind-a", endpoint, "thread-bind", "turn-2")
	if bindingA == nil || bindingB == nil {
		t.Fatal("应构造出有效轮次状态隔离键")
	}
	request := func(binding *dial.TurnStateBinding, body []byte) Request {
		headers := http.Header{"Authorization": []string{"Bearer sk-test"}}
		headers.Set(dial.CodexTurnStateHeader, "client-leak")
		return Request{
			EndpointURL: endpoint,
			Headers:     headers,
			Body:        body,
			SessionID:   "sess-turn-state-bind",
			ProviderID:  7101,
			EndpointID:  10,
			TurnState:   binding,
			NativeDelta: true,
		}
	}
	user1 := wsNativeDeltaUser("turn 1")
	user2 := wsNativeDeltaUser("turn 2")
	user3 := wsNativeDeltaUser("turn 3")
	firstBody := wsNativeDeltaBody(t, []json.RawMessage{user1}, nil)

	seedCtx, cancelSeed := context.WithCancel(context.Background())
	defer cancelSeed()
	seedSession := WithSession(seedCtx)
	seed, _ := wsNativeDeltaDialRequest(t, dialer, seedSession, request(bindingA, firstBody))
	if seed.Reused {
		t.Fatalf("首次握手不应复用: %+v", seed)
	}
	assistant11 := wsNativeDeltaAssistant("resp_1_1", "reply-1-1")
	secondBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant11, user2}, nil)
	unboundReuse, _ := wsNativeDeltaDialRequest(t, dialer, seedSession, request(bindingB, secondBody))
	if !unboundReuse.Reused {
		t.Fatalf("未在握手注入状态的连接应允许跨轮复用: %+v", unboundReuse)
	}
	conn1Frames := framesOn(1)
	if len(conn1Frames) != 2 {
		t.Fatalf("首个连接应收到 2 帧，实得 %d", len(conn1Frames))
	}
	fields, _ := wsNativeDeltaFrame(t, conn1Frames[1])
	if got := wsNativeDeltaFrameString(t, fields, "previous_response_id"); got != "resp_1_1" {
		t.Fatalf("未绑定连接跨轮复用应发增量，previous_response_id = %q", got)
	}

	boundCtx, cancelBound := context.WithCancel(context.Background())
	defer cancelBound()
	boundSession := WithSession(boundCtx)
	bound, _ := wsNativeDeltaDialRequest(t, dialer, boundSession, request(bindingA, firstBody))
	if bound.Reused {
		t.Fatalf("新会话应重新握手: %+v", bound)
	}
	assistant21 := wsNativeDeltaAssistant("resp_2_1", "reply-2-1")
	thirdBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant21, user2}, nil)
	boundReuse, _ := wsNativeDeltaDialRequest(t, dialer, boundSession, request(bindingA, thirdBody))
	if !boundReuse.Reused {
		t.Fatalf("同一绑定的握手连接应可复用: %+v", boundReuse)
	}
	conn2Frames := framesOn(2)
	if len(conn2Frames) != 2 {
		t.Fatalf("已注入状态的连接应收到 2 帧，实得 %d", len(conn2Frames))
	}
	fields, _ = wsNativeDeltaFrame(t, conn2Frames[1])
	if got := wsNativeDeltaFrameString(t, fields, "previous_response_id"); got != "resp_2_1" {
		t.Fatalf("同一绑定复用应发增量，previous_response_id = %q", got)
	}

	assistant22 := wsNativeDeltaAssistant("resp_2_2", "reply-2-2")
	fourthBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant21, user2, assistant22, user3}, nil)
	switched, _ := wsNativeDeltaDialRequest(t, dialer, boundSession, request(bindingB, fourthBody))
	if switched.Reused || switched.ConnectMS == nil {
		t.Fatalf("不同绑定不得复用已注入状态的握手连接，应发帧前关闭换新: %+v", switched)
	}
	if got := len(framesOn(2)); got != 2 {
		t.Fatalf("旧连接不应再收到新请求帧，实得 %d 帧", got)
	}
	conn3Frames := framesOn(3)
	if len(conn3Frames) != 1 {
		t.Fatalf("换新后的连接应收到 1 帧，实得 %d", len(conn3Frames))
	}
	fields, _ = wsNativeDeltaFrame(t, conn3Frames[0])
	if _, has := fields["previous_response_id"]; has {
		t.Fatalf("绑定不符换新必须发 full: %s", conn3Frames[0])
	}
	if items := wsNativeDeltaFrameInput(t, fields); len(items) != 5 {
		t.Fatalf("绑定不符换新应发完整 input（5 项），实得 %d", len(items))
	}

	nilCtx, cancelNil := context.WithCancel(context.Background())
	defer cancelNil()
	nilSession := WithSession(nilCtx)
	nilBound, _ := wsNativeDeltaDialRequest(t, dialer, nilSession, request(bindingA, firstBody))
	if nilBound.Reused {
		t.Fatalf("新会话应重新握手: %+v", nilBound)
	}
	assistant41 := wsNativeDeltaAssistant("resp_4_1", "reply-4-1")
	nilBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant41, user2}, nil)
	noTurn, _ := wsNativeDeltaDialRequest(t, dialer, nilSession, request(nil, nilBody))
	if noTurn.Reused || noTurn.ConnectMS == nil {
		t.Fatalf("无轮次绑定的请求不得复用已注入状态的握手连接: %+v", noTurn)
	}
	conn5Frames := framesOn(5)
	if len(conn5Frames) != 1 {
		t.Fatalf("无轮次换新连接应收到 1 帧，实得 %d", len(conn5Frames))
	}
	fields, _ = wsNativeDeltaFrame(t, conn5Frames[0])
	if _, has := fields["previous_response_id"]; has {
		t.Fatalf("无轮次换新必须发 full: %s", conn5Frames[0])
	}
	if items := wsNativeDeltaFrameInput(t, fields); len(items) != 3 {
		t.Fatalf("无轮次换新应发完整 input（3 项），实得 %d", len(items))
	}

	got := handshakes()
	if len(got) != 5 {
		t.Fatalf("握手次数 = %d，期望 5", len(got))
	}
	wants := []string{"", "up-state-1", "", "up-state-2", ""}
	for index, want := range wants {
		if value := got[index].Get(dial.CodexTurnStateHeader); value != want {
			t.Fatalf("第 %d 次握手 %s = %q，期望 %q", index+1, dial.CodexTurnStateHeader, value, want)
		}
	}
}
