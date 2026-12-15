package dataplane

import (
	"context"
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
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
	"github.com/fanxcv/claude-code-hub-go/go/internal/ws"
)

const (
	compactTestModel     = "gpt-compact-test"
	compactTestSessionID = "compact-session-0001"
)

type compactTestResponse struct {
	status      int
	contentType string
	body        string
}

type compactTestUpstream struct {
	server   *httptest.Server
	mu       sync.Mutex
	hits     int
	script   []compactTestResponse
	fallback compactTestResponse
}

func newCompactTestUpstream(t *testing.T, fallback compactTestResponse, script ...compactTestResponse) *compactTestUpstream {
	t.Helper()
	upstream := &compactTestUpstream{script: script, fallback: fallback}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.ReadAll(request.Body)
		upstream.mu.Lock()
		index := upstream.hits
		upstream.hits++
		response := upstream.fallback
		if index < len(upstream.script) {
			response = upstream.script[index]
		}
		upstream.mu.Unlock()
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
	t.Cleanup(upstream.server.Close)
	return upstream
}

func (u *compactTestUpstream) hitCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

func compactTestFailResponse() compactTestResponse {
	return compactTestResponse{
		status:      http.StatusBadGateway,
		contentType: "application/json",
		body:        `{"error":{"message":"upstream failed","type":"server_error"}}`,
	}
}

func compactTestStatusResponse(status int) compactTestResponse {
	return compactTestResponse{
		status:      status,
		contentType: "application/json",
		body:        fmt.Sprintf(`{"error":{"message":"status %d","type":"api_error"}}`, status),
	}
}

func compactTestJSONSuccess() compactTestResponse {
	return compactTestResponse{
		status:      http.StatusOK,
		contentType: "application/json",
		body: `{"id":"cmp_1","object":"response.compaction","status":"completed","output":[` +
			`{"id":"msg_1","type":"message","role":"user","content":"kept"},` +
			`{"type":"compaction","encrypted_content":"sealed-checkpoint"}]}`,
	}
}

func compactTestNormalChatSuccess() compactTestResponse {
	return compactTestResponse{
		status:      http.StatusOK,
		contentType: "application/json",
		body: `{"id":"resp_1","object":"response","status":"completed","output":[` +
			`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`,
	}
}

func compactTestSSE(events ...string) compactTestResponse {
	var builder strings.Builder
	for _, event := range events {
		builder.WriteString("event: ")
		builder.WriteString(eventType(event))
		builder.WriteString("\ndata: ")
		builder.WriteString(event)
		builder.WriteString("\n\n")
	}
	return compactTestResponse{status: http.StatusOK, contentType: "text/event-stream", body: builder.String()}
}

func eventType(payload string) string {
	const marker = `"type":"`
	index := strings.Index(payload, marker)
	if index < 0 {
		return ""
	}
	rest := payload[index+len(marker):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return ""
	}
	return rest[:end]
}

const compactTestCheckpointItem = `{"type":"compaction","encrypted_content":"sealed-checkpoint"}`

func compactTestStreamSuccess() compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":`+compactTestCheckpointItem+`}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[`+compactTestCheckpointItem+`]}}`,
	)
}

func compactTestStreamFailed() compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":`+compactTestCheckpointItem+`}`,
		`{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"message":"internal failure"}}}`,
	)
}

func compactTestStreamTruncated() compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":`+compactTestCheckpointItem+`}`,
	)
}

func compactTestStreamNoCheckpoint() compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
		`{"type":"response.output_text.delta","delta":"not a checkpoint"}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`,
	)
}

type compactTestCandidates struct {
	providerType convert.ProviderType
	upstreams    map[int64]string
	order        []int64
}

func (c compactTestCandidates) candidate(providerID int64) *forward.Candidate {
	url := c.upstreams[providerID]
	if url == "" {
		return nil
	}
	attempts := 1
	return &forward.Candidate{
		Provider: forward.Provider{
			ID:               providerID,
			Name:             fmt.Sprintf("provider-%d", providerID),
			Type:             c.providerType,
			URL:              url,
			Key:              "fake-upstream-key",
			MaxRetryAttempts: &attempts,
		},
	}
}

func (c compactTestCandidates) Candidate(
	_ context.Context,
	selection pctx.ProviderSelection,
	_ SelectionFacts,
) (*forward.Candidate, route.Result, error) {
	return c.candidate(selection.ProviderID), route.Result{}, nil
}

func (c compactTestCandidates) Failover(
	_ context.Context,
	facts SelectionFacts,
) (*forward.Candidate, route.Result, error) {
	excluded := map[int64]bool{}
	for _, id := range facts.ExcludeIDs {
		excluded[id] = true
	}
	for _, id := range c.order {
		if excluded[id] {
			continue
		}
		if candidate := c.candidate(id); candidate != nil {
			return candidate, route.Result{}, nil
		}
	}
	for id := range c.upstreams {
		if !excluded[id] {
			if candidate := c.candidate(id); candidate != nil {
				return candidate, route.Result{}, nil
			}
		}
	}
	return nil, route.Result{}, nil
}

type compactMutableProvider struct {
	mu        sync.RWMutex
	selection pctx.ProviderSelection
}

func (p *compactMutableProvider) Select(_ context.Context, pc *pctx.Context) (pctx.ProviderSelection, error) {
	p.mu.RLock()
	selection := p.selection
	p.mu.RUnlock()
	pc.SetProvider(selection)
	return selection, nil
}

func (p *compactMutableProvider) set(providerID int64) {
	p.mu.Lock()
	p.selection = pctx.ProviderSelection{ProviderID: providerID, Name: fmt.Sprintf("provider-%d", providerID), Type: "codex"}
	p.mu.Unlock()
}

func newCompactTestHandler(
	t *testing.T,
	candidates CandidateSource,
	provider guard.ProviderSelector,
	now func() time.Time,
) (*Handler, *fakeSettler, *fakeMessageWriter) {
	t.Helper()
	dialClient, err := dial.New(dial.Options{})
	if err != nil {
		t.Fatalf("拨号器构造失败: %v", err)
	}
	settler := &fakeSettler{}
	messages := &fakeMessageWriter{}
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
			Provider:       provider,
			MessageContext: messages,
		},
		Candidates: candidates,
		Settlers: func(*RequestState) Settler {
			return settler
		},
		Forward: forward.Deps{Dial: dialClient},
		Stream:  forward.StreamOptions{Budget: gate.DefaultBudget()},
		Now:     now,
	})
	if err != nil {
		t.Fatalf("数据面构造失败: %v", err)
	}
	return handler, settler, messages
}

func compactTestSingleHandler(
	t *testing.T,
	upstream *compactTestUpstream,
	now func() time.Time,
) (*Handler, *fakeSettler) {
	handler, settler, _ := newCompactTestHandler(
		t,
		compactTestCandidates{
			providerType: convert.ProviderCodex,
			upstreams:    map[int64]string{7: upstream.server.URL},
		},
		fakeProvider{selection: pctx.ProviderSelection{ProviderID: 7, Name: "provider-7", Type: "codex"}},
		now,
	)
	return handler, settler
}

func compactEndpointBody(conversationID string) string {
	return `{"model":"` + compactTestModel + `","prompt_cache_key":"` + conversationID +
		`","input":[{"type":"message","role":"user","content":"hi"}]}`
}

func compactTriggerBody(conversationID string, stream bool) string {
	streamField := ""
	if stream {
		streamField = `,"stream":true`
	}
	return `{"model":"` + compactTestModel + `","prompt_cache_key":"` + conversationID + `"` + streamField +
		`,"input":[{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`
}

func compactNormalBody(conversationID string) string {
	return `{"model":"` + compactTestModel + `","prompt_cache_key":"` + conversationID +
		`","input":[{"type":"message","role":"user","content":"hello"}]}`
}

func compactHistoryOnlyBody(conversationID string) string {
	return `{"model":"` + compactTestModel + `","prompt_cache_key":"` + conversationID +
		`","context_management":{"edits":[{"type":"clear_thinking"}]},"input":[` +
		`{"type":"compaction","encrypted_content":"old-checkpoint"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"compaction_trigger"}]}]}`
}

func serveCompactTestRequest(t *testing.T, handler *Handler, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", "fake-client-key")
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func TestCompactGuardShortCircuitsCompactionAndIsolatesChat(t *testing.T) {
	upstream := newCompactTestUpstream(t, compactTestFailResponse(),
		compactTestFailResponse(),
		compactTestFailResponse(),
		compactTestFailResponse(),
		compactTestNormalChatSuccess(),
		compactTestNormalChatSuccess(),
	)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	handler, settler := compactTestSingleHandler(t, upstream, func() time.Time { return now })

	for i := 0; i < compactFailureThreshold; i++ {
		recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactEndpointBody(compactTestSessionID), nil)
		if recorder.Code == http.StatusBadRequest {
			t.Fatalf("第 %d 次压缩不应被短路，实际 400：%s", i+1, recorder.Body.String())
		}
		if got := upstream.hitCount(); got != i+1 {
			t.Fatalf("第 %d 次压缩应出站一次，累计 %d 次", i+1, got)
		}
	}

	blocked := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactEndpointBody(compactTestSessionID), nil)
	if blocked.Code != http.StatusBadRequest {
		t.Fatalf("连续失败后应短路为 400，实际 %d：%s", blocked.Code, blocked.Body.String())
	}
	if !strings.Contains(blocked.Body.String(), "do not retry") || !strings.Contains(blocked.Body.String(), "5m") {
		t.Fatalf("短路响应应说明不要重试并给出剩余时间，实际 %s", blocked.Body.String())
	}
	if got := upstream.hitCount(); got != compactFailureThreshold {
		t.Fatalf("被短路请求不应出站，累计 %d 次", got)
	}
	settler.mu.Lock()
	nonStream := len(settler.nonStream)
	settler.mu.Unlock()
	if nonStream < compactFailureThreshold+1 {
		t.Fatalf("短路也应保持结算，实际结算 %d 次", nonStream)
	}

	chat := serveCompactTestRequest(t, handler, "/v1/responses", compactNormalBody(compactTestSessionID), nil)
	if chat.Code != http.StatusOK {
		t.Fatalf("同会话的普通对话不应被压缩短路影响，实际 %d：%s", chat.Code, chat.Body.String())
	}
	if got := upstream.hitCount(); got != compactFailureThreshold+1 {
		t.Fatalf("普通对话应正常出站，累计 %d 次", got)
	}

	history := serveCompactTestRequest(t, handler, "/v1/responses", compactHistoryOnlyBody(compactTestSessionID), nil)
	if history.Code != http.StatusOK {
		t.Fatalf("仅含压缩历史/上下文管理/文本命中的对话不应被识别为压缩，实际 %d：%s", history.Code, history.Body.String())
	}
	if got := upstream.hitCount(); got != compactFailureThreshold+2 {
		t.Fatalf("普通含压缩历史请求应正常出站，累计 %d 次", got)
	}
}

func TestCompactGuardSuccessClearsFailureCount(t *testing.T) {
	upstream := newCompactTestUpstream(t, compactTestFailResponse(),
		compactTestFailResponse(),
		compactTestFailResponse(),
		compactTestJSONSuccess(),
		compactTestFailResponse(),
		compactTestFailResponse(),
		compactTestFailResponse(),
	)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	handler, _ := compactTestSingleHandler(t, upstream, func() time.Time { return now })

	for i := 0; i < compactFailureThreshold+3; i++ {
		recorder := serveCompactTestRequest(t, handler, "/v1/responses", compactTriggerBody(compactTestSessionID, false), nil)
		if recorder.Code == http.StatusBadRequest {
			t.Fatalf("第 %d 次请求不应被短路，实际 400：%s", i+1, recorder.Body.String())
		}
		if got := upstream.hitCount(); got != i+1 {
			t.Fatalf("第 %d 次请求应出站一次，累计 %d 次", i+1, got)
		}
	}
	blocked := serveCompactTestRequest(t, handler, "/v1/responses", compactTriggerBody(compactTestSessionID, false), nil)
	if blocked.Code != http.StatusBadRequest {
		t.Fatalf("成功清零后再次连续失败应重新短路，实际 %d：%s", blocked.Code, blocked.Body.String())
	}
	if got := upstream.hitCount(); got != compactFailureThreshold+3 {
		t.Fatalf("被拦截请求不应出站，累计 %d 次", got)
	}
}

func TestCompactGuardExpiryReleasesWithoutBlockedExtension(t *testing.T) {
	upstream := newCompactTestUpstream(t, compactTestFailResponse())
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	handler, _ := compactTestSingleHandler(t, upstream, func() time.Time { return now })

	for i := 0; i < compactFailureThreshold; i++ {
		recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactEndpointBody(compactTestSessionID), nil)
		if recorder.Code == http.StatusBadRequest {
			t.Fatalf("窗口内第 %d 次失败不应被短路：%s", i+1, recorder.Body.String())
		}
	}
	if got := upstream.hitCount(); got != compactFailureThreshold {
		t.Fatalf("三次失败应出站三次，实际 %d", got)
	}

	now = now.Add(4 * time.Minute)
	if recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactEndpointBody(compactTestSessionID), nil); recorder.Code != http.StatusBadRequest {
		t.Fatalf("窗口内应继续短路，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	if got := upstream.hitCount(); got != compactFailureThreshold {
		t.Fatalf("窗口内被拦截请求不应出站，实际 %d", got)
	}

	now = now.Add(time.Minute + time.Second)
	if recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactEndpointBody(compactTestSessionID), nil); recorder.Code == http.StatusBadRequest {
		t.Fatalf("窗口过后应放行，实际仍 400：%s", recorder.Body.String())
	}
	if got := upstream.hitCount(); got != compactFailureThreshold+1 {
		t.Fatalf("窗口过后放行应出站一次，累计 %d", got)
	}
	for i := 0; i < 2; i++ {
		if recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactEndpointBody(compactTestSessionID), nil); recorder.Code == http.StatusBadRequest {
			t.Fatalf("窗口重置后第 %d 次失败不应立即短路：%s", i+2, recorder.Body.String())
		}
	}
	if recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact", compactEndpointBody(compactTestSessionID), nil); recorder.Code != http.StatusBadRequest {
		t.Fatalf("窗口重置后连续三次失败应再次短路，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	if got := upstream.hitCount(); got != compactFailureThreshold+3 {
		t.Fatalf("再次短路前只应再出站三次，累计 %d", got)
	}
}

func TestCompactGuardStreamingFailureSuccessAndMissingCheckpoint(t *testing.T) {
	upstream := newCompactTestUpstream(t, compactTestStreamFailed(),
		compactTestStreamFailed(),
		compactTestStreamTruncated(),
		compactTestStreamSuccess(),
		compactTestStreamNoCheckpoint(),
		compactTestStreamNoCheckpoint(),
		compactTestStreamNoCheckpoint(),
	)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	handler, _ := compactTestSingleHandler(t, upstream, func() time.Time { return now })

	for i := 0; i < 6; i++ {
		recorder := serveCompactTestRequest(t, handler, "/v1/responses", compactTriggerBody(compactTestSessionID, true), nil)
		if recorder.Code == http.StatusBadRequest {
			t.Fatalf("流式第 %d 次请求不应被短路，实际 400：%s", i+1, recorder.Body.String())
		}
		if got := upstream.hitCount(); got != i+1 {
			t.Fatalf("流式第 %d 次请求应出站一次，累计 %d 次", i+1, got)
		}
	}
	blocked := serveCompactTestRequest(t, handler, "/v1/responses", compactTriggerBody(compactTestSessionID, true), nil)
	if blocked.Code != http.StatusBadRequest {
		t.Fatalf("流式连续失败（含 200 内部失败与缺少检查点）后应短路，实际 %d：%s", blocked.Code, blocked.Body.String())
	}
	if got := upstream.hitCount(); got != 6 {
		t.Fatalf("流式被拦截请求不应出站，累计 %d 次", got)
	}
}

func TestCompactGuardFailoverAttributesFinalProvider(t *testing.T) {
	upstreamA := newCompactTestUpstream(t, compactTestFailResponse(),
		compactTestFailResponse(),
		compactTestFailResponse(),
		compactTestFailResponse(),
		compactTestJSONSuccess(),
	)
	upstreamB := newCompactTestUpstream(t, compactTestFailResponse())
	provider := &compactMutableProvider{}
	provider.set(7)
	handler, _, _ := newCompactTestHandler(
		t,
		compactTestCandidates{
			providerType: convert.ProviderCodex,
			upstreams:    map[int64]string{7: upstreamA.server.URL, 8: upstreamB.server.URL},
			order:        []int64{7, 8},
		},
		provider,
		nil,
	)

	for i := 0; i < compactFailureThreshold; i++ {
		recorder := serveCompactTestRequest(t, handler, "/v1/responses", compactTriggerBody(compactTestSessionID, false), nil)
		if recorder.Code == http.StatusBadRequest {
			t.Fatalf("第 %d 次请求不应被短路：%s", i+1, recorder.Body.String())
		}
	}
	if got := upstreamA.hitCount(); got != 3 {
		t.Fatalf("初始供应商应被尝试三次，实际 %d", got)
	}
	if got := upstreamB.hitCount(); got != 3 {
		t.Fatalf("换路后的供应商应被尝试三次，实际 %d", got)
	}

	provider.set(8)
	blocked := serveCompactTestRequest(t, handler, "/v1/responses", compactTriggerBody(compactTestSessionID, false), nil)
	if blocked.Code != http.StatusBadRequest {
		t.Fatalf("失败应归到最终供应商 8 并短路，实际 %d：%s", blocked.Code, blocked.Body.String())
	}
	if upstreamA.hitCount() != 3 || upstreamB.hitCount() != 3 {
		t.Fatalf("短路不应再出站，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}

	provider.set(7)
	allowed := serveCompactTestRequest(t, handler, "/v1/responses", compactTriggerBody(compactTestSessionID, false), nil)
	if allowed.Code == http.StatusBadRequest {
		t.Fatalf("初始供应商 7 不应被错误归因短路，实际 400：%s", allowed.Body.String())
	}
	if got := upstreamA.hitCount(); got != 4 {
		t.Fatalf("初始供应商 7 应被放行并出站，实际累计 %d", got)
	}
}

func TestCompactGuardRequiresReliableIdentity(t *testing.T) {
	upstream := newCompactTestUpstream(t, compactTestFailResponse())
	handler, _ := compactTestSingleHandler(t, upstream, nil)

	for i := 0; i < compactFailureThreshold+1; i++ {
		recorder := serveCompactTestRequest(t, handler, "/v1/responses/compact",
			`{"model":"`+compactTestModel+`","input":[{"type":"message","role":"user","content":"hi"}]}`, nil)
		if recorder.Code == http.StatusBadRequest {
			t.Fatalf("无可靠身份不应启用压缩短路：%s", recorder.Body.String())
		}
	}
	if got := upstream.hitCount(); got != compactFailureThreshold+1 {
		t.Fatalf("无可靠身份时每次请求都应出站，累计 %d", got)
	}
}

func TestCompactGuardIgnoresAuthAndClientErrors(t *testing.T) {
	upstream := newCompactTestUpstream(t, compactTestFailResponse(),
		compactTestStatusResponse(http.StatusUnauthorized),
		compactTestStatusResponse(http.StatusUnauthorized),
		compactTestStatusResponse(http.StatusUnauthorized),
		compactTestStatusResponse(http.StatusForbidden),
		compactTestStatusResponse(http.StatusForbidden),
		compactTestStatusResponse(http.StatusForbidden),
		compactTestStatusResponse(http.StatusBadRequest),
		compactTestStatusResponse(http.StatusBadRequest),
		compactTestStatusResponse(http.StatusBadRequest),
		compactTestStatusResponse(http.StatusUnprocessableEntity),
		compactTestStatusResponse(http.StatusUnprocessableEntity),
		compactTestStatusResponse(http.StatusUnprocessableEntity),
	)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	handler, _ := compactTestSingleHandler(t, upstream, func() time.Time { return now })

	for i := 0; i < 12; i++ {
		serveCompactTestRequest(t, handler, "/v1/responses/compact", compactEndpointBody(compactTestSessionID), nil)
	}
	if got := upstream.hitCount(); got != 12 {
		t.Fatalf("401/403/客户端格式错误不应计数，十二次请求都应出站，实际 %d", got)
	}
}

func TestCompactGuardWSAdaptedCompactionShortCircuits(t *testing.T) {
	upstream := newWSE2EUpstream(t)
	handler, _, _, _ := newWSE2EAssembly(t, upstream, wsE2EAssembly{
		providerType:     string(convert.ProviderCodex),
		websocketEnabled: false,
	})

	edge := ws.New(ws.Options{Inner: handler, Logger: logx.New(nil), Secret: "test-secret"})
	server := httptest.NewServer(edge)
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", &websocket.DialOptions{
		HTTPHeader: http.Header{"x-api-key": []string{wsE2EKey}, "Authorization": []string{"Bearer " + wsE2EKey}},
	})
	if err != nil {
		t.Fatalf("客户端 WS 建连失败: %v", err)
	}
	defer conn.CloseNow()

	frame := `{"type":"response.create","model":"` + wsE2EModel +
		`","input":[{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`
	readTurn := func() ([]string, bool) {
		if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
			t.Fatalf("发帧失败: %v", err)
		}
		events := []string{}
		for {
			_, payload, readErr := conn.Read(ctx)
			if readErr != nil {
				return events, false
			}
			text := string(payload)
			events = append(events, text)
			if strings.Contains(text, "response.completed") || strings.Contains(text, `"type":"error"`) {
				return events, true
			}
		}
	}

	for i := 0; i < compactFailureThreshold; i++ {
		events, ended := readTurn()
		if !ended || len(events) == 0 || !strings.Contains(events[len(events)-1], "response.completed") {
			t.Fatalf("WS 第 %d 轮应以终态结束，实际 %v", i+1, events)
		}
	}
	if got := upstream.httpHits.Load(); got != compactFailureThreshold {
		t.Fatalf("WS 适配后的压缩应出站三次，实际 %d", got)
	}

	events, ended := readTurn()
	if !ended || len(events) == 0 {
		t.Fatalf("WS 第 4 轮应收到错误终态，实际 %v", events)
	}
	last := events[len(events)-1]
	if !strings.Contains(last, `"type":"error"`) {
		t.Fatalf("WS 第 4 轮应被压缩短路为错误帧，实际 %s", last)
	}
	if !strings.Contains(last, "do not retry") {
		t.Fatalf("WS 错误帧应说明不要重试，实际 %s", last)
	}
	if got := upstream.httpHits.Load(); got != compactFailureThreshold {
		t.Fatalf("WS 被短路轮次不应出站，实际 %d", got)
	}
}
