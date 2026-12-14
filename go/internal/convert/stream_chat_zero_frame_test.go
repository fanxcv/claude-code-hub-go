package convert

import (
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

// TestChatStreamContentWithoutEndFrameKeepsNormalTail 钉住兼容面：
// 已有正文但上游没发结束帧时，Flush 仍按既有行为补 delta 与正常 ChunkEnd。
func TestChatStreamContentWithoutEndFrameKeepsNormalTail(t *testing.T) {
	decoder := newChatStreamDecoder(ConvertCtx{
		ClientFormat: FormatClaude,
		TargetProto:  ProtocolOpenAIChat,
		Stream:       true,
	})
	raw := `data: {"choices":[{"index":0,"delta":{"content":"PONG"}}]}` + "\n\n"
	chunks := decoder.Push([]byte(raw))
	chunks = append(chunks, decoder.Flush()...)

	var text string
	ended := false
	for _, chunk := range chunks {
		if chunk.TextDelta != nil {
			text += *chunk.TextDelta
		}
		if chunk.Kind == ChunkEnd {
			if chunk.Failed {
				t.Fatal("已有正文不得按失败收尾")
			}
			ended = true
		}
	}
	if text != "PONG" {
		t.Fatalf("正文 = %q，期望 PONG", text)
	}
	if !ended {
		t.Fatalf("缺正常 ChunkEnd：%+v", chunks)
	}
}
