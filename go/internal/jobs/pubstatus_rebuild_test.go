package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/pubstatus"
)

// 本文件钉住重建提示扫描的跨轮续扫：每轮从上次游标继续，扫描失败不推进，
// 一圈走完归零；游标只影响「何时看到提示」，不参与提示的删除。

type rebuildHintPage struct {
	keys []string
	next uint64
}

type rebuildHintFakeRedis struct {
	pages     map[uint64]rebuildHintPage
	cursors   []uint64
	scanErrAt map[uint64]error
	deleted   []string
}

func newRebuildHintFakeRedis() *rebuildHintFakeRedis {
	return &rebuildHintFakeRedis{
		pages:     map[uint64]rebuildHintPage{},
		scanErrAt: map[uint64]error{},
	}
}

func (fake *rebuildHintFakeRedis) Ready(context.Context) bool { return true }

func (fake *rebuildHintFakeRedis) Get(context.Context, string) (string, bool) { return "", false }

func (fake *rebuildHintFakeRedis) PTTL(context.Context, string) (time.Duration, error) {
	return -2, nil
}

func (fake *rebuildHintFakeRedis) SetEX(context.Context, string, string, time.Duration) error {
	return nil
}

func (fake *rebuildHintFakeRedis) SetPX(context.Context, string, string, time.Duration) error {
	return nil
}

func (fake *rebuildHintFakeRedis) Set(context.Context, string, string) error { return nil }

func (fake *rebuildHintFakeRedis) Del(_ context.Context, keys ...string) error {
	fake.deleted = append(fake.deleted, keys...)
	return nil
}

func (fake *rebuildHintFakeRedis) AcquireLock(context.Context, string, string, int) (bool, error) {
	return true, nil
}

func (fake *rebuildHintFakeRedis) ReleaseLock(context.Context, string, string) error { return nil }

func (fake *rebuildHintFakeRedis) HGetAll(context.Context, string) (map[string]string, error) {
	return nil, nil
}

func (fake *rebuildHintFakeRedis) Scan(
	ctx context.Context, cursor uint64, _ string, _ int,
) ([]string, uint64, error) {
	if err := ctx.Err(); err != nil {
		return nil, cursor, err
	}
	fake.cursors = append(fake.cursors, cursor)
	if err := fake.scanErrAt[cursor]; err != nil {
		return nil, cursor, err
	}
	page := fake.pages[cursor]
	return page.keys, page.next, nil
}

func rebuildHintKey(intervalMinutes, rangeHours string) string {
	return pubstatus.PublicStatusRedisPrefix + ":rebuild-hint:" + intervalMinutes + "m:" + rangeHours + "h"
}

func rebuildTargetPresent(targets []publicStatusRebuildTarget, intervalMinutes, rangeHours int) bool {
	for _, target := range targets {
		if target.intervalMinutes == intervalMinutes && target.rangeHours == rangeHours {
			return true
		}
	}
	return false
}

func TestPublicStatusRebuildHintScanContinuesAcrossRounds(t *testing.T) {
	fake := newRebuildHintFakeRedis()
	firstHint := rebuildHintKey("5", "24")
	secondHint := rebuildHintKey("10", "48")
	fake.pages[0] = rebuildHintPage{keys: []string{firstHint}, next: 7}
	fake.pages[7] = rebuildHintPage{keys: []string{secondHint}, next: 0}
	task := &PublicStatusRebuild{redis: fake}

	targets := task.collectTargets(context.Background())
	if !rebuildTargetPresent(targets, 5, 24) || rebuildTargetPresent(targets, 10, 48) {
		t.Fatalf("第一轮应只看到第一页提示: %+v", targets)
	}
	if task.hintCursor != 7 {
		t.Fatalf("第一轮后游标应为 7，实得 %d", task.hintCursor)
	}

	targets = task.collectTargets(context.Background())
	if rebuildTargetPresent(targets, 5, 24) || !rebuildTargetPresent(targets, 10, 48) {
		t.Fatalf("第二轮应只看到第二页提示: %+v", targets)
	}
	if task.hintCursor != 0 {
		t.Fatalf("一圈走完游标应归零，实得 %d", task.hintCursor)
	}

	targets = task.collectTargets(context.Background())
	if !rebuildTargetPresent(targets, 5, 24) {
		t.Fatalf("第三轮应从头再扫到第一页: %+v", targets)
	}
	wantCursors := []uint64{0, 7, 0}
	if len(fake.cursors) != len(wantCursors) {
		t.Fatalf("扫描游标应为 %v，实得 %v", wantCursors, fake.cursors)
	}
	for index := range wantCursors {
		if fake.cursors[index] != wantCursors[index] {
			t.Fatalf("扫描游标应为 %v，实得 %v", wantCursors, fake.cursors)
		}
	}
	if len(fake.deleted) != 0 {
		t.Fatalf("收集目标不该删除提示键，实得 %v", fake.deleted)
	}
}

func TestPublicStatusRebuildHintScanRetriesPageOnError(t *testing.T) {
	fake := newRebuildHintFakeRedis()
	hint := rebuildHintKey("5", "24")
	fake.pages[7] = rebuildHintPage{keys: []string{hint}, next: 0}
	fake.scanErrAt[7] = errors.New("redis: scan failed")
	task := &PublicStatusRebuild{redis: fake, hintCursor: 7}

	if targets := task.collectTargets(context.Background()); len(targets) != 0 {
		t.Fatalf("扫描失败时不该从损坏页得到目标: %+v", targets)
	}
	if task.hintCursor != 7 {
		t.Fatalf("扫描失败不该推进游标，实得 %d", task.hintCursor)
	}

	delete(fake.scanErrAt, 7)
	targets := task.collectTargets(context.Background())
	if !rebuildTargetPresent(targets, 5, 24) {
		t.Fatalf("恢复后应重试同一页并看到提示: %+v", targets)
	}
	if task.hintCursor != 0 {
		t.Fatalf("恢复后应推进到 0，实得 %d", task.hintCursor)
	}
	if len(fake.cursors) != 2 || fake.cursors[0] != 7 || fake.cursors[1] != 7 {
		t.Fatalf("失败页应以原游标重试，实得 %v", fake.cursors)
	}
}
