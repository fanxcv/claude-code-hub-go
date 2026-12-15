package ws

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func scriptedSSEInner(events []string) *recordingInner {
	var mu sync.Mutex
	index := 0
	return &recordingInner{handler: func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("content-type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		mu.Lock()
		current := index
		index++
		mu.Unlock()
		if current >= len(events) {
			current = len(events) - 1
		}
		_, _ = io.WriteString(writer, events[current])
	}}
}

func completedEvents(outputs []string) []string {
	events := make([]string, len(outputs))
	for i, output := range outputs {
		events[i] = fmt.Sprintf(
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_example_%d\",\"status\":\"completed\",\"output\":%s}}\n\n",
			i+1, output,
		)
	}
	return events
}

func decodeRecordedBody(t *testing.T, index int, inner *recordingInner) (string, map[string]json.RawMessage) {
	t.Helper()
	raw := inner.recordedBody(index)
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("第 %d 轮正文不是 JSON 对象: %v（原文 %s）", index, err, raw)
	}
	if strings.Contains(raw, continuationField) || strings.Contains(raw, previousResponseField) {
		t.Fatalf("私有字段不得转发上游: %s", raw)
	}
	if _, exists := fields[continuationField]; exists {
		t.Fatalf("正文不应包含 %s 字段", continuationField)
	}
	if _, exists := fields[previousResponseField]; exists {
		t.Fatalf("展开后的正文不应包含 %s 字段", previousResponseField)
	}
	return raw, fields
}

func decodeInputItems(t *testing.T, fields map[string]json.RawMessage) []json.RawMessage {
	t.Helper()
	var items []json.RawMessage
	if err := json.Unmarshal(fields["input"], &items); err != nil {
		t.Fatalf("展开后的 input 不是数组: %v（原文 %s）", err, fields["input"])
	}
	return items
}

func decodeItemObject(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("input 项不是 JSON 对象: %v（原文 %s）", err, raw)
	}
	return object
}

func TestWSContinuationExpandsHistoryAndStripsPrivateFields(t *testing.T) {
	outputs := []string{
		`[{"type":"reasoning","id":"rs_example_1","summary":[{"type":"summary_text","text":"think"}]},{"type":"function_call","id":"fc_example_1","call_id":"call_example_1","name":"lookup","arguments":"{\"q\":\"x\"}"}]`,
		`[{"type":"message","id":"msg_example_2","role":"assistant","content":[{"type":"output_text","text":"second"}]}]`,
		`[{"type":"message","id":"msg_example_3","role":"assistant","content":[{"type":"output_text","text":"third"}]}]`,
	}
	inner := scriptedSSEInner(completedEvents(outputs))
	server := startEdge(t, inner)
	conn, ctx := dialEdge(t, server)

	input1 := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]`
	sendCreateFrame(t, ctx, conn, fmt.Sprintf(
		`{"type":"response.create","model":"example-model","cch_continuation":true,"input":%s}`, input1))
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("首轮终态不符: %#v", frame)
	}
	_, firstFields := decodeRecordedBody(t, 0, inner)
	if items := decodeInputItems(t, firstFields); len(items) != 1 {
		t.Fatalf("首轮完整 input 应原样转发，实得 %d 项", len(items))
	}
	if string(firstFields["model"]) != `"example-model"` {
		t.Fatalf("model 应原样转发: %s", firstFields["model"])
	}

	delta2 := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"follow up"}]}]`
	sendCreateFrame(t, ctx, conn, fmt.Sprintf(
		`{"type":"response.create","model":"example-model","cch_continuation":true,"previous_response_id":"resp_example_1","input":%s}`,
		delta2))
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("第二轮终态不符: %#v", frame)
	}
	_, secondFields := decodeRecordedBody(t, 1, inner)
	items2 := decodeInputItems(t, secondFields)
	if len(items2) != 4 {
		t.Fatalf("第二轮期望展开为 4 项（原 input 1 + 前序 output 2 + 新 input 1），实得 %d: %s",
			len(items2), secondFields["input"])
	}
	if first := decodeItemObject(t, items2[0]); first["role"] != "user" {
		t.Fatalf("首项应保留原用户消息: %#v", first)
	}
	if reasoning := decodeItemObject(t, items2[1]); reasoning["type"] != "reasoning" || reasoning["id"] != "rs_example_1" {
		t.Fatalf("应原样保留 reasoning 项: %#v", reasoning)
	}
	if call := decodeItemObject(t, items2[2]); call["type"] != "function_call" || call["call_id"] != "call_example_1" {
		t.Fatalf("应原样保留工具调用项: %#v", call)
	}
	if last := decodeItemObject(t, items2[3]); last["role"] != "user" || last["content"] == nil {
		t.Fatalf("末项应为新用户消息: %#v", last)
	}

	delta3 := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"third turn"}]}]`
	sendCreateFrame(t, ctx, conn, fmt.Sprintf(
		`{"type":"response.create","model":"example-model","cch_continuation":true,"previous_response_id":"resp_example_2","input":%s}`,
		delta3))
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("第三轮终态不符: %#v", frame)
	}
	_, thirdFields := decodeRecordedBody(t, 2, inner)
	items3 := decodeInputItems(t, thirdFields)
	if len(items3) != 6 {
		t.Fatalf("第三轮期望累计展开为 6 项，实得 %d: %s", len(items3), thirdFields["input"])
	}
	if assistant := decodeItemObject(t, items3[4]); assistant["role"] != "assistant" || assistant["id"] != "msg_example_2" {
		t.Fatalf("应原样保留前一轮 assistant 输出: %#v", assistant)
	}
	if inner.turnCount() != 3 {
		t.Fatalf("三轮应各调用一次 handler，实得 %d", inner.turnCount())
	}
}

func TestWSContinuationMissesAcrossSocketsAndAllowsFullRebuild(t *testing.T) {
	outputs := []string{
		`[{"type":"message","id":"msg_example_1","role":"assistant","content":[{"type":"output_text","text":"one"}]}]`,
		`[{"type":"message","id":"msg_example_2","role":"assistant","content":[{"type":"output_text","text":"two"}]}]`,
	}
	inner := scriptedSSEInner(completedEvents(outputs))
	server := startEdge(t, inner)
	connA, ctxA := dialEdge(t, server)
	connB, ctxB := dialEdge(t, server)

	sendCreateFrame(t, ctxA, connA, `{"type":"response.create","model":"example-model","cch_continuation":true,"input":[{"role":"user","content":"hello"}]}`)
	if frame := readJSONFrame(t, ctxA, connA); frame["type"] != "response.completed" {
		t.Fatalf("socket A 首轮终态不符: %#v", frame)
	}

	sendCreateFrame(t, ctxB, connB, `{"type":"response.create","model":"example-model","cch_continuation":true,"previous_response_id":"resp_example_1","input":[{"role":"user","content":"stolen"}]}`)
	miss := readJSONFrame(t, ctxB, connB)
	if miss["type"] != "error" {
		t.Fatalf("另一个 socket 引用前序应回 error 帧: %#v", miss)
	}
	errorBody, ok := miss["error"].(map[string]any)
	if !ok || errorBody["code"] != "previous_response_not_found" {
		t.Fatalf("错误码应为 previous_response_not_found: %#v", miss)
	}
	if inner.turnCount() != 1 {
		t.Fatalf("未命中不得调用 handler，实得 %d 轮", inner.turnCount())
	}

	sendCreateFrame(t, ctxB, connB, `{"type":"response.create","model":"example-model","cch_continuation":true,"input":[{"role":"user","content":"fresh"}]}`)
	if frame := readJSONFrame(t, ctxB, connB); frame["type"] != "response.completed" {
		t.Fatalf("miss 后同 socket 全量重建应成功: %#v", frame)
	}
	if inner.turnCount() != 2 {
		t.Fatalf("全量重建应调用 handler，实得 %d 轮", inner.turnCount())
	}
	_, rebuilt := decodeRecordedBody(t, 1, inner)
	rebuiltItems := decodeInputItems(t, rebuilt)
	if len(rebuiltItems) != 1 {
		t.Fatalf("全量重建不得夹带旧历史，实得 %d 项: %s", len(rebuiltItems), rebuilt["input"])
	}

	sendCreateFrame(t, ctxA, connA, `{"type":"response.create","model":"example-model","cch_continuation":true,"previous_response_id":"resp_example_1","input":[{"role":"user","content":"continue"}]}`)
	if frame := readJSONFrame(t, ctxA, connA); frame["type"] != "response.completed" {
		t.Fatalf("socket A 的局部历史不应被 socket B 的 miss 破坏: %#v", frame)
	}
	if inner.turnCount() != 3 {
		t.Fatalf("socket A 续写应命中 handler，实得 %d 轮", inner.turnCount())
	}
}

func TestWSContinuationRejectsModelMismatchWithoutCallingHandler(t *testing.T) {
	outputs := []string{
		`[{"type":"message","id":"msg_example_1","role":"assistant","content":[{"type":"output_text","text":"one"}]}]`,
		`[{"type":"message","id":"msg_example_2","role":"assistant","content":[{"type":"output_text","text":"two"}]}]`,
	}
	inner := scriptedSSEInner(completedEvents(outputs))
	server := startEdge(t, inner)
	conn, ctx := dialEdge(t, server)

	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"model-a","cch_continuation":true,"input":[{"role":"user","content":"hello"}]}`)
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("首轮终态不符: %#v", frame)
	}

	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"model-b","cch_continuation":true,"previous_response_id":"resp_example_1","input":[{"role":"user","content":"next"}]}`)
	miss := readJSONFrame(t, ctx, conn)
	errorBody, _ := miss["error"].(map[string]any)
	if miss["type"] != "error" || errorBody["code"] != "previous_response_not_found" {
		t.Fatalf("模型不同必须按未命中处理: %#v", miss)
	}
	if inner.turnCount() != 1 {
		t.Fatalf("模型不同不得调用 handler，实得 %d 轮", inner.turnCount())
	}

	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"model-b","cch_continuation":true,"input":[{"role":"user","content":"fresh"}]}`)
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("模型不同 miss 后全量重建应成功: %#v", frame)
	}
	if inner.turnCount() != 2 {
		t.Fatalf("全量重建应调用 handler，实得 %d 轮", inner.turnCount())
	}
}

func TestWSContinuationClearsHistoryOnErrorsAndFullRotation(t *testing.T) {
	completed := func(id, text string) string {
		return fmt.Sprintf(
			"data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"status\":\"completed\",\"output\":[{\"type\":\"message\",\"id\":\"msg_%s\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":%q}]}]}}\n\n",
			id, id, text,
		)
	}
	inner := scriptedSSEInner([]string{
		completed("resp_example_1", "one"),
		completed("resp_example_2", "two"),
		completed("resp_example_3", "three"),
		"data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_example_failed\",\"status\":\"failed\",\"output\":[]}}\n\n",
		completed("resp_example_5", "five"),
		completed("resp_example_6", "six"),
	})
	server := startEdge(t, inner)
	conn, ctx := dialEdge(t, server)

	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"example-model","cch_continuation":true,"input":[{"role":"user","content":"first"}]}`)
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("全量首轮终态不符: %#v", frame)
	}

	// 全量轮替：新快照替换旧快照，旧 id 不得再可续写。
	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"example-model","cch_continuation":true,"input":[{"role":"user","content":"rotate"}]}`)
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("全量轮替终态不符: %#v", frame)
	}
	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"example-model","cch_continuation":true,"previous_response_id":"resp_example_1","input":[{"role":"user","content":"stale"}]}`)
	stale := readJSONFrame(t, ctx, conn)
	if body, _ := stale["error"].(map[string]any); stale["type"] != "error" || body["code"] != "previous_response_not_found" {
		t.Fatalf("全量轮替后旧 id 必须未命中: %#v", stale)
	}
	if inner.turnCount() != 2 {
		t.Fatalf("旧 id 未命中不得调用 handler，实得 %d 轮", inner.turnCount())
	}

	// 未命中后同 socket 全量重建，再命中并让处理器返回 failed：不得保存新快照，旧链也不得残留。
	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"example-model","cch_continuation":true,"input":[{"role":"user","content":"rebuild one"}]}`)
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("未命中后全量重建应成功: %#v", frame)
	}
	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"example-model","cch_continuation":true,"previous_response_id":"resp_example_3","input":[{"role":"user","content":"fail me"}]}`)
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.failed" {
		t.Fatalf("期望 response.failed 终态: %#v", frame)
	}
	if inner.turnCount() != 4 {
		t.Fatalf("失败轮应调用 handler，实得 %d 轮", inner.turnCount())
	}
	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"example-model","cch_continuation":true,"previous_response_id":"resp_example_3","input":[{"role":"user","content":"again"}]}`)
	afterFailure := readJSONFrame(t, ctx, conn)
	if body, _ := afterFailure["error"].(map[string]any); afterFailure["type"] != "error" || body["code"] != "previous_response_not_found" {
		t.Fatalf("失败轮后旧链必须失效: %#v", afterFailure)
	}
	if inner.turnCount() != 4 {
		t.Fatalf("失败轮后的未命中不得调用 handler，实得 %d 轮", inner.turnCount())
	}

	// 失败后重新全量建链，再续写命中。
	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"example-model","cch_continuation":true,"input":[{"role":"user","content":"rebuild two"}]}`)
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("失败后全量重建应成功: %#v", frame)
	}
	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"example-model","cch_continuation":true,"previous_response_id":"resp_example_5","input":[{"role":"user","content":"hit"}]}`)
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("重建后应可续写: %#v", frame)
	}
	if inner.turnCount() != 6 {
		t.Fatalf("期望共 6 轮 handler 调用，实得 %d", inner.turnCount())
	}
}

func TestWSContinuationSnapshotRejectsOversizeAndMalformed(t *testing.T) {
	validInput := json.RawMessage(`[{"role":"user","content":"hi"}]`)
	validOutput := json.RawMessage(`[{"type":"reasoning","id":"rs_example_1"}]`)
	if snapshot := newContinuationSnapshot("resp_example_1", "m", validInput, validOutput); snapshot == nil {
		t.Fatal("合法快照应被接受")
	}
	cases := []struct {
		name   string
		id     string
		input  json.RawMessage
		output json.RawMessage
	}{
		{name: "空 id", id: "  ", input: validInput, output: validOutput},
		{name: "input 非字符串或数组", id: "resp_example_1", input: json.RawMessage(`{"role":"user"}`), output: validOutput},
		{name: "output 非数组", id: "resp_example_1", input: validInput, output: json.RawMessage(`{"type":"message"}`)},
		{name: "output 项非对象", id: "resp_example_1", input: validInput, output: json.RawMessage(`[1]`)},
		{name: "字节超限", id: "resp_example_1", input: json.RawMessage(`"` + strings.Repeat("a", maxContinuationSnapshotBytes) + `"`), output: validOutput},
	}
	for _, testCase := range cases {
		if snapshot := newContinuationSnapshot(testCase.id, "m", testCase.input, testCase.output); snapshot != nil {
			t.Fatalf("%s: 应拒绝并返回 nil", testCase.name)
		}
	}

	var builder strings.Builder
	builder.WriteByte('[')
	for index := 0; index < maxContinuationItems; index++ {
		if index > 0 {
			builder.WriteByte(',')
		}
		builder.WriteString(`{"role":"user","content":"x"}`)
	}
	builder.WriteByte(']')
	if snapshot := newContinuationSnapshot("resp_example_1", "m", json.RawMessage(builder.String()), validOutput); snapshot != nil {
		t.Fatal("条目数超限应拒绝并返回 nil")
	}
}

func TestWSContinuationExpandsStringInputStructurally(t *testing.T) {
	snapshot := newContinuationSnapshot(
		"resp_example_1",
		"example-model",
		json.RawMessage(`"hello"`),
		json.RawMessage(`[{"type":"reasoning","id":"rs_example_1"}]`),
	)
	if snapshot == nil {
		t.Fatal("字符串输入快照应可保存")
	}
	expanded, count, err := expandContinuationInput(snapshot, json.RawMessage(`[{"role":"user","content":"again"}]`))
	if err != nil {
		t.Fatalf("展开失败: %v", err)
	}
	if count != 3 {
		t.Fatalf("期望展开 3 项，实得 %d", count)
	}
	var items []map[string]any
	if err := json.Unmarshal(expanded, &items); err != nil {
		t.Fatalf("展开结果不是数组: %v", err)
	}
	if items[0]["role"] != "user" || items[0]["content"] != "hello" {
		t.Fatalf("原字符串输入应结构化保留为用户消息: %#v", items[0])
	}
	if items[1]["type"] != "reasoning" || items[1]["id"] != "rs_example_1" {
		t.Fatalf("应原样保留 reasoning 项: %#v", items[1])
	}
	if items[2]["role"] != "user" || items[2]["content"] != "again" {
		t.Fatalf("应追加本轮新增用户消息: %#v", items[2])
	}
}
