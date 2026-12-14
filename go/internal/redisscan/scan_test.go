package redisscan

import (
	"context"
	"errors"
	"testing"
)

type scanPage struct {
	keys []string
	next uint64
}

type scanScript struct {
	pages    map[uint64]scanPage
	calls    int
	countSum int64
	onCall   func(cursor uint64)
}

func (script *scanScript) command(
	ctx context.Context, cursor uint64, _ string, count int64,
) ([]string, uint64, error) {
	if err := ctx.Err(); err != nil {
		return nil, cursor, err
	}
	script.calls++
	script.countSum += count
	if script.onCall != nil {
		script.onCall(cursor)
	}
	page := script.pages[cursor]
	return page.keys, page.next, nil
}

func TestPageCommandAndVolumeBudget(t *testing.T) {
	script := &scanScript{pages: map[uint64]scanPage{}}
	for cursor := uint64(0); cursor < 100; cursor++ {
		script.pages[cursor] = scanPage{next: cursor + 1}
	}
	keys, next, err := Page(context.Background(), script.command, 0, "*", Budget{
		Count: 64, MaxCommands: 8, MaxKeys: 100,
	})
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("低命中页不该凭空产生键: %v", keys)
	}
	if script.calls != 8 {
		t.Fatalf("单轮命令数应为 8，实得 %d", script.calls)
	}
	if script.countSum != 8*64 {
		t.Fatalf("单轮处理量应为 512，实得 %d", script.countSum)
	}
	if next != 8 {
		t.Fatalf("应返回续扫游标 8，实得 %d", next)
	}
}

func TestPageContinuesCursorToEnd(t *testing.T) {
	script := &scanScript{pages: map[uint64]scanPage{
		0: {keys: []string{"a"}, next: 3},
		3: {keys: []string{"b"}, next: 5},
		5: {keys: []string{"c"}, next: 0},
	}}
	var seen []string
	cursor := uint64(0)
	for round := 0; round < 5; round++ {
		keys, next, err := Page(context.Background(), script.command, cursor, "*", Budget{
			Count: 64, MaxCommands: 1, MaxKeys: 100,
		})
		if err != nil {
			t.Fatalf("第 %d 轮扫描失败: %v", round, err)
		}
		seen = append(seen, keys...)
		cursor = next
		if cursor == 0 {
			break
		}
	}
	if len(seen) != 3 || seen[0] != "a" || seen[1] != "b" || seen[2] != "c" {
		t.Fatalf("跨轮续扫应覆盖全部键，实得 %v", seen)
	}
	if cursor != 0 {
		t.Fatalf("末尾游标应归零，实得 %d", cursor)
	}
	if script.calls != 3 {
		t.Fatalf("三轮应各发一条命令，实得 %d", script.calls)
	}
}

func TestPageKeepsWholeBatchAtKeyLimit(t *testing.T) {
	script := &scanScript{pages: map[uint64]scanPage{}}
	for cursor := uint64(0); cursor < 10; cursor++ {
		script.pages[cursor] = scanPage{
			keys: []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"},
			next: cursor + 1,
		}
	}
	keys, next, err := Page(context.Background(), script.command, 0, "*", Budget{
		Count: 64, MaxCommands: 8, MaxKeys: 15,
	})
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	if script.calls != 2 {
		t.Fatalf("达到键数上限后应停发命令，实得 %d 条", script.calls)
	}
	if len(keys) != 20 {
		t.Fatalf("最后一页整批保留（不截断），应为 20 个键，实得 %d", len(keys))
	}
	if next != 2 {
		t.Fatalf("游标应推进到 2，实得 %d", next)
	}
}

func TestPageCancelKeepsCursor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	script := &scanScript{pages: map[uint64]scanPage{
		0: {keys: []string{"a"}, next: 1},
		1: {keys: []string{"b"}, next: 0},
	}, onCall: func(cursor uint64) {
		if cursor == 0 {
			cancel()
		}
	}}

	keys, next, err := Page(ctx, script.command, 0, "*", Budget{
		Count: 64, MaxCommands: 8, MaxKeys: 15,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("应响应取消，实得 %v", err)
	}
	if script.calls != 1 {
		t.Fatalf("取消后不该再发命令，实得 %d", script.calls)
	}
	if next != 0 || len(keys) != 0 {
		t.Fatalf("取消时不推进游标也不返回半页键：next=%d keys=%v", next, keys)
	}
}

func TestPageZeroBudgetIssuesNoCommand(t *testing.T) {
	script := &scanScript{pages: map[uint64]scanPage{0: {keys: []string{"a"}, next: 1}}}
	keys, next, err := Page(context.Background(), script.command, 7, "*", Budget{})
	if err != nil || len(keys) != 0 || next != 7 || script.calls != 0 {
		t.Fatalf("零预算应原样返回且不发命令：keys=%v next=%d calls=%d err=%v",
			keys, next, script.calls, err)
	}
}
