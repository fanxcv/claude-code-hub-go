package forward

import (
	"bytes"
	"crypto/sha256"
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

// 本文件只消费上游 Codex 明确上报的额度窗口（x-codex-primary/secondary-* 响应头与
// codex.rate_limits 事件），并在额度临近耗尽时限制同账号并发、满额时跳过候选：
//   - 只用有限合法数值与明确窗口；普通 429、错误文案或无效值都不推断额度。
//   - 作用域按 provider、凭据、目标服务隔离，窗口按窗口时长分域；不记录原值与凭据。
//   - 状态有界、并发安全、可过期；额度重置后旧信息自动丢弃。
//   - 不改本地配额与计费，只影响拨号前的候选准入。

const (
	quotaNearPercent        = 95.0
	quotaFullPercent        = 100.0
	quotaMaxWindowMinutes   = 525600 // 一年，拒绝明显失真的窗口
	quotaNoResetTTL         = 5 * time.Minute
	quotaFullRevalidateTTL  = 5 * time.Minute // 满额读数超过此时长未刷新即降级为单探针
	quotaResetSlack         = time.Minute
	quotaMaxScopes          = 1024
	quotaMaxWindows         = 2
	quotaScanBytes          = 64 << 10
	quotaDefaultMessageHint = "请稍后重试"
)

type quotaRejectCode string

const (
	quotaRejectFull     quotaRejectCode = "quota_full"
	quotaRejectNearBusy quotaRejectCode = "quota_near_busy"
)

type quotaScopeKey struct {
	providerID     int64
	providerType   convert.ProviderType
	serviceHash    [32]byte
	credentialHash [32]byte
}

type quotaWindow struct {
	spanMinutes  int64
	usedPercent  float64
	resetsAt     time.Time
	observedAt   time.Time
	expiresAt    time.Time
	allowed      *bool
	limitReached *bool
}

// exhausted 判定窗口是否满额：上游显式给出 allowed/limit_reached 时以显式字段为准，
// 缺省才回退 used_percent 阈值。
func (w quotaWindow) exhausted() bool {
	if w.limitReached != nil {
		return *w.limitReached
	}
	if w.allowed != nil {
		return !*w.allowed
	}
	return w.usedPercent >= quotaFullPercent
}

// explicitlyClear 表示上游明确未触限（allowed=true 或 limit_reached=false），
// 此时即便 used_percent 已达 100 也不按满额或临界处理。
func (w quotaWindow) explicitlyClear() bool {
	if w.limitReached != nil {
		return !*w.limitReached
	}
	return w.allowed != nil && *w.allowed
}

type quotaEntry struct {
	windows  []quotaWindow
	active   int
	lastSeen time.Time
}

func (e *quotaEntry) prune(now time.Time) {
	if len(e.windows) == 0 {
		return
	}
	kept := e.windows[:0]
	for _, window := range e.windows {
		if now.Before(window.expiresAt) {
			kept = append(kept, window)
		}
	}
	e.windows = kept
}

type quotaState struct {
	mu      sync.Mutex
	entries map[quotaScopeKey]*quotaEntry
}

func newQuotaState() *quotaState {
	return &quotaState{entries: make(map[quotaScopeKey]*quotaEntry, 16)}
}

var defaultQuotaState = newQuotaState()

func (s *quotaState) entryLocked(key quotaScopeKey, now time.Time) *quotaEntry {
	if entry, ok := s.entries[key]; ok {
		entry.prune(now)
		entry.lastSeen = now
		return entry
	}
	if len(s.entries) >= quotaMaxScopes {
		s.evictLocked(now)
	}
	if len(s.entries) >= quotaMaxScopes {
		return nil
	}
	entry := &quotaEntry{lastSeen: now}
	s.entries[key] = entry
	return entry
}

func (s *quotaState) evictLocked(now time.Time) {
	for key, entry := range s.entries {
		entry.prune(now)
		if entry.active <= 0 && len(entry.windows) == 0 {
			delete(s.entries, key)
		}
	}
	for len(s.entries) >= quotaMaxScopes {
		var victim quotaScopeKey
		var oldest time.Time
		found := false
		for key, entry := range s.entries {
			if entry.active > 0 {
				continue
			}
			if !found || entry.lastSeen.Before(oldest) {
				victim, oldest, found = key, entry.lastSeen, true
			}
		}
		if !found {
			return
		}
		delete(s.entries, victim)
	}
}

func (s *quotaState) admit(
	key quotaScopeKey,
	now time.Time,
	clock func() time.Time,
) (*quotaTicket, quotaRejectCode, time.Time, bool) {
	if clock == nil {
		clock = time.Now
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entryLocked(key, now)
	if entry == nil {
		// 状态表已满且全部在途：fail open，不阻塞普通请求。
		return nil, "", time.Time{}, false
	}
	var near, full bool
	var latestReset time.Time
	fullResetKnown := true
	for _, window := range entry.windows {
		if window.exhausted() {
			if window.observedAt.Add(quotaFullRevalidateTTL).After(now) {
				full = true
				if window.resetsAt.IsZero() {
					fullResetKnown = false
				} else if window.resetsAt.After(latestReset) {
					latestReset = window.resetsAt
				}
				continue
			}
			// 满额读数超过复核时长未刷新：降级为临界，仅放行单个在途探针重新观测。
			near = true
			continue
		}
		if !window.explicitlyClear() && window.usedPercent >= quotaNearPercent {
			near = true
		}
	}
	if full {
		return nil, quotaRejectFull, latestReset, fullResetKnown && !latestReset.IsZero()
	}
	if near && entry.active >= 1 {
		return nil, quotaRejectNearBusy, time.Time{}, false
	}
	entry.active++
	return &quotaTicket{state: s, key: key, now: clock}, "", time.Time{}, false
}

func (s *quotaState) release(key quotaScopeKey, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[key]
	if entry == nil {
		return
	}
	if entry.active > 0 {
		entry.active--
	}
	entry.prune(now)
	entry.lastSeen = now
	if entry.active == 0 && len(entry.windows) == 0 {
		delete(s.entries, key)
	}
}

func (s *quotaState) observe(key quotaScopeKey, readings []quotaWindow, now time.Time) {
	if len(readings) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entryLocked(key, now)
	if entry == nil {
		return
	}
	for _, reading := range readings {
		if !now.Before(reading.expiresAt) {
			continue
		}
		replaced := false
		for i := range entry.windows {
			if entry.windows[i].spanMinutes == reading.spanMinutes {
				entry.windows[i] = reading
				replaced = true
				break
			}
		}
		if replaced {
			continue
		}
		if len(entry.windows) < quotaMaxWindows {
			entry.windows = append(entry.windows, reading)
			continue
		}
		victim := 0
		for i := 1; i < len(entry.windows); i++ {
			if entry.windows[i].expiresAt.Before(entry.windows[victim].expiresAt) {
				victim = i
			}
		}
		entry.windows[victim] = reading
	}
	entry.lastSeen = now
}

type quotaTicket struct {
	state *quotaState
	key   quotaScopeKey
	now   func() time.Time
	once  sync.Once
}

func (t *quotaTicket) release() {
	if t == nil {
		return
	}
	t.once.Do(func() { t.state.release(t.key, t.now()) })
}

func (t *quotaTicket) bindStream(stream *streamAttempt) {
	if t == nil {
		return
	}
	if stream == nil || stream.Source == nil {
		t.release()
		return
	}
	stream.Source = &quotaReleaseBody{ReadCloser: stream.Source, release: t.release}
}

type quotaReleaseBody struct {
	io.ReadCloser
	release func()
}

func (b *quotaReleaseBody) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}

func quotaEligible(provider Provider) bool {
	return provider.Type == convert.ProviderCodex
}

func quotaActiveLimitIsOwn(name string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "-", "_")
	return normalized == "" || normalized == "codex"
}

func quotaScopeKeyForPlan(provider Provider, plan *Plan) (quotaScopeKey, bool) {
	if !quotaEligible(provider) {
		return quotaScopeKey{}, false
	}
	baseURL := ""
	if plan != nil && plan.planInput != nil {
		baseURL = strings.TrimSpace(plan.planInput.Target.Endpoint.URL)
	}
	if baseURL == "" {
		baseURL = strings.TrimSpace(provider.URL)
	}
	if baseURL == "" && plan != nil {
		baseURL = strings.TrimSpace(plan.URL)
	}
	baseURL = strings.TrimRight(baseURL, "/")
	if baseURL == "" {
		return quotaScopeKey{}, false
	}
	return quotaScopeKey{
		providerID:     provider.ID,
		providerType:   provider.Type,
		serviceHash:    sha256.Sum256([]byte(baseURL)),
		credentialHash: sha256.Sum256([]byte(provider.Key)),
	}, true
}

func parseQuotaUsedPercent(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	used, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(used) || math.IsInf(used, 0) || used < 0 || used > quotaFullPercent {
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

func newQuotaWindow(now time.Time, spanMinutes int64, used float64, resetsAt time.Time) quotaWindow {
	expiresAt := now.Add(quotaNoResetTTL)
	if !resetsAt.IsZero() {
		expiresAt = resetsAt
	}
	return quotaWindow{
		spanMinutes: spanMinutes,
		usedPercent: used,
		resetsAt:    resetsAt,
		observedAt:  now,
		expiresAt:   expiresAt,
	}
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
		windows = append(windows, newQuotaWindow(now, minutes, used, resetsAt))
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
		if math.IsNaN(used) || math.IsInf(used, 0) || used < 0 || used > quotaFullPercent {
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
		window := newQuotaWindow(now, item.WindowMinutes, used, resetsAt)
		window.allowed = event.RateLimits.Allowed
		window.limitReached = event.RateLimits.LimitReached
		windows = append(windows, window)
	}
	return windows
}

func quotaRejectionMessage(reason quotaRejectCode, resetsAt time.Time, resetKnown bool) string {
	switch reason {
	case quotaRejectFull:
		if resetKnown && !resetsAt.IsZero() {
			return "上游额度已用尽，预计于 " + resetsAt.UTC().Format(time.RFC3339) + " 重置后可重试"
		}
		return "上游额度已用尽，" + quotaDefaultMessageHint
	case quotaRejectNearBusy:
		return "上游额度临近上限，当前并发受限，" + quotaDefaultMessageHint
	default:
		return "上游额度受限，" + quotaDefaultMessageHint
	}
}

func newQuotaRejectionFailure(
	plan *Plan,
	provider Provider,
	endpoint Endpoint,
	attempt int,
	reason quotaRejectCode,
	resetsAt time.Time,
	resetKnown bool,
) *Failure {
	endpointURL := ""
	if plan != nil {
		endpointURL = plan.URL
	}
	if endpointURL == "" {
		endpointURL = endpoint.URL
	}
	return &Failure{
		Category:     CategoryProviderSaturated,
		Internal:     true,
		ProviderID:   provider.ID,
		ProviderName: provider.Name,
		EndpointID:   endpoint.ID,
		EndpointURL:  endpointURL,
		Attempt:      attempt,
		Message:      quotaRejectionMessage(reason, resetsAt, resetKnown),
	}
}

func (d Deps) admitQuota(plan *Plan, provider Provider, endpoint Endpoint, attempt int) (*quotaTicket, quotaRejectCode, *Failure) {
	if !quotaEligible(provider) {
		return nil, "", nil
	}
	key, ok := quotaScopeKeyForPlan(provider, plan)
	if !ok {
		return nil, "", nil
	}
	clock := d.now
	ticket, reason, resetsAt, resetKnown := defaultQuotaState.admit(key, clock(), clock)
	if reason == "" {
		return ticket, "", nil
	}
	return nil, reason, newQuotaRejectionFailure(plan, provider, endpoint, attempt, reason, resetsAt, resetKnown)
}

func (d Deps) observeQuotaHeadersFor(provider Provider, plan *Plan, header http.Header) {
	if !quotaEligible(provider) {
		return
	}
	key, ok := quotaScopeKeyForPlan(provider, plan)
	if !ok {
		return
	}
	now := d.now()
	if windows := parseQuotaHeaderWindows(header, now); len(windows) > 0 {
		defaultQuotaState.observe(key, windows, now)
	}
}

func (d Deps) observeQuotaResponse(plan *Plan, provider Provider, response *dial.Response) {
	if response == nil || !quotaEligible(provider) {
		return
	}
	d.observeQuotaHeadersFor(provider, plan, response.Header)
	if response.StatusCode < 200 || response.StatusCode >= 300 || response.Body == nil {
		return
	}
	key, ok := quotaScopeKeyForPlan(provider, plan)
	if !ok {
		return
	}
	response.Body = newQuotaTapBody(response.Body, defaultQuotaState, key, d.now)
}

type quotaTapBody struct {
	source io.ReadCloser
	state  *quotaState
	key    quotaScopeKey
	now    func() time.Time

	mu      sync.Mutex
	buf     []byte
	scanned int
	done    bool
	closed  bool
}

func newQuotaTapBody(source io.ReadCloser, state *quotaState, key quotaScopeKey, now func() time.Time) *quotaTapBody {
	if now == nil {
		now = time.Now
	}
	return &quotaTapBody{source: source, state: state, key: key, now: now}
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
	if len(readings) > 0 {
		b.state.observe(b.key, readings, b.now())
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
