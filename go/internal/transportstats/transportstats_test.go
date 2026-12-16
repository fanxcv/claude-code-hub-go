package transportstats

import (
	"sync"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/transportstats/transportstatstest"
)

func TestHTTPCountsByProtocolAndConnState(t *testing.T) {
	before := Snapshot()
	RecordHTTPResponse("HTTP/1.1", HTTPConnNew)
	RecordHTTPResponse("HTTP/1.1", HTTPConnReused)
	RecordHTTPResponse("HTTP/2.0", HTTPConnNew)
	RecordHTTPResponse("HTTP/2.0", HTTPConnUnknown)
	after := Snapshot()

	transportstatstest.AssertDelta(t, before, after, 1, "http", "h1", "new")
	transportstatstest.AssertDelta(t, before, after, 1, "http", "h1", "reused")
	transportstatstest.AssertDelta(t, before, after, 0, "http", "h1", "unknown")
	transportstatstest.AssertDelta(t, before, after, 1, "http", "h2", "new")
	transportstatstest.AssertDelta(t, before, after, 1, "http", "h2", "unknown")
	transportstatstest.AssertDelta(t, before, after, 0, "http", "h2", "reused")
}

func TestWSCountsByInboundAndRealBranch(t *testing.T) {
	before := Snapshot()
	RecordWSConnected(false, false)
	RecordWSConnected(true, true)
	RecordWSUncertain(false)
	RecordWSDowngraded(true)
	RecordWSBackoffSkipped(true)
	after := Snapshot()

	transportstatstest.AssertDelta(t, before, after, 1, "ws", "http", "new")
	transportstatstest.AssertDelta(t, before, after, 1, "ws", "websocket", "reused")
	transportstatstest.AssertDelta(t, before, after, 0, "ws", "http", "reused")
	transportstatstest.AssertDelta(t, before, after, 1, "ws", "http", "uncertain")
	transportstatstest.AssertDelta(t, before, after, 1, "ws", "websocket", "downgraded")
	transportstatstest.AssertDelta(t, before, after, 1, "ws", "websocket", "backoffSkipped")
	transportstatstest.AssertDelta(t, before, after, 0, "ws", "http", "backoffSkipped")
	transportstatstest.AssertDelta(t, before, after, 0, "ws", "websocket", "new")
	transportstatstest.AssertDelta(t, before, after, 0, "ws", "http", "downgraded")
}

func TestNativeDeltaOnlyCountsKnownOutcomes(t *testing.T) {
	before := Snapshot()
	RecordNativeDelta("delta")
	RecordNativeDelta("full")
	RecordNativeDelta("miss")
	RecordNativeDelta("not-an-outcome")
	after := Snapshot()

	transportstatstest.AssertDelta(t, before, after, 1, "nativeDelta", "delta")
	transportstatstest.AssertDelta(t, before, after, 1, "nativeDelta", "full")
	transportstatstest.AssertDelta(t, before, after, 1, "nativeDelta", "miss")
}

func TestConcurrentRecordingKeepsEveryIncrement(t *testing.T) {
	before := Snapshot()
	var workers sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := 0; index < 100; index++ {
				RecordHTTPResponse("HTTP/1.1", HTTPConnReused)
			}
		}()
	}
	workers.Wait()
	transportstatstest.AssertDelta(t, before, Snapshot(), 800, "http", "h1", "reused")
}
