package dial

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
)

func TestHTTPTransportFacts(t *testing.T) {
	previousLevel := logx.CurrentLevel()
	if !logx.SetLevel(string(logx.LevelDebug)) {
		t.Fatal("设置 debug 日志级别失败")
	}
	t.Cleanup(func() { logx.SetLevel(previousLevel) })

	var logs bytes.Buffer
	var newConnections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConnections.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	client, err := New(Options{Logger: logx.New(&logs)})
	if err != nil {
		t.Fatalf("New 返回错误: %v", err)
	}
	defer client.Close()

	var priorTraceCalls atomic.Int32
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { priorTraceCalls.Add(1) },
	})

	for i := 0; i < 2; i++ {
		response, err := client.RoundTrip(ctx, Request{Method: http.MethodGet, URL: server.URL})
		if err != nil {
			t.Fatalf("第 %d 次请求失败: %v", i+1, err)
		}
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Fatalf("第 %d 次读取响应失败: %v", i+1, err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatalf("第 %d 次关闭响应失败: %v", i+1, err)
		}
	}

	if got := newConnections.Load(); got != 1 {
		t.Fatalf("两次串行请求应只新建一条连接，实际 %d", got)
	}
	if got := priorTraceCalls.Load(); got != 2 {
		t.Fatalf("既有 trace 应被保留并调用两次，实际 %d", got)
	}

	entries := parseTransportFacts(t, logs.String())
	if len(entries) != 2 {
		t.Fatalf("期望两条 HTTP 传输日志，实际 %d: %s", len(entries), logs.String())
	}
	assertTransportFact(t, entries[0], "HTTP/1.1", false)
	assertTransportFact(t, entries[1], "HTTP/1.1", true)

	t.Run("重定向多次取连接取最后一次", func(t *testing.T) {
		logs.Reset()
		redirectServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
			if request.URL.Path == "/final" {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("ok"))
				return
			}
			http.Redirect(w, request, "/final", http.StatusFound)
		}))
		defer redirectServer.Close()

		redirectClient, err := New(Options{Logger: logx.New(&logs)})
		if err != nil {
			t.Fatalf("New 返回错误: %v", err)
		}
		defer redirectClient.Close()

		response, err := redirectClient.RoundTrip(ctx, Request{Method: http.MethodGet, URL: redirectServer.URL})
		if err != nil {
			t.Fatalf("重定向请求失败: %v", err)
		}
		if _, err := io.Copy(io.Discard, response.Body); err != nil {
			t.Fatalf("读取重定向响应失败: %v", err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatalf("关闭重定向响应失败: %v", err)
		}

		redirectEntries := parseTransportFacts(t, logs.String())
		if len(redirectEntries) != 1 {
			t.Fatalf("重定向只应记录一条 HTTP 传输日志，实际 %d: %s", len(redirectEntries), logs.String())
		}
		assertTransportFact(t, redirectEntries[0], "HTTP/1.1", true)
	})
}

func parseTransportFacts(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("解析日志失败: %v (%s)", err, line)
		}
		if entry["event"] == "dial.http_transport" {
			entries = append(entries, entry)
		}
	}
	return entries
}

func assertTransportFact(t *testing.T, entry map[string]any, wantProtocol string, wantReused bool) {
	t.Helper()
	if entry["level"] != "debug" {
		t.Fatalf("日志级别应为 debug，实际 %v", entry["level"])
	}
	if entry["protocol"] != wantProtocol {
		t.Fatalf("协议应为 %s，实际 %v", wantProtocol, entry["protocol"])
	}
	reused, ok := entry["reused"].(bool)
	if !ok {
		t.Fatalf("缺少 reused 观测: %v", entry)
	}
	if reused != wantReused {
		t.Fatalf("reused 应为 %v，实际 %v", wantReused, reused)
	}
	wait, ok := entry["connectWaitMs"].(float64)
	if !ok || wait < 0 {
		t.Fatalf("缺少有效的 connectWaitMs: %v", entry)
	}
	for key := range entry {
		switch key {
		case "level", "event", "time", "protocol", "reused", "connectWaitMs":
		default:
			t.Fatalf("日志含预期外字段 %q: %v", key, entry)
		}
	}
}
