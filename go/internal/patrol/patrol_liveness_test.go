package patrol

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// TestRunOnceSkipsActivelyRenewedRow 钉住双过期：建行年龄早已越线、但仍有实例在续租的行
// 不得进候选集——否则活流会被补成 499，真实结算随后因终态谓词落败，用量与成本一起丢。
func TestRunOnceSkipsActivelyRenewedRow(t *testing.T) {
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := newFakeStore(
		store.UnsettledRequest{ID: 1, CreatedAt: old, UpdatedAt: fakeStoreNow.Add(-time.Minute)},
		store.UnsettledRequest{ID: 2, CreatedAt: old, UpdatedAt: old},
	)
	runner := newPatrol(t, Options{
		Store:          fake,
		UnsettledAfter: time.Hour,
		Now:            func() time.Time { return fakeStoreNow },
	})

	result, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("巡检轮次报错: %v", err)
	}
	if result.Found != 1 || result.Repaired != 1 {
		t.Fatalf("本应只处理真正失联的 1 行，实际 %+v", result)
	}
	calls, patches, _ := fake.snapshot()
	if len(calls) != 1 || calls[0] != 2 {
		t.Fatalf("只应补写 id=2，实际 %v", calls)
	}
	if _, touched := patches[1]; touched {
		t.Fatal("仍在续租的行不得被补写")
	}
}

// TestRepairLosesWhenRenewedAfterScan 钉住扫描版本 CAS：扫描之后发生的续租必须让补写落败，
// 而不是让「扫描时看起来过期」成为写终态的依据。
func TestRepairLosesWhenRenewedAfterScan(t *testing.T) {
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := newFakeStore(store.UnsettledRequest{ID: 7, CreatedAt: old, UpdatedAt: old})
	fake.renewAfterScan[7] = true
	runner := newPatrol(t, Options{
		Store:          fake,
		UnsettledAfter: time.Hour,
		Now:            func() time.Time { return fakeStoreNow },
	})

	result, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("巡检轮次报错: %v", err)
	}
	if result.Repaired != 0 || result.Skipped != 1 {
		t.Fatalf("扫描后发生续租时应计 skipped，实际 %+v", result)
	}
	if _, patches, _ := fake.snapshot(); len(patches) != 0 {
		t.Fatalf("CAS 落败时不得写入任何行，实际 %v", patches)
	}
}

// TestCostGapCursorCarriesAcrossRounds 钉住跨轮游标：单轮上限之外的行必须在下一轮继续，
// 而不是每轮都从首页重扫（那会让后面的行永远漏报）。
func TestCostGapCursorCarriesAcrossRounds(t *testing.T) {
	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	fake := newFakeStore()
	for index := int64(1); index <= 5; index++ {
		fake.gapRows = append(fake.gapRows, store.CostGapRequest{
			ID:        index,
			CreatedAt: old.Add(time.Duration(index) * time.Second),
			Reason:    store.CostGapWriteFailed,
		})
	}
	runner := newPatrol(t, Options{
		Store:           fake,
		UnsettledAfter:  time.Hour,
		CostGapAfter:    time.Hour,
		BatchSize:       2,
		MaxRowsPerRound: 2,
		Now:             func() time.Time { return fakeStoreNow },
	})

	first, err := runner.RunOnce(context.Background())
	if err != nil || first.CostGapFound != 2 {
		t.Fatalf("第一轮应扫到 2 行，实际 %+v err=%v", first, err)
	}
	second, err := runner.RunOnce(context.Background())
	if err != nil || second.CostGapFound != 2 {
		t.Fatalf("第二轮应从游标处继续扫到 2 行，实际 %+v err=%v", second, err)
	}
	if fake.gapCalls[1].after.ID != 2 {
		t.Fatalf("第二轮首查应停在上一轮最后一行 id=2，实际 %d", fake.gapCalls[1].after.ID)
	}
	third, err := runner.RunOnce(context.Background())
	if err != nil || third.CostGapFound != 1 {
		t.Fatalf("第三轮应扫到剩余 1 行，实际 %+v err=%v", third, err)
	}
	// 第三轮翻到空页后游标归零：第四轮重新从头开始，新出现的缺口才看得到。
	fourth, err := runner.RunOnce(context.Background())
	if err != nil || fourth.CostGapFound != 2 {
		t.Fatalf("完整遍历后游标应归零，第四轮从头扫到 2 行，实际 %+v err=%v", fourth, err)
	}
}

// fakeLiveLeaseStore 记录续租调用；err 注入写失败。
type fakeLiveLeaseStore struct {
	calls  [][]int64
	stales []time.Duration
	err    error
}

func (f *fakeLiveLeaseStore) RenewLiveRequests(
	_ context.Context,
	ids []int64,
	staleAfter time.Duration,
) (int, error) {
	f.calls = append(f.calls, append([]int64(nil), ids...))
	f.stales = append(f.stales, staleAfter)
	if f.err != nil {
		return 0, f.err
	}
	return len(ids), nil
}

func newTestKeeper(t *testing.T, options LiveLeaseOptions) (*LiveLeaseKeeper, *strings.Builder) {
	t.Helper()
	var logs strings.Builder
	options.Logger = logx.New(&logs)
	if options.RenewEvery <= 0 {
		options.RenewEvery = time.Minute
	}
	keeper := NewLiveLeaseKeeper(options)
	if keeper == nil {
		t.Fatal("续租器构造失败")
	}
	return keeper, &logs
}

// TestLiveLeaseKeeperRenewsTrackedOnly 钉住「只有登记过且未释放的 id 会被续租」。
func TestLiveLeaseKeeperRenewsTrackedOnly(t *testing.T) {
	fake := &fakeLiveLeaseStore{}
	keeper, _ := newTestKeeper(t, LiveLeaseOptions{Store: fake, RenewEvery: time.Minute})
	keeper.Track(1)
	keeper.Track(2)
	keeper.Track(2)
	if keeper.Tracked() != 2 {
		t.Fatalf("重复登记不得增加登记数，实际 %d", keeper.Tracked())
	}
	keeper.Release(1)
	keeper.Release(999)

	keeper.renewHeld(context.Background())
	if len(fake.calls) != 1 || len(fake.calls[0]) != 1 || fake.calls[0][0] != 2 {
		t.Fatalf("只应续租 id=2，实际 %v", fake.calls)
	}
	if fake.stales[0] != 30*time.Second {
		t.Fatalf("陈旧窗口应取节奏的一半（30s），实际 %s", fake.stales[0])
	}
}

// TestLiveLeaseKeeperKeepsHoldOnFailure：续租失败不注销登记，恢复后同一行仍被续租。
func TestLiveLeaseKeeperKeepsHoldOnFailure(t *testing.T) {
	fake := &fakeLiveLeaseStore{err: errors.New("库连接断了")}
	keeper, logs := newTestKeeper(t, LiveLeaseOptions{Store: fake})
	keeper.Track(5)

	keeper.renewHeld(context.Background())
	if !strings.Contains(logs.String(), "patrol_live_lease_renew_failed") {
		t.Fatalf("续租失败应有结构化告警，实际日志: %s", logs.String())
	}
	if keeper.Tracked() != 1 {
		t.Fatalf("失败后不得注销登记，实际 %d", keeper.Tracked())
	}

	fake.err = nil
	keeper.renewHeld(context.Background())
	if len(fake.calls) != 2 || len(fake.calls[1]) != 1 || fake.calls[1][0] != 5 {
		t.Fatalf("恢复后应重试同一行，实际 %v", fake.calls)
	}
}

func TestLiveLeaseKeeperRenewsUntilReleased(t *testing.T) {
	fake := &fakeLiveLeaseStore{}
	keeper, _ := newTestKeeper(t, LiveLeaseOptions{Store: fake})
	keeper.Track(9)
	for range 100 {
		keeper.renewHeld(context.Background())
	}
	keeper.Release(9)
	keeper.renewHeld(context.Background())
	if len(fake.calls) != 100 || keeper.Tracked() != 0 {
		t.Fatalf("续租应持续至释放：calls=%d held=%d", len(fake.calls), keeper.Tracked())
	}
}

// TestLiveLeaseKeeperBatchesBySize：批量续租按 BatchSize 切分，单条语句的行数有界。
func TestLiveLeaseKeeperBatchesBySize(t *testing.T) {
	fake := &fakeLiveLeaseStore{}
	keeper, _ := newTestKeeper(t, LiveLeaseOptions{Store: fake, BatchSize: 2})
	for id := int64(1); id <= 5; id++ {
		keeper.Track(id)
	}

	keeper.renewHeld(context.Background())
	if len(fake.calls) != 3 {
		t.Fatalf("5 个 id / 每批 2 应分 3 批，实际 %d 批", len(fake.calls))
	}
	if len(fake.calls[0]) != 2 || len(fake.calls[1]) != 2 || len(fake.calls[2]) != 1 {
		t.Fatalf("批次大小应为 2/2/1，实际 %v", fake.calls)
	}
}
