package guard

import "testing"

// TestProviderRouterCheckpointOriginCopyAndLazyRead 钉住检查点原签发方注入的两条契约：
// 取函数（约束要等鉴权与正文步骤跑完才能算）与副本隔离（不改共享路由器的字段）。
func TestProviderRouterCheckpointOriginCopyAndLazyRead(t *testing.T) {
	router := &ProviderRouter{}
	if got := router.checkpointOriginID(); got != 0 {
		t.Fatalf("未注入时原签发方应为 0，实际 %d", got)
	}
	origin := int64(0)
	selector := router.WithCheckpointOrigin(func() int64 { return origin })
	view, ok := selector.(*ProviderRouter)
	if !ok {
		t.Fatalf("WithCheckpointOrigin 应返回 *ProviderRouter 视图，实际 %T", selector)
	}
	if got := view.checkpointOriginID(); got != 0 {
		t.Fatalf("原签发方应取注入函数的即时值（0），实际 %d", got)
	}
	origin = 7
	if got := view.checkpointOriginID(); got != 7 {
		t.Fatalf("原签发方应为注入函数的即时值 7，实际 %d", got)
	}
	if got := router.checkpointOriginID(); got != 0 {
		t.Fatalf("原视图不得被副本改写，实际 %d", got)
	}
}
