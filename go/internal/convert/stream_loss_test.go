package convert

import (
	"fmt"
	"testing"
)

// 本文件钉住「流式损失」的三条纪律：只记真实丢弃、每类每条流只记一次、方向恒为 response。
//
// 与非流式的 silent_drop_loss_test.go 分工：那边钉整份正文上的损失，本文件钉逐帧交付时到底
// 丢了什么——流式下的丢弃发生在帧与帧之间，非流式那条路根本走不到（chat 的迟到推理增量、
// 目标线对整块无承载位）。零噪声同样是被钉的对象：正常 ping、未映射事件、回放去重与上游错误
// 都不是损失，记了就会让每条流背一条假损失。

// TestStreamLossLateReasoningCountedOnce 钉住 chat 上游「文本已开始后再来推理增量」的记损。
//
// 该增量无法安放（Chat 线要求推理排在正文之前），解码器只能丢；丢要留痕，但连来三帧也只
// 该记一条——记的是「这条流丢了推理」，不是「丢了三帧」。
func TestStreamLossLateReasoningCountedOnce(t *testing.T) {
	chunk := func(delta string) string {
		return sseFrame("", fmt.Sprintf(
			`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":%s}]}`, delta))
	}
	input := chunk(`{"role":"assistant","content":""}`) +
		chunk(`{"content":"PONG"}`) +
		chunk(`{"reasoning_content":"迟到一"}`) +
		chunk(`{"reasoning_content":"迟到二"}`) +
		chunk(`{"reasoning_content":"迟到三"}`) +
		sseFrame("", `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`) +
		"data: [DONE]\n\n"

	pipe, ok := NewStreamPipe(ProtocolOpenAIChat, ProtocolAnthropicMessages,
		crossSceneCtx(ProtocolOpenAIChat, ProtocolAnthropicMessages, true))
	if !ok {
		t.Fatalf("建管道失败：chat -> anthropic")
	}
	pipe.Push([]byte(input))
	pipe.Flush()

	loss := pipe.Loss()
	if loss == nil || len(loss.Entries) != 1 {
		t.Fatalf("三次迟到推理应在一条流里只记一条损失，实际 %+v", loss)
	}
	entry := loss.Entries[0]
	if entry.Capability != LossThinkingBlock || entry.Action != LossDropped || entry.Direction != "response" {
		t.Fatalf("损失应为 %s/%s/response，实际 %+v", LossThinkingBlock, LossDropped, entry)
	}
}

// TestStreamLossUnsupportedBlockCountedOnce 钉住「跨线编码跳过不支持的实体块」的记损与去重。
//
// 三条线的编码器都把「目标线没有承载位」的块整块丢掉（外线 opaque 最常见的来源是 responses
// 的 web_search_call / mcp_call 项）：丢要留痕，同一类块连开三块仍只记一条。
func TestStreamLossUnsupportedBlockCountedOnce(t *testing.T) {
	webSearch := &Block{
		Kind:  BlockOpaque,
		Wire:  ProtocolOpenAIResponses,
		Value: NewObject().Set("type", NewString("web_search_call")),
	}
	for _, target := range []WireProtocol{ProtocolAnthropicMessages, ProtocolOpenAIChat} {
		t.Run(string(target), func(t *testing.T) {
			encoder, loss := lossTrackingEncoder(t, target)
			for index := 0; index < 3; index++ {
				encoder.Push(Chunk{Kind: ChunkBlockStart, BlockIndex: intPtr(index), Block: webSearch})
			}
			assertSingleLoss(t, loss, LossWebSearchTool)
		})
	}

	t.Run(string(ProtocolOpenAIResponses), func(t *testing.T) {
		encoder, loss := lossTrackingEncoder(t, ProtocolOpenAIResponses)
		mcpCall := &Block{
			Kind:  BlockOpaque,
			Wire:  ProtocolAnthropicMessages,
			Value: NewObject().Set("type", NewString("mcp_call")),
		}
		for index := 0; index < 3; index++ {
			encoder.Push(Chunk{Kind: ChunkBlockStart, BlockIndex: intPtr(index), Block: mcpCall})
		}
		assertSingleLoss(t, loss, LossMCPTool)
	})

	// 同线 opaque 在本线流式下有承载位（原样搬运一个 item）：不得记损。
	t.Run("same-wire-carried", func(t *testing.T) {
		encoder, loss := lossTrackingEncoder(t, ProtocolOpenAIResponses)
		encoder.Push(Chunk{Kind: ChunkBlockStart, BlockIndex: intPtr(0), Block: &Block{
			Kind:  BlockOpaque,
			Wire:  ProtocolOpenAIResponses,
			Value: NewObject().Set("type", NewString("web_search_call")).Set("id", NewString("ws_1")),
		}})
		encoder.Flush()
		if len(loss.entries) != 0 {
			t.Fatalf("同线 opaque 有承载位，不得记损，实际 %+v", loss.entries)
		}
	})
}

// TestStreamLossCleanStreamHasNoEntries 钉住「零损失零追加」：六向的正常流一条都不记。
func TestStreamLossCleanStreamHasNoEntries(t *testing.T) {
	for _, pair := range crossLinePairs() {
		for _, scene := range streamScenes() {
			t.Run(fmt.Sprintf("%s_to_%s/%s", pair.upstream, pair.client, scene.name), func(t *testing.T) {
				pipe, ok := NewStreamPipe(pair.upstream, pair.client, crossSceneCtx(pair.upstream, pair.client, true))
				if !ok {
					t.Fatalf("建管道失败：%s -> %s", pair.upstream, pair.client)
				}
				pipe.Push([]byte(upstreamSceneStream(pair.upstream, scene)))
				pipe.Flush()
				if loss := pipe.Loss(); loss != nil {
					t.Fatalf("无损正常流不得追加损失，实际 %+v", loss.Entries)
				}
			})
		}
	}
}

// lossTrackingEncoder 建一个挂了损失收集点的编码器（生产上由 NewStreamPipe 挂，见 stream.go）：
// 单建编码器拿不到收集点，白盒测试直接注入，才能覆盖「解码器走不到的块类型」。
func lossTrackingEncoder(t *testing.T, target WireProtocol) (StreamEncoder, *streamLoss) {
	t.Helper()
	loss := &streamLoss{}
	encoder, ok := NewStreamEncoder(target, ConvertCtx{
		ClientFormat: clientFormatOfProtocol(target),
		TargetProto:  ProtocolOpenAIResponses,
		Model:        "m",
		Stream:       true,
		streamLoss:   loss,
	})
	if !ok {
		t.Fatalf("建 %s 编码器失败", target)
	}
	return encoder, loss
}

func assertSingleLoss(t *testing.T, loss *streamLoss, capability string) {
	t.Helper()
	if len(loss.entries) != 1 {
		t.Fatalf("同一类块连开三块应只记一条损失，实际 %+v", loss.entries)
	}
	entry := loss.entries[0]
	if entry.Capability != capability || entry.Action != LossDropped || entry.Direction != "response" {
		t.Fatalf("损失应为 %s/%s/response，实际 %+v", capability, LossDropped, entry)
	}
}
