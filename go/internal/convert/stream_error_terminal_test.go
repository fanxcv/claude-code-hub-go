package convert

import (
	"strings"
	"testing"
)

// 流内错误帧的收尾钉子：上游在正文之后宣告失败，客户端不得收到成功终止帧。
//
// 三条上游线的错误帧形态不同：Anthropic 是 `event: error` + type/error 对象；Chat 是 data
// 顶层 error；Responses 是 `event: error` + 顶层 code/message。解码器若把它们当未知事件忽略，
// 随后的 Flush 会补上正常终止帧，客户端把半截正文当完整响应（伪成功）。故这里按六条跨线方向
// 逐一钉住「保留已发正文、不再发成功尾、错误原文不外泄」。
const streamErrorSecret = "upstream-boom-secret"

func anthropicErrorFrameStream() string {
	return sseFrame("message_start", `{"type":"message_start","message":{"id":"msg_err","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":1}}}`) +
		sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"PONG"}}`) +
		sseFrame("error", `{"type":"error","error":{"type":"overloaded_error","message":`+jsonString(streamErrorSecret)+`}}`)
}

func chatErrorFrameStream() string {
	return chatChunk(`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`) +
		chatChunk(`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":"PONG"}}]}`) +
		chatChunk(`{"error":{"type":"server_error","message":`+jsonString(streamErrorSecret)+`}}`)
}

func responsesErrorFrameStream() string {
	return sseFrame("response.created", `{"type":"response.created","response":{"id":"resp_err","model":"m","status":"in_progress","output":[]}}`) +
		sseFrame("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"i1","delta":"PONG"}`) +
		sseFrame("error", `{"type":"error","code":"server_error","message":`+jsonString(streamErrorSecret)+`}`)
}

func errorFrameStream(upstream WireProtocol) string {
	switch upstream {
	case ProtocolAnthropicMessages:
		return anthropicErrorFrameStream()
	case ProtocolOpenAIChat:
		return chatErrorFrameStream()
	case ProtocolOpenAIResponses:
		return responsesErrorFrameStream()
	default:
		panic("未覆盖的上游线 " + string(upstream))
	}
}

// errorFrameThenSuccessStream 在错误帧之后追加该线原本的成功收尾，用于钉住「后续帧不再发成功」。
func errorFrameThenSuccessStream(upstream WireProtocol) string {
	switch upstream {
	case ProtocolAnthropicMessages:
		return anthropicErrorFrameStream() +
			sseFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`) +
			sseFrame("message_stop", `{"type":"message_stop"}`)
	case ProtocolOpenAIChat:
		return chatErrorFrameStream() +
			chatChunk(chatChoice(`"delta":{},"finish_reason":"stop"`)) +
			"data: [DONE]\n\n"
	case ProtocolOpenAIResponses:
		return responsesErrorFrameStream() +
			sseFrame("response.completed", `{"type":"response.completed","response":{"id":"resp_err","model":"m","status":"completed","output":[]}}`)
	default:
		panic("未覆盖的上游线 " + string(upstream))
	}
}

// missingTailStream 是无 error、也无终止帧的上游流：Flush 仍须按原有兼容行为补成功尾。
func missingTailStream(upstream WireProtocol) string {
	switch upstream {
	case ProtocolAnthropicMessages:
		return sseFrame("message_start", `{"type":"message_start","message":{"id":"msg_tail","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":1}}}`) +
			sseFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
			sseFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"PONG"}}`)
	case ProtocolOpenAIChat:
		return chatChunk(`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`) +
			chatChunk(`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":"PONG"}}]}`)
	case ProtocolOpenAIResponses:
		return sseFrame("response.created", `{"type":"response.created","response":{"id":"resp_tail","model":"m","status":"in_progress","output":[]}}`) +
			sseFrame("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"i1","delta":"PONG"}`)
	default:
		panic("未覆盖的上游线 " + string(upstream))
	}
}

func assertNoSuccessTail(t *testing.T, client WireProtocol, out string) {
	t.Helper()
	var forbidden []string
	switch client {
	case ProtocolOpenAIChat:
		forbidden = []string{"[DONE]", `"finish_reason":"`}
	case ProtocolAnthropicMessages:
		forbidden = []string{"message_stop", `"message_delta"`}
	case ProtocolOpenAIResponses:
		forbidden = []string{"response.completed", "response.incomplete"}
	default:
		t.Fatalf("未覆盖的客户端线 %s", client)
	}
	for _, needle := range forbidden {
		if strings.Contains(out, needle) {
			t.Fatalf("失败流不得产出 %q：%q", needle, out)
		}
	}
}

// TestCrossLineStreamErrorTerminatesWithoutSuccess 覆盖六条跨线方向的错误收尾。
func TestCrossLineStreamErrorTerminatesWithoutSuccess(t *testing.T) {
	scenarios := []struct {
		name      string
		streamFor func(WireProtocol) string
		chunkSize int
	}{
		// 分块喂入：错误帧即 EOF，Flush 不得补成功尾。
		{name: "error-then-eof", streamFor: errorFrameStream, chunkSize: 7},
		// 错误帧与后续成功帧同块：解码器必须在错误后丢弃剩余帧。
		{name: "error-then-success-same-chunk", streamFor: errorFrameThenSuccessStream, chunkSize: 0},
	}
	for _, pair := range crossLinePairs() {
		for _, scenario := range scenarios {
			t.Run(string(pair.upstream)+"->"+string(pair.client)+"/"+scenario.name, func(t *testing.T) {
				out := runCrossScene(t, pair.upstream, pair.client, scenario.streamFor(pair.upstream), scenario.chunkSize, false)
				assertNoSuccessTail(t, pair.client, out)
				if got := clientDialectText(t, pair.client, out); got != streamSceneText {
					t.Fatalf("失败前的正文未交付：got %q\n原文：%q", got, out)
				}
				if strings.Contains(out, streamErrorSecret) {
					t.Fatalf("错误原文外泄：%q", out)
				}
			})
		}
	}
}

// TestCrossLineStreamChatEventErrorTerminatesWithoutSuccess 钉住 chat 上游 `event: error` 帧：
// 事件名不分大小写，data 合法 JSON / 非法 JSON / [DONE] 都必须优先按失败终止，后续正常尾不得生效。
func TestCrossLineStreamChatEventErrorTerminatesWithoutSuccess(t *testing.T) {
	cases := []struct {
		name  string
		event string
		data  string
	}{
		{name: "合法JSON小写事件", event: "error", data: `{"message":` + jsonString(streamErrorSecret) + `}`},
		{name: "非法JSON大写事件", event: "ERROR", data: `not-json:` + streamErrorSecret},
		{name: "DONE载荷混合大小写事件", event: "Error", data: DoneSentinel},
	}
	for _, client := range []WireProtocol{ProtocolAnthropicMessages, ProtocolOpenAIChat, ProtocolOpenAIResponses} {
		for _, tc := range cases {
			client, tc := client, tc
			t.Run(string(client)+"/"+tc.name, func(t *testing.T) {
				stream := chatChunk(`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`) +
					chatChunk(`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":"PONG"}}]}`) +
					sseFrame(tc.event, tc.data) +
					chatChunk(chatChoice(`"delta":{},"finish_reason":"stop"`)) +
					"data: [DONE]\n\n"
				out := runCrossScene(t, ProtocolOpenAIChat, client, stream, 7, false)
				assertNoSuccessTail(t, client, out)
				if got := clientDialectText(t, client, out); got != streamSceneText {
					t.Fatalf("失败前的正文未交付：got %q\n原文：%q", got, out)
				}
				if strings.Contains(out, streamErrorSecret) {
					t.Fatalf("错误原文外泄：%q", out)
				}
			})
		}
	}
}

// TestCrossLineStreamNormalTerminatesAndMissingTailFails 钉住正常收尾与缺尾 EOF 的分界：
// 正常收尾仍发目标协议终止帧；无 error 的缺尾只保留正文并按失败收尾，不补成功尾。
func TestCrossLineStreamNormalTerminatesAndMissingTailFails(t *testing.T) {
	scenarios := []struct {
		name         string
		streamFor    func(WireProtocol) string
		wantTerminal bool
	}{
		{name: "complete", wantTerminal: true, streamFor: func(upstream WireProtocol) string {
			return upstreamSceneStream(upstream, streamScene{name: "text", text: true})
		}},
		{name: "missing-tail", wantTerminal: false, streamFor: missingTailStream},
	}
	for _, pair := range crossLinePairs() {
		for _, scenario := range scenarios {
			t.Run(string(pair.upstream)+"->"+string(pair.client)+"/"+scenario.name, func(t *testing.T) {
				out := runCrossScene(t, pair.upstream, pair.client, scenario.streamFor(pair.upstream), 7, false)
				if scenario.wantTerminal {
					assertClientTerminator(t, pair.client, out)
				} else {
					assertNoSuccessTail(t, pair.client, out)
				}
				if got := clientDialectText(t, pair.client, out); got != streamSceneText {
					t.Fatalf("正文 = %q\n原文：%q", got, out)
				}
			})
		}
	}
}
