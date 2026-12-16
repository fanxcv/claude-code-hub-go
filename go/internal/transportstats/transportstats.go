// Package transportstats 汇总出站传输的进程内累计计数。
//
// 这些事实原本只在 Debug 日志里可见：HTTP 出站的连接复用（dial.http_transport）、上游 WS 的
// 尝试与回落（forward 链事实）、native delta 的选择（upws.ws_native_delta）。info 级排查
// 仍要翻请求链，故这里按固定维度累计成计数，由 debugapi 的 collectors 只读暴露。
//
// 维度全部封闭：HTTP 按真实响应协议分 h1/h2，按 GotConn 观测分 reused/new/unknown
// （没有观测记 unknown，不猜成新建）；上游 WS 按入站传输（http/websocket）与真实分支分
// reused/new/downgraded/uncertain/backoffSkipped，同一维度的各档互斥——一次尝试只落在其中
// 一档；native delta 只有 delta/full/miss。不保存用户、模型、凭据、渠道、URL、会话或正文，
// 也没有动态标签。计数只在一次请求的既有路径上加一，快照只在抓取时分配。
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
	wsBackoffSkipped
	wsBranchCount
)

const (
	nativeDeltaChosen = iota
	nativeFull
	nativeMiss
	nativeOutcomeCount
)

var counters struct {
	http        [httpProtocolCount][3]atomic.Uint64
	ws          [inboundCount][wsBranchCount]atomic.Uint64
	nativeDelta [nativeOutcomeCount]atomic.Uint64
}

// RecordHTTPResponse 累计一次真实 HTTP 响应：有响应即计，含非 2xx 状态码；
// 没拿到响应头的失败请求（连接错误、超时）不计。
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

// RecordWSUncertain 累计一次「请求帧已开始写出、可能已发出但结果不确定、不再重放」的上游 WS 失败。
//
// 写帧一开始就计：写没写完整、上游收没收到都无法确认，故口径是「可能已发出」而不是「已发出」。
func RecordWSUncertain(websocketInbound bool) {
	counters.ws[inboundIndex(websocketInbound)][wsUncertain].Add(1)
}

// RecordWSBackoffSkipped 累计一次「命中握手退避窗口、本轮没发起握手」的上游 WS 跳过。
//
// 与 downgraded 互斥：这里没有拨过号，既不是握手失败也不是回落 HTTP 的一次尝试。
// 单列一档是为了让「退避省掉了多少次握手」可直接读出，而不必从降级计数里反推。
func RecordWSBackoffSkipped(websocketInbound bool) {
	counters.ws[inboundIndex(websocketInbound)][wsBackoffSkipped].Add(1)
}

// RecordNativeDelta 累计一次 native delta 的选择，取值只接受 delta/full/miss。
//
// 计数点在选择处，早于 createFrame 与 writeWSFrame：delta 只表示本次**选择**了增量，
// 既不保证帧已写出，更不代表上游接受；miss 表示首帧被上游明确拒绝、随即在同一连接上进入
// 全量恢复，记录同样发生在恢复发帧之前——它不代表恢复成功，也**不是额外一次请求**。
// full 表示本次选择全量。未知取值忽略，保持维度封闭。
func RecordNativeDelta(outcome string) {
	switch outcome {
	case "delta":
		counters.nativeDelta[nativeDeltaChosen].Add(1)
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
			"delta": counters.nativeDelta[nativeDeltaChosen].Load(),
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
		"reused":         row[wsReused].Load(),
		"new":            row[wsNew].Load(),
		"downgraded":     row[wsDowngraded].Load(),
		"uncertain":      row[wsUncertain].Load(),
		"backoffSkipped": row[wsBackoffSkipped].Load(),
	}
}
