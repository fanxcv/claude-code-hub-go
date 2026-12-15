package upws

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
)

// defaultWSQuiet / defaultWSPongWait 是上游 WS 静默探活的默认节奏：
// 活动轮静默约 30s 发 Ping，等待 Pong 的上界约 20s。
const (
	defaultWSQuiet    = 30 * time.Second
	defaultWSPongWait = 20 * time.Second
)

type wsAliveBounds struct {
	quiet time.Duration
	pong  time.Duration
}

func defaultWSAliveBounds() wsAliveBounds {
	return wsAliveBounds{quiet: defaultWSQuiet, pong: defaultWSPongWait}
}

// wsRead 是单次 conn.Read 的在途结果。done 关闭后 data/err 只读，多个观察者可安全等待。
type wsRead struct {
	done chan struct{}
	data []byte
	err  error
}

// wsSocket 包裹一条上游 WS 连接，负责全生命周期唯一在途读与探活。
//
// coder/websocket 的 Ping 不会自己读连接：Pong 只有并发在途的 Read 才能收下。
// 取消 Read 的 ctx 会直接关闭整条连接，因此这里用独立于单轮请求的 ctx 维持唯一在途读，
// 轮次超时/取消由调用方显式 closeNow 触发，而不是靠取消这次 Read。
type wsSocket struct {
	conn   *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	now    func() time.Time
	// turnStateBinding 仅当握手实际注入了轮次状态时非空：连接只可在同一绑定内复用。
	turnStateBinding *dial.TurnStateBinding

	mu        sync.Mutex
	closed    bool
	dead      bool
	idle      bool
	idleSince time.Time
	idleStop  chan struct{}
	pending   *wsRead

	readSeq   atomic.Int64
	closeOnce sync.Once
	closeErr  error
}

func newWSSocket(conn *websocket.Conn, now func() time.Time) *wsSocket {
	if now == nil {
		now = time.Now
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &wsSocket{conn: conn, ctx: ctx, cancel: cancel, now: now}
}

func (s *wsSocket) startReadLocked() *wsRead {
	if s.pending != nil || s.closed || s.dead {
		return s.pending
	}
	read := &wsRead{done: make(chan struct{})}
	s.pending = read
	go func() {
		kind, data, err := s.conn.Read(s.ctx)
		if err == nil && kind != websocket.MessageText {
			err = fmt.Errorf("upws: 上游回传 binary 帧，Responses WS 只发文本帧")
		}
		if err == nil {
			s.readSeq.Add(1)
		}
		read.data = data
		read.err = err
		close(read.done)
	}()
	return read
}

func (s *wsSocket) ensureRead() *wsRead {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.dead {
		return nil
	}
	return s.startReadLocked()
}

func (s *wsSocket) consumeRead(read *wsRead) {
	s.mu.Lock()
	if s.pending == read {
		s.pending = nil
	}
	s.mu.Unlock()
}

// markIdle 进入空闲态并预先挂上唯一在途读：远端关闭可被及时发现，复用前探活也有 Read 在途。
func (s *wsSocket) markIdle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.dead {
		return false
	}
	s.stopIdleWatchLocked()
	s.idle = true
	s.idleSince = s.now()
	s.startReadLocked()
	return true
}

// watchIdle 在空闲期间观察在途读：连接被远端关闭或出现非预期数据帧时立即从槽中剔除。
func (s *wsSocket) watchIdle(onDead func()) {
	s.mu.Lock()
	if !s.idle || s.closed || s.dead || s.pending == nil {
		s.mu.Unlock()
		return
	}
	read := s.pending
	stop := make(chan struct{})
	s.idleStop = stop
	s.mu.Unlock()
	go func() {
		select {
		case <-read.done:
			s.mu.Lock()
			if !s.idle || s.closed || s.dead || s.pending != read {
				s.mu.Unlock()
				return
			}
			s.dead = true
			s.mu.Unlock()
			onDead()
		case <-stop:
		case <-s.ctx.Done():
		}
	}()
}

func (s *wsSocket) stopIdleWatchLocked() {
	if s.idleStop != nil {
		close(s.idleStop)
		s.idleStop = nil
	}
}

// claimIdle 取出空闲连接并返回其空闲时长；已关闭、已确认失效或空闲读已结束时拒绝复用。
func (s *wsSocket) claimIdle() (time.Duration, bool) {
	s.mu.Lock()
	if s.closed || s.dead || !s.idle {
		s.mu.Unlock()
		return 0, false
	}
	s.idle = false
	idleFor := s.now().Sub(s.idleSince)
	if idleFor < 0 {
		idleFor = 0
	}
	s.stopIdleWatchLocked()
	read := s.pending
	s.mu.Unlock()
	if read != nil {
		select {
		case <-read.done:
			_ = s.closeNow()
			return 0, false
		default:
		}
	}
	return idleFor, true
}

// probe 在复用前做一次有界 Ping/Pong：仅在空闲时长越过静默阈值时调用，避免每轮多付 RTT。
func (s *wsSocket) probe(ctx context.Context, timeout time.Duration) bool {
	read := s.ensureRead()
	if read == nil {
		return false
	}
	select {
	case <-read.done:
		return false
	default:
	}
	if timeout <= 0 {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := s.conn.Ping(pctx); err != nil {
		return false
	}
	s.mu.Lock()
	alive := !s.closed && !s.dead && s.pending == read
	s.mu.Unlock()
	if !alive {
		return false
	}
	select {
	case <-read.done:
		return false
	default:
		return true
	}
}

func (s *wsSocket) ping(timeout time.Duration) error {
	pctx, cancel := context.WithTimeout(s.ctx, timeout)
	defer cancel()
	return s.conn.Ping(pctx)
}

func (s *wsSocket) closeNow() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.dead = true
		s.stopIdleWatchLocked()
		cancel := s.cancel
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		s.closeErr = s.conn.CloseNow()
	})
	return s.closeErr
}
