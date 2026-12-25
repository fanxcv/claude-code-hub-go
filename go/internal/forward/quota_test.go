package forward

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
)

type quotaClock struct {
	mu  sync.Mutex
	now time.Time
}

func newQuotaClock(base time.Time) *quotaClock {
	return &quotaClock{now: base}
}

func (c *quotaClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *quotaClock) Advance(delta time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(delta)
	c.mu.Unlock()
}

func quotaCandidate(id int64, name, url, key string) *Candidate {
	return &Candidate{Provider: Provider{
		ID:               id,
		Name:             name,
		Type:             convert.ProviderCodex,
		Key:              key,
		URL:              url,
		MaxRetryAttempts: intPointer(1),
	}}
}

func quotaResponsesRequest() ClientRequest {
	return responsesClient(`{"model":"gpt-5","input":"ping","stream":true}`)
}

func quotaStreamOptions(clock *quotaClock) StreamOptions {
	return StreamOptions{
		Format:              convert.FormatResponse,
		CaptureCommitMarker: true,
		ChunkBytes:          32,
		Now:                 clock.Now,
	}
}

func quotaSSEHandler(resetAt time.Time, usedPercent string, hits *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		w.Header().Set("content-type", "text/event-stream")
		w.Header().Set("x-codex-primary-used-percent", usedPercent)
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.Header().Set("x-codex-primary-reset-at", strconv.FormatInt(resetAt.Unix(), 10))
		w.WriteHeader(http.StatusOK)
		for _, chunk := range responsesStreamChunks() {
			_, _ = w.Write([]byte(chunk))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	})
}

func writeQuotaSSE(w http.ResponseWriter, chunks []string) {
	for _, chunk := range chunks {
		_, _ = w.Write([]byte(chunk))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
}

// TestQuotaSignalHTTPHeaderFailoverAndResetRecovery 验证真实 Codex 响应头学习满额、换路跳过、
// 无候选时可重试错误与安全重置提示，以及重置过期后自动恢复。
func TestQuotaSignalHTTPHeaderFailoverAndResetRecovery(t *testing.T) {
	const (
		providerA = int64(960060101)
		providerB = int64(960060102)
	)
	base := time.Unix(1900000000, 0).UTC()
	resetAt := base.Add(time.Hour)
	clock := newQuotaClock(base)

	var hitsA atomic.Int32
	serverA := httptest.NewServer(quotaSSEHandler(resetAt, "100", &hitsA))
	t.Cleanup(serverA.Close)
	var hitsB atomic.Int32
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsB.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeQuotaSSE(w, responsesStreamChunks())
	}))
	t.Cleanup(serverB.Close)

	var failures atomic.Int32
	candidateA := quotaCandidate(providerA, "甲", serverA.URL, "sk-quota-header-a")
	candidateB := quotaCandidate(providerB, "乙", serverB.URL, "sk-quota-header-b")
	deps := Deps{
		Dial:   newTestDial(t),
		Logger: logx.New(io.Discard),
		Facts:  PlanFacts{Client: quotaResponsesRequest()},
		Limits: Limits{RetryDelay: time.Millisecond},
		Now:    clock.Now,
		RecordFailure: func(context.Context, *Failure) {
			failures.Add(1)
		},
	}

	first, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, deps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("首个请求应成功: %v", err)
	}
	if _, outcome := consumeStream(t, first.Stream); outcome.Err != nil {
		t.Fatalf("首个流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 1 {
		t.Fatalf("渠道甲命中 = %d，期望 1", hitsA.Load())
	}

	depsWithSelect := deps
	depsWithSelect.Select = func(_ context.Context, excludeIDs []int64) (*Candidate, error) {
		if len(excludeIDs) != 1 || excludeIDs[0] != providerA {
			t.Fatalf("排除列表 = %v，期望只含已满额候选", excludeIDs)
		}
		return candidateB, nil
	}
	failover, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, depsWithSelect, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("满额候选应换路到替代渠道: %v", err)
	}
	if failover.Provider.ID != providerB {
		t.Fatalf("最终渠道 = %d，期望 %d", failover.Provider.ID, providerB)
	}
	if _, outcome := consumeStream(t, failover.Stream); outcome.Err != nil {
		t.Fatalf("替代流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("命中 = 甲 %d / 乙 %d，期望 1 / 1", hitsA.Load(), hitsB.Load())
	}
	for _, attempt := range failover.Attempts {
		if attempt.ProviderID == providerA {
			t.Fatalf("被阈值跳过的候选不得留失败留痕: %+v", attempt)
		}
	}

	rejected, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, deps, quotaStreamOptions(clock))
	if err == nil {
		t.Fatal("满额且无替代候选时应返回可重试错误")
	}
	if rejected != nil {
		t.Fatalf("跳过候选不得伪造尝试结果: %+v", rejected)
	}
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("错误应可识别为 *Failure: %v", err)
	}
	if failure.Category != CategoryProviderSaturated || !failure.Internal {
		t.Fatalf("满额归因不对: %+v", failure)
	}
	if !strings.Contains(failure.Message, resetAt.UTC().Format(time.RFC3339)) || !strings.Contains(failure.Message, "可重试") {
		t.Fatalf("缺少安全重置提示: %q", failure.Message)
	}
	if strings.Contains(failure.Message, "sk-quota") || strings.Contains(failure.Message, serverA.URL) || strings.Contains(failure.Message, "x-codex") {
		t.Fatalf("错误文案泄漏了敏感或原始值: %q", failure.Message)
	}
	if hitsA.Load() != 1 {
		t.Fatalf("满额候选不应拨号，实际累计 %d 次", hitsA.Load())
	}
	if failures.Load() != 0 {
		t.Fatalf("额度跳过不得计入供应商健康度，实际 %d 次", failures.Load())
	}

	clock.Advance(2 * time.Hour)
	recovered, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, deps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("重置后应恢复放行: %v", err)
	}
	if _, outcome := consumeStream(t, recovered.Stream); outcome.Err != nil {
		t.Fatalf("恢复后流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 2 {
		t.Fatalf("恢复后渠道甲命中 = %d，期望 2", hitsA.Load())
	}
}

// TestQuotaSignalEventObservationAndSplitFrames 验证流式正文中的 codex.rate_limits 事件被旁路观察、
// 不吞字节不改门控，且跨读取拆分的帧也能识别并驱动满额跳过与重置恢复。
func TestQuotaSignalEventObservationAndSplitFrames(t *testing.T) {
	const providerID = int64(960060201)
	base := time.Unix(1900000200, 0).UTC()
	resetAt := base.Add(time.Hour)
	weekReset := base.Add(24 * time.Hour)
	clock := newQuotaClock(base)
	eventLine := fmt.Sprintf(
		"data: {\"type\":\"codex.rate_limits\",\"metered_limit_name\":\"codex\",\"rate_limits\":{\"primary\":{\"used_percent\":100,\"window_minutes\":300,\"reset_at\":%d},\"secondary\":{\"used_percent\":12.5,\"window_minutes\":10080,\"reset_at\":%d}}}\n\n",
		resetAt.Unix(), weekReset.Unix(),
	)
	fullBody := eventLine + strings.Join(responsesStreamChunks(), "")

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		body := []byte(fullBody)
		for len(body) > 0 {
			size := 17
			if size > len(body) {
				size = len(body)
			}
			_, _ = w.Write(body[:size])
			body = body[size:]
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	}))
	t.Cleanup(server.Close)

	var failures atomic.Int32
	deps := Deps{
		Dial:   newTestDial(t),
		Logger: logx.New(io.Discard),
		Facts:  PlanFacts{Client: quotaResponsesRequest()},
		Limits: Limits{RetryDelay: time.Millisecond},
		Now:    clock.Now,
		RecordFailure: func(context.Context, *Failure) {
			failures.Add(1)
		},
	}
	candidate := quotaCandidate(providerID, "事件渠道", server.URL, "sk-quota-event-a")

	first, err := ForwardStream(context.Background(), newTestPctx(t), candidate, deps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("事件流首个请求应成功: %v", err)
	}
	received, outcome := consumeStream(t, first.Stream)
	if outcome.Err != nil {
		t.Fatalf("事件流终态异常: %v", outcome.Err)
	}
	if string(received) != fullBody {
		t.Fatalf("旁路观察改变了门控或字节：\n得到 %q\n期望 %q", string(received), fullBody)
	}

	rejected, err := ForwardStream(context.Background(), newTestPctx(t), candidate, deps, quotaStreamOptions(clock))
	if err == nil {
		t.Fatal("事件报告满额且无候选时应返回可重试错误")
	}
	if rejected != nil {
		t.Fatalf("事件满额跳过不得伪造结果: %+v", rejected)
	}
	var failure *Failure
	if !errors.As(err, &failure) || failure.Category != CategoryProviderSaturated || !failure.Internal {
		t.Fatalf("事件满额归因不对: %v", err)
	}
	if !strings.Contains(failure.Message, resetAt.UTC().Format(time.RFC3339)) || !strings.Contains(failure.Message, "可重试") {
		t.Fatalf("事件满额缺少安全重置提示: %q", failure.Message)
	}
	if hits.Load() != 1 || failures.Load() != 0 {
		t.Fatalf("命中/健康失败 = %d/%d，期望 1/0", hits.Load(), failures.Load())
	}

	clock.Advance(2 * time.Hour)
	second, err := ForwardStream(context.Background(), newTestPctx(t), candidate, deps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("事件重置过期后应恢复放行: %v", err)
	}
	if _, outcome := consumeStream(t, second.Stream); outcome.Err != nil {
		t.Fatalf("恢复后流终态异常: %v", outcome.Err)
	}
	if hits.Load() != 2 {
		t.Fatalf("恢复后命中 = %d，期望 2", hits.Load())
	}

	// 逐字节读取强制把同一行事件拆跨多次 Read：旁路观察仍应识别且原样交付每个字节。
	state := newQuotaState()
	key := quotaScopeKey{providerID: providerID + 1, providerType: convert.ProviderCodex}
	splitClock := newQuotaClock(base)
	tap := newQuotaTapBody(io.NopCloser(&quotaOneByteReader{data: []byte(eventLine)}), state, key, splitClock.Now)
	got, err := io.ReadAll(tap)
	if err != nil {
		t.Fatalf("拆分读取失败: %v", err)
	}
	if string(got) != eventLine {
		t.Fatalf("拆分读取交付字节被改动: %q", string(got))
	}
	if _, reason, gotReset, resetKnown := state.admit(key, base, splitClock.Now); reason != quotaRejectFull || !resetKnown || !gotReset.Equal(resetAt) {
		t.Fatalf("拆分事件未识别: reason=%q reset=%v known=%v", reason, gotReset, resetKnown)
	}
}

type quotaOneByteReader struct {
	data   []byte
	offset int
}

func (r *quotaOneByteReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.offset >= len(r.data) {
		return 0, io.EOF
	}
	p[0] = r.data[r.offset]
	r.offset++
	return 1, nil
}

// TestQuotaSignalNearCapSingleFlightAndRelease 验证临界额度（>=95%）下同账号至多一个在途：
// 并发第二路换到替代候选，无替代时返回可重试错误；提前关闭与正常结束都正确释放名额。
func TestQuotaSignalNearCapSingleFlightAndRelease(t *testing.T) {
	const (
		providerA = int64(960060301)
		providerB = int64(960060302)
	)
	base := time.Unix(1900000400, 0).UTC()
	resetAt := base.Add(time.Hour)
	clock := newQuotaClock(base)

	const (
		modeSeed int32 = iota
		modeBlocking
		modeNormal
	)
	var mode atomic.Int32
	entered := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	releaseBlocking := func() { releaseOnce.Do(func() { close(releaseCh) }) }
	t.Cleanup(releaseBlocking)

	var hitsA atomic.Int32
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.Header().Set("x-codex-primary-used-percent", "96")
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.Header().Set("x-codex-primary-reset-at", strconv.FormatInt(resetAt.Unix(), 10))
		w.WriteHeader(http.StatusOK)
		switch mode.Load() {
		case modeBlocking:
			chunks := responsesStreamChunks()
			writeQuotaSSE(w, chunks[:2])
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-releaseCh:
			case <-r.Context().Done():
			}
		default:
			writeQuotaSSE(w, responsesStreamChunks())
		}
	}))
	t.Cleanup(serverA.Close)
	var hitsB atomic.Int32
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsB.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeQuotaSSE(w, responsesStreamChunks())
	}))
	t.Cleanup(serverB.Close)

	var failures atomic.Int32
	candidateA := quotaCandidate(providerA, "临界甲", serverA.URL, "sk-quota-near-a")
	candidateB := quotaCandidate(providerB, "替代乙", serverB.URL, "sk-quota-near-b")
	deps := Deps{
		Dial:   newTestDial(t),
		Logger: logx.New(io.Discard),
		Facts:  PlanFacts{Client: quotaResponsesRequest()},
		Limits: Limits{RetryDelay: time.Millisecond},
		Now:    clock.Now,
		RecordFailure: func(context.Context, *Failure) {
			failures.Add(1)
		},
	}

	mode.Store(modeSeed)
	seed, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, deps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("临界种子请求应成功: %v", err)
	}
	if _, outcome := consumeStream(t, seed.Stream); outcome.Err != nil {
		t.Fatalf("种子流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 1 {
		t.Fatalf("种子命中 = %d，期望 1", hitsA.Load())
	}

	mode.Store(modeBlocking)
	inFlight, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, deps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("临界首路应被放行并提交: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("临界首路未进入上游阻塞态")
	}

	depsWithSelect := deps
	depsWithSelect.Select = func(_ context.Context, excludeIDs []int64) (*Candidate, error) {
		if len(excludeIDs) != 1 || excludeIDs[0] != providerA {
			t.Fatalf("排除列表 = %v，期望只含临界候选", excludeIDs)
		}
		return candidateB, nil
	}
	alternative, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, depsWithSelect, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("临界并发第二路应换到替代候选: %v", err)
	}
	if alternative.Provider.ID != providerB {
		t.Fatalf("第二路渠道 = %d，期望 %d", alternative.Provider.ID, providerB)
	}
	if _, outcome := consumeStream(t, alternative.Stream); outcome.Err != nil {
		t.Fatalf("替代流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 2 || hitsB.Load() != 1 {
		t.Fatalf("命中 = 甲 %d / 乙 %d，期望 2 / 1", hitsA.Load(), hitsB.Load())
	}
	for _, attempt := range alternative.Attempts {
		if attempt.ProviderID == providerA {
			t.Fatalf("临界占用的候选不得留失败留痕: %+v", attempt)
		}
	}

	busy, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, deps, quotaStreamOptions(clock))
	if err == nil {
		t.Fatal("临界在途且无替代候选时应返回可重试错误")
	}
	if busy != nil {
		t.Fatalf("临界占用跳过不得伪造结果: %+v", busy)
	}
	var busyFailure *Failure
	if !errors.As(err, &busyFailure) || busyFailure.Category != CategoryProviderSaturated || !busyFailure.Internal {
		t.Fatalf("临界占用归因不对: %v", err)
	}
	if !strings.Contains(busyFailure.Message, "临近上限") || !strings.Contains(busyFailure.Message, "稍后重试") {
		t.Fatalf("临界占用缺少可重试提示: %q", busyFailure.Message)
	}
	if hitsA.Load() != 2 {
		t.Fatalf("临界占用时不应再拨号，实际累计 %d 次", hitsA.Load())
	}

	_ = inFlight.Stream.Close()
	mode.Store(modeNormal)

	deadline := time.Now().Add(3 * time.Second)
	var afterClose *StreamResult
	for {
		attempt, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, deps, quotaStreamOptions(clock))
		if err == nil {
			afterClose = attempt
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("提前关闭后名额未释放: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, outcome := consumeStream(t, afterClose.Stream); outcome.Err != nil {
		t.Fatalf("提前关闭释放后的流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 3 {
		t.Fatalf("提前关闭释放后命中 = %d，期望 3", hitsA.Load())
	}

	for i := 0; i < 2; i++ {
		result, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, deps, quotaStreamOptions(clock))
		if err != nil {
			t.Fatalf("正常结束未释放名额（第 %d 轮）: %v", i+1, err)
		}
		if _, outcome := consumeStream(t, result.Stream); outcome.Err != nil {
			t.Fatalf("正常释放轮次流终态异常: %v", outcome.Err)
		}
	}
	if hitsA.Load() != 5 {
		t.Fatalf("正常结束释放后命中 = %d，期望 5", hitsA.Load())
	}
	if failures.Load() != 0 {
		t.Fatalf("额度受限不得计入供应商健康度，实际 %d 次", failures.Load())
	}
}

// TestQuotaSignalValidationAndIsolation 验证仅接受合法有限数与明确窗口、普通 429/错误文案不推断、
// 非 Codex 忽略信号，以及按 provider/凭据/目标服务/额度窗口隔离。
func TestQuotaSignalValidationAndIsolation(t *testing.T) {
	now := time.Unix(1900000600, 0).UTC()
	futureReset := now.Add(time.Hour)
	validReset := strconv.FormatInt(futureReset.Unix(), 10)

	invalidHeaders := []struct {
		name   string
		values map[string]string
	}{
		{"NaN", map[string]string{"x-codex-primary-used-percent": "NaN", "x-codex-primary-window-minutes": "300"}},
		{"Inf", map[string]string{"x-codex-primary-used-percent": "+Inf", "x-codex-primary-window-minutes": "300"}},
		{"negative", map[string]string{"x-codex-primary-used-percent": "-1", "x-codex-primary-window-minutes": "300"}},
		{"over100", map[string]string{"x-codex-primary-used-percent": "100.5", "x-codex-primary-window-minutes": "300"}},
		{"not-number", map[string]string{"x-codex-primary-used-percent": "90%", "x-codex-primary-window-minutes": "300"}},
		{"missing-window", map[string]string{"x-codex-primary-used-percent": "90"}},
		{"zero-window", map[string]string{"x-codex-primary-used-percent": "90", "x-codex-primary-window-minutes": "0"}},
		{"past-reset", map[string]string{
			"x-codex-primary-used-percent":   "90",
			"x-codex-primary-window-minutes": "300",
			"x-codex-primary-reset-at":       strconv.FormatInt(now.Add(-time.Minute).Unix(), 10),
		}},
		{"foreign-limit", map[string]string{
			"x-codex-primary-used-percent":   "100",
			"x-codex-primary-window-minutes": "300",
			"x-codex-primary-reset-at":       validReset,
			"x-codex-active-limit":           "imagegen",
		}},
	}
	for _, tc := range invalidHeaders {
		header := http.Header{}
		for key, value := range tc.values {
			header.Set(key, value)
		}
		if windows := parseQuotaHeaderWindows(header, now); len(windows) != 0 {
			t.Fatalf("%s 应被忽略，实际 %+v", tc.name, windows)
		}
	}

	validHeader := http.Header{}
	validHeader.Set("x-codex-primary-used-percent", "100")
	validHeader.Set("x-codex-primary-window-minutes", "300")
	validHeader.Set("x-codex-primary-reset-at", validReset)
	windows := parseQuotaHeaderWindows(validHeader, now)
	if len(windows) != 1 || windows[0].spanMinutes != 300 || windows[0].usedPercent != 100 || !windows[0].resetsAt.Equal(futureReset) {
		t.Fatalf("合法响应头解析不对: %+v", windows)
	}

	invalidEvents := []string{
		`not-json`,
		`{"type":"other","rate_limits":{"primary":{"used_percent":100,"window_minutes":300}}}`,
		`{"type":"codex.rate_limits","metered_limit_name":"other","rate_limits":{"primary":{"used_percent":100,"window_minutes":300}}}`,
		fmt.Sprintf(`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":100.1,"window_minutes":300,"reset_at":%d}}}`, futureReset.Unix()),
		fmt.Sprintf(`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":100,"window_minutes":0,"reset_at":%d}}}`, futureReset.Unix()),
		fmt.Sprintf(`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":100,"window_minutes":300,"reset_at":%d}}}`, now.Add(-time.Minute).Unix()),
	}
	for _, event := range invalidEvents {
		if got := parseQuotaEventWindows([]byte(event), now); len(got) != 0 {
			t.Fatalf("无效事件应被忽略 %q，实际 %+v", event, got)
		}
	}
	validEvent := fmt.Sprintf(`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":100,"window_minutes":300,"reset_at":%d},"secondary":{"used_percent":10,"window_minutes":10080,"reset_after_seconds":60}}}`, futureReset.Unix())
	eventWindows := parseQuotaEventWindows([]byte(validEvent), now)
	if len(eventWindows) != 2 || eventWindows[0].spanMinutes != 300 || !eventWindows[0].resetsAt.Equal(futureReset) ||
		eventWindows[1].spanMinutes != 10080 || !eventWindows[1].resetsAt.Equal(now.Add(60*time.Second)) {
		t.Fatalf("合法事件解析不对: %+v", eventWindows)
	}

	// 普通 429 与错误字符串即便提到额度也不得被猜成额度信号。
	var hits429 atomic.Int32
	server429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits429.Add(1)
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"quota exceeded; x-codex-primary-used-percent: 100; reset_at: 9999999999"}}`))
	}))
	t.Cleanup(server429.Close)
	clock := newQuotaClock(now)
	deps := Deps{
		Dial:   newTestDial(t),
		Logger: logx.New(io.Discard),
		Facts:  PlanFacts{Client: responsesClient(`{"model":"gpt-5","input":"ping"}`)},
		Limits: Limits{RetryDelay: time.Millisecond},
		Now:    clock.Now,
	}
	candidate429 := quotaCandidate(961060401, "429渠道", server429.URL, "sk-quota-429")
	for i := 0; i < 2; i++ {
		if _, err := Forward(context.Background(), newTestPctx(t), candidate429, deps); err == nil {
			t.Fatal("429 应失败")
		}
	}
	if hits429.Load() != 2 {
		t.Fatalf("普通 429 不得被当成额度跳过，实际命中 %d 次", hits429.Load())
	}

	// 非 Codex 供应商带 x-codex 头也不得进入额度状态。
	var claudeHits atomic.Int32
	serverClaude := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		claudeHits.Add(1)
		w.Header().Set("content-type", "application/json")
		w.Header().Set("x-codex-primary-used-percent", "100")
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.Header().Set("x-codex-primary-reset-at", validReset)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_1","content":[{"type":"text","text":"pong"}]}`))
	}))
	t.Cleanup(serverClaude.Close)
	claudeDeps := Deps{
		Dial:   newTestDial(t),
		Logger: logx.New(io.Discard),
		Facts:  newTestFacts(),
		Limits: Limits{RetryDelay: time.Millisecond},
		Now:    clock.Now,
	}
	claudeCandidate := newTestCandidate(961060402, "Claude渠道", serverClaude.URL, 1)
	for i := 0; i < 2; i++ {
		if _, err := Forward(context.Background(), newTestPctx(t), claudeCandidate, claudeDeps); err != nil {
			t.Fatalf("非 Codex 请求应正常放行: %v", err)
		}
	}
	if claudeHits.Load() != 2 {
		t.Fatalf("非 Codex 不应受额度信号影响，实际命中 %d 次", claudeHits.Load())
	}

	// 作用域隔离：provider / 凭据 / 目标服务任一不同都不共享满额状态。
	const providerA = int64(961060410)
	var accountAHits atomic.Int32
	serverA := httptest.NewServer(quotaSSEHandler(futureReset, "100", &accountAHits))
	t.Cleanup(serverA.Close)
	serverOtherService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeQuotaSSE(w, responsesStreamChunks())
	}))
	t.Cleanup(serverOtherService.Close)
	streamDeps := Deps{
		Dial:   newTestDial(t),
		Logger: logx.New(io.Discard),
		Facts:  PlanFacts{Client: quotaResponsesRequest()},
		Limits: Limits{RetryDelay: time.Millisecond},
		Now:    clock.Now,
	}
	candidateA := quotaCandidate(providerA, "隔离甲", serverA.URL, "sk-quota-iso-a")
	seeded, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, streamDeps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("隔离种子请求应成功: %v", err)
	}
	if _, outcome := consumeStream(t, seeded.Stream); outcome.Err != nil {
		t.Fatalf("隔离种子流终态异常: %v", outcome.Err)
	}
	if accountAHits.Load() != 1 {
		t.Fatalf("隔离种子命中 = %d，期望 1", accountAHits.Load())
	}

	otherCredential := quotaCandidate(providerA, "隔离甲", serverA.URL, "sk-quota-iso-b")
	otherService := quotaCandidate(providerA, "隔离甲", serverOtherService.URL, "sk-quota-iso-a")
	otherProvider := quotaCandidate(providerA+1, "隔离乙", serverA.URL, "sk-quota-iso-a")
	for name, candidate := range map[string]*Candidate{
		"凭据隔离":       otherCredential,
		"目标服务隔离":     otherService,
		"provider隔离": otherProvider,
	} {
		result, err := ForwardStream(context.Background(), newTestPctx(t), candidate, streamDeps, quotaStreamOptions(clock))
		if err != nil {
			t.Fatalf("%s 应独立放行: %v", name, err)
		}
		if _, outcome := consumeStream(t, result.Stream); outcome.Err != nil {
			t.Fatalf("%s 流终态异常: %v", name, outcome.Err)
		}
	}
	if accountAHits.Load() != 3 {
		t.Fatalf("隔离维度请求命中 = %d，期望 3", accountAHits.Load())
	}
	if _, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, streamDeps, quotaStreamOptions(clock)); err == nil {
		t.Fatal("原满额账号仍应被跳过")
	}

	// 额度域按窗口时长隔离：同账号更新同窗口只替换该窗口，不影响另一窗口。
	state := newQuotaState()
	clusterKey := quotaScopeKey{providerID: 961060499, providerType: convert.ProviderCodex}
	state.observe(clusterKey, []quotaWindow{
		newQuotaWindow(now, 300, 100, futureReset),
		newQuotaWindow(now, 10080, 10, now.Add(24*time.Hour)),
	}, now)
	if _, reason, _, _ := state.admit(clusterKey, now, clock.Now); reason != quotaRejectFull {
		t.Fatalf("300 分钟窗口满额应拒绝，实际 %q", reason)
	}
	state.observe(clusterKey, []quotaWindow{newQuotaWindow(now, 300, 10, futureReset)}, now)
	ticket, reason, _, _ := state.admit(clusterKey, now, clock.Now)
	if reason != "" || ticket == nil {
		t.Fatalf("仅更新 300 分钟窗口后应恢复放行，实际 reason=%q", reason)
	}
	ticket.release()
}

// TestQuotaSignalLimitFlagsAndStaleFullRevalidate 验证：上游显式 allowed/limit_reached 优先于百分比；
// 满额读数超过复核时长未刷新时降级为单探针，新读数到达后恢复。
func TestQuotaSignalLimitFlagsAndStaleFullRevalidate(t *testing.T) {
	now := time.Unix(1900000750, 0).UTC()
	futureReset := now.Add(24 * time.Hour)
	state := newQuotaState()
	key := quotaScopeKey{providerID: 961060450, providerType: convert.ProviderCodex}

	clearEvent := fmt.Sprintf(
		`{"type":"codex.rate_limits","rate_limits":{"allowed":true,"limit_reached":false,"primary":{"used_percent":100,"window_minutes":10080,"reset_at":%d}}}`,
		futureReset.Unix(),
	)
	clearWindows := parseQuotaEventWindows([]byte(clearEvent), now)
	if len(clearWindows) != 1 || clearWindows[0].exhausted() || !clearWindows[0].explicitlyClear() {
		t.Fatalf("明确未触限的事件解析不对: %+v", clearWindows)
	}
	state.observe(key, clearWindows, now)
	ticket, reason, _, _ := state.admit(key, now, func() time.Time { return now })
	if reason != "" || ticket == nil {
		t.Fatalf("明确未触限时不应拒绝，实际 reason=%q", reason)
	}
	ticket.release()

	reachedEvent := fmt.Sprintf(
		`{"type":"codex.rate_limits","rate_limits":{"allowed":true,"limit_reached":true,"primary":{"used_percent":10,"window_minutes":300,"reset_at":%d}}}`,
		futureReset.Unix(),
	)
	if windows := parseQuotaEventWindows([]byte(reachedEvent), now); len(windows) != 1 || !windows[0].exhausted() {
		t.Fatalf("limit_reached=true 应判满额: %+v", windows)
	}

	fullEvent := fmt.Sprintf(
		`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":100,"window_minutes":10080,"reset_at":%d}}}`,
		futureReset.Unix(),
	)
	state.observe(key, parseQuotaEventWindows([]byte(fullEvent), now), now)
	if _, reject, _, _ := state.admit(key, now, func() time.Time { return now }); reject != quotaRejectFull {
		t.Fatalf("新鲜满额观测应判 full，实际 %q", reject)
	}

	later := now.Add(quotaFullRevalidateTTL + time.Second)
	probe, reason, _, _ := state.admit(key, later, func() time.Time { return later })
	if reason != "" || probe == nil {
		t.Fatalf("满额读数过期后应放行单探针，实际 reason=%q", reason)
	}
	if _, reason, _, _ := state.admit(key, later, func() time.Time { return later }); reason != quotaRejectNearBusy {
		t.Fatalf("探针在途时应限制并发，实际 %q", reason)
	}
	probe.release()

	recoveredEvent := fmt.Sprintf(
		`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":1,"window_minutes":10080,"reset_at":%d}}}`,
		futureReset.Unix(),
	)
	state.observe(key, parseQuotaEventWindows([]byte(recoveredEvent), later), later)
	recovered, reason, _, _ := state.admit(key, later, func() time.Time { return later })
	if reason != "" || recovered == nil {
		t.Fatalf("新读数后应恢复放行，实际 reason=%q", reason)
	}
	recovered.release()
}

// TestQuotaSignalHedgeSkipsFullAndFailsWithoutCandidate 验证竞速路径同样在拨号前跳过满额候选、
// 换路成功，且无候选时交回可重试归因而不计健康度。
func TestQuotaSignalHedgeSkipsFullAndFailsWithoutCandidate(t *testing.T) {
	const (
		providerA = int64(961060501)
		providerB = int64(961060502)
	)
	base := time.Unix(1900000800, 0).UTC()
	resetAt := base.Add(time.Hour)
	clock := newQuotaClock(base)
	var hitsA atomic.Int32
	serverA := httptest.NewServer(quotaSSEHandler(resetAt, "100", &hitsA))
	t.Cleanup(serverA.Close)
	var hitsB atomic.Int32
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsB.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeQuotaSSE(w, responsesStreamChunks())
	}))
	t.Cleanup(serverB.Close)

	candidateA := quotaCandidate(providerA, "竞速甲", serverA.URL, "sk-quota-hedge-a")
	seedDeps := Deps{
		Dial:   newTestDial(t),
		Logger: logx.New(io.Discard),
		Facts:  PlanFacts{Client: quotaResponsesRequest()},
		Limits: Limits{RetryDelay: time.Millisecond},
		Now:    clock.Now,
	}
	seed, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, seedDeps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("竞速种子请求应成功: %v", err)
	}
	if _, outcome := consumeStream(t, seed.Stream); outcome.Err != nil {
		t.Fatalf("竞速种子流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 1 {
		t.Fatalf("竞速种子命中 = %d，期望 1", hitsA.Load())
	}

	newHarness := func() *hedgeHarness {
		harness := newHedgeHarness(t)
		harness.deps.Dial = newTestDial(t)
		harness.deps.Logger = logx.New(io.Discard)
		harness.deps.Facts = PlanFacts{Client: quotaResponsesRequest()}
		harness.deps.Limits = Limits{RetryDelay: time.Millisecond}
		harness.deps.Now = clock.Now
		harness.options.Format = convert.FormatResponse
		harness.options.Now = clock.Now
		harness.options.ChunkBytes = 32
		harness.cfg.Now = clock.Now
		return harness
	}

	harness := newHarness()
	var failures atomic.Int32
	harness.deps.RecordFailure = func(context.Context, *Failure) { failures.Add(1) }
	alt := quotaCandidate(providerB, "竞速乙", serverB.URL, "sk-quota-hedge-b")
	harness.setSelect([]*Candidate{alt})
	result, err := ForwardStreamHedge(context.Background(), harness.pc, candidateA, harness.deps, harness.options, harness.cfg)
	if err != nil {
		t.Fatalf("竞速应换到替代候选: %v", err)
	}
	if result == nil || result.Provider.ID != providerB {
		t.Fatalf("竞速胜者 = %+v，期望 %d", result, providerB)
	}
	if _, outcome := consumeStream(t, result.Stream); outcome.Err != nil {
		t.Fatalf("竞速替代流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("命中 = 甲 %d / 乙 %d，期望 1 / 1", hitsA.Load(), hitsB.Load())
	}
	for _, attempt := range result.Attempts {
		if attempt.ProviderID == providerA {
			t.Fatalf("满额候选不得留失败留痕: %+v", attempt)
		}
	}
	if failures.Load() != 0 {
		t.Fatalf("竞速额度跳过不得计健康度失败，实际 %d 次", failures.Load())
	}

	exhaustedHarness := newHarness()
	exhaustedHarness.deps.RecordFailure = func(context.Context, *Failure) { failures.Add(1) }
	exhausted, err := ForwardStreamHedge(context.Background(), exhaustedHarness.pc, candidateA, exhaustedHarness.deps, exhaustedHarness.options, exhaustedHarness.cfg)
	if err == nil || exhausted != nil {
		t.Fatalf("无替代候选应返回错误且不伪造结果: result=%+v err=%v", exhausted, err)
	}
	var failure *Failure
	if !errors.As(err, &failure) || failure.Category != CategoryProviderSaturated || !failure.Internal {
		t.Fatalf("竞速耗尽归因不对: %v", err)
	}
	if !strings.Contains(failure.Message, "可重试") || !strings.Contains(failure.Message, resetAt.UTC().Format(time.RFC3339)) {
		t.Fatalf("竞速耗尽缺少安全重置提示: %q", failure.Message)
	}
	if hitsA.Load() != 1 || failures.Load() != 0 {
		t.Fatalf("竞速耗尽命中/健康失败 = %d/%d，期望 1/0", hitsA.Load(), failures.Load())
	}
}

// TestQuotaSignalHedgeLoserReleasesNearCapSlot 验证临界竞速中败者被取消后会归还同账号在途名额。
func TestQuotaSignalHedgeLoserReleasesNearCapSlot(t *testing.T) {
	const (
		providerA = int64(961060601)
		providerB = int64(961060602)
	)
	base := time.Unix(1900001000, 0).UTC()
	resetAt := base.Add(time.Hour)
	clock := newQuotaClock(base)

	const (
		modeSeed int32 = iota
		modeBlocking
		modeNormal
	)
	var mode atomic.Int32
	entered := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseCh) }) })

	var hitsA atomic.Int32
	serverA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.Header().Set("x-codex-primary-used-percent", "96")
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.Header().Set("x-codex-primary-reset-at", strconv.FormatInt(resetAt.Unix(), 10))
		w.WriteHeader(http.StatusOK)
		if mode.Load() == modeBlocking {
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-releaseCh:
			case <-r.Context().Done():
			}
			return
		}
		writeQuotaSSE(w, responsesStreamChunks())
	}))
	t.Cleanup(serverA.Close)
	var hitsB atomic.Int32
	serverB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitsB.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		writeQuotaSSE(w, responsesStreamChunks())
	}))
	t.Cleanup(serverB.Close)

	var failures atomic.Int32
	candidateA := quotaCandidate(providerA, "竞速临界甲", serverA.URL, "sk-quota-hloser-a")
	alt := quotaCandidate(providerB, "竞速替代乙", serverB.URL, "sk-quota-hloser-b")

	mode.Store(modeSeed)
	seedDeps := Deps{
		Dial:   newTestDial(t),
		Logger: logx.New(io.Discard),
		Facts:  PlanFacts{Client: quotaResponsesRequest()},
		Limits: Limits{RetryDelay: time.Millisecond},
		Now:    clock.Now,
	}
	seed, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, seedDeps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("竞速临界种子应成功: %v", err)
	}
	if _, outcome := consumeStream(t, seed.Stream); outcome.Err != nil {
		t.Fatalf("竞速临界种子流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 1 {
		t.Fatalf("种子命中 = %d，期望 1", hitsA.Load())
	}

	mode.Store(modeBlocking)
	candidateA.Provider.FirstByteTimeoutStreamingMS = 1
	harness := newHedgeHarness(t)
	harness.deps.Dial = newTestDial(t)
	harness.deps.Logger = logx.New(io.Discard)
	harness.deps.Facts = PlanFacts{Client: quotaResponsesRequest()}
	harness.deps.Limits = Limits{RetryDelay: time.Millisecond}
	harness.deps.Now = clock.Now
	harness.deps.RecordFailure = func(context.Context, *Failure) { failures.Add(1) }
	harness.options.Format = convert.FormatResponse
	harness.options.Now = clock.Now
	harness.options.ChunkBytes = 32
	harness.cfg.Now = clock.Now
	harness.setSelect([]*Candidate{alt})

	type hedgeOutcome struct {
		result *StreamResult
		err    error
	}
	outCh := make(chan hedgeOutcome, 1)
	go func() {
		result, err := ForwardStreamHedge(context.Background(), harness.pc, candidateA, harness.deps, harness.options, harness.cfg)
		outCh <- hedgeOutcome{result, err}
	}()

	var timer *manualTimer
	select {
	case timer = <-harness.timerCh:
	case <-time.After(2 * time.Second):
		t.Fatal("竞速阈值计时器未装配")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("竞速临界首路未进入上游阻塞态")
	}
	timer.fire()
	select {
	case <-harness.selectCalls:
	case <-time.After(2 * time.Second):
		t.Fatal("竞速未触发备选选路")
	}
	var out hedgeOutcome
	select {
	case out = <-outCh:
	case <-time.After(3 * time.Second):
		t.Fatal("竞速未在时限内裁决")
	}
	if out.err != nil {
		t.Fatalf("竞速应成功: %v", out.err)
	}
	if out.result == nil || out.result.Provider.ID != providerB {
		t.Fatalf("竞速胜者 = %+v，期望 %d", out.result, providerB)
	}
	if _, outcome := consumeStream(t, out.result.Stream); outcome.Err != nil {
		t.Fatalf("竞速胜者流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 2 || hitsB.Load() != 1 {
		t.Fatalf("命中 = 甲 %d / 乙 %d，期望 2 / 1", hitsA.Load(), hitsB.Load())
	}

	mode.Store(modeNormal)
	deadline := time.Now().Add(3 * time.Second)
	var afterLoser *StreamResult
	for {
		attempt, err := ForwardStream(context.Background(), newTestPctx(t), candidateA, seedDeps, quotaStreamOptions(clock))
		if err == nil {
			afterLoser = attempt
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("竞速败者取消后未释放临界名额: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, outcome := consumeStream(t, afterLoser.Stream); outcome.Err != nil {
		t.Fatalf("败者释放后流终态异常: %v", outcome.Err)
	}
	if hitsA.Load() != 3 {
		t.Fatalf("败者释放后命中 = %d，期望 3", hitsA.Load())
	}
	if failures.Load() != 0 {
		t.Fatalf("额度受限不得计入供应商健康度，实际 %d 次", failures.Load())
	}
}

// TestQuotaSignalWebSocketEventAndHTTPFallback 验证 WS 成功路径经 SSE 合成正文观察 codex.rate_limits，
// 以及 WS 握手失败回落 HTTP 时从真实响应头学习额度。
func TestQuotaSignalWebSocketEventAndHTTPFallback(t *testing.T) {
	const (
		providerWS       = int64(961060701)
		providerFallback = int64(961060702)
	)
	base := time.Unix(1900001200, 0).UTC()
	resetAt := base.Add(time.Hour)
	clock := newQuotaClock(base)

	var wsHits atomic.Int32
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wsHits.Add(1)
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		frames := []string{
			fmt.Sprintf(`{"type":"codex.rate_limits","rate_limits":{"primary":{"used_percent":100,"window_minutes":300,"reset_at":%d}}}`, resetAt.Unix()),
			`{"type":"response.created","response":{"id":"resp_1"}}`,
			`{"type":"response.output_text.delta","delta":"pong"}`,
			`{"type":"response.completed","response":{"usage":{"input_tokens":3,"output_tokens":1}}}`,
		}
		for _, frame := range frames {
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(frame)); err != nil {
				return
			}
		}
		time.Sleep(100 * time.Millisecond)
	}))
	t.Cleanup(wsServer.Close)

	wsDeps := wsTestDeps(func(context.Context, *pctx.Context, Provider) bool { return true })
	wsDeps.Dial = newTestDial(t)
	wsDeps.Logger = logx.New(io.Discard)
	wsDeps.Facts = PlanFacts{Client: quotaResponsesRequest()}
	wsDeps.Limits = Limits{RetryDelay: time.Millisecond}
	wsDeps.Now = clock.Now
	var failures atomic.Int32
	wsDeps.RecordFailure = func(context.Context, *Failure) { failures.Add(1) }

	wsCandidate := quotaCandidate(providerWS, "WS渠道", wsServer.URL, "sk-quota-ws-a")
	first, err := ForwardStream(context.Background(), wsTestContext(t, "websocket"), wsCandidate, wsDeps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("WS 路径应走成并成功: %v", err)
	}
	received, outcome := consumeStream(t, first.Stream)
	if outcome.Err != nil {
		t.Fatalf("WS 流终态异常: %v", outcome.Err)
	}
	if !strings.Contains(string(received), `"codex.rate_limits"`) || !strings.Contains(string(received), `"pong"`) {
		t.Fatalf("WS 合成正文异常: %q", string(received))
	}
	if wsHits.Load() != 1 {
		t.Fatalf("WS 命中 = %d，期望 1", wsHits.Load())
	}

	wsRejected, err := ForwardStream(context.Background(), wsTestContext(t, "websocket"), wsCandidate, wsDeps, quotaStreamOptions(clock))
	if err == nil || wsRejected != nil {
		t.Fatalf("WS 事件满额后应跳过且不伪造结果: result=%+v err=%v", wsRejected, err)
	}
	var wsFailure *Failure
	if !errors.As(err, &wsFailure) || wsFailure.Category != CategoryProviderSaturated || !wsFailure.Internal {
		t.Fatalf("WS 满额归因不对: %v", err)
	}
	if !strings.Contains(wsFailure.Message, resetAt.UTC().Format(time.RFC3339)) {
		t.Fatalf("WS 满额缺少重置提示: %q", wsFailure.Message)
	}
	if wsHits.Load() != 1 {
		t.Fatalf("WS 满额后不应再握手，实际累计 %d 次", wsHits.Load())
	}

	var fallbackWSHits, fallbackHTTPHits atomic.Int32
	fallbackServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			fallbackWSHits.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fallbackHTTPHits.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.Header().Set("x-codex-primary-used-percent", "100")
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.Header().Set("x-codex-primary-reset-at", strconv.FormatInt(resetAt.Unix(), 10))
		w.WriteHeader(http.StatusOK)
		writeQuotaSSE(w, responsesStreamChunks())
	}))
	t.Cleanup(fallbackServer.Close)

	fallbackCandidate := quotaCandidate(providerFallback, "回落渠道", fallbackServer.URL, "sk-quota-ws-b")
	fallback, err := ForwardStream(context.Background(), wsTestContext(t, "websocket"), fallbackCandidate, wsDeps, quotaStreamOptions(clock))
	if err != nil {
		t.Fatalf("WS 握手失败应回落 HTTP 并成功: %v", err)
	}
	if _, outcome := consumeStream(t, fallback.Stream); outcome.Err != nil {
		t.Fatalf("回落 HTTP 流终态异常: %v", outcome.Err)
	}
	if fallbackWSHits.Load() != 1 || fallbackHTTPHits.Load() != 1 {
		t.Fatalf("回落命中 = WS %d / HTTP %d，期望 1 / 1", fallbackWSHits.Load(), fallbackHTTPHits.Load())
	}

	fallbackRejected, err := ForwardStream(context.Background(), wsTestContext(t, "websocket"), fallbackCandidate, wsDeps, quotaStreamOptions(clock))
	if err == nil || fallbackRejected != nil {
		t.Fatalf("回落 HTTP 学到满额后应跳过且不伪造结果: result=%+v err=%v", fallbackRejected, err)
	}
	var fallbackFailure *Failure
	if !errors.As(err, &fallbackFailure) || fallbackFailure.Category != CategoryProviderSaturated || !fallbackFailure.Internal {
		t.Fatalf("回落满额归因不对: %v", err)
	}
	if fallbackWSHits.Load() != 1 || fallbackHTTPHits.Load() != 1 {
		t.Fatalf("回落满额后不应再拨号，实际 WS %d / HTTP %d", fallbackWSHits.Load(), fallbackHTTPHits.Load())
	}
	if failures.Load() != 0 {
		t.Fatalf("额度受限不得计入供应商健康度，实际 %d 次", failures.Load())
	}
}
