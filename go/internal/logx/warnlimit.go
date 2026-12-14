package logx

import (
	"sync/atomic"
	"time"
)

// WarnLimiter 让同一原因的告警每个窗口最多一条。
//
// 并发下由 CAS 决出唯一放行者：调用方不能先判断再写日志，否则同一窗口会漏出多条。
// 实例级即可——每条进程各自限频，不依赖共享存储。
type WarnLimiter struct {
	window time.Duration
	last   atomic.Int64
}

// NewWarnLimiter 建一个窗口为 window 的限频器；window 必须为正。
func NewWarnLimiter(window time.Duration) *WarnLimiter {
	if window <= 0 {
		panic("logx: WarnLimiter window 必须为正")
	}
	return &WarnLimiter{window: window}
}

// Allow 报告本次是否放行，放行时记录 now。
//
// now 由调用方传入：测试要能推进窗口验证「跨窗口恢复」，生产传 time.Now()。
func (l *WarnLimiter) Allow(now time.Time) bool {
	at := now.UnixNano()
	previous := l.last.Load()
	if previous != 0 && at-previous < int64(l.window) {
		return false
	}
	return l.last.CompareAndSwap(previous, at)
}
