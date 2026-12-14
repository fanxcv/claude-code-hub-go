package dataplane

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/ingress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
)

// 本文件钉住进程级流式响应名额的生命周期：N 条在途时第 N+1 条被拒、正常结束/失败/取消
// 都归还、一次请求内的重试与供应商切换不重复占位、非流式请求不占名额。
//
// 为什么必须钉：名额只按「并发条数」记账（字节由正文准入预算管），它的全部价值在于
// 「占一次、放一次」；少放一次就是永久泄漏，多占一次会把一次重试放大成 503。两种错误
// 都不会让请求内容出错，只会让容量数字悄悄失真。

const streamAdmissionBody = `{"model":"claude-sonnet-4-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`

// streamAdmissionEvents 是一条能被门控提交的最小合法 SSE 流（首帧即决定性内容帧）。
const streamAdmissionEvents = "event: message_start\ndata: {\"type\":\"message_start\"}\n\n" +
	"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"甲\"}}\n\n" +
	"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"

// streamRequest 造一条带鉴权头的流式请求。
func streamRequest(t *testing.T, body string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", "fake-client-key")
	return request
}

// streamAdmissionHandler 建一个名额上限为 limit 的数据面处理器（正文预算单独可查）。
func streamAdmissionHandler(t *testing.T, upstreamURL string, limit int) *Handler {
	t.Helper()
	handler, _, _ := newTestHandler(t, upstreamURL, fakeAuth{
		user: guard.User{ID: 1, Name: "甲", IsEnabled: true},
		key:  guard.Key{ID: 2, Name: "k", UserID: 1},
	})
	handler.streams = ingress.NewLimiter(limit, 0)
	handler.options.BodyOptions = newBodyOptions(1 << 20)
	return handler
}

// waitStreamsIdle 等到名额与正文占位都归零（取消路径的收敛是异步的）。
func waitStreamsIdle(t *testing.T, handler *Handler) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if handler.streams.Stats().Active == 0 &&
			handler.options.BodyOptions.Admission.Stats().Body.Active == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("名额或正文占位未归还: streams=%+v body=%+v",
		handler.streams.Stats(), handler.options.BodyOptions.Admission.Stats().Body)
}

// TestStreamAdmissionRejectsBeyondLimitAndReturnsSlot 钉住 N/N+1 与归还：
// 第 1 条流在途时第 2 条被本地 503（上游一次都没多收），第 1 条结束后名额回到 0 且可再用；
// 同期非流式请求不受名额限制（名额只数流）。
func TestStreamAdmissionRejectsBeyondLimitAndReturnsSlot(t *testing.T) {
	var upstreamCalls atomic.Int32
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		upstreamCalls.Add(1)
		body, _ := io.ReadAll(request.Body)
		if !strings.Contains(string(body), `"stream":true`) {
			// 非流式请求走这里：立即回 JSON，不占名额。
			writer.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(writer, `{"id":"msg_1","type":"message","usage":{"input_tokens":1,"output_tokens":1}}`)
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		flusher, _ := writer.(http.Flusher)
		_, _ = io.WriteString(writer, streamAdmissionEvents[:strings.Index(streamAdmissionEvents, "event: message_stop")])
		flusher.Flush()
		started <- struct{}{}
		<-release
		_, _ = io.WriteString(writer, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	handler := streamAdmissionHandler(t, upstream.URL, 1)

	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, streamRequest(t, streamAdmissionBody))
		firstDone <- recorder
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("首条流未到达上游")
	}
	if got := handler.streams.Stats().Active; got != 1 {
		t.Fatalf("首条流在途时名额 = %d，期望 1", got)
	}

	// N+1：本地 503，且上游没有收到第二条流。
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, streamRequest(t, streamAdmissionBody))
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("第 2 条流应为 503，实为 %d（%s）", second.Code, second.Body.String())
	}
	if !strings.Contains(second.Body.String(), "stream concurrency limit") {
		t.Fatalf("503 文案应说明流式并发上限，实为 %s", second.Body.String())
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("被名额拒绝的请求不得到达上游，上游实际收到 %d 次", got)
	}

	// 非流式请求不占名额：同一时刻仍能正常完成。
	plain := httptest.NewRecorder()
	handler.ServeHTTP(plain, streamRequest(t, `{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`))
	if plain.Code != http.StatusOK {
		t.Fatalf("非流式请求不应被流名额限制，实为 %d（%s）", plain.Code, plain.Body.String())
	}

	close(release)
	first := <-firstDone
	if first.Code != http.StatusOK {
		t.Fatalf("首条流应成功，实为 %d（%s）", first.Code, first.Body.String())
	}
	if !strings.Contains(first.Body.String(), "message_stop") {
		t.Fatalf("首条流正文应包含终止事件，实为 %q", first.Body.String())
	}
	if got := handler.streams.Stats().Active; got != 0 {
		t.Fatalf("流结束后名额应归零，实为 %d", got)
	}
	waitStreamsIdle(t, handler)

	// 名额可再用：再发一条流应成功（不再 503）。
	again := httptest.NewRecorder()
	handler.ServeHTTP(again, streamRequest(t, streamAdmissionBody))
	if again.Code != http.StatusOK {
		t.Fatalf("归还后的名额应可再用，实为 %d（%s）", again.Code, again.Body.String())
	}
}

// TestStreamAdmissionHeldOnceAcrossRetry 钉住「单请求重试不重复占位」：
// 名额上限 1 时，同一次请求内先失败再重试成功仍须 200；若每次尝试都申请，第二次会 503。
func TestStreamAdmissionHeldOnceAcrossRetry(t *testing.T) {
	var attempts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(writer, `{"error":{"message":"boom"}}`)
			return
		}
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(writer, streamAdmissionEvents)
	}))
	defer upstream.Close()

	handler := streamAdmissionHandler(t, upstream.URL, 1)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, streamRequest(t, streamAdmissionBody))

	if got := attempts.Load(); got != 2 {
		t.Fatalf("应发生一次同家重试（共 2 次上游尝试），实际 %d 次", got)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("重试后应成功，实为 %d（%s）", recorder.Code, recorder.Body.String())
	}
	if got := handler.streams.Stats().Active; got != 0 {
		t.Fatalf("重试成功后名额应归零，实为 %d", got)
	}
}

// TestStreamAdmissionReturnedOnCancel 钉住取消路径：客户端断开后名额与正文占位都归还，
// 即使上游还在引流计量（分离引流不持有名额）。
func TestStreamAdmissionReturnedOnCancel(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		flusher, _ := writer.(http.Flusher)
		_, _ = io.WriteString(writer, streamAdmissionEvents[:strings.Index(streamAdmissionEvents, "event: message_stop")])
		flusher.Flush()
		// 客户端断开前一直不结束：模拟上游仍在推流的现场。
		<-request.Context().Done()
	}))
	defer upstream.Close()

	handler := streamAdmissionHandler(t, upstream.URL, 1)
	server := httptest.NewServer(handler)
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/messages", strings.NewReader(streamAdmissionBody))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", "fake-client-key")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	// 读到首帧即断开：此后名额应归还，而不是等上游引流结束。
	buffer := make([]byte, 64)
	if _, err := response.Body.Read(buffer); err != nil {
		t.Fatalf("读取首帧失败: %v", err)
	}
	cancel()
	_ = response.Body.Close()

	waitStreamsIdle(t, handler)
}

// TestStreamAdmissionReturnedOnFailure 钉住失败路径：所有尝试耗尽后名额归零，后续请求可再用。
func TestStreamAdmissionReturnedOnFailure(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(writer, `{"error":{"message":"boom"}}`)
	}))
	defer upstream.Close()

	handler := streamAdmissionHandler(t, upstream.URL, 1)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, streamRequest(t, streamAdmissionBody))
	if recorder.Code == http.StatusOK {
		t.Fatalf("全部尝试失败时不应返回 200（%s）", recorder.Body.String())
	}
	if got := handler.streams.Stats().Active; got != 0 {
		t.Fatalf("失败后名额应归零，实为 %d", got)
	}

	// 端口钉子：额度是真的可用，而不是只在读数上归零。
	healthy := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(writer, streamAdmissionEvents)
	}))
	defer healthy.Close()
	handler.options.Candidates = &typedCandidates{url: healthy.URL, providerType: convert.ProviderClaude}
	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, streamRequest(t, streamAdmissionBody))
	if recorder.Code != http.StatusOK {
		t.Fatalf("失败请求不得把名额漏占：后续流应成功，实为 %d（%s）", recorder.Code, recorder.Body.String())
	}
}

// TestMaxStreamsDrivesStreamGate 钉住 StoreOptions/Options.MaxStreams → 名额闸门的接线：
// 上限来自配置，且只设并发维度（字节预算归正文准入，不在这里重复记）。
func TestMaxStreamsDrivesStreamGate(t *testing.T) {
	dialClient, err := dial.New(dial.Options{})
	if err != nil {
		t.Fatalf("拨号器构造失败: %v", err)
	}
	handler, err := New(Options{
		Base: guard.Deps{
			Auth:     fakeAuth{user: guard.User{ID: 1, IsEnabled: true}, key: guard.Key{ID: 2, UserID: 1}},
			Users:    fakeAuth{user: guard.User{ID: 1, IsEnabled: true}, key: guard.Key{ID: 2, UserID: 1}},
			Provider: fakeProvider{},
		},
		Candidates: fakeCandidates{url: "http://127.0.0.1:1"},
		Settlers:   func(*RequestState) Settler { return &fakeSettler{} },
		Forward:    forward.Deps{Dial: dialClient},
		MaxStreams: 3,
	})
	if err != nil {
		t.Fatalf("数据面构造失败: %v", err)
	}
	if handler.streams == nil {
		t.Fatal("MaxStreams 非零时必须建出名额闸门：nil 等于静默不限流")
	}
	stats := handler.streams.Stats()
	if stats.MaxConcurrent != 3 {
		t.Fatalf("名额上限 = %d，期望取自配置的 3", stats.MaxConcurrent)
	}
	if stats.MaxBytes != 0 {
		t.Fatalf("流名额不得记字节（MaxBytes = %d）：字节预算归正文准入", stats.MaxBytes)
	}
}

// TestMaxStreamsWiringFillsHandlerOptions 钉住装配内侧：StoreOptions.MaxStreams 必须真的
// 填进 Handler 的 Options。只看 New 的行为盖不住装配处漏填（配置值会静默不生效）。
func TestMaxStreamsWiringFillsHandlerOptions(t *testing.T) {
	source, err := os.ReadFile("assemble.go")
	if err != nil {
		t.Fatalf("读取 assemble.go 失败: %v", err)
	}
	if !strings.Contains(string(source), "MaxStreams: options.MaxStreams,") {
		t.Fatal("assemble.go 里找不到「StoreOptions.MaxStreams → Options.MaxStreams」的接线；" +
			"该行缺失时 CCH_GO_MAX_STREAMS 只装载、不生效")
	}
}

// switchingCandidates 先给第一条上游，耗尽同家重试后切到第二条（钉住「切换不重复占位」）。
type switchingCandidates struct {
	first  string
	second string
}

func (c switchingCandidates) candidate(url string, id int64) (*forward.Candidate, route.Result, error) {
	attempts := 1
	return &forward.Candidate{
		Provider: forward.Provider{
			ID:               id,
			Name:             "假供应商",
			Type:             convert.ProviderClaude,
			URL:              url,
			Key:              "fake-upstream-key",
			MaxRetryAttempts: &attempts,
		},
	}, route.Result{}, nil
}

func (c switchingCandidates) Candidate(
	context.Context, pctx.ProviderSelection, SelectionFacts,
) (*forward.Candidate, route.Result, error) {
	return c.candidate(c.first, 7)
}

func (c switchingCandidates) Failover(context.Context, SelectionFacts) (*forward.Candidate, route.Result, error) {
	return c.candidate(c.second, 8)
}

// TestStreamAdmissionHeldAcrossProviderSwitch 钉住切换路径：第一家失败后切到第二家仍用同一个
// 名额；若按候选各申请一次，上限 1 会让第二家直接 503。
func TestStreamAdmissionHeldAcrossProviderSwitch(t *testing.T) {
	failing := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(writer, `{"error":{"message":"boom"}}`)
	}))
	defer failing.Close()
	healthy := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "text/event-stream")
		writer.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(writer, streamAdmissionEvents)
	}))
	defer healthy.Close()

	handler, _, _ := newTestHandler(t, failing.URL, fakeAuth{
		user: guard.User{ID: 1, Name: "甲", IsEnabled: true},
		key:  guard.Key{ID: 2, Name: "k", UserID: 1},
	})
	handler.streams = ingress.NewLimiter(1, 0)
	handler.options.Candidates = switchingCandidates{first: failing.URL, second: healthy.URL}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, streamRequest(t, streamAdmissionBody))
	if recorder.Code != http.StatusOK {
		t.Fatalf("切换后应成功，实为 %d（%s）", recorder.Code, recorder.Body.String())
	}
	if got := handler.streams.Stats().Active; got != 0 {
		t.Fatalf("切换成功后名额应归零，实为 %d", got)
	}
}
