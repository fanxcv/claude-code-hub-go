// Package redisscan 为低命中 SCAN 提供有界分页：单轮命令条数与单命令处理量双上限，
// 续扫游标由调用方保存，跨轮继续同一轮遍历。
package redisscan

import "context"

// Command 对应一次 SCAN 命令：返回本页键与下一条命令的游标，游标 0 表示遍历结束。
type Command func(
	ctx context.Context, cursor uint64, match string, count int64,
) (keys []string, next uint64, err error)

// Budget 是一次分页调用的上界。
//
// Count 是每条 SCAN 的 COUNT（单命令处理量的提示值）；MaxCommands 是本次最多发出的
// 命令条数，合计处理量因此不超过 Count*MaxCommands；MaxKeys 达到后停发新命令，
// 但已返回的键不截断——截断会把这一页剩下的键永久漏掉。
type Budget struct {
	Count       int64
	MaxCommands int
	MaxKeys     int
}

// Page 从 cursor 起最多发 Budget.MaxCommands 条命令，返回本页键与续扫游标。
// 取消或命令失败时返回调用方传入的游标（不推进），下一轮重试同一页。
func Page(
	ctx context.Context, command Command, cursor uint64, match string, budget Budget,
) ([]string, uint64, error) {
	if budget.Count <= 0 || budget.MaxCommands <= 0 || budget.MaxKeys <= 0 {
		return nil, cursor, nil
	}
	start := cursor
	keys := make([]string, 0, budget.MaxKeys)
	for issued := 0; issued < budget.MaxCommands; issued++ {
		if err := ctx.Err(); err != nil {
			return nil, start, err
		}
		batch, next, err := command(ctx, cursor, match, budget.Count)
		if err != nil {
			return nil, start, err
		}
		keys = append(keys, batch...)
		cursor = next
		if cursor == 0 || len(keys) >= budget.MaxKeys {
			break
		}
	}
	return keys, cursor, nil
}
