package upws

import (
	"context"
	"testing"
	"time"
)

func TestWSHTTPAutoSessionPoolExclusiveAndBounded(t *testing.T) {
	now := time.Unix(100, 0)
	pool := NewHTTPSessionPool(HTTPSessionPoolOptions{
		MaxSessions: 1,
		IdleTTL:     time.Minute,
		Now:         func() time.Time { return now },
	})
	first, ok := pool.Acquire("session-a")
	if !ok {
		t.Fatal("空池应能借用会话槽")
	}
	if _, ok := pool.Acquire("session-a"); ok {
		t.Fatal("同会话并发借用必须拒绝，避免交错使用同一 socket")
	}
	if _, ok := pool.Acquire("session-b"); ok {
		t.Fatal("容量已满且唯一槽位借用中时不得淘汰借用项")
	}
	first.Release()
	second, ok := pool.Acquire("session-b")
	if !ok {
		t.Fatal("释放后应由淘汰空闲项接纳新会话")
	}
	now = now.Add(time.Minute + time.Second)
	second.Release()
	third, ok := pool.Acquire("session-c")
	if !ok {
		t.Fatal("空闲会话过期后应可重新借用")
	}
	third.Release()
}

func TestWSHTTPAutoSessionPoolLeaseContextOutlivesRequestCancel(t *testing.T) {
	pool := NewHTTPSessionPool(HTTPSessionPoolOptions{MaxSessions: 2, IdleTTL: time.Minute})
	lease, ok := pool.Acquire("session-a")
	if !ok {
		t.Fatal("应成功借用会话槽")
	}
	requestCtx, cancel := context.WithCancel(context.Background())
	roundCtx := lease.Context(requestCtx)
	cancel()
	if roundCtx.Err() == nil {
		t.Fatal("本轮上下文应继承请求取消")
	}
	if sessionSlotFromContext(roundCtx) == nil {
		t.Fatal("轮次上下文应携带会话槽")
	}
	lease.entry.slot.mu.Lock()
	closed := lease.entry.slot.closed
	lease.entry.slot.mu.Unlock()
	if closed {
		t.Fatal("单个 POST 取消不得关闭会话槽")
	}
	lease.Release()
	lease.Release()
	if reused, ok := pool.Acquire("session-a"); !ok || reused == nil {
		t.Fatal("归还会话槽后应可再次借用")
	}
}
