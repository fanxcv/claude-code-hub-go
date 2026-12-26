package forward

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/rectify"
)

// 计划构造阶段的可判别错误。
var (
	// ErrNoUpstreamURL 表示供应商与端点都没有可用基址。
	ErrNoUpstreamURL = errors.New("forward: 供应商与端点都没有上游基址")
	// ErrUnsupportedProviderType 表示该供应商类型不在三线矩阵内（当前为 gemini 系）。
	ErrUnsupportedProviderType = errors.New("forward: 供应商类型不支持转发")
	// ErrInvalidRequestPath 表示客户端路径非法（空或非绝对路径）。
	ErrInvalidRequestPath = errors.New("forward: 客户端路径非法")
	// ErrInvalidBody 表示请求正文不是合法 JSON 对象，无法做模型改写。
	ErrInvalidBody = errors.New("forward: 请求正文不是合法 JSON 对象")
	// ErrMissingMethod 表示请求方法为空。
	ErrMissingMethod = errors.New("forward: 请求方法为空")
	// ErrStatefulConversion 是「状态型字段跨协议线无承载位」的 sentinel。
	//
	// 为什么是 fail-closed 而不是记损继续：丢的不是可降级的约束，而是**上一次上下文的引用**
	// （previous_response_id / conversation）或**客户端显式要求的落库语义**（store:true）。
	// 静默继续时上游只能用一个缺了历史的对话作答，客户端拿到的是「形状正确但答非所问」的 200
	// ——比一个 400 难查得多（对齐 new-api 在 Responses→Chat 上的显式报错）。
	ErrStatefulConversion = errors.New("forward: 状态型字段在跨协议转换下无法承载")
)

// StatefulConversionError 携带具体的冲突字段名，供响应侧写出可自查的文案。
//
// 字段名必须到手：客户端要能据此自救（把历史放进 input，或改走同协议供应商），
// 而不是只看到一个「请求无效」。
type StatefulConversionError struct {
	Field string
}

func (e *StatefulConversionError) Error() string {
	return ErrStatefulConversion.Error() + ": " + e.Field
}

// Is 让 errors.Is(err, ErrStatefulConversion) 成立（否则调用方只能做类型断言）。
func (e *StatefulConversionError) Is(target error) bool { return target == ErrStatefulConversion }

// Provider 是转发视角的供应商投影。
//
// 字段集只覆盖转发所需：鉴权、基址、端点、客户端 IP 保留、自定义头、重试上限、非流式总超时、
// 模型重定向。参数覆写所需的各线私有配置不在其中——它由 OverrideApplier 实现自行取用。
type Provider struct {
	ID   int64
	Name string
	Type convert.ProviderType
	// Key 是上游密钥。绝不写入日志、错误文案或调试工件。
	Key string
	// URL 是供应商基址；为空时只能用端点 URL。
	URL string
	// Endpoints 是该供应商的端点候选，按尝试顺序排列；为空时只用 URL。
	Endpoints []Endpoint
	// PreserveClientIP 决定是否向该供应商透传客户端 IP 头。
	PreserveClientIP bool
	// CustomHeaders 是供应商级静态请求头。
	CustomHeaders map[string]string
	// MaxRetryAttempts 是当前供应商的重试上限；nil 表示用 Limits.DefaultMaxRetryAttempts。
	MaxRetryAttempts *int
	// RequestTimeoutNonStreamingMS 是本次尝试的总超时（含读体）；0 表示不限。
	RequestTimeoutNonStreamingMS int
	// FirstByteTimeoutStreamingMS 是流式请求的首字节阈值；超过后启动竞速候选。
	// 0 表示不启动（仅测试与非竞速场景）。
	FirstByteTimeoutStreamingMS int
	// ModelRedirects 是供应商级模型重定向规则（数组形态或旧的 map 形态）。
	ModelRedirects json.RawMessage
	// LimitConcurrentSessions 是该供应商的并发会话上限（providers.limit_concurrent_sessions）；
	// 0 表示不限。转发层只把它原样交给并发名额缝（Deps.ProviderInFlight），不自作判定。
	LimitConcurrentSessions int

	// 以下列是**供应商级参数覆写偏好**（Node 的 provider.codex*/anthropic*/gemini* 族）。
	//
	// 为什么放在这里而不是让覆写实现自己查库：Node 施加覆写时用的就是它已经读出来的那行
	// 供应商对象（`provider.codexReasoningEffortPreference` 等），没有第二次查询；选路已经
	// 读过的同一行直接带过来，避免每次尝试多打一次库。
	//
	// 取值约定：空串与 `inherit`（DB 里两种形态都有）都表示「遵循客户端」。
	CacheTTLPreference                string
	CodexReasoningEffortPreference    string
	CodexReasoningSummaryPreference   string
	CodexTextVerbosityPreference      string
	CodexParallelToolCallsPreference  string
	CodexImageGenerationPreference    string
	CodexServiceTierPreference        string
	AnthropicMaxTokensPreference      string
	AnthropicThinkingBudgetPreference string
	// AnthropicAdaptiveThinking 是 jsonb 原文：写侧历史上无 schema 校验，故保留原文
	// 由覆写实现按 Node 的字段口径逐项读（解析失败视同未配置）。
	AnthropicAdaptiveThinking    json.RawMessage
	GeminiGoogleSearchPreference string
}

// Endpoint 是一个上游端点候选。
type Endpoint struct {
	ID    int64
	URL   string
	Label string
}

// ClientRequest 是构造计划所需的入站事实。
//
// Body 必须是最多被读一次的正文快照：调用方在入口读出后交给本包，本包不再回读上游或客户端。
type ClientRequest struct {
	Method string
	Path   string
	// Query 是客户端原始查询串（不含 "?"）。
	//
	// 为何单独一个字段：pctx 只持有 URL.Path，而 Node 拼上游 URL 时用的是整个 requestUrl
	// （`?alt=sse` 这类查询是上游选择 SSE 形状的开关，丢了就静默变成非流式响应）。
	Query   string
	Headers http.Header
	// Format 是客户端入站格式（claude/openai/response/gemini）。
	Format convert.ClientFormat
	// Model 是当前生效的模型名（用于匹配模型重定向规则）。
	Model string
	// Body 是客户端协议的 JSON 正文快照；HasBody 为假时为空。
	Body []byte
	// HasBody 为真表示存在正文。
	HasBody bool
	// MultipartBody 为真表示正文是 multipart 图片请求，不参与协议转换。
	MultipartBody bool
	// GatewayInjectedBodyFields 是网关注入（客户端原文里没有）的正文顶层字段名。
	//
	// 跨线转换会把它们当成客户端声明的约束逐条记进损失台账，而客户端压根没给过这些字段
	// （见 pctx.AddGatewayInjectedBodyField 与 convert.ConvertCtx.GatewayInjectedBodyFields）。
	GatewayInjectedBodyFields []string
	// UserID / KeyID 是轮次状态隔离所需的归属事实；仅用于内存摘要，不落盘、不输出。
	UserID int64
	KeyID  int64
	// Turn 是客户端显式声明的 thread/turn 标识；仅用于轮次状态隔离，不输出。
	Turn ClientTurnMetadata
}

// PlanInput 是编译一次上游请求的全部输入。
type PlanInput struct {
	Client ClientRequest
	Target Target
	// ConversionEnabled 为真才允许跨协议转换（对应 provider.protocol_conversion_enabled）。
	ConversionEnabled bool
	// Overrides 为 nil 时不做供应商级参数覆写。
	Overrides OverrideApplier
	// CacheTTL1h 为真时补齐 anthropic-beta 的 1h 缓存标记。
	CacheTTL1h bool
	// ClientUserAgent / FilteredUserAgent / UserAgentModified 决定 codex 供应商的出站 User-Agent。
	ClientUserAgent   string
	FilteredUserAgent string
	UserAgentModified bool
	// Shared 非 nil 时复用本次请求内与候选无关的转换产物（见 PlanShared）；nil 表示每次现算。
	//
	// 只有竞速会传它：一路请求的多个 attempt 才会同时需要同一份产物。
	Shared *PlanShared
	// WSRawResponses 为真表示本次计划仅用于 WS 握手：在客户端为 Responses 协议、
	// 开启协议转换准入且供应商类型为 openai-compatible 时跳过 Responses→Chat 转换，
	// 输出 Responses 原始协议计划。生产路径不在正常 BuildPlan 传入它，而是由 wsAttempt
	// 在具备 WS 资格时按原正常计划的入参临时派生，原计划保持不变用于 HTTP 回落。
	WSRawResponses bool
}

// Target 是本次尝试的目标（供应商 + 端点）。
type Target struct {
	Provider Provider
	Endpoint Endpoint
}

// OverrideApplier 施加供应商级参数覆写。
//
// 实现按供应商类型分派，只改自己那条协议线的字段；protocol 是被传入正文的实际协议线，
// 调用方保证只在字段名对得上时调用。
type OverrideApplier interface {
	Apply(provider Provider, protocol convert.WireProtocol, body []byte) ([]byte, error)
}

// OverrideAuditSource 由 OverrideApplier 实现**额外**提供：把本次 Apply 产生的审计条目
// 交回计划（Node 的 `provider_parameter_override` 与 `gemini_google_search_override`）。
//
// 为什么是可选接口而不是改 OverrideApplier 的签名：覆写按供应商类型分派，审计只属于其中
// 若干分支；改签名会让「不产生审计」的实现也得造一个空返回值，并打断既有测试里那些
// 只关心正文改写的假实现。
type OverrideAuditSource interface {
	OverrideAuditEntries() []map[string]any
}

// CodexServiceTierSource 由 OverrideApplier 实现**额外**提供：本次覆写后出站正文里的
// codex service_tier（供 x-codex-routing-hint 拼接 tier）。
type CodexServiceTierSource interface {
	CodexServiceTier() string
}

// CacheTTLResolver 由 OverrideApplier 实现**额外**提供：本次请求解析出的缓存 TTL。
//
// 为什么必须由覆写实现提供：TTL 的解析（密钥偏好 ?? 供应商偏好，forwarder.ts:774）与正文里的
// `cache_control.ttl` 是同一个决定的两半，另一半是出站 `anthropic-beta` 头（forwarder.ts:8829）。
// 两处各解析一次迟早分叉：正文写了 1h、头没补依赖标记，上游会按 5m 缓存。
type CacheTTLResolver interface {
	ResolvedCacheTTL(provider Provider) string
}

// ModelRedirect 是一次生效的模型重定向。
type ModelRedirect struct {
	Original string
	Target   string
	// Rule 是命中的匹配类型（exact/prefix/suffix/contains/regex）。
	Rule string
	// Source 是命中规则的源模式（如 `claude-*`）。链上要按 Node 的 matchedRule.source
	// 逐字落库，故必须留到落链时刻——只有 Target 无法还原「是哪条规则命中的」。
	Source string
}

// Plan 是编译好的上游请求。
type Plan struct {
	Method  string
	URL     string
	Headers http.Header
	// Body 是发往上游的正文，至多一份；nil 表示无正文或正文仍是分段形态（见 parts）。
	Body []byte
	// ContentLength 为 -1 表示长度未知。
	ContentLength int64
	// parts 是正文的**分段**形态（模型名改写的产物）：与 Body 互斥，各段引用入参切片。
	// 出站时由 Request 交给拨号层；确实需要连续字节的读取方走 MaterializedBody。
	parts *bodyParts

	// planInput 是构造本计划的入参，供 wsAttempt 在不改动原计划的前提下按需派生临时 WS 计划。
	planInput *PlanInput

	// Protocol 是本次正文实际所属的协议线（转换生效时为目标线，否则为客户端线）。
	Protocol convert.WireProtocol
	// Conversion 非 nil 表示本次尝试施加了协议转换。
	Conversion *convert.ConversionPlan
	// ConversionLoss 是转换过程中的损失集合（仅转换生效时有值）。
	ConversionLoss *convert.LossReport
	// ConversionFallback 为真表示计划要求转换，但转换失败后按 Node 语义回退为原生直通。
	ConversionFallback bool
	// ConversionFailure 非 nil 表示本次**本来要转换但失败了**，承载失败事实（协议对 + 阶段 + 原因）。
	//
	// 它与 Conversion / ConversionFallback 的关系：
	//   - 转换成功：Conversion 非 nil、ConversionFailure 为 nil；
	//   - 转换失败：Conversion 为 nil、ConversionFailure 非 nil（ConversionFallback 视阶段而定）；
	//   - 压根不需要转换（原生同协议）：三者皆空，此时**不得**写失败条目。
	//
	// 为什么必须单独留这个事实：Node 与我们一样静默回退，但用户要能查出「转换失败在哪」——
	// 而失败原因在既有实现里被直接丢弃（见 plan.go 转换分支），故这里保留到落库时刻。
	ConversionFailure *convert.ConversionFailure
	// ToolNameRestore 是「上游可接受名 -> 客户端原名」的逆转表（转换生效且确有改写时非空）。
	//
	// 响应侧要拿它把上游回显的规范化工具名还原成客户端原名：客户端要用原名去自己的工具表里
	// 路由，收到改写过的名字就找不到工具（对应 Node 的 session.protocolToolNameRestore）。
	ToolNameRestore map[string]string
	// Redirect 非 nil 表示本次尝试改写了模型名。
	Redirect *ModelRedirect
	// ClientStream 表示客户端请求了流式输出（正文里的 stream 标记）。
	// 它是流式路径判定「该不该按流处理」的一个依据：有些上游不声明 SSE Content-Type
	// 却返回流，只看 MIME 会把它们误归为非流式。
	ClientStream bool
	// UnaryCompactBridge 表示旧 unary compact 已适配为同一上游的触发式 Responses 请求。
	UnaryCompactBridge bool
	// compactKept 是桥接响应还原时要保留的原始 user 消息。
	compactKept []json.RawMessage
	// RequestTimeout 是本次尝试的总超时；0 表示不限。
	RequestTimeout time.Duration
	// LimitConcurrentSessions 是本次尝试所用供应商的并发会话上限（0 表示不限）。
	//
	// 为何由计划携带而不是让拨号层回查：上限来自选路已经读过的那一行供应商
	// （见 dataplane 的 candidateSource.fromStore），逐尝试回查会把热路径变成「每次尝试一次 SQL」。
	LimitConcurrentSessions int
	// OverrideSpecialSettings 是本次尝试中供应商级参数覆写产生的审计条目
	// （Node 的 provider_parameter_override / gemini_google_search_override）。
	//
	// 它与整流器条目走同一条终态追加通道（见 dataplane 的 specialSettingsAppendEntries）：
	// 产生在尝试循环里（每次尝试重算），但只有到终态才落库。
	OverrideSpecialSettings []map[string]any
	// turnState 是 Codex 轮次状态的隔离键；nil 表示本计划不启用该状态。
	turnState *dial.TurnStateBinding
}

// Request 把计划转换为拨号层请求。
//
// 正文以 reader 形式交出：分段形态给一个可 Seek 的分段 reader（dial 的 rewindBody 要求
// 可回放），单切片形态仍是同一份切片，都不复制第二份正文。
func (p *Plan) Request() dial.Request {
	headers := p.Headers
	if p.turnState != nil {
		if state, ok := dial.LookupTurnState(p.turnState); ok {
			headers = headers.Clone()
			if headers == nil {
				headers = http.Header{}
			}
			headers.Set(dial.CodexTurnStateHeader, state)
		}
	}
	req := dial.Request{
		Method:        p.Method,
		URL:           p.URL,
		Headers:       headers,
		ContentLength: p.ContentLength,
		TurnState:     p.turnState,
	}
	switch {
	case p.parts != nil:
		// 局部取出各段：MaterializedBody 会把 p.parts 置空，闭包不该跟着变。
		segments, length := p.parts.segments, int64(p.parts.length)
		req.Body = &bodyPartsReader{parts: segments, length: length}
		// 307/308 要带体重放，每次给一份从头开始的新 reader（重定向时旧 reader 已读完）。
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(&bodyPartsReader{parts: segments, length: length}), nil
		}
	case p.Body != nil:
		req.Body = bytes.NewReader(p.Body)
	}
	return req
}

// BuildPlan 把「客户端请求 + 供应商 + 端点」编译成上游请求计划。
//
// 覆盖顺序与 forwarder.ts 一致：路径映射 → 正文转换 → 模型重定向 → 参数覆写 → 出站 headers。
// 任一环节都不复制第二份正文：转换结果直接取代原切片，覆写结果直接取代转换结果。
func BuildPlan(in PlanInput) (*Plan, error) {
	if in.Client.Method == "" {
		return nil, ErrMissingMethod
	}
	if in.Client.Path == "" || !strings.HasPrefix(in.Client.Path, "/") {
		return nil, fmt.Errorf("%w: %q", ErrInvalidRequestPath, in.Client.Path)
	}

	provider := in.Target.Provider
	isGemini := IsGeminiProviderType(provider.Type)
	baseURL := strings.TrimSpace(in.Target.Endpoint.URL)
	if baseURL == "" {
		baseURL = strings.TrimSpace(provider.URL)
	}
	if baseURL == "" && isGemini {
		// Node 的降级顺序末档：gemini 系供应商未配 url 时用官方端点
		// （forwarder.ts:3402-3407 的 `provider.url || GEMINI_PROTOCOL.*_ENDPOINT`）。
		baseURL = GeminiDefaultEndpoint(provider.Type)
	}
	if baseURL == "" {
		return nil, fmt.Errorf("%w: provider#%d", ErrNoUpstreamURL, provider.ID)
	}

	// Gemini 系供应商走原生透传，不进协议矩阵（见 buildGeminiPassthroughPlan）。
	if isGemini {
		return buildGeminiPassthroughPlan(in, baseURL)
	}

	// 客户端方言不在三线矩阵内（如 gemini 系）且供应商也不是 gemini：语料里这类组合恒
	// incompatible，选路层已把供应商排除。这里再狐一层——否则会把 gemini 方言的正文
	// 原样发到 anthropic/openai 端点上，上游只会给一个难查的 400（静默错误的请求）。
	if in.Client.Format != "" {
		if _, ok := convert.ProtocolOfClientFormat(in.Client.Format); !ok {
			return nil, fmt.Errorf(
				"%w: 客户端方言 %s 无对应协议线（供应商类型 %s）",
				ErrUnsupportedProviderType, in.Client.Format, provider.Type,
			)
		}
	}

	targetProtocol, ok := convert.ResolveTargetProtocol(in.Client.Format, provider.Type)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedProviderType, provider.Type)
	}
	rawResponses := in.WSRawResponses && in.ConversionEnabled && !in.Client.MultipartBody &&
		in.Client.Format == convert.FormatResponse && provider.Type == convert.ProviderOpenAICompatible
	if rawResponses {
		targetProtocol = convert.ProtocolOpenAIResponses
	}

	plan := &Plan{
		Method:       strings.ToUpper(in.Client.Method),
		Protocol:     targetProtocol,
		Headers:      http.Header{},
		planInput:    &in,
		ClientStream: ClientStreamRequestedFor(in.Client.Path, in.Client.Query, in.Client.Body),
		// 并发名额缝的唯一输入：见 Provider.LimitConcurrentSessions 与 Deps.ProviderInFlight。
		LimitConcurrentSessions: provider.LimitConcurrentSessions,
	}
	if provider.RequestTimeoutNonStreamingMS > 0 {
		plan.RequestTimeout = time.Duration(provider.RequestTimeoutNonStreamingMS) * time.Millisecond
	}

	// 1) 转换计划：multipart 图片请求、未开启转换的供应商与仅用于 WS 握手的原始 Responses
	// 计划一律原生直通（对齐 Node 的拒绝语义）。
	if in.ConversionEnabled && !in.Client.MultipartBody && !rawResponses {
		plan.Conversion = convert.PlanConversion(in.Client.Format, provider.Type, true)
	}

	// 2) 路径映射：转换生效时按目标线解析；解析不出即整次放弃（Node 的 fail-closed）。
	pathname := in.Client.Path
	if plan.Conversion != nil {
		resolved, ok := convert.ResolveUpstreamPath(plan.Conversion.TargetProtocol, in.Client.Path)
		if !ok {
			// 失败也要留事实（用户要能查「为何这次没转换」）：记下协议对、阶段与客户端路径。
			plan.ConversionFailure = &convert.ConversionFailure{
				ClientProtocol: plan.Conversion.ClientProtocol,
				TargetProtocol: plan.Conversion.TargetProtocol,
				Phase:          convert.PhasePathResolution,
				Reason: fmt.Sprintf(
					"目标协议线 %s 下无 %s 对应的上游端点（Node 的 fail-closed：放弃转换而非把未转换请求发到转换后的端点）",
					plan.Conversion.TargetProtocol, in.Client.Path,
				),
				// 与原文一致：路径解析失败不置 ConversionFallback（Node 的 fail-closed 语义），
				// 但请求仍以客户端原路径原生直通继续，故对「是否回退」如实记真。
				Fallback: true,
			}
			plan.Conversion = nil
		} else {
			pathname = resolved
		}
	}

	url, err := dial.BuildUpstreamURLWithQuery(baseURL, pathname, in.Client.Query)
	if err != nil {
		return nil, fmt.Errorf("forward: 构造上游 URL 失败: %w", err)
	}
	plan.URL = url

	// 3) 模型重定向：规则匹配置空表示不改写。
	redirect, err := resolveModelRedirect(in.Client.Model, provider.ModelRedirects)
	if err != nil {
		return nil, err
	}
	plan.Redirect = redirect
	// 重定向目标名参与转换产物的编码键（见 plan_shared.go 的 encodeKey）：模型重定向是供应商级的，
	// 同一场竞速里同协议的两个候选可以指向不同目标名，故只有协议线做键是不够的。
	redirectTo := ""
	if redirect != nil {
		redirectTo = redirect.Target
	}

	// 4) 正文：转换（含模型改写）在前，供应商覆写最后。整个过程只保留一份正文。
	body := in.Client.Body
	switch {
	case !in.Client.HasBody:
		body = nil
	case plan.Conversion != nil:
		product := in.Shared.conversion(in.Client, plan.Conversion, redirectTo)
		if product.rejected != nil {
			return nil, product.rejected
		}
		if product.failure != nil {
			// Node 语义：转换不可用时退回原生直通，而不是把未转换正文发到目标端点上。
			// 回退语义不变；此处只额外**保留失败事实**（原因文本在落库前脱敏），
			// 否则排障时无法区分「没转换」与「转换失败」。
			recordBodyConversionFailure(plan, product.failure.Error())
			break
		}
		body = product.body
		plan.ConversionLoss = product.loss
		plan.ToolNameRestore = product.restore
	}
	// 模型改写必须在**最终正文**上做（不得因「本次发生了转换」而跳过）：
	//
	// Node 的顺序是 `ModelRedirector.apply`（forwarder.ts:3284，**就地**改 `session.request.message.model`
	// 并重建 buffer）**先于**协议转换（forwarder.ts:3749 才快照/编码），故转换产出的目标方言正文里带的
	// 已经是重定向目标名，且只造一份正文。
	//
	// 分工：转换路的改写已在编码前写进枢纽请求（见 plan_shared.go 的 encodeConvertedBody，
	// 逐 (协议线, 目标名) 复制的是请求结构而不是正文），这里只负责 native 路与转换失败回退路
	// ——那两条都**没有树**，只能在字节上定位顶层 model。
	//
	// 历史缺陷：这里曾写 `plan.Conversion == nil && …`，于是**凡发生转换的请求都不改写**——上游收到的是
	// 客户端别名，凡「跨协议 + 配了 model_redirects」的供应商必 400/404（矩阵台 model 模式 3/9 的真因）。
	//
	// 为什么产出**分段**而不是一整片：入参正文被竞速的多个 attempt 共享（各候选的重定向目标可以不同），
	// 就地改写会串线；复制一整篇则让同一份正文在堆上同时三份。分段零拷贝，且只在后面某一步确实要
	// **重新序列化**正文时才需先落地——那两个步骤会按自己的转义形态重写 model 值（见 body_parts.go）。
	pendingModel := redirect != nil && plan.Conversion == nil && body != nil
	if pendingModel && (overridesMayRewriteBody(in.Overrides, provider, plan.Protocol) ||
		chatUsageOptionApplies(provider.Type, pathname)) {
		rewritten, err := rewriteModelField(body, redirect.Target)
		if err != nil {
			return nil, err
		}
		if rewritten != nil {
			body = rewritten.materialize()
		}
		pendingModel = false
	}
	if in.Overrides != nil && body != nil {
		applied, err := in.Overrides.Apply(provider, plan.Protocol, body)
		if err != nil {
			return nil, fmt.Errorf("forward: 供应商参数覆写失败: %w", err)
		}
		body = applied
		// 审计与正文同源：条目在 Apply 里随改写一起决定，这里紧接着取回（下次尝试会覆盖）。
		if source, ok := in.Overrides.(OverrideAuditSource); ok {
			plan.OverrideSpecialSettings = source.OverrideAuditEntries()
		}
	}
	// 缓存 TTL 的一头一尾：正文里的 cache_control.ttl 由上一步写，出站 anthropic-beta 头在这里补。
	// 两者取同一个解析结果，故不依赖调用方是否单独设过 PlanFacts.CacheTTL1h。
	cacheTTL1h := in.CacheTTL1h
	if in.Overrides != nil {
		if resolver, ok := in.Overrides.(CacheTTLResolver); ok && resolver.ResolvedCacheTTL(provider) == "1h" {
			cacheTTL1h = true
		}
	}
	// include_usage 补齐：Node 把它放在供应商覆写与 final-phase 过滤器之后（forwarder.ts:3743），
	// 是 chat 线出站正文的一处改写（见 openai_chat_usage_options.go；其后还有空参数归一）。
	// 转换产物已补齐；只有原生、回退或供应商可能覆写正文时才需按最终出站路径检查。
	if body != nil && (plan.Conversion == nil || overridesMayRewriteBody(in.Overrides, provider, plan.Protocol)) {
		completed, _ := applyOpenAIChatStreamUsageOption(body, provider.Type, pathname)
		body = completed
	}
	// 空参数归一：native 路（无转换）时，把该线正文里 tool 调用的空参数 `"arguments":""` 改成规范
	// 无参形态 `"{}"`。chat 线改 messages[].tool_calls[].function 的 arguments
	// （见 rectify.NormalizeChatEmptyToolArgs 的「为什么」）。
	//
	// 为什么在**这里**：它必须是正文的最后一步，否则会被后续改写覆盖。
	// 为什么只做 native：跨协议路在编解码器里（convert/codec_chat.go）已归一，重复处理无意义。
	if plan.Conversion == nil && plan.Protocol == convert.ProtocolOpenAIChat && body != nil {
		body = rectify.NormalizeChatEmptyToolArgs(body)
	}
	// 空参数归一：native 路（无转换）且目标线为 openai-responses 时，把 input[] 里 function_call 的
	// `"arguments":""` 改成规范无参形态 `"{}"`（见 rectify.NormalizeResponsesEmptyToolArgs 的「为什么」）。
	//
	// 为什么在**这里**：它必须是正文的最后一步，否则会被后续改写覆盖。
	// 为什么只做 native：跨协议路在编解码器里（convert/codec_responses.go）已归一，重复处理无意义。
	if plan.Conversion == nil && plan.Protocol == convert.ProtocolOpenAIResponses && body != nil {
		body = rectify.NormalizeResponsesEmptyToolArgs(body)
	}
	// 旧 unary compact 的触发式桥接只在已确认能力时改写；其余情况保持原生透传。
	if plan.Conversion == nil && unaryCompactBridgeEligible(in, plan, redirect) {
		bridgeBody := body
		if pendingModel {
			rewritten, rewriteErr := rewriteModelField(body, redirect.Target)
			if rewriteErr != nil {
				return nil, rewriteErr
			}
			if rewritten != nil {
				bridgeBody = rewritten.materialize()
			}
		}
		if adapted, kept, ok := adaptUnaryCompactBridgeBody(bridgeBody); ok {
			if bridgeURL, urlErr := dial.BuildUpstreamURLWithQuery(baseURL, "/v1/responses", in.Client.Query); urlErr == nil {
				body = adapted
				plan.URL = bridgeURL
				plan.UnaryCompactBridge = true
				plan.compactKept = kept
				pendingModel = false
			}
		}
	}
	// 模型改写落到定稿正文上（分段，零拷贝）。走到这里意味着正文没被任何**重新序列化**的步骤
	// 改过：空参数归一只做互不重叠的字节区间替换，与改写可交换，先后不影响出站字节。
	var parts *bodyParts
	if pendingModel {
		rewritten, err := rewriteModelField(body, redirect.Target)
		if err != nil {
			return nil, err
		}
		parts = rewritten
	}
	plan.parts = parts
	plan.Body = body
	plan.ContentLength = int64(len(body))
	if parts != nil {
		plan.Body = nil
		plan.ContentLength = int64(parts.length)
	}

	// 5) 出站 headers 最后构造：它依赖最终基址。
	finalModel := in.Client.Model
	if redirect != nil {
		finalModel = redirect.Target
	}
	codexTier := ""
	if source, ok := in.Overrides.(CodexServiceTierSource); ok {
		codexTier = source.CodexServiceTier()
	}
	plan.Headers = BuildUpstreamHeaders(HeaderInput{
		ClientHeaders:     in.Client.Headers,
		Provider:          provider,
		BaseURL:           baseURL,
		CacheTTL1h:        cacheTTL1h,
		ClientUserAgent:   in.ClientUserAgent,
		FilteredUserAgent: in.FilteredUserAgent,
		UserAgentModified: in.UserAgentModified,
		CodexRoutingHint:  codexRoutingHint(provider, plan.URL, finalModel, codexTier),
	})
	if provider.Type == convert.ProviderCodex {
		plan.turnState = newCodexTurnStateBinding(in.Client, provider, plan.URL)
	}
	return plan, nil
}

// overridesMayRewriteBody 报告供应商覆写这一步是否可能改写正文。
//
// 已知实现（ProviderOverrideApplier）只在供应商配了偏好时才改写：零配置早退在**不解析正文**的
// 前提下原样返回入参，而生产上绝大多数供应商没有任何偏好。判否时正文可以保持分段——为一次
// 不会发生的改写复制整篇正文，正是本 lane 要消掉的那份副本。未知实现无从判断，按会改写处理。
func overridesMayRewriteBody(applier OverrideApplier, provider Provider, protocol convert.WireProtocol) bool {
	if applier == nil {
		return false
	}
	if _, ok := applier.(*ProviderOverrideApplier); !ok {
		return true
	}
	return hasConfiguredPreference(provider, protocol)
}

// buildGeminiPassthroughPlan 编译 Gemini 线的**原生透传**计划。
//
// 与 Node 的 Gemini 分支（forwarder.ts:3299-3451）逐条对齐：
//   - **不进协议矩阵**：selection 语料里 gemini 的 targetProtocol 恒为 null（它不是一条可转换的线）；
//   - **路径与查询原样透传**：Node 用 `buildProxyUrl(baseUrl, session.requestUrl)` 拼原始
//     path + search（`?alt=sse` 等必须留住，它是上游选择 SSE 形状的开关）；
//   - **正文原样透传**：不像标准分支那样做模型重定向与供应商参数覆写（Node 的 gemini 分支没有这两步）；
//   - **鉴权与出站头**由 BuildUpstreamHeaders 的 gemini 分支负责（x-goog-api-key / Bearer）；
//   - **流式判定**额外认路径 `streamGenerateContent` 与查询 `alt=sse`。
func buildGeminiPassthroughPlan(in PlanInput, baseURL string) (*Plan, error) {
	url, err := dial.BuildUpstreamURLWithQuery(baseURL, in.Client.Path, in.Client.Query)
	if err != nil {
		return nil, fmt.Errorf("forward: 构造上游 URL 失败: %w", err)
	}

	plan := &Plan{
		Method:       strings.ToUpper(in.Client.Method),
		URL:          url,
		Protocol:     convert.ProtocolGemini,
		Headers:      http.Header{},
		ClientStream: ClientStreamRequestedFor(in.Client.Path, in.Client.Query, in.Client.Body),
		// gemini 原生透传同走并发名额缝：漏了这一支，gemini 供应商的上限就静默不生效。
		LimitConcurrentSessions: in.Target.Provider.LimitConcurrentSessions,
	}
	if in.Target.Provider.RequestTimeoutNonStreamingMS > 0 {
		plan.RequestTimeout = time.Duration(in.Target.Provider.RequestTimeoutNonStreamingMS) * time.Millisecond
	}
	if in.Client.HasBody {
		plan.Body = in.Client.Body
	}
	// gemini 一族不走通用正文改写路径（本函数在 BuildPlan 早期就返回），所以覆写在这里单独施加：
	// Node 的 googleSearch 注入/移除也只存在于 gemini 原生透传分支（forwarder.ts:3274）。
	if in.Overrides != nil && len(plan.Body) > 0 {
		applied, err := in.Overrides.Apply(in.Target.Provider, convert.ProtocolGemini, plan.Body)
		if err != nil {
			return nil, fmt.Errorf("forward: 供应商参数覆写失败: %w", err)
		}
		plan.Body = applied
		if source, ok := in.Overrides.(OverrideAuditSource); ok {
			plan.OverrideSpecialSettings = source.OverrideAuditEntries()
		}
	}
	plan.ContentLength = int64(len(plan.Body))
	plan.Headers = BuildUpstreamHeaders(HeaderInput{
		ClientHeaders:     in.Client.Headers,
		Provider:          in.Target.Provider,
		BaseURL:           baseURL,
		CacheTTL1h:        in.CacheTTL1h,
		ClientUserAgent:   in.ClientUserAgent,
		FilteredUserAgent: in.FilteredUserAgent,
		UserAgentModified: in.UserAgentModified,
	})
	return plan, nil
}

// recordBodyConversionFailure 记下「本想转换但正文这一环失败了」，并按 Node 语义置回退：
// 计划仍可用，只是正文退回客户端原样（不报错）。
func recordBodyConversionFailure(plan *Plan, reason string) {
	plan.ConversionFailure = &convert.ConversionFailure{
		ClientProtocol: plan.Conversion.ClientProtocol,
		TargetProtocol: plan.Conversion.TargetProtocol,
		Phase:          convert.PhaseBodyConversion,
		Reason:         reason,
		Fallback:       true,
	}
	plan.Conversion = nil
	plan.ConversionFallback = true
}

// rejectUnservableStateful 在转换真的会把状态型字段丢掉时返回 fail-closed 错误。
//
// value 是调用方已解析的同一份正文：判定只读，无需再解析一次。
//
// 只对 OpenAI 两族客户端判定：这几个键本就是 Responses 线的参数，其它方言里出现同名字段只是
// 杂项键；同时客户端收到的错误体是 OpenAI 形状（`guard.BuildError`），只有这两族读得懂——
// 不能因为一个杂项键给 claude 客户端发一个形状不对的 400。
//
// 本错误是**候选级**的，不是请求级：forward 的两条路径（串行 attempt.go、竞速 hedge.go）都把
// 它当成「该候选不可服务」，把供应商记入排除集后换下一个候选；只有当所有候选都无法承载时，
// 它才作为本次请求的结论交给客户端（400 + 字段名）。
//
// 返回具体指针类型而不是 error：调用方总要拿字段名，且「typed nil 装进 error 接口即非 nil」
// 那个坑在这里没有任何收益。
func rejectUnservableStateful(
	client ClientRequest,
	plan *convert.ConversionPlan,
	value *convert.Value,
) *StatefulConversionError {
	if client.Format != convert.FormatResponse && client.Format != convert.FormatOpenAI {
		return nil
	}
	if plan == nil || !client.HasBody || len(client.Body) == 0 {
		return nil
	}
	if field := convert.StatefulConversionConflict(plan.ClientProtocol, value); field != "" {
		return &StatefulConversionError{Field: field}
	}
	return nil
}

// ClientStreamRequested 读取客户端正文里的 stream 标记；不存在即 false。
//
// 导出是因为竞速判定（数据面）必须与计划编译用同一把尺子：Node 的竞速条件读的正是
// 原始 message.stream === true（forwarder.ts:4918），两边各写一份迟早会分叉。
//
// 走 convert.TopLevelBoolTrue 而不是 convert.ParseJSON：语义严格等价
// （对拍见 convert 包的 TestTopLevelBoolTrueMatchesParseJSON），但不必为读一个布尔
// 把整份正文建成树——生产剖析里这一项占全服务累计内存分配的 15.2%，
// 而且同一请求会问它三次（见 ClientStreamRequestedFromValue 那条复用路径）。
func ClientStreamRequested(body []byte) bool {
	return convert.TopLevelBoolTrue(body, "stream")
}

// ClientStreamRequestedFromValue 是 ClientStreamRequestedFor 的「已持有解析结果」变体：
// 调用方若已经把同一份正文 ParseJSON 过，就直接问那棵树，省掉一次全量重解析。
//
// 用途：BuildPlan 的转换分支先 ParseJSON 再判定/解码，那里正是「已持有」的场景；
// 传进来的 value 必定非 nil——非法正文在 ParseJSON 那一步就已经返回错误了。
func ClientStreamRequestedFromValue(pathname string, rawQuery string, value *convert.Value) bool {
	if field, ok := value.Get("stream"); ok {
		if requested, ok := field.Bool(); ok && requested {
			return true
		}
	}
	// 路径与查询串的信号与正文无关，口径与 ClientStreamRequestedFor 保持一致。
	if strings.Contains(strings.ToLower(pathname), "streamgeneratecontent") {
		return true
	}
	return hasSSEAltParam(rawQuery)
}

// ClientStreamRequestedFor 是 ClientStreamRequested 的完整口径：除正文的 stream 标记外，
// 还认 Gemini 的两种路径/查询形态。
//
// 为何必需：Gemini 的流式**不写在正文里**——“：streamGenerateContent”写在路径上，
// “?alt=sse”写在查询上（Node forwarder.ts:3345-3350 正是这三条或在一起）。
// 只看正文会让这类请求被当成非流式：上游返回的 SSE 虽凭 Content-Type 仍能识别，
// 但首字节阈值/空闲超时/竞速闸门这些按「客户端要流」分支的旋钮会走错档。
//
// 这两个信号本身是**路径形状事实**（Gemini 语系的写法），故不按客户端方言门控：
// Node 的该分支是按**供应商类型**进入的，拿方言再筛一道反而会漏掉它。
func ClientStreamRequestedFor(pathname string, rawQuery string, body []byte) bool {
	if ClientStreamRequested(body) {
		return true
	}
	if strings.Contains(strings.ToLower(pathname), "streamgeneratecontent") {
		return true
	}
	return hasSSEAltParam(rawQuery)
}

// hasSSEAltParam 判定查询串里是否有 alt=sse（大小写不敏感，允许重复出现与额外参数）。
func hasSSEAltParam(rawQuery string) bool {
	for _, pair := range strings.Split(rawQuery, "&") {
		name, value, found := strings.Cut(pair, "=")
		if !found || !strings.EqualFold(name, "alt") {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(value), "sse") {
			return true
		}
	}
	return false
}

// clientFormatOfProtocol 把协议线映射回客户端格式（编解码器上下文需要它）。
func clientFormatOfProtocol(protocol convert.WireProtocol) convert.ClientFormat {
	switch protocol {
	case convert.ProtocolAnthropicMessages:
		return convert.FormatClaude
	case convert.ProtocolOpenAIChat:
		return convert.FormatOpenAI
	case convert.ProtocolOpenAIResponses:
		return convert.FormatResponse
	default:
		return ""
	}
}

// jsonModelKey 是模型改写要定位的顶层键（含引号，按字节比较）。
const jsonModelKey = `"model"`

// rewriteModelField 改写 JSON 正文**顶层**的 model 字段，返回**分段**结果：各段按序拼接
// 就是出站正文，段本身引用入参 body（不复制）。未命中顶层 model 时返回 nil，调用方沿用入参。
//
// 为什么不解析整棵树（旧实现是 json.Unmarshal + json.Marshal）：1.9MB 正文实测 21.3ms、
// 分配 19.6MB（337k 次分配，正文被放大约 10×，见 BenchmarkRewriteModelFieldLargeBody），
// 且会把全部键序重排成字典序（`{"x":1,"model":"a"}` 变成 `{"model":"TARGET","x":1}`）
// ——出站字节的稳定性直接决定上游前缀缓存的命中率。
//
// 为什么不返回一整片 []byte：入参正文被竞速的多个 attempt 共享（各候选的重定向目标可以不同），
// 就地改写会串线；而复制一整篇会让同一份正文在堆上同时三份（生产活堆实测这一份占 16.1%）。
// 分段只复制那个几十字节的新模型名，出站字节逐字不变。
//
// 只认 depth==1 的 model 键：嵌套对象里的同名键（如工具 schema 里的 model）不碰。
// 顶层同名键重复出现时逐处替换（旧实现是「后者覆盖前者」再整体序列化，两者对上游等价：
// 任何 JSON 解码器都只看最后一个 model，逐处替换连「读第一个」的解码器也一并覆盖）。
func rewriteModelField(body []byte, model string) (*bodyParts, error) {
	start := skipJSONSpace(body, 0)
	if start >= len(body) || body[start] != '{' {
		// 旧实现把正文解码进 map：`null` 是合法输入且拿不到 model，故原样返回；
		// 其余非对象形状（数组/标量/非法）旧实现同样报 ErrInvalidBody，这里一致。
		if bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
			return nil, nil
		}
		return nil, invalidBodyError()
	}

	// parts 与 quoted 都延迟到**真的命中**顶层 model 才产生：未命中路径零分配。
	var parts *bodyParts
	var quoted []byte
	copied := 0
	i := skipJSONSpace(body, start+1)
	if i < len(body) && body[i] == '}' {
		i++
	} else {
		for {
			if i >= len(body) || body[i] != '"' {
				return nil, invalidBodyError()
			}
			keyEnd, ok := skipJSONString(body, i)
			if !ok {
				return nil, invalidBodyError()
			}
			colon := skipJSONSpace(body, keyEnd)
			if colon >= len(body) || body[colon] != ':' {
				return nil, invalidBodyError()
			}
			valueStart := skipJSONSpace(body, colon+1)
			valueEnd, ok := skipJSONValueEnd(body, valueStart)
			if !ok {
				return nil, invalidBodyError()
			}
			if isJSONModelKey(body[i:keyEnd]) {
				if parts == nil {
					marshaled, err := json.Marshal(model)
					if err != nil {
						// json.Marshal 对字符串不会失败；留着错误通道以免将来改动被静默吞掉。
						return nil, fmt.Errorf("forward: 模型名序列化失败: %w", err)
					}
					quoted = marshaled
					parts = &bodyParts{}
				}
				parts.append(body[copied:valueStart])
				parts.append(quoted)
				copied = valueEnd
			}
			i = skipJSONSpace(body, valueEnd)
			if i >= len(body) {
				return nil, invalidBodyError()
			}
			if body[i] == ',' {
				i = skipJSONSpace(body, i+1)
				continue
			}
			if body[i] != '}' {
				return nil, invalidBodyError()
			}
			i++
			break
		}
	}
	// 尾随数据一律拒（旧实现经 json.Unmarshal 同样拒绝）。
	if tail := skipJSONSpace(body, i); tail != len(body) {
		return nil, invalidBodyError()
	}
	if parts == nil {
		return nil, nil
	}
	parts.append(body[copied:])
	return parts, nil
}

// invalidBodyError 统一正文不可改写的错误文案（哨兵仍是 ErrInvalidBody，调用方按它判类）。
func invalidBodyError() error {
	return fmt.Errorf("%w: 无法在顶层定位 model 字段", ErrInvalidBody)
}

// isJSONModelKey 报告这个（含引号的）键是否为 JSON 语义上的 `model`。
//
// 先比字节（常态路径），只有键里带转义时（`"\u006dodel"`）才解一下：旧实现经 map 解码后
// 认的就是解码后的名字，否则同一个键会因写法不同而漏改写（上游收到的仍是客户端别名）。
func isJSONModelKey(raw []byte) bool {
	if len(raw) == len(jsonModelKey) && string(raw) == jsonModelKey {
		return true
	}
	if !bytes.ContainsRune(raw, '\\') {
		return false
	}
	var name string
	if err := json.Unmarshal(raw, &name); err != nil {
		return false
	}
	return name == "model"
}

// skipJSONSpace 跳过 JSON 空白，返回下一个非空白字节的下标。
func skipJSONSpace(body []byte, i int) int {
	for i < len(body) {
		switch body[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// skipJSONString 返回以 body[i]（开引号）开始的字符串之后的下标；未闭合返回 false。
func skipJSONString(body []byte, i int) (int, bool) {
	for i++; i < len(body); i++ {
		switch body[i] {
		case '\\':
			// 转义序列整体跳过：\" \\ \/ \b \f \n \r \t \uXXXX 的被转义字符都不是 '"'。
			i++
		case '"':
			return i + 1, true
		}
	}
	return 0, false
}

// skipJSONValueEnd 返回从 body[i] 开始的 JSON 值之后的下标。
//
// 容器只数**同种**括号：字符串整体跳过，故 `[{"a":"}"}]` 这类嵌套不会把括号数错。
// 容器内部的结构不逐层校验（那等于再写一个 JSON 解析器）；顶层成员的结构由调用方校验。
func skipJSONValueEnd(body []byte, i int) (int, bool) {
	if i >= len(body) {
		return 0, false
	}
	switch body[i] {
	case '"':
		return skipJSONString(body, i)
	case '{', '[':
		opener := body[i]
		closer := byte('}')
		if opener == '[' {
			closer = ']'
		}
		depth := 0
		for ; i < len(body); i++ {
			switch body[i] {
			case '"':
				end, ok := skipJSONString(body, i)
				if !ok {
					return 0, false
				}
				i = end - 1
			case opener:
				depth++
			case closer:
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
		}
		return 0, false
	default:
		// 数字 / true / false / null：吃到分隔符或结构字节为止。
		start := i
		for i < len(body) && !isJSONValueStop(body[i]) {
			i++
		}
		if i == start {
			return 0, false
		}
		return i, true
	}
}

// isJSONValueStop 报告该字节是否终结一个裸值（数字/字面量）。
func isJSONValueStop(b byte) bool {
	switch b {
	case ',', '}', ']', ' ', '\t', '\n', '\r':
		return true
	default:
		return false
	}
}

// resolveModelRedirect 在供应商规则里找出匹配当前模型的规则。
//
// 规则形态与 Node 的 provider-model-redirects 一致：数组形态 [{matchType,source,target}] 或
// 旧的 map 形态 {source: target}（等价于 exact 规则）。匹配类型：exact/prefix/suffix/contains/regex。
func resolveModelRedirect(model string, raw json.RawMessage) (*ModelRedirect, error) {
	if model == "" || len(raw) == 0 {
		return nil, nil
	}
	rules, err := parseModelRedirectRules(raw)
	if err != nil {
		return nil, err
	}
	for _, rule := range rules {
		if matchesModelPattern(model, rule.MatchType, rule.Source) {
			return &ModelRedirect{
				Original: model,
				Target:   rule.Target,
				Rule:     rule.MatchType,
				Source:   rule.Source,
			}, nil
		}
	}
	return nil, nil
}

// modelRedirectRule 是一条归一化后的规则。
type modelRedirectRule struct {
	MatchType string
	Source    string
	Target    string
}

// allowedModelRedirectMatchTypes 是规则允许的匹配类型集合。
var allowedModelRedirectMatchTypes = map[string]bool{
	"exact":    true,
	"prefix":   true,
	"suffix":   true,
	"contains": true,
	"regex":    true,
}

func parseModelRedirectRules(raw json.RawMessage) ([]modelRedirectRule, error) {
	var asArray []map[string]any
	if err := json.Unmarshal(raw, &asArray); err == nil {
		rules := make([]modelRedirectRule, 0, len(asArray))
		for _, entry := range asArray {
			matchType, _ := entry["matchType"].(string)
			source, _ := entry["source"].(string)
			target, _ := entry["target"].(string)
			matchType = strings.TrimSpace(matchType)
			source = strings.TrimSpace(source)
			target = strings.TrimSpace(target)
			if !allowedModelRedirectMatchTypes[matchType] || source == "" || target == "" {
				continue
			}
			rules = append(rules, modelRedirectRule{MatchType: matchType, Source: source, Target: target})
		}
		return rules, nil
	}

	var asMap map[string]any
	if err := json.Unmarshal(raw, &asMap); err != nil {
		return nil, fmt.Errorf("forward: 模型重定向规则非法: %w", err)
	}
	rules := make([]modelRedirectRule, 0, len(asMap))
	for source, rawTarget := range asMap {
		target, ok := rawTarget.(string)
		source = strings.TrimSpace(source)
		target = strings.TrimSpace(target)
		if !ok || source == "" || target == "" {
			continue
		}
		rules = append(rules, modelRedirectRule{MatchType: "exact", Source: source, Target: target})
	}
	return rules, nil
}

// matchesModelPattern 复刻 model-pattern-matcher.ts 的 matchesPattern。
//
// regex 分支不隐式补锚点；正则不合法时按 glob 处理（对齐 Node 的兼容行为）。
// 该实现与 route 包的私有 matcher 重复：待 matcher 上提到共享包后，本函数应被删除。
func matchesModelPattern(model, matchType, pattern string) bool {
	switch matchType {
	case "exact":
		return model == pattern
	case "prefix":
		return strings.HasPrefix(model, pattern)
	case "suffix":
		return strings.HasSuffix(model, pattern)
	case "contains":
		return strings.Contains(model, pattern)
	case "regex":
		re, ok := compileModelPattern(pattern)
		return ok && re.MatchString(model)
	default:
		return false
	}
}

// observeFormatFor 决定观测器解析上游流所用的方言。
//
// 转换生效时上游说的是**目标线**方言；若仍按客户端方言解析，用量字段与终止标记都会读错，
// 一条正常结束的流会被误判为上游截断（终态与计费随之写错）。无转换时两者同一，行为不变。
func observeFormatFor(plan *Plan, fallback convert.ClientFormat) convert.ClientFormat {
	if plan == nil || plan.Conversion == nil {
		return fallback
	}
	return clientFormatOfProtocol(plan.Protocol)
}
