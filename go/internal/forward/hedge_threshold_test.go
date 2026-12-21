package forward

import (
	"testing"
	"time"
)

func TestAttemptThresholdImmediateCallbackDuringArm(t *testing.T) {
	started := make(chan struct{})
	fired := make(chan struct{})
	threshold := newAttemptThreshold(time.Minute, func(_ time.Duration, callback func()) hedgeTimer {
		timer := time.AfterFunc(0, func() {
			close(started)
			callback()
		})
		<-started
		return timer
	}, func() { close(fired) })
	defer threshold.stop()

	select {
	case <-fired:
	case <-time.After(time.Second):
		t.Fatal("immediate timer callback did not fire")
	}
	threshold.mu.Lock()
	retained := threshold.timer != nil
	threshold.mu.Unlock()
	if retained {
		t.Fatal("expired timer was retained after its callback fired")
	}
}

func TestAttemptThresholdIgnoresQueuedCallbackAfterResume(t *testing.T) {
	var callbacks []func()
	fired := 0
	threshold := newAttemptThreshold(time.Minute, func(_ time.Duration, callback func()) hedgeTimer {
		callbacks = append(callbacks, callback)
		return newManualTimer(callback)
	}, func() { fired++ })
	defer threshold.stop()

	threshold.pause()
	threshold.resume()
	if len(callbacks) != 2 {
		t.Fatalf("timer generations = %d, want 2", len(callbacks))
	}
	// Stop cannot revoke an AfterFunc callback that is already queued.
	callbacks[0]()
	if fired != 0 {
		t.Fatal("a queued callback from before local waiting fired after resume")
	}
	callbacks[1]()
	callbacks[1]()
	if fired != 1 {
		t.Fatalf("active generation fired %d times, want 1", fired)
	}
}
