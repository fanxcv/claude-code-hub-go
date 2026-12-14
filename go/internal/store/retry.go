package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// 本文件是写语句的**重试策略唯一实现**：哪些错误值得再发一次、退避多久、怎么被打断。
//
// 调用方（结算与输家成本累加）各自只做一层重试：这里不再被包在别人的重试里，
// 否则一次瞬时抖动会放大成 3×3 次往返，把响应尾链拖到超时。

// writeAttempts 是单条语句的尝试上限（含首次）。
const writeAttempts = 3

// writeBackoff 是第 attempt 次失败后的等待：50ms × 次数，与 terminal 的默认退避同量级。
func writeBackoff(attempt int) time.Duration {
	return time.Duration(50*(attempt+1)) * time.Millisecond
}

// IsPermanentError 报告 err 是否属于「同一语句再发一次也不会成功」的类别。
//
// 判据是 PostgreSQL 的 SQLSTATE **类别**而不是错误文本：22（数据异常，如 numeric/jsonb 转型
// 失败）、23（约束违反）、42（语法或访问规则）都是这次输入或模式本身的问题，重试只会把
// 同一笔失败写三遍。连接类（08/57）、序列化与死锁（40）、资源不足（53）属于瞬时；其余
// 未知错误一律按瞬时处理——宁可多试一次，也不要漏掉一次本可成功的写入。
func IsPermanentError(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || len(pgErr.Code) < 2 {
		return false
	}
	switch pgErr.Code[:2] {
	case "22", "23", "42":
		return true
	}
	return false
}

// execWithRetry 以 writeAttempts 与可取消退避执行一条写语句。
//
// 永久错误立即放弃（见 IsPermanentError），瞬时错误重试到上限；上下文结束时立刻返回，
// 不把一次已放弃的请求拖在退避里。调用方拿到的是原始错误（不吞错）。
func execWithRetry(ctx context.Context, pool *Pool, query string, args ...any) error {
	lastErr := error(nil)
	for attempt := 0; attempt < writeAttempts; attempt++ {
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			lastErr = err
			if IsPermanentError(err) || attempt == writeAttempts-1 {
				return err
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("store: 等待重试时上下文结束: %w", ctx.Err())
			case <-time.After(writeBackoff(attempt)):
			}
			continue
		}
		return nil
	}
	return lastErr
}
