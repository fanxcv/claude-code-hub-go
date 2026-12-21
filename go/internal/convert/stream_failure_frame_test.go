package convert

import (
	"fmt"
	"strings"
	"testing"
)

// 本文件钉住流式失败收口：三个编码器在 ChunkEnd{Failed:true} 时必须发出一次本协议合法的
// 失败/错误帧，保留已交付正文，且 Flush 不再补成功尾或重复失败帧。

func isProtocolFailureFrame(client WireProtocol, frame SSEFrame, payload *Value) bool {
	if payload == nil {
		return false
	}
	switch client {
	case ProtocolAnthropicMessages:
		return effectiveFrameEvent(frame, payload) == "error" || payloadHasErrorObject(payload)
	case ProtocolOpenAIChat:
		return payloadHasErrorObject(payload)
	case ProtocolOpenAIResponses:
		return effectiveFrameEvent(frame, payload) == "response.failed" || responsesPayloadHasError(payload)
	default:
		return false
	}
}

func assertProtocolFailureFrame(t *testing.T, client WireProtocol, frame SSEFrame, payload *Value) {
	t.Helper()
	assertGenericError := func(object *Value, categoryKey, wantCategory string) {
		t.Helper()
		if object == nil {
			t.Fatalf("失败帧缺错误对象：%s", frame.Data)
		}
		if category, _ := stringField(object, categoryKey); category != wantCategory {
			t.Fatalf("失败帧类别 = %q，期望 %q：%s", category, wantCategory, frame.Data)
		}
		if message, _ := stringField(object, "message"); message != streamFailureMessage {
			t.Fatalf("失败帧文案 = %q，期望通用文案 %q：%s", message, streamFailureMessage, frame.Data)
		}
	}
	switch client {
	case ProtocolAnthropicMessages:
		if !frame.HasEvent || strings.TrimSpace(frame.Event) != "error" {
			t.Fatalf("Anthropic 失败帧必须是 event: error：%+v", frame)
		}
		if eventType, _ := stringField(payload, "type"); eventType != "error" {
			t.Fatalf("Anthropic 失败帧 type 应为 error：%s", frame.Data)
		}
		assertGenericError(payload.ObjectField("error"), "type", "api_error")
	case ProtocolOpenAIChat:
		assertGenericError(payload.ObjectField("error"), "type", "server_error")
	case ProtocolOpenAIResponses:
		if eventType := effectiveFrameEvent(frame, payload); eventType != "response.failed" {
			t.Fatalf("Responses 失败终态应为 response.failed，实际 %q：%s", eventType, frame.Data)
		}
		response := payload.ObjectField("response")
		if response == nil {
			t.Fatalf("Responses 失败终态缺 response 对象：%s", frame.Data)
		}
		if status, _ := stringField(response, "status"); status != "failed" {
			t.Fatalf("Responses 失败终态 status 应为 failed，实际 %q：%s", status, frame.Data)
		}
		assertGenericError(response.ObjectField("error"), "code", "server_error")
	default:
		t.Fatalf("未覆盖的客户端线 %s", client)
	}
}

func assertProtocolFailureFrames(t *testing.T, client WireProtocol, out string, want int) {
	t.Helper()
	frames, rest := ParseSSEFrames(out)
	if strings.TrimSpace(rest) != "" {
		t.Fatalf("失败收尾后仍有未成帧残留：%q", rest)
	}
	count := 0
	lastFailure := -1
	lastPayload := -1
	for index, frame := range frames {
		payload := parseFrameJSON(frame)
		if payload == nil {
			continue
		}
		lastPayload = index
		if !isProtocolFailureFrame(client, frame, payload) {
			continue
		}
		count++
		lastFailure = index
		assertProtocolFailureFrame(t, client, frame, payload)
	}
	if count != want {
		t.Fatalf("失败帧数量 = %d，期望 %d：%q", count, want, out)
	}
	if want > 0 && lastFailure != lastPayload {
		t.Fatalf("失败帧必须是最后一个载荷帧（其后不得再有成功或重复帧）：%q", out)
	}
}

// TestCrossLineStreamFailureFrameClosure 走真实 decoder -> encoder 字节流，覆盖三线转出：
// 缺尾 EOF 与上游错误帧都必须保留正文、恰好发一次合法失败帧且无成功尾；正常完成保持不变。
func TestCrossLineStreamFailureFrameClosure(t *testing.T) {
	completeStream := func(upstream WireProtocol) string {
		return upstreamSceneStream(upstream, streamScene{name: "text", text: true})
	}
	scenarios := []struct {
		name        string
		streamFor   func(WireProtocol) string
		wantFailure int
		complete    bool
	}{
		{name: "missing-tail", streamFor: missingTailStream, wantFailure: 1},
		{name: "upstream-error", streamFor: errorFrameStream, wantFailure: 1},
		{name: "complete", streamFor: completeStream, wantFailure: 0, complete: true},
	}
	for _, pair := range crossLinePairs() {
		for _, scenario := range scenarios {
			pair, scenario := pair, scenario
			t.Run(fmt.Sprintf("%s->%s/%s", pair.upstream, pair.client, scenario.name), func(t *testing.T) {
				out := runCrossScene(t, pair.upstream, pair.client, scenario.streamFor(pair.upstream), 7, false)
				if got := clientDialectText(t, pair.client, out); got != streamSceneText {
					t.Fatalf("正文 = %q，期望 %q\n原文：%q", got, streamSceneText, out)
				}
				if scenario.complete {
					assertClientTerminator(t, pair.client, out)
				} else {
					assertNoSuccessTail(t, pair.client, out)
					if strings.Contains(out, streamErrorSecret) {
						t.Fatalf("错误原文外泄：%q", out)
					}
				}
				assertProtocolFailureFrames(t, pair.client, out, scenario.wantFailure)
			})
		}
	}
}
