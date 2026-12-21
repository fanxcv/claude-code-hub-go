package forward

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
)

// TestHedgeLocalBudgetWaitDoesNotLaunchAlternative 是第 3 项的受控复现：
// 首个竞速 attempt 因本地门控预算排队（Waiting=1）时，首字节阈值计时器到期不得启动备选；
// 预算释放后首个 attempt 应正常完成，不产生额外尝试。
func TestHedgeLocalBudgetWaitDoesNotLaunchAlternative(t *testing.T) {
	fast := streamServer(t, "text/event-stream", claudeStreamChunks(), true)
	never := streamServer(t, "text/event-stream", claudeStreamChunks(), true)

	harness := newHedgeHarness(t)
	budget := gate.NewBudget(func() int { return 4096 })
	held, err := budget.Reserve(context.Background(), 4096)
	if err != nil {
		t.Fatalf("占住预算失败: %v", err)
	}
	harness.options.Budget = budget
	harness.options.PrebufferByteCap = 1024
	initial := sseCandidate(1, "供应商甲", fast.URL, 60_000)
	harness.setSelect([]*Candidate{sseCandidate(2, "供应商乙", never.URL, 0)})

	type outcome struct {
		result *StreamResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, forwardErr := ForwardStreamHedge(context.Background(), harness.pc,
			initial, harness.deps, harness.options, harness.cfg)
		done <- outcome{result: result, err: forwardErr}
	}()

	var threshold *manualTimer
	select {
	case threshold = <-harness.timerCh:
	case <-time.After(2 * time.Second):
		t.Fatal("未装配首字节阈值计时器")
	}
	waitForBudgetWaiting(t, budget, 1)

	// 本地等待期间阈值到期：只应被暂停吸收，不得启动备选。
	threshold.fire()
	select {
	case <-harness.selectCalls:
		t.Fatal("本地预算排队期间不应触发备选选路")
	case <-time.After(50 * time.Millisecond):
	}

	held.Release()
	var got outcome
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("预算释放后竞速未结束")
	}
	if got.err != nil {
		t.Fatalf("竞速失败: %v", got.err)
	}
	if got.result.Provider.ID != 1 {
		t.Fatalf("胜者供应商 = %d，期望 1", got.result.Provider.ID)
	}
	if len(got.result.Attempts) != 1 {
		t.Fatalf("尝试数 = %d，期望 1（本地等待不得放大竞速）", len(got.result.Attempts))
	}
	if harness.selects != 0 {
		t.Fatalf("Select 调用 = %d，期望 0", harness.selects)
	}
	received, _ := consumeStream(t, got.result.Stream)
	if len(received) == 0 {
		t.Fatal("胜者流内容为空")
	}
}

// TestHedgeThresholdStillLaunchesWhenUpstreamSlow 钉住修复边界：
// 没有本地预算等待时，真实上游慢仍按首字节阈值启动备选。
func TestHedgeThresholdStillLaunchesWhenUpstreamSlow(t *testing.T) {
	requestSeen := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case requestSeen <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		releaseOnce.Do(func() { close(release) })
		slow.Close()
	}()
	fast := streamServer(t, "text/event-stream", claudeStreamChunks(), true)

	harness := newHedgeHarness(t)
	initial := sseCandidate(1, "供应商甲", slow.URL, 60_000)
	harness.setSelect([]*Candidate{sseCandidate(2, "供应商乙", fast.URL, 0)})

	type outcome struct {
		result *StreamResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, forwardErr := ForwardStreamHedge(context.Background(), harness.pc,
			initial, harness.deps, harness.options, harness.cfg)
		done <- outcome{result: result, err: forwardErr}
	}()

	var threshold *manualTimer
	select {
	case threshold = <-harness.timerCh:
	case <-time.After(2 * time.Second):
		t.Fatal("未装配首字节阈值计时器")
	}
	select {
	case <-requestSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("上游未收到请求")
	}
	threshold.fire()
	select {
	case <-harness.selectCalls:
	case <-time.After(2 * time.Second):
		t.Fatal("无本地等待时阈值到期应启动备选选路")
	}

	var got outcome
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("竞速未结束")
	}
	if got.err != nil {
		t.Fatalf("竞速失败: %v", got.err)
	}
	if got.result.Provider.ID != 2 {
		t.Fatalf("胜者供应商 = %d，期望 2（备选应由真实慢触发）", got.result.Provider.ID)
	}
	if harness.selects == 0 {
		t.Fatal("应记录到备选选路")
	}
}

func waitForBudgetWaiting(t *testing.T, budget *gate.Budget, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if budget.Snapshot().Waiting == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("预算 Waiting 达到 %d 超时，当前 %+v", want, budget.Snapshot())
}
