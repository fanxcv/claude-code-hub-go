package dataplane

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/egress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/ingress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/rectify"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
	"github.com/fanxcv/claude-code-hub-go/go/internal/session"
	"github.com/fanxcv/claude-code-hub-go/go/internal/specialsettings"
)

// 构造期错误：数据面缺了必需组件时宁可不启动，也不要用一个静默少一道闸的链服务请求。
var (
	// ErrMissingBaseDeps 表示没有提供基础缝隙（生产装配见 assemble.go）。
	ErrMissingBaseDeps = errors.New("dataplane: 缺少守卫链基础依赖")
)

// statefulConversionStatus 把「状态型字段跨协议线 fail-closed」翻成客户端响应；不是该错误时 ok 为假。
//
// 为什么单独成函数：它是流水线上唯一的 status/message 决策点，抽成纯函数才能被用例钉死
// （否则只能靠整条 HTTP 链路才能覆盖到「到底返回了什么码与什么文案」）。
func statefulConversionStatus(err error) (int, string, bool) {
	field := statefulConversionRejection(err)
	if field == "" {
		return 0, "", false
	}
	return http.StatusBadRequest, statefulConversionMessage(field), true
}

// statefulConversionRejection 取「状态型字段跨协议线 fail-closed」的具体字段名；不是该错误时返回空串。
func statefulConversionRejection(err error) string {
	var rejected *forward.StatefulConversionError
	if errors.As(err, &rejected) {
		return rejected.Field
	}
	return ""
}

// statefulConversionMessage 是给客户端自查用的 400 文案。
//
// 必须点名是哪个字段：客户端要能据此自救（改走同协议供应商，或把历史放进 input），
// 只给一个「请求无效」会把它推回提交者那侧反复试探。文案里不含任何上游主机名或凭据。
func statefulConversionMessage(field string) string {
	return "请求字段 " + field + " 依赖服务端会话状态，而本次路由到的供应商协议线无法承载：" +
		"请改走同协议供应商，或把上下文放进 input 后重试"
}

// SelectionFacts 是一次选路所需的请求级事实。
type SelectionFacts struct {
	// Model 是原始请求模型（来自已解析的正文）。
	Model string
	// Format 是客户端入站格式。
	Format convert.ClientFormat
	// Group 是有效分组（密钥级 > 用户级 > 默认）。
	Group string
	// ProviderGroupTag 是选中供应商的分组标签（providers.group_tag）。
	// 它与 Group 是两个不同的东西：前者是供应商被归入哪些组，后者是本请求属于哪个组；
	// 计费要用两者求交（见 cost.go 的 billingProviderGroups）。
	ProviderGroupTag string
	// KeyID 是密钥 id，用于亲和 scope tag。
	KeyID int64
	// ExcludeIDs 是故障转移排除列表。
	ExcludeIDs []int64
	// 这里刻意不装已解析的正文树：它占一份与正文同量级的常驻（实测 1.00× 正文字节），
	// 而选路只需 Model 与格式。树一旦被本结构（进而被 fwd.Select 闭包）引用，就要活到
	// 请求末尾，释放点也就失效了。亲和正文只在守卫链那一次选路里用，由守卫自己传入
	// （route.Request.AffinityBody）。
	// RawPassthrough 为真表示本次路由属原始透传端点（Node 的 raw_passthrough）。
	//
	// 它只影响候选的「允许重试/切换」取值：转换与改写由路径映射决定（见 routes.go）。
	RawPassthrough bool
	// ProviderFilter 是选路层追加的候选硬过滤（如检查点签发方限制）；nil 表示不判定。
	ProviderFilter func(route.Provider) bool
	// CheckpointOrigin 是检查点钉死的原签发方（0 表示未锁定）：选路只在它被暂时性理由
	// 剔除且无其他候选时允许领取恢复探针。
	CheckpointOrigin int64
}

// CandidateSource 把一次已选中的供应商投影成转发候选（含密钥、端点与超时口径）。
type CandidateSource interface {
	// Candidate 按选路结果取候选；返回的 route.Result 仅用于落 provider_chain。
	Candidate(ctx context.Context, selection pctx.ProviderSelection, facts SelectionFacts) (*forward.Candidate, route.Result, error)
	// Failover 在失败切换时选出下一个候选；无候选时返回 (nil, Result{}, nil)。
	Failover(ctx context.Context, facts SelectionFacts) (*forward.Candidate, route.Result, error)
}

// Settler 把一次请求的终态事实落库。两个方法分别对应非流式与流式两条终态路径。
type Settler interface {
	// NonStream 承接 forward.Deps.Settle；整次转发只调用一次。
	NonStream(ctx context.Context, pc *pctx.Context, result *forward.Result, failure *forward.Failure) error
	// Stream 承接 forward.StreamSettler；整条流只调用一次。
	Stream(ctx context.Context, pc *pctx.Context, outcome forward.StreamOutcome) error
}

// SettlerFor 按请求给出结算器。
//
// 为什么按请求而不是进程级：终态列（provider_chain、TTFT、模型）里有大量本次请求的留痕，
// 它们不经过 pctx。生产实现在 assemble.go 里把这些留痕绑进结算器。
type SettlerFor func(state *RequestState) Settler

// RequestState 是一次请求在数据面内的留痕。
type RequestState struct {
	// PC 是本次请求的上下文。
	PC *pctx.Context
	// Format 是客户端入站格式。
	Format convert.ClientFormat
	// StartedAt 是请求进入数据面的时刻。
	StartedAt time.Time
	// trace 收集**链词表装不下**的事实（当前是竞速饱和），供 routing_trace 列使用。
	//
	// 为什么挂在请求状态上而不是全局：饱和事件属于本次请求的竞速过程；
	// 结算时再回读它（见 storeSettler 的 buildRoutingTrace 调用点）。
	trace *routingTraceRecorder
	// selections 记录每次尝试命中的选路留痕，键为供应商 id；落 provider_chain 用。
	// 必须经 recordSelection / selectionFor 访问：竞速的候选是由阈值计时器的协程选的
	// （forward 的 triggerThreshold 在 time.AfterFunc 里跑），而读它的除了终态协程，
	// 还有输家计费协程。
	selectionMu sync.Mutex
	selections  map[int64]route.Result
	// diverts 记录无可用供应商那条路径上的低速改道路径（见 recordNoProviderDiverts）。
	// 它单列而不进 selections：那条路径**根本没有选路结果**（无候选），链上无从表达，
	// 而它恰恰是最该被计入的形态（唯一候选被会话冷却剔掉 ⇒ 该会话 503）。
	// 与 selections 同锁（此处只有追加与整取快照两个动作）。
	diverts []route.Divert
	// Model 是客户端请求里的原始模型名（计费的备选基准）。
	Model string
	// ProviderGroupTag 是选中供应商的分组标签（providers.group_tag）。
	//	计费要拿它与用户分组求交，故在选路时一次性取回，不在结算路径上重查。
	ProviderGroupTag string
	// UserGroup 是本次请求的有效分组（密钥级 > 用户级 > 默认）。
	UserGroup string
	// ProviderMultiplier 是选中供应商的成本倍率（numeric 列的数值投影）。
	ProviderMultiplier *float64
	// GroupMultiplier 是用户分组倍率；nil 表示未接线（按 1 计）。
	GroupMultiplier *float64
	// replay 是本请求的回放接线（owner claim 与 spool）；未接线时为 nil。
	replay *replaySession
	// telemetry 是本请求的会话观测租约（守卫链通过后开启）；未接线时为零值。
	telemetry TelemetryLease
	// sessionID 是本次请求绑定的物理会话 id（守卫链的会话步骤赋值），供错误体挂
	// cch_session_id 与后续读取共用一份；空串表示本请求没有会话身份。
	sessionID string
	// compactScope 是本请求被识别为压缩时的哈希作用域；nil 表示不做压缩失败保护。
	compactScope *compactScope
	// checkpointOnce/checkpoint 缓存本请求的检查点签发方约束（在鉴权后只算一次）。
	checkpointOnce sync.Once
	checkpoint     checkpointConstraint
	// responseCapture 是响应正文的**有界头尾捕获**；nil 表示本请求不落正文
	// （高并发模式、STORE_SESSION_RESPONSE_BODY 关闭或未接线）。
	//
	// 它只由交付出客户端字节的那条 goroutine 写（pumpStream 的 emit / writeForwardResult）。
	responseCapture *session.ResponseCapture
	// nonStream 是本请求非流式正文的解析结果：结算写入（用量与上游模型名），只在真实
	// 跨线回译时留给交付复用（见 responseConversionApplies）。交付消费后立即解除引用；
	// nil 表示本请求没解过、无需复用或已消费。
	//
	// 与 responseCapture 同一纪律：只在请求 goroutine 读写（结算的 defer 与
	// writeForwardResult 同属一次请求的同步路径），故不加锁；也绝无跨请求复用。
	nonStream *nonStreamParse
	// clientHeaders 是客户端请求头的**脱敏副本**（request.before 快照用）；nil 表示未采集。
	clientHeaders map[string]string
	// requestedEffort 是客户端请求侧的思考强度（守卫链之后采集），终态探针用它做对照。
	requestedEffort specialsettings.EffortRequest
	// requestedServiceTier 是客户端请求侧的 codex service_tier（同一处采集）：
	// codex priority 计费档用它判定（见 codex_priority_billing.go）。
	requestedServiceTier string
	// requestSnapshotBody/Messages 是客户端正文的请求前快照（与请求工件同一份数据）。
	requestSnapshotBody     map[string]any
	requestSnapshotMessages any
	requestSnapshotHasMsgs  bool
	// upstreamURL/upstreamMethod 是最终发往的上游（request.after 的 meta）。
	upstreamURL    string
	upstreamMethod string
	// upstreamResponseHeaders/upstreamStatus 是上游原始响应头与状态码（response.before）。
	upstreamResponseHeaders http.Header
	upstreamStatus          int
	// deliveredResponseHeaders 是**已交付客户端**的响应头（response.after）。
	deliveredResponseHeaders map[string]string
	// responseStatus 是回给客户端的状态码（response.after 的 meta）。
	responseStatus int
	// failureStatus 是未走到交付路径时的归因状态码（守卫抢答/失败归因）。
	failureStatus int
	// rectifierAudits 是整流器产生的审计条目（守卫链阶段的 responses `input` 归一 + 转发阶段的
	// 被动/主动整流），按产生顺序落库。
	//
	// 为什么要攒而不是即时写：审计走 `message_request.special_settings` 的 **jsonb 追加**
	// （存明细的建行与终态两个时刻），终态追加只有一次写入（见 store.DetailsPatch），
	// 故整流条目与探针条目要在终态合并成同一个数组（见 specialSettingsAppendEntries）。
	//
	// 锁：写入发生在请求 goroutine（守卫链与尝试循环），读发生在流终态 goroutine，
	// 故与 selections 同样加锁（此处只有追加与整取快照两个动作）。
	rectifierMu     sync.Mutex
	rectifierAudits []map[string]any
}

// appendRectifierAudit 记一条整流器审计条目。
func (s *RequestState) appendRectifierAudit(entry map[string]any) {
	if s == nil || entry == nil {
		return
	}
	s.rectifierMu.Lock()
	defer s.rectifierMu.Unlock()
	s.rectifierAudits = append(s.rectifierAudits, entry)
}

// rectifierAuditsSnapshot 取整流器审计条目的快照，供终态追加。
func (s *RequestState) rectifierAuditsSnapshot() []map[string]any {
	if s == nil {
		return nil
	}
	s.rectifierMu.Lock()
	defer s.rectifierMu.Unlock()
	if len(s.rectifierAudits) == 0 {
		return nil
	}
	return append([]map[string]any(nil), s.rectifierAudits...)
}

// Options 是数据面装配参数。除 Base 外都可为空，空值语义逐个写在字段上。
type Options struct {
	// Logger 为 nil 时写 stderr。
	Logger *logx.Logger
	// Base 是守卫链的基础缝隙（生产装配：guard.Adapters.Apply 的结果）。
	Base guard.Deps
	// Adapters 是真实适配器集合；非 nil 时按请求注入正文工厂（见 guard 的 WithBody 视图）。
	Adapters *guard.Adapters
	// Candidates 是候选供应商投影，必填（生产装配见 storeCandidateSource）。
	Candidates CandidateSource
	// Settlers 给出结算器，必填。
	Settlers SettlerFor
	// PostCommitSlow 写「提交后掉速」（二级闸）这条低速事实；nil 即不处置（只落标定日志）。
	// 按请求绑定由 Handler.postCommitSlow 完成（模型分量必须取自本次请求）。
	PostCommitSlow PostCommitSlowSink
	// Forward 是转发主干依赖（Dial 必填）。
	Forward forward.Deps
	// ModelUnavailable 是「上游结构化报 model_not_found」的短时软规避提示表；
	// nil 表示未装配（不记录也不读取）。
	ModelUnavailable *route.ModelUnavailableHints
	// Stream 是流式路径的基础配置（Format / ForceGate / Settle 由本包按请求填）。
	Stream forward.StreamOptions
	// BodyOptions 是入站正文的解压与限额参数；零值时用 ingress 默认（不做在途准入）。
	//
	// 生产装配在这里传入进程级共享的一份（见 assemble.go 的 newBodyOptions）：正文准入与
	// 解压限流器都按「在途总量」记账，本包的两个消费者（请求路径与模型列表路由）必须拿同一实例。
	BodyOptions guard.BodyAccessOptions
	// MaxStreams 是进程级流式响应并发上限（CCH_GO_MAX_STREAMS）；<=0 表示不限制。
	//
	// 只记名额不记字节：正文驻留由 BodyOptions 的在途预算管，这里管「同时有多少条流在交付」。
	// 名额按客户端流式意图申请，一次请求只占一个（重试、竞速与切换都在同一条流生命周期内）。
	// WS 的每一轮 response.create 被 ws/turn.go 强制成 stream:true 的隧道请求，故按轮占名额；
	// 空闲的 WS 连接不占（它不持有数据面流）。
	MaxStreams int
	// ClientIP 解析客户端 IP；nil 时用 RemoteAddr 与 X-Forwarded-For 的首跳。
	ClientIP func(*http.Request) string
	// EffectiveGroup 取本次请求的有效分组（密钥级 > 用户级 > 默认）。
	// 它同时是选路过滤的分组与计费分组的来源；nil 时退化为「用选中供应商的分组标签」
	// （仅适配无认证态的测试装配，生产装配恒非 nil）。
	EffectiveGroup func(*pctx.Context) string
	// Fallback 是未实现路由的落点（生产：前门的 Node 回退）。nil 时未实现路由返回 404。
	Fallback http.Handler
	// 流式竞速的配置缝（nil 表示本进程未接线竞速：一律走串行）。
	Hedge HedgeWiring
	// Now 可注入时钟；nil 时用 time.Now。
	Now func() time.Time
	// Replay 是回放接线（命中短路 + owner spool）。nil 时 replayAttach 步骤整体跳过，
	// 请求照常转发（与 Node 关闭 ENABLE_REQUEST_REPLAY 同义）。
	Replay *ReplayWiring
	// Telemetry 是会话观测写侧（观察 ZSET、session:{id}:info、并发计数、请求工件）。
	//
	// nil 时整个观测面不写：这是显式的接线缺口（不是「不需要」）——不写它，管理面的
	// 会话列表在纯 Go 世界里恒空、并发数恒 0，而 UI 不会报错。生产装配见 assemble.go。
	Telemetry SessionTelemetry
	// SessionArtifacts 是会话工件的开关与体积上限（STORE_SESSION_MESSAGES /
	// STORE_SESSION_RESPONSE_BODY / 体积上限）。响应侧捕获与写侧共用同一份选项。
	SessionArtifacts session.SessionArtifactOptions
	// ModelCatalog 是聚合式模型列表（`/v1/models` 一族）的供应商视图。
	//
	// nil 表示**本进程不注册这五条路由**（它们照旧回退 Node）：聚合端点要读全量供应商、
	// 分组与系统时区，这些只存在于存储层；没有它就只能把上游某家的模型列表原样透传，
	// 那是错的行为，不如不接管。生产装配点见 assemble.go 的 Options 构造处。
	ModelCatalog ModelCatalog
	// ResponseFix 是响应修复器的接线面（`enable_response_fixer` 的实际消费方）。
	//
	// 零值表示审计不落库：正文仍按设置修复，只是修复事实不留痕（见 ResponseFixWiring）。
	ResponseFix ResponseFixWiring
	// PlaceholderThinkingSignature 是响应侧占位思考签名的开关
	// （CCH_THINKING_SIGNATURE_PLACEHOLDER）：给来自非 Anthropic 上游、没有签名的思考块
	// 补一个占位签名，让 Anthropic 客户端愿意显示它。语义见 convert/thinking_placeholder.go。
	//
	// 零值即关（与 env「未设置即开」不同）：默认值由 config 层给出，装配侧只搬运。
	PlaceholderThinkingSignature bool
	// SettlementBarrier 是「这次请求的终态是否已真正落库」的等待面。
	//
	// nil（默认）表示终态写是同步的：Settle 返回即已落库，等待面上没有额外的事要做，
	// 行为与接线前逐字一致。非 nil 表示 MESSAGE_REQUEST_WRITE_MODE=async：Settle 只入队，
	// 而「已交付客户端但终态未落库」的计数必须等到队列 flush 完成才能归零——
	// 退出序列正是靠它判断能否安全关连接池。
	SettlementBarrier SettlementBarrier
	// LiveLeases 是活流存活续租面：行开好后登记、终态实际落库后释放。
	//
	// 巡检只按「建行年龄」补终态；没有这层登记，任何活过阈值的流都会被先补成 499，
	// 真实结算随后因终态谓词落败（那次请求的用量与成本就真的丢了）。nil 表示未装配：
	// 续租不生效，巡检退回只按年龄判定，与接线前一致。
	LiveLeases LiveLeaseTracker
	// ProviderConcurrencyTracking 是「供应商并发统计」的**显示面开关**（逐请求调用）。
	//
	// 已接线：读 `system_settings.provider_live_stats_enabled boolean NOT NULL DEFAULT false`
	// （Go 侧 `store.SystemSettings.ProviderLiveStatsEnabled`），逐请求经 cfgsync 的
	// system_settings 快照——手法照 assemble.go 的 affinitySwitchesFor，见
	// providerConcurrencyTrackingFor。nil 表示未接线（或调用方显式注入替身）。
	//
	// 它**只管页面是否显示并发数**（以及前端是否 5s 轮询），**不管执法**：执法只取决于
	// 渠道自己有没有设 providers.limit_concurrent_sessions（见 provider_concurrency.go
	// 的 acquire 闸门说明）。
	ProviderConcurrencyTracking func(ctx context.Context) bool
	// CheckpointOriginWait 读检查点原签发方当前暂时性排除的剩余时长（熔断开闸余时或
	// 本会话冷却余时）；nil 或返回 0 时 503 回退到固定的 Retry-After。
	CheckpointOriginWait func(ctx context.Context, sessionID string, keyID, providerID int64, reason string) time.Duration
	// providerConcurrency 由本包装配（见 assemble）：nil 表示未接线，转发层整段跳过。
	providerConcurrency *providerConcurrencyGate
}

// LiveLeaseTracker 是活流存活续租面（生产实现：patrol.LiveLeaseKeeper）。
//
// Track 在行开好之后调用一次；Release 必须在**终态实际落库（或写入失败）之后**调用，
// 而不是请求 handler 返回时——异步终态写模式下两者相差一个队列积压窗口。
// 两个方法都必须幂等（同一行重复 Track/Release 不得改变语义）。
type LiveLeaseTracker interface {
	Track(id int64)
	Release(id int64)
}

// SettlementBarrier 是异步终态写队列的等待面（由 terminal.WriteQueue 实现）。
type SettlementBarrier interface {
	// AwaitSettlement 等 id 这一行的终态**真正落库**。三种结论：
	// nil（已落库或本就不在队列里）、写入失败的错误（该行未落库，不得当排空完成）、
	// ctx 的错误（等待超时，是否落库未知）。
	AwaitSettlement(ctx context.Context, id int64) error
}

// SettlementFlusher 是异步终态写队列的冲刷面：退出序列在关连接池之前先冲干净再停。
type SettlementFlusher interface {
	// FlushSettlements 立刻写入已入队但尚未落库的记录，并等到队列清空。
	FlushSettlements(ctx context.Context) error
	// StopSettlements 停队列（此后的入队一律退回同步写）。
	StopSettlements()
}

// SettlementBacklog 是异步终态写队列的积压视图（可选）。
//
// 退出序列把它并入待落库数：流路径的积压已由结算跟踪器盖住，而非流路径（拦截类终态等）
// 入队后没有跟踪器，不并进来的话日志会报 0，而队列里其实还躺着没写的终态。
type SettlementBacklog interface {
	PendingSettlements() int64
}

// Handler 是 `/v1` 数据面处理器。并发安全：所有可变状态都是每请求本地的。
type Handler struct {
	options     Options
	logger      *logx.Logger
	settlements *settlementTracker
	// streams 是进程级流式响应名额（只记并发数）；nil 表示未配置上限。
	streams *ingress.Limiter
	// compact 是本实例短期压缩失败计数的有界窗口。
	compact *compactFailGuard
	// checkpoints 是本实例短期检查点签发归属的有界缓存。
	checkpoints *checkpointOriginCache
}

// New 装配数据面处理器。
func New(options Options) (*Handler, error) {
	logger := options.Logger
	if logger == nil {
		logger = logx.New(nil)
	}
	if options.Candidates == nil {
		return nil, fmt.Errorf("%w: Candidates 未提供", ErrMissingBaseDeps)
	}
	if options.Settlers == nil {
		return nil, fmt.Errorf("%w: Settlers 未提供", ErrMissingBaseDeps)
	}
	if options.Base.Auth == nil || options.Base.Users == nil || options.Base.Provider == nil {
		return nil, fmt.Errorf("%w: Auth/Users/Provider 未接线", ErrMissingBaseDeps)
	}
	if options.Forward.Dial == nil {
		return nil, fmt.Errorf("%w: Forward.Dial 未提供", ErrMissingBaseDeps)
	}
	if options.ClientIP == nil {
		options.ClientIP = defaultClientIP
	}
	var streams *ingress.Limiter
	if options.MaxStreams > 0 {
		// 字节维度留 0：流式准入只数并发条数，正文驻留另由 BodyOptions 的预算约束。
		streams = ingress.NewLimiter(options.MaxStreams, 0)
	}
	return &Handler{
		options: options, logger: logger, settlements: newSettlementTracker(), streams: streams,
		compact:     newCompactFailGuard(func() time.Time { return nowOr(options.Now) }),
		checkpoints: newCheckpointOriginCache(func() time.Time { return nowOr(options.Now) }),
	}, nil
}

// PendingSettlements 返回「已交付客户端但终态尚未落库」的流数，并**并入异步终态写队列
// 的积压**（未装配队列即同步写，与接线前逐字一致）。
//
// 退出序列据此如实上报：这个数不为 0 时关依赖（尤其是关连接池）会永久丢掉这些终态。
func (h *Handler) PendingSettlements() int64 {
	pending := h.settlements.pending()
	if backlog, ok := h.options.SettlementBarrier.(SettlementBacklog); ok {
		pending += backlog.PendingSettlements()
	}
	return pending
}

// WaitSettlements 等到没有待落库终态；ctx 先结束返回 false（此时不得当作排空完成）。
func (h *Handler) WaitSettlements(ctx context.Context) bool { return h.settlements.waitEmpty(ctx) }

// FlushSettlements 把异步终态写队列里已入队但尚未落库的记录立刻写掉并等到队列清空。
//
// 同步模式（未装配 barrier）与队列不支持冲刷面时是 no-op：那时没有队列可冲。
func (h *Handler) FlushSettlements(ctx context.Context) error {
	flusher, ok := h.options.SettlementBarrier.(SettlementFlusher)
	if !ok {
		return nil
	}
	return flusher.FlushSettlements(ctx)
}

// StopSettlements 停异步终态写队列。它排在关连接池之前（见 cmd/cchd 的退出序列）：
// 队列的 worker 仍在写库，先关池会让这些写直接报错。
func (h *Handler) StopSettlements() {
	flusher, ok := h.options.SettlementBarrier.(SettlementFlusher)
	if !ok {
		return
	}
	flusher.StopSettlements()
}

// ServeHTTP 承载一条数据面请求。
//
// 顺序即契约：路由查表 → 建上下文（不读正文）→ 跑守卫链（鉴权先于解压）→ 选路 → 转发 →
// 写响应；任一步的失败都翻译成 Node 一致形状的错误响应，绝不把内部错误原样吐给客户端。
func (h *Handler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	// 聚合式模型列表先判：它们的形状与开行语义与其它端点完全不同（不转发、不开行、
	// 只做一次认证），故不进下面的守卫链路径。未接线上游目录时不接管（回退 Node）。
	if spec, ok := matchModelListRoute(strings.ToUpper(request.Method), strings.ToLower(egress.NormalizePath(request.URL.Path))); ok &&
		h.options.ModelCatalog != nil {
		h.serveModelListRequest(writer, request, spec)
		return
	}
	spec, ok := matchRoute(request.Method, request.URL.Path)
	if !ok {
		h.fallback(writer, request)
		return
	}

	startedAt := nowOr(h.options.Now)
	// 每请求一个可取消上下文：客户端断开时它先取消，转发与拨号据此收敛。
	requestCtx, cancel := context.WithCancel(request.Context())
	defer cancel()

	pc, err := pctx.New(pctx.Init{
		Method:       request.Method,
		Path:         request.URL.Path,
		Query:        request.URL.RawQuery,
		Headers:      request.Header,
		Body:         request.Body,
		ClientIP:     h.options.ClientIP(request),
		ProtocolFrom: spec.Family,
		Logger:       h.logger,
		Now:          h.options.Now,
	})
	if err != nil {
		h.writeGuardResponse(writer, nil, guard.BuildError(http.StatusBadRequest, "请求上下文构造失败", ""))
		return
	}
	state := &RequestState{
		PC:         pc,
		Format:     spec.Format,
		StartedAt:  startedAt,
		selections: map[int64]route.Result{},
		trace:      newRoutingTraceRecorder(startedAt),
	}

	// 正文访问器按需构造：第一次有人要正文时读体（于是解压发生在鉴权之后——鉴权是链的首步）。
	body := newBodyAccess(requestCtx, pc, h.options.BodyOptions)
	// 正文的准入占位覆盖「原文与树都还可能在读」的整段驻留期，故在请求终态（本函数返回）归还：
	// 守卫抢答、转发失败、客户端断开、流式结束四条路都要归还，用 defer 而不是逐路写一遍。
	// 树在 forward 内另有更早的释放点（body.releaseTree），但那时转发与回放还要读原文，
	// 所以额度不能跟着树一起还。
	defer body.release()

	deps := h.options.Base
	deps.Body = body.factory
	// responses 路由的 `input` 归一（主动型整流器）：Node 在 guard pipeline **之前**归一
	// （proxy-handler.ts:113），使过滤器、建行审计与转换器看到同一份形状。
	// 只在 /v1/responses 生效（Node 的判定就是 originalFormat === "response"）。
	if spec.Format == convert.FormatResponse {
		deps.Body = wrapResponsesInputBodyFactory(deps.Body, state, func() rectify.Switches {
			return rectifySwitches(requestCtx, h.options.Base.Settings, h.logger)
		}, h.logger)
	}
	deps.RequestContext = func(*pctx.Context) context.Context { return requestCtx }
	// 端点因子（Node session.getEndpointPolicy().allowRawCrossProviderFallback）：只有原始透传
	// 端点（count_tokens / responses/compact）为真，源与转发候选取的是同一个 spec.RawPassthrough
	// （见 routes.go 的族表），故不另建一份路径表。会话守卫拿它乘系统设置才是
	// Node `isRawCrossProviderFallbackEnabled()` 的完整值。
	deps.EndpointRawPassthrough = spec.RawPassthrough
	// 会话绑定结果是每请求事实，而 pctx 刻意不带会话状态：这里用「按请求的记录视图」把它
	// 交给请求日志开行（messageContext 步骤），不引入按上下文索引的全局表。
	sessions := newSessionCapture(deps.Sessions)
	deps.Sessions = sessions
	deps.SessionLookup = sessions.lookup
	// 限流：进程级实例共享窗口与并发记账状态，但并发额度的原子记账必须用**本次请求**的
	// 物理会话 id（会话步骤排在限流步骤之前，结果就在上面那个视图里）。
	bindSessionLimiter(&deps, sessions)
	// 回放同理按请求构造：身份来自本请求过滤后的正文，owner claim 也只能属于本请求。
	if session := newReplaySession(requestCtx, h.options.Replay, pc, body, spec.Format, h.logger); session != nil {
		state.replay = session
		deps.Replay = session
	}
	if h.options.Adapters != nil {
		// 适配器是进程级共享实例，正文与会话查询是每请求事实：用视图注入，不改共享字段。
		if h.options.Adapters.Provider != nil {
			deps.Provider = h.options.Adapters.Provider.WithBody(body.factory)
		}
		if h.options.Adapters.Message != nil {
			deps.MessageContext = h.options.Adapters.Message.WithBody(body.factory, deps.SessionLookup)
		}
	}
	if setter, ok := deps.Provider.(guard.ProviderFilterSetter); ok {
		deps.Provider = setter.WithProviderFilter(h.checkpointProviderFilter(state, body))
	}
	if pinner, ok := deps.Provider.(guard.CheckpointOriginPinner); ok {
		// 约束要等鉴权与正文步骤跑完才能算出，故传函数、由选路时求值。
		deps.Provider = pinner.WithCheckpointOrigin(func() int64 {
			constraint := h.checkpointConstraintFor(state, body)
			if constraint.kind != checkpointConstraintOrigin {
				return 0
			}
			return constraint.origin.providerID
		})
	}
	chain, err := guard.Assemble(deps, spec.Policy)
	if err != nil {
		h.logger.Error("dataplane.chain_build_failed", map[string]any{"path": request.URL.Path, "error": err.Error()})
		h.writeGuardResponse(writer, state, guard.BuildError(http.StatusInternalServerError, "守卫链装配失败", ""))
		return
	}

	response, err := chain.Run(pc)
	// 会话身份在链上已定（会话步骤早于限流与选路），此刻取一次留给错误体与会话观测共用。
	if bound, ok := sessions.lookup(pc); ok {
		state.sessionID = bound.SessionID
	}
	if err != nil {
		// 无可用供应商**不是步骤失败**：Node 的 resolver 返回 null 后继续走到转发层，
		// 由转发层给出 503 `no_available_providers`（生产实测与 Node 逐字段对照得来）。
		// 若并入下面的 500，客户端会看到 internal_server_error 而非可重试语义。
		if errors.Is(err, guard.ErrNoProviderAvailable) {
			if constraint := h.checkpointConstraintFor(state, body); constraint.active() {
				var diagnostic *guard.NoProviderDiagnostic
				var noProvider *guard.NoProviderError
				if errors.As(err, &noProvider) {
					d := noProvider.Diagnostic()
					diagnostic = &d
				}
				h.rejectCheckpointConstraint(writer, requestCtx, state, constraint, checkpointRejectionStageGuardNoProvider, diagnostic)
				return
			}
			fields := map[string]any{"path": request.URL.Path}
			// 归因：响应契约不可动（Node 同形），但日志必须能把两种成因分开——
			// 「模型没人支持」与「供应商全不可用」此前共用这一条 503，用户只能靠猜。
			// 事件名保持可聚合的 dataplane.no_provider_available，成因放在 diagnostic.cause。
			var noProvider *guard.NoProviderError
			if errors.As(err, &noProvider) {
				diagnostic := noProvider.Diagnostic()
				fields["model"] = diagnostic.RequestedModel
				fields["clientFormat"] = diagnostic.ClientFormat
				fields["cause"] = diagnostic.Cause
				fields["modelSupportedProviders"] = diagnostic.ModelSupportedProviders
				fields["totalProviders"] = diagnostic.TotalProviders
				fields["reasonCounts"] = diagnostic.ReasonCountsLine()
				fields["summary"] = diagnostic.Summary()
				// 唯一候选被低速会话冷却剔掉，是这个会话在该冷却期内反复 503 的成因。
				// 链上无从表达（压根没有候选），故直接记进请求状态，终态时与链留痕合并计数。
				state.recordDiverts(noProviderDivertedAll(diagnostic))
			}
			// 身份归因：这条 503 不建 message_request 行，此事件是唯一的可观测面，
			// 没有身份就只能靠时间对齐猜是哪个用户/会话。
			//
			// 会话 id 只有在会话步跑过且绑定成功时才拿得到（原始透传链没有会话步，
			// 未装配绑定实现时也为空），取不到就不写字段——零值冒充真实身份会让归因反向误导。
			// user/key id 来自鉴权步（四个预设都有 auth 步），但仍按 ok 判定而非假定；
			// 两者都是标识不是凭据，可入日志（APIKey 明文绝不入日志）。
			if state.sessionID != "" {
				fields["sessionId"] = state.sessionID
			}
			if auth, ok := pc.Auth(); ok {
				fields["userId"] = auth.UserID
				fields["keyId"] = auth.KeyID
			}
			h.logger.Warn("dataplane.no_provider_available", fields)
			h.settleFailure(requestCtx, state, http.StatusServiceUnavailable, "无可用供应商")
			// 详细体只在 verbose_provider_error 打开时给出；关闭时是逐字节固定的简洁体
			// （改造前的行为，也是 Node 的默认支，见 no_provider_verbose.go）。
			response := guard.BuildError(
				http.StatusServiceUnavailable, "No available providers", "no_available_providers",
			)
			if noProvider != nil && h.verboseProviderError(requestCtx) {
				response = verboseNoProviderResponse(noProvider.Diagnostic())
			}
			h.writeGuardResponse(writer, state, response)
			return
		}
		// 步骤自身失败（不是拦截）：Node 同样翻成 500，只是文案更具体。
		h.logger.Error("dataplane.guard_step_failed", map[string]any{
			"path":  request.URL.Path,
			"error": err.Error(),
		})
		h.writeGuardResponse(writer, state, guard.BuildError(http.StatusInternalServerError, "请求处理失败", ""))
		return
	}
	if response != nil {
		h.writeGuardResponse(writer, state, response)
		return
	}

	// 行已开好（messageContext 是链的最后一步）：转发前登记活流。续租节奏由实现侧的
	// 定时器决定，本层不按帧、也不持有正文。
	if id, ok := pc.MessageRequestID(); ok && h.options.LiveLeases != nil {
		h.options.LiveLeases.Track(id)
		defer func() {
			if failure := recover(); failure != nil {
				h.options.LiveLeases.Release(id)
				panic(failure)
			}
		}()
	}

	// 会话观测在这之后开启：链上早退（限流拦截、预热抢答等）不算一次真实会话，
	// 与 Node 的 `!warmupMaybeIntercepted` 排除同判。收尾用 defer 而不是在每条
	// 返回路径上都写一遍——它必须在成功、失败、客户端断开三条路上都执行（计数不能泄漏）。
	//
	// 同时在这里（**守卫链之后**，鉴权已完成）取一次客户端请求侧的思考强度：
	// 它要进终态探针（`thinking_effort_forwarded`）与客户端侧审计做对照。
	// 不放在请求入口是因为读体即解压：必须等鉴权通过，与上面「正文访问器按需构造」同一条纪律。
	h.captureRequestedEffort(state, spec, body)
	captureRequestedServiceTier(state, body)
	lease := h.startTelemetry(requestCtx, state, spec, body, sessions, clientRequestURL(request))
	state.telemetry = lease
	// 响应正文的有界捕获：开关与上限都在装配时定，这里只判「本请求要不要捕」。
	//
	// 它是**旁路**捕获：只记录已交给客户端的字节，不参与交付路径，也不缓冲整流。
	state.responseCapture = h.newResponseCapture(state)
	// request.before 相位快照的头来自**客户端原始头**（Node 的 filterClientRequestSnapshotHeaders
	// 在守卫链里采集），正文与 messages 复用请求工件那一份（同一批数据，不另存一次）。
	state.clientHeaders = h.clientSnapshotHeaders(request)
	h.captureRequestSnapshot(state, body)
	defer h.finishResponseArtifacts(state, lease)
	defer h.finishTelemetry(state, lease)

	h.forward(writer, request, requestCtx, state, spec, body, deps)
}

// forward 执行选路后的转发，并把结果写成客户端响应。
func (h *Handler) forward(
	writer http.ResponseWriter,
	request *http.Request,
	requestCtx context.Context,
	state *RequestState,
	spec routeSpec,
	body *bodyAccess,
	deps guard.Deps,
) {
	pc := state.PC
	selection, ok := pc.Provider()
	if !ok || selection.ProviderID == 0 {
		// Node 在无可用供应商时返回 503（provider === null 分支）。
		h.settleFailure(requestCtx, state, http.StatusServiceUnavailable, "无可用供应商")
		h.writeGuardResponse(writer, state, guard.BuildError(
			http.StatusServiceUnavailable, "无可用供应商", "",
		))
		return
	}
	if wait, blocked := h.checkCompactGuard(state, selection.ProviderID, body); blocked {
		message := compactBlockedMessage(wait)
		h.settleFailure(requestCtx, state, http.StatusBadRequest, message)
		h.writeGuardResponse(writer, state, guard.BuildError(http.StatusBadRequest, message, ""))
		return
	}
	constraint := h.checkpointConstraintFor(state, body)
	if constraint.kind == checkpointConstraintConflict || constraint.kind == checkpointConstraintModelMismatch ||
		(constraint.kind == checkpointConstraintOrigin && selection.ProviderID != constraint.origin.providerID) {
		stage := checkpointRejectionStageInitialSelection
		switch constraint.kind {
		case checkpointConstraintConflict:
			stage = checkpointRejectionStageConstraintConflict
		case checkpointConstraintModelMismatch:
			stage = checkpointRejectionStageModelMismatch
		}
		h.rejectCheckpointConstraint(writer, requestCtx, state, constraint, stage, nil)
		return
	}

	facts := h.selectionFacts(state, body, deps)
	// 原始透传端点的「不重试、不切换」由候选携带：它同时是 forward 的竞速前置条件，
	// 两处必须取同一个来源（见 routes.go 的 RawPassthrough 注释）。
	facts.RawPassthrough = spec.RawPassthrough
	if constraint.kind == checkpointConstraintOrigin {
		facts.ProviderFilter = constraint.allowsProvider
		facts.CheckpointOrigin = constraint.origin.providerID
	}
	candidate, capture, err := h.options.Candidates.Candidate(requestCtx, selection, facts)
	if err != nil || candidate == nil {
		h.logger.Error("dataplane.candidate_failed", map[string]any{
			"providerId": selection.ProviderID,
			"error":      errorText(err),
		})
		h.settleFailure(requestCtx, state, http.StatusServiceUnavailable, "供应商候选不可用")
		h.writeGuardResponse(writer, state, guard.BuildError(
			http.StatusServiceUnavailable, "供应商候选不可用", "",
		))
		return
	}
	if constraint.kind == checkpointConstraintOrigin {
		filtered, compatible := filterCandidateForCheckpoint(candidate, constraint.origin)
		if !compatible {
			h.rejectCheckpointConstraint(writer, requestCtx, state, constraint, checkpointRejectionStageCandidateFilter, nil)
			return
		}
		candidate = filtered
	}
	state.recordSelection(selection.ProviderID, capture)
	state.ProviderGroupTag = facts.ProviderGroupTag
	state.UserGroup = facts.Group
	state.ProviderMultiplier = costMultiplierOf(capture)
	// 会话详情里的供应商字段此刻才存在（Node 在 forwarder 选中供应商后写），用与观测
	// 上下文同源的请求上下文写：这条不受客户端断开影响（转发才开始）。
	if h.options.Telemetry != nil && state.telemetry.Identity != "" {
		h.options.Telemetry.ProviderSelected(requestCtx, state.telemetry, selection.ProviderID, candidate.Provider.Name)
	}

	fwd := h.options.Forward
	if h.options.ModelUnavailable != nil {
		// 保留原有熔断记账，只在同一次失败上补记模型不可用提示。
		fwd.RecordFailure = wrapRecordFailure(facts, h.options.ModelUnavailable, fwd.RecordFailure)
	}
	// 整流器开关：六个 enable_*_rectifier，回落到 Node 默认（全开）的语义见 rectifySwitches。
	fwd.RectifySwitches = func(ctx context.Context) rectify.Switches {
		return rectifySwitches(ctx, h.options.Base.Settings, h.logger)
	}
	fwd.Settle = func(ctx context.Context, target *pctx.Context, result *forward.Result, failure *forward.Failure) error {
		return h.settler(state).NonStream(ctx, target, result, failure)
	}
	fwd.Select = func(ctx context.Context, excludeIDs []int64) (*forward.Candidate, error) {
		seen := make(map[int64]bool, len(excludeIDs)+2)
		excluded := make([]int64, 0, len(excludeIDs)+2)
		for _, id := range excludeIDs {
			if !seen[id] {
				seen[id] = true
				excluded = append(excluded, id)
			}
		}
		for {
			nextFacts := facts
			nextFacts.ExcludeIDs = excluded
			next, nextCapture, selectErr := h.options.Candidates.Failover(ctx, nextFacts)
			if selectErr != nil {
				return nil, selectErr
			}
			if next == nil || next.Provider.ID == 0 || seen[next.Provider.ID] {
				return nil, nil
			}
			if constraint.kind == checkpointConstraintOrigin {
				filtered, compatible := filterCandidateForCheckpoint(next, constraint.origin)
				if !compatible {
					seen[next.Provider.ID] = true
					excluded = append(excluded, next.Provider.ID)
					continue
				}
				next = filtered
			}
			if _, blocked := h.compactProviderBlocked(state, next.Provider.ID); blocked {
				seen[next.Provider.ID] = true
				excluded = append(excluded, next.Provider.ID)
				continue
			}
			state.recordSelection(next.Provider.ID, nextCapture)
			// 故障转移后的倍率与分组标签取**新的**选中供应商：计费基准是实际服务本次请求的那家。
			state.ProviderMultiplier = costMultiplierOf(nextCapture)
			if nextCapture.Provider != nil {
				if nextCapture.Provider.GroupTag != nil {
					state.ProviderGroupTag = *nextCapture.Provider.GroupTag
				} else {
					state.ProviderGroupTag = ""
				}
			}
			return next, nil
		}
	}
	fwd.Facts, err = h.planFacts(pc, spec, body)
	if err != nil {
		// 正文取不到就**不得转发**：往下走会以 Content-Length: 0 把空请求送到上游，
		// 上游只会回一句与真实原因无关的 400（如 magpie 的 expected a JSON object），
		// 而客户端与运维都看不出「网关把正文丢了」。
		//
		// 细节（failureKind、字节计数、解压器原文）只进日志（上面的 Warn），客户端只拿
		// bodyUnavailableResponse 给的一档（见那里的分档依据）。
		status, message := bodyUnavailableResponse(err)
		h.settleFailure(requestCtx, state, status, message)
		h.writeGuardResponse(writer, state, guard.BuildError(status, message, ""))
		return
	}
	// 流式名额在正文已知后、首次上游尝试前申请：内层重试/竞速/切换共用这一个名额，
	// defer 覆盖正常结束、失败、取消与结算屏障的整段交付期。
	slot, err := h.acquireStreamSlot(pc, fwd.Facts.Client.Body)
	if err != nil {
		h.logger.Warn("dataplane.stream_admission_rejected", map[string]any{
			"path": pc.Path(), "limit": h.streams.Stats().MaxConcurrent, "error": err.Error(),
		})
		h.settleFailure(requestCtx, state, http.StatusServiceUnavailable, streamConcurrencyRejectedMessage)
		h.writeGuardResponse(writer, state, guard.BuildError(
			http.StatusServiceUnavailable, streamConcurrencyRejectedMessage, "",
		))
		return
	}
	defer slot.Release()
	// 判断本次请求正文是否可安全重放；仅用于提交前未分类 gate_error 的一次补试。
	ambiguousRetrySafe := false
	if body != nil && body.access != nil && state != nil && state.PC != nil {
		tree, treeErr := body.json()
		if treeErr != nil {
			h.logger.Warn("dataplane.ambiguous_retry_safety_failed", map[string]any{"path": state.PC.Path(), "error": treeErr.Error()})
		} else if tree != nil {
			ambiguousRetrySafe = checkpointContinuationReplaySafe(state.PC.Path(), tree)
		}
	}
	// 正文树到此不再需要：选路（亲和指纹已在守卫阶段预算）、计划字节（planFacts 刚取走
	// 补丁后的那份）与观测事实各已取所需。现在放掉它，省下一份与正文同量级的常驻；原文
	// 与已物化的补丁字节保留，后续 Bytes（回放、定点重写）不受影响。
	//
	// 必须晚于上面三个一次性消费点：思考强度（captureRequestedEffort）、codex 档位
	// （captureRequestedServiceTier）与会话观测/工件（startTelemetry、captureRequestSnapshot）。
	body.releaseTree()
	// 供应商并发名额的登记缝（每请求一份：会话身份是每请求事实）。
	// 未接线时为 nil，forward 整段跳过；**不按统计开关短路**——执法与开关无关，
	// 而这里还不知道本次会落到哪家（见 provider_concurrencyForRequest 的注释）。
	fwd.ProviderInFlight = h.providerConcurrencyForRequest(state)
	// 整流器审计的落点：与 responses `input` 归一共用同一份条目集合，终态一次追加（见
	// specialSettingsAppendEntries）。用回调而不是让 forward 依赖请求状态，保持转发层
	// 只做协议与重试。
	fwd.RectifierAudit = state.appendRectifierAudit
	// 计费的备选基准是**客户端请求的**模型名：重定向后的名字由计划决定，两者都在结算时
	// 才用得上，故在此一次性捕获（结算发生在响应之后，那时正文已不可读）。
	state.Model = fwd.Facts.Client.Model

	streamOptions := h.options.Stream
	streamOptions.Format = spec.Format
	streamOptions.ForceGate = spec.ForceGate
	streamOptions.AmbiguousRetrySafe = ambiguousRetrySafe
	// 门控模式逐请求解析：设置快照优先、env 兜底，回放 owner 强制 enforce
	// （见 gate_mode.go 的判据与出处）。
	streamOptions.GateMode = h.gateModeForRequest(requestCtx, state)
	streamOptions.StartedAt = state.StartedAt
	streamOptions.Settle = streamSettler{handler: h, state: state}
	// 二级闸的处置回调：每次降速判定都要能标慢**这一家×这个模型**。
	// 未接线时返回 nil，forward 整段跳过（行为与接线前逐字一致）。
	streamOptions.OnPostCommitSlow = h.postCommitSlow(state, requestCtx)

	result, err := h.forwardStream(requestCtx, pc, candidate, fwd, streamOptions, spec, state, constraint)
	h.observeSessionActivityResult(requestCtx, state, result)
	if result == nil {
		h.logger.Error("dataplane.forward_failed", map[string]any{"error": errorText(err)})
		status, message := h.failoverStatusFor(requestCtx, errorFailure(nil, err))
		// 状态型字段跨线无承载属**客户端请求**的问题（不是上游/网关故障）：计划阶段就已 fail-closed，
		// 且 attempt 对计划错误不重试、不换供应商。故这里翻成 400 并把字段名交给客户端自查，
		// 不走「上游不可用」类文案。
		if mappedStatus, mappedMessage, ok := statefulConversionStatus(err); ok {
			status, message = mappedStatus, mappedMessage
		}
		h.settleFailure(requestCtx, state, status, message)
		h.writeGuardResponse(writer, state, guard.BuildError(status, message, ""))
		return
	}
	if result.Stream != nil {
		// 流已提交：正文由 forward 的门控与泵按需交付，本包只负责写与 flush。
		h.recordStreamUpstream(state, result)
		h.pumpStream(writer, request, result, state)
		return
	}
	h.recordCompactForwardResult(state, result, err)
	h.recordCheckpointOriginResult(state, result, err)
	if err != nil {
		// 全部尝试耗尽：终态已由 forward 的结算缝落库，这里只把最后归因翻成响应。
		failure := errorFailure(&result.Result, err)
		status, message, genericCopy := h.failoverPresentation(requestCtx, failure)
		// 最终失败确因判慢（所有候选都被判慢或判慢后无替代可换）：客户端仍是零字节，
		// 改回可重试的 503 + 重试头，触发 agent 自行重试。其余失败不进这条。
		retryResponse, slowRateAbort := slowRateRetryResponse(state, failure)
		if slowRateAbort {
			status = retryResponse.Status
		}
		// 没走到交付路径也要记归因码：否则 response.after 的 meta 会缺 statusCode，
		// 详情页会把「失败的请求」显示成「没有响应」。
		h.recordFailureStatus(state, status)
		h.recordUpstream(state, planViewOf(&result.Result), result.Headers)
		// 全部候选都因并发上限满员时回 Node 同形的限流信封（429 + 七字段），
		// 而不是笼统的「上游失败」——客户端据此才能分辨该退避还是该换 key。
		if block, ok := saturationRateLimitBlock(failure); ok {
			h.writeGuardResponse(writer, state, guard.BuildRateLimitError(block))
			return
		}
		if slowRateAbort {
			h.writeGuardResponse(writer, state, retryResponse)
			return
		}
		// 签发方锁定的续写在提交前撞上 gate_error：details 与可见说明在此一并给出。
		h.logCheckpointGateError(state, constraint, result, failure)
		h.writeGuardResponse(writer, state,
			checkpointGateErrorResponse(status, message, genericCopy, constraint, result, failure))
		return
	}
	h.recordUpstream(state, planViewOf(&result.Result), result.Headers)
	h.writeForwardResult(writer, requestCtx, result, state)
}

// selectionFacts 取本次选路所需的请求级事实。
func (h *Handler) selectionFacts(state *RequestState, body *bodyAccess, deps guard.Deps) SelectionFacts {
	facts := SelectionFacts{Format: state.Format}
	if auth, ok := state.PC.Auth(); ok {
		facts.KeyID = auth.KeyID
	}
	if body != nil {
		if tree, err := body.json(); err == nil {
			facts.Model = bodyModel(tree)
		}
	}
	if deps.ProviderGroupTag != nil {
		if selection, ok := state.PC.Provider(); ok {
			facts.ProviderGroupTag = deps.ProviderGroupTag(selection)
		}
	}
	// 选路过滤与计费都用**有效分组**（密钥级 > 用户级 > 默认）：route 侧拿到该值时是拿它
	// 与供应商的 group_tag 求交，故不能用供应商自己的标签反过来当用户分组（那会让故障转移
	// 按「上一家的分组」过滤候选）。未接上该钩子的测试装配退化为供应商标签。
	facts.Group = facts.ProviderGroupTag
	if h.options.EffectiveGroup != nil {
		if effective := h.options.EffectiveGroup(state.PC); effective != "" {
			facts.Group = effective
		}
	}
	return facts
}

// declaresRequestBody 报告客户端是否声明了正文（长度大于零或分块）。
func declaresRequestBody(headers http.Header) bool {
	if strings.TrimSpace(headers.Get("Transfer-Encoding")) != "" {
		return true
	}
	return ingress.DeclaredContentLength(headers) > 0
}

// planFacts 构造转发计划所需的会话级事实。
//
// 正文读不出来时报错而不是给出空正文：调用方据此本地拒绝（见 forward）。客户端本来就
// 没带正文（如 GET 类端点）时不算错误，出站正文为空与入站一致——除非端点本身要求正文
// （spec.RequiresBody），那时空 POST 就是坏请求，同样本地拒掉。
func (h *Handler) planFacts(pc *pctx.Context, spec routeSpec, body *bodyAccess) (forward.PlanFacts, error) {
	headers := pc.Headers().Clone()
	payload, err := body.bytes()
	if failure := bodyFailure(pc, spec, headers, body, payload, err); failure != nil {
		h.logBodyUnavailable(pc, headers, failure)
		return forward.PlanFacts{}, failure
	}
	var clientMetadata any
	model := ""
	if tree, jsonErr := body.json(); jsonErr == nil {
		model = bodyModel(tree)
		clientMetadata = tree["client_metadata"]
	}
	auth, _ := pc.Auth()
	return forward.PlanFacts{
		Client: forward.ClientRequest{
			Method:  pc.Method(),
			Path:    pc.Path(),
			Query:   pc.Query(),
			Headers: headers,
			Format:  spec.Format,
			Model:   model,
			Body:    payload,
			HasBody: len(payload) > 0,
			// 网关注入的正文键要在转换层排除：它们是网关为同线上游缓存补的，不是客户端约束。
			GatewayInjectedBodyFields: pc.GatewayInjectedBodyFields(),
			UserID:                    auth.UserID,
			KeyID:                     auth.KeyID,
			Turn:                      forward.ExtractClientTurn(clientMetadata, headers),
		},
		ClientUserAgent: headers.Get("User-Agent"),
		// 供应商级参数覆写：每请求一份——gemini 的覆写要看客户端路径，而审计条目与缓存 TTL
		// 都是本次请求的产物（见 forward.ProviderOverrideApplier）。
		Overrides: forward.NewProviderOverrideApplier(pc.Path()),
	}, nil
}

// settleFailure 在没有转发的失败路径上补一次终态入账（有转发时由 forward 负责，绝不重复）。
func (h *Handler) settleFailure(ctx context.Context, state *RequestState, status int, message string) {
	if _, settled := state.PC.Settlement(); settled {
		return
	}
	failure := &forward.Failure{StatusCode: status, Internal: true, Message: message}
	if err := h.settler(state).NonStream(ctx, state.PC, &forward.Result{
		StatusCode: status,
		StartedAt:  state.StartedAt,
		EndedAt:    nowOr(h.options.Now),
	}, failure); err != nil {
		h.logger.Warn("dataplane.settle_failed", map[string]any{"error": err.Error()})
	}
}

// liveLeaseAwaitTimeout 是异步终态写「等到真正落库」的封顶。
//
// 它只用于给等待协程收口，与巡检阈值无关：超过它的行由巡检按年龄兜底。取值远大于任何
// 正常队列积压，也远大于实测最长流；它不是「流时长上限」。
const liveLeaseAwaitTimeout = 6 * time.Hour

// settler 返回本请求的结算器，并在终态实际落库后释放活流登记。
//
// 同步写：Settle 返回即已落库，直接释放。异步写：Settle 只入队，必须经 SettlementBarrier
// 等到队列真正写完（或报错）再释放——流屏障的 5 秒只是请求侧的等待上限，不能当作落库判据。
// 队列降级为同步写或条目根本不在队列里时，AwaitSettlement 立即返回，不会漏掉释放。
func (h *Handler) settler(state *RequestState) Settler {
	inner := h.options.Settlers(state)
	if h.options.LiveLeases == nil {
		return inner
	}
	return leasedSettler{inner: inner, handler: h, state: state}
}

// leasedSettler 在结算器返回后释放活流登记（两条终态路径语义相同）。
type leasedSettler struct {
	inner   Settler
	handler *Handler
	state   *RequestState
}

func (s leasedSettler) NonStream(
	ctx context.Context,
	pc *pctx.Context,
	result *forward.Result,
	failure *forward.Failure,
) error {
	defer s.handler.releaseLiveLease(s.state)
	return s.inner.NonStream(ctx, pc, result, failure)
}

func (s leasedSettler) Stream(ctx context.Context, pc *pctx.Context, outcome forward.StreamOutcome) error {
	defer s.handler.releaseLiveLease(s.state)
	return s.inner.Stream(ctx, pc, outcome)
}

// releaseLiveLease 释放本请求的行登记；写入失败也释放——那一行已无在途写者，应尽早交回
// 巡检按年龄判定，而不是让租约把它永远挡在候选之外。
func (h *Handler) releaseLiveLease(state *RequestState) {
	if h.options.LiveLeases == nil || state == nil || state.PC == nil {
		return
	}
	id, ok := state.PC.MessageRequestID()
	if !ok {
		return
	}
	barrier := h.options.SettlementBarrier
	if barrier == nil {
		h.options.LiveLeases.Release(id)
		return
	}
	go func() {
		waitCtx, cancel := context.WithTimeout(context.Background(), liveLeaseAwaitTimeout)
		defer cancel()
		if err := barrier.AwaitSettlement(waitCtx, id); err != nil {
			h.logger.Debug("dataplane.live_lease_await_incomplete", map[string]any{
				"messageRequestId": id,
				"timedOut":         errors.Is(err, context.DeadlineExceeded),
				"error":            err.Error(),
			})
		}
		h.options.LiveLeases.Release(id)
	}()
}

// bodyFailure 把「正文不可用」归成可诊断的一档；正文可用时返回 nil。
//
// 三档不由 guard 决定，因为它们要的是入站头与端点语义：入站本来就空（empty_inbound）、
// 声明了正文却读到零字节（declared_but_empty）、以及端点要求正文但客户端没发。
func bodyFailure(
	pc *pctx.Context,
	spec routeSpec,
	headers http.Header,
	body *bodyAccess,
	payload []byte,
	err error,
) *guard.BodyFailure {
	if err != nil {
		var failure *guard.BodyFailure
		if errors.As(err, &failure) {
			return failure
		}
		// 未分类的读体错误（如访问器类型不符）：按「没有读取器」记，至少不丢诊断。
		return &guard.BodyFailure{Kind: guard.BodyFailureBodyTaken, Err: err}
	}
	if len(payload) > 0 {
		return nil
	}
	readBytes, decodedBytes := body.counts()
	switch {
	case declaresRequestBody(headers):
		// 声明了正文却解出零字节：同样是「正文丢了」，不能拿空请求去问上游。
		return &guard.BodyFailure{
			Kind:         guard.BodyFailureDeclaredButEmpty,
			ReadBytes:    readBytes,
			DecodedBytes: decodedBytes,
			Err:          errors.New("正文声明了长度，解出来却是空"),
		}
	case spec.RequiresBody && pc.Method() == http.MethodPost:
		// 端点本身要求正文（如三条主对话线）：空 POST 送上去只会换来一句与真实原因
		// 无关的上游 400（生产上即 magpie 的 expected a JSON object），在本地拒更诚实。
		return &guard.BodyFailure{
			Kind:         guard.BodyFailureEmptyInbound,
			ReadBytes:    readBytes,
			DecodedBytes: decodedBytes,
			Err:          errors.New("入站没有正文"),
		}
	default:
		// 无正文且未声明的请求（GET 类、族透传里合法的无体 POST）照常放行。
		return nil
	}
}

// logBodyUnavailable 写「正文为什么没到上游」的诊断日志。
//
// failureKind 是分档的判据，字节计数说明字节到底走没走到我们手上：readBytes>0 而
// decodedBytes=0 就是「客户端发了、我们没解出来」的铁证，两个都为 0 则是入站本来就空。
// 这些细节只进日志，对客户端只给一句可读结论（见 forward）。
func (h *Handler) logBodyUnavailable(pc *pctx.Context, headers http.Header, failure *guard.BodyFailure) {
	h.logger.Warn("dataplane.request_body_unavailable", map[string]any{
		"endpoint":           pc.Path(),
		"failureKind":        string(failure.Kind),
		"encoding":           headers.Get("Content-Encoding"),
		"declaredCompressed": ingress.DeclaredContentLength(headers),
		"readBytes":          failure.ReadBytes,
		"decodedBytes":       failure.DecodedBytes,
		"contentLength":      headers.Get("Content-Length"),
		"transferEncoding":   headers.Get("Transfer-Encoding"),
		"contentType":        headers.Get("Content-Type"),
		"userAgent":          headers.Get("User-Agent"),
		"error":              failure.Error(),
	})
}

// bodyFailureKind 取正文失败的诊断档；不是这类错误时返回空串。
func bodyFailureKind(err error) guard.BodyFailureKind {
	var failure *guard.BodyFailure
	if errors.As(err, &failure) {
		return failure.Kind
	}
	return ""
}

// bodyUnavailableResponse 把正文不可用的诊断档翻成客户端可见的状态码与文案。
//
// 分档即处置：进程容量拒绝是服务端瞬时过载（等并发降下来重试就能过），单条体积越界是
// 客户端请求太大（重试无用，413），入站本来就空是坏请求（400），其余（解压失败、非 JSON
// 对象、声明了正文却读不到、正文已被取走）取 503：这类失败不是客户端的请求语义错，
// 且 4xx 不触发 agent 重试，5xx 会。
func bodyUnavailableResponse(err error) (int, string) {
	switch bodyFailureKind(err) {
	case guard.BodyFailureBodyBudgetExhausted:
		return http.StatusServiceUnavailable,
			"gateway busy: request body budget exhausted, retry after lowering concurrency"
	case guard.BodyFailureTooLarge:
		return http.StatusRequestEntityTooLarge, "request body too large"
	case guard.BodyFailureEmptyInbound:
		return http.StatusBadRequest, "invalid request body: request body is empty"
	default:
		return http.StatusServiceUnavailable, "invalid request body: 网关未能解出请求正文"
	}
}

// streamSettler 把流式终态交给按请求绑定的结算器。
type streamSettler struct {
	handler *Handler
	state   *RequestState
}

// SettleStream 实现 forward.StreamSettler。
//
// 次序即回放的终态屏障：先落账（计费），再允许 completed 出现。反过来会出现「缓存里已有
// completed 条目、账本行却仍未终态」的窗口，重放命中时账目就少一行。
func (s streamSettler) SettleStream(ctx context.Context, outcome forward.StreamOutcome) error {
	if s.handler == nil {
		return nil
	}
	err := s.handler.settler(s.state).Stream(ctx, s.state.PC, outcome)
	// 无论结算成败都收尾回放：失败终态必须 abort（绝不让半截流被重放命中），
	// 而结算失败本身已有自己的告警路径。
	s.state.replay.completeAfterSettle(ctx, outcome)
	return err
}

// fallback 把未实现的路由交回 Node；没有回退目标时如实 404。
func (h *Handler) fallback(writer http.ResponseWriter, request *http.Request) {
	if h.options.Fallback == nil {
		// 未承载的路由没有会话步骤，故没有会话 id 可挂。
		h.writeGuardResponse(writer, nil, guard.BuildErrorWithDetails(
			http.StatusNotFound, "本进程未承载该路由", "",
			map[string]any{"path": request.URL.Path}, "",
		))
		return
	}
	h.options.Fallback.ServeHTTP(writer, request)
}

// bodyModel 复刻 ProxySession.request.model 的取法（含 gemini 的 request.model 嵌套）。
func bodyModel(body map[string]any) string {
	if body == nil {
		return ""
	}
	if model, ok := body["model"].(string); ok {
		return model
	}
	if nested, ok := body["request"].(map[string]any); ok {
		if model, ok := nested["model"].(string); ok {
			return model
		}
	}
	return ""
}

// defaultClientIP 取 X-Forwarded-For 首跳，退化到 RemoteAddr。
//
// 与 Node 的 ip_extraction_config 信任链不同：那是入口与出口包的职责（含可信代理判定），
// 本函数只是「入口未接线」时的保守取值，绝不把它当作用户身份依据。
func defaultClientIP(request *http.Request) string {
	if forwarded := request.Header.Get("X-Forwarded-For"); forwarded != "" {
		if first := strings.TrimSpace(strings.Split(forwarded, ",")[0]); first != "" {
			return first
		}
	}
	host, _, err := splitHostPort(request.RemoteAddr)
	if err != nil {
		return request.RemoteAddr
	}
	return host
}

// errorText 安全取错误文案。
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// errOrNil 把「可能为 nil 的 error」归一为空串。
func splitHostPort(address string) (string, string, error) {
	index := strings.LastIndexByte(address, ':')
	if index < 0 {
		return address, "", errors.New("dataplane: 地址不含端口")
	}
	return address[:index], address[index+1:], nil
}

// limitSessionBinder 是限流实现**可选**支持的「按请求会话来源」视图。
//
// 用局部接口而不是 import 具体限流包：数据面不该依赖某个实现，而这条能力是增强项——
// 不支持时退化为「现场生成会话 id + warn」，即今日行为（参见 limit.Config.SessionID）。
type limitSessionBinder interface {
	WithSession(func(*pctx.Context) (string, error)) guard.RateLimiter
}

// bindSessionLimiter 把本请求的会话来源注入限流实现（与 Provider/Message 的 WithBody 同法：
// 进程级共享实例不动，每请求注入一个视图）。
//
// 之所以要这层：并发会话额度记账得用**同一个物理会话 id** 才有原子性，而会话绑定结果由
// sessionCapture 每请求自持——限流服务自己看不到它。
func bindSessionLimiter(deps *guard.Deps, sessions *sessionCapture) {
	if deps == nil || deps.RateLimit == nil {
		return
	}
	if bound, ok := deps.RateLimit.(limitSessionBinder); ok {
		deps.RateLimit = bound.WithSession(sessions.sessionID)
	}
}

// sessionCapture 是会话绑定的每请求记录视图：把 Ensure 的结果留给请求日志开行读取。
//
// 为什么必须是每请求实例：绑定结果与请求一一对应，挂在进程级会泄漏且会串号；而
// guard.Deps.SessionLookup 是「按请求构造」的钩子（见 MessageWriter.WithBody 的说明），
// 本类型正是它的来源。
type sessionCapture struct {
	inner   guard.SessionBinder
	mu      sync.Mutex
	result  guard.SessionResult
	matched bool
}

// newSessionCapture 包裹真实绑定实现；inner 为 nil 时退化为「有调用、无结果」。
func newSessionCapture(inner guard.SessionBinder) *sessionCapture {
	return &sessionCapture{inner: inner}
}

// Ensure 实现 guard.SessionBinder：转发给真实实现并记录结果。
func (c *sessionCapture) Ensure(ctx context.Context, request guard.SessionRequest) (guard.SessionResult, error) {
	if c.inner == nil {
		return guard.SessionResult{}, nil
	}
	result, err := c.inner.Ensure(ctx, request)
	if err != nil {
		return result, err
	}
	c.mu.Lock()
	c.result = result
	c.matched = true
	c.mu.Unlock()
	return result, nil
}

// lookup 供请求日志开行取会话身份；未绑定过时返回 false（两列写 NULL）。
func (c *sessionCapture) lookup(*pctx.Context) (guard.SessionResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.result, c.matched
}

// sessionID 是限流视图的会话来源：返回本次请求的物理会话 id。
//
// 未绑定过时返回空串（不是错误）——限流服务会按 cfg.SessionID 的兜底语义现场生成并留痕，
// 两处各写一套生成口径会比一处退化更难排障。
func (c *sessionCapture) sessionID(*pctx.Context) (string, error) {
	result, ok := c.lookup(nil)
	if !ok {
		return "", nil
	}
	return result.SessionID, nil
}

// bodyAccess 是每请求的正文通路：延迟构造访问器，整个请求复用同一个实例。
type bodyAccess struct {
	once    sync.Once
	access  *guard.BodyAccessor
	err     error
	ctx     *pctx.Context
	options guard.BodyAccessOptions
}

// newBodyAccess 建一个未触发的正文通路。
func newBodyAccess(_ context.Context, pc *pctx.Context, options guard.BodyAccessOptions) *bodyAccess {
	return &bodyAccess{ctx: pc, options: options}
}

// factory 是注入守卫链的工厂：同一请求内多次调用返回同一访问器。
func (b *bodyAccess) factory(*pctx.Context) (guard.BodyAccess, error) {
	b.once.Do(func() {
		b.access, b.err = guard.NewBodyAccessor(b.ctx, b.options)
	})
	if b.err != nil {
		return nil, b.err
	}
	return b.access, nil
}

// json 取解析后的正文；通道未触发时按需触发。
func (b *bodyAccess) json() (map[string]any, error) {
	access, err := b.factory(nil)
	if err != nil {
		return nil, err
	}
	return access.JSON()
}

// bytes 取正文当前字节（守卫链改写过则重新序列化）。
func (b *bodyAccess) bytes() ([]byte, error) {
	access, err := b.factory(nil)
	if err != nil {
		return nil, err
	}
	if accessor, ok := access.(*guard.BodyAccessor); ok {
		return accessor.Bytes()
	}
	return nil, errors.New("dataplane: 正文访问器类型不符")
}

// counts 返回正文读取的字节计数（诊断用）；未触发正文通路时为 0。
func (b *bodyAccess) counts() (readBytes, decodedBytes int64) {
	if b == nil || b.access == nil {
		return 0, 0
	}
	return b.access.BodyCounts()
}

// releaseTree 在正文树不再需要后立即释放它（原文与补丁字节保留，见 guard.BodyAccessor.ReleaseTree）。
//
// 未触发正文通路（整条链没任何步骤要正文）时本就没有树，直接返回——不能为了释放去把访问器
// 建起来，那反而会读一次正文。
func (b *bodyAccess) releaseTree() {
	if b == nil || b.access == nil {
		return
	}
	b.access.ReleaseTree()
}

// release 在请求终态归还正文的准入占位（见 guard.BodyAccessor.Release）。
//
// 与 releaseTree 同一道前置：未触发正文通路时没有占位，不能为了释放去读一次正文。
func (b *bodyAccess) release() {
	if b == nil || b.access == nil {
		return
	}
	b.access.Release()
}
