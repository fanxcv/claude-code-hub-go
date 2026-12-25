package forward

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
)

// 本文件只观察上游 Codex 明确上报的额度窗口（x-codex-primary/secondary-* 响应头与
// codex.rate_limits 事件），仅写诊断日志，不拦截、不限流、不参与选路与计费：
//   - 只用有限合法数值与明确窗口；普通 429、错误文案或无效值都不推断额度。
//   - 不记录原值与凭据。

const (
	quotaMaxUsedPercent   = 100.0
	quotaMaxWindowMinutes = 525600 // 一年，拒绝明显失真的窗口
	quotaResetSlack       = time.Minute
	quotaScanBytes        = 64 << 10
	quotaInfoLogPercent   = 95.0
)

type quotaWindow struct {
	spanMinutes  int64
	usedPercent  float64
	resetsAt     time.Time
	allowed      *bool
	limitReached *bool
}

func quotaEligible(provider Provider) bool {
	return provider.Type == convert.ProviderCodex
}

func quotaActiveLimitIsOwn(name string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "-", "_")
	return normalized == "" || normalized == "codex"
}

func parseQuotaUsedPercent(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	used, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 || used > quotaMaxUsedPercent {
		return 0, false
	}
	return used, true
}

func validQuotaWindowMinutes(minutes int64) bool {
	return minutes > 0 && minutes <= quotaMaxWindowMinutes
}

func quotaWindowReset(
	now time.Time,
	spanMinutes int64,
	resetAtRaw int64,
	hasResetAt bool,
	resetAfterRaw int64,
	hasResetAfter bool,
) (time.Time, bool) {
	maxAhead := time.Duration(spanMinutes)*time.Minute + quotaResetSlack
	if hasResetAt && resetAtRaw > 0 {
		at := time.Unix(resetAtRaw, 0)
		if !at.After(now) {
			return time.Time{}, true
		}
		if at.Sub(now) <= maxAhead {
			return at, false
		}
	}
	if hasResetAfter && resetAfterRaw > 0 {
		after := time.Duration(resetAfterRaw) * time.Second
		if after <= maxAhead {
			return now.Add(after), false
		}
	}
	return time.Time{}, false
}

func parseOptionalInt64(raw string) (int64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

func parseQuotaHeaderWindows(header http.Header, now time.Time) []quotaWindow {
	if header == nil || !quotaActiveLimitIsOwn(header.Get("x-codex-active-limit")) {
		return nil
	}
	var windows []quotaWindow
	for _, slot := range []string{"primary", "secondary"} {
		prefix := "x-codex-" + slot + "-"
		used, ok := parseQuotaUsedPercent(header.Get(prefix + "used-percent"))
		if !ok {
			continue
		}
		minutes, err := strconv.ParseInt(strings.TrimSpace(header.Get(prefix+"window-minutes")), 10, 64)
		if err != nil || !validQuotaWindowMinutes(minutes) {
			continue
		}
		resetAt, hasResetAt := parseOptionalInt64(header.Get(prefix + "reset-at"))
		resetAfter, hasResetAfter := parseOptionalInt64(header.Get(prefix + "reset-after-seconds"))
		resetsAt, stale := quotaWindowReset(now, minutes, resetAt, hasResetAt, resetAfter, hasResetAfter)
		if stale {
			continue
		}
		windows = append(windows, quotaWindow{spanMinutes: minutes, usedPercent: used, resetsAt: resetsAt})
	}
	return windows
}

type quotaEventWindow struct {
	UsedPercent       *float64 `json:"used_percent"`
	WindowMinutes     int64    `json:"window_minutes"`
	ResetAt           int64    `json:"reset_at"`
	ResetAfterSeconds int64    `json:"reset_after_seconds"`
}

func parseQuotaEventWindows(data []byte, now time.Time) []quotaWindow {
	var event struct {
		Type             string `json:"type"`
		MeteredLimitName string `json:"metered_limit_name"`
		RateLimits       *struct {
			Allowed      *bool             `json:"allowed"`
			LimitReached *bool             `json:"limit_reached"`
			Primary      *quotaEventWindow `json:"primary"`
			Secondary    *quotaEventWindow `json:"secondary"`
		} `json:"rate_limits"`
	}
	if err := json.Unmarshal(data, &event); err != nil || event.Type != "codex.rate_limits" || event.RateLimits == nil {
		return nil
	}
	if !quotaActiveLimitIsOwn(event.MeteredLimitName) {
		return nil
	}
	var windows []quotaWindow
	for _, item := range []*quotaEventWindow{event.RateLimits.Primary, event.RateLimits.Secondary} {
		if item == nil || item.UsedPercent == nil {
			continue
		}
		used := *item.UsedPercent
		if math.IsNaN(used) || math.IsInf(used, 0) || used < 0 || used > quotaMaxUsedPercent {
			continue
		}
		if !validQuotaWindowMinutes(item.WindowMinutes) {
			continue
		}
		resetsAt, stale := quotaWindowReset(
			now, item.WindowMinutes,
			item.ResetAt, item.ResetAt > 0,
			item.ResetAfterSeconds, item.ResetAfterSeconds > 0,
		)
		if stale {
			continue
		}
		windows = append(windows, quotaWindow{
			spanMinutes:  item.WindowMinutes,
			usedPercent:  used,
			resetsAt:     resetsAt,
			allowed:      event.RateLimits.Allowed,
			limitReached: event.RateLimits.LimitReached,
		})
	}
	return windows
}

func (d Deps) logQuotaObservation(provider Provider, windows []quotaWindow) {
	if len(windows) == 0 {
		return
	}
	observed := make([]map[string]any, 0, len(windows))
	high := false
	for _, window := range windows {
		if window.usedPercent >= quotaInfoLogPercent {
			high = true
		}
		entry := map[string]any{
			"windowMinutes": window.spanMinutes,
			"usedPercent":   window.usedPercent,
		}
		if !window.resetsAt.IsZero() {
			entry["resetsAt"] = window.resetsAt.UTC().Format(time.RFC3339)
		}
		if window.allowed != nil {
			entry["allowed"] = *window.allowed
		}
		if window.limitReached != nil {
			entry["limitReached"] = *window.limitReached
		}
		observed = append(observed, entry)
	}
	fields := map[string]any{
		"provider_id":   provider.ID,
		"provider_name": provider.Name,
		"windows":       observed,
	}
	if high {
		d.logger().Info("forward: 观察上游额度信号", fields)
		return
	}
	d.logger().Debug("forward: 观察上游额度信号", fields)
}

func (d Deps) observeQuotaHeadersFor(provider Provider, header http.Header) {
	if !quotaEligible(provider) {
		return
	}
	if windows := parseQuotaHeaderWindows(header, d.now()); len(windows) > 0 {
		d.logQuotaObservation(provider, windows)
	}
}

func (d Deps) observeQuotaResponse(plan *Plan, provider Provider, response *dial.Response) {
	if response == nil || !quotaEligible(provider) {
		return
	}
	d.observeQuotaHeadersFor(provider, response.Header)
	if response.StatusCode < 200 || response.StatusCode >= 300 || response.Body == nil {
		return
	}
	response.Body = newQuotaTapBody(response.Body, func(windows []quotaWindow) {
		d.logQuotaObservation(provider, windows)
	}, d.now)
}

type quotaTapBody struct {
	source  io.ReadCloser
	observe func([]quotaWindow)
	now     func() time.Time

	mu      sync.Mutex
	buf     []byte
	scanned int
	done    bool
	closed  bool
}

func newQuotaTapBody(source io.ReadCloser, observe func([]quotaWindow), now func() time.Time) *quotaTapBody {
	if now == nil {
		now = time.Now
	}
	return &quotaTapBody{source: source, observe: observe, now: now}
}

func (b *quotaTapBody) Read(p []byte) (int, error) {
	n, err := b.source.Read(p)
	if n <= 0 {
		return n, err
	}
	var readings []quotaWindow
	b.mu.Lock()
	if !b.done && !b.closed {
		if remaining := quotaScanBytes - b.scanned; remaining > 0 {
			take := n
			if take > remaining {
				take = remaining
			}
			b.buf = append(b.buf, p[:take]...)
			b.scanned += take
		}
		readings = b.scanLocked()
	}
	b.mu.Unlock()
	if len(readings) > 0 && b.observe != nil {
		b.observe(readings)
	}
	return n, err
}

func (b *quotaTapBody) scanLocked() []quotaWindow {
	for {
		index := bytes.IndexByte(b.buf, '\n')
		if index < 0 {
			if b.scanned >= quotaScanBytes || len(b.buf) >= quotaScanBytes {
				b.done = true
				b.buf = nil
			}
			return nil
		}
		line := b.buf[:index]
		b.buf = b.buf[index+1:]
		trimmed := bytes.TrimSpace(line)
		data, ok := bytes.CutPrefix(trimmed, []byte("data:"))
		if !ok {
			continue
		}
		data = bytes.TrimSpace(data)
		if !bytes.Contains(data, []byte(`"codex.rate_limits"`)) {
			continue
		}
		b.done = true
		b.buf = nil
		return parseQuotaEventWindows(data, b.now())
	}
}

func (b *quotaTapBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.done = true
	b.buf = nil
	b.mu.Unlock()
	return b.source.Close()
}
