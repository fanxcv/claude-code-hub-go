package forward

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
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
		w.Header().Set("x-codex-active-limit", "codex")
		w.Header().Set("x-codex-primary-used-percent", usedPercent)
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.Header().Set("x-codex-primary-reset-at", strconv.FormatInt(resetAt.Unix(), 10))
		w.WriteHeader(http.StatusOK)
		for _, chunk := range responsesStreamChunks() {
			_, _ = w.Write([]byte(chunk))
		}
	})
}

// TestQuotaObservationNeverBlocks 验证上游上报 100% 额度信号时请求仍照常打到上游，
// 不跳过候选、不限制并发、不计健康度失败。
func TestQuotaObservationNeverBlocks(t *testing.T) {
	const providerA = int64(960060301)
	base := time.Unix(1900001000, 0).UTC()
	resetAt := base.Add(time.Hour)
	clock := newQuotaClock(base)

	var hits atomic.Int32
	server := httptest.NewServer(quotaSSEHandler(resetAt, "100", &hits))
	t.Cleanup(server.Close)

	candidate := quotaCandidate(providerA, "观察甲", server.URL, "sk-quota-observe-a")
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
		Select: func(_ context.Context, excludeIDs []int64) (*Candidate, error) {
			t.Errorf("额度信号不应触发候选跳过，excludeIDs=%v", excludeIDs)
			return nil, errors.New("unexpected quota skip")
		},
	}
	for i := 0; i < 2; i++ {
		result, err := ForwardStream(context.Background(), newTestPctx(t), candidate, deps, quotaStreamOptions(clock))
		if err != nil {
			t.Fatalf("第 %d 个请求不应被额度信号拦截: %v", i+1, err)
		}
		if _, outcome := consumeStream(t, result.Stream); outcome.Err != nil {
			t.Fatalf("第 %d 个流终态异常: %v", i+1, outcome.Err)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("上游命中 = %d，期望 2", hits.Load())
	}
	if failures.Load() != 0 {
		t.Fatalf("额度观察不得计入健康度失败，实际 %d 次", failures.Load())
	}
}

func TestQuotaObservationParsingValidation(t *testing.T) {
	now := time.Unix(1900002000, 0).UTC()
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
	validEvent := fmt.Sprintf(
		`{"type":"codex.rate_limits","rate_limits":{"allowed":true,"limit_reached":false,"primary":{"used_percent":95,"window_minutes":10080,"reset_at":%d},"secondary":{"used_percent":10,"window_minutes":300,"reset_after_seconds":60}}}`,
		futureReset.Unix(),
	)
	eventWindows := parseQuotaEventWindows([]byte(validEvent), now)
	if len(eventWindows) != 2 || eventWindows[0].spanMinutes != 10080 || !eventWindows[0].resetsAt.Equal(futureReset) ||
		eventWindows[1].spanMinutes != 300 || !eventWindows[1].resetsAt.Equal(now.Add(60*time.Second)) {
		t.Fatalf("合法事件解析不对: %+v", eventWindows)
	}
	if eventWindows[0].allowed == nil || !*eventWindows[0].allowed || eventWindows[0].limitReached == nil || *eventWindows[0].limitReached {
		t.Fatalf("限流字段解析不对: %+v", eventWindows[0])
	}
}

type quotaChunkReader struct {
	chunks [][]byte
	index  int
}

func (r *quotaChunkReader) Read(p []byte) (int, error) {
	if r.index >= len(r.chunks) {
		return 0, io.EOF
	}
	n := copy(p, r.chunks[r.index])
	if n == len(r.chunks[r.index]) {
		r.index++
	} else {
		r.chunks[r.index] = r.chunks[r.index][n:]
	}
	return n, nil
}

func (r *quotaChunkReader) Close() error { return nil }

// TestQuotaObservationTapSplitFrames 验证横跨多次 Read 的 codex.rate_limits 帧能被识别，
// 且旁路观察不改动正文字节。
func TestQuotaObservationTapSplitFrames(t *testing.T) {
	now := time.Unix(1900003000, 0).UTC()
	resetAt := now.Add(time.Hour)
	payload := fmt.Sprintf(
		"event: codex.rate_limits\ndata: {\"type\":\"codex.rate_limits\",\"rate_limits\":{\"primary\":{\"used_percent\":95,\"window_minutes\":300,\"reset_at\":%d}}}\n\n",
		resetAt.Unix(),
	)
	var chunks [][]byte
	for i := 0; i < len(payload); i += 7 {
		end := i + 7
		if end > len(payload) {
			end = len(payload)
		}
		chunks = append(chunks, []byte(payload[i:end]))
	}
	var observed []quotaWindow
	body := newQuotaTapBody(&quotaChunkReader{chunks: chunks}, func(windows []quotaWindow) {
		observed = windows
	}, func() time.Time { return now })
	t.Cleanup(func() { _ = body.Close() })
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("读取观察正文失败: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("观察不得改动正文，实际 %q", string(got))
	}
	if len(observed) != 1 || observed[0].spanMinutes != 300 || observed[0].usedPercent != 95 || !observed[0].resetsAt.Equal(resetAt) {
		t.Fatalf("拆帧事件解析不对: %+v", observed)
	}
}
