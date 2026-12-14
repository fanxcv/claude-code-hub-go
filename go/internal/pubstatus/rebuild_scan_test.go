package pubstatus

import (
	"context"
	"errors"
	"testing"

	"github.com/redis/go-redis/v9"
)

// 本文件用真实 Scan 适配器统计 SCAN 命令数：低命中时单轮命令条数与单命令 COUNT
// 都在预算内，取消后不再发命令。

type projectionScanFakeClient struct {
	redis.UniversalClient
	commands int
	onScan   func(cursor uint64)
}

func (client *projectionScanFakeClient) Scan(
	_ context.Context, cursor uint64, _ string, _ int64,
) *redis.ScanCmd {
	client.commands++
	if client.onScan != nil {
		client.onScan(cursor)
	}
	return redis.NewScanCmdResult(nil, cursor+1, nil)
}

func TestProjectionRedisScanCommandBudget(t *testing.T) {
	client := &projectionScanFakeClient{}
	store := &redisProjectionRedis{client: client}

	keys, next, err := store.Scan(context.Background(), 0, "*", 100)
	if err != nil {
		t.Fatalf("扫描失败: %v", err)
	}
	if client.commands != projectionScanMaxCommands {
		t.Fatalf("单轮命令数应为 %d，实得 %d", projectionScanMaxCommands, client.commands)
	}
	if len(keys) != 0 {
		t.Fatalf("低命中页不该凭空产生键: %v", keys)
	}
	if next != uint64(projectionScanMaxCommands) {
		t.Fatalf("游标应推进到 %d，实得 %d", projectionScanMaxCommands, next)
	}
}

func TestProjectionRedisScanCancelBetweenCommands(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &projectionScanFakeClient{onScan: func(cursor uint64) {
		if cursor == 0 {
			cancel()
		}
	}}
	store := &redisProjectionRedis{client: client}

	keys, next, err := store.Scan(ctx, 0, "*", 100)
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
