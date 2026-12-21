package convert

import (
	"fmt"
	"strings"
	"testing"
)

// 本文件是 Lane A 协议连贯性的定向验收：缺尾 EOF、失败粘滞、并行工具跨线、自定义工具编码与
// message 通用事件归一。全部走真实 decoder -> 枢纽 -> encoder 字节流。

func laneAFrame(event string, payload string) string {
	return sseFrame(event, payload)
}

func laneAResponsesContentFrames(text string) string {
	return laneAFrame("response.created", `{"type":"response.created","response":{"id":"resp_lane","model":"m","status":"in_progress","output":[]}}`) +
		laneAFrame("response.output_text.delta", `{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"i1","delta":`+jsonString(text)+`}`)
}

func laneAMissingTailStreams() map[WireProtocol][]struct {
	name  string
	input string
} {
	anthropicBase := laneAFrame("message_start", `{"type":"message_start","message":{"id":"msg_lane","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":1}}}`) +
		laneAFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		laneAFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`)
	return map[WireProtocol][]struct {
		name  string
		input string
	}{
		ProtocolAnthropicMessages: {
			{name: "no-message-stop", input: anthropicBase},
			{name: "stop-reason-without-stop", input: anthropicBase +
				laneAFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`)},
		},
		ProtocolOpenAIChat: {
			{name: "no-finish-no-done", input: chatChunk(`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`) +
				chatChunk(`{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"content":"partial"}}]}`)},
		},
		ProtocolOpenAIResponses: {
			{name: "no-completed", input: laneAResponsesContentFrames("partial")},
		},
	}
}

// TestLaneAMissingTerminalEOFFailsWithoutSuccess 钉住：传输 EOF 缺真实协议结束证据时，
// 三个上游解码器均输出 Failed，且跨线客户端保留正文但不出现成功终止帧或正常 stop_reason。
func TestLaneAMissingTerminalEOFFailsWithoutSuccess(t *testing.T) {
	streams := laneAMissingTailStreams()
	for _, upstream := range []WireProtocol{ProtocolAnthropicMessages, ProtocolOpenAIChat, ProtocolOpenAIResponses} {
		for _, scenario := range streams[upstream] {
			t.Run(string(upstream)+"/"+scenario.name, func(t *testing.T) {
				decoder, ok := NewStreamDecoder(upstream, ConvertCtx{
					ClientFormat: FormatClaude,
					TargetProto:  upstream,
					Model:        "m",
					Stream:       true,
				})
				if !ok {
					t.Fatalf("建解码器失败：%s", upstream)
				}
				chunks := decoder.Push([]byte(scenario.input))
				chunks = append(chunks, decoder.Flush()...)
				failed := false
				for _, chunk := range chunks {
					if chunk.Kind == ChunkDelta && chunk.StopReason != nil {
						t.Fatalf("缺尾 EOF 不得输出正常 stop_reason：%+v", chunks)
					}
					if chunk.Kind == ChunkEnd {
						if !chunk.Failed {
							t.Fatalf("缺尾 EOF 必须按失败收尾：%+v", chunks)
						}
						failed = true
					}
				}
				if !failed {
					t.Fatalf("缺失败收尾 ChunkEnd：%+v", chunks)
				}

				for _, client := range []WireProtocol{ProtocolAnthropicMessages, ProtocolOpenAIChat, ProtocolOpenAIResponses} {
					t.Run("to_"+string(client), func(t *testing.T) {
						out := runCrossScene(t, upstream, client, scenario.input, 7, false)
						assertNoSuccessTail(t, client, out)
						if got := clientDialectText(t, client, out); got != "partial" {
							t.Fatalf("正文未保留：got %q\n原文：%q", got, out)
						}
					})
				}
			})
		}
	}
}

// TestLaneAErrorAliasAndTopLevelErrorSticky 钉住：response.error 别名与顶层非空 error 对象
// 都是不可逆失败，后续成功终态不得覆盖；错误原文不外泄，已交付正文保留。
func TestLaneAErrorAliasAndTopLevelErrorSticky(t *testing.T) {
	const secret = "lane-a-upstream-secret"
	cases := []struct {
		name     string
		upstream WireProtocol
		input    string
	}{
		{
			name:     "responses-response-error-then-completed",
			upstream: ProtocolOpenAIResponses,
			input: laneAResponsesContentFrames("partial") +
				laneAFrame("response.error", `{"type":"response.error","error":{"code":"server_error","message":`+jsonString(secret)+`}}`) +
				laneAFrame("response.completed", `{"type":"response.completed","response":{"id":"resp_lane","model":"m","status":"completed","output":[]}}`),
		},
		{
			name:     "responses-top-level-error-without-error-event",
			upstream: ProtocolOpenAIResponses,
			input: laneAResponsesContentFrames("partial") +
				laneAFrame("response.in_progress", `{"type":"response.in_progress","error":{"code":"server_error","message":`+jsonString(secret)+`}}`) +
				laneAFrame("response.completed", `{"type":"response.completed","response":{"id":"resp_lane","model":"m","status":"completed","output":[]}}`),
		},
		{
			name:     "anthropic-response-error-alias-then-message-stop",
			upstream: ProtocolAnthropicMessages,
			input: laneAFrame("message_start", `{"type":"message_start","message":{"id":"msg_lane","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":1}}}`) +
				laneAFrame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
				laneAFrame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}`) +
				laneAFrame("response.error", `{"type":"response.error","error":{"type":"api_error","message":`+jsonString(secret)+`}}`) +
				laneAFrame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`) +
				laneAFrame("message_stop", `{"type":"message_stop"}`),
		},
	}
	for _, scenario := range cases {
		scenario := scenario
		t.Run(scenario.name, func(t *testing.T) {
			for _, client := range []WireProtocol{ProtocolAnthropicMessages, ProtocolOpenAIChat, ProtocolOpenAIResponses} {
				t.Run("to_"+string(client), func(t *testing.T) {
					out := runCrossScene(t, scenario.upstream, client, scenario.input, 7, false)
					assertNoSuccessTail(t, client, out)
					if got := clientDialectText(t, client, out); got != "partial" {
						t.Fatalf("失败前正文未保留：got %q\n原文：%q", got, out)
					}
					if strings.Contains(out, secret) {
						t.Fatalf("错误原文外泄：%q", out)
					}
				})
			}
		})
	}
}

func laneAResponsesInterleavedToolFrames(toolBArgs string) string {
	return laneAFrame("response.created", `{"type":"response.created","response":{"id":"resp_tools","model":"m","status":"in_progress","output":[]}}`) +
		laneAFrame("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"item_a","type":"function_call","call_id":"call_a","name":"tool_a","arguments":"","status":"in_progress"}}`) +
		laneAFrame("response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"id":"item_b","type":"function_call","call_id":"call_b","name":"tool_b","arguments":"","status":"in_progress"}}`) +
		laneAFrame("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"item_a","delta":"{\"a\":"}`) +
		laneAFrame("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"item_b","delta":`+jsonString(toolBArgs[:len(toolBArgs)/2])+`}`) +
		laneAFrame("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"item_a","delta":"1}"}`) +
		laneAFrame("response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","output_index":0,"item_id":"item_a","arguments":"{\"a\":1}"}`) +
		laneAFrame("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","output_index":1,"item_id":"item_b","delta":`+jsonString(toolBArgs[len(toolBArgs)/2:])+`}`) +
		laneAFrame("response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","output_index":1,"item_id":"item_b","arguments":`+jsonString(toolBArgs)+`}`) +
		laneAFrame("response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"item_a","type":"function_call","call_id":"call_a","name":"tool_a","arguments":"{\"a\":1}","status":"completed"}}`) +
		laneAFrame("response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"id":"item_b","type":"function_call","call_id":"call_b","name":"tool_b","arguments":`+jsonString(toolBArgs)+`,"status":"completed"}}`) +
		laneAFrame("response.completed", `{"type":"response.completed","response":{"id":"resp_tools","model":"m","status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":2}}}`)
}

// TestLaneAInterleavedResponsesToolsToMessages 钉住：两个 Responses 工具块交错参数转 Messages 时，
// 两块按序串行、id/name 完整、拼接参数仍是完整 JSON；首块关闭后的次块增量也不得丢失。
func TestLaneAInterleavedResponsesToolsToMessages(t *testing.T) {
	input := laneAResponsesInterleavedToolFrames(`{"b":2}`)
	out := runCrossScene(t, ProtocolOpenAIResponses, ProtocolAnthropicMessages, input, 5, false)
	frames := parseOutFrames(t, out)
	assertTerminalEvent(t, ProtocolAnthropicMessages, frames)

	spine := spineOfAnthropicStream(t, frames)
	want := []spineEntry{
		{kind: "tool", id: "call_a", name: "tool_a", text: `{"a":1}`},
		{kind: "tool", id: "call_b", name: "tool_b", text: `{"b":2}`},
	}
	if len(spine) != len(want) {
		t.Fatalf("工具块数量不符：%+v\n原文：%s", spine, out)
	}
	for index := range want {
		if spine[index] != want[index] {
			t.Fatalf("第 %d 个工具块不符：实得 %+v 期望 %+v\n原文：%s", index, spine[index], want[index], out)
		}
	}
}

// TestLaneAInterleavedResponsesToolsToMessagesBounded 钉住延迟工具暂存有界，超限明确失败。
func TestLaneAInterleavedResponsesToolsToMessagesBounded(t *testing.T) {
	t.Run("per-block-bytes", func(t *testing.T) {
		oversized := `{"pad":"` + strings.Repeat("x", anthropicDeferredToolMaxBytes+16) + `"}`
		input := laneAResponsesInterleavedToolFrames(oversized)
		pipe, ok := NewStreamPipe(ProtocolOpenAIResponses, ProtocolAnthropicMessages, crossSceneCtx(ProtocolOpenAIResponses, ProtocolAnthropicMessages, false))
		if !ok {
			t.Fatal("建管道失败")
		}
		out := pipe.Push([]byte(input))
		out = append(out, pipe.Flush()...)
		text := string(out)
		assertNoSuccessTail(t, ProtocolAnthropicMessages, text)
		assertProtocolFailureFrames(t, ProtocolAnthropicMessages, text, 1)
		report := pipe.Loss()
		if report == nil {
			t.Fatal("超限失败应记录既有工具参数损失")
		}
		assertStreamLoss(t, report.Entries, LossUnknownFieldTool)
	})

	t.Run("deferred-count", func(t *testing.T) {
		var builder strings.Builder
		builder.WriteString(laneAFrame("response.created", `{"type":"response.created","response":{"id":"resp_tools","model":"m","status":"in_progress","output":[]}}`))
		builder.WriteString(laneAFrame("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"item_0","type":"function_call","call_id":"call_0","name":"tool_0","arguments":"","status":"in_progress"}}`))
		for index := 1; index <= anthropicDeferredToolMaxCount+1; index++ {
			builder.WriteString(laneAFrame("response.output_item.added", fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"id":"item_%d","type":"function_call","call_id":"call_%d","name":"tool_%d","arguments":"","status":"in_progress"}}`, index, index, index, index)))
		}
		pipe, ok := NewStreamPipe(ProtocolOpenAIResponses, ProtocolAnthropicMessages, crossSceneCtx(ProtocolOpenAIResponses, ProtocolAnthropicMessages, false))
		if !ok {
			t.Fatal("建管道失败")
		}
		out := pipe.Push([]byte(builder.String()))
		out = append(out, pipe.Flush()...)
		assertNoSuccessTail(t, ProtocolAnthropicMessages, string(out))
		assertProtocolFailureFrames(t, ProtocolAnthropicMessages, string(out), 1)
		if report := pipe.Loss(); report == nil {
			t.Fatal("延迟工具数量超限应记录既有工具参数损失")
		} else {
			assertStreamLoss(t, report.Entries, LossUnknownFieldTool)
		}
	})
}

func responsesCustomToolStream(rawInput string, deltas []string, includeDone bool) string {
	var builder strings.Builder
	builder.WriteString(laneAFrame("response.created", `{"type":"response.created","response":{"id":"resp_custom","model":"m","status":"in_progress","output":[]}}`))
	builder.WriteString(laneAFrame("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"call_exec","name":"exec","status":"in_progress","input":""}}`))
	for _, delta := range deltas {
		builder.WriteString(laneAFrame("response.custom_tool_call_input.delta", `{"type":"response.custom_tool_call_input.delta","output_index":0,"item_id":"ctc_1","delta":`+jsonString(delta)+`}`))
	}
	if includeDone {
		builder.WriteString(laneAFrame("response.custom_tool_call_input.done", `{"type":"response.custom_tool_call_input.done","output_index":0,"item_id":"ctc_1","input":`+jsonString(rawInput)+`}`))
		builder.WriteString(laneAFrame("response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"id":"ctc_1","type":"custom_tool_call","call_id":"call_exec","name":"exec","status":"completed","input":`+jsonString(rawInput)+`}}`))
	}
	builder.WriteString(laneAFrame("response.completed", `{"type":"response.completed","response":{"id":"resp_custom","model":"m","status":"completed","output":[],"usage":{"input_tokens":5,"output_tokens":3}}}`))
	return builder.String()
}

func responsesToolArguments(t *testing.T, out string) string {
	t.Helper()
	frames, _ := ParseSSEFrames(out)
	var builder strings.Builder
	for _, frame := range frames {
		payload := parseFrameJSON(frame)
		if payload == nil {
			continue
		}
		event, _ := stringField(payload, "type")
		if event != "response.function_call_arguments.delta" {
			continue
		}
		delta, _ := stringField(payload, "delta")
		builder.WriteString(delta)
	}
	return builder.String()
}

// TestLaneACustomToolInputStreamMatchesDeclaredValue 钉住：custom_tool_call 增量与完整值统一
// 编码为 {"input":...}，引号、反斜杠、换行、非 ASCII 均正确转义且只闭合一次；缺 done 也能闭合。
func TestLaneACustomToolInputStreamMatchesDeclaredValue(t *testing.T) {
	rawInput := "echo \"hi\"\n你好\\tail"
	deltas := []string{"echo \"", "hi\"\n", "你好\\tail"}
	wantArgs := customToolCallArgs(rawInput)

	cases := []struct {
		name    string
		input   string
		wantRaw string
	}{
		{name: "with-done", input: responsesCustomToolStream(rawInput, deltas, true), wantRaw: rawInput},
		{name: "without-done", input: responsesCustomToolStream(rawInput, deltas, false), wantRaw: rawInput},
		{name: "done-only", input: responsesCustomToolStream(rawInput, nil, true), wantRaw: rawInput},
	}
	for _, testCase := range cases {
		testCase := testCase
		for _, client := range []WireProtocol{ProtocolAnthropicMessages, ProtocolOpenAIChat, ProtocolOpenAIResponses} {
			t.Run(testCase.name+"/"+string(client), func(t *testing.T) {
				out := pipeResponsesFrames(t, client, []string{testCase.input})
				var args string
				switch client {
				case ProtocolAnthropicMessages:
					args = anthropicToolUseArguments(t, out)
				case ProtocolOpenAIChat:
					args = chatToolCallArguments(t, out)
				default:
					args = responsesToolArguments(t, out)
				}
				parsed, err := ParseJSON([]byte(args))
				if err != nil || !parsed.IsObject() {
					t.Fatalf("工具参数不是合法 JSON 对象：%q\n原文：%q", args, out)
				}
				input, _ := parsed.StringField("input")
				if input != testCase.wantRaw {
					t.Fatalf("input 与原语义不符：got %q want %q\n参数：%q", input, testCase.wantRaw, args)
				}
				if strings.Count(args, `"input"`) != 1 {
					t.Fatalf("完整值被重复追加：%q", args)
				}
				if testCase.name == "with-done" && args != wantArgs {
					t.Fatalf("增量拼接收尾与完整值编码不一致：got %q want %q", args, wantArgs)
				}
			})
		}
	}
}

// TestLaneAMessageGenericEventNormalizedInDecoders 钉住：explicit `event: message` 在合法载荷
// type 下与门控一致归一；未知事件保持中性，错误 payload 仍优先失败。
func TestLaneAMessageGenericEventNormalizedInDecoders(t *testing.T) {
	t.Run("responses-content-and-completed", func(t *testing.T) {
		input := laneAFrame("message", `{"type":"response.created","response":{"id":"resp_msg","model":"m","status":"in_progress","output":[]}}`) +
			laneAFrame("message", `{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"i1","delta":"HI"}`) +
			laneAFrame("message", `{"type":"response.completed","response":{"id":"resp_msg","model":"m","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}`)
		for _, client := range []WireProtocol{ProtocolAnthropicMessages, ProtocolOpenAIChat} {
			t.Run(string(client), func(t *testing.T) {
				out := runCrossScene(t, ProtocolOpenAIResponses, client, input, 0, false)
				assertClientTerminator(t, client, out)
				if got := clientDialectText(t, client, out); got != "HI" {
					t.Fatalf("message 包装正文未归一：got %q\n原文：%q", got, out)
				}
			})
		}
	})

	t.Run("anthropic-content-via-message", func(t *testing.T) {
		input := laneAFrame("message", `{"type":"message_start","message":{"id":"msg_message","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":1}}}`) +
			laneAFrame("message", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
			laneAFrame("message", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"HI"}}`) +
			laneAFrame("message", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`) +
			laneAFrame("message", `{"type":"message_stop"}`)
		for _, client := range []WireProtocol{ProtocolOpenAIChat, ProtocolOpenAIResponses} {
			t.Run(string(client), func(t *testing.T) {
				out := runCrossScene(t, ProtocolAnthropicMessages, client, input, 0, false)
				assertClientTerminator(t, client, out)
				if got := clientDialectText(t, client, out); got != "HI" {
					t.Fatalf("message 包装正文未归一：got %q\n原文：%q", got, out)
				}
			})
		}
	})

	t.Run("unknown-event-stays-neutral", func(t *testing.T) {
		for _, upstream := range []WireProtocol{ProtocolOpenAIResponses, ProtocolAnthropicMessages} {
			decoder, ok := NewStreamDecoder(upstream, ConvertCtx{ClientFormat: FormatClaude, TargetProto: upstream, Stream: true})
			if !ok {
				t.Fatalf("建解码器失败：%s", upstream)
			}
			payload := `{"type":"response.output_text.delta","delta":"HI"}`
			if upstream == ProtocolAnthropicMessages {
				payload = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"HI"}}`
			}
			chunks := decoder.Push([]byte(laneAFrame("custom.bridge", payload)))
			if len(chunks) != 0 {
				t.Fatalf("未知事件不得被当合法载荷放行：%s -> %+v", upstream, chunks)
			}
		}
	})

	t.Run("message-error-priority", func(t *testing.T) {
		input := laneAResponsesContentFrames("partial") +
			laneAFrame("message", `{"type":"response.error","error":{"code":"server_error","message":"boom"}}`) +
			laneAFrame("message", `{"type":"response.completed","response":{"id":"resp_msg","model":"m","status":"completed","output":[]}}`)
		for _, client := range []WireProtocol{ProtocolAnthropicMessages, ProtocolOpenAIChat, ProtocolOpenAIResponses} {
			t.Run(string(client), func(t *testing.T) {
				out := runCrossScene(t, ProtocolOpenAIResponses, client, input, 0, false)
				assertNoSuccessTail(t, client, out)
			})
		}
	})
}
