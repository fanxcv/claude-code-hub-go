package terminal

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// 本文件钉住「终态 + 用量 + winner 成本是一条条件 UPDATE」这条收敛后的语义：
//
//  1. 同步与异步（含满队列降级）走同一个提交闸门：赢了才发通知、租约、rollup、trace；
//  2. 失败与争抢落败一个副作用都不发（分步写时代「终态已提交、成本没写」的中间态不存在了）；
//  3. 重试只有一层：永久错误不重试，瞬时错误至多 DefaultMaxAttempts 次、退避可取消。

// atomicFinalizeWriter 把一次结算能触达的副作用接收面全接上，便于「一次结算 = 一组断言」。
//
// rollup 不在内：它需要 Writer 额外实现行事实读取面，其时序已由 rollup_test 的调用序钉子覆盖。
type atomicFinalizeFixture struct {
	writer   *fakeWriter
	leases   *recordingLeaseSettler
	notifier *recordingNotifier
	settler  *Settler
}

func newAtomicFinalizeFixture(queue *WriteQueue, committed ...unfinalizedResult) *atomicFinalizeFixture {
	fixture := &atomicFinalizeFixture{
		writer:   &fakeWriter{unfinalizedQueue: committed},
		leases:   &recordingLeaseSettler{},
		notifier: &recordingNotifier{},
	}
	fixture.settler = New(fixture.writer, Options{
		MaxAttempts:  DefaultMaxAttempts,
		Backoff:      func(int) time.Duration { return 0 },
		LeaseSettler: fixture.leases,
		NewRows:      fixture.notifier,
		Queue:        queue,
		Logger:       &recordingLogger{},
	})
	return fixture
}

func (f *atomicFinalizeFixture) sideEffects() (leases int, notifications int) {
	return len(f.leases.recorded()), len(f.notifier.recorded())
}

func atomicSettlement() Settlement {
	return Settlement{
		StatusCode:      200,
		DurationMS:      intPtr(12),
		Cost:            &Cost{Total: "0.25", Breakdown: []byte(`{"total":0.25}`)},
		LeaseSettlement: leaseSettlementPlan(),
	}
}

func TestAtomicFinalizeSync(t *testing.T) {
	t.Run("一次提交同时写终态与成本并发放全部副作用", func(t *testing.T) {
		fixture := newAtomicFinalizeFixture(nil, unfinalizedResult{committed: true})

		result, err := fixture.settler.Settle(context.Background(), 101, atomicSettlement())
		if err != nil {
			t.Fatalf("结算不应报错: %v", err)
		}
		if !result.Committed || !result.CostWritten || result.Attempts != 1 {
			t.Fatalf("应以一次写入赢得终态并写入成本: %+v", result)
		}
		if fixture.writer.unfinalizedCalls != 1 {
			t.Fatalf("终态与成本必须同一条语句，实际写 %d 次", fixture.writer.unfinalizedCalls)
		}
		if fixture.writer.unfinalizedPatch.CostUSD == nil {
			t.Fatal("成本必须随终态同语句落库")
		}
		leases, notifications := fixture.sideEffects()
		if leases != 1 || notifications != 1 {
			t.Fatalf("提交后副作用应各一次：leases=%d notify=%d", leases, notifications)
		}
	})

	t.Run("争抢落败不发任何副作用", func(t *testing.T) {
		fixture := newAtomicFinalizeFixture(nil, unfinalizedResult{committed: false})

		result, err := fixture.settler.Settle(context.Background(), 102, atomicSettlement())
		if !errors.Is(err, ErrNotSettled) {
			t.Fatalf("应返回 ErrNotSettled，实际 %v", err)
		}
		if result.Committed || result.CostWritten {
			t.Fatalf("落败时终态与成本都不得报成已落库: %+v", result)
		}
		if fixture.writer.unfinalizedCalls != 1 {
			t.Fatalf("落败是业务结论，不得重试，实际写 %d 次", fixture.writer.unfinalizedCalls)
		}
		if leases, notifications := fixture.sideEffects(); leases+notifications != 0 {
			t.Fatalf("落败不得发副作用：leases=%d notify=%d", leases, notifications)
		}
	})

	t.Run("瞬时失败重试后只提交一次且副作用只发一次", func(t *testing.T) {
		fixture := newAtomicFinalizeFixture(nil,
			unfinalizedResult{err: errors.New("connection reset")},
			unfinalizedResult{committed: true},
		)

		result, err := fixture.settler.Settle(context.Background(), 103, atomicSettlement())
		if err != nil {
			t.Fatalf("重试后应当成功: %v", err)
		}
		if !result.Committed || result.Attempts != 2 {
			t.Fatalf("应在第二次尝试赢得终态: %+v", result)
		}
		if leases, notifications := fixture.sideEffects(); leases != 1 || notifications != 1 {
			t.Fatalf("重试成功只算一次提交，副作用应各一次：leases=%d notify=%d", leases, notifications)
		}
	})

	t.Run("永久错误不重试", func(t *testing.T) {
		permanent := fmt.Errorf("store: 终态更新失败: %w", &pgconn.PgError{Code: "23505", Message: "duplicate key"})
		fixture := newAtomicFinalizeFixture(nil, unfinalizedResult{err: permanent})

		result, err := fixture.settler.Settle(context.Background(), 104, atomicSettlement())
		if !errors.Is(err, permanent) {
			t.Fatalf("应透出永久错误，实际 %v", err)
		}
		if result.Attempts != 1 {
			t.Fatalf("永久错误不得重试，实际尝试 %d 次", result.Attempts)
		}
		if leases, notifications := fixture.sideEffects(); leases+notifications != 0 {
			t.Fatalf("写失败不得发副作用：leases=%d notify=%d", leases, notifications)
		}
	})

	t.Run("重试耗尽后不提交也不发副作用", func(t *testing.T) {
		boom := errors.New("boom")
		fixture := newAtomicFinalizeFixture(nil,
			unfinalizedResult{err: boom}, unfinalizedResult{err: boom}, unfinalizedResult{err: boom},
		)

		result, err := fixture.settler.Settle(context.Background(), 105, atomicSettlement())
		if !errors.Is(err, boom) {
			t.Fatalf("应透出最后一次错误，实际 %v", err)
		}
		if result.Attempts != DefaultMaxAttempts || result.Committed || result.CostWritten {
			t.Fatalf("重试耗尽后应是「什么都没写」: %+v", result)
		}
		if leases, notifications := fixture.sideEffects(); leases+notifications != 0 {
			t.Fatalf("写失败不得发副作用：leases=%d notify=%d", leases, notifications)
		}
	})

	t.Run("退避可被上下文取消", func(t *testing.T) {
		fixture := newAtomicFinalizeFixture(nil, unfinalizedResult{err: errors.New("boom")})
		// 退避设成不会到的长等待，再看 ctx 取消能否把它打断（生产上请求断开就是这条路径）。
		fixture.settler.backoff = func(int) time.Duration { return time.Hour }

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := fixture.settler.Settle(ctx, 106, atomicSettlement()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("退避应被上下文结束打断，实际 %v", err)
		}
		if fixture.writer.unfinalizedCalls != 1 {
			t.Fatalf("取消后不得继续尝试，实际 %d 次", fixture.writer.unfinalizedCalls)
		}
	})
}

// 异步路径的墓碑与提交闸门：失败留下墓碑、成功重投抹掉它，且两条路径都不提前发放 winner 副作用。
func TestAtomicFinalizeAsyncTombstone(t *testing.T) {
	boom := errors.New("writer lane down")

	t.Run("失败留下墓碑成功重投后抹掉", func(t *testing.T) {
		fixture := newAtomicFinalizeFixture(nil,
			unfinalizedResult{err: boom}, unfinalizedResult{err: boom}, unfinalizedResult{err: boom},
			unfinalizedResult{committed: true},
		)
		queue := NewWriteQueue(AsyncOptions{MaxPending: 8, BatchSize: 1, FlushInterval: time.Hour})
		t.Cleanup(queue.Stop)
		fixture.settler.queue = queue

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := fixture.settler.Settle(context.Background(), 201, atomicSettlement()); err != nil {
			t.Fatalf("入队失败: %v", err)
		}
		if err := queue.AwaitSettlement(ctx, 201); !errors.Is(err, boom) {
			t.Fatalf("首次投递失败必须由等待面报出，实际 %v", err)
		}
		// 迟到的查询仍拿到失败结论（墓碑按上界保留）。
		if err := queue.AwaitSettlement(ctx, 201); !errors.Is(err, boom) {
			t.Fatalf("失败的墓碑不能被一次查询就吃掉，实际 %v", err)
		}

		// 同 id 重投并成功：旧墓碑必须被抹掉，否则调用方会以为这一行没落库。
		if _, err := fixture.settler.Settle(context.Background(), 201, atomicSettlement()); err != nil {
			t.Fatalf("重投入队失败: %v", err)
		}
		if err := queue.AwaitSettlement(ctx, 201); err != nil {
			t.Fatalf("成功重投后不得再报旧失败，实际 %v", err)
		}
		if size := len(queue.finished); size != 0 {
			t.Fatalf("成功重投应抹掉墓碑，实际还留 %d 条", size)
		}
		stats := queue.Stats()
		if stats.Failed != 1 || stats.Rows != 1 {
			t.Fatalf("应记一次失败一次落库：%+v", stats)
		}
		if leases, notifications := fixture.sideEffects(); leases != 1 || notifications != 1 {
			t.Fatalf("只有成功那次提交发副作用：leases=%d notify=%d", leases, notifications)
		}
	})

	t.Run("亲和墓碑即时发放而 winner 只在提交后", func(t *testing.T) {
		fixture := newAtomicFinalizeFixture(nil,
			unfinalizedResult{err: boom}, unfinalizedResult{err: boom}, unfinalizedResult{err: boom},
		)
		queue := NewWriteQueue(AsyncOptions{MaxPending: 8, BatchSize: 1, FlushInterval: time.Hour})
		t.Cleanup(queue.Stop)
		fixture.settler.queue = queue

		pc := newTestContext(t)
		if err := pc.SetMessageRequestID(202); err != nil {
			t.Fatalf("写行标识失败: %v", err)
		}
		recorder := &asyncAffinityRecorder{}
		pc.SetAffinityWriteback(recorder)

		settlement := atomicSettlement()
		settlement.Affinity = AffinityDirective{WinnerProviderID: 5, TombstoneProviderID: 6}
		if _, err := fixture.settler.SettleContext(context.Background(), pc, settlement, nil); err != nil {
			t.Fatalf("入队失败: %v", err)
		}
		// 墓碑不随写入推迟：入队后立刻可见（写入最终是失败的，故 winner 永远不该出现）。
		if events := recorder.snapshot(); len(events) != 1 || events[0] != "affinity_tombstone" {
			t.Fatalf("入队后应立刻发墓碑，实际 %v", events)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := queue.AwaitSettlement(ctx, 202); !errors.Is(err, boom) {
			t.Fatalf("写入失败必须由等待面报出，实际 %v", err)
		}
		if events := recorder.snapshot(); len(events) != 1 {
			t.Fatalf("落败的写入不得发 winner 写回，实际 %v", events)
		}
		if leases, notifications := fixture.sideEffects(); leases+notifications != 0 {
			t.Fatalf("写失败不得发副作用：leases=%d notify=%d", leases, notifications)
		}
	})

	t.Run("满队列降级同步写同样是一条语句", func(t *testing.T) {
		// 容量 1 且 BatchSize=1：worker 被 id=999 卡住（已从通道取走），id=998 占住通道，
		// id=203 必然撞满并降级同步写。
		blocking := newBlockingWriter(999)
		queue := NewWriteQueue(AsyncOptions{MaxPending: 1, BatchSize: 1, FlushInterval: time.Hour})
		t.Cleanup(func() {
			close(blocking.release)
			queue.Stop()
		})
		fixture := newAtomicFinalizeFixture(queue)
		fixture.settler.writer = blocking

		if result, err := fixture.settler.Settle(context.Background(), 999, atomicSettlement()); err != nil || !result.Queued {
			t.Fatalf("第一条应入队: result=%+v err=%v", result, err)
		}
		select {
		case <-blocking.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("worker 未在限期内开始写第一条")
		}
		if result, err := fixture.settler.Settle(context.Background(), 998, atomicSettlement()); err != nil || !result.Queued {
			t.Fatalf("第二条应占住通道（容量 1）: result=%+v err=%v", result, err)
		}

		result, err := fixture.settler.Settle(context.Background(), 203, atomicSettlement())
		if err != nil {
			t.Fatalf("满队列必须降级同步写而不是报错: %v", err)
		}
		if result.Queued || !result.Committed || !result.CostWritten {
			t.Fatalf("降级同步写必须真的写出终态与成本: %+v", result)
		}
		leaseCalls, notifications := fixture.sideEffects()
		if leaseCalls != 1 || notifications != 1 {
			t.Fatalf("降级路径也只发一次副作用：leases=%d notify=%d", leaseCalls, notifications)
		}
		if stats := queue.Stats(); stats.Degraded != 1 {
			t.Fatalf("应记一次降级：%+v", stats)
		}
	})
}
