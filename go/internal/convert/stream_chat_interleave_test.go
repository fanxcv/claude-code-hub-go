package convert

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// 交错并行的工具调用（chat 上游 index 0,1,0,1）钉子。
//
// 背景：chat 上游能把多个工具调用的参数分片交错发出（index 0,1,0,1）。解码器原先一见到新下标就
// 关掉当前块，于是首工具的参数续片落在**已关块**上——下游（Anthropic / Responses）对已关块的增量
// 一律丢弃，客户端拿到 `{"n":` 这种半截 JSON，且丢在暗处（不报错、不计数）。
//
// 判据（逐条钉住）：
//  1. 每个工具在客户端各得**一份完整且合法**的 JSON 参数；
//  2. 工具顺序 == 首次出现顺序；
//  3. 任何增量都不得指向已关块；
//  4. 首工具仍随流及时流出（其参数分片不必等到工具组结束）；
//  5. 兼容累计参数、单工具、工具组之后的正文。

func chatToolFrame(delta string) string {
	return sseFrame("", `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":`+delta+`}]}`)
}

func chatToolFinishFrame(reason string) string {
	return sseFrame("", `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"`+reason+`"}]}`)
}

// chatInterleavedToolStream 是任务给的形态：两个工具按 0,1,0,1 交错，首片各带 id/name 与 `{"n":`，
// 随后两片各带尾段 `1}` / `2}`。
func chatInterleavedToolStream() string {
	var builder strings.Builder
	builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"alpha","arguments":"{\"n\":"}}]}`))
	builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"beta","arguments":"{\"n\":"}}]}`))
	builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}`))
	builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]}`))
	builder.WriteString(chatToolFinishFrame("tool_calls"))
	builder.WriteString("data: [DONE]\n\n")
	return builder.String()
}

func TestChatStreamInterleavedToolCallsStayComplete(t *testing.T) {
	wantArgs := []string{`{"n":1}`, `{"n":2}`}
	for _, client := range []WireProtocol{ProtocolAnthropicMessages, ProtocolOpenAIResponses, ProtocolOpenAIChat} {
		client := client
		t.Run(string(client), func(t *testing.T) {
			out := runCrossScene(t, ProtocolOpenAIChat, client, chatInterleavedToolStream(), 0, false)
			frames := parseOutFrames(t, out)
			if client == ProtocolOpenAIChat {
				args := chatToolArgsByIndex(t, frames)
				assertToolArgsJSON(t, client, []string{"alpha", "beta"}, args, wantArgs)
				return
			}
			spine := stripSpineIdentity(spineOfClientStream(t, client, frames))
			want := []spineEntry{
				{kind: "tool", name: "alpha", text: wantArgs[0]},
				{kind: "tool", name: "beta", text: wantArgs[1]},
			}
			if !reflect.DeepEqual(spine, want) {
				t.Fatalf("交错工具后的客户端骨架不符\n实得：%+v\n期望：%+v\n原始输出：\n%s", spine, want, out)
			}
			assertToolArgsJSON(t, client, []string{"alpha", "beta"},
				map[int]string{0: spine[0].text, 1: spine[1].text}, wantArgs)
			assertToolStreamOrder(t, client, frames)
			assertTerminalEvent(t, client, frames)
		})
	}
}

// assertToolArgsJSON 校验每个工具的参数都是合法 JSON，且与期望逐字节一致。
func assertToolArgsJSON(t *testing.T, client WireProtocol, names []string, got map[int]string, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s：工具个数不符（%d vs %d）：%+v", client, len(got), len(want), got)
	}
	for index := range want {
		args, ok := got[index]
		if !ok {
			t.Fatalf("%s：缺少工具下标 %d 的参数：%+v", client, index, got)
		}
		if args != want[index] {
			t.Fatalf("%s：工具 %q 的参数被截断或串味：got %q want %q", client, names[index], args, want[index])
		}
		if _, err := ParseJSON([]byte(args)); err != nil {
			t.Fatalf("%s：工具 %q 的参数不是合法 JSON：%v（原文 %q）", client, names[index], err, args)
		}
	}
}

// chatToolArgsByIndex 把 chat 客户端的 tool_calls 增量按 index 归并（该线没有块生命周期事件）。
func chatToolArgsByIndex(t *testing.T, frames []outFrame) map[int]string {
	t.Helper()
	args := map[int]string{}
	for _, item := range frames {
		if item.data == nil {
			continue
		}
		choices, ok := item.data.Get("choices")
		if !ok || !choices.IsArray() {
			continue
		}
		for _, choice := range choices.Items() {
			delta := choice.ObjectField("delta")
			if delta == nil {
				continue
			}
			for _, call := range delta.ArrayField("tool_calls") {
				index := intOrDefault(call, "index", -1)
				text, _ := stringField(call.ObjectField("function"), "arguments")
				args[index] += text
			}
		}
	}
	return args
}

// assertToolStreamOrder 钉住两条结构不变量：
//   - 已关块不得再收到增量（下游会静默丢弃，参数就这样被截断）；
//   - 首工具的参数分片必须早于第二个工具块开始（首工具不得被攒到工具组结束）。
func assertToolStreamOrder(t *testing.T, client WireProtocol, frames []outFrame) {
	t.Helper()
	closed := map[int]bool{}
	starts := 0
	argsSeen := false
	for _, item := range frames {
		if item.data == nil {
			continue
		}
		event, _ := stringField(item.data, "type")
		index := intOrDefault(item.data, "index", -1)
		if client == ProtocolOpenAIResponses {
			index = intOrDefault(item.data, "output_index", -1)
		}
		switch client {
		case ProtocolAnthropicMessages:
			switch event {
			case "content_block_start":
				if block := item.data.ObjectField("content_block"); block != nil {
					if blockType, _ := stringField(block, "type"); blockType == "tool_use" {
						starts++
					}
				}
			case "content_block_delta":
				delta := item.data.ObjectField("delta")
				if deltaType, _ := stringField(delta, "type"); deltaType == "input_json_delta" {
					argsSeen = true
					if closed[index] {
						t.Fatalf("已关块 index=%d 仍收到 input_json_delta：%s", index, item.frame.Data)
					}
				}
			case "content_block_stop":
				closed[index] = true
			}
		case ProtocolOpenAIResponses:
			switch event {
			case "response.output_item.added":
				if output := item.data.ObjectField("item"); output != nil {
					if itemType, _ := stringField(output, "type"); itemType == "function_call" {
						starts++
					}
				}
			case "response.function_call_arguments.delta":
				argsSeen = true
				if closed[index] {
					t.Fatalf("已关块 output_index=%d 仍收到参数增量：%s", index, item.frame.Data)
				}
			case "response.function_call_arguments.done":
				closed[index] = true
			}
		default:
			t.Fatalf("未覆盖的客户端线 %q", client)
		}
		if starts >= 2 && !argsSeen {
			t.Fatalf("%s：首工具的参数分片没有在第二个工具块之前流出（首工具被攒到了工具组结束）", client)
		}
	}
	if starts < 2 {
		t.Fatalf("%s：客户端只看到 %d 个工具块", client, starts)
	}
}

func TestChatStreamInterleavedToolCallsCompat(t *testing.T) {
	decode := func(t *testing.T, input string) []spineEntry {
		t.Helper()
		out := runCrossScene(t, ProtocolOpenAIChat, ProtocolAnthropicMessages, input, 0, false)
		return stripSpineIdentity(spineOfClientStream(t, ProtocolAnthropicMessages, parseOutFrames(t, out)))
	}
	assertSpine := func(t *testing.T, got []spineEntry, want []spineEntry) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("骨架不符\n实得：%+v\n期望：%+v", got, want)
		}
	}

	t.Run("单工具", func(t *testing.T) {
		var builder strings.Builder
		builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"alpha","arguments":"{\"n\":"}}]}`))
		builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}`))
		builder.WriteString(chatToolFinishFrame("tool_calls"))
		builder.WriteString("data: [DONE]\n\n")
		assertSpine(t, decode(t, builder.String()),
			[]spineEntry{{kind: "tool", name: "alpha", text: `{"n":1}`}})
	})

	t.Run("累计参数", func(t *testing.T) {
		var builder strings.Builder
		builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"alpha","arguments":"{\"n\":"}}]}`))
		builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"beta","arguments":"{\"n\":"}}]}`))
		builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":0,"function":{"arguments":"{\"n\":1}"}}]}`))
		builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":1,"function":{"arguments":"{\"n\":2}"}}]}`))
		builder.WriteString(chatToolFinishFrame("tool_calls"))
		builder.WriteString("data: [DONE]\n\n")
		assertSpine(t, decode(t, builder.String()), []spineEntry{
			{kind: "tool", name: "alpha", text: `{"n":1}`},
			{kind: "tool", name: "beta", text: `{"n":2}`},
		})
	})

	t.Run("工具组之后的正文", func(t *testing.T) {
		// 工具组之后接正文：顺序必须是「工具先、正文后」。
		var builder strings.Builder
		builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"alpha","arguments":"{\"n\":"}}]}`))
		builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"beta","arguments":"{\"n\":"}}]}`))
		builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}`))
		builder.WriteString(chatToolFrame(`{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]}`))
		builder.WriteString(chatToolFrame(`{"content":"TAIL"}`))
		builder.WriteString(chatToolFinishFrame("stop"))
		builder.WriteString("data: [DONE]\n\n")
		assertSpine(t, decode(t, builder.String()), []spineEntry{
			{kind: "tool", name: "alpha", text: `{"n":1}`},
			{kind: "tool", name: "beta", text: `{"n":2}`},
			{kind: "text", text: "TAIL"},
		})
	})
}

// TestChatStreamTextLedgerAt2MiB 钉住「正文只记一份账」。
//
// 旧实现每帧把正文写两份（块级 emitted + 整条 messageText），新实现是单 Builder + 块起点偏移。
// 两份账本跑在同一串帧、同一份 2 MiB 正文上，差值只来自「写两份」还是「写一份」。
// 同时钉住跨块全文回放去重：工具帧关掉文本块之后重发整篇，仍必须一字不发。
func TestChatStreamTextLedgerAt2MiB(t *testing.T) {
	if testing.Short() {
		t.Skip("2 MiB 正文，短模式跳过")
	}
	const totalBytes = 2 << 20
	const frameBytes = 64 << 10
	frames, texts := chatBigTextFrames(totalBytes, frameBytes)
	full := strings.Join(texts, "")
	if len(full) != totalBytes {
		t.Fatalf("正文构造有误：%d 字节", len(full))
	}

	if got := chatDecodeStreamText(t, frames); got != full {
		t.Fatalf("2 MiB 正文解码不符：got %d 字节 want %d 字节", len(got), len(full))
	}

	// 块边界之后重发整篇（声明式 message 帧）：块级记账已随关块归零，必须靠整条消息的记账挡住。
	replay := append([]string{}, frames...)
	replay = append(replay,
		chatToolFrame(`{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"alpha","arguments":"{}"}}]}`),
		chatFrameMessage(full, "stop"),
	)
	if got := chatDecodeStreamText(t, replay); got != full {
		t.Fatalf("跨块全文回放未被去重：正文 %d 字节，期望 %d 字节", len(got), len(full))
	}

	single := singleLedgerAllocs(t, texts)
	dual := dualLedgerAllocs(t, texts)
	t.Logf("2 MiB 正文账本：单份 %.1f MiB，旧的双份 %.1f MiB", float64(single)/(1<<20), float64(dual)/(1<<20))
	if single >= dual {
		t.Fatalf("单份账本没有省下分配：single=%d dual=%d", single, dual)
	}
}

// chatBigTextFrames 造 total 字节正文，按 frameSize 切成互不相同的帧（帧号打头，避免落进对账分支）。
func chatBigTextFrames(total int, frameSize int) ([]string, []string) {
	var frames []string
	var texts []string
	for offset := 0; offset < total; offset += frameSize {
		size := frameSize
		if offset+size > total {
			size = total - offset
		}
		prefix := strconv.Itoa(offset)
		text := prefix + strings.Repeat("x", size-len(prefix))
		texts = append(texts, text)
		frames = append(frames, chatFrameDelta(text, ""))
	}
	frames = append(frames, chatFrameEmpty())
	return frames, texts
}

// chatDecodeStreamText 解一条 chat 流，返回客户端可见正文（只取 TextDelta）。
func chatDecodeStreamText(t *testing.T, frames []string) string {
	t.Helper()
	decoder := newChatStreamDecoder(ConvertCtx{ClientFormat: FormatOpenAI, TargetProto: ProtocolOpenAIChat})
	var text strings.Builder
	collect := func(chunks []Chunk) {
		for _, chunk := range chunks {
			if chunk.TextDelta != nil {
				text.WriteString(*chunk.TextDelta)
			}
		}
	}
	collect(decoder.Push([]byte(strings.Join(frames, ""))))
	collect(decoder.Flush())
	return text.String()
}

// singleLedgerAllocs 量「一份正文账本」的分配量。
func singleLedgerAllocs(t *testing.T, texts []string) uint64 {
	t.Helper()
	var text strings.Builder
	start := totalAlloc()
	for _, item := range texts {
		text.WriteString(item)
	}
	alloc := totalAlloc() - start
	if text.Len() == 0 {
		t.Fatal("单份账本不得为空")
	}
	return alloc
}

// dualLedgerAllocs 量旧实现「两份正文账本」的分配量：每帧同时写块级与整条消息两份。
func dualLedgerAllocs(t *testing.T, texts []string) uint64 {
	t.Helper()
	var emitted, messageText strings.Builder
	start := totalAlloc()
	for _, text := range texts {
		emitted.WriteString(text)
		messageText.WriteString(text)
	}
	alloc := totalAlloc() - start
	if emitted.Len() != messageText.Len() {
		t.Fatalf("两份账本长度不一致：%d vs %d", emitted.Len(), messageText.Len())
	}
	return alloc
}

// chatMessageSnapshotToolStream 是「message 整条消息快照」形态：同一帧 message.tool_calls 带两个
// 完整函数调用，且都无 index。message 是声明式载体（不是增量片），数组位置即工具次序，缺 index 合法。
func chatMessageSnapshotToolStream() string {
	var builder strings.Builder
	builder.WriteString(chatToolFrame(`{"role":"assistant","content":""}`))
	builder.WriteString(sseFrame("", `{"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,`+
		`"message":{"role":"assistant","content":null,"tool_calls":[`+
		`{"id":"call_a","type":"function","function":{"name":"alpha","arguments":"{\"n\":1}"}},`+
		`{"id":"call_b","type":"function","function":{"name":"bravo","arguments":"{\"n\":2}"}}]},`+
		`"finish_reason":null}]}`))
	builder.WriteString(chatToolFinishFrame("tool_calls"))
	builder.WriteString("data: [DONE]\n\n")
	return builder.String()
}

// TestChatStreamMessageSnapshotToolCallsStayDistinct 钉住「message 快照缺 index 按数组位置定下标」。
//
// 缺 index 在 delta 里是「上一个工具的续片」，在 message 里却是「两个独立完整调用」：沿用上一个下标
// 会把第二项并进第一个工具的参数账本，id/name 一并静默丢失（客户端只拿到一个工具）。
func TestChatStreamMessageSnapshotToolCallsStayDistinct(t *testing.T) {
	want := []spineEntry{
		{kind: "tool", id: "call_a", name: "alpha", text: `{"n":1}`},
		{kind: "tool", id: "call_b", name: "bravo", text: `{"n":2}`},
	}
	for _, client := range []WireProtocol{ProtocolAnthropicMessages, ProtocolOpenAIResponses} {
		client := client
		t.Run(string(client), func(t *testing.T) {
			out := runCrossScene(t, ProtocolOpenAIChat, client, chatMessageSnapshotToolStream(), 0, false)
			frames := parseOutFrames(t, out)
			if spine := spineOfClientStream(t, client, frames); !reflect.DeepEqual(spine, want) {
				t.Fatalf("message 快照里的两个工具须各自成块（id/名称/参数/次序，且不得重发）\n实得：%+v\n期望：%+v\n原始输出：\n%s",
					spine, want, out)
			}
			assertTerminalEvent(t, client, frames)
		})
	}
}
