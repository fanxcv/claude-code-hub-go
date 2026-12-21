package convert

import (
	"encoding/json"
	"strconv"
	"strings"
)

// openai-chat · 流式编解码
//
// 解码：上游 `chat.completion.chunk` SSE → 枢纽块；编码：枢纽块 → 客户端 SSE 字节。
// Chat 线的顺序约束：`finish_reason` 非空的分块之后才可发 `[DONE]`；推理增量必须排在
// 文本块之前（枢纽顺序契约），否则客户端侧会顺序错乱。

type chatOpenBlockKind string

const (
	chatBlockText     chatOpenBlockKind = "text"
	chatBlockThinking chatOpenBlockKind = "thinking"
	chatBlockTool     chatOpenBlockKind = "tool"
)

type chatStreamDecoder struct {
	ctx    ConvertCtx
	buffer sseFrameBuffer

	started  bool
	finished bool
	// textStarted 记录「已出现过文本增量」，用于把迟到的推理增量降级忽略。
	textStarted bool

	openBlock      *chatOpenBlock
	nextBlockIndex int
	lastToolIndex  int
	// toolBlocks 是「上游 tool_calls index → 枢纽 blockIndex」。
	toolBlocks map[int]int

	// text 是**整条消息**已作为正文交付的全部字节：跨块累加，不随开块重置。
	//
	// 为什么只记一份：块级那份（原 emitted）与整条这份原先各用一只 Builder，每帧写两遍；而块级
	// 那份就是本份在块起点之后的后缀，一个偏移量即可取代。整条这份不能省——生产实测的整段回放
	// 恰好落在块边界之后（tool_calls 关掉文本块、随后同形帧重发全篇），块级记账比不到它（见
	// messageReplay）。
	//
	// 用 Builder 而非 string +=：后者每帧把已收正文全量拷一遍，整条流 O(正文长度²)，
	// 输出越长每帧越慢（生产表现为「流到后面明显掉速」）。
	text strings.Builder
	// textBlockStart 是当前文本块在 text 里的起点（开块时挪到末尾）：text 的后缀即块级已发内容。
	textBlockStart int
	// textParts 是拼成 text 的帧数，用于消歧「本帧恰等于全篇」。
	textParts int
	// textBlockParts 是「当前块内已发过几个正文帧」，用于消歧「本帧文本恰等于已发内容」：
	// 详见 chatReconcile 的「已知边界」。
	textBlockParts int
	// toolArgsEmitted 是「上游 tool_calls index → 已作为参数增量发出的字节」，用于同一类对账。
	// 不做则累计型 arguments 会产出 `{...}{...}` 非法 JSON。
	// 用 Builder 而非 `emitted + args`（理由同 text）：对账要拿已发全文做前缀比较，
	// 而 `+=` 每帧重拷全文使整条工具参数流 O(参数长度²)。
	toolArgsEmitted map[int]*strings.Builder
	// toolArgsParts 语义同 textBlockParts，按 tool index 分别计。
	toolArgsParts map[int]int

	// deferredTools / deferredOrder 是「首工具之外、并行交错到达的工具」的挂起队列。
	//
	// 为什么：chat 上游能把多个工具的 index 交错发出（0,1,0,1），而枢纽下游（Anthropic /
	// Responses）是严格串行的单开块协议，已关块的增量一律被丢弃。若一见到新下标就关掉当前块，
	// 首工具的参数续片便落在已关块上（客户端拿到半截 JSON）。故首工具保持打开、其余按首次出现
	// 顺序挂起，工具组结束时整块补交。
	deferredTools map[int]*chatDeferredTool
	deferredOrder []int

	// 穿插正文是「工具组开着、参数尚未完整时穿插到达的正文」：复用 text 的后缀，不另设缓冲。
	//
	// 为什么不能直接开文本块：开块会关掉工具块，随后同 index 的参数尾片落在已关块上，客户端
	// 拿到半截 JSON 而流仍报成功。故先合并（不按帧持有），在参数完整或工具组收尾时整段交付
	// 一次；上限 chatPendingTextLimit，超出即视为不可恢复并拒绝伪成功。
	// pendingTextStart 是它在 text 里的起点：对账时块级基准。
	pendingTextStart int
	// pendingTextParts 是延后正文由几个上游帧拼成（>0 表示待交付），语义同 textBlockParts。
	pendingTextParts int

	usage      *Usage
	stopReason *StopReason
	// hasFinishReason 记录是否收到过非空 finish_reason：显式终态即使没有正文也算有效流。
	hasFinishReason bool
	// sawDone 记录是否收到 Chat 线终止哨兵 [DONE]；它也是协议结束证据。
	sawDone bool
}

type chatOpenBlock struct {
	index int
	kind  chatOpenBlockKind
}

// chatPendingTextLimit 是穿插正文的合并上限：超过即放弃等待工具组收口并拒绝伪成功。
// 64 KiB 与入站单帧量级同阶，正常的一次穿插正文远小于它。
const chatPendingTextLimit = 64 << 10

// chatDeferredTool 是挂起中的并行工具：只记块起始要用的 id/name，参数增量照旧记在
// toolArgsEmitted / toolArgsParts 里（复用同一套对账），交付留到工具组结束。
type chatDeferredTool struct {
	id   string
	name string
}

func newChatStreamDecoder(ctx ConvertCtx) StreamDecoder {
	return &chatStreamDecoder{
		ctx:             ctx,
		lastToolIndex:   -1,
		toolBlocks:      map[int]int{},
		toolArgsEmitted: map[int]*strings.Builder{},
		toolArgsParts:   map[int]int{},
		deferredTools:   map[int]*chatDeferredTool{},
	}
}

func (d *chatStreamDecoder) Push(chunk []byte) []Chunk {
	if d.finished {
		return nil
	}
	var out []Chunk
	for _, frame := range d.buffer.push(chunk) {
		d.consumeFrame(frame, &out)
	}
	return out
}

func (d *chatStreamDecoder) Flush() []Chunk {
	if d.finished {
		return nil
	}
	d.finished = true
	if d.nextBlockIndex == 0 && !d.hasFinishReason {
		// 无内容也无明确终态：不得补正常尾（那会把空正文/裸错误/角色帧/用量帧伪装成完整回复）。
		return []Chunk{{Kind: ChunkEnd, Failed: true}}
	}
	var out []Chunk
	d.ensureStart(&out)
	// 工具组收尾：先交付延后的穿插正文再关块；参数确属残缺且上游没有显式报截断时
	// 拒绝伪成功（不发正常终止事件）。
	incomplete := d.anyToolArgsIncomplete()
	d.deliverPendingText(&out)
	d.closeBlock(&out)
	if incomplete && !d.upstreamDeclaredTruncation() {
		d.failStream(&out, LossUnknownFieldTool, "tool_call.arguments")
		return out
	}
	if !d.hasFinishReason && !d.sawDone {
		// 无 finish_reason 也无 [DONE]：传输 EOF 不等同协议完成，保留已交付内容但按失败收尾。
		d.finished = true
		out = append(out, Chunk{Kind: ChunkEnd, Failed: true})
		return out
	}
	reason := StopUnknown
	if d.stopReason != nil {
		reason = *d.stopReason
	}
	delta := Chunk{Kind: ChunkDelta, StopReason: &reason}
	if !d.usage.IsEmpty() {
		delta.Usage = d.usage
	}
	out = append(out, delta, Chunk{Kind: ChunkEnd})
	return out
}

func (d *chatStreamDecoder) consumeFrame(frame SSEFrame, out *[]Chunk) {
	if d.finished {
		return
	}
	if strings.EqualFold(frame.Event, "error") {
		d.finished = true
		*out = append(*out, Chunk{Kind: ChunkEnd, Failed: true})
		return
	}
	if IsDoneFrame(frame) {
		d.sawDone = true
		return
	}
	payload := parseFrameJSON(frame)
	if payload == nil {
		return
	}
	if errorValue, ok := payload.Get("error"); ok && !errorValue.IsNull() {
		d.finished = true
		*out = append(*out, Chunk{Kind: ChunkEnd, Failed: true})
		return
	}
	d.ensureStart(out)

	choices, hasChoices := payload.Get("choices")
	if hasChoices && choices.IsArray() {
		for _, choice := range choices.Items() {
			if choice.IsObject() {
				d.consumeChoice(choice, out)
				if d.finished {
					return
				}
			}
		}
	}

	if usage, ok := payload.Get("usage"); ok && !usage.IsNull() {
		d.usage = mergeUsage(d.usage, usageFromOpenAIChat(usage))
	}
}

func (d *chatStreamDecoder) consumeChoice(choice *Value, out *[]Chunk) {
	delta := choice.ObjectField("delta")
	// fromMessage 记录正文取自 `message` 字段：那是**声明式**（OpenAI 规范里 message 是整条
	// 消息的载体，不是增量片），与 `delta` 的增量语义不同，对账策略也不一样。
	fromMessage := false
	if delta == nil {
		delta = choice.ObjectField("message")
		fromMessage = true
	}
	// finish_reason 非空的帧是**末帧**：它携带的正文按声明式处理（上游常在末帧回放累计全文）。
	_, hasFinish := stringField(choice, "finish_reason")
	declared := fromMessage || hasFinish
	if delta != nil {
		// 工具调用分两趟：先落「已见下标（已开块或挂起）的参数续片」，再处理会关闭当前块的
		// 推理/正文，最后才开新工具块。上游在同一帧里同时带正文与工具参数续片是合法形态
		// （工具调用途中模型再吐一句正文），若按「正文先、工具后」消费，续片会落在刚被正文
		// 关掉的块上——工具 JSON 参数被截断成非法 JSON，且丢在暗处。详见 consumeToolCall。
		calls := d.collectToolCalls(delta, fromMessage)
		for _, call := range calls {
			if d.toolKnown(call.index) {
				d.consumeToolCall(call, declared, out)
				if d.finished {
					return
				}
			}
		}

		if reasoning, ok := decodeChatReasoning(delta); ok && len(reasoning) > 0 {
			d.emitReasoning(reasoning, out)
		}
		d.emitContent(fieldOrNil(delta, "content"), out, declared)
		if d.finished {
			return
		}

		for _, call := range calls {
			if !d.toolKnown(call.index) {
				d.consumeToolCall(call, declared, out)
				if d.finished {
					return
				}
			}
		}
	}

	if finish, ok := stringField(choice, "finish_reason"); ok {
		reason := stopReasonFromOpenAIChat(finish, true)
		d.stopReason = &reason
		if strings.TrimSpace(finish) != "" {
			d.hasFinishReason = true
		}
	}
}

func (d *chatStreamDecoder) emitContent(content *Value, out *[]Chunk, declared bool) {
	if content == nil {
		return
	}
	if text, ok := content.String(); ok {
		if len(text) > 0 {
			d.emitText(text, out, declared)
		}
		return
	}
	if content.IsNull() {
		return
	}
	if content.IsArray() {
		for _, part := range content.Items() {
			if part.IsObject() {
				if text, ok := part.StringField("text"); ok {
					d.emitText(text, out, declared)
					continue
				}
			}
		}
		return
	}
}

func (d *chatStreamDecoder) emitText(text string, out *[]Chunk, declared bool) {
	if len(text) == 0 {
		return
	}
	// 消息级回放：块边界（tool_calls / thinking）之后重发的整段文本。
	// 块内那一份由下面的 chatReconcile 管，但块一关它的记账就归零，这条补的是跨块那一段。
	if messageReplay(d.text.String(), d.textParts, text) {
		return
	}
	newBlock := d.openBlock == nil || d.openBlock.kind != chatBlockText
	// 对账基准：有延后正文时与它比；否则只在**同一块内**做（新块没有已发内容可比）。
	var emitted string
	parts := 0
	if d.pendingTextParts > 0 {
		emitted, parts = d.text.String()[d.pendingTextStart:], d.pendingTextParts
	} else if !newBlock {
		emitted, parts = d.text.String()[d.textBlockStart:], d.textBlockParts
	}
	if emitted != "" {
		tail, isReplay := chatReconcile(emitted, text, declared, parts)
		if isReplay {
			text = tail
		}
	}
	if len(text) == 0 {
		// 本帧内容已全发过（完整回放）：一个字节都不该再发。
		return
	}
	if newBlock {
		if d.shouldDeferText() {
			d.deferText(text, out)
			return
		}
		d.closeBlock(out)
		index := d.nextBlockIndex
		d.nextBlockIndex++
		d.openBlock = &chatOpenBlock{index: index, kind: chatBlockText}
		d.textBlockStart = d.text.Len()
		d.textBlockParts = 0
		*out = append(*out, Chunk{
			Kind:       ChunkBlockStart,
			BlockIndex: intPtr(index),
			Block:      &Block{Kind: BlockText, Text: ""},
		})
	}
	d.textStarted = true
	d.text.WriteString(text)
	d.textParts++
	d.textBlockParts++
	*out = append(*out, Chunk{
		Kind:       ChunkBlockDelta,
		BlockIndex: intPtr(d.openBlock.index),
		TextDelta:  stringPtr(text),
	})
}

// shouldDeferText 报告当前正文是否必须延后：工具组还未收口（参数未完整或分片未到）时
// 不能关工具块；已有延后正文时继续合并。
func (d *chatStreamDecoder) shouldDeferText() bool {
	return d.pendingTextParts > 0 || !d.openToolArgsComplete()
}

// deferText 把穿插正文并入延后缓冲（不关工具块、不持有帧）。超限即不可恢复：
// 不能丢弃工具参数，也不能向客户端宣称响应完整。
func (d *chatStreamDecoder) deferText(text string, out *[]Chunk) {
	if d.pendingTextParts == 0 {
		d.pendingTextStart = d.text.Len()
	}
	if d.text.Len()-d.pendingTextStart+len(text) > chatPendingTextLimit {
		d.failStream(out, LossUnknownFieldContent, "content.interleaved_tool_args")
		return
	}
	d.text.WriteString(text)
	d.textParts++
	d.pendingTextParts++
	d.textStarted = true
}

// deliverPendingText 把延后的穿插正文一次性交付：先关工具块（及挂起的并行工具），
// 再把它作为单个文本块增量发出。没有延后正文时是空操作。
func (d *chatStreamDecoder) deliverPendingText(out *[]Chunk) {
	if d.pendingTextParts == 0 {
		return
	}
	text := d.text.String()[d.pendingTextStart:]
	d.closeBlock(out)
	index := d.nextBlockIndex
	d.nextBlockIndex++
	d.openBlock = &chatOpenBlock{index: index, kind: chatBlockText}
	d.textBlockStart = d.pendingTextStart
	d.textBlockParts = d.pendingTextParts
	d.pendingTextParts = 0
	d.textStarted = true
	*out = append(*out, Chunk{
		Kind:       ChunkBlockStart,
		BlockIndex: intPtr(index),
		Block:      &Block{Kind: BlockText, Text: ""},
	})
	*out = append(*out, Chunk{
		Kind:       ChunkBlockDelta,
		BlockIndex: intPtr(index),
		TextDelta:  stringPtr(text),
	})
}

// deliverPendingTextIfReady 在参数分片可能使工具组收口时尝试交付延后正文。
// appendedArgs 是本帧新增参数：先用 O(1) 末字节闸门收敛，只有「可能完整」才做全量校验，
// 避开了每个参数分片反复 json.Valid 的 O(n²)。
func (d *chatStreamDecoder) deliverPendingTextIfReady(out *[]Chunk, appendedArgs string) {
	if d.pendingTextParts == 0 || !chatToolArgsMightEnd(appendedArgs) {
		return
	}
	if !d.openToolArgsComplete() {
		return
	}
	d.deliverPendingText(out)
}

// openToolArgsComplete 报告当前工具组（已开块的首工具 + 挂起队列）的参数是否都已完整。
// 空参数视为未收口：上游可能只是还没发参数分片，此时若立刻关块，后续分片将无处安放。
func (d *chatStreamDecoder) openToolArgsComplete() bool {
	for index := range d.deferredTools {
		if !chatToolArgsSettled(d.toolArgsOf(index)) {
			return false
		}
	}
	if d.openBlock != nil && d.openBlock.kind == chatBlockTool {
		for index, blockIndex := range d.toolBlocks {
			if blockIndex == d.openBlock.index {
				return chatToolArgsSettled(d.toolArgsOf(index))
			}
		}
	}
	return true
}

// anyToolArgsIncomplete 报告整条流里是否还有非空且不是合法 JSON 的工具参数（含已关块）。
func (d *chatStreamDecoder) anyToolArgsIncomplete() bool {
	for index := range d.toolArgsEmitted {
		if !chatToolArgsValid(d.toolArgsOf(index)) {
			return true
		}
	}
	return false
}

// toolArgsOf 取某工具下标已记账的参数全文（不存在时为空串）。
func (d *chatStreamDecoder) toolArgsOf(index int) string {
	if emitted := d.toolArgsEmitted[index]; emitted != nil {
		return emitted.String()
	}
	return ""
}

// chatToolArgsSettled 判断参数账本是否已是不可能再续的完整 JSON。
// 空参数不算 settled；末字节闸门把全量校验收敛到「可能完整」的形态。
func chatToolArgsSettled(args string) bool {
	trimmed := strings.TrimRight(args, " \t\r\n")
	if trimmed == "" {
		return false
	}
	switch trimmed[len(trimmed)-1] {
	case '}', ']', '"':
		return json.Valid([]byte(trimmed))
	default:
		return false
	}
}

// chatToolArgsValid 判断收尾时的参数是否合法：空参（无参工具）是合法的。
func chatToolArgsValid(args string) bool {
	trimmed := strings.TrimRight(args, " \t\r\n")
	return trimmed == "" || json.Valid([]byte(trimmed))
}

// chatToolArgsMightEnd 是「本片可能把 JSON 补完整」的 O(1) 闸门。
func chatToolArgsMightEnd(args string) bool {
	trimmed := strings.TrimRight(args, " \t\r\n")
	if trimmed == "" {
		return false
	}
	switch trimmed[len(trimmed)-1] {
	case '}', ']', '"':
		return true
	default:
		return false
	}
}

// chatToolArgsCarryNewBytes 判断已关块后的参数分片是不是重复回放：完全相同或为已发前缀
// 算回放（忽略），其余是新字节（补不回去）。
func chatToolArgsCarryNewBytes(emitted string, args string) bool {
	if args == "" {
		return false
	}
	return args != emitted && !strings.HasPrefix(emitted, args)
}

// upstreamDeclaredTruncation 报告上游是否已显式声明截断 / 过滤：这类终态不是伪成功，
// 不得改写失败。
func (d *chatStreamDecoder) upstreamDeclaredTruncation() bool {
	return d.stopReason != nil && (*d.stopReason == StopMaxTokens || *d.stopReason == StopContentFilte)
}

// failStream 拒绝伪成功：记一条流式损失并发出带 Failed 的 ChunkEnd，让编码器只关块、
// 不补正常终止帧。
func (d *chatStreamDecoder) failStream(out *[]Chunk, capability, detail string) {
	d.ctx.reportStreamLoss(capability, detail)
	d.finished = true
	*out = append(*out, Chunk{Kind: ChunkEnd, Failed: true})
}

// chatReconcile 判定本帧文本是否已在之前发过，并算出应发的差额（返回 isReplay 为真时 text 已被改写）。
//
// declared 为真表示本帧是**声明式**（`message` 字段帧，或 `finish_reason` 非空的末帧）：
//   - message 字段在 OpenAI 规范里承载**整条消息**，不是增量片；
//   - 末帧常被上游用来回放累计全文（生产 chat 线实测重复即属此类）。
//
// emittedParts 是已发内容跨了几个帧，只用于消歧「本帧文本恰等于已发内容」。
//
// 判据（按已发内容与本帧文本的前缀关系分档）：
//
//	本帧是严格扩展（text 比 emitted 长且以其为前缀）→ 只发差额（累计型上游）
//	两相等（text == emitted）且（声明式 或 emitted 跨多帧）→ 一字不发（完整回放）
//	emitted 以 text 为前缀（本帧更短）且声明式           → 一字不发（声明里无新字节）
//	其余                                                  → 按普通增量放行
//
// 「严格扩展」一档**不分声明与否**都生效，因为它是唯一在两类帧上都安全的前缀关系。
//
// 已知边界（ponytail: 有意留的口，换的是不再重复）：非声明式帧携带「恰等于已发内容」的文本时，
// 字节上与「合法重复」不可区分——模型输出「哈哈」就是两个 `哈` 增量（emitted=`哈`、text=`哈`），
// 而混合型上游（实测的 delta_cum_mid 形态：中间一帧突然发累计全文）也表现为 text == emitted。
// 二者的判据取「已发内容是否由多个帧拼成」：单个帧的相等只能是合法重复（放行，不静默丢字）；
// 多帧拼出的整段被原样重发，则按回放丢弃。这是启发式，不是恒真定理——取舍依仓内既有优先级
// 「宁可重复、不静默丢字」与生产实测（chat 线 37% 重复均为整段回放）共同定的。
func chatReconcile(emitted string, text string, declared bool, emittedParts int) (string, bool) {
	if emitted == "" {
		return "", false
	}
	if strings.HasPrefix(text, emitted) {
		if len(text) > len(emitted) {
			return text[len(emitted):], true
		}
		if declared || emittedParts > 1 {
			return "", true
		}
		return "", false
	}
	if declared && strings.HasPrefix(emitted, text) {
		return "", true
	}
	return "", false
}

func (d *chatStreamDecoder) emitReasoning(text string, out *[]Chunk) {
	if d.textStarted {
		// 文本块已开，推理只能排在其后 → 客户端侧会顺序错乱，放弃该增量并记损
		d.ctx.reportStreamLoss(LossThinkingBlock, "thinking.after_text")
		return
	}
	if d.openBlock == nil || d.openBlock.kind != chatBlockThinking {
		d.closeBlock(out)
		index := d.nextBlockIndex
		d.nextBlockIndex++
		d.openBlock = &chatOpenBlock{index: index, kind: chatBlockThinking}
		*out = append(*out, Chunk{
			Kind:       ChunkBlockStart,
			BlockIndex: intPtr(index),
			Block:      &Block{Kind: BlockThinking},
		})
	}
	*out = append(*out, Chunk{
		Kind:           ChunkBlockDelta,
		BlockIndex:     intPtr(d.openBlock.index),
		ReasoningDelta: stringPtr(text),
	})
}

// chatToolCallEntry 是一帧里的一项工具调用及其已解析的下标。
//
// 下标单独存一份：同一帧要分两趟处理（先递续片、后开新块），下标解析必须只做一次，
// 否则「缺省下标沿用上一个」的语义会在两趟之间漂移。
type chatToolCallEntry struct {
	raw   *Value
	index int
}

// collectToolCalls 解析一帧里的 tool_calls 数组并定出每项的「仅工具调用的相对下标」。
func (d *chatStreamDecoder) collectToolCalls(delta *Value, fromMessage bool) []chatToolCallEntry {
	raw, hasToolCalls := delta.Get("tool_calls")
	if !hasToolCalls || raw.IsNull() {
		return nil
	}
	if !raw.IsArray() {
		return nil
	}
	entries := make([]chatToolCallEntry, 0, len(raw.Items()))
	for position, item := range raw.Items() {
		if item == nil || !item.IsObject() {
			continue
		}
		entries = append(entries, chatToolCallEntry{raw: item, index: d.toolCallIndexOf(item, position, fromMessage)})
	}
	return entries
}

// toolCallIndexOf 定出该项的工具下标，并更新「上一个下标」（缺省的续片沿用上一个）。
// 缺省下标在 delta 里是「上一个工具的续片」，在声明式 message 快照里却是「同帧多个独立完整调用」：
// 后者按数组内原始位置定下标，沿用上一个会把第二项并进第一个工具的参数账本，id/name 静默丢失。
func (d *chatStreamDecoder) toolCallIndexOf(raw *Value, position int, fromMessage bool) int {
	if value, ok := numberField(raw, "index"); ok && value != nil {
		index := int(*value)
		d.lastToolIndex = index
		return index
	}
	if fromMessage {
		return position
	}
	index := d.lastToolIndex
	if index < 0 {
		index = 0
	}
	d.lastToolIndex = index
	return index
}

// toolKnown 报告该工具下标是否已经见过（已开块或已挂起）。
func (d *chatStreamDecoder) toolKnown(index int) bool {
	if _, ok := d.toolBlocks[index]; ok {
		return true
	}
	_, ok := d.deferredTools[index]
	return ok
}

// consumeToolCall 处理一项工具调用：首次见到该下标时先发带 id/name 的块起始事件，
// 再发参数分片（顺序契约：参数分片到达前必须先有块起始）。
//
// declared 为真表示本帧是声明式（累计型 arguments 的常见位置），按 chatReconcile 对账；
// 无此对账时，累计型 arguments 会产出 `{...}{...}` 非法 JSON。
//
// 并行交错（index 0,1,0,1）：首工具保持打开、其余挂起，工具组结束时由 flushDeferredTools
// 按首次出现顺序整块补交——已开块一关就补不回它的参数，下游对已关块的增量一律丢弃。
func (d *chatStreamDecoder) consumeToolCall(call chatToolCallEntry, declared bool, out *[]Chunk) {
	fn := call.raw.ObjectField("function")
	if fn == nil {
		fn = NewObject()
	}
	args, _ := stringField(fn, "arguments")
	blockIndex, opened := d.toolBlocks[call.index]
	if !opened {
		if _, deferred := d.deferredTools[call.index]; deferred {
			// 挂起中：只记账，交付留到工具组结束。
			appended := d.reconcileToolArgs(call.index, args, declared)
			d.deliverPendingTextIfReady(out, appended)
			return
		}
		if d.openBlock != nil && d.openBlock.kind == chatBlockTool {
			appended := d.deferTool(call, fn, args, declared)
			d.deliverPendingTextIfReady(out, appended)
			return
		}
		d.closeBlock(out)
		blockIndex = d.nextBlockIndex
		d.nextBlockIndex++
		d.toolBlocks[call.index] = blockIndex
		d.openBlock = &chatOpenBlock{index: blockIndex, kind: chatBlockTool}
		id, name := d.toolIdentity(call, fn)
		*out = append(*out, Chunk{
			Kind:       ChunkBlockStart,
			BlockIndex: intPtr(blockIndex),
			Block:      &Block{Kind: BlockToolCall, ID: id, Name: name},
		})
	} else if d.openBlock == nil || d.openBlock.index != blockIndex {
		// 块已关：完全相同/前缀重复按回放忽略；出现新字节则补不回去，只能记损并
		// 拒绝伪成功（不得让客户端拿半截 JSON 当成功结果）。
		if chatToolArgsCarryNewBytes(d.toolArgsOf(call.index), args) {
			d.deliverPendingText(out)
			d.failStream(out, LossUnknownFieldTool, "tool_call.arguments")
		}
		return
	}
	appended := d.reconcileToolArgs(call.index, args, declared)
	if appended != "" {
		*out = append(*out, Chunk{
			Kind:       ChunkBlockDelta,
			BlockIndex: intPtr(blockIndex),
			ArgsDelta:  stringPtr(appended),
		})
	}
	d.deliverPendingTextIfReady(out, appended)
}

// deferTool 把并行交错到达的工具挂起：块起始要用的 id/name 先存下，参数照旧记账。
func (d *chatStreamDecoder) deferTool(call chatToolCallEntry, fn *Value, args string, declared bool) string {
	id, name := d.toolIdentity(call, fn)
	d.deferredTools[call.index] = &chatDeferredTool{id: id, name: name}
	d.deferredOrder = append(d.deferredOrder, call.index)
	return d.reconcileToolArgs(call.index, args, declared)
}

// toolIdentity 定出块起始的 id 与客户端原名。
func (d *chatStreamDecoder) toolIdentity(call chatToolCallEntry, fn *Value) (string, string) {
	rawID, _ := stringField(call.raw, "id")
	id := rawID
	if id == "" {
		id = MakeToolCallID("stream:" + strconv.Itoa(call.index))
	}
	// 解出的名字是客户端原名（上游回显的是规范化名）
	wireName, _ := stringField(fn, "name")
	return id, d.ctx.fromWireName(wireName)
}

// reconcileToolArgs 把本帧参数按 chatReconcile 对账后记入该下标的账本，返回本帧应交付的字节。
// 挂起中的工具只要记账（返回值丢弃），交付时整段发出。
func (d *chatStreamDecoder) reconcileToolArgs(index int, args string, declared bool) string {
	emitted := d.toolArgsEmitted[index]
	if emitted == nil {
		emitted = &strings.Builder{}
		d.toolArgsEmitted[index] = emitted
	}
	if tail, isReplay := chatReconcile(emitted.String(), args, declared, d.toolArgsParts[index]); isReplay {
		args = tail
	}
	if args == "" {
		return ""
	}
	emitted.WriteString(args)
	d.toolArgsParts[index]++
	return args
}

// closeBlock 关掉当前块。工具块关掉时顺带把挂起的并行工具按首次顺序整块补交：
// 挂起队列只在工具块打开期间存在，故这里是唯一的收尾点。
func (d *chatStreamDecoder) closeBlock(out *[]Chunk) {
	if d.openBlock == nil {
		return
	}
	wasTool := d.openBlock.kind == chatBlockTool
	*out = append(*out, Chunk{Kind: ChunkBlockStop, BlockIndex: intPtr(d.openBlock.index)})
	d.openBlock = nil
	if wasTool {
		d.flushDeferredTools(out)
	}
}

// flushDeferredTools 按首次出现顺序把挂起的并行工具逐个整块交付（起始 → 参数 → 结束）。
// 参数在对账账本里已攒齐，这里只发一次增量：攒的是工具组内的挂起项，不是整条流。
func (d *chatStreamDecoder) flushDeferredTools(out *[]Chunk) {
	for len(d.deferredOrder) > 0 {
		index := d.deferredOrder[0]
		d.deferredOrder = d.deferredOrder[1:]
		entry := d.deferredTools[index]
		delete(d.deferredTools, index)
		blockIndex := d.nextBlockIndex
		d.nextBlockIndex++
		d.toolBlocks[index] = blockIndex
		*out = append(*out, Chunk{
			Kind:       ChunkBlockStart,
			BlockIndex: intPtr(blockIndex),
			Block:      &Block{Kind: BlockToolCall, ID: entry.id, Name: entry.name},
		})
		if emitted := d.toolArgsEmitted[index]; emitted != nil && emitted.Len() > 0 {
			*out = append(*out, Chunk{
				Kind:       ChunkBlockDelta,
				BlockIndex: intPtr(blockIndex),
				ArgsDelta:  stringPtr(emitted.String()),
			})
		}
		*out = append(*out, Chunk{Kind: ChunkBlockStop, BlockIndex: intPtr(blockIndex)})
	}
}

func (d *chatStreamDecoder) ensureStart(out *[]Chunk) {
	if d.started {
		return
	}
	d.started = true
	*out = append(*out, Chunk{Kind: ChunkStart})
}

// ---------------------------------------------------------------------------
// 编码：枢纽块 → 客户端 SSE
// ---------------------------------------------------------------------------

type chatStreamEncoder struct {
	ctx     ConvertCtx
	chunkID string

	started     bool
	finishSent  bool
	doneSent    bool
	hasToolCall bool

	nextToolIndex int
	// toolIndexes 是「枢纽 blockIndex → tool_calls 相对下标」。
	toolIndexes map[int]int

	usage *Usage
}

func newChatStreamEncoder(ctx ConvertCtx) StreamEncoder {
	return &chatStreamEncoder{
		ctx:         ctx,
		chunkID:     MakeSyntheticResponseID(ProtocolOpenAIChat),
		toolIndexes: map[int]int{},
	}
}

func (e *chatStreamEncoder) Push(chunk Chunk) [][]byte {
	if e.doneSent {
		return nil
	}
	var out [][]byte
	switch chunk.Kind {
	case ChunkStart:
		// Anthropic 上游把输入与缓存读取放在 message_start（ChunkStart.Usage）：
		// 不在这里合并，本线终态只剩输出量，跨线后客户端看到 0。
		if chunk.Usage != nil {
			e.usage = mergeUsage(e.usage, chunk.Usage)
		}
		out = append(out, e.ensureStart()...)

	case ChunkBlockStart:
		out = append(out, e.ensureStart()...)
		block := chunk.Block
		if block != nil && block.Kind == BlockToolCall && chunk.BlockIndex != nil {
			index := e.allocateToolIndex(*chunk.BlockIndex)
			e.hasToolCall = true
			id := block.ID
			if id == "" {
				id = MakeToolCallID("stream:" + strconv.Itoa(*chunk.BlockIndex))
			}
			out = append(out, e.frame(NewObject().Set("tool_calls", NewArray(NewObject().
				Set("index", NewNumberInt(int64(index))).
				Set("id", NewString(id)).
				Set("type", NewString("function")).
				Set("function", NewObject().
					Set("name", NewString(block.Name)).
					Set("arguments", NewString("")))))))
		}
		out = append(out, e.startPayloadFrames(block)...)

	case ChunkBlockDelta:
		out = append(out, e.ensureStart()...)
		switch {
		case chunk.TextDelta != nil && len(*chunk.TextDelta) > 0:
			out = append(out, e.frame(NewObject().Set("content", NewString(*chunk.TextDelta))))
		case chunk.ReasoningDelta != nil && len(*chunk.ReasoningDelta) > 0:
			out = append(out, e.frame(NewObject().Set("reasoning_content", NewString(*chunk.ReasoningDelta))))
		case chunk.ArgsDelta != nil && len(*chunk.ArgsDelta) > 0:
			index, ok := 0, false
			if chunk.BlockIndex != nil {
				index, ok = e.toolIndexes[*chunk.BlockIndex]
			}
			if !ok {
				return out
			}
			out = append(out, e.frame(NewObject().Set("tool_calls", NewArray(NewObject().
				Set("index", NewNumberInt(int64(index))).
				Set("function", NewObject().Set("arguments", NewString(*chunk.ArgsDelta)))))))
		default:
			// 空增量：本线无可产出的帧
		}

	case ChunkBlockStop:
		// 本线无块结束事件

	case ChunkDelta:
		out = append(out, e.ensureStart()...)
		if chunk.Usage != nil && !chunk.Usage.IsEmpty() {
			e.usage = mergeUsage(e.usage, chunk.Usage)
		}
		if chunk.Citations != nil {
			// 注解在 chat 线是 message 级字段（`delta.annotations`），没有块归属位；逐帧发出。
			out = append(out, e.frame(NewObject().Set("annotations", NewArray(chunk.Citations))))
			if chunk.StopReason == nil {
				// 引用帧不是终止帧：顺手发 finish_reason 会把流提前结束。
				return out
			}
		}
		out = append(out, e.finishFrame(chunk.StopReason))

	case ChunkEnd:
		out = append(out, e.ensureStart()...)
		if chunk.Failed {
			// 上游已失败：发一次协议错误对象，不发 finish_reason 与 [DONE]，Flush 也不再补。
			out = append(out, e.failureFrame())
			e.doneSent = true
			return out
		}
		if !e.finishSent {
			out = append(out, e.finishFrame(nil))
		}
		out = append(out, e.doneFrame())
		e.doneSent = true

	default:
	}
	return out
}

func (e *chatStreamEncoder) Flush() [][]byte {
	if !e.started || e.doneSent {
		return nil
	}
	var out [][]byte
	// 顺序契约：finish_reason 非空的分块之后才可发 [DONE]
	if !e.finishSent {
		out = append(out, e.finishFrame(nil))
	}
	out = append(out, e.doneFrame())
	e.doneSent = true
	return out
}

func (e *chatStreamEncoder) ensureStart() [][]byte {
	if e.started {
		return nil
	}
	e.started = true
	return [][]byte{e.frame(NewObject().
		Set("role", NewString("assistant")).
		Set("content", NewString("")))}
}

// startPayloadFrames 把块起始帧携带的载荷转成本线的增量帧。
//
// 为什么需要：Anthropic 的 content_block_start 允许自带 text / thinking 正文，而 Chat 线没有
// 「起始帧带正文」的位置；不转就在跨线时把整段载荷丢掉（上游一个增量都不发时正文全无）。
// 只搬当前块声明过的正文，不臆造（签名字段不在本线表示，略过）。
func (e *chatStreamEncoder) startPayloadFrames(block *Block) [][]byte {
	if block == nil {
		return nil
	}
	switch block.Kind {
	case BlockText:
		if block.Text == "" {
			return nil
		}
		return [][]byte{e.frame(NewObject().Set("content", NewString(block.Text)))}
	case BlockThinking:
		if block.Text == "" {
			return nil
		}
		return [][]byte{e.frame(NewObject().Set("reasoning_content", NewString(block.Text)))}
	case BlockToolCall:
		// 工具起始帧不携带可搬的正文（id/name 已另成帧，参数走增量）。
		return nil
	default:
		// 本线无承载位的块（外线 opaque 等）：整块丢，记一条。
		e.ctx.reportDroppedBlock(block)
		return nil
	}
}

func (e *chatStreamEncoder) allocateToolIndex(blockIndex int) int {
	if existing, ok := e.toolIndexes[blockIndex]; ok {
		return existing
	}
	index := e.nextToolIndex
	e.nextToolIndex++
	e.toolIndexes[blockIndex] = index
	return index
}

// failureFrame 生成 Chat 线的协议错误对象帧：通用类别与固定可理解文案，不含上游原文。
func (e *chatStreamEncoder) failureFrame() []byte {
	body := NewObject().Set("error", NewObject().
		Set("type", NewString("server_error")).
		Set("message", NewString(streamFailureMessage)))
	return AppendJSONSSEFrame(nil, "", body)
}

func (e *chatStreamEncoder) frame(delta *Value) []byte {
	return e.serializeFrame(NewObject().
		Set("index", NewNumberInt(0)).
		Set("delta", delta).
		Set("finish_reason", NewNull()))
}

func (e *chatStreamEncoder) finishFrame(stopReason *StopReason) []byte {
	e.finishSent = true
	reason := StopUnknown
	if stopReason != nil {
		reason = *stopReason
	}
	body := NewObject().
		Set("id", NewString(e.chunkID)).
		Set("object", NewString("chat.completion.chunk")).
		Set("model", NewString(e.ctx.Model)).
		Set("choices", NewArray(NewObject().
			Set("index", NewNumberInt(0)).
			Set("delta", NewObject()).
			Set("finish_reason", NewString(stopReasonToOpenAIChat(reason, e.hasToolCall)))))
	if e.usage != nil && !e.usage.IsEmpty() {
		body.Set("usage", usageToOpenAIChat(e.usage))
	}
	return AppendJSONSSEFrame(nil, "", body)
}

func (e *chatStreamEncoder) serializeFrame(choice *Value) []byte {
	body := NewObject().
		Set("id", NewString(e.chunkID)).
		Set("object", NewString("chat.completion.chunk")).
		Set("model", NewString(e.ctx.Model)).
		Set("choices", NewArray(choice))
	return AppendJSONSSEFrame(nil, "", body)
}

func (e *chatStreamEncoder) doneFrame() []byte {
	return []byte("data: " + DoneSentinel + "\n\n")
}
