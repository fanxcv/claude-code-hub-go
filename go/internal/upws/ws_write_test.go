package upws

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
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

type wsWriteTestConn struct {
	closed    chan struct{}
	closeOnce sync.Once
	write     func([]byte) (int, error)
	mu        sync.Mutex
	written   int
}

func newWSWriteTestConn() *wsWriteTestConn {
	return &wsWriteTestConn{closed: make(chan struct{})}
}

func newBlockingWSWriteTestConn() *wsWriteTestConn {
	conn := newWSWriteTestConn()
	conn.write = func([]byte) (int, error) {
		<-conn.closed
		return 0, io.ErrClosedPipe
	}
	return conn
}

func (c *wsWriteTestConn) Read([]byte) (int, error) {
	<-c.closed
	return 0, io.EOF
}

func (c *wsWriteTestConn) Write(p []byte) (int, error) {
	select {
	case <-c.closed:
		return 0, io.ErrClosedPipe
	default:
	}
	if c.write == nil {
		c.mu.Lock()
		c.written += len(p)
		c.mu.Unlock()
		return len(p), nil
	}
	n, err := c.write(p)
	if n > 0 {
		c.mu.Lock()
		c.written += n
		c.mu.Unlock()
	}
	return n, err
}

func (c *wsWriteTestConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *wsWriteTestConn) writtenBytes() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.written
}

type wsWriteTestRoundTripper func(*http.Request) (*http.Response, error)

func (f wsWriteTestRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func dialWSWriteTestConn(t *testing.T, rwc io.ReadWriteCloser) *websocket.Conn {
	t.Helper()
	client := &http.Client{Transport: wsWriteTestRoundTripper(func(req *http.Request) (*http.Response, error) {
		key := req.Header.Get("Sec-WebSocket-Key")
		accept := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		header := http.Header{}
		header.Set("Connection", "Upgrade")
		header.Set("Upgrade", "websocket")
		header.Set("Sec-WebSocket-Accept", base64.StdEncoding.EncodeToString(accept[:]))
		return &http.Response{
			StatusCode: http.StatusSwitchingProtocols,
			Status:     "101 Switching Protocols",
			Header:     header,
			Body:       rwc,
			Request:    req,
		}, nil
	})}
	conn, _, err := websocket.Dial(context.Background(), "ws://example.test/v1/responses", &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		t.Fatalf("建立测试 WS 连接失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return conn
}

func TestWSWriteProgressLargeFrameReachesPeerAsSingleMessage(t *testing.T) {
	payload := strings.Repeat("x", 3*wsWriteChunkSize)
	body := []byte(`{"model":"gpt-5-codex","stream":true,"input":"` + payload + `"}`)
	expected, err := createFrame(body)
	if err != nil {
		t.Fatalf("构造首帧失败: %v", err)
	}
	if len(expected) <= wsWriteChunkSize {
		t.Fatalf("测试帧应大于分块阈值，长度=%d", len(expected))
	}
	received := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"*"}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(int64(len(expected)) + 1024)
		typ, data, err := conn.Read(r.Context())
		if err != nil || typ != websocket.MessageText {
			return
		}
		received <- append([]byte(nil), data...)
		for _, frame := range []string{
			`{"type":"response.created","response":{"id":"resp_write","model":"gpt-5-codex"}}`,
			`{"type":"response.output_text.delta","delta":"ok"}`,
			`{"type":"response.completed","response":{"usage":{"input_tokens":3,"output_tokens":1}}}`,
		} {
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(frame)); err != nil {
				return
			}
		}
	}))
	defer server.Close()

	dialer := New(Options{ConnectTimeout: 2 * time.Second, HeadersTimeout: 2 * time.Second, BodyIdleTimeout: 2 * time.Second})
	outcome := dialer.DialWS(context.Background(), Request{
		EndpointURL: server.URL + "/v1/responses",
		Headers:     http.Header{"Authorization": []string{"Bearer sk-test"}},
		Body:        body,
		SessionID:   "sess-write",
		ProviderID:  1,
		EndpointID:  10,
	})
	if outcome.Response == nil {
		t.Fatalf("WS 拨号应成功，得到 reason=%q err=%v", outcome.Reason, outcome.Err)
	}
	if _, err := io.ReadAll(outcome.Response.Body); err != nil {
		t.Fatalf("读取合成 SSE 失败: %v", err)
	}
	if err := outcome.Response.Body.Close(); err != nil {
		t.Fatalf("关闭合成响应失败: %v", err)
	}
	select {
	case data := <-received:
		if !bytes.Equal(data, expected) {
			t.Fatalf("对端收到的消息与原始帧不一致: got=%d want=%d", len(data), len(expected))
		}
	default:
		t.Fatal("对端未收到完整请求消息")
	}
}

func TestWSWriteProgressStalledWriteFailsBeforeHardDeadline(t *testing.T) {
	fake := newBlockingWSWriteTestConn()
	conn := dialWSWriteTestConn(t, fake)
	policy := wsWritePolicy{stall: 60 * time.Millisecond, chunkSize: 4096}
	frame := bytes.Repeat([]byte("a"), 2*4096)
	start := time.Now()
	err := writeWSMessage(context.Background(), conn, frame, 2*time.Second, policy)
	if !errors.Is(err, errWSWriteStalled) {
		t.Fatalf("期望写停滞错误，得到 %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("写停滞应在硬时限前失败，耗时 %s", elapsed)
	}
	select {
	case <-fake.closed:
	default:
		t.Fatal("写失败后连接应关闭且不得复用")
	}
}

func TestWSWriteProgressCloseFlushStallIsBounded(t *testing.T) {
	fake := newWSWriteTestConn()
	fake.write = func(p []byte) (int, error) {
		if len(p) <= 64 {
			<-fake.closed
			return 0, io.ErrClosedPipe
		}
		return len(p), nil
	}
	conn := dialWSWriteTestConn(t, fake)
	policy := wsWritePolicy{stall: 60 * time.Millisecond, chunkSize: 4096}
	frame := bytes.Repeat([]byte("b"), 2*4096)
	start := time.Now()
	err := writeWSMessage(context.Background(), conn, frame, 2*time.Second, policy)
	if !errors.Is(err, errWSWriteStalled) {
		t.Fatalf("期望收尾 flush 停滞错误，得到 %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("收尾 flush 停滞应在硬时限前失败，耗时 %s", elapsed)
	}
}

func TestWSWriteProgressContinuousSlowWritesNotStalled(t *testing.T) {
	fake := newWSWriteTestConn()
	const writeDelay = 15 * time.Millisecond
	var writes atomic.Int32
	fake.write = func(p []byte) (int, error) {
		writes.Add(1)
		timer := time.NewTimer(writeDelay)
		defer timer.Stop()
		select {
		case <-timer.C:
			return len(p), nil
		case <-fake.closed:
			return 0, io.ErrClosedPipe
		}
	}
	conn := dialWSWriteTestConn(t, fake)
	policy := wsWritePolicy{stall: 120 * time.Millisecond, chunkSize: 4096}
	frame := bytes.Repeat([]byte("c"), 12*4096)
	start := time.Now()
	err := writeWSMessage(context.Background(), conn, frame, 2*time.Second, policy)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("持续有写入进展不应被判定停滞: %v", err)
	}
	if elapsed <= policy.stall {
		t.Fatalf("测试总耗时 %s 未超过单个停滞阈值，无法证明计时器被延长", elapsed)
	}
	if writes.Load() < 2 || fake.writtenBytes() < len(frame) {
		t.Fatalf("期望完整写入并多次取得进展，writes=%d bytes=%d", writes.Load(), fake.writtenBytes())
	}
}

func TestWSWriteProgressSmallFrameHasBoundedWait(t *testing.T) {
	fake := newBlockingWSWriteTestConn()
	conn := dialWSWriteTestConn(t, fake)
	frame := []byte(`{"type":"response.create","model":"small"}`)
	policy := wsWritePolicy{stall: 60 * time.Millisecond, chunkSize: wsWriteChunkSize}
	start := time.Now()
	err := writeWSMessage(context.Background(), conn, frame, 2*time.Second, policy)
	if !errors.Is(err, errWSWriteStalled) {
		t.Fatalf("期望小帧写等待上限命中停滞，得到 %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("小帧写等待应有界并在硬时限前结束，耗时 %s", elapsed)
	}
}

func TestWSWriteProgressParentCancelPreserved(t *testing.T) {
	fake := newBlockingWSWriteTestConn()
	conn := dialWSWriteTestConn(t, fake)
	policy := wsWritePolicy{stall: 5 * time.Second, chunkSize: 4096}
	frame := bytes.Repeat([]byte("e"), 2*4096)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(40 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := writeWSMessage(ctx, conn, frame, 5*time.Second, policy)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("期望调用方取消错误，得到 %v", err)
	}
	if errors.Is(err, errWSWriteStalled) {
		t.Fatalf("调用方取消不应被误判为写停滞: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("取消应及时结束写入，耗时 %s", elapsed)
	}
}

func TestWSWriteProgressStoppedTimerDoesNotAffectNextWrite(t *testing.T) {
	fake := newWSWriteTestConn()
	conn := dialWSWriteTestConn(t, fake)
	policy := wsWritePolicy{stall: 40 * time.Millisecond, chunkSize: 4096}
	frame := bytes.Repeat([]byte("f"), 2*4096)
	for round := 0; round < 2; round++ {
		if err := writeWSMessage(context.Background(), conn, frame, 2*time.Second, policy); err != nil {
			t.Fatalf("第 %d 轮写入失败: %v", round+1, err)
		}
		select {
		case <-fake.closed:
			t.Fatalf("第 %d 轮写入后连接被提前关闭", round+1)
		default:
		}
		time.Sleep(3 * policy.stall)
	}
}
