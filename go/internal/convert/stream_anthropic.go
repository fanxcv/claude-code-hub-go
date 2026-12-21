package convert

import (
	"math"
	"strconv"
	"strings"
)

// anthropic-messages · 流式编解码
//
// 顺序契约：message_start → content_block_start → content_block_delta* → content_block_stop →
// … → message_delta → message_stop。
// 索引映射：维护「枢纽 blockIndex ↔ Anthropic content_block index」双向映射，且 block_start
// 一定先于该块的任何 delta 发出（上游 index 与枢纽下标不是一回事）。

type anthropicStreamDecoder struct {
	ctx    ConvertCtx
	buffer sseFrameBuffer

	started bool
	ended   bool
	failed  bool

	pendingStop  *StopReason
	pendingUsage *Usage

	hubCounter int
	// indexMap 是「上游 content_block index → 枢纽 blockIndex」。
	indexMap map[int]int

	malformedFrames int
}

func newAnthropicStreamDecoder(ctx ConvertCtx) StreamDecoder {
	return &anthropicStreamDecoder{ctx: ctx, indexMap: map[int]int{}}
}

func (d *anthropicStreamDecoder) hubIndexFor(wireIndex int) int {
	if existing, ok := d.indexMap[wireIndex]; ok {
		return existing
	}
	mapped := d.hubCounter
	d.hubCounter++
	d.indexMap[wireIndex] = mapped
	return mapped
}

func (d *anthropicStreamDecoder) mappedIndex(wireIndex int) (int, bool) {
	mapped, ok := d.indexMap[wireIndex]
	return mapped, ok
}

// startBlockToHub 把 Anthropic 的 content_block 骨架转为枢纽块；无法映射返回 nil。
func (d *anthropicStreamDecoder) startBlockToHub(raw *Value) *Block {
	if raw == nil || !raw.IsObject() {
		return nil
	}
	blockType, _ := stringField(raw, "type")
	switch blockType {
	case "text":
		text, _ := stringField(raw, "text")
		return &Block{Kind: BlockText, Text: text}
	case "tool_use":
		rawID, _ := stringField(raw, "id")
		id := rawID
		if id == "" {
			id = MakeToolCallID("stream:" + strconv.Itoa(d.hubCounter))
		} else {
			id = NormalizeToolCallID(id)
		}
		name, _ := stringField(raw, "name")
		return &Block{
			Kind: BlockToolCall,
			ID:   id,
			Name: d.ctx.fromWireName(name),
		}
	case "thinking":
		text, _ := stringField(raw, "thinking")
		signature, _ := stringField(raw, "signature")
		return &Block{Kind: BlockThinking, Text: text, Signature: signature}
	case "redacted_thinking":
		data, _ := stringField(raw, "data")
		// 无真实 data：不得伪造
		if data == "" {
			return nil
		}
		return &Block{Kind: BlockThinking, Redacted: true, Signature: data}
	default:
		return nil
	}
}

func (d *anthropicStreamDecoder) handleFrame(frame SSEFrame) []Chunk {
	if d.failed {
		return nil
	}
	payload := parseFrameJSON(frame)
	if payload == nil {
		d.malformedFrames++
		return nil
	}
	event := effectiveFrameEvent(frame, payload)
	if event == "error" || event == "response.error" || payloadHasErrorObject(payload) {
		d.failed = true
		d.pendingStop = nil
		d.pendingUsage = nil
		return []Chunk{{Kind: ChunkEnd, Failed: true}}
	}

	switch event {
	case "message_start":
		if d.started {
			return nil
		}
		d.started = true
		message := payload.ObjectField("message")
		usage := usageFromAnthropic(fieldOrNil(message, "usage"))
		chunk := Chunk{Kind: ChunkStart}
		if !usage.IsEmpty() {
			chunk.Usage = usage
		}
		return []Chunk{chunk}

	case "content_block_start":
		wireIndex := intOrDefault(payload, "index", 0)
		block := d.startBlockToHub(payload.ObjectField("content_block"))
		if block == nil {
			return nil
		}
		return []Chunk{{Kind: ChunkBlockStart, BlockIndex: intPtr(d.hubIndexFor(wireIndex)), Block: block}}

	case "content_block_delta":
		wireIndex := intOrDefault(payload, "index", 0)
		hub, ok := d.mappedIndex(wireIndex)
		if !ok {
			return nil
		}
		delta := payload.ObjectField("delta")
		deltaType, _ := stringField(delta, "type")
		switch deltaType {
		case "text_delta":
			text, _ := stringField(delta, "text")
			return []Chunk{{Kind: ChunkBlockDelta, BlockIndex: intPtr(hub), TextDelta: stringPtr(text)}}
		case "input_json_delta":
			partial, _ := stringField(delta, "partial_json")
			return []Chunk{{Kind: ChunkBlockDelta, BlockIndex: intPtr(hub), ArgsDelta: stringPtr(partial)}}
		case "thinking_delta":
			thinking, _ := stringField(delta, "thinking")
			return []Chunk{{Kind: ChunkBlockDelta, BlockIndex: intPtr(hub), ReasoningDelta: stringPtr(thinking)}}
		case "signature_delta":
			// 枢纽块无签名增量通道，只能忽略并计数（不伪造）
			return nil
		case "citations_delta":
			// 引用不是正文，也不属于块的文本：单独成块交付，由编码器按目标线重排。
			citation := delta.ObjectField("citation")
			if citation == nil || !citation.IsObject() {
				return nil
			}
			return []Chunk{{Kind: ChunkDelta, Citations: citation}}
		default:
			return nil
		}

	case "content_block_stop":
		hub, ok := d.mappedIndex(intOrDefault(payload, "index", 0))
		if !ok {
			return nil
		}
		return []Chunk{{Kind: ChunkBlockStop, BlockIndex: intPtr(hub)}}

	case "message_delta":
		delta := payload.ObjectField("delta")
		rawReason, hasReason := stringField(delta, "stop_reason")
		reason := StopReasonFromAnthropic(rawReason, hasReason)
		d.pendingStop = &reason
		usage := usageFromAnthropic(fieldOrNil(payload, "usage"))
		if !usage.IsEmpty() {
			d.pendingUsage = mergeUsage(d.pendingUsage, usage)
		}
		// 终态元数据等到 message_stop 一并吐出：缺尾或随后报错时不得留下成功标记。
		return nil

	case "message_stop":
		if d.ended {
			return nil
		}
		d.ended = true
		var out []Chunk
		if d.pendingStop != nil {
			chunk := Chunk{Kind: ChunkDelta, StopReason: d.pendingStop}
			if d.pendingUsage != nil {
				chunk.Usage = d.pendingUsage
			}
			out = append(out, chunk)
		}
		d.pendingStop = nil
		d.pendingUsage = nil
		return append(out, Chunk{Kind: ChunkEnd})

	default:
		// ping / 未知事件：忽略但计数
		return nil
	}
}

func (d *anthropicStreamDecoder) Push(chunk []byte) []Chunk {
	var out []Chunk
	for _, frame := range d.buffer.push(chunk) {
		out = append(out, d.handleFrame(frame)...)
	}
	return out
}

func (d *anthropicStreamDecoder) Flush() []Chunk {
	// 只有真实 message_stop 才算协议完成；缺尾 EOF 保留已交付内容但按失败收尾。
	if !d.started || d.ended || d.failed {
		return nil
	}
	d.failed = true
	d.pendingStop = nil
	d.pendingUsage = nil
	return []Chunk{{Kind: ChunkEnd, Failed: true}}
}

// ---------------------------------------------------------------------------
// 编码：枢纽块 → 客户端 Anthropic SSE
// ---------------------------------------------------------------------------

const (
	anthropicDeferredToolMaxBytes      = 64 << 10
	anthropicDeferredToolTotalMaxBytes = 1 << 20
	anthropicDeferredToolMaxCount      = 64
)

type anthropicDeferredTool struct {
	hub     int
	block   *Block
	args    strings.Builder
	stopped bool
}

type anthropicStreamEncoder struct {
	ctx ConvertCtx

	started   bool
	deltaSent bool
	ended     bool
	failed    bool

	stopReason StopReason
	usage      *Usage
	// hasToolCall 记录流向客户端的块里是否出现过工具调用。stop_reason 的 tool_use 由
	// 「响应里是否真有工具块」决定，不单看上游给的终止原因：chat/responses 上游常常不给对应的
	// 终止语义（completed / finish_reason 缺失），只信上游会让客户端拿到工具块却看到 end_turn。
	hasToolCall bool

	wireCounter int
	// openBlock 是当前未关闭的块（枢纽下标 ↔ 本线下标）。
	openBlock *anthropicOpenBlock
	// deferred 是按首次出现顺序暂存的非活动工具块（首工具之外）。
	deferred      map[int]*anthropicDeferredTool
	deferredOrder []int
	deferredBytes int

	autoClosedBlocks int
}

type anthropicOpenBlock struct {
	hub  int
	wire int
	tool bool
	// placeholderSignature 非空时，关闭本块前补发一条 signature_delta（见
	// PlaceholderThinkingSignature）：官方流式的签名走增量事件，块起始里不带。
	placeholderSignature string
}

func newAnthropicStreamEncoder(ctx ConvertCtx) StreamEncoder {
	return &anthropicStreamEncoder{ctx: ctx, stopReason: StopEndTurn, deferred: map[int]*anthropicDeferredTool{}}
}

func (e *anthropicStreamEncoder) emit(event string, payload *Value) []byte {
	return AppendJSONSSEFrame(nil, event, payload)
}

func (e *anthropicStreamEncoder) ensureStart() [][]byte {
	if e.started {
		return nil
	}
	e.started = true
	// 枢纽 start 块常不带 usage（上游要等 message_delta 才给），此时以 0 占位，字段名仍由
	// usageToAnthropic 统一渲染；真实数值随后由 message_delta 覆盖。
	startUsage := mergeUsage(&Usage{InputTokens: floatPtr(0), OutputTokens: floatPtr(0)}, e.usage)
	message := NewObject().
		Set("id", NewString(MakeSyntheticResponseID(ProtocolAnthropicMessages))).
		Set("type", NewString("message")).
		Set("role", NewString("assistant")).
		Set("model", NewString(e.ctx.Model)).
		Set("content", NewArray()).
		Set("stop_reason", NewNull()).
		Set("stop_sequence", NewNull()).
		Set("usage", usageToAnthropic(startUsage))
	payload := NewObject().
		Set("type", NewString("message_start")).
		Set("message", message)
	return [][]byte{e.emit("message_start", payload)}
}

// closeOpenBlock 关闭当前块；implicit 表示枢纽未发 block_stop、由编码器代发（计入 stats）。
func (e *anthropicStreamEncoder) closeOpenBlock(implicit bool) [][]byte {
	if e.openBlock == nil {
		return nil
	}
	var out [][]byte
	if signature := e.openBlock.placeholderSignature; signature != "" {
		// 签名必须在块内、stop 之前到达；顺序为 thinking_delta… → signature_delta → stop。
		payload := NewObject().
			Set("type", NewString("content_block_delta")).
			Set("index", NewNumberInt(int64(e.openBlock.wire))).
			Set("delta", NewObject().
				Set("type", NewString("signature_delta")).
				Set("signature", NewString(signature)))
		out = append(out, e.emit("content_block_delta", payload))
	}
	payload := NewObject().
		Set("type", NewString("content_block_stop")).
		Set("index", NewNumberInt(int64(e.openBlock.wire)))
	e.openBlock = nil
	if implicit {
		e.autoClosedBlocks++
	}
	out = append(out, e.emit("content_block_stop", payload))
	return out
}

func (e *anthropicStreamEncoder) ensureDelta() [][]byte {
	if e.deltaSent {
		return nil
	}
	e.deltaSent = true
	payload := NewObject().
		Set("type", NewString("message_delta")).
		Set("delta", NewObject().
			Set("stop_reason", NewString(stopReasonToAnthropic(e.stopReason, e.hasToolCall))).
			Set("stop_sequence", NewNull()))
	if e.usage != nil && !e.usage.IsEmpty() {
		payload.Set("usage", usageToAnthropic(e.usage))
	}
	return [][]byte{e.emit("message_delta", payload)}
}

// skeletonFor 生成本线可用的块起始骨架；无表示返回 nil。
func (e *anthropicStreamEncoder) skeletonFor(block *Block) *Value {
	if block == nil {
		return nil
	}
	switch block.Kind {
	case BlockText:
		return NewObject().Set("type", NewString("text")).Set("text", NewString(block.Text))
	case BlockToolCall:
		id := block.ID
		if id == "" {
			id = MakeToolCallID("stream:" + strconv.Itoa(e.wireCounter))
		} else {
			id = NormalizeToolCallID(id)
		}
		return NewObject().
			Set("type", NewString("tool_use")).
			Set("id", NewString(id)).
			Set("name", NewString(e.ctx.toWireName(block.Name))).
			Set("input", NewObject())
	case BlockThinking:
		if block.Redacted {
			// 无真实 data：不得伪造
			if block.Signature == "" {
				return nil
			}
			return NewObject().
				Set("type", NewString("redacted_thinking")).
				Set("data", NewString(block.Signature))
		}
		skeleton := NewObject().
			Set("type", NewString("thinking")).
			Set("thinking", NewString(block.Text))
		if block.Signature != "" {
			skeleton.Set("signature", NewString(block.Signature))
		}
		return skeleton
	default:
		// opaque 块在流式下不适用：整块丢，记一条。
		e.ctx.reportDroppedBlock(block)
		return nil
	}
}

func (e *anthropicStreamEncoder) deferToolBlock(chunk Chunk) [][]byte {
	if chunk.Block == nil || chunk.Block.Kind != BlockToolCall || chunk.BlockIndex == nil {
		return nil
	}
	hub := *chunk.BlockIndex
	if e.openBlock != nil && e.openBlock.hub == hub {
		return nil
	}
	if _, exists := e.deferred[hub]; exists {
		return nil
	}
	if len(e.deferredOrder) >= anthropicDeferredToolMaxCount || e.deferredBytes >= anthropicDeferredToolTotalMaxBytes {
		return e.failDeferredTool()
	}
	e.deferred[hub] = &anthropicDeferredTool{hub: hub, block: chunk.Block}
	e.deferredOrder = append(e.deferredOrder, hub)
	return nil
}

func (e *anthropicStreamEncoder) bufferDeferredArgs(entry *anthropicDeferredTool, delta string) bool {
	if delta == "" {
		return true
	}
	if entry.args.Len()+len(delta) > anthropicDeferredToolMaxBytes ||
		e.deferredBytes+len(delta) > anthropicDeferredToolTotalMaxBytes {
		return false
	}
	entry.args.WriteString(delta)
	e.deferredBytes += len(delta)
	return true
}

func (e *anthropicStreamEncoder) removeDeferred(hub int) *anthropicDeferredTool {
	entry := e.deferred[hub]
	if entry == nil {
		return nil
	}
	delete(e.deferred, hub)
	for index, current := range e.deferredOrder {
		if current == hub {
			e.deferredOrder = append(e.deferredOrder[:index], e.deferredOrder[index+1:]...)
			break
		}
	}
	e.deferredBytes -= entry.args.Len()
	return entry
}

// failureFrame 生成 Anthropic 线的协议错误事件：通用类别与固定可理解文案，不含上游原文。
func (e *anthropicStreamEncoder) failureFrame() []byte {
	payload := NewObject().
		Set("type", NewString("error")).
		Set("error", NewObject().
			Set("type", NewString("api_error")).
			Set("message", NewString(streamFailureMessage)))
	return e.emit("error", payload)
}

// failDeferredTool 在延迟工具暂存越界时进入不可恢复失败：关掉当前块并发一次协议错误事件，
// 不再补成功终止帧，Flush 也不再补。
func (e *anthropicStreamEncoder) failDeferredTool() [][]byte {
	if e.failed {
		return nil
	}
	e.failed = true
	e.deferred = map[int]*anthropicDeferredTool{}
	e.deferredOrder = nil
	e.deferredBytes = 0
	e.ctx.reportStreamLoss(LossUnknownFieldTool, "tool_call.deferred_buffer_overflow")
	var out [][]byte
	out = append(out, e.closeOpenBlock(true)...)
	out = append(out, e.failureFrame())
	e.deltaSent = true
	e.ended = true
	return out
}

func (e *anthropicStreamEncoder) openDeferredTool(entry *anthropicDeferredTool) [][]byte {
	var out [][]byte
	out = append(out, e.ensureStart()...)
	out = append(out, e.closeOpenBlock(true)...)
	skeleton := e.skeletonFor(entry.block)
	if skeleton == nil {
		return out
	}
	wire := e.wireCounter
	e.wireCounter++
	e.hasToolCall = true
	e.openBlock = &anthropicOpenBlock{hub: entry.hub, wire: wire, tool: true}
	out = append(out, e.emit("content_block_start", NewObject().
		Set("type", NewString("content_block_start")).
		Set("index", NewNumberInt(int64(wire))).
		Set("content_block", skeleton)))
	if entry.args.Len() > 0 {
		out = append(out, e.emit("content_block_delta", NewObject().
			Set("type", NewString("content_block_delta")).
			Set("index", NewNumberInt(int64(wire))).
			Set("delta", NewObject().
				Set("type", NewString("input_json_delta")).
				Set("partial_json", NewString(entry.args.String())))))
	}
	return out
}

func (e *anthropicStreamEncoder) flushStoppedDeferred() [][]byte {
	var out [][]byte
	for len(e.deferredOrder) > 0 {
		hub := e.deferredOrder[0]
		entry := e.deferred[hub]
		if entry == nil || !entry.stopped {
			break
		}
		e.removeDeferred(hub)
		out = append(out, e.openDeferredTool(entry)...)
		out = append(out, e.closeOpenBlock(false)...)
	}
	return out
}

func (e *anthropicStreamEncoder) flushAllDeferred() [][]byte {
	var out [][]byte
	for len(e.deferredOrder) > 0 {
		hub := e.deferredOrder[0]
		entry := e.removeDeferred(hub)
		if entry == nil {
			continue
		}
		out = append(out, e.openDeferredTool(entry)...)
		out = append(out, e.closeOpenBlock(false)...)
	}
	return out
}

func (e *anthropicStreamEncoder) Push(chunk Chunk) [][]byte {
	if e.failed {
		return nil
	}
	var out [][]byte
	switch chunk.Kind {
	case ChunkStart:
		if chunk.Usage != nil {
			e.usage = mergeUsage(e.usage, chunk.Usage)
		}
		out = append(out, e.ensureStart()...)
		return out

	case ChunkBlockStart:
		if chunk.Block != nil && chunk.Block.Kind == BlockToolCall {
			if (e.openBlock != nil && e.openBlock.tool) || len(e.deferredOrder) > 0 {
				out = append(out, e.deferToolBlock(chunk)...)
				return out
			}
		}
		skeleton := e.skeletonFor(chunk.Block)
		if skeleton == nil {
			return out
		}
		out = append(out, e.ensureStart()...)
		out = append(out, e.closeOpenBlock(true)...)
		out = append(out, e.flushStoppedDeferred()...)
		hub := e.wireCounter
		if chunk.BlockIndex != nil {
			hub = *chunk.BlockIndex
		}
		wire := e.wireCounter
		e.wireCounter++
		// 无签名的思考块（来自 chat/responses 线上游）：补占位签名，但签名走 signature_delta，
		// 不塞进块起始——与官方流式形态一致。有真实签名时不动（保持既有透传形状）。
		placeholderSignature := ""
		if chunk.Block != nil && chunk.Block.Kind == BlockToolCall {
			e.hasToolCall = true
		}
		if block := chunk.Block; block != nil && block.Kind == BlockThinking &&
			!block.Redacted && block.Signature == "" && e.ctx.shouldPlaceholderThinkingSignature() {
			placeholderSignature = PlaceholderThinkingSignature()
		}
		e.openBlock = &anthropicOpenBlock{
			hub:                  hub,
			wire:                 wire,
			tool:                 chunk.Block != nil && chunk.Block.Kind == BlockToolCall,
			placeholderSignature: placeholderSignature,
		}
		payload := NewObject().
			Set("type", NewString("content_block_start")).
			Set("index", NewNumberInt(int64(wire))).
			Set("content_block", skeleton)
		out = append(out, e.emit("content_block_start", payload))
		return out

	case ChunkBlockDelta:
		if chunk.BlockIndex == nil {
			return out
		}
		hub := *chunk.BlockIndex
		if entry := e.deferred[hub]; entry != nil {
			if chunk.ArgsDelta == nil {
				return out
			}
			if !e.bufferDeferredArgs(entry, *chunk.ArgsDelta) {
				out = append(out, e.failDeferredTool()...)
				return out
			}
			if e.openBlock == nil && len(e.deferredOrder) > 0 && e.deferredOrder[0] == hub && !entry.stopped {
				e.removeDeferred(hub)
				out = append(out, e.openDeferredTool(entry)...)
			}
			return out
		}
		if e.openBlock == nil || e.openBlock.hub != hub {
			// 未先收到该块的 block_start：无 id/name 可用，不得凭空补块起始事件
			return out
		}
		index := e.openBlock.wire
		emitDelta := func(delta *Value) {
			payload := NewObject().
				Set("type", NewString("content_block_delta")).
				Set("index", NewNumberInt(int64(index))).
				Set("delta", delta)
			out = append(out, e.emit("content_block_delta", payload))
		}
		if chunk.TextDelta != nil {
			emitDelta(NewObject().Set("type", NewString("text_delta")).Set("text", NewString(*chunk.TextDelta)))
		}
		if chunk.ArgsDelta != nil {
			emitDelta(NewObject().
				Set("type", NewString("input_json_delta")).
				Set("partial_json", NewString(*chunk.ArgsDelta)))
		}
		if chunk.ReasoningDelta != nil {
			emitDelta(NewObject().
				Set("type", NewString("thinking_delta")).
				Set("thinking", NewString(*chunk.ReasoningDelta)))
		}
		return out

	case ChunkBlockStop:
		if chunk.BlockIndex == nil {
			return out
		}
		hub := *chunk.BlockIndex
		if entry := e.deferred[hub]; entry != nil {
			entry.stopped = true
			if e.openBlock == nil {
				out = append(out, e.flushStoppedDeferred()...)
			}
			return out
		}
		if e.openBlock == nil || e.openBlock.hub != hub {
			return out
		}
		out = append(out, e.closeOpenBlock(false)...)
		out = append(out, e.flushStoppedDeferred()...)
		return out

	case ChunkDelta:
		if chunk.StopReason != nil {
			e.stopReason = *chunk.StopReason
		}
		if chunk.Usage != nil {
			e.usage = mergeUsage(e.usage, chunk.Usage)
		}
		out = append(out, e.ensureStart()...)
		if chunk.Citations != nil {
			// 引用属于它所在的文本块：块已关就无处安放，不凭空开块。
			if e.openBlock != nil {
				out = append(out, e.emit("content_block_delta", NewObject().
					Set("type", NewString("content_block_delta")).
					Set("index", NewNumberInt(int64(e.openBlock.wire))).
					Set("delta", NewObject().
						Set("type", NewString("citations_delta")).
						Set("citation", chunk.Citations))))
			}
			if chunk.StopReason == nil {
				// 引用帧不是终止帧：不关块、不发 message_delta。
				return out
			}
		}
		out = append(out, e.flushAllDeferred()...)
		out = append(out, e.closeOpenBlock(true)...)
		out = append(out, e.ensureDelta()...)
		return out

	case ChunkEnd:
		out = append(out, e.ensureStart()...)
		out = append(out, e.closeOpenBlock(true)...)
		out = append(out, e.flushAllDeferred()...)
		if chunk.Failed {
			// 上游已失败：发一次 error 事件，不发 message_delta 的 stop_reason，也不发 message_stop。
			// deltaSent 同时置位，免得 Flush 补上这两个正常终止帧。
			out = append(out, e.failureFrame())
			e.failed = true
			e.deltaSent = true
			e.ended = true
			return out
		}
		out = append(out, e.ensureDelta()...)
		out = append(out, e.emit("message_stop", NewObject().Set("type", NewString("message_stop"))))
		e.ended = true
		return out

	default:
		return out
	}
}

func (e *anthropicStreamEncoder) Flush() [][]byte {
	// 从未收到 start：不产出半个流
	if !e.started || e.failed {
		return nil
	}
	var out [][]byte
	out = append(out, e.closeOpenBlock(true)...)
	out = append(out, e.flushAllDeferred()...)
	out = append(out, e.ensureDelta()...)
	if !e.ended {
		e.ended = true
		out = append(out, e.emit("message_stop", NewObject().Set("type", NewString("message_stop"))))
	}
	return out
}

// ---------------------------------------------------------------------------
// 局部工具
// ---------------------------------------------------------------------------

// intOrDefault 取整数字段（非有限数字或缺省时用 fallback）。
func intOrDefault(object *Value, key string, fallback int) int {
	value, ok := numberField(object, key)
	if !ok || value == nil {
		return fallback
	}
	if math.IsNaN(*value) || math.IsInf(*value, 0) {
		return fallback
	}
	return int(*value)
}

func floatPtr(value float64) *float64 { return &value }
