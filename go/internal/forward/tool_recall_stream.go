package forward

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"hash"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
)

// 本文件读取 Chat 上游回复（非流式与 SSE 流式）并只在完整成功后记住可回放的字段。
// 流式只在行缓冲里解析每一条 data 事件，不缓存整段正文；非流式有独立的体积上限。
type toolRecallHedgeKey struct{}

type toolRecallHedgeInfo struct {
	mu      sync.Mutex
	race    *hedgeRace
	attempt *hedgeAttempt
	pending *toolRecallPending
}

type toolRecallPending struct {
	scope  string
	fields []toolRecallField
	calls  []toolRecallCall
}

func bindToolRecallHedge(ctx context.Context, pc *pctx.Context, race *hedgeRace, attempt *hedgeAttempt) context.Context {
	bound := bindToolRecall(ctx, pc)
	if _, ok := toolRecallRequestFrom(bound); !ok {
		return bound
	}
	return context.WithValue(bound, toolRecallHedgeKey{}, &toolRecallHedgeInfo{race: race, attempt: attempt})
}

func toolRecallHedgeOutcomeFor(info *toolRecallHedgeInfo) (known bool, winner bool) {
	if info == nil || info.race == nil || info.attempt == nil {
		return false, false
	}
	race := info.race
	attempt := info.attempt
	race.mu.Lock()
	defer race.mu.Unlock()
	for _, outcome := range race.outcomes {
		if outcome.ProviderID != attempt.provider.ID || outcome.Attempt != attempt.seq {
			continue
		}
		switch outcome.Reason {
		case ReasonHedgeLaunched, ReasonResponsesWSAttempted, ReasonResponsesWSFallback:
			continue
		}
		return true, outcome.Reason == ReasonHedgeWinner || outcome.Reason == ReasonRequestSuccess
	}
	return false, false
}

func toolRecallResolvePending(info *toolRecallHedgeInfo) bool {
	if info == nil {
		return true
	}
	info.mu.Lock()
	pending := info.pending
	info.mu.Unlock()
	if pending == nil {
		return true
	}
	known, winner := toolRecallHedgeOutcomeFor(info)
	if !known {
		return false
	}
	info.mu.Lock()
	if info.pending != pending {
		info.mu.Unlock()
		return true
	}
	info.pending = nil
	info.mu.Unlock()
	if winner {
		toolRecallDefault.remember(pending.scope, pending.fields, pending.calls)
	} else {
		toolRecallDefault.noteDiscarded("hedge_loser")
	}
	return true
}

func (t *toolRecallTap) queueOrRemember(fields []toolRecallField, calls []toolRecallCall) {
	if t.ctx == nil {
		toolRecallDefault.remember(t.scope, fields, calls)
		return
	}
	if t.ctx.Err() != nil {
		toolRecallDefault.noteDiscarded("canceled")
		return
	}
	info, isHedge := t.ctx.Value(toolRecallHedgeKey{}).(*toolRecallHedgeInfo)
	if !isHedge || info == nil {
		toolRecallDefault.remember(t.scope, fields, calls)
		return
	}
	pending := &toolRecallPending{scope: t.scope, fields: fields, calls: calls}
	info.mu.Lock()
	info.pending = pending
	info.mu.Unlock()
	if toolRecallResolvePending(info) {
		return
	}
	// 竞速的非流式/小正文可能在裁决前就读到 EOF：等正文关闭或 attempt ctx 收尾后按最终留痕决定。
	context.AfterFunc(t.ctx, func() {
		if toolRecallResolvePending(info) {
			return
		}
		info.mu.Lock()
		if info.pending == pending {
			info.pending = nil
		}
		info.mu.Unlock()
		toolRecallDefault.noteDiscarded("hedge_unresolved")
	})
}

func wrapToolRecallResponseBody(
	ctx context.Context,
	plan *Plan,
	outcome *AttemptOutcome,
	header http.Header,
	body io.ReadCloser,
	maxWholeBytes int64,
) io.ReadCloser {
	if body == nil {
		return nil
	}
	req, ok := toolRecallRequestFrom(ctx)
	if !ok {
		return body
	}
	scope, ok := toolRecallScopeFor(plan, outcome, req)
	if !ok {
		return body
	}
	if header != nil {
		if encoding := header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
			return body
		}
	}
	wholeLimit := toolRecallMaxCaptureBytes
	if maxWholeBytes > 0 && maxWholeBytes < int64(wholeLimit) {
		wholeLimit = int(maxWholeBytes)
	}
	return &toolRecallTap{ReadCloser: body, scope: scope, ctx: ctx, wholeLimit: wholeLimit}
}

type toolRecallStreamCall struct {
	id      string
	name    string
	args    hash.Hash
	argsLen int
}

type toolRecallDelta struct {
	ReasoningContent *string `json:"reasoning_content"`
	Reasoning        *string `json:"reasoning"`
	ToolCalls        []struct {
		Index    *int   `json:"index"`
		ID       string `json:"id"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

type toolRecallTap struct {
	io.ReadCloser
	scope      string
	ctx        context.Context
	wholeLimit int

	mu       sync.Mutex
	finished bool
	closed   bool
	over     bool
	sse      bool
	line     []byte
	whole    []byte

	rc    strings.Builder
	r     strings.Builder
	calls []toolRecallStreamCall
	byIdx map[int]int

	finishSeen bool
	doneSeen   bool
	errorSeen  bool
}

func (t *toolRecallTap) Read(buffer []byte) (int, error) {
	n, err := t.ReadCloser.Read(buffer)
	t.mu.Lock()
	if n > 0 && !t.closed && !t.finished && !t.over {
		t.feed(buffer[:n])
	}
	if err != nil {
		if err == io.EOF {
			t.finishLocked()
		} else {
			t.finished = true
			t.closed = true
			t.over = true
			toolRecallDefault.noteDiscarded("read_error")
		}
	}
	t.mu.Unlock()
	return n, err
}

func (t *toolRecallTap) Close() error {
	t.mu.Lock()
	if !t.finished {
		t.finished = true
		t.closed = true
		t.over = true
		toolRecallDefault.noteDiscarded("closed_early")
	}
	t.mu.Unlock()
	if t.ctx != nil {
		if info, ok := t.ctx.Value(toolRecallHedgeKey{}).(*toolRecallHedgeInfo); ok && info != nil {
			toolRecallResolvePending(info)
		}
	}
	return t.ReadCloser.Close()
}

func (t *toolRecallTap) feed(chunk []byte) {
	for len(chunk) > 0 && !t.over {
		newline := bytes.IndexByte(chunk, '\n')
		part := chunk
		consumed := len(chunk)
		if newline >= 0 {
			part = chunk[:newline+1]
			consumed = newline + 1
		}
		if !t.sse {
			if len(t.whole)+len(part) > t.wholeLimit {
				t.over = true
				t.whole, t.line = nil, nil
				return
			}
			t.whole = append(t.whole, part...)
		}
		if len(t.line)+len(part) > toolRecallMaxLineBytes {
			t.over = true
			t.whole, t.line = nil, nil
			return
		}
		t.line = append(t.line, part...)
		if newline >= 0 {
			t.processLine(t.line[:len(t.line)-1])
			t.line = t.line[:0]
		}
		chunk = chunk[consumed:]
	}
}

func (t *toolRecallTap) processLine(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || !bytes.HasPrefix(trimmed, []byte("data:")) {
		return
	}
	if !t.sse {
		t.sse = true
		t.whole = nil
	}
	data := bytes.TrimSpace(trimmed[len("data:"):])
	if len(data) == 0 {
		return
	}
	if bytes.Equal(data, []byte("[DONE]")) {
		t.doneSeen = true
		return
	}
	if !json.Valid(data) {
		return
	}
	t.consumeStreamChunk(data)
}

func (t *toolRecallTap) consumeStreamChunk(data []byte) {
	var chunk struct {
		Choices []struct {
			Index        int             `json:"index"`
			Delta        toolRecallDelta `json:"delta"`
			FinishReason *string         `json:"finish_reason"`
		} `json:"choices"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &chunk) != nil {
		return
	}
	if jsonErrorPresent(chunk.Error) {
		t.errorSeen = true
		return
	}
	for _, choice := range chunk.Choices {
		if choice.Index != 0 {
			continue
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			t.finishSeen = true
		}
		t.consumeDelta(choice.Delta)
	}
}

func (t *toolRecallTap) parseWholeLocked() {
	if t.over || len(t.whole) == 0 {
		return
	}
	var response struct {
		Choices []struct {
			Index        int             `json:"index"`
			Message      toolRecallDelta `json:"message"`
			FinishReason *string         `json:"finish_reason"`
		} `json:"choices"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(t.whole, &response) != nil {
		return
	}
	if jsonErrorPresent(response.Error) {
		t.errorSeen = true
		return
	}
	for _, choice := range response.Choices {
		if choice.Index != 0 {
			continue
		}
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			t.finishSeen = true
		}
		t.consumeDelta(choice.Message)
	}
}

func (t *toolRecallTap) consumeDelta(delta toolRecallDelta) {
	if delta.ReasoningContent != nil {
		t.appendReasoning(&t.rc, *delta.ReasoningContent)
	}
	if delta.Reasoning != nil {
		t.appendReasoning(&t.r, *delta.Reasoning)
	}
	if t.over {
		return
	}
	for i, call := range delta.ToolCalls {
		at := i
		if call.Index != nil {
			at = *call.Index
		}
		if at < 0 || at >= toolRecallMaxEntryCalls {
			t.over = true
			return
		}
		if t.byIdx == nil {
			t.byIdx = map[int]int{}
		}
		slot, ok := t.byIdx[at]
		if !ok {
			slot = len(t.calls)
			if slot >= toolRecallMaxEntryCalls {
				t.over = true
				return
			}
			t.byIdx[at] = slot
			t.calls = append(t.calls, toolRecallStreamCall{args: sha256.New()})
		}
		entry := &t.calls[slot]
		if call.ID != "" && entry.id == "" {
			if len(call.ID) > toolRecallMaxCallIDLength {
				t.over = true
				return
			}
			entry.id = call.ID
		}
		if call.Function.Name != "" && entry.name == "" {
			if len(call.Function.Name) > toolRecallMaxCallNameBytes {
				t.over = true
				return
			}
			entry.name = call.Function.Name
		}
		if call.Function.Arguments != "" {
			entry.argsLen += len(call.Function.Arguments)
			if entry.argsLen > toolRecallMaxEntryBytes {
				t.over = true
				return
			}
			_, _ = entry.args.Write([]byte(call.Function.Arguments))
		}
	}
}

func (t *toolRecallTap) appendReasoning(builder *strings.Builder, text string) {
	if text == "" || t.over {
		return
	}
	if t.rc.Len()+t.r.Len()+len(text) > toolRecallMaxEntryBytes {
		t.over = true
		t.rc.Reset()
		t.r.Reset()
		return
	}
	builder.WriteString(text)
}

func (t *toolRecallTap) finishLocked() {
	if t.finished {
		return
	}
	t.finished = true
	if t.closed || t.over {
		toolRecallDefault.noteDiscarded("incomplete")
		return
	}
	if !t.sse {
		t.parseWholeLocked()
	}
	if t.over {
		toolRecallDefault.noteDiscarded("oversized")
		return
	}
	complete := t.finishSeen || (t.sse && t.doneSeen)
	if t.errorSeen || !complete {
		toolRecallDefault.noteDiscarded("incomplete")
		return
	}
	fields := make([]toolRecallField, 0, 2)
	if t.rc.Len() > 0 {
		fields = append(fields, toolRecallField{name: "reasoning_content", value: t.rc.String()})
	}
	if t.r.Len() > 0 {
		fields = append(fields, toolRecallField{name: "reasoning", value: t.r.String()})
	}
	if len(fields) == 0 || len(t.calls) == 0 {
		return
	}
	indices := make([]int, 0, len(t.byIdx))
	for index := range t.byIdx {
		indices = append(indices, index)
	}
	sort.Ints(indices)
	calls := make([]toolRecallCall, 0, len(indices))
	seen := map[[32]byte]bool{}
	for _, index := range indices {
		call := t.calls[t.byIdx[index]]
		if call.id == "" || call.name == "" {
			return
		}
		var argsHash [32]byte
		if call.argsLen == 0 {
			argsHash = sha256.Sum256([]byte("{}"))
		} else {
			copy(argsHash[:], call.args.Sum(nil))
		}
		hashed := toolRecallCall{
			idHash:   sha256.Sum256([]byte(call.id)),
			nameHash: sha256.Sum256([]byte(call.name)),
			argsHash: argsHash,
		}
		if seen[hashed.idHash] {
			return
		}
		seen[hashed.idHash] = true
		calls = append(calls, hashed)
	}
	t.queueOrRemember(fields, calls)
}

func jsonErrorPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}
