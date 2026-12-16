package upws

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/transportstats"
)

// Downgrade 是「本可走上游 WS、为什么没走成」的事实，取值域逐字对齐 Node 的
// `ProviderChainItem.downgradeReason`（src/types/message.ts:306-321）。空串表示没有降级。
//
// 为什么取值必须逐字对齐而不是自造：它是**跨语言数据契约**——仪表盘按精确值渲染降级原因，
// 自造词会让界面显示空白（与链原因词表同一条纪律）。
type Downgrade string

const (
	// DowngradeEndpointCached：端点此前明确不支持 WS 升级，短期缓存窗口内不再尝试（未发起握手）。
	DowngradeEndpointCached Downgrade = "endpoint_ws_unsupported_cached"
	// DowngradeUpgradeRejected：握手被拒（非 101，例如 401/403/404）。
	DowngradeUpgradeRejected Downgrade = "ws_upgrade_rejected"
	// DowngradeClosedBeforeFirstEvent：握手成功但首事件前连接就关了。
	DowngradeClosedBeforeFirstEvent Downgrade = "ws_closed_before_first_event"
	// DowngradeErrorPreFirstEvent：首事件前的其他错误（含写首帧失败、超时）。
	DowngradeErrorPreFirstEvent Downgrade = "ws_error_pre_first_event"
)

// 协议常量（来源：openai/codex 源码核实）。
const (
	// betaHeaderName/betaHeaderValue：`OpenAI-Beta: responses_websockets=2026-02-06`，
	// codex 无条件插入该头（常量 RESPONSES_WEBSOCKETS_V2_BETA_HEADER_VALUE）。
	betaHeaderName  = "OpenAI-Beta"
	betaHeaderValue = "responses_websockets=2026-02-06"
	// defaultOriginator 是 identity 头 `originator` 的默认值（codex 的 default_headers 恒插它）。
	defaultOriginator = "codex_cli_rs"
	// defaultUnsupportedTTL 是「端点不支持」短期缓存的出厂 TTL，对齐 Node 的 unsupported-cache。
	defaultUnsupportedTTL = 5 * time.Minute
	// maxUnsupportedEntries 是端点级短期缓存的容量上界：满载时淘汰最早到期项，避免长跑进程无限增长。
	maxUnsupportedEntries = 1024
	// defaultReadLimit 是单帧上限。coder/websocket 的默认读上限只有 32 KiB，远小于
	// 一个含思考增量的事件，不显式抬高会在长回答上静默截断连接。
	defaultReadLimit = 32 << 20
)

// wsHandshakeHeaderStrips 是**不得**带进 WS 握手的 HTTP 专用头。
//
// 它们是上一次 HTTP 形态的遗留：Content-Length/Transfer-Encoding/Accept-Encoding 描述 body 形态，
// Connection/Upgrade/Sec-WebSocket-* 由 WS 库自己写，Content-Type/Accept 对 GET 升级无语义。
// 带上它们反而会让上游把请求当成非法升级拒掉。
var wsHandshakeHeaderStrips = []string{
	"content-length",
	"transfer-encoding",
	"accept-encoding",
	"connection",
	"upgrade",
	"sec-websocket-key",
	"sec-websocket-version",
	"sec-websocket-extensions",
	"sec-websocket-protocol",
	"content-type",
	"accept",
}

// Options 是拨号层配置。超时为零时取 dial.Default* 兜底（与 HTTP 拨号同一套语义）。
type Options struct {
	ConnectTimeout  time.Duration
	HeadersTimeout  time.Duration
	BodyIdleTimeout time.Duration
	// Originator 覆盖 identity 头 `originator`；空串取 defaultOriginator。
	Originator string
	// ClientVersion 是 `User-Agent: codex_cli_rs/<ver>` 与 `version` 头的取值。
	ClientVersion string
	// UnsupportedTTL 是端点不支持缓存的有效期；零值取出厂值。
	UnsupportedTTL time.Duration
	// Now 可注入时钟（测试隔离缓存过期）。
	Now func() time.Time
	// Logger 记录降级原因；为 nil 时写 stderr（与其他包同一约定）。
	Logger *logx.Logger
}

// Dialer 是上游 WS 拨号器。并发安全：它只持有不可变配置与一把缓存锁。
type Dialer struct {
	options Options
	// alive 是 WS 静默探活节奏；测试可注入短时限，生产默认 30s/20s。
	alive wsAliveBounds

	mu sync.Mutex
	// unsupported 是「端点明确不支持 WS 升级」的短期缓存：命中即不再尝试 WS（未发起握手）。
	// 条目按需过期（读时判定），容量有界；满载时先清过期再淘汰最早到期项。
	unsupported map[string]time.Time
	// backoff 是「连续远端握手失败」的退避状态（见 handshake_backoff.go）：与 unsupported
	// 分开存放——backoff 按凭据隔离、只拦新握手，unsupported 按 URL 共享、是明确的端点事实。
	backoff map[string]*handshakeBackoffEntry
}

// New 构造拨号器。options 的零值可用。
func New(options Options) *Dialer {
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Originator == "" {
		options.Originator = defaultOriginator
	}
	if options.UnsupportedTTL <= 0 {
		options.UnsupportedTTL = defaultUnsupportedTTL
	}
	return &Dialer{
		options:     options,
		alive:       defaultWSAliveBounds(),
		unsupported: map[string]time.Time{},
		backoff:     map[string]*handshakeBackoffEntry{},
	}
}

// Request 是一次上游 WS 调用的输入。
type Request struct {
	// EndpointURL 是本打算发往该上游的 **HTTP** 端点 URL；WS URL 由它换 scheme 得出。
	//
	// 为什么从 HTTP URL 推导而不是另配一个 WS base：上游就是同一个端点换了 scheme
	// （openai/codex 的 websocket_url_for_path 只做 http→ws / https→wss，路径原样），
	// 让供应商再配一个「WS 地址」会多出一处可能与 HTTP 地址漂移的真相。
	EndpointURL string
	// Headers 是本次尝试的出站头（已含 Authorization 与供应商自定义头）。
	Headers http.Header
	// Body 是 Responses create body（未包 type 标签）。
	Body []byte
	// SessionID 非空时写入 session-id / thread-id / x-client-request-id（同一值）。
	SessionID string
	// ProviderID / EndpointID 是隔离键的一部分：不同供应商或端点即使 URL 与
	// 鉴权头相同，也不复用同一条上游连接。
	ProviderID int64
	EndpointID int64
	// NativeDelta 是接线层传入的内部分层信号（非环境开关、不经请求头）：
	// 仅在本轮复用同一入口连接上的同一上游 WS 时尝试原生 previous_response_id 增量，
	// 上游明确不支持时由本包自动降级为全量。
	NativeDelta bool
	// TurnState 是 Codex 轮次状态隔离键；仅在新建握手时携带可信值，复用既有 socket 不重握手。
	// 实际注入状态的握手只允许在同一绑定内复用，否则发帧前关闭旧连接换新并发送全量。
	TurnState *dial.TurnStateBinding
}

// Outcome 是一次上游 WS 尝试的结论。
type Outcome struct {
	// Response 非 nil 表示 WS 已建连且首事件已到，可直接当 HTTP 响应使用（Body 是 SSE 字节流）。
	Response *dial.Response
	// Attempted 为真表示真的发起过握手。为假有两种情形：端点命中不支持缓存，
	// 或同一（供应商、端点、出站凭据）组合正处于握手退避窗口内。
	//
	// 调用方**必须**用它区分留痕语义：「没尝试」不该记成「尝试过但降级」。
	Attempted bool
	// Reason 是降级原因（Attempted 为真且 Response 为 nil 时非空）。
	Reason Downgrade
	// Err 是底层错误，仅用于诊断与「上下文是否已取消」的判断，**不参与熔断记账**。
	Err error
	// Reused 为真表示本次尝试使用了连接级会话槽里已建立的上游连接。
	Reused bool
	// ConnectMS 是本次新建连接的真实握手耗时（毫秒）；复用或未发起握手时为 nil
	// （不杜撰 0）。
	ConnectMS *int
	// Uncertain 为真表示请求帧已开始发出但结果不确定（写帧或首事件失败）。
	// 调用方不得因复用或降级而重放同一请求。
	Uncertain bool
}

// EndpointEligible 报告端点当前是否值得尝试 WS（未命中「不支持」短期缓存）。
func (d *Dialer) EndpointEligible(endpointURL string) bool {
	if d == nil {
		return false
	}
	key := endpointKey(endpointURL)
	d.mu.Lock()
	defer d.mu.Unlock()
	until, ok := d.unsupported[key]
	if !ok {
		return true
	}
	if d.options.Now().Before(until) {
		return false
	}
	// 过期条目就地清理：缓存是「短期不复用」，不是一个长期黑名单。
	delete(d.unsupported, key)
	return true
}

// markUnsupported 把端点记入短期缓存（容量有界，过期项先清理）。
func (d *Dialer) markUnsupported(endpointURL string) {
	key := endpointKey(endpointURL)
	if key == "" {
		return
	}
	d.mu.Lock()
	now := d.options.Now()
	for staleKey, until := range d.unsupported {
		if !now.Before(until) {
			delete(d.unsupported, staleKey)
		}
	}
	if _, exists := d.unsupported[key]; !exists && len(d.unsupported) >= maxUnsupportedEntries {
		oldestKey := ""
		var oldestUntil time.Time
		for candidateKey, until := range d.unsupported {
			if oldestKey == "" || until.Before(oldestUntil) {
				oldestKey, oldestUntil = candidateKey, until
			}
		}
		if oldestKey != "" {
			delete(d.unsupported, oldestKey)
		}
	}
	d.unsupported[key] = now.Add(d.options.UnsupportedTTL)
	d.mu.Unlock()
}

// DialWS 建连并返回以 SSE 形态呈现的响应。
//
// 失败语义：不返回 Failure、不记账——上游 WS 走不成本身**不是供应商故障**
// （Node 明示：不切换供应商、不计入熔断器）。是否降级留痕由调用方按 Outcome 决定。
func (d *Dialer) DialWS(ctx context.Context, req Request) Outcome {
	if d == nil {
		return Outcome{Attempted: false, Reason: ""}
	}
	if !d.EndpointEligible(req.EndpointURL) {
		return Outcome{Attempted: false, Reason: DowngradeEndpointCached}
	}
	if err := ctx.Err(); err != nil {
		return Outcome{Attempted: true, Reason: DowngradeErrorPreFirstEvent, Err: err}
	}

	target, err := websocketURL(req.EndpointURL)
	if err != nil {
		return Outcome{Attempted: false, Reason: DowngradeErrorPreFirstEvent, Err: err}
	}
	headers := d.handshakeHeaders(req)
	slot := sessionSlotFromContext(ctx)
	key := identityKey(req, target, headers)

	var sock *wsSocket
	var connectMS *int
	var history *nativeSnapshot
	reused := false
	fullOnly := false
	alive := d.resolveAlive()
	if slot != nil {
		if taken, ok := slot.take(key); ok {
			if taken.sock.turnStateBinding != nil && !taken.sock.turnStateBinding.SameBinding(req.TurnState) {
				_ = taken.sock.closeNow()
			} else if taken.idleFor >= alive.quiet && alive.quiet > 0 {
				if ctx.Err() != nil {
					_ = taken.sock.closeNow()
					return Outcome{Attempted: true, Reason: DowngradeErrorPreFirstEvent, Err: ctx.Err()}
				}
				if !taken.sock.probe(ctx, alive.pong) {
					_ = taken.sock.closeNow()
					if ctx.Err() != nil {
						return Outcome{Attempted: true, Reason: DowngradeErrorPreFirstEvent, Err: ctx.Err()}
					}
				} else {
					sock = taken.sock
					history = taken.history
					fullOnly = taken.fullOnly
					reused = true
				}
			} else {
				sock = taken.sock
				history = taken.history
				fullOnly = taken.fullOnly
				reused = true
			}
		}
	}
	if sock == nil {
		// 退避只拦**新拨号**：走到这里才判定，健康存量连接的复用完全不受影响。
		backoffKey := handshakeBackoffKey(req, target)
		if !d.allowHandshake(backoffKey) {
			return Outcome{Attempted: false, Reason: DowngradeHandshakeBackoff}
		}
		dialStartedAt := time.Now()
		connectCtx, cancelConnect := context.WithTimeout(ctx, d.resolveConnectTimeout())
		dialHeader := headers
		var handshakeBinding *dial.TurnStateBinding
		if value, ok := dial.LookupTurnState(req.TurnState); ok {
			dialHeader = headers.Clone()
			if dialHeader == nil {
				dialHeader = http.Header{}
			}
			dialHeader.Set(dial.CodexTurnStateHeader, value)
			handshakeBinding = req.TurnState
		}
		dialed, resp, err := websocket.Dial(connectCtx, target, &websocket.DialOptions{
			HTTPHeader: dialHeader,
		})
		cancelConnect()
		elapsedMS := int(time.Since(dialStartedAt).Milliseconds())
		connectMS = &elapsedMS
		if err != nil {
			reason := DowngradeUpgradeRejected
			if ctx.Err() != nil {
				// 客户端已中断：这既不是端点不支持，也不值得进缓存（下次请求该照常尝试）。
				d.releaseHandshakeProbe(backoffKey)
				return Outcome{Attempted: true, Reason: DowngradeErrorPreFirstEvent, Err: ctx.Err(), ConnectMS: connectMS}
			}
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if !isLocalHandshakeError(err) && isUpgradeUnsupportedResponse(resp) {
				d.markUnsupported(req.EndpointURL)
			}
			if shouldRecordHandshakeFailure(err, resp) {
				d.recordHandshakeFailure(backoffKey)
			} else {
				d.releaseHandshakeProbe(backoffKey)
			}
			d.logDowngrade("upws.ws_handshake_rejected", req.EndpointURL, reason, err)
			return Outcome{Attempted: true, Reason: reason, Err: err, ConnectMS: connectMS}
		}
		// 握手成功即清退避：这是「单探测恢复」的收口——探通了，整条失败状态作废。
		d.recordHandshakeSuccess(backoffKey)
		dial.RecordTurnState(req.TurnState, resp)
		sock = newWSSocket(dialed, d.options.Now)
		sock.turnStateBinding = handshakeBinding
	}
	conn := sock.conn
	conn.SetReadLimit(defaultReadLimit)

	reader := &frameReader{
		sock:            sock,
		alive:           alive,
		ctx:             ctx,
		headersTimeout:  d.resolveHeadersTimeout(),
		bodyIdleTimeout: d.resolveBodyIdleTimeout(),
		slot:            slot,
		key:             key,
		nativeFullOnly:  fullOnly,
	}
	reader.setStop(context.AfterFunc(ctx, func() {
		reader.mu.Lock()
		reader.readFailed = true
		reader.mu.Unlock()
		_ = reader.closeNow()
	}))

	effectiveBody := req.Body
	deltaAttempted := false
	if req.NativeDelta {
		if reused && history != nil && !fullOnly {
			delta, base, used, reason := buildNativeDelta(req.Body, history)
			reader.native = base
			if used {
				effectiveBody = delta
				deltaAttempted = true
				d.logNativeDelta("delta", "", len(delta), req.ProviderID)
			} else {
				d.logNativeDelta("full", reason, len(req.Body), req.ProviderID)
			}
		} else if fullOnly {
			d.logNativeDelta("full", "previous_response_id_unsupported", len(req.Body), req.ProviderID)
		} else {
			base, reason := parseNativeBase(req.Body)
			reader.native = base
			if reused && reason == "" {
				reason = "no_history"
			}
			d.logNativeDelta("full", reason, len(req.Body), req.ProviderID)
		}
	}

	frame, err := createFrame(effectiveBody)
	sent := false
	if err == nil {
		sent = true
		err = d.writeWSFrame(ctx, conn, frame)
	}
	if err == nil {
		var first []byte
		first, err = reader.prime()
		if err == nil && deltaAttempted {
			if reason, unsupported := nativeDeltaRejectionReason(first); reason != "" {
				if unsupported {
					reader.markNativeFullOnly()
				}
				d.logNativeDelta("miss", reason, len(req.Body), req.ProviderID)
				err = d.recoverNativeDeltaFull(ctx, conn, reader, req.Body)
			}
		}
	}
	if err != nil {
		_ = reader.Close()
		if ctx.Err() != nil {
			return Outcome{
				Attempted: true, Reason: DowngradeErrorPreFirstEvent, Err: ctx.Err(),
				Reused: reused, ConnectMS: connectMS, Uncertain: sent,
			}
		}
		reason := DowngradeErrorPreFirstEvent
		if isCleanClose(err) {
			reason = DowngradeClosedBeforeFirstEvent
		}
		if !reused {
			d.logDowngrade("upws.ws_failed_before_first_event", req.EndpointURL, reason, err)
		}
		return Outcome{
			Attempted: true, Reason: reason, Err: err,
			Reused: reused, ConnectMS: connectMS, Uncertain: sent,
		}
	}

	return Outcome{
		Attempted: true,
		Response: &dial.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK (websocket)",
			Header:     syntheticSSEHeader(),
			Proto:      "WS",
			Body:       reader,
		},
		Reused:    reused,
		ConnectMS: connectMS,
	}
}

// handshakeHeaders 组装握手头：出站头为底，删掉 HTTP 专用头，再补 WS 身份头。
func (d *Dialer) handshakeHeaders(req Request) http.Header {
	header := req.Headers.Clone()
	if header == nil {
		header = http.Header{}
	}
	for _, name := range wsHandshakeHeaderStrips {
		header.Del(name)
	}
	for name := range header {
		if strings.EqualFold(name, dial.CodexTurnStateHeader) {
			delete(header, name)
		}
	}
	header.Set(betaHeaderName, betaHeaderValue)
	if header.Get("originator") == "" {
		header.Set("originator", d.options.Originator)
	}
	if version := strings.TrimSpace(d.options.ClientVersion); version != "" {
		// `version` 与 User-Agent 同源：chatgpt.com 侧会检查身份头，缺了直接 403。
		if header.Get("User-Agent") == "" {
			header.Set("User-Agent", defaultOriginator+"/"+version)
		}
		if header.Get("version") == "" {
			header.Set("version", version)
		}
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = firstNonEmpty(header.Get("session-id"), header.Get("thread-id"))
	}
	if sessionID != "" {
		header.Set("session-id", sessionID)
		header.Set("thread-id", sessionID)
		header.Set("x-client-request-id", sessionID)
	}
	return header
}

func (d *Dialer) resolveConnectTimeout() time.Duration {
	return resolveTimeout(d.options.ConnectTimeout, dial.DefaultConnectTimeout)
}

func (d *Dialer) writeWSFrame(ctx context.Context, conn *websocket.Conn, frame []byte) error {
	return writeWSMessage(ctx, conn, frame, d.resolveHeadersTimeout(), defaultWSWritePolicy())
}

func (d *Dialer) recoverNativeDeltaFull(ctx context.Context, conn *websocket.Conn, reader *frameReader, body []byte) error {
	reader.resetBeforeFirstEvent()
	fullFrame, err := createFrame(body)
	if err != nil {
		return err
	}
	if err := d.writeWSFrame(ctx, conn, fullFrame); err != nil {
		return err
	}
	_, err = reader.prime()
	return err
}

func (d *Dialer) logNativeDelta(outcome, reason string, size int, providerID int64) {
	transportstats.RecordNativeDelta(outcome)
	if d.options.Logger == nil {
		return
	}
	fields := map[string]any{
		"outcome":     outcome,
		"bytes":       size,
		"provider_id": providerID,
	}
	if reason != "" {
		fields["reason"] = reason
	}
	d.options.Logger.Debug("upws.ws_native_delta", fields)
}

func (d *Dialer) resolveHeadersTimeout() time.Duration {
	return resolveTimeout(d.options.HeadersTimeout, dial.DefaultHeadersTimeout)
}

func (d *Dialer) resolveBodyIdleTimeout() time.Duration {
	return resolveTimeout(d.options.BodyIdleTimeout, dial.DefaultBodyIdleTimeout)
}

func (d *Dialer) resolveAlive() wsAliveBounds {
	bounds := d.alive
	if bounds.quiet <= 0 {
		bounds.quiet = defaultWSQuiet
	}
	if bounds.pong <= 0 {
		bounds.pong = defaultWSPongWait
	}
	return bounds
}

func resolveTimeout(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func (d *Dialer) logDowngrade(event, endpointURL string, reason Downgrade, err error) {
	if d.options.Logger == nil {
		return
	}
	// 端点 URL 先脱敏：供应商地址里可能带凭据（与拨号层同一口径）。
	d.options.Logger.Warn(event, map[string]any{
		"endpoint_url": dial.RedactURL(endpointURL),
		"reason":       string(reason),
		"error":        err.Error(),
	})
}

// websocketURL 把 HTTP 端点 URL 换成 WS URL（scheme 换、路径与查询原样）。
func websocketURL(raw string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("upws: 端点 URL 无法解析: %w", err)
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http":
		parsed.Scheme = "ws"
	case "https":
		parsed.Scheme = "wss"
	case "ws", "wss":
		// 已是 WS 形态：原样返回（与 openai/codex 的 websocket_url_for_path 一致）。
	default:
		return "", fmt.Errorf("upws: 端点 scheme %q 不支持 WS 升级", parsed.Scheme)
	}
	if parsed.Host == "" {
		return "", errors.New("upws: 端点 URL 缺少主机")
	}
	return parsed.String(), nil
}

// syntheticSSEHeader 是合成响应的 headers：让下游按流式处理（与 HTTP 路径同形）。
func syntheticSSEHeader() http.Header {
	header := http.Header{}
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-cache")
	return header
}

// endpointKey 归一化端点 URL 作为缓存键（忽略尾部斜杠差异）。
func endpointKey(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// isCleanClose 判定错误是否为「对端正常关闭」（1000/1001 之外都算异常）。
func isCleanClose(err error) bool {
	var closeErr websocket.CloseError
	if !errors.As(err, &closeErr) {
		return false
	}
	return closeErr.Code == websocket.StatusNormalClosure || closeErr.Code == websocket.StatusGoingAway
}

// isUpgradeUnsupportedResponse 判定握手响应是否明确拒绝 WS 升级且与凭据无关。
func isUpgradeUnsupportedResponse(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusUpgradeRequired, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

// isLocalHandshakeError 判定握手前的本地请求构造错误（例如鉴权头含非法字符）：
// 它只说明本次请求的头不合法，不代表端点不支持 WS，不能写入端点级负缓存污染其他渠道。
func isLocalHandshakeError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "invalid header")
}
