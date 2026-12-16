package forward

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/egress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/transportstats"
	"github.com/fanxcv/claude-code-hub-go/go/internal/upws"
)

// 客户端侧 WS 边缘写在入口请求上的隧道标记（internal/ws 的同名常量）。
//
// 它们出站时会被 ReservedInternalHeaderNames 剥掉，但**入口** headers 仍在 pctx 上——
// 上游 WS 的资格判定读的就是这一处事实，而不是出站头（出站头里已经没有了）。
const (
	wsClientTransportHeader = "x-cch-client-transport"
	wsSessionHeader         = "x-cch-responses-ws-session"
	wsClientTransportValue  = "websocket"
)

// WSSkipCause 是「本该走上游 WS 却没走」的路径标识，每条跳过路径一个词。
//
// 为什么需要它：wsAttempt 的三条跳过路径**刻意不留链痕迹**（链词表是冻结的 Node 词表，
// 没有对应词，且「没尝试」不该记成「尝试过但降级」）。代价是生产上「上游 WS 一直没生效」
// 只能靠猜——2026-09-19 的排障正是卡在这里：链上无键、日志无痕，无法区分是资格不成立、
// 端点被缓存还是压根没接线。故这四条路径改为**必然通知**：不改行为、不写链，只让事实可见。
//
// 类型名刻意不含 `Reason`：那些词不是链上的 reason（不写 provider_chain），而
// chainreason_test.go 的词表钉子按 `…Reason = "…"` 的形状扫本包源码，用 Reason 命名会被
// 当成「自造链词」而报错——钉子是对的，该改的是命名。
type WSSkipCause string

const (
	// WSSkipCauseNotWired 表示转发层没接上 WS 拨号器或资格判定（装配缺口）。
	WSSkipCauseNotWired WSSkipCause = "not_wired"
	// WSSkipCauseNotEligible 表示资格判定不成立（客户端不是 WS / 供应商类型不支持 / 开关关闭）。
	WSSkipCauseNotEligible WSSkipCause = "not_eligible"
	// WSSkipCauseEndpointCached 表示端点命中「不支持 WS」短期缓存，未发起握手。
	WSSkipCauseEndpointCached WSSkipCause = "endpoint_cached"
	// WSSkipCauseProtocolMismatch 表示本次尝试的协议线不是 Responses 线（正文不能当 WS 首帧发出）。
	WSSkipCauseProtocolMismatch WSSkipCause = "protocol_mismatch"
)

// WSSkip 是一条跳过事实，交给 Deps.WSNotice。
type WSSkip struct {
	Cause        WSSkipCause
	ProviderID   int64
	ProviderType string
	EndpointURL  string
}

// IsWebSocketClientRequest 判定入口请求是否来自客户端 WS 通道。
//
// 供接线层构造 Deps.WSEligible 用：把「怎么认客户端 WS」这件事留在本包一处，
// 免得数据面自己拼头名（头名一改两处就会静默分叉，而分叉的表现是「上游 WS 永远不生效」）。
func IsWebSocketClientRequest(pc *pctx.Context) bool {
	if pc == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(pc.Headers().Get(wsClientTransportHeader)), wsClientTransportValue)
}

// wsPlanFor 按原正常计划的入参派生仅用于 WS 握手的临时计划。
//
// 只有 openai-compatible 的 Responses 入站轮次且转换准入允许时才会得到 Responses 原始
// 协议计划；原计划保持不变，握手未发或失败时调用方继续使用原计划走 HTTP。
func (p *Plan) wsPlanFor() (*Plan, error) {
	if p == nil || p.planInput == nil || p.Protocol == convert.ProtocolOpenAIResponses {
		return p, nil
	}
	input := *p.planInput
	input.WSRawResponses = true
	return BuildPlan(input)
}

// wsAttempt 是 wsAttemptChecked 的兼容包装：测试与旧调用方只需要响应，
// 生产路径（串行流式与竞速）走 wsAttemptChecked 以拿到有效计划与不可重放的失败归因。
func (d Deps) wsAttempt(
	ctx context.Context,
	pc *pctx.Context,
	provider Provider,
	plan *Plan,
	outcome *AttemptOutcome,
) *dial.Response {
	response, _, _ := d.wsAttemptChecked(ctx, pc, provider, plan, outcome)
	return response
}

// wsAttemptChecked 在具备资格时尝试上游 WS；成功则返回可直接当 HTTP 响应使用的响应以及
// 本次实际采用的计划（openai-compatible 可能是临时派生的 Responses 原始协议计划）。
//
// 只在**流式**路径调用：客户端 WS 通道的每一轮都是流（WS 客户端没有「非流式」形态）。
//
// 回落语义（本函数的全部要点）：握手失败（请求未发出）或端点命中不支持缓存即让调用方
// 继续走原 HTTP 计划，且**不返回 Failure、不记账**——上游 WS 走不成本身不是供应商故障
// （Node 明示：不切换供应商、不计入熔断器）。命中握手退避窗口同属「没尝试」，与二者同语义，
// 只在传输指标里单记一档 backoffSkipped。但请求帧已开始写出后的失败结果不确定，返回
// NoReplay 的 Failure，不得因复用或降级而重放。留痕只写 AttemptOutcome.WS，由落链侧决定怎么表达。
func (d Deps) wsAttemptChecked(
	ctx context.Context,
	pc *pctx.Context,
	provider Provider,
	plan *Plan,
	outcome *AttemptOutcome,
) (*dial.Response, *Plan, *Failure) {
	if plan == nil || outcome == nil {
		return nil, nil, nil
	}
	wsClient := IsWebSocketClientRequest(pc)
	var httpSession HTTPResponsesSessionInfo
	if !wsClient {
		if !plan.ClientStream {
			return nil, nil, nil
		}
		session, ok := HTTPResponsesSessionFor(pc)
		if !ok || d.WSHTTPSessions == nil {
			return nil, nil, nil
		}
		httpSession = session
	}
	if d.WS == nil || d.WSEligible == nil {
		d.noticeWSSkip(pc, WSSkipCauseNotWired, provider, plan.URL)
		return nil, nil, nil
	}
	if !d.WSEligible(ctx, pc, provider) {
		d.noticeWSSkip(pc, WSSkipCauseNotEligible, provider, plan.URL)
		return nil, nil, nil
	}
	// 原正常计划保持不变；仅在本轮具备 WS 资格时按入口与转换准入临时派生 WS 计划。
	attemptPlan, err := plan.wsPlanFor()
	if err != nil {
		d.logger().Warn("forward: 派生上游 WS 计划失败，回落 HTTP", map[string]any{
			"provider_id": provider.ID,
			"error":       err.Error(),
		})
		d.noticeWSSkip(pc, WSSkipCauseProtocolMismatch, provider, plan.URL)
		return nil, nil, nil
	}
	// 端点此前失败过（短期缓存）：不尝试、也不留痕——与「不具备资格」同语义：什么都没发生。
	if !d.WS.EndpointEligible(attemptPlan.URL) {
		d.noticeWSSkip(pc, WSSkipCauseEndpointCached, provider, attemptPlan.URL)
		return nil, nil, nil
	}
	// 防御：WS 通道的帧就是 Responses 事件，正文必须属于 Responses 线。不是该线时宁可不走，
	// 也不把别的协议线的正文当 response.create 帧发出去——那是把请求发错形态，不是降级。
	if attemptPlan.Protocol != convert.ProtocolOpenAIResponses {
		d.noticeWSSkip(pc, WSSkipCauseProtocolMismatch, provider, attemptPlan.URL)
		return nil, nil, nil
	}
	// 走到这里即为「真的尝试」：链上的 WS 事实由下面的 result 分支写。

	dialCtx := ctx
	dialHeaders := attemptPlan.Headers
	if wsClient {
		dialHeaders = stripTurnStateHeader(dialHeaders)
	}
	sessionID := wsSessionID(pc)
	clientTransport := wsClientTransportValue
	var lease *upws.HTTPSessionLease
	if !wsClient {
		clientTransport = "http"
		sessionID = httpSession.SessionID
		dialHeaders = normalizeHTTPWSHeaders(attemptPlan.Headers)
		acquired, ok := d.WSHTTPSessions.Acquire(httpWSSessionPoolKey(
			pc, provider, outcome.EndpointID, attemptPlan.URL, dialHeaders, httpSession.Identity,
		))
		if !ok {
			return nil, nil, nil
		}
		lease = acquired
		dialCtx = lease.Context(ctx)
		defer func() {
			if lease != nil {
				lease.Release()
			}
		}()
	}

	// WS 帧正文要一整片字节：分段正文在这里落地（仅 Responses 通道）。
	result := d.WS.DialWS(dialCtx, upws.Request{
		EndpointURL: attemptPlan.URL,
		Headers:     dialHeaders,
		Body:        attemptPlan.MaterializedBody(),
		SessionID:   sessionID,
		ProviderID:  provider.ID,
		EndpointID:  outcome.EndpointID,
		TurnState:   attemptPlan.turnState,
		NativeDelta: true,
	})
	facts := &AttemptWSFacts{ClientTransport: clientTransport}
	switch {
	case result.Response != nil:
		transportstats.RecordWSConnected(wsClient, result.Reused)
		facts.Attempted = true
		facts.Connected = true
		facts.Reused = result.Reused
		facts.ConnectMS = result.ConnectMS
		outcome.WS = facts
		if lease != nil {
			result.Response.Body = lease.WrapBody(result.Response.Body)
			lease = nil
		}
		return result.Response, attemptPlan, nil
	case result.Uncertain:
		// 请求帧已开始写出、可能已经发出但结果不确定：既不能重试新连接，也不能降级 HTTP 重放。
		transportstats.RecordWSUncertain(wsClient)
		facts.Attempted = true
		facts.Reused = result.Reused
		facts.ConnectMS = result.ConnectMS
		outcome.WS = facts
		d.logger().Warn("forward: 上游 WebSocket 发送后结果不确定，不重放", map[string]any{
			"provider_id": outcome.ProviderID,
			"endpoint_id": outcome.EndpointID,
			"reused":      result.Reused,
			"reason":      string(result.Reason),
		})
		return nil, nil, &Failure{
			Category:     CategorySystemError,
			StatusCode:   http.StatusBadGateway,
			Message:      "上游 WebSocket 已发出请求但未确认结果，未自动重放",
			Internal:     true,
			NoReplay:     true,
			ProviderID:   outcome.ProviderID,
			ProviderName: outcome.ProviderName,
			EndpointID:   outcome.EndpointID,
			EndpointURL:  attemptPlan.URL,
			Attempt:      outcome.Attempt,
			Err:          result.Err,
		}
	case !result.Attempted && result.Reason == upws.DowngradeHandshakeBackoff:
		// 握手退避窗口内主动不拨：没发起过握手，既不是握手失败也不是回落，单记一档以便
		// 验证退避真实跳过了多少次拨号。facts 保持 nil（「没尝试」不写进链事实）。
		transportstats.RecordWSBackoffSkipped(wsClient)
		return nil, nil, nil
	case result.Attempted && ctx.Err() == nil:
		transportstats.RecordWSDowngraded(wsClient)
		facts.Attempted = true
		facts.DowngradedToHTTP = true
		facts.DowngradeReason = string(result.Reason)
		facts.Reused = result.Reused
		facts.ConnectMS = result.ConnectMS
		outcome.WS = facts
		d.logger().Warn("forward: 上游 WebSocket 回落 HTTP", map[string]any{
			"provider_id": outcome.ProviderID,
			"endpoint_id": outcome.EndpointID,
			"reason":      string(result.Reason),
		})
		return nil, nil, nil
	default:
		// 上下文已取消（客户端中断）或其它未发起握手的跳过：不写降级——前者不是降级，
		// 后者没发生，也不进传输指标。
		return nil, nil, nil
	}
}

// noticeWSSkip 上报一条「跳过上游 WS」的事实。
//
// 两类静默：未接 WSNotice（调用方不关心）、客户端不是 WS 通道（普通 HTTP 请求跳过是常态，
// 逐条上报只会淹没日志）。后者也是本钩子唯一能过滤的维度——供应商类型与开关状态由
// 实现侧自行记录。
func (d Deps) noticeWSSkip(pc *pctx.Context, cause WSSkipCause, provider Provider, endpointURL string) {
	if d.WSNotice == nil || !IsWebSocketClientRequest(pc) {
		return
	}
	d.WSNotice(WSSkip{
		Cause:        cause,
		ProviderID:   provider.ID,
		ProviderType: string(provider.Type),
		EndpointURL:  endpointURL,
	})
}

// wsSessionID 取本次客户端 WS 会话 id；缺失时新生成一个 UUID v4。
//
// 上游拿它做会话粘性与 previous_response_id 的连续性，故必须是**每连接稳定**的值：
// 能取到隧道标记就取它，取不到才新生成（不共用固定值，否则不同客户端会被粘到一起）。
func wsSessionID(pc *pctx.Context) string {
	if pc != nil {
		if value := strings.TrimSpace(pc.Headers().Get(wsSessionHeader)); value != "" {
			return value
		}
	}
	return newUUIDv4()
}

// HTTPResponsesSessionInfo 是已认证流式 HTTP /v1/responses 的稳定会话标识。
// SessionID 用于上游 WS 握手头，Identity 纳入所有标准会话头的组合值以严格隔离。
type HTTPResponsesSessionInfo struct {
	SessionID string
	Identity  string
}

var httpResponsesSessionHeaderNames = []string{
	"session-id",
	"thread-id",
	"session_id",
	"thread_id",
	"x-session-id",
}

var httpWSVolatileHeaders = map[string]struct{}{
	"x-client-request-id":                {},
	"x-codex-turn-metadata":              {},
	"x-codex-turn-state":                 {},
	"x-codex-window-id":                  {},
	"x-codex-ws-stream-request-start-ms": {},
	"session-id":                         {},
	"thread-id":                          {},
	"session_id":                         {},
	"thread_id":                          {},
	"x-session-id":                       {},
}

// HTTPResponsesSessionFor 判定请求是否具备 HTTP 入口上游 WS 复用所需的完整隔离条件：
// 已认证且 UserID/KeyID 非零、显式 POST /v1/responses、非 WS、非 multipart、
// 带 Codex 标准会话头。任一条件不成立即不触发。
func HTTPResponsesSessionFor(pc *pctx.Context) (HTTPResponsesSessionInfo, bool) {
	if pc == nil || pc.Method() != http.MethodPost {
		return HTTPResponsesSessionInfo{}, false
	}
	if egress.NormalizePath(pc.Path()) != "/v1/responses" {
		return HTTPResponsesSessionInfo{}, false
	}
	if IsWebSocketClientRequest(pc) {
		return HTTPResponsesSessionInfo{}, false
	}
	headers := pc.Headers()
	contentType := strings.ToLower(strings.TrimSpace(headerValueFold(headers, "content-type")))
	if strings.HasPrefix(contentType, "multipart/") {
		return HTTPResponsesSessionInfo{}, false
	}
	if strings.EqualFold(strings.TrimSpace(headerValueFold(headers, "upgrade")), "websocket") {
		return HTTPResponsesSessionInfo{}, false
	}
	auth, ok := pc.Auth()
	if !ok || auth.UserID == 0 || auth.KeyID == 0 {
		return HTTPResponsesSessionInfo{}, false
	}
	var parts []string
	sessionID := ""
	for _, name := range httpResponsesSessionHeaderNames {
		value := headerValueFold(headers, name)
		if value == "" {
			continue
		}
		if !validHTTPSessionValue(value) {
			return HTTPResponsesSessionInfo{}, false
		}
		parts = append(parts, name+"="+value)
		if sessionID == "" {
			sessionID = value
		}
	}
	if sessionID == "" || len(parts) == 0 {
		return HTTPResponsesSessionInfo{}, false
	}
	return HTTPResponsesSessionInfo{SessionID: sessionID, Identity: strings.Join(parts, "\x1f")}, true
}

func headerValueFold(headers pctx.HeaderView, name string) string {
	if value := strings.TrimSpace(headers.Get(name)); value != "" {
		return value
	}
	for _, key := range headers.Keys() {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range headers.Values(key) {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func validHTTPSessionValue(value string) bool {
	if value == "" || len(value) > 256 {
		return false
	}
	for i := 0; i < len(value); i++ {
		switch c := value[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == ':':
		default:
			return false
		}
	}
	return true
}

func normalizeHTTPWSHeaders(headers http.Header) http.Header {
	out := headers.Clone()
	if out == nil {
		out = http.Header{}
	}
	for name := range out {
		if _, drop := httpWSVolatileHeaders[strings.ToLower(name)]; drop {
			delete(out, name)
		}
	}
	return out
}

func httpWSSessionPoolKey(
	pc *pctx.Context,
	provider Provider,
	endpointID int64,
	target string,
	headers http.Header,
	sessionIdentity string,
) string {
	auth, _ := pc.Auth()
	sum := sha256.New()
	fmt.Fprintf(sum, "user=%d\nkey=%d\nsession=%s\nprovider=%d\nendpoint=%d\ntarget=%s\n",
		auth.UserID, auth.KeyID, sessionIdentity, provider.ID, endpointID, target)
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		left, right := strings.ToLower(names[i]), strings.ToLower(names[j])
		if left != right {
			return left < right
		}
		return names[i] < names[j]
	})
	for _, name := range names {
		values := append([]string(nil), headers[name]...)
		sort.Strings(values)
		fmt.Fprintf(sum, "%s:", strings.ToLower(name))
		for _, value := range values {
			fmt.Fprintf(sum, "%s\x1f", value)
		}
		sum.Write([]byte{'\n'})
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// newUUIDv4 生成 RFC 4122 版本 4 UUID（16 字节随机 + 版本/变体位）。
func newUUIDv4() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return ""
	}
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	buffer := make([]byte, 36)
	hex.Encode(buffer[0:8], raw[0:4])
	buffer[8] = '-'
	hex.Encode(buffer[9:13], raw[4:6])
	buffer[13] = '-'
	hex.Encode(buffer[14:18], raw[6:8])
	buffer[18] = '-'
	hex.Encode(buffer[19:23], raw[8:10])
	buffer[23] = '-'
	hex.Encode(buffer[24:36], raw[10:16])
	return string(buffer)
}
