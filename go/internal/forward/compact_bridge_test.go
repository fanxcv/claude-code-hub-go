package forward

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
)

func buildUnaryCompactTestPlan(t *testing.T, provider Provider, body string) *Plan {
	t.Helper()
	plan, err := BuildPlan(PlanInput{
		Client: ClientRequest{
			Method:  "POST",
			Path:    "/v1/responses/compact",
			Query:   "trace=1",
			Format:  convert.FormatResponse,
			Model:   "alias-model-f",
			Body:    []byte(body),
			HasBody: true,
		},
		Target:            Target{Provider: provider},
		ConversionEnabled: false,
	})
	if err != nil {
		t.Fatalf("BuildPlan 失败: %v", err)
	}
	return plan
}

func TestCompactBridgePlanAdaptsAndPreservesNativeFields(t *testing.T) {
	provider := Provider{
		ID:   9101,
		Type: convert.ProviderCodex,
		Key:  "key-f-test",
		URL:  "https://upstream.example.test/prefix",
		ModelRedirects: json.RawMessage(
			`[{"matchType":"exact","source":"alias-model-f","target":"actual-model-f"}]`,
		),
	}
	key, ok := compactBridgeCapabilityKey(provider, Endpoint{}, "actual-model-f")
	if !ok {
		t.Fatal("能力键应可计算")
	}
	defaultCompactBridgeCapabilityCache.rememberTrigger(key, time.Now())

	plan := buildUnaryCompactTestPlan(t, provider,
		`{"model":"alias-model-f","instructions":"keep","input":"hello"}`)
	if !plan.UnaryCompactBridge {
		t.Fatal("已确认能力时应启用桥接")
	}
	if plan.URL != "https://upstream.example.test/prefix/v1/responses?trace=1" {
		t.Fatalf("桥接应保留基址前缀与查询串，实际 %s", plan.URL)
	}
	if got := plan.Headers.Get("Authorization"); got != "Bearer key-f-test" {
		t.Fatalf("桥接应保留供应商鉴权，实际 %q", got)
	}
	var outbound map[string]any
	if err := json.Unmarshal(plan.MaterializedBody(), &outbound); err != nil {
		t.Fatalf("桥接正文非法: %v", err)
	}
	if outbound["model"] != "actual-model-f" || outbound["instructions"] != "keep" {
		t.Fatalf("应保留重定向模型与原 instructions，实际 %v", outbound)
	}
	if outbound["stream"] != true || outbound["store"] != false {
		t.Fatalf("桥接必须 stream:true store:false，实际 %v", outbound)
	}
	input, _ := outbound["input"].([]any)
	if len(input) != 2 {
		t.Fatalf("字符串 input 应转成 user 消息并追加 trigger，实际 %v", outbound["input"])
	}
	first, _ := input[0].(map[string]any)
	last, _ := input[1].(map[string]any)
	if first["type"] != "message" || first["role"] != "user" || last["type"] != "compaction_trigger" {
		t.Fatalf("字符串 input 转换不正确: %v", input)
	}
	if len(plan.compactKept) != 1 {
		t.Fatalf("应保留一条 user 消息用于还原，实际 %d", len(plan.compactKept))
	}

	stateful := buildUnaryCompactTestPlan(t, provider,
		`{"model":"alias-model-f","previous_response_id":"resp_prev","input":[{"type":"message","role":"user","content":"hi"}]}`)
	if stateful.UnaryCompactBridge {
		t.Fatal("有状态请求不得桥接")
	}
	if !strings.HasSuffix(stateful.URL, "/v1/responses/compact?trace=1") {
		t.Fatalf("有状态请求应保持原生路径，实际 %s", stateful.URL)
	}
}

func TestCompactBridgeCompatGatewayPlanAdapts(t *testing.T) {
	provider := Provider{
		ID:   9103,
		Type: convert.ProviderOpenAICompatible,
		Key:  "key-f-compat",
		URL:  "https://gateway.example.test",
	}
	key, ok := compactBridgeCapabilityKey(provider, Endpoint{}, "gpt-compat")
	if !ok {
		t.Fatal("能力键应可计算")
	}
	defaultCompactBridgeCapabilityCache.rememberTrigger(key, time.Now())
	defaultCompactBridgeCapabilityCache.rememberLegacyMissing(key, time.Now())
	plan, err := BuildPlan(PlanInput{
		Client: ClientRequest{
			Method:  "POST",
			Path:    "/v1/responses/compact",
			Format:  convert.FormatResponse,
			Model:   "gpt-compat",
			Body:    []byte(`{"model":"gpt-compat","input":[{"type":"message","role":"user","content":"hi"}]}`),
			HasBody: true,
		},
		Target: Target{Provider: provider},
	})
	if err != nil {
		t.Fatalf("BuildPlan 失败: %v", err)
	}
	if !plan.UnaryCompactBridge || !strings.HasSuffix(plan.URL, "/v1/responses") {
		t.Fatalf("兼容网关确认能力后应桥接，bridge=%v url=%s protocol=%s conversion=%v", plan.UnaryCompactBridge, plan.URL, plan.Protocol, plan.Conversion)
	}
}

func TestCompactBridgeAvoidsDuplicateTrigger(t *testing.T) {
	provider := Provider{
		ID:   9102,
		Type: convert.ProviderCodex,
		Key:  "key-f-dup",
		URL:  "https://upstream.example.test",
	}
	key, ok := compactBridgeCapabilityKey(provider, Endpoint{}, "alias-model-f")
	if !ok {
		t.Fatal("能力键应可计算")
	}
	defaultCompactBridgeCapabilityCache.rememberTrigger(key, time.Now())

	plan := buildUnaryCompactTestPlan(t, provider,
		`{"model":"alias-model-f","input":[{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`)
	if plan == nil || !plan.UnaryCompactBridge {
		t.Fatal("末尾已有 trigger 的请求应保持可桥接")
	}
	var outbound struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(plan.MaterializedBody(), &outbound); err != nil {
		t.Fatalf("桥接正文非法: %v", err)
	}
	count := 0
	for _, item := range outbound.Input {
		if item["type"] == "compaction_trigger" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("桥接不得重复 trigger，实际 %d", count)
	}
}

func TestCompactBridgeLegacyMissingDetection(t *testing.T) {
	cases := []struct {
		status int
		body   string
		want   bool
	}{
		{405, `{"error":{"message":"method not allowed"}}`, true},
		{501, `not implemented`, true},
		{404, `{"detail":"Not Found"}`, false},
		{404, `{"error":{"message":"model not found"}}`, false},
		{404, `{"error":{"message":"permission denied"}}`, false},
		{404, `{"error":{"message":"unknown endpoint"}}`, true},
		{400, `{"error":{"message":"this endpoint is not supported"}}`, true},
		{400, `{"error":{"message":"invalid input"}}`, false},
	}
	for _, testCase := range cases {
		if got := legacyCompactEndpointMissing(testCase.status, testCase.body); got != testCase.want {
			t.Fatalf("status=%d body=%s: got %v want %v", testCase.status, testCase.body, got, testCase.want)
		}
	}
}

func TestCompactBridgeCapabilityCacheBoundedAndExpires(t *testing.T) {
	cache := newCompactBridgeCapabilityCache(time.Minute, 2)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	keys := [][32]byte{{1}, {2}, {3}}
	cache.rememberTrigger(keys[0], now)
	cache.rememberTrigger(keys[1], now)
	cache.rememberTrigger(keys[2], now.Add(30*time.Second))
	kept := 0
	for _, key := range keys {
		if cache.lookup(key, convert.ProviderCodex, now.Add(31*time.Second)) {
			kept++
		}
	}
	if kept != 2 {
		t.Fatalf("缓存应有界为 2 条，实际 %d", kept)
	}
	if cache.lookup(keys[2], convert.ProviderCodex, now.Add(2*time.Minute)) {
		t.Fatal("过期能力不应继续生效")
	}
}

func TestCompactBridgeGatherSSEValidation(t *testing.T) {
	kept := []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","content":"hi"}`)}
	completed := "event: response.completed\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"created_at\":1700000000,\"usage\":{\"input_tokens\":1},\"output\":[{\"type\":\"compaction\",\"encrypted_content\":\"sealed\"}]}}\n\n"
	body, reason, err := collectCompactBridgeSSE(context.Background(), strings.NewReader(completed), 1<<20, kept)
	if err != nil || reason != "" || !strings.Contains(string(body), `"object":"response.compaction"`) {
		t.Fatalf("完整终态应还原成功，body=%s reason=%q err=%v", body, reason, err)
	}
	_, reason, err = collectCompactBridgeSSE(context.Background(), strings.NewReader("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"output\":[]}}\n\n"), 1<<20, kept)
	if err != nil || reason != "missing item" {
		t.Fatalf("无 compaction item 应失败，reason=%q err=%v", reason, err)
	}
	_, reason, err = collectCompactBridgeSSE(context.Background(), strings.NewReader("event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"sealed\"}}\n\n"), 1<<20, kept)
	if err != nil || reason != "incomplete" {
		t.Fatalf("缺少终态应失败，reason=%q err=%v", reason, err)
	}
	_, reason, err = collectCompactBridgeSSE(context.Background(), strings.NewReader(completed), 16, kept)
	if err != nil || reason != "too large" {
		t.Fatalf("超限应失败，reason=%q err=%v", reason, err)
	}
}

func TestCompactBridgeParsesJSONResponse(t *testing.T) {
	kept := []json.RawMessage{json.RawMessage(`{"type":"message","role":"user","content":"hi"}`)}
	body := []byte(`{"id":"resp_json","object":"response","status":"completed","created_at":123,"usage":{"input_tokens":5},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"drop"}]},{"id":"cmp_json","type":"compaction","encrypted_content":"sealed-json","extra":1}]}`)
	reply, reason := parseCompactBridgeJSON(body, kept)
	if reason != "" {
		t.Fatalf("JSON 响应应还原成功，reason=%q", reason)
	}
	var restored struct {
		ID        string            `json:"id"`
		Object    string            `json:"object"`
		CreatedAt int64             `json:"created_at"`
		Usage     map[string]any    `json:"usage"`
		Output    []json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(reply, &restored); err != nil {
		t.Fatalf("还原 JSON 非法: %v", err)
	}
	if restored.ID != "resp_json" || restored.Object != "response.compaction" || restored.CreatedAt != 123 {
		t.Fatalf("应保留 id/object/created_at，实际 %+v", restored)
	}
	if restored.Usage["input_tokens"] != float64(5) {
		t.Fatalf("应保留 usage，实际 %+v", restored.Usage)
	}
	if len(restored.Output) != 2 || strings.Contains(string(reply), "drop") {
		t.Fatalf("只应保留 user 消息与 compaction item，实际 %s", reply)
	}
	if !strings.Contains(string(restored.Output[1]), `"extra":1`) || !strings.Contains(string(restored.Output[1]), "sealed-json") {
		t.Fatalf("compaction item 原始字段应保留，实际 %s", restored.Output[1])
	}
}
