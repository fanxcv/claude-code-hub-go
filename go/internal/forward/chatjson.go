package forward

import (
	"bytes"
	"encoding/json"
	"io"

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
// 这里在门控**之前**把正文改写成上游自己那条线的 SSE：一帧 data 载原始 JSON（message、
// tool_calls、finish_reason、usage 一字不改），一帧 [DONE] 收尾；后续门控、观测、转换与
// 结算全部走既有路径，不另造成功。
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

	head, headErr := readChatJSONHead(response.Body)
	if headErr != nil && headErr != io.EOF {
		// 读失败：已读字节与错误一并交回，不把传输失败洗成正常流。
		response.Body = &chatJSONReplay{prefix: head, source: response.Body, pendingErr: headErr}
		return
	}
	if !looksLikeJSONObject(head) {
		response.Body = &chatJSONReplay{prefix: head, source: response.Body}
		return
	}

	budget := d.Limits.withDefaults().MaxResponseBytes - int64(len(head))
	rest, err := io.ReadAll(io.LimitReader(response.Body, budget+1))
	payload := append(head, rest...)
	if err != nil {
		response.Body = &chatJSONReplay{prefix: payload, source: response.Body, pendingErr: err}
		return
	}
	if int64(len(rest)) > budget {
		// 超过既有正文上限：不能转（也不该把更多正文读进内存），原样交回。
		response.Body = &chatJSONReplay{prefix: payload, source: response.Body}
		return
	}

	frame, ok := chatCompletionToSSE(payload)
	if !ok {
		response.Body = &chatJSONReplay{prefix: payload, source: response.Body}
		return
	}
	// 正文已被完整读走：关闭上游的责任随之转移给合成流。
	_ = response.Body.Close()
	response.Body = io.NopCloser(bytes.NewReader(frame))
	response.Header.Set("Content-Type", "text/event-stream")
	response.Header.Del("Content-Length")
}

// readChatJSONHead 读一次用于分档；返回已读字节与读到的错误（io.EOF 表示正文已读完）。
//
// 只读一次而不凑满窗口：被误标成 JSON 的 SSE 首块一到就能判定，不必等满 512 字节
// （那会给一条本该零延迟的流转发凭空加上首帧后的等待）。
func readChatJSONHead(source io.Reader) ([]byte, error) {
	buffer := make([]byte, chatJSONSniffBytes)
	n, err := source.Read(buffer)
	return buffer[:n], err
}

// looksLikeJSONObject 判定首块是否以一个 JSON 对象开头（跳过前导空白）。
func looksLikeJSONObject(head []byte) bool {
	trimmed := bytes.TrimLeft(head, " \t\r\n")
	return len(trimmed) > 0 && trimmed[0] == '{'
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

// chatJSONReplay 先吐出已读字节，再交还原正文。
//
// pendingErr 是分档期间撞到的读错误：缓冲耗尽后如实交回，否则一次上游读失败会被
// 洗成干净的 EOF（终态从上游失败变成正常完成）。
type chatJSONReplay struct {
	prefix     []byte
	source     io.ReadCloser
	pendingErr error
}

func (r *chatJSONReplay) Read(buffer []byte) (int, error) {
	if len(r.prefix) > 0 {
		n := copy(buffer, r.prefix)
		r.prefix = r.prefix[n:]
		return n, nil
	}
	n, err := r.source.Read(buffer)
	if err == io.EOF && r.pendingErr != nil {
		err = r.pendingErr
		r.pendingErr = nil
	}
	return n, err
}

func (r *chatJSONReplay) Close() error { return r.source.Close() }
