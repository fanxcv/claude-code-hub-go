package dataplane

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/ws"
)

// wsReuseTestServer 是可多次握手/多轮应答的假 codex 上游。
type wsReuseTestServer struct {
	server    *httptest.Server
	upgrades  atomic.Int32
	wsTurns   atomic.Int32
	httpTurns atomic.Int32
	tcpNew    atomic.Int32
	connSeq   atomic.Int32
}

// wsReuseWriteEvents 向一条上游 WS 连接写出标准 Responses 事件流。
func wsReuseWriteEvents(ctx context.Context, conn *websocket.Conn, connID, turn int) error {
	events := []string{
		fmt.Sprintf(`{"type":"response.created","response":{"id":"resp_ws_%d_%d","model":"%s"}}`, connID, turn, wsE2EModel),
		`{"type":"response.output_text.delta","delta":"ok"}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":3,"output_tokens":1}}}`,
	}
	for _, event := range events {
		if err := conn.Write(ctx, websocket.MessageText, []byte(event)); err != nil {
			return err
		}
	}
	return nil
}

// newWSReuseTestServer 起假上游；onWSTurn 返回 false 表示读完本轮帧后直接断开（不回任何事件）。
func newWSReuseTestServer(
	t *testing.T,
	onWSTurn func(connID, turn int) bool,
	onHTTP func(writer http.ResponseWriter, request *http.Request),
) *wsReuseTestServer {
	t.Helper()
	server := &wsReuseTestServer{}
	ctx, cancel := context.WithCancel(context.Background())
	server.server = httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !ws.IsUpgrade(request) {
			server.httpTurns.Add(1)
			if onHTTP != nil {
				onHTTP(writer, request)
				return
			}
			writer.Header().Set("Content-Type", "text/event-stream")
			for _, event := range []string{
				`{"type":"response.created","response":{"id":"resp_http","model":"` + wsE2EModel + `"}}`,
				`{"type":"response.output_text.delta","delta":"http"}`,
				`{"type":"response.completed","response":{"usage":{"input_tokens":3,"output_tokens":1}}}`,
			} {
				_, _ = fmt.Fprintf(writer, "data: %s\n\n", event)
			}
			return
		}
		conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		server.upgrades.Add(1)
		connID := int(server.connSeq.Add(1))
		defer conn.CloseNow()
		for turn := 1; ; turn++ {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
			server.wsTurns.Add(1)
			if onWSTurn != nil && !onWSTurn(connID, turn) {
				return
			}
			if err := wsReuseWriteEvents(ctx, conn, connID, turn); err != nil {
				return
			}
		}
	}))
	server.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			server.tcpNew.Add(1)
		}
	}
	server.server.Start()
	t.Cleanup(func() {
		cancel()
		server.server.Close()
	})
	return server
}

func wsReuseStartEdge(t *testing.T, handler *Handler) *httptest.Server {
	t.Helper()
	edge := ws.New(ws.Options{Inner: handler, Logger: logx.New(nil)})
	server := httptest.NewServer(edge)
	t.Cleanup(server.Close)
	return server
}

func wsReuseDialEdge(t *testing.T, edgeURL string) (*websocket.Conn, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(edgeURL, "http")+"/v1/responses", &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + wsE2EKey},
			"x-api-key":     []string{wsE2EKey},
		},
	})
	if err != nil {
		t.Fatalf("客户端 WS 建连失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn, ctx
}

// wsReuseSendTurn 发一轮 response.create，读到终态或错误帧即返回。
func wsReuseSendTurn(t *testing.T, ctx context.Context, conn *websocket.Conn, turn int) []string {
	t.Helper()
	frame := fmt.Sprintf(`{"type":"response.create","model":%q,"input":"turn %d"}`, wsE2EModel, turn)
	if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
		t.Fatalf("第 %d 轮发帧失败: %v", turn, err)
	}
	var events []string
	for {
		_, payload, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("第 %d 轮读帧失败: %v（已收到 %v）", turn, err, events)
		}
		text := string(payload)
		events = append(events, text)
		if strings.Contains(text, `"type":"response.completed"`) || strings.Contains(text, `"type":"error"`) {
			return events
		}
	}
}

func wsReuseResponseID(events []string) string {
	for _, event := range events {
		var frame struct {
			Type     string `json:"type"`
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		if json.Unmarshal([]byte(event), &frame) == nil && frame.Type == "response.created" {
			return frame.Response.ID
		}
	}
	return ""
}

// wsReuseWaitChainItems 等到第 wantStream 个流式结算或第 wantNonStream 个非流式结算出现后取链项。
func wsReuseWaitChainItems(t *testing.T, settler *fakeSettler, wantStream, wantNonStream int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		settler.mu.Lock()
		var attempts []forward.AttemptOutcome
		ready := false
		if wantStream > 0 && len(settler.stream) >= wantStream {
			attempts = settler.stream[wantStream-1].Attempts
			ready = true
		}
		if wantNonStream > 0 && len(settler.nonStream) >= wantNonStream {
			attempts = settler.nonStream[wantNonStream-1].Attempts
			ready = true
		}
		settler.mu.Unlock()
		if ready {
			return decodeChainItems(t, chainDetailsSettler().providerChain(attempts))
		}
		if time.Now().After(deadline) {
			t.Fatal("等待本轮结算超时")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func wsReuseLookupInfo(t *testing.T, items []map[string]any, reason string) map[string]any {
	t.Helper()
	info := wsE2EFindItem(items, func(item map[string]any) bool {
		return item["reason"] == reason
	})
	if info == nil {
		t.Fatalf("链上缺少 %q 信息性条目: %v", reason, items)
	}
	return info
}

// TestWSReuseSerialTurnsShareOneUpstreamSocket 是 A 的主钉子：同一条真实入站 WS 串行三轮，
// 对同一上游身份只发生一次握手，后两轮复用同一条连接；链上分别记录真实建连耗时与真实复用。
func TestWSReuseSerialTurnsShareOneUpstreamSocket(t *testing.T) {
	upstream := newWSReuseTestServer(t, nil, nil)
	handler, settler, _, _ := newWSE2EAssembly(t, &wsE2EUpstream{server: upstream.server}, wsE2EAssembly{
		providerType:     "codex",
		websocketEnabled: true,
	})
	edge := wsReuseStartEdge(t, handler)
	conn, ctx := wsReuseDialEdge(t, edge.URL)

	for turn := 1; turn <= 3; turn++ {
		events := wsReuseSendTurn(t, ctx, conn, turn)
		if strings.Contains(strings.Join(events, ""), `"type":"error"`) {
			t.Fatalf("第 %d 轮不应失败: %v", turn, events)
		}
		if !strings.Contains(events[len(events)-1], `"type":"response.completed"`) {
			t.Fatalf("第 %d 轮未收到终态: %v", turn, events)
		}
		info := wsReuseLookupInfo(t, wsReuseWaitChainItems(t, settler, turn, 0), forward.ReasonResponsesWSAttempted)
		if info["upstreamWsConnected"] != true || info["clientTransport"] != "websocket" {
			t.Fatalf("第 %d 轮 WS 连接事实不对: %v", turn, info)
		}
		if turn == 1 {
			if _, exists := info["upstreamWsReused"]; exists {
				t.Fatalf("首轮不应标复用: %v", info)
			}
			value, exists := info["upstreamWsConnectMs"]
			if !exists {
				t.Fatalf("新建连接应记录真实握手耗时: %v", info)
			}
			if ms, ok := value.(float64); !ok || ms < 0 {
				t.Fatalf("握手耗时应为非负数值，得到 %v", value)
			}
		} else {
			if info["upstreamWsReused"] != true {
				t.Fatalf("第 %d 轮应标真实复用: %v", turn, info)
			}
			if _, exists := info["upstreamWsConnectMs"]; exists {
				t.Fatalf("复用轮不得杜撰建连耗时（0 或其它）: %v", info)
			}
		}
	}

	if got := upstream.upgrades.Load(); got != 1 {
		t.Fatalf("三轮应只有 1 次上游握手，实得 %d", got)
	}
	if got := upstream.wsTurns.Load(); got != 3 {
		t.Fatalf("应在上游收到 3 轮请求，实得 %d", got)
	}
	if got := upstream.httpTurns.Load(); got != 0 {
		t.Fatalf("不应回落到 HTTP，实得 %d 次", got)
	}
	if got := upstream.tcpNew.Load(); got != 1 {
		t.Fatalf("上游只应建立 1 条 TCP 连接，实得 %d", got)
	}
}

// TestWSReuseSeparateFrontendsStayIsolated：两条不同前端连接各自持有会话槽，不共享上游连接。
func TestWSReuseSeparateFrontendsStayIsolated(t *testing.T) {
	upstream := newWSReuseTestServer(t, nil, nil)
	handler, _, _, _ := newWSE2EAssembly(t, &wsE2EUpstream{server: upstream.server}, wsE2EAssembly{
		providerType:     "codex",
		websocketEnabled: true,
	})
	edge := wsReuseStartEdge(t, handler)
	connA, ctxA := wsReuseDialEdge(t, edge.URL)
	connB, ctxB := wsReuseDialEdge(t, edge.URL)

	eventsA := wsReuseSendTurn(t, ctxA, connA, 1)
	eventsB := wsReuseSendTurn(t, ctxB, connB, 1)
	if strings.Contains(strings.Join(eventsA, ""), `"type":"error"`) ||
		strings.Contains(strings.Join(eventsB, ""), `"type":"error"`) {
		t.Fatalf("两条前端的首轮都不应失败: A=%v B=%v", eventsA, eventsB)
	}
	idA, idB := wsReuseResponseID(eventsA), wsReuseResponseID(eventsB)
	if idA == "" || idB == "" || idA == idB {
		t.Fatalf("两条前端不应串流，响应 id: A=%q B=%q", idA, idB)
	}
	if got := upstream.upgrades.Load(); got != 2 {
		t.Fatalf("两条前端应各建一条上游连接，握手数=%d", got)
	}

	eventsA = wsReuseSendTurn(t, ctxA, connA, 2)
	eventsB = wsReuseSendTurn(t, ctxB, connB, 2)
	if strings.Contains(strings.Join(eventsA, ""), `"type":"error"`) ||
		strings.Contains(strings.Join(eventsB, ""), `"type":"error"`) {
		t.Fatalf("两条前端的第二轮都不应失败: A=%v B=%v", eventsA, eventsB)
	}
	if got := upstream.upgrades.Load(); got != 2 {
		t.Fatalf("两条前端各自复用本连接，握手数应仍为 2，实得 %d", got)
	}
	if got := upstream.wsTurns.Load(); got != 4 {
		t.Fatalf("上游共应收到 4 轮请求，实得 %d", got)
	}
	if got := upstream.httpTurns.Load(); got != 0 {
		t.Fatalf("不应回落 HTTP，实得 %d 次", got)
	}
}

// TestWSReuseSentUncertainDoesNotReplay：复用连接上请求帧发出后上游直接断开，
// 结果不确定：不得降级 HTTP 重放，也不得换新连接重放；链上保留真实复用事实。
func TestWSReuseSentUncertainDoesNotReplay(t *testing.T) {
	upstream := newWSReuseTestServer(t, func(_ int, turn int) bool { return turn != 2 }, nil)
	handler, settler, _, _ := newWSE2EAssembly(t, &wsE2EUpstream{server: upstream.server}, wsE2EAssembly{
		providerType:     "codex",
		websocketEnabled: true,
	})
	edge := wsReuseStartEdge(t, handler)
	conn, ctx := wsReuseDialEdge(t, edge.URL)

	first := wsReuseSendTurn(t, ctx, conn, 1)
	if !strings.Contains(first[len(first)-1], `"type":"response.completed"`) {
		t.Fatalf("首轮应正常完成: %v", first)
	}

	second := wsReuseSendTurn(t, ctx, conn, 2)
	if strings.Contains(strings.Join(second, ""), `"type":"response.completed"`) {
		t.Fatalf("断开后的第二轮不应伪造成功: %v", second)
	}
	if !strings.Contains(second[len(second)-1], `"type":"error"`) {
		t.Fatalf("第二轮应收到错误帧: %v", second)
	}
	if got := upstream.httpTurns.Load(); got != 0 {
		t.Fatalf("发送后结果不确定不得降级 HTTP 重放，HTTP 命中=%d", got)
	}
	if got := upstream.wsTurns.Load(); got != 2 {
		t.Fatalf("不得重放请求帧，上游收到轮数=%d", got)
	}
	if got := upstream.upgrades.Load(); got != 1 {
		t.Fatalf("不得为本次尝试换新连接重放，握手数=%d", got)
	}

	info := wsReuseLookupInfo(t, wsReuseWaitChainItems(t, settler, 0, 1), forward.ReasonResponsesWSAttempted)
	if info["upstreamWsReused"] != true {
		t.Fatalf("本次尝试确实复用了连接，应记真实复用: %v", info)
	}
	if _, exists := info["upstreamWsConnected"]; exists {
		t.Fatalf("未收到首事件不得写 upstreamWsConnected: %v", info)
	}
	if _, exists := info["downgradedToHttp"]; exists {
		t.Fatalf("发送后不确定不得标降级: %v", info)
	}
	if _, exists := info["upstreamWsConnectMs"]; exists {
		t.Fatalf("复用轮不得杜撰建连耗时: %v", info)
	}
}

// TestWSReuseHandshakeRejectedFallsBackHTTP：握手阶段被拒（请求未发出）仍保留原来的安全降级。
func TestWSReuseHandshakeRejectedFallsBackHTTP(t *testing.T) {
	upstream := newWSE2EUpstream(t)
	upstream.rejectUpgradeStatus = http.StatusUnauthorized
	handler, _, _, _ := newWSE2EAssembly(t, upstream, wsE2EAssembly{
		providerType:     "codex",
		websocketEnabled: true,
	})
	edge := wsReuseStartEdge(t, handler)
	conn, ctx := wsReuseDialEdge(t, edge.URL)

	events := wsReuseSendTurn(t, ctx, conn, 1)
	if !strings.Contains(events[len(events)-1], `"type":"response.completed"`) {
		t.Fatalf("握手被拒后应回落 HTTP 完成本轮: %v", events)
	}
	if got := upstream.wsHits.Load(); got != 1 {
		t.Fatalf("应先尝试 1 次 WS 握手，实得 %d", got)
	}
	if got := upstream.httpHits.Load(); got != 1 {
		t.Fatalf("握手被拒后应回落 1 次 HTTP，实得 %d", got)
	}
}
