package forward

import (
	"sync"
	"time"
)

// attemptThreshold 是可暂停的竞速首字节阈值计时器。
//
// 本地门控预算排队期间暂停：排队时长不是上游响应时间，不得计入首字节阈值；
// 等待结束后按暂停时剩余的时长重新计时。真实上游慢仍照常到期触发。
type attemptThreshold struct {
	mu         sync.Mutex
	after      func(time.Duration, func()) hedgeTimer
	fire       func()
	timer      hedgeTimer
	remaining  time.Duration
	deadline   time.Time
	paused     bool
	fired      bool
	stopped    bool
	generation uint64
}

func newAttemptThreshold(d time.Duration, after func(time.Duration, func()) hedgeTimer, fire func()) *attemptThreshold {
	threshold := &attemptThreshold{
		after:     after,
		fire:      fire,
		remaining: d,
		deadline:  time.Now().Add(d),
	}
	threshold.mu.Lock()
	threshold.armLocked(d)
	threshold.mu.Unlock()
	return threshold
}

func (t *attemptThreshold) armLocked(d time.Duration) {
	t.generation++
	generation := t.generation
	t.timer = t.after(d, func() { t.onTimer(generation) })
}

func (t *attemptThreshold) onTimer(generation uint64) {
	t.mu.Lock()
	if generation != t.generation || t.stopped || t.paused || t.fired {
		t.mu.Unlock()
		return
	}
	t.fired = true
	t.timer = nil
	t.mu.Unlock()
	t.fire()
}

// pause 暂停阈值计时；暂停瞬间若阈值已到期（真实上游已超时）则立即触发。
func (t *attemptThreshold) pause() {
	var fireNow bool
	t.mu.Lock()
	if t.stopped || t.paused || t.fired {
		t.mu.Unlock()
		return
	}
	t.paused = true
	t.generation++
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
	if remaining := time.Until(t.deadline); remaining > 0 {
		t.remaining = remaining
	} else {
		t.fired = true
		fireNow = true
	}
	t.mu.Unlock()
	if fireNow {
		t.fire()
	}
}

func (t *attemptThreshold) resume() {
	t.mu.Lock()
	if t.stopped || !t.paused || t.fired {
		t.mu.Unlock()
		return
	}
	t.paused = false
	t.deadline = time.Now().Add(t.remaining)
	t.armLocked(t.remaining)
	t.mu.Unlock()
}

func (t *attemptThreshold) stop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stopped = true
	if t.timer != nil {
		t.timer.Stop()
		t.timer = nil
	}
}
