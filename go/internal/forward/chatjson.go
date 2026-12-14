package forward

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
)

// chatJSONProbeChunk 是探查时每次向源要的字节数：分档不按探查上限预分配内存。
const chatJSONProbeChunk = 32 << 10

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
// **Content-Type 不可信**：错标成 text/event-stream 的完整 JSON 同样进入本路径（首读发现
// 首个非空白字节不是 '{' 就原样交回，正常 SSE 不缓冲、不额外分配）。同线透传
// （plan.Conversion 为 nil）直接返回。
//
// prebufferByteCap 是门控前缀字节上限（0 由调用方取默认）：分档与补全共用的探查预算取
// min(正文上限, 它)+1，串行与竞速两条路径必须传同一个值。
func (d Deps) adaptChatJSONStream(response *dial.Response, plan *Plan, prebufferByteCap int) {
	if response == nil || plan == nil || !plan.ClientStream || plan.Conversion == nil {
		return
	}
	if plan.Protocol != convert.ProtocolOpenAIChat {
		return
	}

	response.Body = &chatJSONStream{
		source:     response.Body,
		header:     response.Header,
		probeBytes: chatJSONProbeLimit(d.Limits.withDefaults().MaxResponseBytes, prebufferByteCap),
	}
}

// chatJSONProbeLimit 是允许探查的正文上限：正文硬上限与门控前缀上限取较小者。
func chatJSONProbeLimit(maxBytes int64, prebufferByteCap int) int64 {
	if prebufferByteCap <= 0 {
		prebufferByteCap = DefaultPrebufferByteCap
	}
	if capBytes := int64(prebufferByteCap); capBytes < maxBytes {
		return capBytes
	}
	return maxBytes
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
	mu         sync.Mutex
	source     io.ReadCloser
	header     http.Header
	probeBytes int64

	state  chatJSONStreamState
	prefix []byte // 尚未交付的原始字节（未成功转换时原样交回）
	frame  []byte // 已确认转换的合成 SSE
	err    error  // 随前缀交回一次的读错误
	closed bool

	// closeOnce 让「转换成功后关闭上游」与并发 Close 共用同一次关源。
	closeOnce sync.Once
	closeErr  error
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
			// 首片优先读进调用方缓冲：正常 SSE 零拷贝原样返回。
			if n, err, served := r.decide(p); served {
				return n, err
			}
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
//
// 首读直接读进调用方缓冲：正常 SSE 的首片原样交回（零拷贝、零额外分配），只有首个非
// 空白字节是 '{' 时才把已读字节交给有界探查继续确认。served 为 true 表示已交回首片。
func (r *chatJSONStream) decide(p []byte) (int, error, bool) {
	r.mu.Lock()
	source, closed := r.source, r.closed
	r.mu.Unlock()
	if closed {
		return 0, errChatJSONStreamClosed, true
	}

	// 探查预算同样约束首读：调用方缓冲再大，从源读走的字节也不超过 min(正文上限, 前缀上限)+1。
	want := p
	if limit := r.probeBytes + 1; int64(len(want)) > limit {
		want = want[:limit]
	}
	n, readErr := source.Read(want)
	if n == 0 {
		if readErr == nil {
			// 无进展且无错误：状态不变，下一次 Read 再试。
			return 0, nil, false
		}
		// 无字节的读错误：记住并交回一次，此后只回 EOF（不重读已终止的源）。
		r.install(chatJSONStreamPassing, nil, readErr)
		return 0, nil, false
	}

	object, seen := hasJSONObjectPrefix(want[:n])
	if seen && !object {
		// 首个非空白字节不是 '{'：不是完整 Chat JSON（正常 SSE / 非 JSON 正文）。
		// 首片已在调用方缓冲里，原样交回，不拷贝、不缓冲。
		r.install(chatJSONStreamPassing, nil, readErr)
		return n, nil, true
	}

	// 首个非空白字节是 '{'（或首片只有空白）：把已读字节交给有界探查继续分档。
	payload := append([]byte(nil), want[:n]...)
	payload, readErr, over := r.probe(source, payload, readErr)
	object, seen = hasJSONObjectPrefix(payload)
	if !seen || !object || over {
		// 非对象首字节（含误标成 JSON 的 SSE）或超过探查预算：不改写，原样交回。
		r.install(chatJSONStreamPassing, payload, readErr)
		return 0, nil, false
	}
	if readErr != nil && readErr != io.EOF {
		// 读失败：已读字节与错误一并交回，不重读源、不把传输失败洗成正常流。
		r.install(chatJSONStreamFailed, payload, readErr)
		return 0, nil, false
	}
	if readErr != io.EOF {
		// 无进展且无错误：剩余字节交给透传，不再探查。
		r.install(chatJSONStreamPassing, payload, nil)
		return 0, nil, false
	}

	frame, converted := chatCompletionToSSE(payload)
	if !converted {
		// EOF 已随末字节到达：必须记住它，回放后不得再读已终止的源。
		r.install(chatJSONStreamPassing, payload, readErr)
		return 0, nil, false
	}
	// 确认转换后才改头：未转换的正文保持原 Content-Type 与原字节。
	// 已被错标成 SSE 的头已是目标值，不重复改写（不碰共享头的既有值）。
	if !strings.Contains(strings.ToLower(r.header.Get("Content-Type")), "text/event-stream") {
		r.header.Set("Content-Type", "text/event-stream")
	}
	r.header.Del("Content-Length")
	// 正文已被完整读走：关闭上游的责任随之转移给合成流；与 Close 共用同一次关源。
	_ = r.closeSource()
	r.mu.Lock()
	r.state = chatJSONStreamConverted
	r.frame = frame
	r.mu.Unlock()
	return 0, nil, false
}

// probe 惰性读源，直到能分档、读到 EOF、或超出探查预算。
//
// payload 是首读已从调用方缓冲取得的字节；返回其后的完整探查结果。readErr 是源最后一次
// Read 得到的错误（含与末字节同批到达的 EOF）：调用方必须随字节一起记住它，绝不能在回放
// 后重读已终止的源。over 为真表示已读字节超过探查预算（min(正文上限, 门控前缀上限)+1），
// 此时不得改写。读取不持锁，Close 可随时关源打断。
func (r *chatJSONStream) probe(source io.Reader, payload []byte, readErr error) ([]byte, error, bool) {
	limit := r.probeBytes + 1
	object, seen := hasJSONObjectPrefix(payload)
	scratch := make([]byte, chatJSONProbeChunk)
	for readErr == nil && int64(len(payload)) < limit {
		if seen && !object {
			// 首个非空白字节不是 '{'：误标成 JSON 的 SSE 读到这里就停。
			return payload, nil, false
		}
		want := scratch
		if remaining := limit - int64(len(payload)); remaining < int64(len(want)) {
			want = want[:remaining]
		}
		n, err := source.Read(want)
		readErr = err
		if n > 0 {
			got := want[:n]
			payload = append(payload, got...)
			if !seen {
				object, seen = hasJSONObjectPrefix(got)
			}
		}
		if int64(len(payload)) > r.probeBytes {
			return payload, readErr, true
		}
		if readErr != nil || n == 0 {
			break
		}
	}
	return payload, readErr, int64(len(payload)) > r.probeBytes
}

// install 安装未转换的结局：payload 是尚未交付的原始字节，readErr 随前缀交回一次。
func (r *chatJSONStream) install(state chatJSONStreamState, payload []byte, readErr error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state = state
	r.prefix = payload
	r.err = readErr
}

// closeSource 是关源的唯一出口：转换成功与 Close 共用一次 sync.Once，上游不会被关两次。
func (r *chatJSONStream) closeSource() error {
	r.closeOnce.Do(func() { r.closeErr = r.source.Close() })
	return r.closeErr
}

// Close 立刻中止源（含挂起中的读），重复调用无副作用。
func (r *chatJSONStream) Close() error {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	return r.closeSource()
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
		Message jsonPresence `json:"message"`
		Delta   jsonPresence `json:"delta"`
	} `json:"choices"`
}

// jsonPresence 只记「字段是哪种 JSON 形状」，不留内容：探针此前用 json.RawMessage，
// 每个 choice 都会把整条 message（可到整个正文大小）再复制一份。
type jsonPresence uint8

const (
	jsonPresenceAbsent jsonPresence = iota
	jsonPresenceNull
	jsonPresenceObject
	jsonPresenceOther
)

// UnmarshalJSON 只看首字节与 null，不另做解析：与 RawMessage 后 TrimSpace 判首字节同一语义。
func (p *jsonPresence) UnmarshalJSON(data []byte) error {
	switch trimmed := bytes.TrimSpace(data); {
	case len(trimmed) == 0:
		*p = jsonPresenceAbsent
	case bytes.Equal(trimmed, []byte("null")):
		*p = jsonPresenceNull
	case trimmed[0] == '{':
		*p = jsonPresenceObject
	default:
		*p = jsonPresenceOther
	}
	return nil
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
		if choice.Delta != jsonPresenceAbsent && choice.Delta != jsonPresenceNull {
			// 增量形状（chat.completion.chunk）：不是完整补全，交给既有路径。
			return nil, false
		}
		if choice.Message == jsonPresenceObject {
			complete = true
		}
	}
	if !complete {
		return nil, false
	}
	// 压缩直接压进带 data: 前缀的缓冲：载荷只写一遍，帧按实际长度+包络一次 Grow。
	const envelopeLen = len("data: ") + len("\n\ndata: [DONE]\n\n")
	var frame bytes.Buffer
	frame.Grow(len(payload) + envelopeLen)
	frame.WriteString("data: ")
	if err := json.Compact(&frame, payload); err != nil {
		return nil, false
	}
	frame.WriteString("\n\ndata: [DONE]\n\n")
	return frame.Bytes(), true
}
