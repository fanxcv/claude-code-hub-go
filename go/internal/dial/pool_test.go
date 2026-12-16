package dial

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// burstBarrier 让同一轮的所有请求都到达服务端后才放行，确保一轮真的是并发突发，
// 而不是被串行化后复用同一条连接。
type burstBarrier struct {
	arrived atomic.Int32
	release chan struct{}
}

// TestBurstReusesIdleConnections 钉住「同一上游两轮各 burst 个并发之后，第二轮不再新建 TCP 连接」。
// 首轮四条连接读到 EOF 归还后必须都留在空闲池里：MaxIdleConnsPerHost 取 Go 默认零值（等同 2）时，
// 池只留两条、另两条被关闭，第二轮就会额外建连。
func TestBurstReusesIdleConnections(t *testing.T) {
	const burst = 4

	var newConnections atomic.Int32
	var idleTransitions atomic.Int32
	var currentBarrier atomic.Pointer[burstBarrier]

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if barrier := currentBarrier.Load(); barrier != nil {
			if barrier.arrived.Add(1) == burst {
				close(barrier.release)
			}
			select {
			case <-barrier.release:
			case <-request.Context().Done():
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			newConnections.Add(1)
		case http.StateIdle:
			idleTransitions.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	client, err := New(Options{})
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	defer client.Close()

	// 一轮 burst 个并发请求；每个响应都读到 EOF 并关闭——传输层在读到 EOF 的同一 goroutine 里
	// 就完成了「归还空闲池或按上限关闭」，故 join 之后池的状态已确定，无需 sleep。
	// 返回本轮新建的 TCP 连接数。
	round := func() int32 {
		before := newConnections.Load()
		currentBarrier.Store(&burstBarrier{release: make(chan struct{})})
		var waitGroup sync.WaitGroup
		for i := 0; i < burst; i++ {
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				response, err := client.RoundTrip(context.Background(), Request{Method: http.MethodGet, URL: server.URL})
				if err != nil {
					t.Errorf("RoundTrip 失败: %v", err)
					return
				}
				if _, err := io.Copy(io.Discard, response.Body); err != nil {
					t.Errorf("读取响应体失败: %v", err)
				}
				if err := response.Body.Close(); err != nil {
					t.Errorf("关闭响应体失败: %v", err)
				}
			}()
		}
		waitGroup.Wait()
		return newConnections.Load() - before
	}

	firstRoundCreated := round()
	if firstRoundCreated != burst {
		t.Fatalf("首轮 %d 个并发应各建一条连接，实际新建 %d", burst, firstRoundCreated)
	}
	if got := idleTransitions.Load(); got < burst {
		t.Fatalf("首轮四条连接都应写完响应并回到空闲态，实际空闲转移 %d", got)
	}

	secondRoundCreated := round()
	t.Logf("首轮新建 TCP=%d 第二轮新建 TCP=%d 总计=%d", firstRoundCreated, secondRoundCreated, newConnections.Load())
	if secondRoundCreated != 0 {
		t.Fatalf("第二轮突发应复用首轮归还的空闲连接、零新建，实际新建 %d 条（总计 %d）",
			secondRoundCreated, newConnections.Load())
	}
	if total := newConnections.Load(); total != burst {
		t.Fatalf("两轮之后总计应只有 %d 条 TCP 连接，实际 %d", burst, total)
	}
}

// TestTransportPoolDefaultsShared 钉住 h1 与 h2 两套传输拿到同一组有界池默认值，
// 且调用方显式给出的 MaxIdleConnsPerHost（含负值＝禁复用）不被默认值覆盖。
func TestTransportPoolDefaultsShared(t *testing.T) {
	transports := []struct {
		name      string
		transport *http.Transport
	}{
		{name: "h1", transport: newBaseTransport(Options{}, false)},
		{name: "h2", transport: newBaseTransport(Options{}, true)},
	}
	for _, item := range transports {
		if got := item.transport.MaxIdleConnsPerHost; got != defaultMaxIdleConnsPerHost {
			t.Fatalf("%s 每 host 空闲上限应为 %d，实际 %d", item.name, defaultMaxIdleConnsPerHost, got)
		}
		if got := item.transport.MaxIdleConns; got != defaultMaxIdleConns {
			t.Fatalf("%s 总空闲上限应为 %d，实际 %d", item.name, defaultMaxIdleConns, got)
		}
		if got := item.transport.IdleConnTimeout; got != defaultIdleConnTimeout {
			t.Fatalf("%s 空闲超时应为 %s，实际 %s", item.name, defaultIdleConnTimeout, got)
		}
	}

	explicit := newBaseTransport(Options{MaxIdleConnsPerHost: -1, DisableKeepAlives: true}, false)
	if got := explicit.MaxIdleConnsPerHost; got != -1 {
		t.Fatalf("显式负值（禁复用）必须原样保留，实际 %d", got)
	}
	if !explicit.DisableKeepAlives {
		t.Fatalf("DisableKeepAlives 必须传到传输层")
	}
	if explicit.ForceAttemptHTTP2 {
		t.Fatalf("h1 传输不应尝试 HTTP/2")
	}
	if !newBaseTransport(Options{}, true).ForceAttemptHTTP2 {
		t.Fatalf("h2 传输必须尝试 HTTP/2")
	}
}
