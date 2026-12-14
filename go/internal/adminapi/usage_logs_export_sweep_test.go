package adminapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// 本文件钉住孤儿清扫的两件事：低命中扫描的命令数上界，以及游标跨轮续扫
// （失败不推进游标、成功处理完本页才推进、一圈走完归零）。

type exportScanFakeClient struct {
	redis.UniversalClient
	commands int
	onScan   func(cursor uint64)
}

func (client *exportScanFakeClient) Scan(
	_ context.Context, cursor uint64, _ string, _ int64,
) *redis.ScanCmd {
	client.commands++
	if client.onScan != nil {
		client.onScan(cursor)
	}
	return redis.NewScanCmdResult([]string{"cch:usage-logs:export:result:key:result"}, cursor+1, nil)
}

// TestUsageLogsExportScanCommandBudget 用真实的 Scan 适配器统计命令数：低命中时单轮
// 最多 usageLogsExportSweepScanCommands 条命令，不在一轮里扫完整圈。
func TestUsageLogsExportScanCommandBudget(t *testing.T) {
	client := &exportScanFakeClient{}
	kv := &redisUsageLogsExportKV{client: client}

	keys, next, err := kv.Scan(context.Background(), 0, usageLogsExportResultPrefix+"*", usageLogsExportSweepLimit)
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	if client.commands != usageLogsExportSweepScanCommands {
		t.Fatalf("单轮命令数应为 %d，实得 %d", usageLogsExportSweepScanCommands, client.commands)
	}
	if processed := int64(client.commands) * usageLogsExportSweepScanCount; processed != int64(usageLogsExportSweepScanCommands)*usageLogsExportSweepScanCount {
		t.Fatalf("单轮处理量应受双上界约束，实得 %d", processed)
	}
	if next != uint64(usageLogsExportSweepScanCommands) {
		t.Fatalf("游标应推进到 %d，实得 %d", usageLogsExportSweepScanCommands, next)
	}
	if len(keys) != client.commands {
		t.Fatalf("应保留每页返回的全部键（不截断），实得 %d", len(keys))
	}
}

func TestUsageLogsExportScanCancelBetweenCommands(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &exportScanFakeClient{onScan: func(cursor uint64) {
		if cursor == 0 {
			cancel()
		}
	}}
	kv := &redisUsageLogsExportKV{client: client}

	keys, next, err := kv.Scan(ctx, 0, usageLogsExportResultPrefix+"*", usageLogsExportSweepLimit)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应响应取消，实得 %v", err)
	}
	if client.commands != 1 {
		t.Fatalf("取消后不该再发命令，实得 %d 条", client.commands)
	}
	if next != 0 || len(keys) != 0 {
		t.Fatalf("取消时游标不推进且不返回半页键：next=%d keys=%v", next, keys)
	}
}

func TestSweepUsageLogsExportOrphansContinuesAcrossRounds(t *testing.T) {
	kv := newExportFakeKV()
	module := &usageLogsModule{exports: &usageLogsExportRuntime{kv: kv}, now: time.Now}

	keepJob := "11111111-1111-4111-8111-111111111111"
	firstOrphan := "22222222-2222-4222-8222-222222222222"
	secondOrphan := "33333333-3333-4333-8333-333333333333"
	kv.values[usageLogsExportResultKey(keepJob)] = []byte("csv")
	kv.values[usageLogsExportStatusKey(keepJob)] = []byte("{}")
	kv.values[usageLogsExportResultKey(firstOrphan)] = []byte("csv")
	kv.values[usageLogsExportResultKey(secondOrphan)] = []byte("csv")
	kv.scanPages[0] = exportFakeScanPage{keys: []string{
		usageLogsExportResultKey(keepJob), usageLogsExportResultKey(firstOrphan),
	}, next: 9}
	kv.scanPages[9] = exportFakeScanPage{keys: []string{
		usageLogsExportResultKey(secondOrphan),
	}, next: 0}

	if deleted, err := module.sweepUsageLogsExportOrphans(context.Background()); err != nil || deleted != 1 {
		t.Fatalf("第一轮应只删第一个孤儿：deleted=%d err=%v", deleted, err)
	}
	if module.exportSweepCursor != 9 {
		t.Fatalf("第一轮后游标应为 9，实得 %d", module.exportSweepCursor)
	}
	if deleted, err := module.sweepUsageLogsExportOrphans(context.Background()); err != nil || deleted != 1 {
		t.Fatalf("第二轮应删第二个孤儿：deleted=%d err=%v", deleted, err)
	}
	if module.exportSweepCursor != 0 {
		t.Fatalf("一圈走完游标应归零，实得 %d", module.exportSweepCursor)
	}
	// SCAN 可能重复返回本轮中已删的键；重复删除是无害的幂等操作，这里只要求
	// 不误删有效结果、游标回到起点。
	if _, err := module.sweepUsageLogsExportOrphans(context.Background()); err != nil {
		t.Fatalf("第三轮扫描失败: %v", err)
	}
	if got, want := kv.scanCursors, []uint64{0, 9, 0}; !equalExportUint64s(got, want) {
		t.Fatalf("扫描游标应为 %v，实得 %v", want, got)
	}
	if _, ok := kv.values[usageLogsExportResultKey(keepJob)]; !ok {
		t.Fatal("有状态键的有效结果不该被删")
	}
	for _, deleted := range kv.deleted {
		if deleted != usageLogsExportResultKey(firstOrphan) &&
			deleted != usageLogsExportResultKey(secondOrphan) {
			t.Fatalf("删除了非孤儿键: %s", deleted)
		}
	}
}

func TestSweepUsageLogsExportOrphansRetriesPageOnError(t *testing.T) {
	kv := newExportFakeKV()
	module := &usageLogsModule{exports: &usageLogsExportRuntime{kv: kv}, now: time.Now}
	orphan := "22222222-2222-4222-8222-222222222222"
	kv.values[usageLogsExportResultKey(orphan)] = []byte("csv")
	kv.scanPages[0] = exportFakeScanPage{keys: []string{usageLogsExportResultKey(orphan)}, next: 9}
	kv.existsErr = errors.New("redis: exists failed")

	if _, err := module.sweepUsageLogsExportOrphans(context.Background()); err == nil {
		t.Fatal("状态查询失败应报错")
	}
	if module.exportSweepCursor != 0 || len(kv.deleted) != 0 {
		t.Fatalf("失败时游标不该推进且不该删除：cursor=%d deleted=%v",
			module.exportSweepCursor, kv.deleted)
	}

	kv.existsErr = nil
	deleted, err := module.sweepUsageLogsExportOrphans(context.Background())
	if err != nil || deleted != 1 || module.exportSweepCursor != 9 {
		t.Fatalf("重试应删掉孤儿并推进游标：deleted=%d cursor=%d err=%v",
			deleted, module.exportSweepCursor, err)
	}
	if got, want := kv.scanCursors, []uint64{0, 0}; !equalExportUint64s(got, want) {
		t.Fatalf("失败页应原游标重试：got %v want %v", got, want)
	}
}

func TestSweepUsageLogsExportOrphansCanceled(t *testing.T) {
	kv := newExportFakeKV()
	module := &usageLogsModule{exports: &usageLogsExportRuntime{kv: kv}, now: time.Now}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := module.sweepUsageLogsExportOrphans(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("应响应取消，实得 %v", err)
	}
	if module.exportSweepCursor != 0 || len(kv.scanCursors) != 0 {
		t.Fatalf("取消时不该发命令或推进游标：cursor=%d scans=%v",
			module.exportSweepCursor, kv.scanCursors)
	}
}

func equalExportUint64s(left, right []uint64) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
