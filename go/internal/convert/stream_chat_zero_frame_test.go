package convert

import (
	"fmt"
	"strings"
	"testing"
)

// TestChatStreamZeroValidFramesFails 钉住零有效帧不得补正常尾：
// 空正文、裸错误体、超限未转换的裸 JSON、仅 [DONE] 都应以 ChunkEnd Failed 收尾。
func TestChatStreamZeroValidFramesFails(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{name: "空正文", raw: ""},
		{name: "裸错误", raw: `{"error":{"message":"boom","type":"invalid_request_error"}}`},
		{name: "超限未转换", raw: strings.Repeat("x", 1024)},
		{name: "仅终止哨兵", raw: "data: [DONE]\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decoder := newChatStreamDecoder(ConvertCtx{
				ClientFormat: FormatClaude,
				TargetProto:  ProtocolOpenAIChat,
				Stream:       true,
			})
			chunks := decoder.Push([]byte(tc.raw))
			chunks = append(chunks, decoder.Flush()...)
			if len(chunks) != 1 || chunks[0].Kind != ChunkEnd || !chunks[0].Failed {
				t.Fatalf("零有效帧应以 ChunkEnd Failed 收尾，实际 %+v", chunks)
			}
		})
	}
}

// TestChatStreamEmptyPayloadFramesFail 钉住无内容也无明确终态的帧序列不得补正常尾：
// 空对象、只有角色、choices:[] 仅 usage、空 finish_reason 都应以 ChunkEnd Failed 收尾。
func TestChatStreamEmptyPayloadFramesFail(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{name: "空对象", raw: "data: {}\n\ndata: [DONE]\n\n"},
		{name: "仅角色", raw: `data: {"choices":[{"index":0,"delta":{"role":"assistant"}}]}` + "\n\ndata: [DONE]\n\n"},
		{name: "仅用量", raw: `data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":0,"total_tokens":3}}` + "\n\ndata: [DONE]\n\n"},
		{name: "空结束原因", raw: `data: {"choices":[{"index":0,"delta":{},"finish_reason":""}]}` + "\n\ndata: [DONE]\n\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decoder := newChatStreamDecoder(ConvertCtx{
				ClientFormat: FormatClaude,
				TargetProto:  ProtocolOpenAIChat,
				Stream:       true,
			})
			chunks := decoder.Push([]byte(tc.raw))
			chunks = append(chunks, decoder.Flush()...)
			if len(chunks) == 0 || chunks[len(chunks)-1].Kind != ChunkEnd || !chunks[len(chunks)-1].Failed {
				t.Fatalf("无内容且无明确终态应以 ChunkEnd Failed 收尾，实际 %+v", chunks)
			}
			for _, chunk := range chunks[:len(chunks)-1] {
				if chunk.Kind == ChunkEnd || (chunk.Kind == ChunkDelta && chunk.StopReason != nil) {
					t.Fatalf("失败流不得出现正常终态：%+v", chunks)
				}
			}
		})
	}
}

// TestChatStreamExplicitFinishWithEmptyContentKeepsNormalEnd 钉住反向对照：
// 明确 stop/length/content_filter 即使正文为空也是有效终态，且 usage 统计保持不变。
func TestChatStreamExplicitFinishWithEmptyContentKeepsNormalEnd(t *testing.T) {
	cases := []struct {
		name   string
		finish string
		want   StopReason
	}{
		{name: "stop", finish: "stop", want: StopEndTurn},
		{name: "length", finish: "length", want: StopMaxTokens},
		{name: "content_filter", finish: "content_filter", want: StopContentFilte},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decoder := newChatStreamDecoder(ConvertCtx{
				ClientFormat: FormatClaude,
				TargetProto:  ProtocolOpenAIChat,
				Stream:       true,
			})
			raw := fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{},"finish_reason":%q}],"usage":{"prompt_tokens":2,"completion_tokens":0,"total_tokens":2}}`+"\n\ndata: [DONE]\n\n", tc.finish)
			chunks := decoder.Push([]byte(raw))
			chunks = append(chunks, decoder.Flush()...)

			var gotStop *StopReason
			var gotUsage *Usage
			ended := false
			for _, chunk := range chunks {
				switch chunk.Kind {
				case ChunkDelta:
					if chunk.StopReason != nil {
						gotStop = chunk.StopReason
					}
					if chunk.Usage != nil {
						gotUsage = chunk.Usage
					}
				case ChunkEnd:
					if chunk.Failed {
						t.Fatalf("明确 %s 不得按失败收尾：%+v", tc.finish, chunks)
					}
					ended = true
				}
			}
			if !ended {
				t.Fatalf("明确 %s 缺正常 ChunkEnd：%+v", tc.finish, chunks)
			}
			if gotStop == nil || *gotStop != tc.want {
				t.Fatalf("明确 %s 的 stop_reason = %v，期望 %q", tc.finish, gotStop, tc.want)
			}
			if gotUsage == nil || gotUsage.InputTokens == nil || *gotUsage.InputTokens != 2 {
				t.Fatalf("usage 统计被改动：%+v", gotUsage)
			}
		})
	}
}

// TestChatStreamContentWithoutEndFrameFails 钉住：已有正文但无 finish_reason 与 [DONE] 时，
// 传输 EOF 不得补成功尾；已交付正文保留，ChunkEnd 必须标记失败。
func TestChatStreamContentWithoutEndFrameFails(t *testing.T) {
	decoder := newChatStreamDecoder(ConvertCtx{
		ClientFormat: FormatClaude,
		TargetProto:  ProtocolOpenAIChat,
		Stream:       true,
	})
	raw := `data: {"choices":[{"index":0,"delta":{"content":"PONG"}}]}` + "\n\n"
	chunks := decoder.Push([]byte(raw))
	chunks = append(chunks, decoder.Flush()...)

	var text string
	failed := false
	for _, chunk := range chunks {
		if chunk.TextDelta != nil {
			text += *chunk.TextDelta
		}
		if chunk.Kind == ChunkDelta && chunk.StopReason != nil {
			t.Fatalf("缺协议结束不得发正常 stop_reason：%+v", chunk)
		}
		if chunk.Kind == ChunkEnd {
			if !chunk.Failed {
				t.Fatal("已有正文但无 finish_reason/[DONE] 不得按成功收尾")
			}
			failed = true
		}
	}
	if text != "PONG" {
		t.Fatalf("正文 = %q，期望 PONG", text)
	}
	if !failed {
		t.Fatalf("缺失败收尾 ChunkEnd：%+v", chunks)
	}
}
