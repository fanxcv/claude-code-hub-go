// Package transportstats 汇总出站传输的进程内累计计数。
//
// 这些事实原本只在 Debug 日志里可见：HTTP 出站的连接复用（dial.http_transport）、上游 WS 的
// 尝试与回落（forward 链事实）、native delta 的选择（upws.ws_native_delta）。info 级排查
// 仍要翻请求链，故这里按固定维度累计成计数，由 debugapi 的 collectors 只读暴露。
//
// 维度全部封闭：HTTP 按真实响应协议分 h1/h2，按 GotConn 观测分 reused/new/unknown
// （没有观测记 unknown，不猜成新建）；上游 WS 按入站传输（http/websocket）与真实分支分
// reused/new/downgraded/uncertain；native delta 只有 delta/full/miss。不保存用户、模型、
// 凭据、渠道、URL、会话或正文，也没有动态标签。计数只在一次请求的既有路径上加一，快照只在
// 抓取时分配。
package transportstats

import (
	"strings"
	"sync/atomic"
)

// HTTPConnState 是一次真实 HTTP 响应对应的取连接观测。
type HTTPConnState uint8

const (
	// HTTPConnUnknown 表示本次没有拿到 GotConn 观测；缺值不是新建。
	HTTPConnUnknown HTTPConnState = iota
	// HTTPConnNew 表示本次为响应新建了底层连接。
	HTTPConnNew
	// HTTPConnReused 表示本次复用了底层连接。
	HTTPConnReused
)

const (
	httpProtocolH1 = iota
	httpProtocolH2
	httpProtocolCount
)

const (
	inboundHTTP = iota
	inboundWebSocket
	inboundCount
)

const (
	wsReused = iota
	wsNew
	wsDowngraded
	wsUncertain
	wsBranchCount
)

const (
	nativeDeltaSent = iota
	nativeFull
	nativeMiss
	nativeOutcomeCount
)

var counters struct {
	http        [httpProtocolCount][3]atomic.Uint64
	ws          [inboundCount][wsBranchCount]atomic.Uint64
	nativeDelta [nativeOutcomeCount]atomic.Uint64
}

// RecordHTTPResponse 累计一次真实 HTTP 响应；没拿到响应头的失败请求不计。
func RecordHTTPResponse(protocol string, state HTTPConnState) {
	if state > HTTPConnReused {
		state = HTTPConnUnknown
	}
	counters.http[httpProtocolIndex(protocol)][state].Add(1)
}

// RecordWSConnected 累计一次上游 WS 成功建连：新建或复用连接级会话槽里的既成连接。
func RecordWSConnected(websocketInbound, reused bool) {
	branch := wsNew
	if reused {
		branch = wsReused
	}
	counters.ws[inboundIndex(websocketInbound)][branch].Add(1)
}

// RecordWSDowngraded 累计一次「已发起握手但没走成、回落 HTTP」。
//
// 未发起握手（资格不成立、端点缓存、上下文取消）不计：那没有发生过回落。
func RecordWSDowngraded(websocketInbound bool) {
	counters.ws[inboundIndex(websocketInbound)][wsDowngraded].Add(1)
}

// RecordWSUncertain 累计一次「请求帧已发出但结果不确定、不再重放」的上游 WS 失败。
func RecordWSUncertain(websocketInbound bool) {
	counters.ws[inboundIndex(websocketInbound)][wsUncertain].Add(1)
}

// RecordNativeDelta 累计一次 native delta 的发送选择，取值只接受 delta/full/miss。
//
// delta 只表示本次选择了增量并已发出，**不代表上游接受**；miss 表示首帧被明确拒绝后
// 在同一连接上重发全量，**不是额外一次请求**。未知取值忽略，保持维度封闭。
func RecordNativeDelta(outcome string) {
	switch outcome {
	case "delta":
		counters.nativeDelta[nativeDeltaSent].Add(1)
	case "full":
		counters.nativeDelta[nativeFull].Add(1)
	case "miss":
		counters.nativeDelta[nativeMiss].Add(1)
	}
}

// Snapshot 返回一份只读累计快照，形状即 /debug/metrics 的 collectors.transport。
func Snapshot() map[string]any {
	return map[string]any{
		"http": map[string]any{
			"h1": httpRow(&counters.http[httpProtocolH1]),
			"h2": httpRow(&counters.http[httpProtocolH2]),
		},
		"ws": map[string]any{
			"http":      wsRow(&counters.ws[inboundHTTP]),
			"websocket": wsRow(&counters.ws[inboundWebSocket]),
		},
		"nativeDelta": map[string]any{
			"delta": counters.nativeDelta[nativeDeltaSent].Load(),
			"full":  counters.nativeDelta[nativeFull].Load(),
			"miss":  counters.nativeDelta[nativeMiss].Load(),
		},
	}
}

func httpProtocolIndex(protocol string) int {
	if strings.HasPrefix(protocol, "HTTP/2") {
		return httpProtocolH2
	}
	return httpProtocolH1
}

func inboundIndex(websocket bool) int {
	if websocket {
		return inboundWebSocket
	}
	return inboundHTTP
}

func httpRow(row *[3]atomic.Uint64) map[string]any {
	return map[string]any{
		"reused":  row[HTTPConnReused].Load(),
		"new":     row[HTTPConnNew].Load(),
		"unknown": row[HTTPConnUnknown].Load(),
	}
}

func wsRow(row *[wsBranchCount]atomic.Uint64) map[string]any {
	return map[string]any{
		"reused":     row[wsReused].Load(),
		"new":        row[wsNew].Load(),
		"downgraded": row[wsDowngraded].Load(),
		"uncertain":  row[wsUncertain].Load(),
	}
}
