package upws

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

	"github.com/coder/websocket"
)

type wsNativeDeltaUpstream struct {
	server *httptest.Server
	mu     sync.Mutex
	conns  int
	frames []string
}

func newWSNativeDeltaUpstream(
	t *testing.T,
	respond func(connID, seq int, frame map[string]any) []string,
) *wsNativeDeltaUpstream {
	t.Helper()
	upstream := &wsNativeDeltaUpstream{}
	ctx, cancel := context.WithCancel(context.Background())
	upstream.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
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

func (u *wsNativeDeltaUpstream) snapshot() (int, []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.conns, append([]string(nil), u.frames...)
}

func wsNativeDeltaQuote(s string) string {
	encoded, _ := json.Marshal(s)
	return string(encoded)
}

func wsNativeDeltaEvents(respID, text string) []string {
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
	return []string{
		`{"type":"response.created","response":{"id":` + wsNativeDeltaQuote(respID) + `,"model":"gpt-5-codex"}}`,
		`{"type":"response.output_text.delta","delta":` + wsNativeDeltaQuote(text) + `}`,
		`{"type":"response.completed","response":{"id":` + wsNativeDeltaQuote(respID) +
			`,"status":"completed","output":[` + string(outputItem) + `]}}`,
	}
}

func wsNativeDeltaUser(text string) json.RawMessage {
	encoded, _ := json.Marshal(map[string]string{"role": "user", "content": text})
	return encoded
}

func wsNativeDeltaAssistant(respID, text string) json.RawMessage {
	encoded, _ := json.Marshal(map[string]any{
		"id":     "msg_" + respID,
		"type":   "message",
		"role":   "assistant",
		"status": "completed",
		"content": []any{map[string]any{
			"type": "output_text",
			"text": text,
		}},
	})
	return encoded
}

func wsNativeDeltaBody(t *testing.T, input []json.RawMessage, mutate func(map[string]json.RawMessage)) []byte {
	t.Helper()
	inputRaw, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("编码 input 失败: %v", err)
	}
	fields := map[string]json.RawMessage{
		"model":        json.RawMessage(`"gpt-5-codex"`),
		"store":        json.RawMessage(`false`),
		"stream":       json.RawMessage(`true`),
		"instructions": json.RawMessage(`"be brief"`),
		"tools":        json.RawMessage(`[{"type":"function","name":"demo","parameters":{"type":"object"}}]`),
		"reasoning":    json.RawMessage(`{"effort":"high"}`),
		"input":        inputRaw,
	}
	if mutate != nil {
		mutate(fields)
	}
	body, err := json.Marshal(fields)
	if err != nil {
		t.Fatalf("编码请求正文失败: %v", err)
	}
	return body
}

func wsNativeDeltaDialRequest(t *testing.T, dialer *Dialer, ctx context.Context, req Request) (Outcome, string) {
	t.Helper()
	outcome := dialer.DialWS(ctx, req)
	if outcome.Response == nil {
		t.Fatalf("WS 拨号应成功，得到 reason=%q err=%v", outcome.Reason, outcome.Err)
	}
	payload, err := io.ReadAll(outcome.Response.Body)
	if err != nil {
		t.Fatalf("读取合成 SSE 失败: %v", err)
	}
	if err := outcome.Response.Body.Close(); err != nil {
		t.Fatalf("关闭合成响应失败: %v", err)
	}
	return outcome, string(payload)
}

func wsNativeDeltaFrame(t *testing.T, raw string) (map[string]json.RawMessage, string) {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("上游帧不是 JSON 对象: %v (%s)", err, raw)
	}
	var eventType string
	if typeRaw, ok := fields["type"]; ok {
		_ = json.Unmarshal(typeRaw, &eventType)
	}
	if eventType != "response.create" {
		t.Fatalf("上游首帧应为 response.create，得到 %q", eventType)
	}
	return fields, eventType
}

func wsNativeDeltaFrameString(t *testing.T, fields map[string]json.RawMessage, key string) string {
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

func wsNativeDeltaFrameInput(t *testing.T, fields map[string]json.RawMessage) []json.RawMessage {
	t.Helper()
	var items []json.RawMessage
	if err := json.Unmarshal(fields["input"], &items); err != nil {
		t.Fatalf("input 应为数组: %v", err)
	}
	return items
}

func TestWSNativeDeltaFrameSequenceAndParamChange(t *testing.T) {
	upstream := newWSNativeDeltaUpstream(t, func(connID, seq int, _ map[string]any) []string {
		return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
	})
	dialer := newWSReuseTestDialer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := WithSession(ctx)

	user1 := wsNativeDeltaUser("turn 1")
	first := wsNativeDeltaBody(t, []json.RawMessage{user1}, nil)
	firstOutcome, _ := wsNativeDeltaDialRequest(t, dialer, session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     http.Header{"Authorization": []string{"Bearer sk-test"}},
		Body:        first,
		SessionID:   "sess-native",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})
	if firstOutcome.Reused {
		t.Fatalf("首轮不应复用连接: %+v", firstOutcome)
	}

	assistant1 := wsNativeDeltaAssistant("resp_1_1", "reply-1")
	user2 := wsNativeDeltaUser("turn 2")
	second := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2}, nil)
	secondCopy := append([]byte(nil), second...)
	dialerRequest := Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     http.Header{"Authorization": []string{"Bearer sk-test"}},
		Body:        second,
		SessionID:   "sess-native",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	}
	secondOutcome, _ := wsNativeDeltaDialRequest(t, dialer, session, dialerRequest)
	if !secondOutcome.Reused {
		t.Fatalf("第二轮应复用同一上游 WS: %+v", secondOutcome)
	}
	if !bytes.Equal(second, secondCopy) {
		t.Fatal("原生增量不得原地改写原始 full 请求正文")
	}

	assistant2 := wsNativeDeltaAssistant("resp_1_2", "reply-2")
	user3 := wsNativeDeltaUser("turn 3")
	third := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2, assistant2, user3}, nil)
	thirdRequest := dialerRequest
	thirdRequest.Body = third
	thirdOutcome, _ := wsNativeDeltaDialRequest(t, dialer, session, thirdRequest)
	if !thirdOutcome.Reused {
		t.Fatalf("第三轮应复用同一上游 WS: %+v", thirdOutcome)
	}

	assistant3 := wsNativeDeltaAssistant("resp_1_3", "reply-3")
	user4 := wsNativeDeltaUser("turn 4")
	fourth := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2, assistant2, user3, assistant3, user4}, func(fields map[string]json.RawMessage) {
		fields["reasoning"] = json.RawMessage(`{"effort":"low"}`)
	})
	fourthRequest := dialerRequest
	fourthRequest.Body = fourth
	wsNativeDeltaDialRequest(t, dialer, session, fourthRequest)

	conns, frames := upstream.snapshot()
	if conns != 1 {
		t.Fatalf("四轮应只有 1 条上游连接，实得 %d", conns)
	}
	if len(frames) != 4 {
		t.Fatalf("上游应收到 4 帧，实得 %d", len(frames))
	}
	firstFields, _ := wsNativeDeltaFrame(t, frames[0])
	if _, has := firstFields["previous_response_id"]; has {
		t.Fatalf("首轮 full 不应带 previous_response_id: %s", frames[0])
	}
	if items := wsNativeDeltaFrameInput(t, firstFields); len(items) != 1 {
		t.Fatalf("首轮应发送完整 input，实得 %d 项", len(items))
	}
	if string(firstFields["store"]) != "false" {
		t.Fatalf("首轮应保留显式 store:false，得到 %s", firstFields["store"])
	}
	for index, wantPrevious := range []struct {
		frameIndex int
		previous   string
		turn       string
	}{
		{1, "resp_1_1", "turn 2"},
		{2, "resp_1_2", "turn 3"},
	} {
		fields, _ := wsNativeDeltaFrame(t, frames[wantPrevious.frameIndex])
		if got := wsNativeDeltaFrameString(t, fields, "previous_response_id"); got != wantPrevious.previous {
			t.Fatalf("第 %d 帧 previous_response_id 应为 %q，得到 %q", index+2, wantPrevious.previous, got)
		}
		items := wsNativeDeltaFrameInput(t, fields)
		if len(items) != 1 || !strings.Contains(string(items[0]), wantPrevious.turn) {
			t.Fatalf("第 %d 轮增量 input 应只含新增项，得到 %s", index+2, string(fields["input"]))
		}
		if !bytes.Equal(fields["tools"], json.RawMessage(`[{"type":"function","name":"demo","parameters":{"type":"object"}}]`)) {
			t.Fatalf("增量帧必须保留 tools，得到 %s", fields["tools"])
		}
		if !bytes.Equal(fields["reasoning"], json.RawMessage(`{"effort":"high"}`)) {
			t.Fatalf("增量帧必须保留 reasoning，得到 %s", fields["reasoning"])
		}
	}
	fourthFields, _ := wsNativeDeltaFrame(t, frames[3])
	if _, has := fourthFields["previous_response_id"]; has {
		t.Fatalf("参数变化轮必须回 full，不得带 previous_response_id: %s", frames[3])
	}
	if items := wsNativeDeltaFrameInput(t, fourthFields); len(items) != 7 {
		t.Fatalf("参数变化轮回 full 时应发送完整 input，实得 %d 项", len(items))
	}
}

func wsNativeDeltaClientMetadata(t *testing.T, fields map[string]json.RawMessage) map[string]string {
	t.Helper()
	var metadata map[string]string
	if err := json.Unmarshal(fields["client_metadata"], &metadata); err != nil {
		t.Fatalf("client_metadata 应为字符串对象: %v", err)
	}
	return metadata
}

func TestWSNativeDeltaIgnoresCodexTimestampMetadata(t *testing.T) {
	upstream := newWSNativeDeltaUpstream(t, func(connID, seq int, _ map[string]any) []string {
		return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
	})
	dialer := newWSReuseTestDialer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := WithSession(ctx)
	headers := http.Header{"Authorization": []string{"Bearer sk-test"}}

	user1 := wsNativeDeltaUser("turn 1")
	first := wsNativeDeltaBody(t, []json.RawMessage{user1}, func(fields map[string]json.RawMessage) {
		fields["client_metadata"] = json.RawMessage(`{"x-codex-ws-stream-request-start-ms":"100","trace":"t1"}`)
	})
	req := Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        first,
		SessionID:   "sess-metadata",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	}
	wsNativeDeltaDialRequest(t, dialer, session, req)

	assistant1 := wsNativeDeltaAssistant("resp_1_1", "reply-1")
	user2 := wsNativeDeltaUser("turn 2")
	second := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2}, func(fields map[string]json.RawMessage) {
		fields["client_metadata"] = json.RawMessage(`{"x-codex-ws-stream-request-start-ms":"200","trace":"t1"}`)
	})
	req.Body = second
	if outcome, _ := wsNativeDeltaDialRequest(t, dialer, session, req); !outcome.Reused {
		t.Fatalf("时间戳变化不应阻止增量复用: %+v", outcome)
	}

	assistant2 := wsNativeDeltaAssistant("resp_1_2", "reply-2")
	user3 := wsNativeDeltaUser("turn 3")
	third := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2, assistant2, user3}, func(fields map[string]json.RawMessage) {
		fields["client_metadata"] = json.RawMessage(`{"x-codex-ws-stream-request-start-ms":"300","trace":"t2"}`)
	})
	req.Body = third
	if outcome, _ := wsNativeDeltaDialRequest(t, dialer, session, req); !outcome.Reused {
		t.Fatalf("其他元数据变化仍应复用同一连接: %+v", outcome)
	}

	assistant3 := wsNativeDeltaAssistant("resp_1_3", "reply-3")
	user4 := wsNativeDeltaUser("turn 4")
	fourth := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2, assistant2, user3, assistant3, user4}, func(fields map[string]json.RawMessage) {
		fields["client_metadata"] = json.RawMessage(`{"x-codex-ws-stream-request-start-ms":"400","trace":"t2"}`)
	})
	req.Body = fourth
	if outcome, _ := wsNativeDeltaDialRequest(t, dialer, session, req); !outcome.Reused {
		t.Fatalf("时间戳再次变化仍应复用同一连接: %+v", outcome)
	}

	_, frames := upstream.snapshot()
	if len(frames) != 4 {
		t.Fatalf("上游应收到 4 帧，实得 %d", len(frames))
	}
	secondFields, _ := wsNativeDeltaFrame(t, frames[1])
	if got := wsNativeDeltaFrameString(t, secondFields, "previous_response_id"); got != "resp_1_1" {
		t.Fatalf("第二轮应走增量并引用 resp_1_1，得到 %q", got)
	}
	if items := wsNativeDeltaFrameInput(t, secondFields); len(items) != 1 {
		t.Fatalf("第二轮增量 input 应只含新增项，得到 %d", len(items))
	}
	secondMetadata := wsNativeDeltaClientMetadata(t, secondFields)
	if secondMetadata["x-codex-ws-stream-request-start-ms"] != "200" || secondMetadata["trace"] != "t1" {
		t.Fatalf("增量帧线上仍须带本轮新时间戳与原元数据，得到 %v", secondMetadata)
	}
	thirdFields, _ := wsNativeDeltaFrame(t, frames[2])
	if _, has := thirdFields["previous_response_id"]; has {
		t.Fatalf("其他元数据变化必须回 full，不得带 previous_response_id: %s", frames[2])
	}
	if items := wsNativeDeltaFrameInput(t, thirdFields); len(items) != 5 {
		t.Fatalf("回 full 时应发送完整 input，实得 %d", len(items))
	}
	thirdMetadata := wsNativeDeltaClientMetadata(t, thirdFields)
	if thirdMetadata["x-codex-ws-stream-request-start-ms"] != "300" || thirdMetadata["trace"] != "t2" {
		t.Fatalf("full 帧线上仍须带本轮新元数据，得到 %v", thirdMetadata)
	}
	fourthFields, _ := wsNativeDeltaFrame(t, frames[3])
	if got := wsNativeDeltaFrameString(t, fourthFields, "previous_response_id"); got != "resp_1_3" {
		t.Fatalf("第三轮再次增量应引用 resp_1_3，得到 %q", got)
	}
	fourthMetadata := wsNativeDeltaClientMetadata(t, fourthFields)
	if fourthMetadata["x-codex-ws-stream-request-start-ms"] != "400" || fourthMetadata["trace"] != "t2" {
		t.Fatalf("增量帧线上仍须带本轮新时间戳，得到 %v", fourthMetadata)
	}
}

func TestWSNativeDeltaTimestampOnlyMetadataMatchesAbsent(t *testing.T) {
	upstream := newWSNativeDeltaUpstream(t, func(connID, seq int, _ map[string]any) []string {
		return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
	})
	dialer := newWSReuseTestDialer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := WithSession(ctx)
	headers := http.Header{"Authorization": []string{"Bearer sk-test"}}

	user1 := wsNativeDeltaUser("turn 1")
	first := wsNativeDeltaBody(t, []json.RawMessage{user1}, func(fields map[string]json.RawMessage) {
		fields["client_metadata"] = json.RawMessage(`{"x-codex-ws-stream-request-start-ms":"100"}`)
	})
	req := Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        first,
		SessionID:   "sess-metadata-empty",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	}
	wsNativeDeltaDialRequest(t, dialer, session, req)

	assistant1 := wsNativeDeltaAssistant("resp_1_1", "reply-1")
	user2 := wsNativeDeltaUser("turn 2")
	req.Body = wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2}, nil)
	if outcome, _ := wsNativeDeltaDialRequest(t, dialer, session, req); !outcome.Reused {
		t.Fatalf("剔除时间戳后剩空的 client_metadata 应按不存在比较: %+v", outcome)
	}

	assistant2 := wsNativeDeltaAssistant("resp_1_2", "reply-2")
	user3 := wsNativeDeltaUser("turn 3")
	req.Body = wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2, assistant2, user3}, func(fields map[string]json.RawMessage) {
		fields["client_metadata"] = json.RawMessage(`{"x-codex-ws-stream-request-start-ms":"300"}`)
	})
	if outcome, _ := wsNativeDeltaDialRequest(t, dialer, session, req); !outcome.Reused {
		t.Fatalf("仅含时间戳的 client_metadata 仍应走增量: %+v", outcome)
	}
	_, frames := upstream.snapshot()
	if len(frames) != 3 {
		t.Fatalf("上游应收到 3 帧，实得 %d", len(frames))
	}
	thirdFields, _ := wsNativeDeltaFrame(t, frames[2])
	if got := wsNativeDeltaFrameString(t, thirdFields, "previous_response_id"); got != "resp_1_2" {
		t.Fatalf("第三轮应引用 resp_1_2 走增量，得到 %q", got)
	}
	thirdMetadata := wsNativeDeltaClientMetadata(t, thirdFields)
	if thirdMetadata["x-codex-ws-stream-request-start-ms"] != "300" {
		t.Fatalf("线上帧仍须带本轮新时间戳，得到 %v", thirdMetadata)
	}
}

func TestWSNativeDeltaMissRecovery(t *testing.T) {
	upstream := newWSNativeDeltaUpstream(t, func(connID, seq int, _ map[string]any) []string {
		switch seq {
		case 2:
			return []string{`{"type":"error","error":{"code":"previous_response_not_found","message":"gone"}}`}
		case 3:
			return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), "recovered")
		default:
			return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
		}
	})
	dialer := newWSReuseTestDialer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := WithSession(ctx)
	baseHeaders := http.Header{"Authorization": []string{"Bearer sk-test"}}
	user1 := wsNativeDeltaUser("turn 1")
	firstBody := wsNativeDeltaBody(t, []json.RawMessage{user1}, nil)
	wsNativeDeltaDialRequest(t, dialer, session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     baseHeaders,
		Body:        firstBody,
		SessionID:   "sess-miss",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})

	assistant1 := wsNativeDeltaAssistant("resp_1_1", "reply-1")
	user2 := wsNativeDeltaUser("turn 2")
	secondBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2}, nil)
	secondOutcome, secondPayload := wsNativeDeltaDialRequest(t, dialer, session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     baseHeaders,
		Body:        secondBody,
		SessionID:   "sess-miss",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})
	if !secondOutcome.Reused {
		t.Fatalf("miss 恢复轮仍应复用原连接: %+v", secondOutcome)
	}
	if strings.Contains(secondPayload, "previous_response_not_found") || strings.Contains(secondPayload, `"type":"error"`) {
		t.Fatalf("明确 miss 后的首个错误帧不得下传: %s", secondPayload)
	}
	if !strings.Contains(secondPayload, "recovered") || !strings.Contains(secondPayload, "resp_1_3") {
		t.Fatalf("下游应只收到重发 full 的完整流: %s", secondPayload)
	}

	assistantRecovered := wsNativeDeltaAssistant("resp_1_3", "recovered")
	user3 := wsNativeDeltaUser("turn 3")
	thirdBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2, assistantRecovered, user3}, nil)
	wsNativeDeltaDialRequest(t, dialer, session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     baseHeaders,
		Body:        thirdBody,
		SessionID:   "sess-miss",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})

	conns, frames := upstream.snapshot()
	if conns != 1 || len(frames) != 4 {
		t.Fatalf("miss 恢复应同连接共 4 帧（首轮 + delta + full + 第三轮 delta），得到 conns=%d frames=%d", conns, len(frames))
	}
	deltaFields, _ := wsNativeDeltaFrame(t, frames[1])
	if items := wsNativeDeltaFrameInput(t, deltaFields); len(items) != 1 {
		t.Fatalf("miss 前先发的应是增量帧: %s", frames[1])
	}
	fullFields, _ := wsNativeDeltaFrame(t, frames[2])
	if _, has := fullFields["previous_response_id"]; has {
		t.Fatalf("miss 后重发的必须是 full: %s", frames[2])
	}
	if items := wsNativeDeltaFrameInput(t, fullFields); len(items) != 3 {
		t.Fatalf("miss 后重发 full 应带完整 3 项 input，得到 %d", len(items))
	}
	thirdFields, _ := wsNativeDeltaFrame(t, frames[3])
	if got := wsNativeDeltaFrameString(t, thirdFields, "previous_response_id"); got != "resp_1_3" {
		t.Fatalf("恢复后的下一轮应基于新响应 id 做增量，得到 %q", got)
	}
}

func TestWSNativeDeltaMissRecoveryOnlyOnce(t *testing.T) {
	upstream := newWSNativeDeltaUpstream(t, func(connID, seq int, _ map[string]any) []string {
		if seq >= 2 {
			return []string{`{"type":"error","code":"previous_response_not_found","message":"gone"}`}
		}
		return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
	})
	dialer := newWSReuseTestDialer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := WithSession(ctx)
	headers := http.Header{"Authorization": []string{"Bearer sk-test"}}
	user1 := wsNativeDeltaUser("turn 1")
	firstBody := wsNativeDeltaBody(t, []json.RawMessage{user1}, nil)
	wsNativeDeltaDialRequest(t, dialer, session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        firstBody,
		SessionID:   "sess-once",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})
	assistant1 := wsNativeDeltaAssistant("resp_1_1", "reply-1")
	user2 := wsNativeDeltaUser("turn 2")
	secondBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2}, nil)
	outcome := dialer.DialWS(session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        secondBody,
		SessionID:   "sess-once",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})
	if outcome.Response == nil {
		t.Fatalf("第二次 miss 仍应把错误帧交回下游: %+v", outcome)
	}
	buffer := make([]byte, 1<<20)
	n, err := outcome.Response.Body.Read(buffer)
	if err != nil && err != io.EOF {
		t.Fatalf("读取错误帧失败: %v", err)
	}
	if !strings.Contains(string(buffer[:n]), "previous_response_not_found") {
		t.Fatalf("下游应收到 second miss 的错误帧，得到 %q", string(buffer[:n]))
	}
	if closeErr := outcome.Response.Body.Close(); closeErr != nil {
		t.Fatalf("关闭响应体失败: %v", closeErr)
	}
	_, frames := upstream.snapshot()
	if len(frames) != 3 {
		t.Fatalf("只允许重发一次 full（首轮 + delta + full），实际上游帧数=%d", len(frames))
	}
}

func TestWSNativeDeltaNoReplayAfterFirstEvent(t *testing.T) {
	upstream := newWSNativeDeltaUpstream(t, func(connID, seq int, _ map[string]any) []string {
		if seq == 2 {
			return []string{
				`{"type":"response.created","response":{"id":"resp_partial","model":"gpt-5-codex"}}`,
				`{"type":"error","error":{"code":"previous_response_not_found","message":"gone"}}`,
			}
		}
		return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
	})
	dialer := newWSReuseTestDialer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := WithSession(ctx)
	headers := http.Header{"Authorization": []string{"Bearer sk-test"}}
	user1 := wsNativeDeltaUser("turn 1")
	firstBody := wsNativeDeltaBody(t, []json.RawMessage{user1}, nil)
	wsNativeDeltaDialRequest(t, dialer, session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        firstBody,
		SessionID:   "sess-noreplay",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})
	assistant1 := wsNativeDeltaAssistant("resp_1_1", "reply-1")
	user2 := wsNativeDeltaUser("turn 2")
	secondBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2}, nil)
	outcome := dialer.DialWS(session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        secondBody,
		SessionID:   "sess-noreplay",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})
	if outcome.Response == nil {
		t.Fatalf("收到首事件后应正常返回响应: %+v", outcome)
	}
	buffer := make([]byte, 1<<20)
	var collected strings.Builder
	for index := 0; index < 2; index++ {
		n, err := outcome.Response.Body.Read(buffer)
		if n > 0 {
			collected.Write(buffer[:n])
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			if index == 0 {
				t.Fatalf("读取首事件失败: %v", err)
			}
		}
	}
	if !strings.Contains(collected.String(), "resp_partial") {
		t.Fatalf("下游应先看到已产生的输出事件: %s", collected.String())
	}
	if closeErr := outcome.Response.Body.Close(); closeErr != nil {
		t.Fatalf("关闭响应体失败: %v", closeErr)
	}
	_, frames := upstream.snapshot()
	if len(frames) != 2 {
		t.Fatalf("已收到输出事件后不得重放 full，实际上游帧数=%d", len(frames))
	}
}

func TestWSNativeDeltaOptInAndNewConnectionFull(t *testing.T) {
	upstream := newWSNativeDeltaUpstream(t, func(connID, seq int, _ map[string]any) []string {
		return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
	})
	dialer := newWSReuseTestDialer()
	headers := http.Header{"Authorization": []string{"Bearer sk-test"}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := WithSession(ctx)
	user1 := wsNativeDeltaUser("turn 1")
	assistant1 := wsNativeDeltaAssistant("resp_1_1", "reply-1")
	user2 := wsNativeDeltaUser("turn 2")
	continuationBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2}, nil)
	wsNativeDeltaDialRequest(t, dialer, session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        continuationBody,
		SessionID:   "sess-new",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})
	_, frames := upstream.snapshot()
	if len(frames) != 1 {
		t.Fatalf("新连接应只有 1 帧，实得 %d", len(frames))
	}
	newConnFields, _ := wsNativeDeltaFrame(t, frames[0])
	if _, has := newConnFields["previous_response_id"]; has {
		t.Fatalf("新连接无历史时必须发 full: %s", frames[0])
	}

	ctxOff, cancelOff := context.WithCancel(context.Background())
	defer cancelOff()
	sessionOff := WithSession(ctxOff)
	_, _ = wsNativeDeltaDialRequest(t, dialer, sessionOff, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        wsNativeDeltaBody(t, []json.RawMessage{user1}, nil),
		SessionID:   "sess-off",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: false,
	})
	// 未 opt-in 的连接不会保存历史；下一轮即使正文是完整续写也必须 full。
	wsNativeDeltaDialRequest(t, dialer, sessionOff, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2}, nil),
		SessionID:   "sess-off",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: false,
	})
	conns, frames := upstream.snapshot()
	if conns != 2 || len(frames) != 3 {
		t.Fatalf("两段会话应为 2 条连接、3 个请求帧（首会话 1 + 非 opt-in 会话 2），得到 conns=%d frames=%d", conns, len(frames))
	}
	for _, frame := range frames {
		fields, _ := wsNativeDeltaFrame(t, frame)
		if _, has := fields["previous_response_id"]; has {
			t.Fatalf("未显式 opt-in 的请求绝不默认增量: %s", frame)
		}
	}
}

func TestWSNativeDeltaCanonicalHistoryCompare(t *testing.T) {
	if !sameHistoryItem(json.RawMessage(`{"b":1,"a":{"y":2,"x":[1,2]}}`), json.RawMessage(`{"a":{"x":[1,2],"y":2},"b":1}`)) {
		t.Fatal("对象键序不同的相同结构应视为等价")
	}
	if sameHistoryItem(json.RawMessage(`{"n":9007199254740993}`), json.RawMessage(`{"n":9007199254740992}`)) {
		t.Fatal("大整数比较不得因 float64 精度丢失而相等")
	}
	if !sameHistoryItem(
		json.RawMessage(`{"type":"output_text","text":"hi","annotations":[],"logprobs":[]}`),
		json.RawMessage(`{"type":"output_text","text":"hi"}`),
	) {
		t.Fatal("空 annotations/logprobs 与缺失不应视为语义变化")
	}
	if sameHistoryItem(
		json.RawMessage(`{"type":"output_text","text":"hi","annotations":[{"type":"url_citation","url":"http://example.com"}]}`),
		json.RawMessage(`{"type":"output_text","text":"hi"}`),
	) {
		t.Fatal("非空 annotations 属语义差异，不得忽略")
	}
}

func TestWSNativeDeltaSnapshotBounds(t *testing.T) {
	items := make([]json.RawMessage, maxNativeHistoryItems+1)
	for index := range items {
		items[index] = wsNativeDeltaUser("x")
	}
	inputRaw, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("编码 input 失败: %v", err)
	}
	base, reason := parseNativeBase([]byte(`{"model":"gpt-5-codex","store":false,"input":` + string(inputRaw) + `}`))
	if base == nil {
		t.Fatalf("构造超限前 base 失败: %s", reason)
	}
	if snapshot := newNativeSnapshot(base, "resp_1", json.RawMessage(`[{"type":"message"}]`)); snapshot != nil {
		t.Fatal("超过 4096 项历史必须丢弃快照")
	}

	huge := strings.Repeat("a", maxNativeHistoryBytes+1)
	base, reason = parseNativeBase([]byte(`{"model":"gpt-5-codex","store":false,"input":"` + huge + `"}`))
	if base == nil {
		t.Fatalf("构造超大 base 失败: %s", reason)
	}
	if snapshot := newNativeSnapshot(base, "resp_2", json.RawMessage(`[{"type":"message"}]`)); snapshot != nil {
		t.Fatal("超过 4 MiB 历史必须丢弃快照")
	}

	smallBase, reason := parseNativeBase([]byte(`{"model":"gpt-5-codex","store":false,"input":[{"role":"user","content":"hi"}]}`))
	if smallBase == nil {
		t.Fatalf("构造普通 base 失败: %s", reason)
	}
	if snapshot := newNativeSnapshot(smallBase, "resp_3", json.RawMessage(`[{"type":"message"}]`)); snapshot == nil {
		t.Fatal("限额内历史应生成快照")
	}
}

func TestWSAutoPreviousResponseIDRejectedStaysFull(t *testing.T) {
	rejection := `{"type":"error","error":{"type":"invalid_request_error","code":"unsupported_parameter","param":"previous_response_id","message":"Unsupported parameter: 'previous_response_id'."}}`
	upstream := newWSNativeDeltaUpstream(t, func(connID, seq int, frame map[string]any) []string {
		if _, hasPrevious := frame["previous_response_id"]; hasPrevious {
			return []string{rejection}
		}
		return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
	})
	dialer := newWSReuseTestDialer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := WithSession(ctx)
	headers := http.Header{"Authorization": []string{"Bearer sk-test"}}

	user1 := wsNativeDeltaUser("turn 1")
	wsNativeDeltaDialRequest(t, dialer, session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        wsNativeDeltaBody(t, []json.RawMessage{user1}, nil),
		SessionID:   "sess-auto-reject",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})

	assistant1 := wsNativeDeltaAssistant("resp_1_1", "reply-1")
	user2 := wsNativeDeltaUser("turn 2")
	secondOutcome, secondPayload := wsNativeDeltaDialRequest(t, dialer, session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2}, nil),
		SessionID:   "sess-auto-reject",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})
	if !secondOutcome.Reused {
		t.Fatalf("参数拒绝后的全量恢复应复用原连接: %+v", secondOutcome)
	}
	if strings.Contains(secondPayload, "unsupported_parameter") || strings.Contains(secondPayload, `"type":"error"`) {
		t.Fatalf("明确拒绝帧不得下传: %s", secondPayload)
	}
	if !strings.Contains(secondPayload, "reply-3") || !strings.Contains(secondPayload, "resp_1_3") {
		t.Fatalf("下游应收到同连接全量恢复后的完整流: %s", secondPayload)
	}

	assistantRecovered := wsNativeDeltaAssistant("resp_1_3", "reply-3")
	user3 := wsNativeDeltaUser("turn 3")
	wsNativeDeltaDialRequest(t, dialer, session, Request{
		EndpointURL: upstream.server.URL + "/v1/responses",
		Headers:     headers,
		Body:        wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2, assistantRecovered, user3}, nil),
		SessionID:   "sess-auto-reject",
		ProviderID:  1,
		EndpointID:  10,
		NativeDelta: true,
	})

	conns, frames := upstream.snapshot()
	if conns != 1 || len(frames) != 4 {
		t.Fatalf("拒绝恢复后应同连接共 4 帧（首轮 full + 增量 + 恢复 full + 下轮直接 full），得到 conns=%d frames=%d", conns, len(frames))
	}
	deltaFields, _ := wsNativeDeltaFrame(t, frames[1])
	if got := wsNativeDeltaFrameString(t, deltaFields, "previous_response_id"); got != "resp_1_1" {
		t.Fatalf("第二轮应先尝试基于 resp_1_1 的增量，得到 %q", got)
	}
	recoveryFields, _ := wsNativeDeltaFrame(t, frames[2])
	if _, has := recoveryFields["previous_response_id"]; has {
		t.Fatalf("拒绝后恢复帧必须是 full: %s", frames[2])
	}
	if items := wsNativeDeltaFrameInput(t, recoveryFields); len(items) != 3 {
		t.Fatalf("恢复 full 应带完整 3 项 input，得到 %d", len(items))
	}
	thirdFields, _ := wsNativeDeltaFrame(t, frames[3])
	if _, has := thirdFields["previous_response_id"]; has {
		t.Fatalf("明确不支持后后续轮不得再试增量: %s", frames[3])
	}
	if items := wsNativeDeltaFrameInput(t, thirdFields); len(items) != 5 {
		t.Fatalf("后续 full 应带完整 5 项 input，得到 %d", len(items))
	}
}
