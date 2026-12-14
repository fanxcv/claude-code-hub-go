package logx

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWarnLimiterAllowsOncePerWindow(t *testing.T) {
	limiter := NewWarnLimiter(time.Minute)
	start := time.Unix(1_700_000_000, 0)

	if !limiter.Allow(start) {
		t.Fatal("首个窗口的第一条必须放行")
	}
	if limiter.Allow(start.Add(30 * time.Second)) {
		t.Fatal("同窗口的第二条必须被压制")
	}
	if !limiter.Allow(start.Add(time.Minute)) {
		t.Fatal("跨窗口后必须恢复放行")
	}
}

func TestWarnLimiterConcurrentAllowsOne(t *testing.T) {
	limiter := NewWarnLimiter(time.Hour)
	at := time.Unix(1_700_000_000, 0)
	var allowed atomic.Int32

	var waitGroup sync.WaitGroup
	for index := 0; index < 32; index++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			if limiter.Allow(at) {
				allowed.Add(1)
			}
		}()
	}
	waitGroup.Wait()

	if got := allowed.Load(); got != 1 {
		t.Fatalf("并发 %d 次只该放行 1 条，实际 %d 条", 32, got)
	}
}
