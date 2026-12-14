package dataplane

import (
	"fmt"

	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/ingress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
)

// streamSlot 是一次客户端请求持有的流式名额；零值表示未申请（非流式请求或未配置上限）。
type streamSlot struct {
	lease *ingress.Lease
}

// Release 归还名额；幂等（Lease.Release 自身幂等，nil 名额无操作）。
func (s streamSlot) Release() {
	if s.lease != nil {
		s.lease.Release()
	}
}

// streamConcurrencyRejectedMessage 是流式名额耗尽时的客户端文案。
//
// 与正文预算的 503 同一档（服务端瞬时容量不足、等并发降下来重试就能过），故用 gateway busy
// 开头而不是伪装成上游错误；客户端据此应退避重试而不是拆请求。
const streamConcurrencyRejectedMessage = "gateway busy: stream concurrency limit reached, retry later"

// acquireStreamSlot 在客户端请求流式输出时占一个进程级名额。
//
// 占位点在守卫链与选路之后、首次上游尝试之前，一次请求只占一次：内层重试、竞速与供应商
// 切换都在 forwardStream 内部，不会重复申请。归还由调用方 defer，覆盖正常结束、失败、
// 取消与结算屏障；客户端断开后仍在上游计量的「分离引流」不再持有名额——那时已经没有
// 客户端流可交付，名额只约束交付期，不约束后台计量。
//
// 判定复用转发层同一把尺子（正文 stream 标记、Gemini 的 streamGenerateContent / alt=sse），
// 避免入口与转发对「这条请求算不算流式」各写一份。名额按客户端意图申请：这是并发流数的
// 上界；上游意外返回 SSE 的非流式请求不在名额内（它不承诺长期占用交付资源）。
func (h *Handler) acquireStreamSlot(pc *pctx.Context, payload []byte) (streamSlot, error) {
	if h.streams == nil || pc == nil {
		return streamSlot{}, nil
	}
	if !forward.ClientStreamRequestedFor(pc.Path(), pc.Query(), payload) {
		return streamSlot{}, nil
	}
	lease, err := h.streams.TryAcquire(0)
	if err != nil {
		return streamSlot{}, fmt.Errorf("dataplane: 流式并发已达上限: %w", err)
	}
	return streamSlot{lease: lease}, nil
}
