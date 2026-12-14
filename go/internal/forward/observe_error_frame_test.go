package forward

import (
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
)

// 流内错误帧的归因钉子：三线错误形态都必须被观测器认成上游错误。
//
// 解码器已按 ChunkEnd.Failed 停止补成功尾；观测器若认不出同一帧，终态会落成
// TerminalUpstreamTruncated（渠道被当成「正文没传完」），与客户端看到的失败语义不一致。
func TestObserverProtocolErrorFramesAreUpstreamError(t *testing.T) {
	cases := []struct {
		name   string
		format convert.ClientFormat
		frames string
		want   string
	}{
		{
			name:   "anthropic-event-error",
			format: convert.FormatClaude,
			frames: "event: error\n" +
				`data: {"type":"error","error":{"type":"overloaded_error","message":"anthropic boom"}}` + "\n\n",
			want: "anthropic boom",
		},
		{
			name:   "chat-top-level-error",
			format: convert.FormatOpenAI,
			frames: "data: " + `{"error":{"type":"server_error","message":"chat boom"}}` + "\n\n",
			want:   "chat boom",
		},
		{
			name:   "responses-error-event",
			format: convert.FormatResponse,
			frames: "event: error\n" +
				`data: {"type":"error","code":"server_error","message":"responses boom"}` + "\n\n",
			want: "responses boom",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observer := newTestObserver(tc.format, 4096, 4096)
			observer.Push([]byte(tc.frames))
			snapshot := observer.Snapshot()

			if snapshot.ErrorText != tc.want {
				t.Fatalf("ErrorText = %q，期望 %q", snapshot.ErrorText, tc.want)
			}
			if snapshot.CompletionMarker {
				t.Fatal("错误帧不得算作完成标记")
			}
			if got := terminalKindFor(PumpCompletion{}, snapshot); got != TerminalUpstreamError {
				t.Fatalf("终态 = %s，期望 %s", got, TerminalUpstreamError)
			}
		})
	}
}

// TestObserverErrorOutranksTrailingSuccessMarker 钉住错误帧之后即便出现成功标记，
// 归因仍是上游错误：解码器已丢弃后续帧，观测器不能把它翻成完成。
func TestObserverErrorOutranksTrailingSuccessMarker(t *testing.T) {
	cases := []struct {
		name   string
		format convert.ClientFormat
		frames string
		want   string
	}{
		{
			name:   "anthropic-event-error-then-message-stop",
			format: convert.FormatClaude,
			frames: "event: error\n" +
				`data: {"type":"error","error":{"type":"overloaded_error","message":"anthropic boom"}}` + "\n\n" +
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			want: "anthropic boom",
		},
		{
			name:   "chat-top-level-error-then-done",
			format: convert.FormatOpenAI,
			frames: "data: " + `{"error":{"type":"server_error","message":"chat boom"}}` + "\n\n" +
				"data: [DONE]\n\n",
			want: "chat boom",
		},
		{
			name:   "responses-error-then-completed",
			format: convert.FormatResponse,
			frames: "event: error\n" +
				`data: {"type":"error","code":"server_error","message":"responses boom"}` + "\n\n" +
				"event: response.completed\n" +
				`data: {"type":"response.completed","response":{"status":"completed","output":[]}}` + "\n\n",
			want: "responses boom",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			observer := newTestObserver(tc.format, 4096, 4096)
			observer.Push([]byte(tc.frames))
			snapshot := observer.Snapshot()

			if snapshot.ErrorText != tc.want {
				t.Fatalf("ErrorText = %q，期望 %q", snapshot.ErrorText, tc.want)
			}
			if got := terminalKindFor(PumpCompletion{}, snapshot); got != TerminalUpstreamError {
				t.Fatalf("终态 = %s，期望 %s", got, TerminalUpstreamError)
			}
		})
	}
}
