package forward

import (
	"io"
	"strings"
	"testing"
)

// chatJSONLargeContent 是放大语料里 content 的字节数：探针的整块复制与折叠的中间缓冲
// 都在这份正文上显形，小样本量不出来。
const chatJSONLargeContent = 1 << 20

// chatJSONLargePayload 是 chatJSONPlainPONG 的放大版：PONG 换成 1 MiB 的 x。
func chatJSONLargePayload() string {
	return strings.Replace(chatJSONPlainPONG, "PONG", strings.Repeat("x", chatJSONLargeContent), 1)
}

// TestAdaptChatJSONStreamLargePayloadExactBytes 钉住 1 MiB 正文的逐字节输出：
// 压缩直接压进带 data: 前缀的缓冲，前缀、载荷与收尾帧必须严丝合缝。
func TestAdaptChatJSONStreamLargePayloadExactBytes(t *testing.T) {
	payload := chatJSONLargePayload()
	response := chatJSONResponse("application/json", payload)
	Deps{}.adaptChatJSONStream(response, chatJSONPlan(), DefaultPrebufferByteCap)

	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读合成正文失败: %v", err)
	}
	want := "data: " + payload + "\n\ndata: [DONE]\n\n"
	if string(body) != want {
		t.Fatalf("合成 SSE 不符：得到 %d 字节、期望 %d 字节（前缀 %q，尾部 %q）",
			len(body), len(want), body[:min(32, len(body))], body[max(0, len(body)-24):])
	}
	if got := response.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("Content-Type = %q，期望 text/event-stream", got)
	}
	if got := response.Header.Get("Content-Length"); got != "" {
		t.Fatalf("Content-Length 必须抹掉，实际 %q", got)
	}
}

// TestAdaptChatJSONStreamProbePresence 钉住探针只记形状后的判定：delta 显式 null 仍算完整
// 补全（与 RawMessage 判 "null" 等价），message 为 null 或非对象则不算。
func TestAdaptChatJSONStreamProbePresence(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		converted bool
	}{
		{name: "delta 显式 null", body: `{"choices":[{"index":0,"delta":null,"message":{"role":"assistant","content":"PONG"}}]}`, converted: true},
		{name: "delta 是对象", body: `{"choices":[{"index":0,"delta":{"content":"PONG"},"message":{"role":"assistant","content":"PONG"}}]}`, converted: false},
		{name: "message 是 null", body: `{"choices":[{"index":0,"message":null}]}`, converted: false},
		{name: "message 是字符串", body: `{"choices":[{"index":0,"message":"PONG"}]}`, converted: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := chatJSONResponse("application/json", tc.body)
			Deps{}.adaptChatJSONStream(response, chatJSONPlan(), chatJSONProbeCap)
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("读正文失败: %v", err)
			}
			if converted := string(body) != tc.body; converted != tc.converted {
				t.Fatalf("转换 = %v，期望 %v；正文 %q", converted, tc.converted, body)
			}
		})
	}
}

// BenchmarkChatJSONSmallStream 是小样本对照：同一路径，正文只有百字节级。
func BenchmarkChatJSONSmallStream(b *testing.B) {
	benchmarkChatJSONStream(b, chatJSONPlainPONG)
}

// BenchmarkChatJSONLargeStream 量整条兼容路径的分配：1 MiB 完整 JSON 经探查、折叠、读出。
// 判据是 B/op 与 allocs/op，逐字节输出由 LargePayloadExactBytes 钉住。
func BenchmarkChatJSONLargeStream(b *testing.B) {
	benchmarkChatJSONStream(b, chatJSONLargePayload())
}

func benchmarkChatJSONStream(b *testing.B, payload string) {
	// 帧长 = 前缀 6 + 已压缩载荷 + 收尾 16：长度不符说明没走转换路径，量的是别的东西。
	wantBytes := int64(len(payload) + len("data: ") + len("\n\ndata: [DONE]\n\n"))
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		response := chatJSONResponse("application/json", payload)
		Deps{}.adaptChatJSONStream(response, chatJSONPlan(), DefaultPrebufferByteCap)
		n, err := io.Copy(io.Discard, response.Body)
		if err != nil || n != wantBytes {
			b.Fatalf("合成流读取失败: n=%d 期望 %d err=%v", n, wantBytes, err)
		}
		if err := response.Body.Close(); err != nil {
			b.Fatalf("关闭合成流失败: %v", err)
		}
	}
}
