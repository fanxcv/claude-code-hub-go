package upws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// 本文件钉住「上游 WS 握手退避」的三条语义：持续失败必须真的少握手、
// 冷却到点后只放一次探测并能恢复、隔离与既有端点负缓存互不污染。

// fakeClock 是可注入的假时钟（退避状态只用它推进时间，测试不依赖真实等待）。
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func testDialer(clock *fakeClock) *Dialer {
	return New(Options{
		ConnectTimeout:  2 * time.Second,
		HeadersTimeout:  2 * time.Second,
		BodyIdleTimeout: 2 * time.Second,
		Now:             clock.Now,
	})
}

func backoffSize(dialer *Dialer) int {
	dialer.mu.Lock()
	defer dialer.mu.Unlock()
	return len(dialer.backoff)
}

func backoffEntryFor(t *testing.T, dialer *Dialer, key string) handshakeBackoffEntry {
	t.Helper()
	dialer.mu.Lock()
	defer dialer.mu.Unlock()
	entry, ok := dialer.backoff[key]
	if !ok {
		t.Fatalf("退避表里没有键 %s", key)
	}
	return *entry
}

// failingHandshakes 统计「真的拨到上游」的次数：每次握手都回一个非 101 的拒绝。
func failingHandshakes(t *testing.T, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		writer.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

func TestHandshakeBackoffDelayDoublesAndCaps(t *testing.T) {
	cases := map[int]time.Duration{
		1:   handshakeBackoffBase,
		2:   handshakeBackoffBase,
		3:   handshakeBackoffBase,
		4:   30 * time.Second,
		5:   time.Minute,
		6:   2 * time.Minute,
		7:   4 * time.Minute,
		8:   handshakeBackoffMax,
		9:   handshakeBackoffMax,
		100: handshakeBackoffMax,
	}
	for failures, want := range cases {
		if got := handshakeBackoffDelay(failures); got != want {
			t.Fatalf("连续失败 %d 次后的等待应为 %s，得到 %s", failures, want, got)
		}
	}
}

// TestHandshakeBackoffCutsRepeatedHandshakesAndCaps 钉住主目标：持续失败时握手次数被压到
// 「每次探测一次」，且等待按 15s→30s→60s→…→5min 倍增封顶。
func TestHandshakeBackoffCutsRepeatedHandshakesAndCaps(t *testing.T) {
	server, hits := failingHandshakes(t, http.StatusServiceUnavailable)
	clock := newFakeClock()
	dialer := testDialer(clock)
	request := Request{
		EndpointURL: server.URL + "/v1/responses",
		Headers:     http.Header{"Authorization": []string{"Bearer sk-backoff"}},
		ProviderID:  7,
		EndpointID:  9,
	}
	dial := func() Outcome { return dialer.DialWS(context.Background(), request) }
	assertRejected := func(stage string) {
		t.Helper()
		outcome := dial()
		if !outcome.Attempted || outcome.Reason != DowngradeUpgradeRejected {
			t.Fatalf("%s 应真实发起握手并被拒，得到 %+v", stage, outcome)
		}
	}
	assertBlocked := func(stage string) {
		t.Helper()
		outcome := dial()
		if outcome.Attempted || outcome.Reason != DowngradeHandshakeBackoff {
			t.Fatalf("%s 应命中退避且未发起握手，得到 %+v", stage, outcome)
		}
	}

	for attempt := 1; attempt <= handshakeBackoffThreshold; attempt++ {
		assertRejected("连续失败第 " + strconv.Itoa(attempt) + " 次")
	}
	if got := hits.Load(); got != int32(handshakeBackoffThreshold) {
		t.Fatalf("阈值内应逐轮握手，实际 %d 次", got)
	}

	// 阈值刚过：窗口内一律不拨号，握手次数不再增长。
	assertBlocked("阈值刚过")
	if got := hits.Load(); got != int32(handshakeBackoffThreshold) {
		t.Fatalf("退避命中不该再握手，实际 %d 次", got)
	}

	clock.advance(handshakeBackoffBase - time.Second)
	assertBlocked("首个窗口差 1s")
	clock.advance(time.Second)
	assertRejected("首个窗口到点的单次探测")

	// 第 4 次失败之后每跳的等待：30s/60s/120s/240s/5min 封顶。
	for index, wait := range []time.Duration{
		30 * time.Second,
		time.Minute,
		2 * time.Minute,
		4 * time.Minute,
		handshakeBackoffMax,
		handshakeBackoffMax,
	} {
		clock.advance(wait - time.Second)
		assertBlocked("等待 " + wait.String() + " 差 1s（第 " + strconv.Itoa(index) + " 轮）")
		clock.advance(time.Second)
		assertRejected("等待 " + wait.String() + " 到点的单次探测（第 " + strconv.Itoa(index) + " 轮）")
	}
	wantHits := int32(handshakeBackoffThreshold + 1 + 6)
	if got := hits.Load(); got != wantHits {
		t.Fatalf("持续失败期间握手次数应为 %d（每次探测一次），实际 %d", wantHits, got)
	}
}

// TestHandshakeBackoffProbeSuccessClearsState 钉住恢复：探测握手成功就清空状态，
// 后续请求立刻回到正常拨号，不会被自己的成功残留拦住。
func TestHandshakeBackoffProbeSuccessClearsState(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if hits.Add(1) <= handshakeBackoffThreshold {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		if _, _, err := conn.Read(request.Context()); err != nil {
			return
		}
		_ = conn.Write(request.Context(), websocket.MessageText, []byte(`{"type":"response.completed"}`))
		time.Sleep(50 * time.Millisecond)
	}))
	defer server.Close()

	clock := newFakeClock()
	dialer := testDialer(clock)
	request := Request{
		EndpointURL: server.URL + "/v1/responses",
		Headers:     http.Header{"Authorization": []string{"Bearer sk-probe"}},
		Body:        []byte(`{"model":"gpt-5-codex"}`),
	}
	for attempt := 1; attempt <= handshakeBackoffThreshold; attempt++ {
		if outcome := dialer.DialWS(context.Background(), request); !outcome.Attempted || outcome.Response != nil {
			t.Fatalf("第 %d 次应握手被拒，得到 %+v", attempt, outcome)
		}
	}
	if outcome := dialer.DialWS(context.Background(), request); outcome.Attempted {
		t.Fatalf("窗口内应停止拨号，得到 %+v", outcome)
	}

	clock.advance(handshakeBackoffBase)
	probe := dialer.DialWS(context.Background(), request)
	if probe.Response == nil {
		t.Fatalf("窗口到点后探测应建连成功，得到降级原因 %q（err=%v）", probe.Reason, probe.Err)
	}
	if size := backoffSize(dialer); size != 0 {
		t.Fatalf("握手成功应清空退避状态，仍剩 %d 条", size)
	}
	_ = probe.Response.Body.Close()

	again := dialer.DialWS(context.Background(), request)
	if again.Response == nil {
		t.Fatalf("成功之后应立刻恢复常态拨号，得到降级原因 %q（err=%v）", again.Reason, again.Err)
	}
	_ = again.Response.Body.Close()
}

// TestHandshakeBackoffIsolatesByCredentialProviderAndEndpoint 钉住隔离键：
// 不同凭据 / 供应商 / 端点各自计数；易变请求与会话头不参与，跨轮次累积。
func TestHandshakeBackoffIsolatesByCredentialProviderAndEndpoint(t *testing.T) {
	server, _ := failingHandshakes(t, http.StatusServiceUnavailable)
	clock := newFakeClock()
	dialer := testDialer(clock)
	base := Request{
		EndpointURL: server.URL + "/v1/responses",
		Headers:     http.Header{"Authorization": []string{"Bearer sk-a"}},
		ProviderID:  1,
		EndpointID:  2,
	}

	// 每轮都换会话头、session-id 与 x-client-request-id：这些易变头不进隔离键，
	// 否则每轮都是新键，连续失败永远累积不起来。
	for round := 0; round < handshakeBackoffThreshold; round++ {
		request := base
		request.SessionID = "sess-" + strconv.Itoa(round)
		request.Headers = base.Headers.Clone()
		request.Headers.Set("x-client-request-id", "rid-"+strconv.Itoa(round))
		request.Headers.Set("thread-id", "thread-"+strconv.Itoa(round))
		if outcome := dialer.DialWS(context.Background(), request); !outcome.Attempted {
			t.Fatalf("第 %d 轮应发起握手，得到 %+v", round, outcome)
		}
	}
	if outcome := dialer.DialWS(context.Background(), base); outcome.Attempted || outcome.Reason != DowngradeHandshakeBackoff {
		t.Fatalf("同一凭据即使换了会话头也应命中退避，得到 %+v", outcome)
	}

	otherCredential := base
	otherCredential.Headers = http.Header{"Authorization": []string{"Bearer sk-b"}}
	if outcome := dialer.DialWS(context.Background(), otherCredential); !outcome.Attempted {
		t.Fatalf("另一条凭据不该被前一条的失败连坐，得到 %+v", outcome)
	}
	if outcome := dialer.DialWS(context.Background(), base); outcome.Attempted {
		t.Fatalf("另一条凭据的尝试不能清掉第一条凭据的退避，得到 %+v", outcome)
	}

	otherProvider := base
	otherProvider.ProviderID = 99
	if outcome := dialer.DialWS(context.Background(), otherProvider); !outcome.Attempted {
		t.Fatalf("不同供应商不该共享退避状态，得到 %+v", outcome)
	}
	otherEndpoint := base
	otherEndpoint.EndpointURL = server.URL + "/v1/responses/other"
	if outcome := dialer.DialWS(context.Background(), otherEndpoint); !outcome.Attempted {
		t.Fatalf("不同目标端点不该共享退避状态，得到 %+v", outcome)
	}

	target, err := websocketURL(base.EndpointURL)
	if err != nil {
		t.Fatalf("端点 URL 换算失败: %v", err)
	}
	if key := handshakeBackoffKey(base, target); strings.Contains(key, "sk-a") {
		t.Fatalf("隔离键不得留存原始凭据: %s", key)
	}
}

// TestHandshakeBackoffLeavesExplicitUnsupportedCacheAlone 钉住两套状态的分工：
// 404/405/426/501 仍走既有的 5 分钟端点负缓存，不写退避；负缓存过期后仍会照常尝试。
func TestHandshakeBackoffLeavesExplicitUnsupportedCacheAlone(t *testing.T) {
	for _, status := range []int{
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusUpgradeRequired,
		http.StatusNotImplemented,
	} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			server, hits := failingHandshakes(t, status)
			clock := newFakeClock()
			dialer := New(Options{
				ConnectTimeout:  2 * time.Second,
				HeadersTimeout:  2 * time.Second,
				BodyIdleTimeout: 2 * time.Second,
				UnsupportedTTL:  time.Minute,
				Now:             clock.Now,
			})
			request := Request{EndpointURL: server.URL + "/v1/responses"}
			for round := 0; round < 3; round++ {
				_ = dialer.DialWS(context.Background(), request)
			}
			if hits.Load() != 1 {
				t.Fatalf("状态 %d 命中端点负缓存后不该再握手，实际 %d 次", status, hits.Load())
			}
			if size := backoffSize(dialer); size != 0 {
				t.Fatalf("状态 %d 属于明确不支持，不该写入退避表（%d 条）", status, size)
			}
			clock.advance(2 * time.Minute)
			if !dialer.EndpointEligible(request.EndpointURL) {
				t.Fatalf("状态 %d 的负缓存应按原语义过期", status)
			}
			if outcome := dialer.DialWS(context.Background(), request); !outcome.Attempted {
				t.Fatalf("负缓存过期后应恢复尝试，得到 %+v", outcome)
			}
			if hits.Load() != 2 {
				t.Fatalf("负缓存过期后应重新握手一次，实际 %d 次", hits.Load())
			}
		})
	}
}

// TestHandshakeBackoffIgnoresLocalCancelAndPostHandshakeFailures 钉住「哪些失败不计」：
// 本地请求错误、客户端取消、握手成功后的错误都不该让端点进入退避。
func TestHandshakeBackoffIgnoresLocalCancelAndPostHandshakeFailures(t *testing.T) {
	clock := newFakeClock()
	dialer := testDialer(clock)

	// 本地请求头非法：三次都不该累计。
	localServer, localHits := failingHandshakes(t, http.StatusServiceUnavailable)
	localRequest := Request{
		EndpointURL: localServer.URL + "/v1/responses",
		Headers:     http.Header{"Authorization": []string{"Bearer sk-test\nbad"}},
	}
	for round := 0; round < 3; round++ {
		if outcome := dialer.DialWS(context.Background(), localRequest); outcome.Err == nil {
			t.Fatalf("非法本地头应直接报错，得到 %+v", outcome)
		}
	}
	if size := backoffSize(dialer); size != 0 {
		t.Fatalf("本地错误不该计入退避，仍有 %d 条", size)
	}
	if localHits.Load() != 0 {
		t.Fatalf("本地构帧错误不应拨到上游，实际 %d 次", localHits.Load())
	}

	// 客户端取消：三次都不该累计。
	entered := make(chan struct{}, 8)
	blocked := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-request.Context().Done()
	}))
	defer blocked.Close()
	cancelRequest := Request{EndpointURL: blocked.URL + "/v1/responses"}
	for round := 0; round < 3; round++ {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
			}
			cancel()
		}()
		outcome := dialer.DialWS(ctx, cancelRequest)
		cancel()
		if outcome.Err == nil {
			t.Fatalf("取消应中断握手，得到 %+v", outcome)
		}
	}
	if size := backoffSize(dialer); size != 0 {
		t.Fatalf("客户端取消不该计入退避，仍有 %d 条", size)
	}

	// 握手成功但首事件前连接就断了：不算握手失败。
	closing := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		_, _, _ = conn.Read(request.Context())
		_ = conn.CloseNow()
	}))
	defer closing.Close()
	closingRequest := Request{
		EndpointURL: closing.URL + "/v1/responses",
		Body:        []byte(`{"model":"gpt-5-codex"}`),
	}
	for round := 0; round < 3; round++ {
		outcome := dialer.DialWS(context.Background(), closingRequest)
		if !outcome.Attempted || outcome.Response != nil || outcome.Err == nil {
			t.Fatalf("握手后断连应回落且带错误，得到 %+v", outcome)
		}
	}
	if size := backoffSize(dialer); size != 0 {
		t.Fatalf("已握手后的失败不该计入退避，仍有 %d 条", size)
	}
	if outcome := dialer.DialWS(context.Background(), closingRequest); !outcome.Attempted {
		t.Fatalf("握手成功即清退避，下一轮应正常拨号，得到 %+v", outcome)
	}
}

// TestHandshakeBackoffAllowsSingleProbe 钉住单探测：窗口到点后并发请求里只有一条真的拨号，
// 其余立即命中退避；探测失败后重新进入下一档等待。
func TestHandshakeBackoffAllowsSingleProbe(t *testing.T) {
	var hits atomic.Int32
	var hold atomic.Bool
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if hold.Load() {
			entered <- struct{}{}
			<-release
		}
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	clock := newFakeClock()
	dialer := testDialer(clock)
	request := Request{EndpointURL: server.URL + "/v1/responses"}
	for round := 0; round < handshakeBackoffThreshold; round++ {
		_ = dialer.DialWS(context.Background(), request)
	}
	hold.Store(true)
	clock.advance(handshakeBackoffBase)

	probeDone := make(chan Outcome, 1)
	go func() { probeDone <- dialer.DialWS(context.Background(), request) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("探测握手没有拨到上游")
	}

	for round := 0; round < 3; round++ {
		outcome := dialer.DialWS(context.Background(), request)
		if outcome.Attempted || outcome.Reason != DowngradeHandshakeBackoff {
			t.Fatalf("探测在途时其余请求应命中退避，得到 %+v", outcome)
		}
	}
	if hits.Load() != int32(handshakeBackoffThreshold+1) {
		t.Fatalf("探测在途时只应有 %d 次握手，实际 %d 次", handshakeBackoffThreshold+1, hits.Load())
	}

	close(release)
	select {
	case outcome := <-probeDone:
		if !outcome.Attempted || outcome.Reason != DowngradeUpgradeRejected {
			t.Fatalf("探测本身应真实握手并被拒，得到 %+v", outcome)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("探测没有返回")
	}
	target, err := websocketURL(request.EndpointURL)
	if err != nil {
		t.Fatalf("端点 URL 换算失败: %v", err)
	}
	entry := backoffEntryFor(t, dialer, handshakeBackoffKey(request, target))
	if entry.failures != handshakeBackoffThreshold+1 {
		t.Fatalf("探测失败后连续失败数应为 %d，得到 %d", handshakeBackoffThreshold+1, entry.failures)
	}
	if entry.probing {
		t.Fatal("探测结束后必须归还单探测名额")
	}
	if wait := entry.nextProbeAt.Sub(clock.Now()); wait != 30*time.Second {
		t.Fatalf("探测失败后下一档等待应为 30s，得到 %s", wait)
	}
}

// TestHandshakeBackoffStateIsBoundedAndExpiresIdle 钉住容量上界与空闲过期。
func TestHandshakeBackoffStateIsBoundedAndExpiresIdle(t *testing.T) {
	clock := newFakeClock()
	dialer := testDialer(clock)
	for index := 0; index < maxHandshakeBackoffEntries+8; index++ {
		dialer.recordHandshakeFailure("backoff-key-" + strconv.Itoa(index))
	}
	if size := backoffSize(dialer); size > maxHandshakeBackoffEntries {
		t.Fatalf("退避表应有界，实得 %d 条（上界 %d）", size, maxHandshakeBackoffEntries)
	}

	server, hits := failingHandshakes(t, http.StatusServiceUnavailable)
	request := Request{EndpointURL: server.URL + "/v1/responses"}
	for round := 0; round < handshakeBackoffThreshold; round++ {
		_ = dialer.DialWS(context.Background(), request)
	}
	target, err := websocketURL(request.EndpointURL)
	if err != nil {
		t.Fatalf("端点 URL 换算失败: %v", err)
	}
	key := handshakeBackoffKey(request, target)
	clock.advance(handshakeBackoffIdleTTL)
	if outcome := dialer.DialWS(context.Background(), request); !outcome.Attempted {
		t.Fatalf("空闲过期后应恢复尝试，得到 %+v", outcome)
	}
	if hits.Load() != int32(handshakeBackoffThreshold+1) {
		t.Fatalf("空闲过期只应多出一次探测，实际 %d 次", hits.Load())
	}
	if entry := backoffEntryFor(t, dialer, key); entry.failures != 1 {
		t.Fatalf("空闲过期后计数应从零开始（本次失败记 1），得到 %d", entry.failures)
	}
}
