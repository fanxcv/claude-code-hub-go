package ws

import (
	"testing"
)

func TestWSTerminalFailureIsStickyAndBlocksContinuation(t *testing.T) {
	cases := []struct {
		name       string
		eventType  string
		failStream string
	}{
		{
			name:       "error",
			eventType:  "error",
			failStream: "data: {\"type\":\"error\",\"error\":{\"code\":\"server_error\",\"message\":\"boom\"}}\n\n",
		},
		{
			name:       "response_error",
			eventType:  "response.error",
			failStream: "data: {\"type\":\"response.error\",\"error\":{\"code\":\"server_error\",\"message\":\"boom\"}}\n\n",
		},
		{
			name:       "response_failed",
			eventType:  "response.failed",
			failStream: "data: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_failed_1\",\"status\":\"failed\",\"output\":[]}}\n\n",
		},
		{
			name:       "response_incomplete",
			eventType:  "response.incomplete",
			failStream: "data: {\"type\":\"response.incomplete\",\"response\":{\"id\":\"resp_failed_1\",\"status\":\"incomplete\",\"output\":[]}}\n\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lateCompleted := `data: {"type":"response.completed","response":{"id":"resp_failed_1","status":"completed","output":[{"type":"message","id":"msg_late","role":"assistant","content":[{"type":"output_text","text":"late"}]}]}}` + "\n\n"
			stream := "data: {\"type\":\"response.output_text.delta\",\"delta\":\"first\"}\n\n" +
				tc.failStream + lateCompleted +
				"data: {\"type\":\"response.output_text.delta\",\"delta\":\"after\"}\n\n"
			inner := sseInner(stream)
			server := startEdge(t, inner)
			conn, ctx := dialEdge(t, server)

			sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m","store":false,"input":[{"role":"user","content":"hello"}]}`)
			if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.output_text.delta" {
				t.Fatalf("首个事件不符: %#v", frame)
			}
			if frame := readJSONFrame(t, ctx, conn); frame["type"] != tc.eventType {
				t.Fatalf("失败终态事件不符: %#v", frame)
			}
			// 失败锁定后非终态通知继续透传，迟到的 completed 不得转发给客户端。
			after := readJSONFrame(t, ctx, conn)
			if after["type"] != "response.output_text.delta" || after["delta"] != "after" {
				t.Fatalf("失败后非终态帧应继续透传且迟到成功不得覆盖: %#v", after)
			}

			sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m","store":false,"previous_response_id":"resp_failed_1","input":[{"role":"user","content":"next"}]}`)
			miss := readJSONFrame(t, ctx, conn)
			errorBody, ok := miss["error"].(map[string]any)
			if miss["type"] != "error" || !ok || errorBody["code"] != "previous_response_not_found" {
				t.Fatalf("失败轮不得提交续接历史: %#v", miss)
			}
			if inner.turnCount() != 1 {
				t.Fatalf("未命中的续接不得调用 handler，实得 %d 轮", inner.turnCount())
			}
		})
	}
}

func TestWSTerminalCompletionAliases(t *testing.T) {
	t.Run("done_without_response_object", func(t *testing.T) {
		inner := sseInner("data: {\"type\":\"response.done\"}\n\n")
		server := startEdge(t, inner)
		conn, ctx := dialEdge(t, server)

		sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m","store":false,"input":[{"role":"user","content":"hello"}]}`)
		frame := readJSONFrame(t, ctx, conn)
		if frame["type"] != "response.done" {
			t.Fatalf("response.done 应作为终态透传: %#v", frame)
		}
		if _, hasResponse := frame["response"]; hasResponse {
			t.Fatalf("无 response 对象的 done 不得凭空补对象: %#v", frame)
		}

		sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m","store":false,"previous_response_id":"resp_missing","input":[{"role":"user","content":"next"}]}`)
		miss := readJSONFrame(t, ctx, conn)
		errorBody, ok := miss["error"].(map[string]any)
		if miss["type"] != "error" || !ok || errorBody["code"] != "previous_response_not_found" {
			t.Fatalf("无对象的 done 不得提交续接历史: %#v", miss)
		}
		if inner.turnCount() != 1 {
			t.Fatalf("未命中的续接不得调用 handler，实得 %d 轮", inner.turnCount())
		}
	})

	t.Run("done_with_complete_response_object", func(t *testing.T) {
		first := `data: {"type":"response.done","response":{"id":"resp_done_1","status":"completed","output":[{"type":"message","id":"msg_done_1","role":"assistant","content":[{"type":"output_text","text":"one"}]}]}}` + "\n\n"
		second := `data: {"type":"response.completed","response":{"id":"resp_done_2","status":"completed","output":[{"type":"message","id":"msg_done_2","role":"assistant","content":[{"type":"output_text","text":"two"}]}]}}` + "\n\n"
		inner := scriptedSSEInner([]string{first, second})
		server := startEdge(t, inner)
		conn, ctx := dialEdge(t, server)

		sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m","store":false,"input":[{"role":"user","content":"hello"}]}`)
		if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.done" {
			t.Fatalf("兼容完成终态不符: %#v", frame)
		}
		sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m","store":false,"previous_response_id":"resp_done_1","input":[{"role":"user","content":"next"}]}`)
		if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
			t.Fatalf("带完整对象的 done 应可续接: %#v", frame)
		}
		if inner.turnCount() != 2 {
			t.Fatalf("续接应调用 handler，实得 %d 轮", inner.turnCount())
		}
		_, fields := decodeRecordedBody(t, 1, inner)
		requireNoPreviousResponseID(t, fields)
		if items := decodeInputItems(t, fields); len(items) != 3 {
			t.Fatalf("续接应展开首轮输入、输出与新输入，实得 %d 项: %s", len(items), fields["input"])
		}
	})

	t.Run("done_sentinel_does_not_fabricate_completed_object", func(t *testing.T) {
		inner := sseInner("data: [DONE]\n\n")
		server := startEdge(t, inner)
		conn, ctx := dialEdge(t, server)

		sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m","store":false,"input":[{"role":"user","content":"hello"}]}`)
		frame := readJSONFrame(t, ctx, conn)
		if frame["type"] != "response.done" {
			t.Fatalf("[DONE] 应补无对象的兼容结束事件: %#v", frame)
		}
		if _, hasResponse := frame["response"]; hasResponse {
			t.Fatalf("[DONE] 不得凭空生成 response 对象: %#v", frame)
		}

		sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m","store":false,"previous_response_id":"resp_missing","input":[{"role":"user","content":"next"}]}`)
		miss := readJSONFrame(t, ctx, conn)
		errorBody, ok := miss["error"].(map[string]any)
		if miss["type"] != "error" || !ok || errorBody["code"] != "previous_response_not_found" {
			t.Fatalf("[DONE] 后不得提交续接历史: %#v", miss)
		}
		if inner.turnCount() != 1 {
			t.Fatalf("未命中的续接不得调用 handler，实得 %d 轮", inner.turnCount())
		}
	})
}

func TestWSUnknownBusinessFrameDoesNotEndTurn(t *testing.T) {
	t.Run("unknown_before_completed", func(t *testing.T) {
		unknown := `data: {"type":"response.output_text.done","text":"done"}` + "\n\n"
		completed := `data: {"type":"response.completed","response":{"id":"resp_unknown_1","status":"completed","output":[]}}` + "\n\n"
		inner := scriptedSSEInner([]string{unknown + completed, completed})
		server := startEdge(t, inner)
		conn, ctx := dialEdge(t, server)

		sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m"}`)
		if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.output_text.done" {
			t.Fatalf("未知业务帧应原样透传: %#v", frame)
		}
		if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
			t.Fatalf("未知业务帧不得提前结束本轮: %#v", frame)
		}
		sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m"}`)
		if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.completed" {
			t.Fatalf("终态后连接应可继续下一轮: %#v", frame)
		}
	})

	t.Run("unknown_alone_still_missing_terminal", func(t *testing.T) {
		inner := sseInner("data: {\"type\":\"response.output_text.done\",\"text\":\"done\"}\n\n")
		server := startEdge(t, inner)
		conn, ctx := dialEdge(t, server)

		sendCreateFrame(t, ctx, conn, `{"type":"response.create","model":"m"}`)
		if frame := readJSONFrame(t, ctx, conn); frame["type"] != "response.output_text.done" {
			t.Fatalf("未知业务帧应原样透传: %#v", frame)
		}
		frame := readJSONFrame(t, ctx, conn)
		errorBody, ok := frame["error"].(map[string]any)
		if frame["type"] != "error" || !ok || errorBody["code"] != "stream_ended_without_terminal" {
			t.Fatalf("未知业务帧不得被当作终态: %#v", frame)
		}
	})
}
