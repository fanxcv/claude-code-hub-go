package forward

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
)

// chatJSONSniffBytes 是「这是不是 JSON」的判定窗口。
//
// 首个非空白字节就足以分档；被误标成 JSON 的 SSE 也只读到这么多就原样交回，
// 故正常 SSE（Content-Type 已声明的那类）一个字节都不经过本文件。
const chatJSONSniffBytes = 512

// adaptChatJSONStream 把「客户端要流、上游 Chat 线却回完整 JSON」兼容成上游 Chat SSE。
//
// 生产形态：跨协议请求带 stream=true，OpenAI Chat 上游仍回 2xx application/json 的完整
// chat.completion（choices[].message）。门控把裸 JSON 当字节前缀提交，随后的 SSE 转换按帧
// 解析，一帧都读不出来——客户端收到空正文的 200。
//
// 这里把正文换成一条**惰性**读取器：分档与改写都发生在首次真正的 Read 上，由门控/泵的
// 有界读取驱动，随后的门控、观测、转换与结算全部走既有路径，不另造成功。
//
// 为什么不能像改造前那样就地同步读：上游一个字节都还没发时（静默期），预读会把门控的
// 静默超时挡在门外——门控要等这段读返回才启动计时，于是供应商静默被记成 502（而非 524），
// 首帧时延也凭空多出整段等待。
//
// 只认**真实完整的 Chat JSON**：错误体（无 choices[].message）、增量形状（choices[].delta）、
// 非 JSON，以及被误标成 JSON 的 SSE 一律原样交回——已读字节会重新拼回去，一个字节都不丢。
// 同线透传（plan.Conversion 为 nil）直接返回，既有 SSE 与同协议流量不会被缓冲。
func (d Deps) adaptChatJSONStream(response *dial.Response, plan *Plan) {
	if response == nil || plan == nil || !plan.ClientStream || plan.Conversion == nil {
		return
	}
	if plan.Protocol != convert.ProtocolOpenAIChat || isEventStream(response.Header) {
		return
	}

	response.Body = &chatJSONStream{
		source:   response.Body,
		header:   response.Header,
		maxBytes: d.Limits.withDefaults().MaxResponseBytes,
	}
}

// chatJSONStreamState 是惰性兼容读取器的分档状态。
type chatJSONStreamState int

const (
	// chatJSONStreamUndecided 表示还没读到足以分档的字节：首次 Read 就地分档。
	chatJSONStreamUndecided chatJSONStreamState = iota
	// chatJSONStreamPassing 表示不是完整 Chat JSON：先交回已读字节，再透传源。
	chatJSONStreamPassing
	// chatJSONStreamConverted 表示已改写为 Chat SSE：交付合成帧后 EOF。
	chatJSONStreamConverted
	// chatJSONStreamFailed 表示已交回过读错误：此后只回 EOF，绝不再读源。
	chatJSONStreamFailed
)

// errChatJSONStreamClosed 是正文在分档前被关闭时的读错误（不洗成干净的 EOF）。
var errChatJSONStreamClosed = errors.New("forward: 兼容读取器已关闭")

// chatJSONStream 只包装正文：分档所需的读取全部推迟到首次 Read。
//
// 并发纪律：Close 只取锁改标志、随后在锁外关闭源，故它能立刻中止挂起的读；
// 读路径在锁外读源（否则 Close 会等一次读），锁只保护状态与待交付字节。
type chatJSONStream struct {
	mu       sync.Mutex
	source   io.ReadCloser
	header   http.Header
	maxBytes int64

	state  chatJSONStreamState
	prefix []byte // 尚未交付的原始字节（未成功转换时原样交回）
	frame  []byte // 已确认转换的合成 SSE
	err    error  // 随前缀交回一次的读错误
	closed bool
}

// Read 先交付缓冲，缓冲耗尽后按状态分档或透传源。
func (r *chatJSONStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		r.mu.Lock()
		if n, err, served := r.serveLocked(p); served {
			r.mu.Unlock()
			return n, err
		}
		state, source, closed := r.state, r.source, r.closed
		r.mu.Unlock()
		if closed {
			return 0, errChatJSONStreamClosed
		}
		switch state {
		case chatJSONStreamUndecided:
			r.decide()
		case chatJSONStreamPassing:
			return source.Read(p)
		}
	}
}

// serveLocked 在有可交付字节/终态时直接作答；返回 false 表示需要读源。
func (r *chatJSONStream) serveLocked(p []byte) (int, error, bool) {
	switch r.state {
	case chatJSONStreamConverted:
		if len(r.frame) > 0 {
			n := copy(p, r.frame)
			r.frame = r.frame[n:]
			return n, nil, true
		}
		return 0, io.EOF, true
	case chatJSONStreamPassing, chatJSONStreamFailed:
		if len(r.prefix) > 0 {
			n := copy(p, r.prefix)
			r.prefix = r.prefix[n:]
			return n, nil, true
		}
		if r.err != nil {
			err := r.err
			r.err = nil
			// 错误只交回一次：转成终态，后续读不再碰源。
			r.state = chatJSONStreamFailed
			return 0, err, true
		}
		if r.state == chatJSONStreamFailed {
			return 0, io.EOF, true
		}
		return 0, nil, false
	default:
		return 0, nil, false
	}
}

// decide 在首次真正 Read 里完成分档；它会随源一起被 Close 立刻唤醒。
func (r *chatJSONStream) decide() {
	r.mu.Lock()
	source, closed := r.source, r.closed
	r.mu.Unlock()
	if closed {
		return
	}

	// 首个非空白字节只在有限窗口内找：被误标成 JSON 的 SSE 读到它的 'd' 就停，
	// 不等全文；首片全是空白时继续读下一片（同一窗口内）。
	head := make([]byte, chatJSONSniffBytes)
	total := 0
	var readErr error
	for total < len(head) {
		var n int
		n, readErr = source.Read(head[total:])
		total += n
		if readErr != nil {
			break
		}
		if _, seen := hasJSONObjectPrefix(head[:total]); seen {
			break
		}
	}
	payload := head[:total]
	object, seen := hasJSONObjectPrefix(payload)
	if !seen || !object {
		r.install(chatJSONStreamPassing, payload, readErr)
		return
	}

	// 完整补全的形状只能读完才能判：读到正文上限为止，多读一个字节用于判超限。
	budget := r.maxBytes - int64(total)
	if readErr == nil && budget < 0 {
		r.install(chatJSONStreamPassing, payload, nil)
		return
	}
	if readErr == nil {
		rest, err := io.ReadAll(io.LimitReader(source, budget+1))
		payload = append(payload, rest...)
		readErr = err
		if int64(len(rest)) > budget {
			// 超过既有正文上限：不再往内存里读，原样交回（已读字节一个不丢）。
			r.install(chatJSONStreamPassing, payload, err)
			return
		}
	}
	if readErr != nil && readErr != io.EOF {
		// 读失败：已读字节与错误一并交回，不重读源、不把传输失败洗成正常流。
		r.install(chatJSONStreamFailed, payload, readErr)
		return
	}

	frame, converted := chatCompletionToSSE(payload)
	if !converted {
		r.install(chatJSONStreamPassing, payload, readErr)
		return
	}
	// 确认转换后才改头：未转换的正文保持原 Content-Type 与原字节。
	// 改头发生在安装合成帧之前，故调用方读到首字节时头部已经是新值。
	r.header.Set("Content-Type", "text/event-stream")
	r.header.Del("Content-Length")
	// 正文已被完整读走：关闭上游的责任随之转移给合成流。
	_ = source.Close()
	r.mu.Lock()
	r.state = chatJSONStreamConverted
	r.frame = frame
	r.mu.Unlock()
}

// install 安装未转换的结局：payload 是尚未交付的原始字节，readErr 随前缀交回一次。
func (r *chatJSONStream) install(state chatJSONStreamState, payload []byte, readErr error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = state
	r.prefix = payload
	r.err = readErr
}

// Close 立刻中止源（含挂起中的读），重复调用无副作用。
func (r *chatJSONStream) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	source := r.source
	r.mu.Unlock()
	return source.Close()
}

// hasJSONObjectPrefix 判定首个非空白字节是否为 '{'；seen 为 false 表示前缀里只有空白。
func hasJSONObjectPrefix(prefix []byte) (object bool, seen bool) {
	for _, b := range prefix {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		default:
			return b == '{', true
		}
	}
	return false, false
}

// chatJSONProbe 只取「这是不是一份完整的 Chat 补全」所需的两个字段。
type chatJSONProbe struct {
	Choices []struct {
		Message json.RawMessage `json:"message"`
		Delta   json.RawMessage `json:"delta"`
	} `json:"choices"`
}

// chatCompletionToSSE 把完整的 Chat 补全正文折成 Chat SSE；不是完整补全时返回 false。
//
// 折成一帧而非逐 delta 重放：message 是整条消息的载体，拆开反而要重新拼装工具参数与
// 终止原因，任何一处拼错都会静默改变正文。
func chatCompletionToSSE(payload []byte) ([]byte, bool) {
	var probe chatJSONProbe
	if err := json.Unmarshal(payload, &probe); err != nil || len(probe.Choices) == 0 {
		return nil, false
	}
	complete := false
	for _, choice := range probe.Choices {
		if delta := bytes.TrimSpace(choice.Delta); len(delta) > 0 && string(delta) != "null" {
			// 增量形状（chat.completion.chunk）：不是完整补全，交给既有路径。
			return nil, false
		}
		if message := bytes.TrimSpace(choice.Message); len(message) > 0 && message[0] == '{' {
			complete = true
		}
	}
	if !complete {
		return nil, false
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, payload); err != nil {
		return nil, false
	}
	frame := make([]byte, 0, compact.Len()+32)
	frame = append(frame, "data: "...)
	frame = append(frame, compact.Bytes()...)
	frame = append(frame, "\n\ndata: [DONE]\n\n"...)
	return frame, true
}
