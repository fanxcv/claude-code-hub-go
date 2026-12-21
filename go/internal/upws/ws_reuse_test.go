package upws

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type wsReuseTestUpstream struct {
	server *httptest.Server

	upgrades atomic.Int32
	turns    atomic.Int32
	closed   atomic.Int32
	closedCh chan struct{}

	waitForConns int32
	accepted     atomic.Int32
	releaseOnce  sync.Once
	release      chan struct{}

	terminal string
	// preTerminal 是终态前额外发送的上游事件（用于错误别名后随 completed 的复用校验）。
	preTerminal []string
}

func newWSReuseTestUpstream(t *testing.T) *wsReuseTestUpstream {
	t.Helper()
	upstream := &wsReuseTestUpstream{
		closedCh: make(chan struct{}, 16),
		release:  make(chan struct{}),
		terminal: "response.completed",
	}
	ctx, cancel := context.WithCancel(context.Background())
	upstream.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		upstream.upgrades.Add(1)
		accepted := upstream.accepted.Add(1)
		defer func() {
			_ = conn.CloseNow()
			upstream.closed.Add(1)
			select {
			case upstream.closedCh <- struct{}{}:
			default:
			}
		}()
		if upstream.waitForConns > 0 {
			if accepted < upstream.waitForConns {
				select {
				case <-upstream.release:
				case <-ctx.Done():
					return
				}
			} else if accepted == upstream.waitForConns {
				upstream.releaseOnce.Do(func() { close(upstream.release) })
			}
		}
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
			upstream.turns.Add(1)
			frames := []string{
				`{"type":"response.created","response":{"id":"resp_ws","model":"gpt-5-codex"}}`,
			}
			frames = append(frames, upstream.preTerminal...)
			frames = append(frames,
				`{"type":"response.output_text.delta","delta":"ok"}`,
				`{"type":"`+upstream.terminal+`","response":{"usage":{"input_tokens":3,"output_tokens":1}}}`,
			)
			for _, frame := range frames {
				if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(func() {
		cancel()
		upstream.server.Close()
	})
	return upstream
}

func newWSReuseTestDialer() *Dialer {
	return New(Options{
		ConnectTimeout:  2 * time.Second,
		HeadersTimeout:  2 * time.Second,
		BodyIdleTimeout: 2 * time.Second,
	})
}

func wsReuseTestRequest(endpointURL string) Request {
	return Request{
		EndpointURL: endpointURL,
		Headers:     http.Header{"Authorization": []string{"Bearer sk-test"}},
		Body:        []byte(`{"model":"gpt-5-codex","stream":true}`),
		SessionID:   "sess-1",
		ProviderID:  1,
		EndpointID:  10,
	}
}

func wsReuseTestCleanDial(t *testing.T, dialer *Dialer, ctx context.Context, req Request) Outcome {
	t.Helper()
	outcome := dialer.DialWS(ctx, req)
	if outcome.Response == nil {
		t.Fatalf("WS 建连应成功，得到 reason=%q err=%v", outcome.Reason, outcome.Err)
	}
	if _, err := io.ReadAll(outcome.Response.Body); err != nil {
		t.Fatalf("读合成 SSE 失败: %v", err)
	}
	if err := outcome.Response.Body.Close(); err != nil {
		t.Fatalf("关闭合成响应失败: %v", err)
	}
	return outcome
}

func TestWSReuseIdentityScopedToInboundSession(t *testing.T) {
	upstream := newWSReuseTestUpstream(t)
	dialer := newWSReuseTestDialer()
	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	ctxB, cancelB := context.WithCancel(context.Background())
	defer cancelB()
	sessionA := WithSession(ctxA)
	sessionB := WithSession(ctxB)
	req := wsReuseTestRequest(upstream.server.URL + "/v1/responses")

	firstA := wsReuseTestCleanDial(t, dialer, sessionA, req)
	if firstA.Reused || firstA.ConnectMS == nil {
		t.Fatalf("首轮应为新建连接并记录真实握手耗时: %+v", firstA)
	}
	firstB := wsReuseTestCleanDial(t, dialer, sessionB, req)
	if firstB.Reused || firstB.ConnectMS == nil {
		t.Fatalf("另一条入口连接即使 Request 相同也不得复用: %+v", firstB)
	}
	if got := upstream.upgrades.Load(); got != 2 {
		t.Fatalf("两条独立会话 ctx 应各建一条连接，握手数=%d", got)
	}

	secondA := wsReuseTestCleanDial(t, dialer, sessionA, req)
	if !secondA.Reused || secondA.ConnectMS != nil {
		t.Fatalf("同一入口连接的次轮应复用且不得杜撰建连耗时: %+v", secondA)
	}
	secondB := wsReuseTestCleanDial(t, dialer, sessionB, req)
	if !secondB.Reused || secondB.ConnectMS != nil {
		t.Fatalf("第二条入口连接也应复用各自连接: %+v", secondB)
	}
	if got := upstream.upgrades.Load(); got != 2 {
		t.Fatalf("复用不应新增握手，握手数=%d", got)
	}
	if got := upstream.turns.Load(); got != 4 {
		t.Fatalf("上游共应收到 4 轮请求，实得 %d", got)
	}
}

func TestWSReuseIsolatesProviderEndpointAuthAndHandshakeHeaders(t *testing.T) {
	upstream := newWSReuseTestUpstream(t)
	dialer := newWSReuseTestDialer()
	base := wsReuseTestRequest(upstream.server.URL + "/v1/responses")
	base.Headers.Set("X-Handshake", "a")
	cases := []struct {
		name   string
		mutate func(*Request)
	}{
		{"provider", func(req *Request) { req.ProviderID = 2 }},
		{"endpoint", func(req *Request) { req.EndpointID = 11 }},
		{"endpoint_url", func(req *Request) { req.EndpointURL = upstream.server.URL + "/v1/responses-alt" }},
		{"authorization", func(req *Request) {
			req.Headers = http.Header{"Authorization": []string{"Bearer sk-other"}, "X-Handshake": []string{"a"}}
		}},
		{"handshake_header", func(req *Request) {
			req.Headers = http.Header{"Authorization": []string{"Bearer sk-test"}, "X-Handshake": []string{"b"}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			session := WithSession(ctx)
			before := upstream.upgrades.Load()
			wsReuseTestCleanDial(t, dialer, session, base)

			variant := base
			variant.Headers = base.Headers.Clone()
			tc.mutate(&variant)
			outcome := wsReuseTestCleanDial(t, dialer, session, variant)
			if outcome.Reused {
				t.Fatalf("身份变化后不得复用旧连接: %+v", outcome)
			}
			if got := upstream.upgrades.Load(); got != before+2 {
				t.Fatalf("身份变化应新建连接，握手数=%d，期望 %d", got, before+2)
			}
		})
	}
}

func TestWSReuseIdentityIncludesProxyEnvironment(t *testing.T) {
	req := wsReuseTestRequest("http://127.0.0.1:1/v1/responses")
	headers := http.Header{"Authorization": []string{"Bearer sk-test"}}
	target := "ws://127.0.0.1:1/v1/responses"
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:18080")
	first := identityKey(req, target, headers)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:18081")
	second := identityKey(req, target, headers)
	if first == second {
		t.Fatal("代理环境变化应反映在连接隔离键上")
	}
}

// wsIdleTestTimer 是可控的过期计时器：不启协程，按测试驱动触发回调。
type wsIdleTestTimer struct {
	fn      func()
	stopped bool
	ran     bool
}

func (t *wsIdleTestTimer) Stop() bool {
	if t.stopped || t.ran {
		return false
	}
	t.stopped = true
	return true
}

func (t *wsIdleTestTimer) isStopped() bool {
	return t.stopped
}

func (t *wsIdleTestTimer) fire() bool {
	return t.fireTimer(true)
}

// fireStale 模拟回调在 Stop 前已排队、延迟到新归还之后才执行。
func (t *wsIdleTestTimer) fireStale() bool {
	return t.fireTimer(false)
}

func (t *wsIdleTestTimer) fireTimer(requireRunning bool) bool {
	if t.ran || (requireRunning && t.stopped) {
		return false
	}
	t.ran = true
	t.fn()
	return true
}

func TestWSReuseIdleExpiryAndLease(t *testing.T) {
	upstream := newWSReuseTestUpstream(t)
	dialer := newWSReuseTestDialer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slot := newSessionSlot(defaultIdleTTL)
	var timers []*wsIdleTestTimer
	slot.afterFunc = func(delay time.Duration, fn func()) idleTimer {
		if delay != defaultIdleTTL {
			t.Errorf("空闲连接 TTL 应为 %s，实得 %s", defaultIdleTTL, delay)
		}
		timer := &wsIdleTestTimer{fn: fn}
		timers = append(timers, timer)
		return timer
	}
	session := withSessionSlot(ctx, slot)
	req := wsReuseTestRequest(upstream.server.URL + "/v1/responses")

	first := wsReuseTestCleanDial(t, dialer, session, req)
	if first.Reused {
		t.Fatalf("首轮应为新建连接: %+v", first)
	}
	if len(timers) != 1 {
		t.Fatalf("归还空闲连接时应挂过期计时器，实得 %d", len(timers))
	}
	if !timers[0].fire() {
		t.Fatal("空闲计时器应可触发")
	}
	select {
	case <-upstream.closedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("空闲连接超过 TTL 后未被关闭")
	}

	second := wsReuseTestCleanDial(t, dialer, session, req)
	if second.Reused {
		t.Fatalf("过期关闭后应重新建连: %+v", second)
	}
	if got := upstream.upgrades.Load(); got != 2 {
		t.Fatalf("过期后应有一次新握手，握手数=%d", got)
	}
	if len(timers) != 2 {
		t.Fatalf("第二条连接归还后应挂计时器，实得 %d", len(timers))
	}

	leased := wsReuseTestCleanDial(t, dialer, session, req)
	if !leased.Reused {
		t.Fatalf("TTL 内应复用空闲连接: %+v", leased)
	}
	if !timers[1].isStopped() {
		t.Fatal("取走空闲连接时应撤销其过期计时器")
	}
	if len(timers) != 3 {
		t.Fatalf("租借后归还应挂新计时器，实得 %d", len(timers))
	}

	if !timers[1].fireStale() {
		t.Fatal("旧计时器回调应可模拟触发")
	}
	if got := upstream.closed.Load(); got != 1 {
		t.Fatalf("旧计时器不得关闭已重新归还的连接，已关闭=%d", got)
	}

	again := wsReuseTestCleanDial(t, dialer, session, req)
	if !again.Reused {
		t.Fatalf("旧计时器误触发后连接仍应可租借复用: %+v", again)
	}
	if len(timers) != 4 {
		t.Fatalf("再次归还后应挂新计时器，实得 %d", len(timers))
	}
	if !timers[3].fire() {
		t.Fatal("新计时器应可触发")
	}
	select {
	case <-upstream.closedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("空闲连接超过 TTL 后未被关闭")
	}
	if got := upstream.upgrades.Load(); got != 2 {
		t.Fatalf("复用到过期为止不应新增握手，握手数=%d", got)
	}
}

func TestWSReuseCancelSessionClosesIdleSocket(t *testing.T) {
	upstream := newWSReuseTestUpstream(t)
	dialer := newWSReuseTestDialer()
	ctx, cancel := context.WithCancel(context.Background())
	session := WithSession(ctx)
	req := wsReuseTestRequest(upstream.server.URL + "/v1/responses")
	wsReuseTestCleanDial(t, dialer, session, req)
	if got := upstream.closed.Load(); got != 0 {
		t.Fatalf("干净消费后应保留空闲连接，实际已关闭 %d 条", got)
	}

	cancel()
	select {
	case <-upstream.closedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("入口会话 ctx 取消后，空闲上游连接未及时关闭")
	}
}

func TestWSReuseConcurrentDialsDoNotShareSocket(t *testing.T) {
	upstream := newWSReuseTestUpstream(t)
	upstream.waitForConns = 2
	dialer := newWSReuseTestDialer()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := WithSession(ctx)
	req := wsReuseTestRequest(upstream.server.URL + "/v1/responses")

	type dialResult struct {
		outcome Outcome
		err     error
	}
	results := make(chan dialResult, 2)
	for index := 0; index < 2; index++ {
		go func() {
			outcome := dialer.DialWS(session, req)
			var err error
			if outcome.Response != nil {
				_, err = io.ReadAll(outcome.Response.Body)
				if closeErr := outcome.Response.Body.Close(); err == nil {
					err = closeErr
				}
			}
			results <- dialResult{outcome: outcome, err: err}
		}()
	}
	for index := 0; index < 2; index++ {
		select {
		case result := <-results:
			if result.err != nil {
				t.Fatalf("并发拨号读响应失败: %v", result.err)
			}
			if result.outcome.Response == nil {
				t.Fatalf("并发拨号应各自建连成功: %+v", result.outcome)
			}
			if result.outcome.Reused {
				t.Fatalf("并发拨号不得争用同一空闲 socket: %+v", result.outcome)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("并发拨号超时（可能争用了同一 socket）")
		}
	}
	if got := upstream.upgrades.Load(); got != 2 {
		t.Fatalf("并发请求应各建一条连接，握手数=%d", got)
	}
}

func TestWSReuseRequiresCleanCompletedConsumption(t *testing.T) {
	t.Run("error_then_completed", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			frame string
		}{
			{"error", `{"type":"error","error":{"code":"server_error","message":"boom"}}`},
			{"response_error", `{"type":"response.error","error":{"code":"server_error","message":"boom"}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				upstream := newWSReuseTestUpstream(t)
				upstream.preTerminal = []string{tc.frame}
				dialer := newWSReuseTestDialer()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				session := WithSession(ctx)
				req := wsReuseTestRequest(upstream.server.URL + "/v1/responses")
				wsReuseTestCleanDial(t, dialer, session, req)
				second := wsReuseTestCleanDial(t, dialer, session, req)
				if second.Reused {
					t.Fatalf("错误事件后随 completed 的连接不得干净复用: %+v", second)
				}
				if got := upstream.upgrades.Load(); got != 2 {
					t.Fatalf("错误事件后应重新握手，握手数=%d", got)
				}
			})
		}
	})

	t.Run("done_alias_not_reused", func(t *testing.T) {
		upstream := newWSReuseTestUpstream(t)
		upstream.terminal = "response.done"
		dialer := newWSReuseTestDialer()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		session := WithSession(ctx)
		req := wsReuseTestRequest(upstream.server.URL + "/v1/responses")
		wsReuseTestCleanDial(t, dialer, session, req)
		second := wsReuseTestCleanDial(t, dialer, session, req)
		if second.Reused {
			t.Fatalf("response.done 收尾的连接不得按干净 completed 复用: %+v", second)
		}
		if got := upstream.upgrades.Load(); got != 2 {
			t.Fatalf("response.done 收尾后应重新握手，握手数=%d", got)
		}
	})

	t.Run("failed_terminal", func(t *testing.T) {
		upstream := newWSReuseTestUpstream(t)
		upstream.terminal = "response.failed"
		dialer := newWSReuseTestDialer()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		session := WithSession(ctx)
		req := wsReuseTestRequest(upstream.server.URL + "/v1/responses")
		wsReuseTestCleanDial(t, dialer, session, req)
		second := wsReuseTestCleanDial(t, dialer, session, req)
		if second.Reused {
			t.Fatalf("response.failed 收尾的连接不得复用: %+v", second)
		}
		if got := upstream.upgrades.Load(); got != 2 {
			t.Fatalf("失败终态后应重新握手，握手数=%d", got)
		}
	})

	t.Run("close_before_eof", func(t *testing.T) {
		upstream := newWSReuseTestUpstream(t)
		dialer := newWSReuseTestDialer()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		session := WithSession(ctx)
		req := wsReuseTestRequest(upstream.server.URL + "/v1/responses")
		first := dialer.DialWS(session, req)
		if first.Response == nil {
			t.Fatalf("首轮建连应成功: %+v", first)
		}
		if err := first.Response.Body.Close(); err != nil {
			t.Fatalf("关闭响应失败: %v", err)
		}
		second := wsReuseTestCleanDial(t, dialer, session, req)
		if second.Reused {
			t.Fatalf("未消费干净 response.completed 的连接不得复用: %+v", second)
		}
		if got := upstream.upgrades.Load(); got != 2 {
			t.Fatalf("提前关闭后应重新握手，握手数=%d", got)
		}
	})

	t.Run("http_lease_error_not_reused", func(t *testing.T) {
		upstream := newWSReuseTestUpstream(t)
		upstream.preTerminal = []string{`{"type":"response.error","error":{"code":"server_error","message":"boom"}}`}
		dialer := newWSReuseTestDialer()
		pool := NewHTTPSessionPool(HTTPSessionPoolOptions{MaxSessions: 2, IdleTTL: time.Minute})
		key := "http-session-error"
		req := wsReuseTestRequest(upstream.server.URL + "/v1/responses")

		lease1, ok := pool.Acquire(key)
		if !ok {
			t.Fatal("首轮应能借用会话槽")
		}
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		first := dialer.DialWS(lease1.Context(ctx1), req)
		if first.Response == nil {
			t.Fatalf("首轮建连应成功: %+v", first)
		}
		body1 := lease1.WrapBody(first.Response.Body)
		if _, err := io.ReadAll(body1); err != nil {
			t.Fatalf("首轮应能读尽响应: %v", err)
		}
		if extra, ok := pool.Acquire(key); ok {
			extra.Release()
			t.Fatal("错误别名后不得在读尽 completed 时提前归还租约")
		}
		if err := body1.Close(); err != nil {
			t.Fatalf("关闭首轮响应失败: %v", err)
		}

		lease2, ok := pool.Acquire(key)
		if !ok {
			t.Fatal("关闭首轮响应后应释放租约")
		}
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		second := dialer.DialWS(lease2.Context(ctx2), req)
		if second.Response == nil {
			t.Fatalf("第二轮建连应成功: %+v", second)
		}
		if err := lease2.WrapBody(second.Response.Body).Close(); err != nil {
			t.Fatalf("关闭第二轮响应失败: %v", err)
		}
		if second.Reused {
			t.Fatalf("错误别名连接不得作为干净会话复用: %+v", second)
		}
		if got := upstream.upgrades.Load(); got != 2 {
			t.Fatalf("错误别名后应重新握手，握手数=%d", got)
		}
	})

	t.Run("http_lease_releases_before_close", func(t *testing.T) {
		upstream := newWSNativeDeltaUpstream(t, func(connID, seq int, _ map[string]any) []string {
			return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), "reply-1")
		})
		dialer := newWSReuseTestDialer()
		pool := NewHTTPSessionPool(HTTPSessionPoolOptions{MaxSessions: 2, IdleTTL: time.Minute})
		key := "http-session-a"
		user1 := wsNativeDeltaUser("turn 1")
		firstBody := wsNativeDeltaBody(t, []json.RawMessage{user1}, nil)

		lease1, ok := pool.Acquire(key)
		if !ok {
			t.Fatal("首轮应能借用会话槽")
		}
		ctx1, cancel1 := context.WithCancel(context.Background())
		defer cancel1()
		first := dialer.DialWS(lease1.Context(ctx1), Request{
			EndpointURL: upstream.server.URL + "/v1/responses",
			Headers:     http.Header{"Authorization": []string{"Bearer sk-test"}},
			Body:        firstBody,
			SessionID:   "sess-http",
			ProviderID:  1,
			EndpointID:  10,
			NativeDelta: true,
		})
		if first.Response == nil {
			t.Fatalf("首轮建连应成功: %+v", first)
		}
		body1 := lease1.WrapBody(first.Response.Body)
		payload1, err := io.ReadAll(body1)
		if err != nil || !strings.Contains(string(payload1), `"type":"response.completed"`) {
			t.Fatalf("首轮应读尽干净终态: err=%v payload=%s", err, payload1)
		}
		// 下游已收到终态但不先 Close：触发本轮取消后应立即能发出下一轮。
		cancel1()

		lease2, ok := pool.Acquire(key)
		if !ok {
			t.Fatal("读尽干净终态后应已归还独占租约")
		}
		ctx2, cancel2 := context.WithCancel(context.Background())
		defer cancel2()
		assistant1 := wsNativeDeltaAssistant("resp_1_1", "reply-1")
		secondBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, wsNativeDeltaUser("turn 2")}, nil)
		second := dialer.DialWS(lease2.Context(ctx2), Request{
			EndpointURL: upstream.server.URL + "/v1/responses",
			Headers:     http.Header{"Authorization": []string{"Bearer sk-test"}},
			Body:        secondBody,
			SessionID:   "sess-http",
			ProviderID:  1,
			EndpointID:  10,
			NativeDelta: true,
		})
		if second.Response == nil {
			t.Fatalf("本轮取消后下一轮应能建连: %+v", second)
		}
		if !second.Reused {
			t.Fatalf("读尽干净终态后应复用同一上游 WS: %+v", second)
		}

		// 新租约仍在使用中时关闭旧 body：必须幂等且不误关已复用的连接或新租约。
		if err := body1.Close(); err != nil {
			t.Fatalf("旧 body 关闭失败: %v", err)
		}
		if err := body1.Close(); err != nil {
			t.Fatalf("旧 body 重复关闭应幂等: %v", err)
		}
		if _, err := body1.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("旧 body 关闭后继续读取应返回 EOF，得到 %v", err)
		}
		if extra, ok := pool.Acquire(key); ok {
			extra.Release()
			t.Fatal("新租约使用期间关闭旧 body 不得释放新租约")
		}

		body2 := lease2.WrapBody(second.Response.Body)
		payload2, err := io.ReadAll(body2)
		if err != nil || !strings.Contains(string(payload2), `"type":"response.completed"`) {
			t.Fatalf("旧 body 关闭后新租约应能读尽干净终态: err=%v payload=%s", err, payload2)
		}
		if err := body2.Close(); err != nil {
			t.Fatalf("关闭新 body 失败: %v", err)
		}

		conns, frames := upstream.snapshot()
		if conns != 1 || len(frames) != 2 {
			t.Fatalf("两轮应复用同一连接，conns=%d frames=%d", conns, len(frames))
		}
		firstFields, _ := wsNativeDeltaFrame(t, frames[0])
		if _, has := firstFields["previous_response_id"]; has {
			t.Fatalf("首轮必须全量发送: %s", frames[0])
		}
		secondFields, _ := wsNativeDeltaFrame(t, frames[1])
		if got := wsNativeDeltaFrameString(t, secondFields, "previous_response_id"); got != "resp_1_1" {
			t.Fatalf("次轮应带 previous_response_id=resp_1_1，实得 %q: %s", got, frames[1])
		}
		if items := wsNativeDeltaFrameInput(t, secondFields); len(items) != 1 {
			t.Fatalf("次轮增量 input 应只有 1 项，实际 %d: %s", len(items), frames[1])
		}
	})
}
