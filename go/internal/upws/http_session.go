package upws

import (
	"context"
	"io"
	"sync"
	"time"
)

const defaultHTTPSessionPoolSize = 128

// HTTPSessionPoolOptions 是 HTTP 会话级复用池的配置。
type HTTPSessionPoolOptions struct {
	MaxSessions int
	IdleTTL     time.Duration
	Now         func() time.Time
}

// HTTPSessionPool 把 HTTP 侧稳定会话映射到有界的 upws.sessionSlot。
//
// 它只保存哈希后的隔离键、槽位与占用状态，不保存请求上下文或凭据明文；
// 槽位沿用 sessionSlot 的 identityKey、空闲连接与 TTL 定时器。
type HTTPSessionPool struct {
	mu         sync.Mutex
	entries    map[string]*httpSessionEntry
	maxEntries int
	idleTTL    time.Duration
	now        func() time.Time
}

type httpSessionEntry struct {
	slot     *sessionSlot
	busy     bool
	lastUsed time.Time
}

// HTTPSessionLease 是一次会话槽位的独占借用；同一会话并发请求拿不到时回落 HTTP。
type HTTPSessionLease struct {
	pool  *HTTPSessionPool
	entry *httpSessionEntry
	once  sync.Once
}

// NewHTTPSessionPool 构造会话池；零值选项使用小容量与默认空闲 TTL。
func NewHTTPSessionPool(options HTTPSessionPoolOptions) *HTTPSessionPool {
	maxEntries := options.MaxSessions
	if maxEntries <= 0 {
		maxEntries = defaultHTTPSessionPoolSize
	}
	idleTTL := options.IdleTTL
	if idleTTL <= 0 {
		idleTTL = defaultIdleTTL
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &HTTPSessionPool{
		entries:    make(map[string]*httpSessionEntry),
		maxEntries: maxEntries,
		idleTTL:    idleTTL,
		now:        now,
	}
}

// Acquire 独占借用 key 对应的会话槽；key 为空、同会话正被占用或池满且无可淘汰项时返回 false。
func (p *HTTPSessionPool) Acquire(key string) (*HTTPSessionLease, bool) {
	if p == nil || key == "" {
		return nil, false
	}
	now := p.now()
	var stale []*sessionSlot
	p.mu.Lock()
	for entryKey, entry := range p.entries {
		if entry.busy || now.Before(entry.lastUsed.Add(p.idleTTL)) {
			continue
		}
		delete(p.entries, entryKey)
		stale = append(stale, entry.slot)
	}
	if entry, ok := p.entries[key]; ok {
		if entry.busy {
			p.mu.Unlock()
			closeSessionSlots(stale)
			return nil, false
		}
		entry.busy = true
		entry.lastUsed = now
		p.mu.Unlock()
		closeSessionSlots(stale)
		return &HTTPSessionLease{pool: p, entry: entry}, true
	}
	if len(p.entries) >= p.maxEntries {
		oldestKey := ""
		var oldest *httpSessionEntry
		for entryKey, entry := range p.entries {
			if entry.busy {
				continue
			}
			if oldest == nil || entry.lastUsed.Before(oldest.lastUsed) {
				oldestKey, oldest = entryKey, entry
			}
		}
		if oldest == nil {
			p.mu.Unlock()
			closeSessionSlots(stale)
			return nil, false
		}
		delete(p.entries, oldestKey)
		stale = append(stale, oldest.slot)
	}
	entry := &httpSessionEntry{
		slot:     newSessionSlot(p.idleTTL),
		busy:     true,
		lastUsed: now,
	}
	p.entries[key] = entry
	p.mu.Unlock()
	closeSessionSlots(stale)
	return &HTTPSessionLease{pool: p, entry: entry}, true
}

// Context 返回携带本会话槽位的请求上下文：只继承本轮的取消/超时，不把槽位生命周期绑到本轮。
func (l *HTTPSessionLease) Context(ctx context.Context) context.Context {
	if l == nil || l.entry == nil || l.entry.slot == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sessionContextKey{}, l.entry.slot)
}

// WrapBody 让响应体关闭时释放借用；内层 Close 先归还连接槽，再解除会话独占。
// 上游 WS 响应体在读尽干净终态时会提前归还连接与租约，不再等 Close 时序。
func (l *HTTPSessionLease) WrapBody(body io.ReadCloser) io.ReadCloser {
	if l == nil || body == nil {
		return body
	}
	if reader, ok := body.(*frameReader); ok {
		reader.bindLease(l)
	}
	return &leaseReadCloser{ReadCloser: body, lease: l}
}

type leaseReadCloser struct {
	io.ReadCloser
	lease *HTTPSessionLease
}

func (b *leaseReadCloser) Close() error {
	err := b.ReadCloser.Close()
	b.lease.Release()
	return err
}

// Release 归还会话槽；幂等。
func (l *HTTPSessionLease) Release() {
	if l == nil || l.pool == nil || l.entry == nil {
		return
	}
	l.once.Do(func() {
		l.pool.mu.Lock()
		l.entry.busy = false
		l.entry.lastUsed = l.pool.now()
		l.pool.mu.Unlock()
	})
}

func closeSessionSlots(slots []*sessionSlot) {
	for _, slot := range slots {
		if slot != nil {
			slot.close()
		}
	}
}
