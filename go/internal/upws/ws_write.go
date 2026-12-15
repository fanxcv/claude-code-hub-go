package upws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	// wsWriteChunkSize 大于 websocket 库内部 bufio 缓冲区，确保每次分块 Write 都会真正写到传输层。
	wsWriteChunkSize = 16 << 10
	// wsWriteStallTimeout 是连续没有写入进展的最长等待；远小于默认 HeadersTimeout。
	wsWriteStallTimeout = 30 * time.Second
)

var errWSWriteStalled = errors.New("upws: websocket write stalled")

type wsWritePolicy struct {
	stall     time.Duration
	chunkSize int
}

func defaultWSWritePolicy() wsWritePolicy {
	return wsWritePolicy{stall: wsWriteStallTimeout, chunkSize: wsWriteChunkSize}
}

func normalizeWSWritePolicy(policy wsWritePolicy) wsWritePolicy {
	if policy.chunkSize <= 0 {
		policy.chunkSize = wsWriteChunkSize
	}
	if policy.stall <= 0 {
		policy.stall = wsWriteStallTimeout
	}
	return policy
}

// writeWSMessage 写入单个逻辑 text 消息：小帧沿用单次 Write，大帧按块写同一消息并由
// 空闲进展计时器守卫，整帧硬时限、调用方取消与失败即断连的语义保持不变。
func writeWSMessage(ctx context.Context, conn *websocket.Conn, frame []byte, headersTimeout time.Duration, policy wsWritePolicy) error {
	policy = normalizeWSWritePolicy(policy)
	if len(frame) <= policy.chunkSize {
		return writeWSFrameSingle(ctx, conn, frame, headersTimeout, policy.stall)
	}
	return writeWSFrameChunked(ctx, conn, frame, headersTimeout, policy)
}

func writeWSFrameSingle(ctx context.Context, conn *websocket.Conn, frame []byte, headersTimeout, stall time.Duration) error {
	limit := headersTimeout
	stallBound := false
	if stall < limit {
		limit = stall
		stallBound = true
	}
	writeCtx, cancelWrite := context.WithTimeout(ctx, limit)
	defer cancelWrite()
	err := conn.Write(writeCtx, websocket.MessageText, frame)
	if err == nil {
		return nil
	}
	_ = conn.CloseNow()
	if stallBound && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w after %s", errWSWriteStalled, stall)
	}
	return err
}

func writeWSFrameChunked(ctx context.Context, conn *websocket.Conn, frame []byte, headersTimeout time.Duration, policy wsWritePolicy) error {
	writeCtx, cancelWrite := context.WithTimeout(ctx, headersTimeout)
	defer cancelWrite()
	watch := newWSWriteWatch(cancelWrite, policy.stall)
	fail := func(err error) error {
		stalled := watch.stop()
		_ = conn.CloseNow()
		if stalled {
			return fmt.Errorf("%w after %s", errWSWriteStalled, policy.stall)
		}
		return err
	}

	writer, err := conn.Writer(writeCtx, websocket.MessageText)
	if err != nil {
		return fail(err)
	}
	for offset := 0; offset < len(frame); {
		end := min(offset+policy.chunkSize, len(frame))
		n, writeErr := writer.Write(frame[offset:end])
		if n > 0 {
			offset += n
			watch.progress()
		}
		if writeErr != nil {
			return fail(writeErr)
		}
		if n == 0 {
			return fail(io.ErrShortWrite)
		}
	}
	if err := writer.Close(); err != nil {
		return fail(err)
	}
	if watch.stop() {
		_ = conn.CloseNow()
		return fmt.Errorf("%w after %s", errWSWriteStalled, policy.stall)
	}
	return nil
}

// wsWriteWatch 在连续无进展超过 stall 时取消写上下文；每次进展重置计时器并递增代次，
// 已触发的旧回调与新计时器隔离，停止后不会再取消上下文伤及后续写入。
type wsWriteWatch struct {
	mu      sync.Mutex
	timer   *time.Timer
	cancel  context.CancelFunc
	stall   time.Duration
	gen     uint64
	stopped bool
	stalled bool
}

func newWSWriteWatch(cancel context.CancelFunc, stall time.Duration) *wsWriteWatch {
	watch := &wsWriteWatch{cancel: cancel, stall: stall}
	watch.mu.Lock()
	watch.armLocked()
	watch.mu.Unlock()
	return watch
}

func (w *wsWriteWatch) armLocked() {
	if w.stopped || w.stalled {
		return
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	w.gen++
	gen := w.gen
	w.timer = time.AfterFunc(w.stall, func() { w.fire(gen) })
}

func (w *wsWriteWatch) progress() {
	w.mu.Lock()
	w.armLocked()
	w.mu.Unlock()
}

func (w *wsWriteWatch) fire(gen uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped || w.stalled || w.gen != gen {
		return
	}
	w.stalled = true
	w.cancel()
}

func (w *wsWriteWatch) stop() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	return w.stalled
}
