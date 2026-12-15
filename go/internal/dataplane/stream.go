package dataplane

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
)

// 流式写回：逐块读、逐块写、逐块 flush。
//
// 为什么必须逐块 flush：客户端的 SSE 解析器依赖「一帧一到」；若把整条流缓冲到 handler
// 返回（默认行为），TTFT 就退化成总时长，且前端会出现「一次性吐出全部内容」的表象。
//
// 内存纪律（本文件的全部存在理由）：缓冲区是每请求固定的 32 KiB，正文驻留量因此等于
// 在途 chunk，与正文总大小无关。**任何在本函数里累积正文的改动都是回归**——
// 8 MiB 流单流驻留小于 1 MiB 这条不变量（见 forward 的流式测试）也是本层的契约。
const pumpChunkBytes = forward.DefaultPumpChunkBytes

// settleBarrierTimeout 是「等本流终态落库」屏障的上限。
//
// 为什么是有限值：客户端中断计量会刻意继续引流上游（默认上限 60s）以拿真实用量，
// 那是设计上的游离行为；屏障若无限等待，断线风暴会把滚动重启拖满整个排空窗口，
// 而排空窗口之外的等待并不提高终态存活率（关依赖仍在窗口之后）。
// 超过上限的部分交给 settlementTracker：退出序列在关依赖之前会再等一次（有界）。
const settleBarrierTimeout = 5 * time.Second

// pumpStream 把已提交的流交付给客户端。
func (h *Handler) pumpStream(
	writer http.ResponseWriter,
	request *http.Request,
	result *forward.StreamResult,
	state *RequestState,
) {
	stream := result.Stream
	// 响应修复器（流式分支）：同样在协议转换**之前**动字节，且按「完整行」切分——
	// 一句帧可能被上游切在两个 chunk 之间，逐块修会把半个 JSON 当完整载荷补括号。
	fixer := h.newResponseFixStream(request.Context(), state, result.Headers)
	// 响应侧方言回译：上游说的可能是目标线方言，客户端按自己的方言解析。转换在建 spool 之前
	// 建好，因为喂给 spool 的必须是**客户端可见字节**（与 Node 的客户端可见文本同一口径）。
	var converter *convert.StreamPipe
	if state != nil && !hasOpaqueContentEncoding(result.Headers) {
		conversion := newResponseConversion(
			result.Plan, state.Format, state.Model, true, h.options.PlaceholderThinkingSignature)
		if pipe, ok := conversion.newStreamPipe(); ok {
			converter = pipe
		}
	}
	if converter != nil {
		// 流式损失在流结束（含客户端中断）统一追加一次：不按帧写、不存原文；收集器只在本
		// goroutine 内读写，结算协程不碰它。
		defer func() {
			h.recordStreamConversionLoss(request.Context(), state, result.Plan.Conversion, converter)
		}()
	}
	// 惰性适配（forward 的 chatJSONStream）要到首次 Read 才把上游 JSON 头改成 SSE，而本函数
	// 先 WriteHeader：头一旦发出就改不回来。故成功建出转换器时，提交前按需换一份**本地**头
	// （原图不动，适配器仍按上游原值分档），媒体类型参数原样保留。
	deliveredHeaders := result.Headers
	if converter != nil && !hasStreamContentType(deliveredHeaders) {
		cloned := deliveredHeaders.Clone()
		if cloned == nil {
			cloned = http.Header{}
		}
		cloned.Set("Content-Type", sseContentType(deliveredHeaders.Get("Content-Type")))
		deliveredHeaders = cloned
	}
	// 回放 owner：建 spool 必须在**第一字节写回客户端之前**，否则首帧之后的字节会永远
	// 不在缓存里（重放命中时客户端就看到截断的流）。建不成（并发上限/不匹配/开关关）
	// 由 startStream 自己释放 owner 租约，本层不再重试。
	var replayOwner *replaySession
	if state != nil {
		replayOwner = state.replay
	}
	if replayOwner != nil {
		// 交付头与客户端实际收到的一致（否则回放会按上游的 JSON 头判成不可缓存）。
		replayOwner.startStream(request.Context(), result.StatusCode, deliveredHeaders)
	}
	// 不登记、不等，进程一旦在扇出完成前退出（滚动重启正是断线风暴的窗口），
	// 未发出的终态 UPDATE 就随进程消失，账本行永久留在 status_code IS NULL。
	//
	// 异步终态写模式下 stream.Completion() 只等到「已入队」，故再等一次该行的 flush：退出序列
	// 要的是「已落库」，而不是「已交给队列」（barrier 为 nil 时这次等待不存在）。
	rowID, hasRowID := settlementRowID(state)
	var compactDetector *compactionStreamDetector
	var checkpointLease *checkpointStreamOrigin
	var compactReady chan struct{}
	if state != nil && state.PC != nil && (state.compactScope != nil || isCheckpointResponsesPath(state.PC.Path())) {
		compactDetector = newCompactionStreamDetector()
		compactReady = make(chan struct{})
		if isCheckpointResponsesPath(state.PC.Path()) {
			checkpointLease = h.newCheckpointStreamOrigin(state, result)
		}
	}
	pending := h.settlements.begin(func() {
		outcome := stream.Completion()
		if compactDetector != nil {
			<-compactReady
			h.recordCompactStreamOutcome(
				state, result, outcome, compactDetector.hasCheckpoint(), compactDetector.isIndeterminate(),
			)
			h.recordCheckpointOriginStream(state, outcome, compactDetector, checkpointLease)
		}
		h.awaitSettlementFlush(request, rowID, hasRowID)
	})
	defer func() {
		if err := stream.Close(); err != nil {
			h.logger.Debug("dataplane.stream_close_failed", map[string]any{"error": err.Error()})
		}
		if !pending.await(settleBarrierTimeout) {
			// 超时不是失败：终态仍归 settlementTracker 管，退出序列会在关依赖前再等一次。
			h.logger.Warn("dataplane.settle_barrier_timeout", map[string]any{
				"path":    request.URL.Path,
				"timeout": settleBarrierTimeout.Milliseconds(),
			})
		}
	}()
	if compactDetector != nil {
		defer func() {
			compactDetector.finish()
			close(compactReady)
		}()
	}

	copyUpstreamHeaders(writer.Header(), deliveredHeaders)
	// 流式响应长度未知：必须抹掉上游可能带来的长度（门控前缀会改变实际字节数）。
	writer.Header().Del("Content-Length")

	status := result.StatusCode
	if status == 0 {
		status = http.StatusOK
	}
	// response.after 的两项事实（交付头与状态码）在写头之前采：写完就取不到 writer 上的头了。
	// 上游原始头（response.before）由 forward 在收到响应头时已记下，这里不覆盖它。
	h.recordDeliveredHeaders(state, writer.Header())
	h.recordStatus(state, status)
	writer.WriteHeader(status)

	flusher, canFlush := writer.(http.Flusher)
	if !canFlush {
		// 不 flush 的包装层会把流退化成「等全部读完才发」：如实记一条 warn，便于排障。
		h.logger.Warn("dataplane.stream_not_flushable", map[string]any{"path": request.URL.Path})
	} else {
		// 先 flush 一次响应头：客户端据此立刻拿到 200 与空正文，TTFB 不再被首帧拖住。
		flusher.Flush()
	}

	// emit 把一段客户端可见字节写回并喂 spool；返回 false 表示客户端已断。
	emit := func(payload []byte) bool {
		if len(payload) == 0 {
			return true
		}
		if compactDetector != nil {
			if checkpointLease != nil {
				if digests, ok := compactDetector.pushBeforeDelivery(payload); ok {
					checkpointLease.publish(digests)
				}
			} else {
				compactDetector.push(payload)
			}
		}
		if _, writeErr := writer.Write(payload); writeErr != nil {
			// 写失败即客户端已断：交给流的引流预算决定「继续计量」还是「立刻取消上游」。
			checkpointLease.discard()
			stream.ClientCancel(writeErr)
			h.logger.Debug("dataplane.stream_write_failed", map[string]any{"error": writeErr.Error()})
			return false
		}
		if canFlush {
			flusher.Flush()
		}
		// 喂给 spool 的是「已写给客户端的字节」，与 Node 的客户端可见文本同一口径：
		// 门控前缀、转换与修正器都已包含在该字节流里。
		if replayOwner != nil {
			replayOwner.observe(payload)
		}
		// 会话详情的有界捕获（头尾窗口）旁路累加同一批「客户端可见字节」：与 Node 的
		// storeSessionResponseBodySet 同一口径。它**不缓冲整流**——只搬运进有界窗口，
		// 8 MiB 流下驻留恒 ≤ 192 KiB（见 session/capture.go 的不变量与驻留测试）。
		if state != nil && state.responseCapture != nil {
			state.responseCapture.Write(payload)
		}
		return true
	}

	buffer := make([]byte, pumpChunkBytes)
	for {
		count, err := stream.Read(buffer)
		if count > 0 {
			payload := buffer[:count]
			if fixer != nil {
				// 修复器按行边界吐出：本块未构成完整行时返回空，此时不往下走（不缓冲正文）。
				payload = fixer.Write(payload)
			}
			if converter != nil {
				// 逐帧回译：本块尚未构成完整帧时产出为空，不缓冲正文。
				payload = converter.Push(payload)
			}
			if !emit(payload) {
				return
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				// 上游正常结束：先吐净修复器的残留字节（未以换行结尾的最后一行），
				// 再让转换器吐净残留帧并补发客户端线的终止事件。
				if fixer != nil {
					if tail := fixer.Flush(); len(tail) > 0 {
						if converter != nil {
							tail = converter.Push(tail)
						}
						if !emit(tail) {
							return
						}
					}
					h.recordResponseFixAudit(request.Context(), state, fixer.Audit())
				}
				if converter != nil {
					if tail := converter.Flush(); !emit(tail) {
						return
					}
				}
			}
			if !errors.Is(err, io.EOF) {
				// 非 EOF 的读错误由流终态归因与结算，本层只留痕。截断的流不补终止事件：
				// 伪造一个 message_stop 会让客户端把半截内容当成完整回答。
				h.logger.Debug("dataplane.stream_read_failed", map[string]any{"error": err.Error()})
			}
			return
		}
		if request.Context().Err() != nil {
			checkpointLease.discard()
			stream.ClientCancel(request.Context().Err())
			return
		}
	}
}

// recordStreamConversionLoss 把本流的响应侧转换损失追加一次（零损失不追加）。
//
// 脱开请求上下文取消与写入上界由 recordResponseConversionLoss 统一给：客户端中断恰是
// 流式损失最常发生的场景，而那一次 UPDATE 必须照写、且不得无限占住泵的收尾路径。
func (h *Handler) recordStreamConversionLoss(
	ctx context.Context,
	state *RequestState,
	plan *convert.ConversionPlan,
	pipe *convert.StreamPipe,
) {
	if pipe == nil {
		return
	}
	loss := pipe.Loss()
	if loss == nil {
		return
	}
	h.recordResponseConversionLoss(ctx, state, plan, loss)
}

// hasStreamContentType 判定交付头是否已是流形态：SSE 与 NDJSON 都不再改写。
func hasStreamContentType(headers http.Header) bool {
	if headers == nil {
		return false
	}
	contentType := strings.ToLower(headers.Get("Content-Type"))
	return strings.Contains(contentType, "text/event-stream") ||
		strings.Contains(contentType, "application/x-ndjson")
}

// sseContentType 只换媒体类型，保留原 Content-Type 的参数（如 charset）。
func sseContentType(current string) string {
	if idx := strings.IndexByte(current, ';'); idx >= 0 {
		return "text/event-stream" + current[idx:]
	}
	return "text/event-stream"
}

// settlementRowID 给出本次请求的日志行标识（异步终态写的等待键）。
//
// 没有行（守卫链未开行）或没有请求状态时返回 false：那种情况下等待面上没有可等的东西。
func settlementRowID(state *RequestState) (int64, bool) {
	if state == nil || state.PC == nil {
		return 0, false
	}
	return state.PC.MessageRequestID()
}

// awaitSettlementFlush 等这一行的终态真正落库（仅异步终态写模式：barrier 为 nil 时是 no-op）。
func (h *Handler) awaitSettlementFlush(request *http.Request, id int64, ok bool) {
	if !ok || h.options.SettlementBarrier == nil {
		return
	}
	// 请求上下文此时可能已被客户端断开：这一笔写入仍需完成，故脱开取消但保留取值。
	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), settleBarrierTimeout)
	defer cancel()
	if err := h.options.SettlementBarrier.AwaitSettlement(ctx, id); err != nil {
		// 两种情形分开报：超时说明终态仍在队列里，退出序列会再等一次；写入失败说明这一笔
		// **没有**落库，它只能由 patrol 按年龄兜底（成本无从补回）。
		h.logger.Warn("dataplane.settle_flush_incomplete", map[string]any{
			"messageRequestId": id,
			"timeout":          settleBarrierTimeout.Milliseconds(),
			"timedOut":         errors.Is(err, context.DeadlineExceeded),
			"error":            err.Error(),
		})
	}
}

// settlementTracker 统计「已交付客户端、但终态尚未落库」的流数。
//
// 与 egress 在途计数的分工：在途计数跟请求走（handler 返回即归零），本计数跟结算走
// （可能比请求活得久）。两者必须都归零，退出序列才能关依赖——关连接池会把尚未发出的
// 终态 UPDATE 一并带走。
type settlementTracker struct {
	mu    sync.Mutex
	cond  *sync.Cond
	count int64
}

func newSettlementTracker() *settlementTracker {
	tracker := &settlementTracker{}
	tracker.cond = sync.NewCond(&tracker.mu)
	return tracker
}

// begin 登记一次待落库终态；await 返回（该流的终态已落库）时递减。
func (t *settlementTracker) begin(await func()) *pendingSettlement {
	pending := &pendingSettlement{tracker: t, done: make(chan struct{})}
	t.mu.Lock()
	t.count++
	t.mu.Unlock()
	go func() {
		await()
		pending.finish()
	}()
	return pending
}

// pending 返回尚未落库的终态数，供退出序列如实上报。
func (t *settlementTracker) pending() int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.count
}

// waitEmpty 等到没有待落库终态；ctx 先结束返回 false，调用方必须如实上报未完成数。
//
// 用一个 goroutine 把 ctx 结束转成 Broadcast：Cond 无法被 ctx 唤醒
// （与 egress 的排空等待同形）。
func (t *settlementTracker) waitEmpty(ctx context.Context) bool {
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			t.mu.Lock()
			t.cond.Broadcast()
			t.mu.Unlock()
		case <-stop:
		}
	}()

	t.mu.Lock()
	defer t.mu.Unlock()
	for t.count > 0 {
		if ctx.Err() != nil {
			return false
		}
		t.cond.Wait()
	}
	return ctx.Err() == nil
}

// pendingSettlement 是一次尚未落库的流终态。
type pendingSettlement struct {
	tracker *settlementTracker
	done    chan struct{}
	once    sync.Once
}

// await 等终态落库；超时返回 false（屏障只影响 goroutine 生命周期，不阻塞客户端）。
func (p *pendingSettlement) await(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.done:
		return true
	case <-timer.C:
		return false
	}
}

func (p *pendingSettlement) finish() {
	p.once.Do(func() {
		close(p.done)
		p.tracker.mu.Lock()
		defer p.tracker.mu.Unlock()
		if p.tracker.count > 0 {
			p.tracker.count--
		}
		if p.tracker.count == 0 {
			p.tracker.cond.Broadcast()
		}
	})
}
