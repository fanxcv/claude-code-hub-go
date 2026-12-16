// Package transportstatstest 提供 transportstats 快照的测试读取助手。
//
// 快照是嵌套 map，各接点的定向测试都要按路径读累计值；集中一处，避免每个包各写一份
// 相同的断言代码。
package transportstatstest

import "testing"

// AssertDelta 断言 after 相对 before 的增量恰好是 want。
func AssertDelta(t *testing.T, before, after map[string]any, want uint64, path ...string) {
	t.Helper()
	got := value(t, after, path...) - value(t, before, path...)
	if got != want {
		t.Fatalf("%v 的增量应为 %d，实际 %d", path, want, got)
	}
}

func value(t *testing.T, snapshot map[string]any, path ...string) uint64 {
	t.Helper()
	var node any = snapshot
	for _, key := range path {
		fields, ok := node.(map[string]any)
		if !ok {
			t.Fatalf("路径 %v 的 %q 父节点不是 map，得到 %T", path, key, node)
		}
		node, ok = fields[key]
		if !ok {
			t.Fatalf("路径 %v 缺少键 %q", path, key)
		}
	}
	value, ok := node.(uint64)
	if !ok {
		t.Fatalf("路径 %v 应为 uint64，得到 %T", path, node)
	}
	return value
}
