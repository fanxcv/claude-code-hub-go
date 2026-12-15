package ws

import (
	"fmt"
	"testing"
)

func TestWSWarmupServesLocallyAndRestoresNextTurnOnce(t *testing.T) {
	outputs := []string{
		`[{"type":"message","id":"msg_example_1","role":"assistant","content":[{"type":"output_text","text":"done"}]}]`,
	}
	inner := scriptedSSEInner(completedEvents(outputs))
	server := startEdge(t, inner)
	conn, ctx := dialEdge(t, server)

	warmInput := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"warm up"}]}]`
	sendCreateFrame(t, ctx, conn, fmt.Sprintf(
		`{"type":"response.create","model":"example-model","store":false,"generate":false,"input":%s}`, warmInput))

	created := readJSONFrame(t, ctx, conn)
	if created["type"] != "response.created" {
		t.Fatalf("预热首个事件应为 response.created: %#v", created)
	}
	completed := readJSONFrame(t, ctx, conn)
	if completed["type"] != "response.completed" {
		t.Fatalf("预热第二个事件应为 response.completed: %#v", completed)
	}
	createdResponse, ok := created["response"].(map[string]any)
	if !ok {
		t.Fatalf("response.created 缺少 response 对象: %#v", created)
	}
	completedResponse, ok := completed["response"].(map[string]any)
	if !ok {
		t.Fatalf("response.completed 缺少 response 对象: %#v", completed)
	}
	responseID, _ := completedResponse["id"].(string)
	if responseID == "" || createdResponse["id"] != responseID {
		t.Fatalf("预热响应应有非空且一致的唯一 id: created=%#v completed=%#v",
			createdResponse["id"], completedResponse["id"])
	}
	for _, response := range []map[string]any{createdResponse, completedResponse} {
		output, ok := response["output"].([]any)
		if !ok || len(output) != 0 {
			t.Fatalf("预热响应 output 应为空数组: %#v", response["output"])
		}
		usage, ok := response["usage"].(map[string]any)
		if !ok {
			t.Fatalf("预热响应缺少 usage: %#v", response["usage"])
		}
		for _, field := range []string{"input_tokens", "output_tokens", "total_tokens"} {
			if usage[field] != float64(0) {
				t.Fatalf("预热 usage.%s 应为 0: %#v", field, usage)
			}
		}
	}
	if inner.turnCount() != 0 {
		t.Fatalf("预热不得调用 handler，实得 %d 轮", inner.turnCount())
	}

	delta := `[{"type":"message","role":"user","content":[{"type":"input_text","text":"next"}]}]`
	sendCreateFrame(t, ctx, conn, fmt.Sprintf(
		`{"type":"response.create","model":"example-model","store":false,"previous_response_id":%q,"input":%s}`,
		responseID, delta))
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("预热后的真实轮终态不符: %#v", frame)
	}
	if inner.turnCount() != 1 {
		t.Fatalf("预热后的真实生成应只调用 handler 一次，实得 %d", inner.turnCount())
	}
	raw, fields := decodeRecordedBody(t, 0, inner)
	requireNoPreviousResponseID(t, fields)
	if _, exists := fields["generate"]; exists {
		t.Fatalf("真实生成正文不得携带 generate: %s", raw)
	}
	items := decodeInputItems(t, fields)
	if len(items) != 2 {
		t.Fatalf("预热输入应还原进下一轮，期望 2 项实得 %d: %s", len(items), fields["input"])
	}
	if first := decodeItemObject(t, items[0]); first["role"] != "user" {
		t.Fatalf("首项应为预热输入: %#v", first)
	}
	if last := decodeItemObject(t, items[1]); last["role"] != "user" {
		t.Fatalf("末项应为新增输入: %#v", last)
	}

	sendCreateFrame(t, ctx, conn, fmt.Sprintf(
		`{"type":"response.create","model":"example-model","store":false,"previous_response_id":%q,"input":%s}`,
		responseID, delta))
	miss := readJSONFrame(t, ctx, conn)
	if body, _ := miss["error"].(map[string]any); miss["type"] != "error" || body["code"] != "previous_response_not_found" {
		t.Fatalf("预热 id 消费后应回 previous_response_not_found: %#v", miss)
	}
	if inner.turnCount() != 1 {
		t.Fatalf("预热 id 消费后不得再次调用 handler，实得 %d", inner.turnCount())
	}
}

func TestWSWarmupWithoutStoreRestoresLocallyAndIsSocketLocal(t *testing.T) {
	outputs := []string{
		`[{"type":"message","id":"msg_example_1","role":"assistant","content":[{"type":"output_text","text":"one"}]}]`,
		`[{"type":"message","id":"msg_example_2","role":"assistant","content":[{"type":"output_text","text":"two"}]}]`,
	}
	inner := scriptedSSEInner(completedEvents(outputs))
	server := startEdge(t, inner)
	connA, ctxA := dialEdge(t, server)
	connB, ctxB := dialEdge(t, server)

	sendCreateFrame(t, ctxA, connA, `{"type":"response.create","model":"example-model","generate":false,"input":"warmup text"}`)
	if frame := readJSONFrame(t, ctxA, connA); frame["type"] != "response.created" {
		t.Fatalf("缺 store 预热首个事件不符: %#v", frame)
	}
	completed := readJSONFrame(t, ctxA, connA)
	if completed["type"] != "response.completed" {
		t.Fatalf("缺 store 预热终态不符: %#v", completed)
	}
	response, _ := completed["response"].(map[string]any)
	responseID, _ := response["id"].(string)
	if responseID == "" {
		t.Fatalf("缺 store 预热应返回 id: %#v", completed)
	}
	if inner.turnCount() != 0 {
		t.Fatalf("缺 store 预热不得调用 handler，实得 %d", inner.turnCount())
	}

	sendCreateFrame(t, ctxB, connB, fmt.Sprintf(
		`{"type":"response.create","model":"example-model","store":false,"previous_response_id":%q,"input":"stolen"}`,
		responseID))
	miss := readJSONFrame(t, ctxB, connB)
	if body, _ := miss["error"].(map[string]any); miss["type"] != "error" || body["code"] != "previous_response_not_found" {
		t.Fatalf("其他 socket 不得引用预热 id: %#v", miss)
	}
	if inner.turnCount() != 0 {
		t.Fatalf("跨 socket 引用预热 id 不得调用 handler，实得 %d", inner.turnCount())
	}

	sendCreateFrame(t, ctxA, connA, fmt.Sprintf(
		`{"type":"response.create","model":"example-model","previous_response_id":%q,"input":"next"}`,
		responseID))
	if frame := readJSONFrame(t, ctxA, connA); frame["type"] != "response.completed" {
		t.Fatalf("缺 store 续写预热 id 终态不符: %#v", frame)
	}
	if inner.turnCount() != 1 {
		t.Fatalf("缺 store 续写预热 id 应只调用 handler 一次，实得 %d", inner.turnCount())
	}
	_, fields := decodeRecordedBody(t, 0, inner)
	requireNoPreviousResponseID(t, fields)
	if _, exists := fields["generate"]; exists {
		t.Fatalf("缺 store 续写正文不得携带 generate: %s", fields["generate"])
	}
	if _, exists := fields["store"]; exists {
		t.Fatalf("缺 store 续写不得补写 store: %s", fields["store"])
	}
	items := decodeInputItems(t, fields)
	if len(items) != 2 {
		t.Fatalf("缺 store 续写期望展开 2 项，实得 %d: %s", len(items), fields["input"])
	}

	sendCreateFrame(t, ctxA, connA, `{"type":"response.create","model":"example-model","generate":false}`)
	if frame := readJSONFrame(t, ctxA, connA); frame["type"] != "response.created" {
		t.Fatalf("空 input 预热首个事件不符: %#v", frame)
	}
	emptyCompleted := readJSONFrame(t, ctxA, connA)
	emptyResponse, _ := emptyCompleted["response"].(map[string]any)
	emptyID, _ := emptyResponse["id"].(string)
	if emptyID == "" || emptyID == responseID {
		t.Fatalf("两次预热应产生不同唯一 id: %q vs %q", responseID, emptyID)
	}
	sendCreateFrame(t, ctxA, connA, fmt.Sprintf(
		`{"type":"response.create","model":"example-model","store":false,"previous_response_id":%q,"input":"after empty"}`,
		emptyID))
	if frame := readJSONFrame(t, ctxA, connA); frame["type"] != "response.completed" {
		t.Fatalf("空预热后的续写终态不符: %#v", frame)
	}
	if inner.turnCount() != 2 {
		t.Fatalf("空预热后续写应调用 handler 一次，实得总轮数 %d", inner.turnCount())
	}
	_, secondFields := decodeRecordedBody(t, 1, inner)
	secondItems := decodeInputItems(t, secondFields)
	if len(secondItems) != 1 {
		t.Fatalf("空预热输入不应产生额外条目，期望 1 项实得 %d: %s", len(secondItems), secondFields["input"])
	}
}

func TestWSWarmupStripsGenerateAndFailsClosedOnWrongType(t *testing.T) {
	inner := scriptedSSEInner(completedEvents([]string{
		`[{"type":"message","id":"msg_example_1","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]`,
	}))
	server := startEdge(t, inner)
	conn, ctx := dialEdge(t, server)

	for _, frame := range []string{
		`{"type":"response.create","model":"example-model","generate":"false"}`,
		`{"type":"response.create","model":"example-model","generate":0}`,
		`{"type":"response.create","model":"example-model","generate":null}`,
		`{"type":"response.create","model":"example-model","generate":{}}`,
	} {
		sendCreateFrame(t, ctx, conn, frame)
		response := readJSONFrame(t, ctx, conn)
		body, _ := response["error"].(map[string]any)
		if response["type"] != "error" || body["code"] != "invalid_request_error" {
			t.Fatalf("非布尔 generate 应 fail closed: %s -> %#v", frame, response)
		}
	}
	if inner.turnCount() != 0 {
		t.Fatalf("非布尔 generate 不得调用 handler，实得 %d", inner.turnCount())
	}

	sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"example-model","store":false,"generate":true,"input":"hello"}`)
	if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
		t.Fatalf("generate:true 真实轮终态不符: %#v", frame)
	}
	if inner.turnCount() != 1 {
		t.Fatalf("generate:true 应走原有数据面一次，实得 %d", inner.turnCount())
	}
	_, fields := decodeRecordedBody(t, 0, inner)
	if _, exists := fields["generate"]; exists {
		t.Fatalf("generate:true 必须从给 handler 的正文移除: %s", fields["generate"])
	}
}
