package convert

// emitDeltaChunk 是本线交付载荷的唯一出口（正文 / 工具参数 / 推理三条都经此）。
//
// 消息级回放对账就落在这个出口：reconcile 之外，handleDone / closeBlock / flushSeed /
// releaseSuspended 的兜底也会走到这里，块级记账无从比对，故由出口统一守卫。
func (d *responsesStreamDecoder) emitDeltaChunk(out *[]Chunk, decoded *responsesDecodedBlock, delta string) {
	if decoded.kind == responsesKindText && messageReplay(d.messageText.String(), d.messageTextParts, delta) {
		return
	}
	if decoded.kind == responsesKindToolCall {
		if decoded.customTool {
			d.emitCustomToolInput(out, decoded, delta)
			return
		}
		d.appendArgsDelta(out, decoded, delta)
		return
	}
	decoded.emitted.WriteString(delta)
	chunk := Chunk{Kind: ChunkBlockDelta, BlockIndex: intPtr(decoded.blockIndex)}
	switch decoded.kind {
	case responsesKindText:
		chunk.TextDelta = stringPtr(delta)
		d.messageText.WriteString(delta)
		d.messageTextParts++
	default:
		chunk.ReasoningDelta = stringPtr(delta)
	}
	*out = append(*out, chunk)
}

// appendArgsDelta 原样追加一段已编码的工具参数 JSON 增量。
func (d *responsesStreamDecoder) appendArgsDelta(out *[]Chunk, decoded *responsesDecodedBlock, encoded string) {
	if encoded == "" {
		return
	}
	decoded.emitted.WriteString(encoded)
	*out = append(*out, Chunk{
		Kind:       ChunkBlockDelta,
		BlockIndex: intPtr(decoded.blockIndex),
		ArgsDelta:  stringPtr(encoded),
	})
}

// emitCustomToolInput 把自由文本 input 片段按 {"input":"..."} 增量编码：
// 首次交付发前缀，逐片做与 MarshalCompact 相同的 JSON 字符串转义，收尾只闭合一次。
func (d *responsesStreamDecoder) emitCustomToolInput(out *[]Chunk, decoded *responsesDecodedBlock, raw string) {
	if !decoded.customOpened {
		decoded.customOpened = true
		d.appendArgsDelta(out, decoded, `{"input":"`)
	}
	if raw == "" {
		return
	}
	escaped := appendJSONString(nil, raw)
	d.appendArgsDelta(out, decoded, string(escaped[1:len(escaped)-1]))
}

func (d *responsesStreamDecoder) closeCustomToolInput(out *[]Chunk, decoded *responsesDecodedBlock) {
	if decoded.customClosed {
		return
	}
	if !decoded.customOpened {
		decoded.customOpened = true
		decoded.customClosed = true
		d.appendArgsDelta(out, decoded, `{"input":""}`)
		return
	}
	decoded.customClosed = true
	d.appendArgsDelta(out, decoded, `"}`)
}

// customToolCallArgs 把 custom_tool_call 的 `input` 字符串包成 {"input":...}，与请求侧
// appendResponsesCustomToolCall 同口径：目标线的工具参数是 JSON，裸文本会被客户端当成畸形参数。
func customToolCallArgs(input string) string {
	return NewObject().Set("input", NewString(input)).MarshalCompact()
}
