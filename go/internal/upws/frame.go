package upws

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"
)

// SSE 合成用的分隔符。既有 SSE 管线认 `data: <json>\n\n`，与 HTTP 路径逐字同形，
// 故下游（门控、协议转换、结算）无需知道这些字节来自 WS 而非 TCP 上的 HTTP 响应体。
const (
	ssePrefix = "data: "
	sseSuffix = "\n\n"
)

// responseCreateType 是首帧的类型值（上游要求客户端首帧为 response.create）。
const responseCreateType = "response.create"

// responseCreatePrefix 是首帧的类型前缀（`{"type":"response.create",`）。
const responseCreatePrefix = `{"type":"response.create",`

// createFrame 把 Responses create body 包成上游 WS 要求的首帧。
//
// 实现选择：**字节拼接**而不是「解码成 map 再编码」，理由有两条：
//  1. 不额外复制/重排请求正文——正文可能很大（长会话），而走上游 WS 的全部意义就是省延迟；
//  2. 拼接结果必须仍是合法的 Responses create body，即**第一个键只能是 type**。
//
// 因此只有「正文不是对象」与「正文第一个键已是 type」这两种边界走解码-回填-编码兜底，
// 正常路径零解码。
func createFrame(body []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return []byte(`{"type":"` + responseCreateType + `"}`), nil
	}
	if trimmed[0] != '{' {
		return nil, fmt.Errorf("upws: 首个 WS 帧的正文不是 JSON 对象（首字节 %q）", trimmed[0])
	}
	if len(trimmed) <= 2 {
		return []byte(`{"type":"` + responseCreateType + `"}`), nil
	}
	if bytes.HasPrefix(trimmed[1:], []byte(`"type"`)) {
		// 正文自己声明了 type：其余键一个都不能丢，只能解码回填（顺序变化对 JSON 无语义影响）。
		var object map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &object); err != nil {
			return nil, fmt.Errorf("upws: 首个 WS 帧的正文不是合法 JSON 对象: %w", err)
		}
		object["type"] = json.RawMessage(`"` + responseCreateType + `"`)
		encoded, err := json.Marshal(object)
		if err != nil {
			return nil, fmt.Errorf("upws: 首个 WS 帧编码失败: %w", err)
		}
		return encoded, nil
	}
	frame := make([]byte, 0, len(responseCreatePrefix)+len(trimmed))
	frame = append(frame, responseCreatePrefix...)
	frame = append(frame, trimmed[1:]...)
	return frame, nil
}

// frameEventType 返回事件帧的 type（解析失败或缺失返回空串）。
func frameEventType(frame []byte) string {
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(frame, &envelope); err != nil {
		return ""
	}
	return envelope.Type
}

// terminalEventType 返回终态事件类型（非终态或解析失败返回空串）。
func terminalEventType(frame []byte) string {
	return terminalEventTypeFromName(frameEventType(frame))
}

// terminalEventTypeFromName 识别终态事件名；response.done 是兼容结束别名，
// 但只有 response.completed 能进入干净连接复用。
func terminalEventTypeFromName(eventType string) string {
	switch eventType {
	case "response.completed", "response.failed", "response.incomplete", "response.done":
		return eventType
	default:
		return ""
	}
}

// isErrorEventType 识别出错事件别名；这些事件即使后随 completed 也不能视为干净会话。
func isErrorEventType(eventType string) bool {
	switch eventType {
	case "error", "response.error", "response.failed":
		return true
	default:
		return false
	}
}

// isTerminalEvent 判定一帧事件是否收口。终态集合与客户端侧 ws/turn.go 的分类同集：
// `response.completed` / `response.done` / `response.failed` / `response.incomplete`。
//
// 解析失败返回 false：非 JSON 的帧照旧透传（管线自行处理），不在这里猜它的语义。
func isTerminalEvent(frame []byte) bool {
	return terminalEventType(frame) != ""
}

// frameReader 把上游 WS 的文本帧拉平成 SSE 字节流，是 `*dial.Response.Body` 的实现。
//
// 调用方（门控/流式泵）按字节读，本类型按帧读，中间只多一份「单帧的 SSE 形态」缓冲，
// 不复制整条响应。
type frameReader struct {
	sock *wsSocket
	// alive 是本轮静默探活节奏；活动读在途时按它发 Ping/Pong，不改动硬时限。
	alive wsAliveBounds
	// ctx 是请求上下文：它被取消时必须中断在读的帧上（客户端断开 → 中断上游）。
	ctx context.Context
	// stop 撤销「ctx 取消 → 关闭连接」的回调（clean Close 归还会话槽前调用）。
	stop func() bool
	// slot / key 仅当入口连接绑定了会话槽时非空：干净消费完 response.completed 后
	// 连接归还该槽，供同一入口连接的下一轮复用。
	slot *sessionSlot
	key  string
	// native 记录本轮真实全量出站信息，用于干净终态后生成连接局部历史快照。
	native *nativeBase
	// nativeFullOnly 为真表示该上游连接已明确拒绝 previous_response_id 参数，
	// 连接余下生命周期内只发全量。
	nativeFullOnly  bool
	completedID     string
	completedOutput json.RawMessage
	// lease 仅 HTTP 会话池包装的响应体非空：读尽干净终态时提前归还连接与独占租约。
	lease *HTTPSessionLease

	// headersTimeout 是「发出首帧到首事件」的上限（FETCH_HEADERS_TIMEOUT 语义），prime 用一次。
	headersTimeout time.Duration
	// bodyIdleTimeout 是相邻帧之间的最长间隔（FETCH_BODY_TIMEOUT 语义）。
	bodyIdleTimeout time.Duration

	mu      sync.Mutex
	pending []byte
	// primed 为真表示首事件已读到（headersTimeout 的额度已用掉）。
	primed bool
	// done 为真表示终态事件已产出，后续读取返回 EOF。
	done bool
	// terminal 记录终态事件类型（只有 response.completed 允许连接复用）。
	terminal string
	// errorSeen 记录本轮是否出现过错误事件：即使随后收到 completed 也不保存增量历史，下一轮走 full。
	errorSeen bool
	// eofRead 表示调用方已在终态后读到 EOF（确认正文消费干净）。
	eofRead bool
	// readFailed 表示读侧出现过错误或请求上下文已取消。
	readFailed bool
	// returned 表示连接与独占租约已在本轮读尽干净终态时提前归还。
	returned bool
	// closed 记录响应体是否已关闭（Close 幂等）。
	closed bool

	closeOnce  sync.Once
	closeErr   error
	disarmOnce sync.Once
	disarmOK   bool
}

func (r *frameReader) setStop(stop func() bool) {
	r.mu.Lock()
	r.stop = stop
	r.mu.Unlock()
}

func (r *frameReader) bindLease(lease *HTTPSessionLease) {
	r.mu.Lock()
	if r.lease == nil {
		r.lease = lease
	}
	r.mu.Unlock()
}

func (r *frameReader) disarmLocked() bool {
	r.disarmOnce.Do(func() {
		stop := r.stop
		if stop == nil {
			r.disarmOK = true
			return
		}
		r.disarmOK = stop()
	})
	return r.disarmOK
}

func (r *frameReader) disarm() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.disarmLocked()
}

func (r *frameReader) closeNow() error {
	r.disarm()
	r.closeOnce.Do(func() {
		r.closeErr = r.sock.closeNow()
	})
	return r.closeErr
}

func (r *frameReader) fail() {
	r.mu.Lock()
	r.readFailed = true
	r.mu.Unlock()
	_ = r.closeNow()
}

func (r *frameReader) markNativeFullOnly() {
	r.mu.Lock()
	r.nativeFullOnly = true
	r.mu.Unlock()
}

func (r *frameReader) Read(p []byte) (int, error) {
	for {
		r.mu.Lock()
		if len(r.pending) > 0 {
			n := copy(p, r.pending)
			r.pending = r.pending[n:]
			if len(r.pending) == 0 && r.done {
				r.eofRead = true
				r.returnLeaseIfCleanLocked()
			}
			r.mu.Unlock()
			return n, nil
		}
		if r.returned {
			r.mu.Unlock()
			return 0, io.EOF
		}
		if r.closed {
			r.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		if r.done {
			r.eofRead = true
			r.mu.Unlock()
			return 0, io.EOF
		}
		timeout := r.bodyIdleTimeout
		if !r.primed {
			timeout = r.headersTimeout
		}
		r.mu.Unlock()

		frame, err := r.readFrame(timeout)
		if err != nil {
			r.fail()
			return 0, err
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		r.primed = true
		r.appendFrameLocked(frame)
		r.mu.Unlock()
	}
}

// returnLeaseIfCleanLocked 在 HTTP 池租约包装的响应体读尽干净终态时，于最后一段
// bytes 交给下游前撤销本轮取消清理，并归还连接与会话槽独占；失败或非干净终态留给 Close。
// 调用方须持有 r.mu。
func (r *frameReader) returnLeaseIfCleanLocked() {
	if r.lease == nil || r.slot == nil || r.returned || r.closed || r.readFailed ||
		r.terminal != "response.completed" || r.errorSeen {
		return
	}
	if !r.disarmLocked() {
		return
	}
	r.returned = true
	var history *nativeSnapshot
	if !r.nativeFullOnly && r.native != nil && r.completedID != "" {
		history = newNativeSnapshot(r.native, r.completedID, r.completedOutput)
	}
	if r.sock.markIdle() {
		r.slot.put(r.key, r.sock, history, r.nativeFullOnly)
	} else {
		_ = r.sock.closeNow()
	}
	r.lease.Release()
}

// appendFrameLocked 追加一帧 SSE 并更新终态与完成响应事实；调用方须持有 r.mu。
func (r *frameReader) appendFrameLocked(frame []byte) {
	r.pending = appendSSEFrame(r.pending[:0], frame)
	eventType := frameEventType(frame)
	if isErrorEventType(eventType) {
		r.errorSeen = true
	}
	kind := terminalEventTypeFromName(eventType)
	if kind == "" {
		return
	}
	r.done = true
	r.terminal = kind
	if kind == "response.completed" {
		if id, output, ok := parseCompletedEvent(frame); ok {
			r.completedID = id
			r.completedOutput = output
		}
	}
}

// prime 读首事件并暂存，返回原始首帧供调用方识别可重发的明确 miss。
// 它的存在是为了把「握手成功但首事件前就断」变成**建连阶段的失败**：
// 否则这个失败要等客户端已收到字节、门控提交之后才暴露，那时已无法回落到 HTTP。
func (r *frameReader) prime() ([]byte, error) {
	r.mu.Lock()
	if r.primed || r.done || r.closed {
		r.mu.Unlock()
		return nil, nil
	}
	r.mu.Unlock()
	frame, err := r.readFrame(r.headersTimeout)
	if err != nil {
		r.fail()
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, io.ErrClosedPipe
	}
	r.primed = true
	r.appendFrameLocked(frame)
	return frame, nil
}

// resetBeforeFirstEvent 丢弃尚未向下游交付的首帧，供刚发 delta 遇明确 miss 后重发全量。
func (r *frameReader) resetBeforeFirstEvent() {
	r.mu.Lock()
	r.pending = nil
	r.primed = false
	r.done = false
	r.terminal = ""
	r.errorSeen = false
	r.completedID = ""
	r.completedOutput = nil
	r.mu.Unlock()
}

func (r *frameReader) readFrame(timeout time.Duration) ([]byte, error) {
	read := r.sock.ensureRead()
	if read == nil {
		return nil, io.ErrClosedPipe
	}
	var timeoutTimer *time.Timer
	var timeoutC <-chan time.Time
	if timeout > 0 {
		timeoutTimer = time.NewTimer(timeout)
		timeoutC = timeoutTimer.C
		defer timeoutTimer.Stop()
	}
	quiet := r.alive.quiet
	pong := r.alive.pong
	canPing := quiet > 0 && pong > 0 && (timeout <= 0 || timeout > quiet)
	var quietTimer *time.Timer
	var quietC <-chan time.Time
	if canPing {
		quietTimer = time.NewTimer(quiet)
		quietC = quietTimer.C
		defer quietTimer.Stop()
	}
	var pingC <-chan error
	var pingSeq int64
	for {
		select {
		case <-read.done:
			r.sock.consumeRead(read)
			if read.err != nil {
				return nil, read.err
			}
			return read.data, nil
		case <-r.ctx.Done():
			_ = r.sock.closeNow()
			return nil, r.ctx.Err()
		case <-timeoutC:
			_ = r.sock.closeNow()
			return nil, fmt.Errorf("upws: 等待上游 WS 帧超时: %w", context.DeadlineExceeded)
		case <-quietC:
			quietC = nil
			stopWSTimer(quietTimer)
			pingSeq = r.sock.readSeq.Load()
			result := make(chan error, 1)
			pingC = result
			go func() { result <- r.sock.ping(pong) }()
		case err := <-pingC:
			pingC = nil
			if err == nil {
				quietC = resetWSTimer(quietTimer, quiet)
				continue
			}
			if ctxErr := r.ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if r.sock.ctx.Err() != nil {
				return nil, err
			}
			if r.sock.readSeq.Load() != pingSeq || wsReadDone(read) {
				quietC = resetWSTimer(quietTimer, quiet)
				continue
			}
			_ = r.sock.closeNow()
			return nil, fmt.Errorf("upws: 上游 WS 探活失败: %w", err)
		}
	}
}

func stopWSTimer(timer *time.Timer) {
	if timer == nil {
		return
	}
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

func resetWSTimer(timer *time.Timer, delay time.Duration) <-chan time.Time {
	stopWSTimer(timer)
	timer.Reset(delay)
	return timer.C
}

func wsReadDone(read *wsRead) bool {
	select {
	case <-read.done:
		return true
	default:
		return false
	}
}

// Close 关闭响应体：只有干净消费完 response.completed 才把连接归还会话槽，
// 其余路径立即关闭上游连接。HTTP 池租约包装的响应体已在读尽时提前归还，Close 保持幂等且
// 不得再关闭可能已被下一轮租出的连接。
func (r *frameReader) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	if r.returned {
		r.closed = true
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	clean := r.terminal == "response.completed" && r.eofRead && !r.readFailed && !r.errorSeen
	slot := r.slot
	key := r.key
	sock := r.sock
	native := r.native
	fullOnly := r.nativeFullOnly
	completedID := r.completedID
	completedOutput := r.completedOutput
	errorSeen := r.errorSeen
	r.mu.Unlock()

	if !r.disarm() {
		clean = false
	}
	if clean && slot != nil {
		var history *nativeSnapshot
		if !fullOnly && native != nil && completedID != "" && !errorSeen {
			history = newNativeSnapshot(native, completedID, completedOutput)
		}
		if sock.markIdle() {
			slot.put(key, sock, history, fullOnly)
		} else {
			_ = sock.closeNow()
		}
		return nil
	}
	return r.closeNow()
}

// appendSSEFrame 把一帧事件翻成 SSE 字节追加到 target。
func appendSSEFrame(target, frame []byte) []byte {
	target = append(target, ssePrefix...)
	target = append(target, frame...)
	return append(target, sseSuffix...)
}
