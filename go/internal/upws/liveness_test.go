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

func newLivenessTestDialer(alive wsAliveBounds) *Dialer {
	dialer := New(Options{
		ConnectTimeout:  time.Second,
		HeadersTimeout:  time.Second,
		BodyIdleTimeout: time.Second,
	})
	dialer.alive = alive
	return dialer
}

func livenessTestRequest(endpointURL string) Request {
	return Request{
		EndpointURL: endpointURL,
		Headers:     http.Header{"Authorization": []string{"Bearer sk-test"}},
		Body:        []byte(`{"model":"gpt-5-codex","stream":true}`),
		SessionID:   "sess-liveness",
		ProviderID:  1,
		EndpointID:  10,
	}
}

func livenessReadAll(t *testing.T, outcome Outcome) string {
	t.Helper()
	if outcome.Response == nil {
		t.Fatalf("WS 响应应可用，reason=%q err=%v", outcome.Reason, outcome.Err)
	}
	payload, err := io.ReadAll(outcome.Response.Body)
	if err != nil {
		t.Fatalf("读取合成 SSE 失败: %v", err)
	}
	if err := outcome.Response.Body.Close(); err != nil {
		t.Fatalf("关闭合成响应失败: %v", err)
	}
	return string(payload)
}

func TestWSLiveness(t *testing.T) {
	t.Run("slow_model_answers_ping_before_first_event", func(t *testing.T) {
		serverCtx, serverCancel := context.WithCancel(context.Background())
		pings := make(chan struct{}, 8)
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{
				OriginPatterns: []string{"*"},
				OnPingReceived: func(context.Context, []byte) bool {
					select {
					case pings <- struct{}{}:
					default:
					}
					return true
				},
			})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			go func() {
				for {
					if _, _, err := conn.Read(serverCtx); err != nil {
						return
					}
				}
			}()
			for i := 0; i < 2; i++ {
				select {
				case <-pings:
				case <-serverCtx.Done():
					return
				case <-time.After(500 * time.Millisecond):
					return
				}
			}
			for _, frame := range wsNativeDeltaEvents("resp_slow", "慢模型仍可推理") {
				if err := conn.Write(serverCtx, websocket.MessageText, []byte(frame)); err != nil {
					return
				}
			}
			<-serverCtx.Done()
		}))
		t.Cleanup(func() {
			serverCancel()
			server.Close()
		})

		dialer := newLivenessTestDialer(wsAliveBounds{quiet: 15 * time.Millisecond, pong: 100 * time.Millisecond})
		outcome := dialer.DialWS(context.Background(), livenessTestRequest(server.URL+"/v1/responses"))
		payload := livenessReadAll(t, outcome)
		if !strings.Contains(payload, `"type":"response.completed"`) {
			t.Fatalf("慢模型最终应收到完整事件，得到 %s", payload)
		}
	})

	t.Run("midstream_silence_pongs_then_completes", func(t *testing.T) {
		serverCtx, serverCancel := context.WithCancel(context.Background())
		requestSeen := make(chan struct{}, 1)
		pings := make(chan struct{}, 8)
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{
				OriginPatterns: []string{"*"},
				OnPingReceived: func(context.Context, []byte) bool {
					select {
					case pings <- struct{}{}:
					default:
					}
					return true
				},
			})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			go func() {
				for {
					if _, _, err := conn.Read(serverCtx); err != nil {
						return
					}
					select {
					case requestSeen <- struct{}{}:
					default:
					}
				}
			}()
			select {
			case <-requestSeen:
			case <-serverCtx.Done():
				return
			}
			for _, frame := range []string{
				`{"type":"response.created","response":{"id":"resp_mid"}}`,
				`{"type":"response.output_text.delta","delta":"先输出"}`,
			} {
				if err := conn.Write(serverCtx, websocket.MessageText, []byte(frame)); err != nil {
					return
				}
			}
			select {
			case <-pings:
			case <-serverCtx.Done():
				return
			case <-time.After(500 * time.Millisecond):
				return
			}
			if err := conn.Write(serverCtx, websocket.MessageText, []byte(`{"type":"response.completed","response":{"id":"resp_mid"}}`)); err != nil {
				return
			}
			<-serverCtx.Done()
		}))
		t.Cleanup(func() {
			serverCancel()
			server.Close()
		})

		dialer := newLivenessTestDialer(wsAliveBounds{quiet: 15 * time.Millisecond, pong: 100 * time.Millisecond})
		outcome := dialer.DialWS(context.Background(), livenessTestRequest(server.URL+"/v1/responses"))
		if outcome.Response == nil {
			t.Fatalf("首帧已到应返回响应: %+v", outcome)
		}
		payload, err := io.ReadAll(outcome.Response.Body)
		if err != nil {
			t.Fatalf("流中静默后应继续读完: %v", err)
		}
		_ = outcome.Response.Body.Close()
		if !strings.Contains(string(payload), `"type":"response.completed"`) {
			t.Fatalf("流中静默后缺少终态，得到 %s", payload)
		}
	})

	t.Run("hard_deadline_not_extended_by_pong", func(t *testing.T) {
		serverCtx, serverCancel := context.WithCancel(context.Background())
		var pings atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{
				OriginPatterns: []string{"*"},
				OnPingReceived: func(context.Context, []byte) bool {
					pings.Add(1)
					return true
				},
			})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			for {
				if _, _, err := conn.Read(serverCtx); err != nil {
					return
				}
			}
		}))
		t.Cleanup(func() {
			serverCancel()
			server.Close()
		})

		dialer := New(Options{
			ConnectTimeout:  time.Second,
			HeadersTimeout:  150 * time.Millisecond,
			BodyIdleTimeout: 150 * time.Millisecond,
		})
		dialer.alive = wsAliveBounds{quiet: 20 * time.Millisecond, pong: 80 * time.Millisecond}
		start := time.Now()
		outcome := dialer.DialWS(context.Background(), livenessTestRequest(server.URL+"/v1/responses"))
		elapsed := time.Since(start)
		if outcome.Response != nil {
			t.Fatal("硬时限到达后不应返回成功响应")
		}
		if outcome.Reason != DowngradeErrorPreFirstEvent {
			t.Fatalf("硬时限失败原因应为首事件前错误，得到 %q (err=%v)", outcome.Reason, outcome.Err)
		}
		if elapsed > time.Second {
			t.Fatalf("硬时限被 Pong 延长，耗时 %s", elapsed)
		}
		if pings.Load() < 2 {
			t.Fatalf("硬时限应发生在多次成功 Pong 之后，实际 Ping 次数=%d", pings.Load())
		}
	})

	t.Run("silent_unresponsive_bounded_and_no_replay", func(t *testing.T) {
		serverCtx, serverCancel := context.WithCancel(context.Background())
		var conns atomic.Int32
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			conns.Add(1)
			if _, _, err := conn.Read(serverCtx); err != nil {
				return
			}
			requests.Add(1)
			// 收到首帧后不再读取：不回应客户端 Ping，也不发任何事件。
			<-serverCtx.Done()
		}))
		t.Cleanup(func() {
			serverCancel()
			server.Close()
		})

		dialer := newLivenessTestDialer(wsAliveBounds{quiet: 15 * time.Millisecond, pong: 25 * time.Millisecond})
		dialer.options.HeadersTimeout = 2 * time.Second
		dialer.options.BodyIdleTimeout = 2 * time.Second
		start := time.Now()
		outcome := dialer.DialWS(context.Background(), livenessTestRequest(server.URL+"/v1/responses"))
		elapsed := time.Since(start)
		if outcome.Response != nil {
			t.Fatal("静默无响应连接不应成功")
		}
		if outcome.Reason != DowngradeErrorPreFirstEvent {
			t.Fatalf("静默失败原因应为首事件前错误，得到 %q", outcome.Reason)
		}
		if !outcome.Uncertain {
			t.Fatal("首帧已写出后结果未知，必须标记 Uncertain 且不得重播")
		}
		if elapsed > time.Second {
			t.Fatalf("静默无响应应在有界探活内结束，实际耗时 %s", elapsed)
		}
		if conns.Load() != 1 || requests.Load() != 1 {
			t.Fatalf("未知结果不得自动重放: conns=%d requests=%d", conns.Load(), requests.Load())
		}
	})

	t.Run("idle_fresh_reuse_skips_probe", func(t *testing.T) {
		serverCtx, serverCancel := context.WithCancel(context.Background())
		var pings atomic.Int32
		var upgrades atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{
				OriginPatterns: []string{"*"},
				OnPingReceived: func(context.Context, []byte) bool {
					pings.Add(1)
					return true
				},
			})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			upgrades.Add(1)
			for {
				if _, _, err := conn.Read(serverCtx); err != nil {
					return
				}
				for _, frame := range wsNativeDeltaEvents("resp_fresh", "ok") {
					if err := conn.Write(serverCtx, websocket.MessageText, []byte(frame)); err != nil {
						return
					}
				}
			}
		}))
		t.Cleanup(func() {
			serverCancel()
			server.Close()
		})

		fixedNow := time.Unix(1000, 0)
		dialer := New(Options{
			ConnectTimeout:  time.Second,
			HeadersTimeout:  time.Second,
			BodyIdleTimeout: time.Second,
			Now:             func() time.Time { return fixedNow },
		})
		dialer.alive = wsAliveBounds{quiet: 100 * time.Millisecond, pong: 100 * time.Millisecond}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		session := WithSession(ctx)
		req := livenessTestRequest(server.URL + "/v1/responses")
		first := wsReuseTestCleanDial(t, dialer, session, req)
		if first.Reused {
			t.Fatalf("首轮不应复用: %+v", first)
		}
		second := wsReuseTestCleanDial(t, dialer, session, req)
		if !second.Reused {
			t.Fatalf("新鲜空闲连接应立即复用且不额外探活: %+v", second)
		}
		if pings.Load() != 0 {
			t.Fatalf("新鲜空闲连接复用不应额外付 Ping RTT，实际=%d", pings.Load())
		}
		if upgrades.Load() != 1 {
			t.Fatalf("不应新建连接，握手数=%d", upgrades.Load())
		}
	})

	t.Run("idle_remote_close_evicted_early", func(t *testing.T) {
		serverCtx, serverCancel := context.WithCancel(context.Background())
		var upgrades atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			upgrades.Add(1)
			if _, _, err := conn.Read(serverCtx); err != nil {
				return
			}
			for _, frame := range wsNativeDeltaEvents("resp_close", "ok") {
				if err := conn.Write(serverCtx, websocket.MessageText, []byte(frame)); err != nil {
					return
				}
			}
			_ = conn.Close(websocket.StatusNormalClosure, "")
		}))
		t.Cleanup(func() {
			serverCancel()
			server.Close()
		})

		dialer := newLivenessTestDialer(wsAliveBounds{quiet: 30 * time.Second, pong: 20 * time.Second})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		slot := newSessionSlot(defaultIdleTTL)
		session := withSessionSlot(ctx, slot)
		req := livenessTestRequest(server.URL + "/v1/responses")
		first := wsReuseTestCleanDial(t, dialer, session, req)
		if first.Reused {
			t.Fatalf("首轮不应复用: %+v", first)
		}
		deadline := time.Now().Add(time.Second)
		for {
			slot.mu.Lock()
			idle := slot.idle
			slot.mu.Unlock()
			if idle == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("远端关闭后的空闲连接未被提前剔除")
			}
			time.Sleep(2 * time.Millisecond)
		}
		second := wsReuseTestCleanDial(t, dialer, session, req)
		if second.Reused {
			t.Fatalf("已被剔除的空闲连接不得复用: %+v", second)
		}
		if upgrades.Load() != 2 {
			t.Fatalf("应重新握手，握手数=%d", upgrades.Load())
		}
	})

	t.Run("idle_dead_probe_falls_back_full_before_send", func(t *testing.T) {
		serverCtx, serverCancel := context.WithCancel(context.Background())
		var connCounter atomic.Int32
		var mu sync.Mutex
		connFrames := map[int]string{}
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			conn, err := websocket.Accept(writer, request, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
			if err != nil {
				return
			}
			defer conn.CloseNow()
			id := int(connCounter.Add(1))
			_, data, err := conn.Read(serverCtx)
			if err != nil {
				return
			}
			mu.Lock()
			connFrames[id] = string(data)
			mu.Unlock()
			for _, frame := range wsNativeDeltaEvents(fmt.Sprintf("resp_%d_1", id), "ok") {
				if err := conn.Write(serverCtx, websocket.MessageText, []byte(frame)); err != nil {
					return
				}
			}
			if id == 1 {
				// 静默死链：不读控制帧，因而不回应 Pong，也不主动关闭。
				<-serverCtx.Done()
				return
			}
			for {
				if _, _, err := conn.Read(serverCtx); err != nil {
					return
				}
			}
		}))
		t.Cleanup(func() {
			serverCancel()
			server.Close()
		})

		var nowNano atomic.Int64
		nowNano.Store(time.Unix(1000, 0).UnixNano())
		dialer := New(Options{
			ConnectTimeout:  time.Second,
			HeadersTimeout:  time.Second,
			BodyIdleTimeout: time.Second,
			Now:             func() time.Time { return time.Unix(0, nowNano.Load()) },
		})
		dialer.alive = wsAliveBounds{quiet: 10 * time.Millisecond, pong: 30 * time.Millisecond}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		session := WithSession(ctx)

		user1 := wsNativeDeltaUser("turn 1")
		req := livenessTestRequest(server.URL + "/v1/responses")
		req.NativeDelta = true
		req.Body = wsNativeDeltaBody(t, []json.RawMessage{user1}, nil)
		first := wsReuseTestCleanDial(t, dialer, session, req)
		if first.Reused || first.ConnectMS == nil {
			t.Fatalf("首轮应为新建连接: %+v", first)
		}

		nowNano.Add(int64(time.Second))
		assistant1 := wsNativeDeltaAssistant("resp_1_1", "ok")
		req.Body = wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, wsNativeDeltaUser("turn 2")}, nil)
		second := wsReuseTestCleanDial(t, dialer, session, req)
		if second.Reused || second.ConnectMS == nil {
			t.Fatalf("探活确认死链后应在发帧前换新连接: %+v", second)
		}
		if second.Uncertain {
			t.Fatal("发帧前确认死链换新连接不属于结果未知")
		}
		if connCounter.Load() != 2 {
			t.Fatalf("应恰好新建一条连接，实际=%d", connCounter.Load())
		}
		mu.Lock()
		secondFrame := connFrames[2]
		mu.Unlock()
		fields, _ := wsNativeDeltaFrame(t, secondFrame)
		if _, has := fields["previous_response_id"]; has {
			t.Fatalf("换新连接必须发 full，不得带 previous_response_id: %s", secondFrame)
		}
		if items := wsNativeDeltaFrameInput(t, fields); len(items) != 3 {
			t.Fatalf("换新连接应发完整 input（3 项），实际 %d: %s", len(items), secondFrame)
		}
	})

	t.Run("session_cancel_closes_idle_socket", func(t *testing.T) {
		upstream := newWSReuseTestUpstream(t)
		dialer := newWSReuseTestDialer()
		ctx, cancel := context.WithCancel(context.Background())
		session := WithSession(ctx)
		req := wsReuseTestRequest(upstream.server.URL + "/v1/responses")
		wsReuseTestCleanDial(t, dialer, session, req)
		cancel()
		select {
		case <-upstream.closedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("入口会话取消后空闲上游连接未关闭")
		}
	})
}
