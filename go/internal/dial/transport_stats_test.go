package dial

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/transportstats"
	"github.com/fanxcv/claude-code-hub-go/go/internal/transportstats/transportstatstest"
)

// TestHTTPTransportCountsRealResponses 钉住累计计数不依赖 Debug 日志：
// Logger 为 nil 时真实响应仍要落进 reused/new（缺失 GotConn 才记 unknown）。
func TestHTTPTransportCountsRealResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte("ok"))
	}))
	defer server.Close()

	client, err := New(Options{})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	defer client.Close()

	before := transportstats.Snapshot()
	for turn := 0; turn < 2; turn++ {
		response, err := client.RoundTrip(context.Background(), Request{Method: http.MethodGet, URL: server.URL})
		if err != nil {
			t.Fatalf("第 %d 次请求失败: %v", turn+1, err)
		}
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Fatalf("第 %d 次读取响应失败: %v", turn+1, err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatalf("第 %d 次关闭响应失败: %v", turn+1, err)
		}
	}
	after := transportstats.Snapshot()

	transportstatstest.AssertDelta(t, before, after, 1, "http", "h1", "new")
	transportstatstest.AssertDelta(t, before, after, 1, "http", "h1", "reused")
	transportstatstest.AssertDelta(t, before, after, 0, "http", "h1", "unknown")
	transportstatstest.AssertDelta(t, before, after, 0, "http", "h2", "new")
}

func TestHTTPTransportCountsHTTP2Responses(t *testing.T) {
	server, tlsTransport := tlsTestServer(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusOK)
	}))
	client, err := New(Options{HTTP2Enabled: func(context.Context) bool { return true }})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	defer client.Close()
	patchTLS(client, tlsTransport)

	before := transportstats.Snapshot()
	response, err := client.RoundTrip(context.Background(), Request{Method: http.MethodGet, URL: server.URL})
	if err != nil {
		t.Fatalf("HTTP/2 请求失败: %v", err)
	}
	if response.Proto != "HTTP/2.0" {
		t.Fatalf("本用例应走 HTTP/2，实际 %q", response.Proto)
	}
	if err := response.Body.Close(); err != nil {
		t.Fatalf("关闭响应失败: %v", err)
	}

	transportstatstest.AssertDelta(t, before, transportstats.Snapshot(), 1, "http", "h2", "new")
}
