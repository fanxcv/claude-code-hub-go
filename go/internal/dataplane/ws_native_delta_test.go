package dataplane

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
	"github.com/fanxcv/claude-code-hub-go/go/internal/ws"
)

type wsNativeDeltaDPUpstream struct {
	server *httptest.Server
	mu     sync.Mutex
	conns  int
	frames []string
}

func newWSNativeDeltaDPUpstream(
	t *testing.T,
	respond func(connID, seq int, frame map[string]any) []string,
) *wsNativeDeltaDPUpstream {
	t.Helper()
	upstream := &wsNativeDeltaDPUpstream{}
	ctx, cancel := context.WithCancel(context.Background())
	upstream.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !ws.IsUpgrade(request) {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		upstream.mu.Lock()
		upstream.conns++
		connID := upstream.conns
		upstream.mu.Unlock()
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
			var decoded map[string]any
			_ = json.Unmarshal(data, &decoded)
			for _, frame := range respond(connID, seq, decoded) {
				if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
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

func (u *wsNativeDeltaDPUpstream) snapshot() (int, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.conns, append([]string(nil), u.frames...)
}

func wsNativeDeltaDPEvents(respID, text string) []string {
	outputItem, _ := json.Marshal(map[string]any{
		"id":     "msg_" + respID,
		"type":   "message",
		"role":   "assistant",
		"status": "completed",
		"content": []any{map[string]any{
			"type":        "output_text",
			"text":        text,
			"annotations": []any{},
			"logprobs":    []any{},
		}},
	})
	created, _ := json.Marshal(map[string]any{
		"type":     "response.created",
		"response": map[string]any{"id": respID, "model": wsE2EModel},
	})
	delta, _ := json.Marshal(map[string]any{"type": "response.output_text.delta", "delta": text})
	completed, _ := json.Marshal(map[string]any{
		"type": "response.completed",
		"response": map[string]any{
			"id":     respID,
			"status": "completed",
			"output": []json.RawMessage{outputItem},
		},
	})
	return []string{string(created), string(delta), string(completed)}
}

func wsNativeDeltaDPUser(text string) json.RawMessage {
	encoded, _ := json.Marshal(map[string]string{"role": "user", "content": text})
	return encoded
}

func wsNativeDeltaDPFrameMap(t *testing.T, raw string) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("上游帧不是 JSON 对象: %v (%s)", err, raw)
	}
	var eventType string
	_ = json.Unmarshal(fields["type"], &eventType)
	if eventType != "response.create" {
		t.Fatalf("上游应收到 response.create 帧，得到 %q", eventType)
	}
	return fields
}

func wsNativeDeltaDPFrameString(t *testing.T, fields map[string]json.RawMessage, key string) string {
	t.Helper()
	raw, ok := fields[key]
	if !ok {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("字段 %s 不是字符串: %v", key, err)
	}
	return value
}

func wsNativeDeltaDPFrameInput(t *testing.T, fields map[string]json.RawMessage) []json.RawMessage {
	t.Helper()
	var items []json.RawMessage
	if err := json.Unmarshal(fields["input"], &items); err != nil {
		t.Fatalf("上游帧 input 应为数组: %v (%s)", err, fields["input"])
	}
	return items
}

func wsNativeDeltaDPSendTurn(
	t *testing.T,
	ctx context.Context,
	conn *websocket.Conn,
	mutate func(map[string]json.RawMessage),
	input []json.RawMessage,
) []string {
	t.Helper()
	inputRaw, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("编码 input 失败: %v", err)
	}
	fields := map[string]json.RawMessage{
		"type":         json.RawMessage(`"response.create"`),
		"model":        json.RawMessage(`"` + wsE2EModel + `"`),
		"store":        json.RawMessage(`false`),
		"instructions": json.RawMessage(`"be brief"`),
		"tools":        json.RawMessage(`[{"type":"function","name":"demo","parameters":{"type":"object"}}]`),
		"reasoning":    json.RawMessage(`{"effort":"high"}`),
		"input":        inputRaw,
	}
	if mutate != nil {
		mutate(fields)
	}
	frame, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("编码客户端帧失败: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, frame); err != nil {
		t.Fatalf("发送客户端帧失败: %v", err)
	}
	var events []string
	for {
		_, payload, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("读取客户端事件失败: %v（已收到 %v）", err, events)
		}
		text := string(payload)
		events = append(events, text)
		if strings.Contains(text, `"type":"response.completed"`) || strings.Contains(text, `"type":"error"`) {
			return events
		}
	}
}

func wsNativeDeltaDPCompleted(t *testing.T, events []string) (string, []json.RawMessage) {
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
	t.Fatalf("客户端事件中没有 response.completed: %v", events)
	return "", nil
}

func TestWSNativeDeltaAutomaticEligibility(t *testing.T) {
	on := hedgeTestSettings{settings: store.SystemSettings{EnableOpenAIResponsesWebsocket: true}}
	off := hedgeTestSettings{settings: store.SystemSettings{EnableOpenAIResponsesWebsocket: false}}
	wsPC := responsesTransportTestContext(t, "websocket")
	httpPC := responsesTransportTestContext(t, "http")
	onJudge := wsEligibility(on)
	offJudge := wsEligibility(off)
	eligibilityCases := []struct {
		name     string
		judge    wsEligibleFunc
		pc       *pctx.Context
		provider forward.Provider
		want     bool
	}{
		{"codex 自动走 WS", onJudge, wsPC, forward.Provider{ID: 301, Type: convert.ProviderCodex}, true},
		{"openai-compatible 自动走 WS", onJudge, wsPC, forward.Provider{ID: 301, Type: convert.ProviderOpenAICompatible}, true},
		{"claude 不支持 Responses", onJudge, wsPC, forward.Provider{ID: 301, Type: convert.ProviderClaude}, false},
		{"普通 HTTP 客户端不走 WS", onJudge, httpPC, forward.Provider{ID: 301, Type: convert.ProviderOpenAICompatible}, false},
		{"开关关闭否决 codex", offJudge, wsPC, forward.Provider{ID: 301, Type: convert.ProviderCodex}, false},
		{"开关关闭否决 openai-compatible", offJudge, wsPC, forward.Provider{ID: 301, Type: convert.ProviderOpenAICompatible}, false},
	}
	for _, tc := range eligibilityCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.judge(context.Background(), tc.pc, tc.provider); got != tc.want {
				t.Fatalf("wsEligibility 应为 %v，收到 %v", tc.want, got)
			}
		})
	}
}

func TestWSNativeDeltaDataplaneConnectionReuse(t *testing.T) {
	upstream := newWSNativeDeltaDPUpstream(t, func(connID, seq int, _ map[string]any) []string {
		return wsNativeDeltaDPEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
	})
	handler, _, _, _ := newWSE2EAssembly(t, &wsE2EUpstream{server: upstream.server}, wsE2EAssembly{
		providerType:     "codex",
		websocketEnabled: true,
	})
	edge := wsReuseStartEdge(t, handler)
	conn, ctx := wsReuseDialEdge(t, edge.URL)

	user1 := wsNativeDeltaDPUser("turn 1")
	history := []json.RawMessage{user1}
	var responseIDs []string
	for turn := 1; turn <= 3; turn++ {
		events := wsNativeDeltaDPSendTurn(t, ctx, conn, nil, history)
		if strings.Contains(strings.Join(events, ""), `"type":"error"`) {
			t.Fatalf("第 %d 轮不应失败: %v", turn, events)
		}
		respID, output := wsNativeDeltaDPCompleted(t, events)
		responseIDs = append(responseIDs, respID)
		history = append(history, output...)
		history = append(history, wsNativeDeltaDPUser(fmt.Sprintf("turn %d", turn+1)))
	}
	_ = wsNativeDeltaDPSendTurn(t, ctx, conn, func(fields map[string]json.RawMessage) {
		fields["reasoning"] = json.RawMessage(`{"effort":"low"}`)
	}, history)

	conns, frames := upstream.snapshot()
	if conns != 1 {
		t.Fatalf("四轮应只有 1 条上游连接，实得 %d", conns)
	}
	if len(frames) != 4 {
		t.Fatalf("上游应收到 4 帧，实得 %d", len(frames))
	}
	first := wsNativeDeltaDPFrameMap(t, frames[0])
	if _, has := first["previous_response_id"]; has {
		t.Fatalf("首轮必须 full: %s", frames[0])
	}
	if items := wsNativeDeltaDPFrameInput(t, first); len(items) != 1 {
		t.Fatalf("首轮应带 1 项 input，实得 %d", len(items))
	}
	for index := 0; index < 2; index++ {
		fields := wsNativeDeltaDPFrameMap(t, frames[index+1])
		if got := wsNativeDeltaDPFrameString(t, fields, "previous_response_id"); got != responseIDs[index] {
			t.Fatalf("第 %d 轮增量 previous_response_id 应为 %q，得到 %q", index+2, responseIDs[index], got)
		}
		items := wsNativeDeltaDPFrameInput(t, fields)
		if len(items) != 1 {
			t.Fatalf("第 %d 轮增量 input 应只含新增项，实得 %d 项", index+2, len(items))
		}
		if !bytesContainsString(items[0], fmt.Sprintf("turn %d", index+2)) {
			t.Fatalf("第 %d 轮增量 input 应为新增用户轮次，得到 %s", index+2, items[0])
		}
		if !bytes.Equal(fields["tools"], first["tools"]) || !bytes.Equal(fields["reasoning"], first["reasoning"]) {
			t.Fatalf("增量帧必须保留 tools/reasoning，得到 tools=%s reasoning=%s", fields["tools"], fields["reasoning"])
		}
	}
	fourth := wsNativeDeltaDPFrameMap(t, frames[3])
	if _, has := fourth["previous_response_id"]; has {
		t.Fatalf("参数变化轮必须回 full: %s", frames[3])
	}
	if items := wsNativeDeltaDPFrameInput(t, fourth); len(items) != 7 {
		t.Fatalf("参数变化轮回 full 应带完整 7 项 input，实得 %d", len(items))
	}
}

func bytesContainsString(raw json.RawMessage, want string) bool {
	return strings.Contains(string(raw), want)
}

func TestWSNativeDeltaDataplaneMissRecovery(t *testing.T) {
	var missed atomic.Bool
	upstream := newWSNativeDeltaDPUpstream(t, func(connID, seq int, frame map[string]any) []string {
		previous, _ := frame["previous_response_id"].(string)
		if previous != "" && missed.CompareAndSwap(false, true) {
			return []string{`{"type":"error","error":{"code":"previous_response_not_found","message":"gone"}}`}
		}
		return wsNativeDeltaDPEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
	})
	handler, _, _, _ := newWSE2EAssembly(t, &wsE2EUpstream{server: upstream.server}, wsE2EAssembly{
		providerType:     "codex",
		websocketEnabled: true,
	})
	edge := wsReuseStartEdge(t, handler)
	conn, ctx := wsReuseDialEdge(t, edge.URL)

	user1 := wsNativeDeltaDPUser("turn 1")
	history := []json.RawMessage{user1}
	firstEvents := wsNativeDeltaDPSendTurn(t, ctx, conn, nil, history)
	firstID, output := wsNativeDeltaDPCompleted(t, firstEvents)
	history = append(history, output...)
	history = append(history, wsNativeDeltaDPUser("turn 2"))

	secondEvents := wsNativeDeltaDPSendTurn(t, ctx, conn, nil, history)
	secondPayload := strings.Join(secondEvents, "")
	if strings.Contains(secondPayload, "previous_response_not_found") || strings.Contains(secondPayload, `"type":"error"`) {
		t.Fatalf("明确 miss 后的首帧错误不得下传给客户端: %v", secondEvents)
	}
	secondID, secondOutput := wsNativeDeltaDPCompleted(t, secondEvents)
	history = append(history, secondOutput...)
	history = append(history, wsNativeDeltaDPUser("turn 3"))
	_ = wsNativeDeltaDPSendTurn(t, ctx, conn, nil, history)

	conns, frames := upstream.snapshot()
	if conns != 1 {
		t.Fatalf("miss 恢复应保持同一连接，实得 %d", conns)
	}
	if len(frames) != 4 {
		t.Fatalf("上游帧数应为 首轮 1 + 第二轮 delta/full 2 + 第三轮 delta 1 = 4，实得 %d", len(frames))
	}
	delta := wsNativeDeltaDPFrameMap(t, frames[1])
	if got := wsNativeDeltaDPFrameString(t, delta, "previous_response_id"); got != firstID {
		t.Fatalf("第二轮先发的 delta previous_response_id 应为 %q，得到 %q", firstID, got)
	}
	if items := wsNativeDeltaDPFrameInput(t, delta); len(items) != 1 {
		t.Fatalf("第二轮 miss 前 delta input 应为 1 项，实得 %d", len(items))
	}
	full := wsNativeDeltaDPFrameMap(t, frames[2])
	if _, has := full["previous_response_id"]; has {
		t.Fatalf("miss 后重发必须为 full: %s", frames[2])
	}
	if items := wsNativeDeltaDPFrameInput(t, full); len(items) != 3 {
		t.Fatalf("miss 后重发 full 应带完整 3 项 input，实得 %d", len(items))
	}
	third := wsNativeDeltaDPFrameMap(t, frames[3])
	if got := wsNativeDeltaDPFrameString(t, third, "previous_response_id"); got != secondID {
		t.Fatalf("恢复后下一轮应基于新响应 %q 增量，得到 %q", secondID, got)
	}
}
