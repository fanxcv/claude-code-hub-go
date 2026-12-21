package gate

import (
	"context"
	"testing"
)

// BenchmarkBudgetDefaultReserveRelease 量进程级默认预算的预留/释放热路径。
//
// 默认预算的上限解析发生在构造期，Reserve/Release 只做锁内记账与 FIFO 维护；
// 改动前每次操作都会在锁内重新解析环境配置（config.LoadEnv）。
func BenchmarkBudgetDefaultReserveRelease(b *testing.B) {
	budget := DefaultBudget()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lease, err := budget.Reserve(ctx, 1024)
		if err != nil {
			b.Fatalf("预留失败: %v", err)
		}
		lease.Release()
	}
}

// BenchmarkBudgetDefaultSnapshot 量默认预算快照读取：同样不得重复解析环境配置。
func BenchmarkBudgetDefaultSnapshot(b *testing.B) {
	budget := DefaultBudget()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if snapshot := budget.Snapshot(); snapshot.Limit <= 0 {
			b.Fatalf("默认预算上限应为正: %+v", snapshot)
		}
	}
}

// BenchmarkBudgetInjectedReserveRelease 是对照组：固定注入的上限，不含环境解析。
func BenchmarkBudgetInjectedReserveRelease(b *testing.B) {
	budget := NewBudget(func() int { return defaultGlobalPrebufferBytes })
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lease, err := budget.Reserve(ctx, 1024)
		if err != nil {
			b.Fatalf("预留失败: %v", err)
		}
		lease.Release()
	}
}
