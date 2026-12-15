package dataplane

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
)

type compactBridgeRecordedRequest struct {
	Method   string
	Path     string
	RawQuery string
	Header   http.Header
	Body     []byte
}

type compactBridgeMock struct {
	server   *httptest.Server
	mu       sync.Mutex
	requests []compactBridgeRecordedRequest
	reply    func(index int, request compactBridgeRecordedRequest) compactTestResponse
}

func newCompactBridgeMock(t *testing.T, reply func(index int, request compactBridgeRecordedRequest) compactTestResponse) *compactBridgeMock {
	t.Helper()
	mock := &compactBridgeMock{reply: reply}
	mock.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		recorded := compactBridgeRecordedRequest{
			Method:   request.Method,
			Path:     request.URL.Path,
			RawQuery: request.URL.RawQuery,
			Header:   request.Header.Clone(),
			Body:     append([]byte(nil), body...),
		}
		mock.mu.Lock()
		index := len(mock.requests)
		mock.requests = append(mock.requests, recorded)
		mock.mu.Unlock()
		response := mock.reply(index, recorded)
		status := response.status
		if status == 0 {
			status = http.StatusOK
		}
		if response.contentType != "" {
			writer.Header().Set("Content-Type", response.contentType)
		}
		writer.WriteHeader(status)
		_, _ = io.WriteString(writer, response.body)
	}))
	t.Cleanup(mock.server.Close)
	return mock
}

func (m *compactBridgeMock) recorded() []compactBridgeRecordedRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]compactBridgeRecordedRequest(nil), m.requests...)
}

type compactBridgeProviderSpec struct {
	providerType convert.ProviderType
	url          string
	key          string
	redirects    json.RawMessage
	attempts     int
}

type compactBridgeCandidates struct {
	mu    sync.RWMutex
	specs map[int64]compactBridgeProviderSpec
}

func (c *compactBridgeCandidates) set(providerID int64, spec compactBridgeProviderSpec) {
	c.mu.Lock()
	if c.specs == nil {
		c.specs = map[int64]compactBridgeProviderSpec{}
	}
	c.specs[providerID] = spec
	c.mu.Unlock()
}

func (c *compactBridgeCandidates) candidate(providerID int64) *forward.Candidate {
	c.mu.RLock()
	spec, ok := c.specs[providerID]
	c.mu.RUnlock()
	if !ok {
		return nil
	}
	attempts := spec.attempts
	if attempts <= 0 {
		attempts = 1
	}
	return &forward.Candidate{
		Provider: forward.Provider{
			ID:               providerID,
			Name:             fmt.Sprintf("provider-%d", providerID),
			Type:             spec.providerType,
			URL:              spec.url,
			Key:              spec.key,
			MaxRetryAttempts: &attempts,
			ModelRedirects:   spec.redirects,
		},
	}
}

func (c *compactBridgeCandidates) Candidate(
	_ context.Context,
	selection pctx.ProviderSelection,
	_ SelectionFacts,
) (*forward.Candidate, route.Result, error) {
	return c.candidate(selection.ProviderID), route.Result{}, nil
}

func (c *compactBridgeCandidates) Failover(
	_ context.Context,
	_ SelectionFacts,
) (*forward.Candidate, route.Result, error) {
	return nil, route.Result{}, nil
}

type compactBridgeSelector struct {
	mu        sync.RWMutex
	selection pctx.ProviderSelection
}

func (s *compactBridgeSelector) Select(_ context.Context, pc *pctx.Context) (pctx.ProviderSelection, error) {
	s.mu.RLock()
	selection := s.selection
	s.mu.RUnlock()
	pc.SetProvider(selection)
	return selection, nil
}

func (s *compactBridgeSelector) set(providerID int64, providerType convert.ProviderType) {
	s.mu.Lock()
	s.selection = pctx.ProviderSelection{
		ProviderID: providerID,
		Name:       fmt.Sprintf("provider-%d", providerID),
		Type:       string(providerType),
	}
	s.mu.Unlock()
}

func newCompactBridgeTestHandler(
	t *testing.T,
	candidates CandidateSource,
	selector guard.ProviderSelector,
) (*Handler, *fakeSettler) {
	t.Helper()
	dialClient, err := dial.New(dial.Options{})
	if err != nil {
		t.Fatalf("拨号器构造失败: %v", err)
	}
	settler := &fakeSettler{}
	auth := fakeAuth{
		user: guard.User{ID: 1, Name: "test-user", IsEnabled: true},
		key:  guard.Key{ID: 2, Name: "test-key", UserID: 1},
	}
	handler, err := New(Options{
		Logger: logx.New(nil),
		Base: guard.Deps{
			Auth:           auth,
			Users:          auth,
			Settings:       hedgeTestSettings{},
			Sensitive:      fakeEmptySource{},
			Filters:        fakeEmptySource{},
			Provider:       selector,
			MessageContext: &fakeMessageWriter{},
		},
		Candidates: candidates,
		Settlers: func(*RequestState) Settler {
			return settler
		},
		Forward: forward.Deps{Dial: dialClient},
		Stream:  forward.StreamOptions{Budget: gate.DefaultBudget()},
	})
	if err != nil {
		t.Fatalf("数据面构造失败: %v", err)
	}
	return handler, settler
}

func compactBridgeTriggerRequestBody(stream bool) string {
	streamField := ""
	if stream {
		streamField = `,"stream":true`
	}
	return `{"model":"` + compactTestModel + `"` + streamField + `,"input":[` +
		`{"type":"message","role":"user","content":"hi"},` +
		`{"type":"compaction_trigger"}]}`
}

func compactBridgeCompactionRequestBody() string {
	return `{"model":"` + compactTestModel + `","instructions":"keep-original","temperature":0.2,"input":[` +
		`{"type":"message","role":"user","content":"first"},` +
		`{"type":"message","role":"system","content":"sys"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"second"}]}]}`
}

func compactBridgeTriggerStream(item, respID string, createdAt int64) compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"`+respID+`","status":"in_progress"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"cmp_item_1","type":"compaction","encrypted_content":"`+item+`","extra":{"k":"v"}}}`,
		`{"type":"response.completed","response":{"id":"`+respID+`","status":"completed","created_at":`+strconv.FormatInt(createdAt, 10)+`,"usage":{"input_tokens":12,"output_tokens":3,"total_tokens":15},"output":[{"id":"cmp_item_1","type":"compaction","encrypted_content":"`+item+`","extra":{"k":"v"}}]}}`,
	)
}

func compactBridgeCompactionStream(item, respID string, createdAt int64) compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"`+respID+`","status":"in_progress"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"cmp_item_final","type":"compaction","encrypted_content":"`+item+`","extra":{"nested":[1,2]}}}`,
		`{"type":"response.output_text.delta","delta":"irrelevant text"}`,
		`{"type":"response.completed","response":{"id":"`+respID+`","status":"completed","created_at":`+strconv.FormatInt(createdAt, 10)+`,"usage":{"input_tokens":21,"output_tokens":4,"total_tokens":25},"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"drop me"}]},{"type":"reasoning","id":"rs_1","encrypted_content":"ignore-me"},{"id":"cmp_item_final","type":"compaction","encrypted_content":"`+item+`","extra":{"nested":[1,2]}}]}}`,
	)
}

func TestCompactBridgeNativePassthroughWithoutEvidence(t *testing.T) {
	upstream := newCompactBridgeMock(t, func(_ int, _ compactBridgeRecordedRequest) compactTestResponse {
		return compactTestJSONSuccess()
	})
	body := compactBridgeCompactionRequestBody()
	candidates := &compactBridgeCandidates{}
	candidates.set(7, compactBridgeProviderSpec{
		providerType: convert.ProviderCodex,
		url:          upstream.server.URL,
		key:          "key-a",
	})
	selector := &compactBridgeSelector{}
	selector.set(7, convert.ProviderCodex)
	handler, settler := newCompactBridgeTestHandler(t, candidates, selector)

	recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", body, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("原生压缩直通应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	requests := upstream.recorded()
	if len(requests) != 1 {
		t.Fatalf("应只出站一次，实际 %d", len(requests))
	}
	if requests[0].Path != "/v1/responses/compact" {
		t.Fatalf("无证据时必须走原生路径，实际 %s", requests[0].Path)
	}
	if string(requests[0].Body) != body {
		t.Fatalf("原生直通不得改写正文，实际 %s", requests[0].Body)
	}
	if got := requests[0].Header.Get("Authorization"); got != "Bearer key-a" {
		t.Fatalf("应使用供应商凭据，实际 %q", got)
	}
	if got := requests[0].Header.Get("x-api-key"); got != "" {
		t.Fatalf("客户端密钥头不得透传，实际 %q", got)
	}
	settler.mu.Lock()
	defer settler.mu.Unlock()
	if len(settler.nonStream) != 1 || settler.nonStream[0].Status != http.StatusOK {
		t.Fatalf("压缩应单次结算为 200，实际 %+v", settler.nonStream)
	}
}

func TestCompactBridgeConfirmedTriggerRestoresCompaction(t *testing.T) {
	redirects := json.RawMessage(`[{"matchType":"exact","source":"` + compactTestModel + `","target":"gpt-compact-actual"}]`)
	upstream := newCompactBridgeMock(t, func(index int, request compactBridgeRecordedRequest) compactTestResponse {
		if index == 0 {
			return compactBridgeTriggerStream("sealed-trigger", "resp_trigger_7", 1700000000)
		}
		if strings.HasSuffix(request.Path, "/v1/responses") {
			return compactBridgeCompactionStream("sealed-final", "resp_compact_7", 1700000001)
		}
		return compactTestNormalChatSuccess()
	})
	candidates := &compactBridgeCandidates{}
	candidates.set(7, compactBridgeProviderSpec{
		providerType: convert.ProviderCodex,
		url:          upstream.server.URL + "/prefix",
		key:          "key-a",
		redirects:    redirects,
	})
	selector := &compactBridgeSelector{}
	selector.set(7, convert.ProviderCodex)
	handler, settler := newCompactBridgeTestHandler(t, candidates, selector)

	learn := serveCompactTestRequest(t, handler, "/v1/responses", compactBridgeTriggerRequestBody(true), nil)
	if learn.Code != http.StatusOK {
		t.Fatalf("触发式压缩学习请求应成功，实际 %d：%s", learn.Code, learn.Body.String())
	}
	recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact?trace=1", compactBridgeCompactionRequestBody(), nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("已确认能力的桥接请求应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	requests := upstream.recorded()
	if len(requests) != 2 {
		t.Fatalf("应出站两次（学习 + 桥接），实际 %d", len(requests))
	}
	bridged := requests[1]
	if bridged.Method != http.MethodPost || bridged.Path != "/prefix/v1/responses" {
		t.Fatalf("桥接应保留基址前缀并改投 /v1/responses，实际 %s %s", bridged.Method, bridged.Path)
	}
	if bridged.RawQuery != "trace=1" {
		t.Fatalf("桥接应保留查询串，实际 %q", bridged.RawQuery)
	}
	if got := bridged.Header.Get("Authorization"); got != "Bearer key-a" {
		t.Fatalf("桥接应保留供应商鉴权，实际 %q", got)
	}
	var outbound map[string]any
	if err := json.Unmarshal(bridged.Body, &outbound); err != nil {
		t.Fatalf("桥接正文不是 JSON: %v", err)
	}
	if outbound["model"] != "gpt-compact-actual" {
		t.Fatalf("桥接应保留重定向后的模型，实际 %v", outbound["model"])
	}
	if outbound["instructions"] != "keep-original" {
		t.Fatalf("桥接应保留 instructions，实际 %v", outbound["instructions"])
	}
	if outbound["temperature"] != 0.2 {
		t.Fatalf("桥接应保留适用参数，实际 %v", outbound["temperature"])
	}
	if outbound["stream"] != true || outbound["store"] != false {
		t.Fatalf("桥接必须 stream:true store:false，实际 stream=%v store=%v", outbound["stream"], outbound["store"])
	}
	input, _ := outbound["input"].([]any)
	if len(input) != 4 {
		t.Fatalf("桥接输入应为 3 条原消息 + 末尾 trigger，实际 %d：%s", len(input), bridged.Body)
	}
	first, _ := input[0].(map[string]any)
	second, _ := input[1].(map[string]any)
	third, _ := input[2].(map[string]any)
	last, _ := input[3].(map[string]any)
	if first["role"] != "user" || second["role"] != "system" || third["role"] != "user" || last["type"] != "compaction_trigger" {
		t.Fatalf("桥接应保留用户消息次序并在末尾追加 trigger，实际 %s", bridged.Body)
	}

	if got := recorder.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("还原后的响应应为 application/json，实际 %q", got)
	}
	if got := recorder.Header().Get("Content-Length"); got != strconv.Itoa(recorder.Body.Len()) {
		t.Fatalf("Content-Length 应与还原正文一致，实际 %q，正文 %d", got, recorder.Body.Len())
	}
	var restored struct {
		ID        string                 `json:"id"`
		Object    string                 `json:"object"`
		CreatedAt int64                  `json:"created_at"`
		Usage     map[string]json.Number `json:"usage"`
		Output    []json.RawMessage      `json:"output"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &restored); err != nil {
		t.Fatalf("还原正文不是合法 JSON: %v", err)
	}
	if restored.ID != "resp_compact_7" || restored.Object != "response.compaction" || restored.CreatedAt != 1700000001 {
		t.Fatalf("还原应保留 id/object/created_at，实际 %+v", restored)
	}
	if restored.Usage["input_tokens"].String() != "21" || restored.Usage["output_tokens"].String() != "4" {
		t.Fatalf("还原应保留 usage，实际 %+v", restored.Usage)
	}
	if len(restored.Output) != 3 {
		t.Fatalf("还原只应保留 user 消息与 compaction item，实际 %d：%s", len(restored.Output), recorder.Body.String())
	}
	var keptFirst struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	_ = json.Unmarshal(restored.Output[0], &keptFirst)
	if keptFirst.Role != "user" || keptFirst.Content != "first" {
		t.Fatalf("第一条 user 消息应原样保留，实际 %s", restored.Output[0])
	}
	var keptSecond struct {
		Role string `json:"role"`
	}
	_ = json.Unmarshal(restored.Output[1], &keptSecond)
	if keptSecond.Role != "user" {
		t.Fatalf("第二条 user 消息应保留，实际 %s", restored.Output[1])
	}
	var item map[string]any
	if err := json.Unmarshal(restored.Output[2], &item); err != nil {
		t.Fatalf("compaction item 非法: %v", err)
	}
	if item["type"] != "compaction" || item["encrypted_content"] != "sealed-final" || item["id"] != "cmp_item_final" {
		t.Fatalf("compaction item 原始字段应保留，实际 %v", item)
	}
	extra, _ := item["extra"].(map[string]any)
	if extra == nil || extra["nested"] == nil {
		t.Fatalf("compaction item 非标准原始字段也应保留，实际 %v", item)
	}
	for _, raw := range restored.Output {
		if strings.Contains(string(raw), "drop me") || strings.Contains(string(raw), "ignore-me") {
			t.Fatalf("无关生成内容不应进入 response.compaction：%s", raw)
		}
	}

	if entry, found := handler.checkpoints.lookup(1, 2, checkpointDigestOf("sealed-final")); !found || entry.origin.providerID != 7 || entry.model != compactTestModel {
		t.Fatalf("桥接还原的 compaction item 应登记签发归属，实际 found=%v entry=%+v", found, entry)
	}

	settler.mu.Lock()
	defer settler.mu.Unlock()
	if len(settler.nonStream) != 1 || settler.nonStream[0].Status != http.StatusOK {
		t.Fatalf("桥接成功应只做一次非流式结算，实际 %+v", settler.nonStream)
	}
	if len(settler.stream) != 1 {
		t.Fatalf("学习请求应只做一次流式结算，实际 %d", len(settler.stream))
	}
}

func TestCompactBridgeFailureWithoutItemDoesNotRetry(t *testing.T) {
	upstream := newCompactBridgeMock(t, func(index int, _ compactBridgeRecordedRequest) compactTestResponse {
		switch index {
		case 0:
			return compactBridgeTriggerStream("sealed-trigger", "resp_trigger_7", 1700000000)
		case 1:
			return compactTestStreamNoCheckpoint()
		default:
			return compactTestStreamTruncated()
		}
	})
	candidates := &compactBridgeCandidates{}
	candidates.set(7, compactBridgeProviderSpec{
		providerType: convert.ProviderCodex,
		url:          upstream.server.URL,
		key:          "key-a",
		attempts:     3,
	})
	selector := &compactBridgeSelector{}
	selector.set(7, convert.ProviderCodex)
	handler, settler := newCompactBridgeTestHandler(t, candidates, selector)

	if learn := serveCompactTestRequest(t, handler, "/v1/responses", compactBridgeTriggerRequestBody(true), nil); learn.Code != http.StatusOK {
		t.Fatalf("触发式压缩学习请求应成功，实际 %d：%s", learn.Code, learn.Body.String())
	}
	for index, label := range []string{"无 compaction item", "截断流"} {
		recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactBridgeCompactionRequestBody(), nil)
		if recorder.Code != http.StatusBadGateway {
			t.Fatalf("%s 应返回 502，实际 %d：%s", label, recorder.Code, recorder.Body.String())
		}
		if strings.Contains(recorder.Body.String(), "response.compaction") {
			t.Fatalf("%s 不得伪造成功响应：%s", label, recorder.Body.String())
		}
		if got := len(upstream.recorded()); got != index+2 {
			t.Fatalf("%s 不得重试或二次生成，实际累计出站 %d", label, got)
		}
	}
	requests := upstream.recorded()
	for _, request := range requests[1:] {
		if request.Path != "/v1/responses" {
			t.Fatalf("桥接失败请求应只发往已授权 /v1/responses，实际 %s", request.Path)
		}
	}
	settler.mu.Lock()
	defer settler.mu.Unlock()
	if len(settler.nonStream) != 2 {
		t.Fatalf("两次失败应各结算一次，实际 %d", len(settler.nonStream))
	}
	for _, settled := range settler.nonStream {
		if settled.Status != http.StatusBadGateway {
			t.Fatalf("失败终态应为 502，实际 %+v", settled)
		}
	}
}

func TestCompactBridgeIsolatesAccountEndpointAndModel(t *testing.T) {
	upstream := newCompactBridgeMock(t, func(index int, request compactBridgeRecordedRequest) compactTestResponse {
		if strings.HasSuffix(request.Path, "/v1/responses") {
			if index == 0 {
				return compactBridgeTriggerStream("sealed-trigger", "resp_trigger_7", 1700000000)
			}
			return compactBridgeCompactionStream("sealed-bridge", "resp_compact_7", 1700000001)
		}
		return compactTestJSONSuccess()
	})
	candidates := &compactBridgeCandidates{}
	candidates.set(7, compactBridgeProviderSpec{providerType: convert.ProviderCodex, url: upstream.server.URL, key: "key-a"})
	candidates.set(8, compactBridgeProviderSpec{providerType: convert.ProviderCodex, url: upstream.server.URL, key: "key-b"})
	selector := &compactBridgeSelector{}
	selector.set(7, convert.ProviderCodex)
	handler, _ := newCompactBridgeTestHandler(t, candidates, selector)

	if learn := serveCompactTestRequest(t, handler, "/v1/responses", compactBridgeTriggerRequestBody(true), nil); learn.Code != http.StatusOK {
		t.Fatalf("触发式压缩学习请求应成功，实际 %d：%s", learn.Code, learn.Body.String())
	}

	selector.set(8, convert.ProviderCodex)
	otherAccount := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactBridgeCompactionRequestBody(), nil)
	if otherAccount.Code != http.StatusOK {
		t.Fatalf("不同账号的原生压缩应成功，实际 %d：%s", otherAccount.Code, otherAccount.Body.String())
	}
	requests := upstream.recorded()
	if requests[len(requests)-1].Path != "/v1/responses/compact" {
		t.Fatalf("不同账号不得复用触发能力，实际路径 %s", requests[len(requests)-1].Path)
	}

	selector.set(7, convert.ProviderCodex)
	otherModelBody := strings.Replace(compactBridgeCompactionRequestBody(), compactTestModel, "gpt-compact-other", 1)
	otherModel := serveCompactTestRequest(t, handler, "/v1/responses/compact", otherModelBody, nil)
	if otherModel.Code != http.StatusOK {
		t.Fatalf("不同模型的原生压缩应成功，实际 %d：%s", otherModel.Code, otherModel.Body.String())
	}
	requests = upstream.recorded()
	if requests[len(requests)-1].Path != "/v1/responses/compact" {
		t.Fatalf("不同模型不得复用触发能力，实际路径 %s", requests[len(requests)-1].Path)
	}

	sameScope := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactBridgeCompactionRequestBody(), nil)
	if sameScope.Code != http.StatusOK || !strings.Contains(sameScope.Body.String(), `"object":"response.compaction"`) {
		t.Fatalf("同账号端点模型应可桥接并还原，实际 %d：%s", sameScope.Code, sameScope.Body.String())
	}
	requests = upstream.recorded()
	if requests[len(requests)-1].Path != "/v1/responses" {
		t.Fatalf("同账号端点模型应走桥接路径，实际 %s", requests[len(requests)-1].Path)
	}
}

func TestCompactBridgeGenericGatewayNeedsExplicitMissingEndpoint(t *testing.T) {
	upstream := newCompactBridgeMock(t, func(index int, request compactBridgeRecordedRequest) compactTestResponse {
		switch index {
		case 0:
			return compactTestResponse{
				status:      http.StatusOK,
				contentType: "application/json",
				body:        `{"id":"resp_trigger_8","object":"response","status":"completed","created_at":1700000000,"usage":{"input_tokens":9,"output_tokens":2,"total_tokens":11},"output":[{"type":"compaction","encrypted_content":"sealed-generic"}]}`,
			}
		case 1:
			return compactTestResponse{
				status:      http.StatusNotFound,
				contentType: "application/json",
				body:        `{"detail":"Not Found"}`,
			}
		case 2:
			return compactTestResponse{
				status:      http.StatusNotFound,
				contentType: "application/json",
				body:        `{"error":{"message":"unknown endpoint: /v1/responses/compact","type":"invalid_request_error"}}`,
			}
		default:
			if strings.HasSuffix(request.Path, "/v1/responses") {
				return compactBridgeCompactionStream("sealed-generic", "resp_compact_8", 1700000001)
			}
			return compactTestJSONSuccess()
		}
	})
	candidates := &compactBridgeCandidates{}
	candidates.set(9, compactBridgeProviderSpec{
		providerType: convert.ProviderOpenAICompatible,
		url:          upstream.server.URL,
		key:          "key-generic",
	})
	selector := &compactBridgeSelector{}
	selector.set(9, convert.ProviderOpenAICompatible)
	handler, _ := newCompactBridgeTestHandler(t, candidates, selector)

	if learn := serveCompactTestRequest(t, handler, "/v1/responses", `{"model":"`+compactTestModel+`","input":[{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`, nil); learn.Code != http.StatusOK {
		t.Fatalf("通用网关触发式压缩学习应成功，实际 %d：%s", learn.Code, learn.Body.String())
	}
	plainNotFound := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactBridgeCompactionRequestBody(), nil)
	if plainNotFound.Code != http.StatusNotFound {
		t.Fatalf("普通 404 应保持原生失败，实际 %d：%s", plainNotFound.Code, plainNotFound.Body.String())
	}
	explicitNotFound := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactBridgeCompactionRequestBody(), nil)
	if explicitNotFound.Code != http.StatusNotFound {
		t.Fatalf("明确路由缺失 404 也应先按原生返回，实际 %d：%s", explicitNotFound.Code, explicitNotFound.Body.String())
	}
	bridged := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactBridgeCompactionRequestBody(), nil)
	if bridged.Code != http.StatusOK || !strings.Contains(bridged.Body.String(), `"object":"response.compaction"`) {
		t.Fatalf("同时确认触发与旧接口缺失后才桥接，实际 %d：%s", bridged.Code, bridged.Body.String())
	}
	requests := upstream.recorded()
	if len(requests) != 4 {
		t.Fatalf("应出站 4 次（学习 + 404 + 404 + 桥接），实际 %d", len(requests))
	}
	for index := 1; index <= 2; index++ {
		if requests[index].Path != "/v1/responses/compact" {
			t.Fatalf("第 %d 次不应提前桥接，实际 %s", index, requests[index].Path)
		}
	}
	if requests[3].Path != "/v1/responses" {
		t.Fatalf("确认旧接口缺失后应走触发式路径，实际 %s", requests[3].Path)
	}
}

func TestCompactBridgeRejectsStatefulAndDuplicateTrigger(t *testing.T) {
	upstream := newCompactBridgeMock(t, func(index int, request compactBridgeRecordedRequest) compactTestResponse {
		if index == 0 {
			return compactBridgeTriggerStream("sealed-trigger", "resp_trigger_7", 1700000000)
		}
		if strings.HasSuffix(request.Path, "/v1/responses") {
			return compactBridgeCompactionStream("sealed-final", "resp_compact_7", 1700000001)
		}
		return compactTestJSONSuccess()
	})
	candidates := &compactBridgeCandidates{}
	candidates.set(7, compactBridgeProviderSpec{providerType: convert.ProviderCodex, url: upstream.server.URL, key: "key-a"})
	selector := &compactBridgeSelector{}
	selector.set(7, convert.ProviderCodex)
	handler, _ := newCompactBridgeTestHandler(t, candidates, selector)

	if learn := serveCompactTestRequest(t, handler, "/v1/responses", compactBridgeTriggerRequestBody(true), nil); learn.Code != http.StatusOK {
		t.Fatalf("触发式压缩学习请求应成功，实际 %d：%s", learn.Code, learn.Body.String())
	}
	stateful := `{"model":"` + compactTestModel + `","previous_response_id":"resp_prev","input":[{"type":"message","role":"user","content":"hi"}]}`
	if recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", stateful, nil); recorder.Code != http.StatusOK {
		t.Fatalf("有状态请求应保持原生路径，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	requests := upstream.recorded()
	if requests[len(requests)-1].Path != "/v1/responses/compact" || string(requests[len(requests)-1].Body) != stateful {
		t.Fatalf("有状态请求不得桥接或改写，实际 %s %s", requests[len(requests)-1].Path, requests[len(requests)-1].Body)
	}

	middleTrigger := `{"model":"` + compactTestModel + `","input":[{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"},{"type":"message","role":"user","content":"later"}]}`
	if recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", middleTrigger, nil); recorder.Code != http.StatusOK {
		t.Fatalf("异常 trigger 位置应保持原生，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	requests = upstream.recorded()
	if requests[len(requests)-1].Path != "/v1/responses/compact" {
		t.Fatalf("非末尾 trigger 不应桥接，实际 %s", requests[len(requests)-1].Path)
	}

	trailingTrigger := `{"model":"` + compactTestModel + `","input":[{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`
	if recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", trailingTrigger, nil); recorder.Code != http.StatusOK {
		t.Fatalf("已含末尾 trigger 应可桥接，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	requests = upstream.recorded()
	if requests[len(requests)-1].Path != "/v1/responses" {
		t.Fatalf("末尾已含 trigger 应桥接，实际 %s", requests[len(requests)-1].Path)
	}
	var outbound struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(requests[len(requests)-1].Body, &outbound); err != nil {
		t.Fatalf("桥接正文非法: %v", err)
	}
	triggerCount := 0
	for _, item := range outbound.Input {
		if item["type"] == "compaction_trigger" {
			triggerCount++
		}
	}
	if triggerCount != 1 {
		t.Fatalf("桥接不得重复追加 trigger，实际 %d 个：%s", triggerCount, requests[len(requests)-1].Body)
	}
}
