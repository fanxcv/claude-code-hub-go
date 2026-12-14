package dataplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
)

// fakeLiveLeases 记录登记与释放的先后。
type fakeLiveLeases struct {
	mu       sync.Mutex
	tracked  []int64
	released []int64
}

func (f *fakeLiveLeases) Track(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tracked = append(f.tracked, id)
}

func (f *fakeLiveLeases) Release(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, id)
}

func (f *fakeLiveLeases) snapshot() (tracked, released []int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.tracked...), append([]int64(nil), f.released...)
}

// blockingBarrier 模拟异步终态队列：AwaitSettlement 一直阻塞到测试放行。
type blockingBarrier struct {
	mu      sync.Mutex
	waited  []int64
	release chan struct{}
}

func (b *blockingBarrier) AwaitSettlement(ctx context.Context, id int64) error {
	b.mu.Lock()
	b.waited = append(b.waited, id)
	b.mu.Unlock()
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *blockingBarrier) waitedIDs() []int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]int64(nil), b.waited...)
}

// runLiveLeaseRequest 发一次非流式请求（与 TestNonStreamProxiesUpstreamResponse 同形）。
func runLiveLeaseRequest(t *testing.T, handler *Handler) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","usage":{"input_tokens":3,"output_tokens":5}}`))
	}))
	t.Cleanup(upstream.Close)
	handler.options.Candidates = fakeCandidates{url: upstream.URL}

	request := httptest.NewRequest(
		http.MethodPost,
		"/v1/messages",
		strings.NewReader(`{"model":"claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`),
	)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "fake-client-key")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("状态码应为 200，收到 %d（%s）", recorder.Code, recorder.Body.String())
	}
}

// TestLiveLeaseTracksRowAndReleasesOnSyncSettle：同步写下，Settle 返回即释放。
func TestLiveLeaseTracksRowAndReleasesOnSyncSettle(t *testing.T) {
	handler, _, _ := newTestHandler(t, "http://127.0.0.1:1", fakeAuth{
		user: guard.User{ID: 1, Name: "甲", IsEnabled: true},
		key:  guard.Key{ID: 2, Name: "k", UserID: 1},
	})
	leases := &fakeLiveLeases{}
	handler.options.LiveLeases = leases

	runLiveLeaseRequest(t, handler)

	tracked, released := leases.snapshot()
	if len(tracked) != 1 || tracked[0] != 1 {
		t.Fatalf("守卫开行后应登记该行，实际 %v", tracked)
	}
	if len(released) != 1 || released[0] != 1 {
		t.Fatalf("同步终态写完成后应立即释放，实际 %v", released)
	}
}

// TestLiveLeaseReleaseWaitsForAsyncFlush：异步写下，Settle 返回只代表入队；登记必须等到
// 队列真正落库（SettlementBarrier 返回）才释放，5 秒的流屏障不是落库判据。
func TestLiveLeaseReleaseWaitsForAsyncFlush(t *testing.T) {
	handler, _, _ := newTestHandler(t, "http://127.0.0.1:1", fakeAuth{
		user: guard.User{ID: 1, Name: "甲", IsEnabled: true},
		key:  guard.Key{ID: 2, Name: "k", UserID: 1},
	})
	leases := &fakeLiveLeases{}
	barrier := &blockingBarrier{release: make(chan struct{})}
	handler.options.LiveLeases = leases
	handler.options.SettlementBarrier = barrier

	runLiveLeaseRequest(t, handler)

	tracked, released := leases.snapshot()
	if len(tracked) != 1 {
		t.Fatalf("应登记该行，实际 %v", tracked)
	}
	// 释放是异步等待（不能阻塞结算返回）：先等它进入等待面，再断言尚未释放。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(barrier.waitedIDs()) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if waited := barrier.waitedIDs(); len(waited) != 1 || waited[0] != 1 {
		t.Fatalf("应等待该行的终态落库，实际 %v", waited)
	}
	if _, released = leases.snapshot(); len(released) != 0 {
		t.Fatalf("终态尚未落库时不得释放登记，实际 %v", released)
	}

	close(barrier.release)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, released = leases.snapshot(); len(released) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(released) != 1 || released[0] != 1 {
		t.Fatalf("队列落库后应释放登记，实际 %v", released)
	}
}
