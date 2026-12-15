package upws

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// defaultIdleTTL 是槽内空闲连接的最长保留时间。
const defaultIdleTTL = 30 * time.Second

// sessionContextKey 是连接级上游 WS 会话槽的上下文键。
// 槽只挂在入口连接的生命周期 ctx 上，不按用户可控的 session_id 共享。
type sessionContextKey struct{}

// WithSession 把一条上游 WebSocket 会话槽绑定到 ctx。
//
// 应绑在入站连接的生命周期 ctx 上（例如客户端 WS 边缘的连接 ctx）：槽内的空闲连接
// 在 ctx 取消时关闭；缺槽的请求保持单轮行为（用完即关）。槽有界且只属于这条连接，
// 不同入口连接即使带着相同 session_id 也不会共用。
func WithSession(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if sessionSlotFromContext(ctx) != nil {
		return ctx
	}
	return withSessionSlot(ctx, newSessionSlot(defaultIdleTTL))
}

// withSessionSlot 绑定既有槽，供同包测试注入可控 TTL 与计时器。
func withSessionSlot(ctx context.Context, slot *sessionSlot) context.Context {
	context.AfterFunc(ctx, slot.close)
	return context.WithValue(ctx, sessionContextKey{}, slot)
}

func sessionSlotFromContext(ctx context.Context) *sessionSlot {
	if ctx == nil {
		return nil
	}
	slot, _ := ctx.Value(sessionContextKey{}).(*sessionSlot)
	return slot
}

type idleTimer interface {
	Stop() bool
}

// idleWS 是槽内至多的一条空闲连接及其身份键、原生增量历史与全量降级标记。
type idleWS struct {
	key            string
	sock           *wsSocket
	history        *nativeSnapshot
	nativeFullOnly bool
	timer          idleTimer
}

func (i *idleWS) stopTimer() {
	if i != nil && i.timer != nil {
		i.timer.Stop()
	}
}

// idleTake 是从槽中取出的可复用连接及其空闲时长。
type idleTake struct {
	sock     *wsSocket
	history  *nativeSnapshot
	fullOnly bool
	idleFor  time.Duration
}

// sessionSlot 是一条入站连接上的有界 socket 槽（最多保留一条空闲连接）。
type sessionSlot struct {
	mu        sync.Mutex
	idle      *idleWS
	closed    bool
	idleTTL   time.Duration
	afterFunc func(time.Duration, func()) idleTimer
}

func newSessionSlot(idleTTL time.Duration) *sessionSlot {
	if idleTTL <= 0 {
		idleTTL = defaultIdleTTL
	}
	return &sessionSlot{
		idleTTL: idleTTL,
		afterFunc: func(delay time.Duration, fn func()) idleTimer {
			return time.AfterFunc(delay, fn)
		},
	}
}

func (s *sessionSlot) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	idle := s.idle
	s.idle = nil
	var sock *wsSocket
	if idle != nil {
		idle.stopTimer()
		sock = idle.sock
	}
	s.mu.Unlock()
	if sock != nil {
		_ = sock.closeNow()
	}
}

// expireIdle 只关闭仍留在槽里的同一条空闲连接；
// 该连接若已被取走、槽已关闭或已被新归还者替换，旧计时器不做任何事。
func (s *sessionSlot) expireIdle(target *idleWS) {
	s.mu.Lock()
	if s.closed || s.idle != target {
		s.mu.Unlock()
		return
	}
	s.idle = nil
	s.mu.Unlock()
	_ = target.sock.closeNow()
}

// evictIdle 在空闲连接被确认关闭或失效时提前剔除，不等到 TTL 到期。
func (s *sessionSlot) evictIdle(target *idleWS) {
	s.mu.Lock()
	if s.closed || s.idle != target {
		s.mu.Unlock()
		return
	}
	s.idle = nil
	target.stopTimer()
	s.mu.Unlock()
	_ = target.sock.closeNow()
}

// take 取出可复用的空闲连接；身份不同或已被判失效时关闭旧连接并返回 false（调用方新建）。
func (s *sessionSlot) take(key string) (idleTake, bool) {
	if s == nil {
		return idleTake{}, false
	}
	s.mu.Lock()
	if s.closed || s.idle == nil {
		s.mu.Unlock()
		return idleTake{}, false
	}
	idle := s.idle
	s.idle = nil
	idle.stopTimer()
	s.mu.Unlock()
	if idle.key != key {
		_ = idle.sock.closeNow()
		return idleTake{}, false
	}
	idleFor, ok := idle.sock.claimIdle()
	if !ok {
		_ = idle.sock.closeNow()
		return idleTake{}, false
	}
	return idleTake{
		sock:     idle.sock,
		history:  idle.history,
		fullOnly: idle.nativeFullOnly,
		idleFor:  idleFor,
	}, true
}

// put 归还一条干净空闲连接及其最近历史；槽已关闭或已占用时关闭多余连接（保持有界）。
func (s *sessionSlot) put(key string, sock *wsSocket, history *nativeSnapshot, nativeFullOnly bool) {
	if s == nil || sock == nil {
		return
	}
	s.mu.Lock()
	if s.closed || s.idle != nil {
		s.mu.Unlock()
		_ = sock.closeNow()
		return
	}
	idle := &idleWS{key: key, sock: sock, history: history, nativeFullOnly: nativeFullOnly}
	s.idle = idle
	s.armIdle(idle)
	s.mu.Unlock()
	sock.watchIdle(func() { s.evictIdle(idle) })
}

func (s *sessionSlot) armIdle(idle *idleWS) {
	after := s.afterFunc
	if after == nil {
		after = func(delay time.Duration, fn func()) idleTimer {
			return time.AfterFunc(delay, fn)
		}
	}
	ttl := s.idleTTL
	if ttl <= 0 {
		ttl = defaultIdleTTL
	}
	idle.timer = after(ttl, func() { s.expireIdle(idle) })
}

// identityKey 给出一条连接的隔离身份：provider / endpoint / 目标 URL /
// 最终握手头（鉴权、关键自定义头、会话头等）/ 代理环境全部参与。
// 键只用于内存比对，哈希后不保留明文凭据。
func identityKey(req Request, target string, header http.Header) string {
	sum := sha256.New()
	fmt.Fprintf(sum, "provider=%d\nendpoint=%d\nurl=%s\nproxy=%s\n",
		req.ProviderID, req.EndpointID, target, proxyIdentity(target))
	names := make([]string, 0, len(header))
	for name := range header {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		return strings.ToLower(names[i]) < strings.ToLower(names[j])
	})
	for _, name := range names {
		values := append([]string(nil), header[name]...)
		sort.Strings(values)
		fmt.Fprintf(sum, "%s:", strings.ToLower(name))
		for _, value := range values {
			fmt.Fprintf(sum, "%s\x1f", value)
		}
		sum.Write([]byte{'\n'})
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// proxyIdentity 把实际生效的代理（按目标 URL）与代理相关环境变量纳入隔离键。
func proxyIdentity(target string) string {
	proxy := ""
	if parsed, err := url.Parse(target); err == nil {
		switch strings.ToLower(parsed.Scheme) {
		case "ws":
			parsed.Scheme = "http"
		case "wss":
			parsed.Scheme = "https"
		}
		req := &http.Request{URL: parsed}
		if proxyURL, proxyErr := http.ProxyFromEnvironment(req); proxyErr == nil && proxyURL != nil {
			proxy = proxyURL.String()
		}
	}
	env := make([]string, 0, 8)
	for _, name := range []string{
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
		"http_proxy", "https_proxy", "no_proxy", "all_proxy",
	} {
		env = append(env, name+"="+os.Getenv(name))
	}
	return proxy + "|" + strings.Join(env, "|")
}
