package forward

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
)

// declaredSSEChatJSONServer 模拟「头声明 text/event-stream、正文却是完整 Chat JSON」的错标上游。
func declaredSSEChatJSONServer(t *testing.T, body string) string {
	t.Helper()
	return streamServer(t, "text/event-stream", []string{body}, false).URL
}

// TestGateStreamAttemptChatJSONStreamDeclaredSSEDeliversPONG 钉住错标 SSE 在两种模式下的兼容：
// 上游 200 + text/event-stream，正文却是完整 Chat JSON（含 PONG），必须进入惰性兼容并交付正文。
func TestGateStreamAttemptChatJSONStreamDeclaredSSEDeliversPONG(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  gate.Mode
		gated bool
	}{
		{name: "enforce", mode: gate.ModeEnforce, gated: true},
		{name: "off", mode: gate.ModeOff, gated: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := declaredSSEChatJSONServer(t, chatJSONPlainPONG)
			deps := Deps{Dial: newTestDial(t), Facts: newStreamFacts(), Limits: Limits{RetryDelay: time.Millisecond}}
			result, err := ForwardStream(context.Background(), newTestPctx(t), chatJSONCandidate(url, 0), deps,
				StreamOptions{Format: convert.FormatClaude, GateMode: tc.mode})
			if err != nil {
				t.Fatalf("ForwardStream 失败: %v", err)
			}
			if result.Stream == nil {
				t.Fatal("错标 SSE 的完整 Chat JSON 应被兼容成流")
			}
			if result.Stream.attempt.Gated != tc.gated {
				t.Fatalf("Gated = %v，期望 %v", result.Stream.attempt.Gated, tc.gated)
			}
			received, outcome := consumeStream(t, result.Stream)
			if !strings.HasPrefix(string(received), "data: ") || !strings.Contains(string(received), "data: [DONE]") {
				t.Fatalf("错标 SSE 的正文未被兼容成 Chat SSE：%q", received)
			}
			if outcome.Kind != TerminalCompleted {
				t.Fatalf("终态 = %q，期望 %q（%v）", outcome.Kind, TerminalCompleted, outcome.Err)
			}
			clientBytes := convertChatStreamTo(t, received, convert.ProtocolAnthropicMessages, convert.FormatClaude)
			if !strings.Contains(clientBytes, "PONG") || !strings.Contains(clientBytes, "event: message_stop") {
				t.Fatalf("客户端没收到正文或终止事件：%q", clientBytes)
			}
		})
	}
}

// TestHedgeChatJSONStreamDeclaredSSEDeliversPONG 钉住竞速路径同款兼容：
// 错标成 SSE 的完整 Chat JSON 在竞速尝试里同样先兼容再门控，胜者交付 Chat SSE 与正常终态。
func TestHedgeChatJSONStreamDeclaredSSEDeliversPONG(t *testing.T) {
	url := declaredSSEChatJSONServer(t, chatJSONPlainPONG)
	harness := newHedgeHarness(t)

	result, err := ForwardStreamHedge(context.Background(), harness.pc, chatJSONCandidate(url, 5000),
		harness.deps, harness.options, harness.cfg)
	if err != nil {
		t.Fatalf("ForwardStreamHedge 失败: %v", err)
	}
	if result.Stream == nil {
		t.Fatal("错标 SSE 的完整 Chat JSON 应当被兼容成流并提交")
	}
	if !result.Stream.attempt.Gated {
		t.Fatal("竞速路径下兼容后的 SSE 应经过门控")
	}
	received, outcome := consumeStream(t, result.Stream)
	if !strings.HasPrefix(string(received), "data: ") || !strings.Contains(string(received), "data: [DONE]") {
		t.Fatalf("竞速交付字节不是 Chat SSE：%q", received)
	}
	if outcome.Kind != TerminalCompleted {
		t.Fatalf("终态 = %q，期望 %q（%v）", outcome.Kind, TerminalCompleted, outcome.Err)
	}
}

// TestAdaptChatJSONStreamDeclaredSSEFirstChunkDoesNotBlock 钉住正常 SSE 热路不缓冲到 EOF：
// 上游只发首片且不关闭时，首次 Read 必须立刻返回该片，不能等流结束。
func TestAdaptChatJSONStreamDeclaredSSEFirstChunkDoesNotBlock(t *testing.T) {
	reader, writer := io.Pipe()
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
	response := &dial.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       reader,
	}
	Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)

	first := "data: {\"choices\":[{\"delta\":{\"content\":\"PONG\"}}]}\n\n"
	go func() { _, _ = io.WriteString(writer, first) }()

	type readResult struct {
		data string
		err  error
	}
	done := make(chan readResult, 1)
	go func() {
		buffer := make([]byte, 32<<10)
		n, err := response.Body.Read(buffer)
		done <- readResult{data: string(buffer[:n]), err: err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("首次 Read 错误: %v", got.err)
		}
		if got.data != first {
			t.Fatalf("首次 Read = %q，期望首片原样 %q", got.data, first)
		}
	case <-time.After(500 * time.Millisecond):
		_ = response.Body.Close()
		t.Fatal("正常 SSE 首片被缓冲到 EOF：首次 Read 未及时返回")
	}
	if got := response.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("正常 SSE 的头被改写：%q", got)
	}
}

// TestAdaptChatJSONStreamDeclaredSSEUsesCallerBuffer 钉住正常 SSE 首读优先用调用者缓冲：
// 调用方只给 1 字节时，首次 Read 从源读走的也只能是 1 字节，不得额外缓冲 32KiB 探查块。
func TestAdaptChatJSONStreamDeclaredSSEUsesCallerBuffer(t *testing.T) {
	first := "data: {\"choices\":[{\"delta\":{\"content\":\"PONG\"}}]}\n\n"
	body := &countingBody{Reader: strings.NewReader(first)}
	response := &dial.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       body,
	}
	Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)

	buffer := make([]byte, 1)
	n, err := response.Body.Read(buffer)
	if err != nil {
		t.Fatalf("首次 Read 错误: %v", err)
	}
	if n != 1 {
		t.Fatalf("首次 Read 返回 %d 字节，期望 1", n)
	}
	if body.read != 1 {
		t.Fatalf("首次 Read 从源读走 %d 字节，正常 SSE 应只读调用者缓冲的 1 字节", body.read)
	}
	if got := response.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("正常 SSE 的头被改写：%q", got)
	}
}
