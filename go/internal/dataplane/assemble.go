package dataplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/appversion"
	"github.com/fanxcv/claude-code-hub-go/go/internal/cfgsync"
	"github.com/fanxcv/claude-code-hub-go/go/internal/clientver"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/health"
	"github.com/fanxcv/claude-code-hub-go/go/internal/ingress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/limit"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pubstatus"
	"github.com/fanxcv/claude-code-hub-go/go/internal/ratelimit"
	"github.com/fanxcv/claude-code-hub-go/go/internal/replay"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
	"github.com/fanxcv/claude-code-hub-go/go/internal/session"
	"github.com/fanxcv/claude-code-hub-go/go/internal/slowrate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
	"github.com/fanxcv/claude-code-hub-go/go/internal/terminal"
	"github.com/fanxcv/claude-code-hub-go/go/internal/upws"
	"github.com/redis/go-redis/v9"
)

// shouldRecordEndpointFailure 复刻 Node 的端点级记账判定（forwarder.ts:2569）：
// 只有超时与系统错误算端点问题，普通 5xx 不算。
//
// 为什么必须窄：端点失败远比供应商失败频繁，照搬「供应商失败即端点失败」会让一个端点
// 因上游偶发 5xx 被熔断，而它其实是健康的。
func shouldRecordEndpointFailure(failure *forward.Failure) bool {
	if failure == nil || failure.EndpointID <= 0 {
		return false
	}
	return failure.StatusCode == timeoutStatusCode || failure.Category == forward.CategorySystemError
}

// timeoutStatusCode 是 Node 判定「超时」的状态码（forwarder.ts:2560 的 isTimeoutError）。
// 它同时决定端点级熔断是否记账：超时算端点问题，普通 5xx 不算。
const timeoutStatusCode = 524

// openSettlementQueue 按写入模式建异步终态写队列。
//
// sync（默认）与任何未知取值都不建实例（返回 nil）：一个拼错的变量不应该让写入改道。
func openSettlementQueue(options StoreOptions, logger *logx.Logger) *terminal.WriteQueue {
	if options.MessageRequestWriteMode != store.MessageWriteAsync {
		return nil
	}
	return terminal.NewWriteQueue(terminal.AsyncOptions{
		MaxPending:    options.MessageRequestAsyncMaxPending,
		BatchSize:     options.MessageRequestAsyncBatchSize,
		FlushInterval: time.Duration(options.MessageRequestAsyncFlushIntervalMS) * time.Millisecond,
		Logger:        logger,
	})
}

// settlementBarrier 把队列适配成数据面的终态等待面。
//
// 必须返回**接口**而不是裸指针：把 nil 的 *WriteQueue 装进接口会得到一个非 nil 接口，
// 后续的 nil 判空会全部失效。
func settlementBarrier(queue *terminal.WriteQueue) SettlementBarrier {
	if queue == nil {
		return nil
	}
	return queue
}

// 本文件是生产装配：把真实包接成 dataplane.Options。cmd/cchd 只调用 NewStoreBacked，
// 不关心内部接了哪些包——装配细节集中在这里，接线缺口也集中在这里（见 Assembly 字段说明）。

// 出厂常量。
const (
	// idleTimeoutCacheSize 是供应商静默超时的进程内缓存容量（条目数等于启用态供应商数）。
	idleTimeoutCacheSize = 4096
)

// StoreOptions 是生产装配参数。
type StoreOptions struct {
	// Pools 是数据库分道，必填。
	Pools *store.Pools
	// Redis 是会话绑定与回放共用的命令连接；nil 表示未配置 Redis（会话退化为每请求独立）。
	Redis redis.UniversalClient
	// Logger 为 nil 时写 stderr。
	Logger *logx.Logger
	// Registry / Bus 是配置失效通道；nil 表示缓存只靠 TTL 自愈。
	Registry *cfgsync.Registry
	Bus      *cfgsync.Bus
	// Fallback 是未实现路由的落点（生产：前门的 Node 回退）。
	Fallback http.Handler
	// RateLimit / AuthThrottle 是限流实现（限流包装配好后从外部注入）；nil 表示本波未接线，
	// 链上会各留一条 warn（语义见 guard.RateLimiter 的说明）。
	RateLimit    guard.RateLimiter
	AuthThrottle guard.RateLimiter
	// Settler 复用给拦截/预热日志；nil 时自建。
	Settler *terminal.Settler
	// NewRows 是「请求日志有新行落库」的通知面（terminal.Options.NewRows；
	// 生产实现见 usagefeed.Hub）。
	//
	// nil 表示未装配：使用记录页的推送模式收不到信号（前端仍可轮询）。
	NewRows terminal.NewRowsNotifier
	// LeaseSettler 是租约结算面（terminal.Options.LeaseSettler）：终态成本落库后扣减
	// 判定时用过的预算切片。nil 表示未装配（整段跳过，行为与接线前一致）。
	LeaseSettler terminal.LeaseSettler
	// Tracer 是终态上报面（terminal.Options.Tracer）：把每次终态事实上报给出站观测面
	// （生产实现见 internal/tracing）。nil 表示未装配（未配置 Langfuse key 时就是它）。
	Tracer terminal.Tracer
	// LiveLeases 是活流存活续租面（见 dataplane.Options.LiveLeases）；nil 表示未装配。
	LiveLeases LiveLeaseTracker
	// RouteOptions 覆盖选路器参数（健康、亲和、闸门）；Source 恒由本函数填。
	RouteOptions route.Options
	// AffinityEnvEnabled 是亲和总闸的 env 侧（ENABLE_PREFIX_AFFINITY），与 system_settings
	// 的 affinity_enabled 取或（与 cmd/cchd 的 affinityDecision 同序）。
	//
	// 为何要在这里传：总闸与模式都改成逐请求读快照（见 affinitySwitchGate），而快照读取面
	// 在本函数里（adapters.Settings），env 侧却在进程装配处——两边在这一点汇合。
	AffinityEnvEnabled bool
	// DialOptions 覆盖拨号参数（超时、上游连接上限）。
	DialOptions dial.Options
	// Limits 是转发路径上限；零值取 forward 的默认。
	Limits forward.Limits
	// ReplayTTLSeconds / ReplayMaxPayloadBytes / ReplayMaxConcurrentSpools 是回放的资源上限；
	// 零值取 replay 包默认。
	ReplayTTLSeconds          int
	ReplayMaxPayloadBytes     int64
	ReplayMaxConcurrentSpools int64
	// ReplayEnabled 是 ENABLE_REQUEST_REPLAY 的出厂值：system_settings.replay_enabled 为 NULL
	// 时用它（与 Node 的 `settings.replayEnabled ?? env` 同序）。
	ReplayEnabled bool
	// HedgeLoserDrainTimeoutMS 是竞速输家后台引流的上限（HEDGE_LOSER_DRAIN_TIMEOUT_MS）；
	// 0 取 forward 出厂默认（120s）。
	HedgeLoserDrainTimeoutMS int
	// MaxUpstreamConnections 为 0 时不限制在途上游请求数。
	MaxUpstreamConnections int
	// MaxInflightBytes 是进程级在途请求正文的成本预算（CCH_GO_MAX_INFLIGHT_BYTES，见
	// config.Config.MaxInflightBytes）；<=0 时由 ingress 自己读同名环境变量，效果一致。
	//
	// 装配后进程内**只有一份** Admission：它按「在途总量」记账，每请求各建一份等于没有闸门。
	MaxInflightBytes int64
	// MaxStreams 是进程级流式响应并发上限（CCH_GO_MAX_STREAMS，见 config.Config.MaxStreams）；
	// <=0 表示不限制。只记名额不记字节：正文驻留由 MaxInflightBytes 那份预算约束。
	MaxStreams int
	// ClientIP 覆盖客户端 IP 解析；nil 时用数据面的保守取值。
	ClientIP func(*http.Request) string
	// EndpointCircuitBreakerEnabled 取自 ENABLE_ENDPOINT_CIRCUIT_BREAKER：关闭时端点级与
	// 厂级熔断一律不写（Node 在同一开关上短路，见 endpoint-circuit-breaker.ts:334）。
	EndpointCircuitBreakerEnabled bool
	// MessageRequestWriteMode 取自 MESSAGE_REQUEST_WRITE_MODE（store.MessageWriteMode）：
	// 空值或 sync（默认）逐字保留同步路径；只有显式 async 才建异步终态写队列。
	MessageRequestWriteMode store.MessageWriteMode
	// MessageRequestAsync* 是异步模式的三个上限；零值取出厂默认（与 env 契约区间一致）。
	MessageRequestAsyncMaxPending      int
	MessageRequestAsyncBatchSize       int
	MessageRequestAsyncFlushIntervalMS int
	// PlaceholderThinkingSignature 取自 CCH_THINKING_SIGNATURE_PLACEHOLDER（Go 专有，默认开）：
	// 给来自非 Anthropic 上游、没有签名的思考块补占位签名，见 convert/thinking_placeholder.go。
	PlaceholderThinkingSignature bool
	// SessionArtifacts 是会话工件的开关与体积上限（STORE_SESSION_MESSAGES /
	// SESSION_REQUEST_ARTIFACT_MAX_BYTES / STORE_SESSION_RESPONSE_BODY）。
	SessionArtifacts session.SessionArtifactOptions
	// SessionBindingTTLSeconds 是会话绑定键的 TTL（秒）；唯一真源是 PREFIX_AFFINITY_TTL_SECONDS
	// ——设计稿 §4 要求会话绑定**复用**前缀键的 TTL，而不是落回 session 包的
	// DefaultBindingTTLSeconds（300s，Node 时代的默认值）。
	//
	// 零值会**静默**落回 300s（session.BinderOptions.TTL <= 0 的既有语义），故生产装配必须填：
	// 填值点在 cmd/cchd/dataplane.go 的 NewStoreBacked 调用里，与 AffinityEnvEnabled 同一处
	// （两者都取自 options.Cfg.Env）。本字段的存在性由 session_binding_ttl_wiring_nail_test.go 钉住。
	SessionBindingTTLSeconds int
	// CircuitAlerts 是熔断初次开闸的告警回调（health.Options 的同名回调）。
	// 零值表示不告警：熔断照常开闸与恢复，只是不发 webhook。
	CircuitAlerts CircuitAlerts
	// ProviderConcurrencyTracking 是全局并发统计开关（逐请求调用）；nil 表示未接线。
	//
	// 语义与接线约定写在 Options.ProviderConcurrencyTracking 的注释上（本字段只是把它
	// 从调用方搬到装配处）。
	ProviderConcurrencyTracking func(ctx context.Context) bool
	// Now 可注入时钟；nil 时用 time.Now。
	Now func() time.Time
}

// CircuitAlerts 是熔断开闸告警的两个回调。
//
// 用函数值而不是直接收 jobs 的产生点：dataplane 不认识通知栈（设置、绑定、投递），
// 只负责在 health 开闸时把事件交出去；「发不发、发给谁」由装配层注入的实现决定。
type CircuitAlerts struct {
	// OnProviderOpened 在供应商级熔断初次开闸时回调。
	OnProviderOpened func(providerID int64, failureCount int64, openUntilMS int64, cause error)
	// OnEndpointOpened 在端点级熔断初次开闸时回调。
	OnEndpointOpened func(endpointID int64, failureCount int64, openUntilMS int64, cause error)
}

// Assembly 是装配结果：处理器 + 释放函数。
type Assembly struct {
	// Handler 是数据面处理器，注入 httpapi.ServerOptions.DataPlane。
	Handler http.Handler
	// Adapters 是守卫链适配器集合（便于排障与观测，例如已开行数）。
	Adapters *guard.Adapters
	// SessionBinder 是会话绑定实现；nil 表示未接线（会话 id/序号两列写 NULL）。
	SessionBinder guard.SessionBinder
	// Missing 列出本波仍未接线的缝隙，供启动日志一次性说明（不是错误）。
	Missing []string
}

// NewStoreBacked 用真实依赖装配数据面。
//
// 已接线的缝隙：会话绑定（需 Redis）、客户端 IP 信任链、错误规则匹配、假 200 检测、计费、
// 熔断记账、版本检查、回放（命中短路 + owner spool，见 replay.go）。
//
// 仍留的缺口（在 Assembly.Missing 里如实列出，不静默）：
//   - RateLimit / AuthThrottle：仅当调用方注入实现（见 StoreOptions）。
//   - SessionBinder：仅在未配置 Redis 时缺失（配置缺口，非接线缺口）。
//
// 计费（见 cost.go）：取价基准由 system_settings.billing_model_source 决定（主模型无价格
// 时回落另一个），倍率取选中供应商与分组求交两侧；重定向后的模型名经 Plan 随终态事实到达。
// 有意未搬运的分支（参数缺口）记在 terminal/cost.go 的文件头。
// resolveHealth 给出熔断读取面（供应商级 ProviderOpen 与端点级 EndpointOpen 共用）。
//
// 为什么需要兜底而不是只读 RouteOptions.Health：生产装配（cmd/cchd）只填了 Affinity 与同协议
// 权重，**从未注入 Health**，而 route.Selector 的 healthRejection 与 candidateSource 的端点判定在
// Health 为 nil 时**一律放行**（见 upstream.go 对 nil 的说明）。后果极隐蔽：写侧照常记账、管理面
// 照常显示「已熔断」，只有选路一侧永不生效——故这条缺口不会报错，只表现为「明明熔断了还去请求它」。
// Redis 与开关本来就在本层的 StoreOptions 里，故在这里补齐，让正确行为不依赖调用方记得接线；
// 已注入的实现优先（保留测试与将来显式装配的注入点）。
//
// 无 Redis 时返回 nil：与 Node 在无 Redis 时同义（fail-open），且此时写侧也无处记账。
func resolveHealth(options StoreOptions) *route.HealthReader {
	if options.RouteOptions.Health != nil {
		return options.RouteOptions.Health
	}
	if options.Redis == nil {
		return nil
	}
	return route.NewHealthReader(route.HealthOptions{
		Redis:                         options.Redis,
		EndpointCircuitBreakerEnabled: options.EndpointCircuitBreakerEnabled,
		Now:                           options.Now,
	})
}

// checkpointOriginWait 读检查点原签发方暂时排除的剩余时长：熔断开闸余时或本会话冷却余时。
//
// 只用于把 503 的 Retry-After 对齐到真实窗口；理由不在暂时性白名单内或读不到时返回 0，
// 调用方回退到固定值。未装配的读取器（nil 接收者）同样返回 0。
func checkpointOriginWait(
	health *route.HealthReader,
	slow *route.SlowRateReader,
) func(ctx context.Context, sessionID string, keyID, providerID int64, reason string) time.Duration {
	return func(ctx context.Context, sessionID string, keyID, providerID int64, reason string) time.Duration {
		switch route.Reason(reason) {
		case route.ReasonCircuitOpen:
			return health.ProviderOpenRemaining(ctx, providerID)
		case route.ReasonProviderErrorCooldown,
			route.ReasonAmbiguousPrecommitCooldown,
			route.ReasonSlowRateCooldown,
			route.ReasonUpstreamStreamCutCooldown:
			return slow.CooldownRemaining(ctx, sessionID, keyID, providerID)
		default:
			return 0
		}
	}
}

// newBodyOptions 构造入站正文的共享参数：解压限额与进程级正文准入各一份。
//
// 必须由装配函数建一次并交给所有消费者：Admission 与解压限流器都按「在途总量」记账，
// 每请求、每个消费者各建一份等于没有闸门。maxInflightBytes 是总量的唯一真源
// （config.Config.MaxInflightBytes）；<=0 时才由 ingress 自己读同名环境变量兜底。
func newBodyOptions(maxInflightBytes int64) guard.BodyAccessOptions {
	return guard.BodyAccessOptions{
		// 解压限额进程级共享：在途解压任务与字节都受预算约束（解压发生在鉴权之后）。
		Ingress: ingress.DefaultOptions(),
		Admission: ingress.NewAdmission(ingress.AdmissionOptions{
			MaxInflightBodyBytes: maxInflightBytes,
		}),
	}
}

func NewStoreBacked(options StoreOptions) (*Assembly, error) {
	if options.Pools == nil {
		return nil, ErrNoStore
	}
	logger := options.Logger
	if logger == nil {
		logger = logx.New(nil)
	}
	if options.Now == nil {
		options.Now = time.Now
	}

	// 终态写入模式（MESSAGE_REQUEST_WRITE_MODE）：sync（默认）逐字保留原路径；async 走有界
	// 队列 + 单 writer 批量 flush（见 terminal/batch.go 的文件头）。
	//
	// 队列**只有一个实例**，两个结算器（拦截路径与主路径）共用：writer 分道固定 1 条连接，
	// 两个队列只会互相排队；每条仍走自己那份接线（队列只管「何时写」，不管「怎么写」）。
	settlementQueue := openSettlementQueue(options, logger)

	// 拦截类终态（敏感词、预热等）的结算器。刻意与下面的主结算器**分成两个实例**：
	// 主结算器带 public-status 投影旁路（rollup），而拦截路径历来不带（guard 侧自建时
	// 就是空 Options）。这里给拦截路径加上「有新行」通知，但不给它加 rollup——
	// 与接线前的行为差异因此仅限于新增的信号本身。
	interceptSettler := options.Settler
	if interceptSettler == nil {
		interceptSettler = terminal.New(terminal.StoreWriter{Pools: options.Pools}, terminal.Options{
			NewRows: options.NewRows,
			Logger:  logger,
			Queue:   settlementQueue,
		})
	}

	// 熔断读取面（供应商级 ProviderOpen 与端点级 EndpointOpen 共用）。
	//
	// 必须在这里算：**真正选供应商的是守卫链里的选路器**（guard.AdapterOptions.RouteOptions
	// → adapters.go 的 newProviderRouter），本函数后面那个 selector 只负责故障转移。
	// 两处加候选投影共三个消费点任意一处拿到 nil，熔断就只影响展示、不影响行为。
	healthReader := resolveHealth(options)
	// 低速降权的选路侧读面（nil 时整段跳过，等同未启用）。
	//
	// 写在 options.RouteOptions 上而不是局部副本上：下游有两个选器——守卫链里的
	// （经 AdapterOptions.RouteOptions）与下面那个只负责故障转移的 selector。
	// 只给局部副本赋值会让故障转移路径静默丢失降权与冷却，而故障转移正是
	// 「已粘会话撞上慢渠道」后最需要冷却生效的那条路。
	if options.RouteOptions.SlowRate == nil {
		options.RouteOptions.SlowRate = route.NewSlowRateReader(route.SlowRateOptions{Redis: options.Redis, Logger: logger})
	}
	// 模型不可用提示表：守卫链选路器与故障转移选路器必须共用同一实例，
	// 否则一次缺模型只影响其中一条路径。
	if options.RouteOptions.ModelUnavailable == nil {
		options.RouteOptions.ModelUnavailable = route.NewModelUnavailableHints(options.Now)
	}
	routeOptions := options.RouteOptions
	routeOptions.Health = healthReader

	// 进程级正文准入：在途字节与内存余量两层。两个消费者（守卫链的每请求工厂与模型列表路由）
	// 共用同一实例——限流器按「在途总量」记账，每请求各建一份等于没有闸门。
	bodyOptions := newBodyOptions(options.MaxInflightBytes)

	adapters, err := guard.NewAdapters(guard.AdapterOptions{
		Pools:        options.Pools,
		Bus:          options.Bus,
		Registry:     options.Registry,
		Logger:       logger,
		RouteOptions: routeOptions,
		Settler:      interceptSettler,
		RateLimit:    options.RateLimit,
		AuthThrottle: options.AuthThrottle,
	})
	if err != nil {
		return nil, fmt.Errorf("dataplane: 守卫适配器构造失败: %w", err)
	}

	// 供应商并发名额缝（见 provider_concurrency.go）：nil 表示未接线，转发层整段跳过。
	//
	// 为何必须在这里建而不是让调用方注入：它需要与 limit 包同一份脚本层（ratelimit.Client）
	// 与同一条 Redis；两处各建一份只会在将来改键名时静默分叉。
	var providerConcurrency *providerConcurrencyGate
	// 会话绑定：与 Node 共用同一套 Redis 键与 Lua 脚本（切换期间两侧互相看得见），
	// 脚本注册表取自 ratelimit 的内嵌清单——会话包只经 EvalConst 按常量名调用，不另存一份脚本。
	var sessionBinder guard.SessionBinder
	// codexCompleter 是 Codex 会话标识补全（Node codex/session-completer.ts）：nil 表示未接线。
	var codexCompleter guard.CodexSessionCompleter
	// telemetry 与绑定**共用同一个 Binder**：同一套键名与 TTL 口径，分开两个实例只会在
	// 未来某次改键名时让写侧与读侧静默分叉。
	var telemetry SessionTelemetry
	// binderForTelemetry 是会话工件的写侧实例（warmup 抢答的响应工件也走它）。
	var binderForTelemetry *session.Binder
	if options.Redis != nil {
		registry, registryErr := ratelimit.Embedded()
		if registryErr != nil {
			return nil, fmt.Errorf("dataplane: 限流脚本注册表装载失败: %w", registryErr)
		}
		scriptClient, scriptErr := ratelimit.New(options.Redis, registry)
		if scriptErr != nil {
			return nil, fmt.Errorf("dataplane: 会话绑定脚本层构造失败: %w", scriptErr)
		}
		// 供应商并发名额与会话绑定共用同一份脚本层与同一条 Redis。
		//
		// TTL 传 0（limit 包取 DefaultSessionTTL=300s，与 Node 的 SESSION_TTL 默认值一致）：
		// 它是「陈旧成员」的剪枝窗口，而 Lua 另把键的 EXPIRE 下限抬到 3600s，
		// 故进程被杀后的残留最长留 1 小时（与 Node 同形）。
		providerConcurrency = &providerConcurrencyGate{
			tracker:         limit.NewSessionTracker(scriptClient, 0, logger),
			trackingEnabled: providerConcurrencyTrackingFor(options, adapters.Settings),
			logger:          logger,
		}
		binder := session.NewBinder(scriptClient)
		sessionBinder = session.NewSessionBinderAdapter(session.BinderOptions{
			Client: binder,
			// TTL 为 0 时 session 包落回 DefaultBindingTTLSeconds（300s）；生产必须显式传入，
			// 否则会话静默超过 5 分钟就丢绑定（见 StoreOptions.SessionBindingTTLSeconds）。
			TTL:    time.Duration(options.SessionBindingTTLSeconds) * time.Second,
			Logger: logger,
		})
		telemetry = newSessionTelemetry(binder, options.SessionArtifacts, logger)
		binderForTelemetry = binder
		// Codex 会话标识补全与绑定共用同一个 Redis：它的指纹缓存是普通 GET / SET NX（无脚本），
		// 故直接取脚本层底下的连接，不再包一层。
		codexCompleter = session.NewCodexSessionCompleterAdapter(session.CodexCompleterOptions{
			Store:  session.NewRedisCodexSessionStore(scriptClient.Raw()),
			Logger: logger,
		})
	}

	// 会话观测写侧：写活跃 ZSET、session:{id}:info、并发计数与请求工件。
	//
	// 低速旁路实例提到外面：它同时喂四个位置——终态样本、改道计数、提交前判废（经 terminal
	// 的 SlowRate 面）与提交后掉速（PostCommitSlow 面）。四处同一实例才能保证写的是同一套键。
	slowRate := slowRateRecorder(options, logger)
	settler := options.Settler
	if settler == nil {
		settler = terminal.New(terminal.StoreWriter{Pools: options.Pools}, terminal.Options{
			// public-status 投影的事件捕获旁路（Node: `src/repository/message.ts:246`）。
			// 缺 Redis 时 recorder 为 nil → 旁路整段跳过，结算路径行为与接线前完全一致。
			Rollup: publicStatusRollupRecorder(options, logger),
			// 使用记录页推送模式的信号源（终态提交后发一条「有新行」）。
			NewRows: options.NewRows,
			// 租约结算：成本落库后把这次请求的成本扣到判定时用过的切片上（见 limit.SettleLeases）。
			LeaseSettler: options.LeaseSettler,
			// 终态上报：拿到行 id 且赢得终态后交给出站观测面（见 terminal/trace_seam.go）。
			Tracer: options.Tracer,
			// 低速样本旁路（见 terminal/slow_rate_seam.go）：未开启监控的渠道在实现内即返回，
			// 逐请求零 Redis 读写；缺 Redis 时为 nil，旁路整段跳过。
			SlowRate: slowRate,
			// 低速改道计数旁路：与样本同一个适配器（同一个 recorder），但事实与时机不同
			// ——它计的是**被挤掉的那家**，且要覆盖无候选的 503（见 SlowDivert）。
			SlowDiverts: slowRate,
			Logger:      logger,
			// 异步终态写队列（nil 即同步写，逐字保留原路径）。
			Queue: settlementQueue,
		})
	}

	// 计费取价：设置源与价格表都走真实依赖；任一不可用时解析器为 nil（终态照写，只是不带金额）。
	costs := newCostResolver(adapters.Settings, options.Pools, logger)

	// 熔断记账：失败与成功成对接线。只接失败会让开闸后再无归闭路径（见 health 包注释）。
	healthWriter := health.NewWriter(health.Options{
		Redis:                         options.Redis,
		EndpointCircuitBreakerEnabled: options.EndpointCircuitBreakerEnabled,
		Settings:                      adapters.Settings,
		Now:                           options.Now,
		Logger:                        logger,
		// 开闸告警：nil 时静默（熔断照常开闸与恢复）。产生点自带三重闸门
		// （通知总开关、circuitBreakerEnabled、5 分钟去重），故这里不做二次判断。
		OnProviderOpened: options.CircuitAlerts.OnProviderOpened,
		OnEndpointOpened: options.CircuitAlerts.OnEndpointOpened,
	})
	recordFailure := func(ctx context.Context, failure *forward.Failure) {
		if failure == nil {
			return
		}
		if err := healthWriter.RecordProviderFailure(ctx, failure.ProviderID, failure.Err); err != nil {
			logger.Warn("circuit_breaker_provider_failure_failed", map[string]any{
				"provider_id": failure.ProviderID,
				"error":       err.Error(),
			})
		}
		// 端点级只记超时与系统错误（Node forwarder.ts:2569 的同一判定）；供应商级失败
		// 远多于端点级失败，照搬会让端点熔断被普通的 5xx 拖开。
		if shouldRecordEndpointFailure(failure) {
			if err := healthWriter.RecordEndpointFailure(ctx, failure.EndpointID, failure.Err); err != nil {
				logger.Warn("circuit_breaker_endpoint_failure_failed", map[string]any{
					"endpoint_id": failure.EndpointID,
					"error":       err.Error(),
				})
			}
		}
	}
	recordSuccess := func(ctx context.Context, providerID int64, endpointID int64) {
		if err := healthWriter.RecordProviderSuccess(ctx, providerID); err != nil {
			logger.Warn("circuit_breaker_provider_success_failed", map[string]any{
				"provider_id": providerID,
				"error":       err.Error(),
			})
		}
		if err := healthWriter.RecordEndpointSuccess(ctx, endpointID); err != nil {
			logger.Warn("circuit_breaker_endpoint_success_failed", map[string]any{
				"endpoint_id": endpointID,
				"error":       err.Error(),
			})
		}
	}

	// 回放：热层与持久层共用同一套 Redis 键与 Lua（切换期间与 Node 互相命中）。
	// 没有 Redis 就不接线：回放的热层就是 Redis 本身，缺它只能全量 miss 并白白消耗租约。
	var replayWiring *ReplayWiring
	if options.Redis != nil {
		replayStore, replayErr := replay.NewStore(replay.StoreOptions{
			Redis: options.Redis,
			Pools: options.Pools,
			TTL:   time.Duration(options.ReplayTTLSeconds) * time.Second,
			Now:   options.Now,
		})
		if replayErr != nil {
			return nil, fmt.Errorf("dataplane: 回放存储构造失败: %w", replayErr)
		}
		envReplayEnabled := options.ReplayEnabled
		replayWiring = &ReplayWiring{
			Store:               replayStore,
			Pools:               options.Pools,
			MaxPayloadBytes:     options.ReplayMaxPayloadBytes,
			MaxConcurrentSpools: options.ReplayMaxConcurrentSpools,
			Now:                 options.Now,
			// 运行时开关优先取设置快照，NULL 时才回落出厂值（Node 同序）。
			Enabled: func(ctx context.Context) bool {
				settings, settingsErr := adapters.Settings.FindSystemSettings(ctx)
				if settingsErr == nil && settings != nil && settings.ReplayEnabled != nil {
					return *settings.ReplayEnabled
				}
				return envReplayEnabled
			},
		}
	}

	dialOptions := options.DialOptions
	if options.MaxUpstreamConnections > 0 {
		dialOptions.MaxUpstreamConnections = options.MaxUpstreamConnections
	}
	if dialOptions.Logger == nil {
		dialOptions.Logger = logger
	}
	if dialOptions.HTTP2Enabled == nil {
		// system_settings.enable_http2（建表默认 false）决定是否对该上游尝试 HTTP/2，
		// 语义对齐 Node 的 forwarder.ts:3954：**每请求**读一遍设置快照。这里取的是
		// adapters.Settings（cfgsync 的 60s 快照 + 失效广播），不是每请求一次真库查询。
		dialOptions.HTTP2Enabled = func(ctx context.Context) bool {
			settings, settingsErr := adapters.Settings.FindSystemSettings(ctx)
			return settingsErr == nil && settings != nil && settings.EnableHTTP2
		}
	}
	dialClient, err := dial.New(dialOptions)
	if err != nil {
		return nil, fmt.Errorf("dataplane: 拨号器构造失败: %w", err)
	}

	// 上游 WebSocket 拨号器（codex 类供应商专用）。
	//
	// 它只被「客户端走 WS，或已认证的流式 HTTP /v1/responses 具完整会话隔离 + 候选是 codex /
	// openai-compatible + 设置开关开 + 端点未命中不支持缓存」全真的请求用到；
	// 其余请求连构造它的代价都不付（只多一个空结构体与一个 map）。
	//
	// ClientVersion 取进程真实版本：上游会把 version / User-Agent 当身份头校验，
	// 写死一个假版本会在对端改校验规则时静默失败。
	wsDialer := upws.New(upws.Options{
		ConnectTimeout:  dialOptions.ConnectTimeout,
		HeadersTimeout:  dialOptions.HeadersTimeout,
		BodyIdleTimeout: dialOptions.BodyIdleTimeout,
		ClientVersion:   appversion.Bare(appversion.Resolve(os.Getenv)),
		Logger:          logger,
		Now:             options.Now,
	})
	// HTTP 会话级复用池与拨号器同生命周期（进程/装配实例范围，无全局长期池）；
	// 每个 HTTP 会话槽仍走 upws 既有 identityKey 与空闲 TTL。
	wsHTTPSessions := upws.NewHTTPSessionPool(upws.HTTPSessionPoolOptions{})

	// 故障转移用的选路器：Source 由本函数固定为真实快照面，避免「测试用假源、生产用真源」的分叉。
	gates, providerCostUnwired := buildGates(options)

	selector := route.NewSelector(route.Options{
		Source:           route.NewStoreSource(options.Pools),
		Health:           healthReader,
		SlowRate:         options.RouteOptions.SlowRate,
		ModelUnavailable: options.RouteOptions.ModelUnavailable,
		Affinity:         options.RouteOptions.Affinity,
		Gates:            gates,
		Rand:             options.RouteOptions.Rand,
		Now:              options.Now,
		Logger:           logger,
		EndpointGate:     options.RouteOptions.EndpointGate,
		// 亲和开关逐请求读：总闸与模式都能在运行时由管理面改（设计稿 §7 把模式开关
		// 明定为配置回滚手段）。调用方显式注入的读取面优先（测试用）。
		AffinityIgnoreClientSessionID: options.RouteOptions.AffinityIgnoreClientSessionID,
		AffinitySwitches:              affinitySwitchesFor(options, adapters.Settings),
	})

	deps := guard.Deps{Logger: logger}
	adapters.Apply(&deps)
	// 会话绑定在 Apply 之后注入：Apply 不覆盖调用方显式接上的缝隙，顺序写反会得到静默的空会话。
	if sessionBinder != nil {
		deps.Sessions = sessionBinder
	}
	if codexCompleter != nil {
		deps.CodexCompletion = codexCompleter
	}
	// Claude metadata.user_id 注入：纯函数（无 Redis、无库），故无条件接上——开关在守卫步骤里判。
	deps.ClaudeMetadata = func(body map[string]any, keyID int64, sessionID, userAgent string) bool {
		return session.InjectClaudeMetadataUserID(body, keyID, sessionID, userAgent).Applied
	}
	// warmup 抢答的会话工件：与绑定共用同一个 Binder（同一套键名与 TTL）。
	if binderForTelemetry != nil {
		deps.WarmupArtifacts = session.NewWarmupArtifactAdapter(binderForTelemetry, options.SessionArtifacts)
	}
	// 版本检查：UA 解析 + 用户版本记录 + GA 版本比对。fail-open，缺 Redis 时自动退化为放行。
	deps.Versions = clientver.NewChecker(clientver.Options{
		Redis:  options.Redis,
		Users:  options.Pools,
		Logger: logger,
		Now:    options.Now,
	})

	streamCapsEventCap, streamCapsByteCap := streamGateCapsEnv()
	idleTimeouts := newIdleTimeoutCache(asProviderRowReader(options.Pools), options.Redis, options.Registry, logger)
	idles := idleTimeouts.lookup

	budget := gate.DefaultBudget()
	handler, err := New(Options{
		Logger:     logger,
		Base:       deps,
		Adapters:   adapters,
		Candidates: newCandidateSource(options.Pools, selector, healthReader, logger),
		// 与选路器共用同一份模型不可用提示表：转发回调写入、选路读取。
		ModelUnavailable: options.RouteOptions.ModelUnavailable,
		// 聚合式模型列表（`/v1/models` 一族）需读全量供应商/分组/系统时区，只存在于存储层；
		// 不装配时这五条不注册并回退 Node（见 Options.ModelCatalog 的注释）。
		ModelCatalog: StoreModelCatalog{Pools: options.Pools},
		// 异步终态写的等待面（nil 即同步写）：退出序列靠它判断能否安全关连接池。
		SettlementBarrier: settlementBarrier(settlementQueue),
		// 活流存活续租：把在途行登记给续租器，终态真正落库后释放。
		LiveLeases: options.LiveLeases,
		// 响应修复器的审计落库：终态之后的补写，只需分道（见 store.AppendSpecialSettings）。
		ResponseFix: ResponseFixWiring{
			AppendSpecialSettings: options.Pools.AppendSpecialSettings,
		},
		// 全局并发统计开关透传（nil = 未接线，见 Options 的字段注释）。
		ProviderConcurrencyTracking: options.ProviderConcurrencyTracking,
		CheckpointOriginWait:        checkpointOriginWait(healthReader, options.RouteOptions.SlowRate),
		providerConcurrency:         providerConcurrency,
		// 提交后掉速（二级闸）的写入面：与其它低速事实同一个适配器实例。
		// 缺 Redis 时为 nil ⇒ 不处置（只落标定日志），与接线前逐字一致。
		PostCommitSlow: slowPostCommitSink(slowRate),
		Settlers: func(state *RequestState) Settler {
			return &storeSettler{
				settler: settler,
				writer:  terminal.StoreWriter{Pools: options.Pools},
				state:   state,
				logger:  logger,
				costs:   costs,
				// F3b 缓存模拟列的开关（设置行优先、env 兜底）；与计费相互独立。
				cacheScore: newCacheScoreGate(adapters.Settings, cacheEffectivenessEnvDefault()),
				// codex priority（Fast Mode）计费档：设置行给出 requested/actual 偏好。
				codexPriority: newCodexPriorityGate(adapters.Settings, logger),
				now:           options.Now,
			}
		},
		Forward: forward.Deps{
			Dial:   dialClient,
			Limits: options.Limits,
			Logger: logger,
			Now:    options.Now,
			// 上游 WS：资格判定为真实 WS 客户端或具完整会话隔离的已认证流式 HTTP
			// /v1/responses + 全局开关允许 + 可承载 Responses 的供应商类型，且**每请求**
			// 判定（设置开关读快照，不是构造期一次）。
			//
			// 缺任何一条都维持现状走 HTTP 隧道、且不留任何降级痕迹；但不留痕迹不等于不可观测：
			// 每次跳过经 WSNotice 上报一条（见 ws_wiring.go 的 newWSNotice）。
			WS:             wsDialer,
			WSHTTPSessions: wsHTTPSessions,
			WSEligible:     wsEligibility(adapters.Settings),
			WSNotice:       newWSNotice(logger),
			// 占位思考签名的主动剥离开关：发往 ANTHROPIC 供应商前剥掉客户端回传的自家占位签名。
			PlaceholderThinkingSignature: options.PlaceholderThinkingSignature,
			// 错误规则与假 200 检测共用守卫侧的快照（同一个 cfgsync 通道，避免两套真相）。
			Rules:    adapters.Rules,
			Detector: adapters.Detector,
			// 熔断记账：与选路器的只读健康判定（RouteOptions.Health）成对，读写分属两侧。
			RecordFailure: recordFailure,
			RecordSuccess: recordSuccess,
		},
		Stream: forward.StreamOptions{
			// 门控前缀上限取自 env 契约（STREAM_GATE_PREBUFFER_{EVENT,BYTE}_CAP，出厂 64 / 10MiB）。
			// 不接线时两位留零，forward 落回它自己的 500 事件 / 4MiB 出厂值，与契约不一致。
			PrebufferEventCap:      streamCapsEventCap,
			PrebufferByteCap:       streamCapsByteCap,
			Budget:                 budget,
			Logger:                 logger,
			Now:                    options.Now,
			IdleTimeoutFor:         idles,
			ProbeAfterFirstByteFor: idleTimeouts.probeAfterFirstByte,
			PrecommitRateFor:       idleTimeouts.precommitRate,
			PrecommitShadow:        precommitShadowEnabled(),
			CaptureCommitMarker:    false,
		},
		// 与守卫链共用同一份：正文准入与解压限流器必须进程级共享。
		BodyOptions: bodyOptions,
		// 流式响应名额：进程级一个限流器，只数并发条数（字节预算在 BodyOptions 里）。
		MaxStreams: options.MaxStreams,
		ClientIP:   options.ClientIP,
		// 有效分组来自密钥/用户缓存（与守卫链的分组过滤同一份读取），不另起一条查询链。
		EffectiveGroup: func(pc *pctx.Context) string {
			return adapters.Auth.ProviderGroup(context.Background(), pc)
		},
		// 响应侧占位思考签名开关（CCH_THINKING_SIGNATURE_PLACEHOLDER）。
		PlaceholderThinkingSignature: options.PlaceholderThinkingSignature,
		Replay:                       replayWiring,
		Telemetry:                    telemetry,
		// 工件选项同时进 Handler.Options：响应侧捕获要在这里判「本请求捕不捕正文」，
		// 而 Stream 的选项是每请求从 Handler.Options.Stream 拷贝的（见 forward 的
		// streamOptions 组装），在那里读会拿到未填的零值。
		SessionArtifacts: options.SessionArtifacts,
		Fallback:         options.Fallback,
		Now:              options.Now,
		// 流式竞速：开关与并发上限在设置里（判定见 hedge.go），本层只给计费缝与引流上限。
		// 输家字节上限取 forward 出厂值（Node 侧走共享预算的准入，没有对应环境变量）。
		Hedge: HedgeWiring{
			Enabled:            true,
			Costs:              costs,
			Pools:              options.Pools,
			LoserDrainTimeout:  time.Duration(options.HedgeLoserDrainTimeoutMS) * time.Millisecond,
			LoserMaxDrainBytes: 0,
			LeaseSettler:       options.LeaseSettler,
			Logger:             logger,
		},
	})
	if err != nil {
		return nil, err
	}

	missing := make([]string, 0, 1)
	if sessionBinder == nil {
		// 没有 Redis 就没有会话绑定：这是配置缺口而不是接线缺口，如实报出来。
		missing = append(missing, "SessionBinder")
		// 会话观测挂在同一套 Redis 键上，没 Redis 就一起缺——两条缺口同源，分开报只会
		// 让启动日志看起来像两个问题。
		missing = append(missing, "SessionTelemetry")
	}
	if options.RateLimit == nil {
		// 限流未注入：链上会各留一条 warn，启动日志里必须看得见。
		missing = append(missing, "RateLimit")
	}
	if options.AuthThrottle == nil {
		missing = append(missing, "AuthThrottle")
	}
	if providerCostUnwired {
		// 供应商级金额限额没接上：走 Go 的请求就不判供应商额度（Node 在 Step 4 判）。
		missing = append(missing, "ProviderCostLimits")
	}
	return &Assembly{
		Handler:       handler,
		Adapters:      adapters,
		SessionBinder: sessionBinder,
		Missing:       missing,
	}, nil
}

// providerCostLimits 把选路视图的限额列投影成 `internal/limit` 的入参对象。
//
// 为什么在装配层转：`route` 不能依赖 `limit`（选路包在下、限额包在上），于是限额列的
// 「选路视角类型」（route.ProviderCostLimits）与「判定器入参类型」（limit.ProviderCostLimits）
// 是两套同形结构；字段映射集中放在这里一份，避免多处各拼一遍。
func providerCostLimits(in route.ProviderCostLimits) limit.ProviderCostLimits {
	return limit.ProviderCostLimits{
		Limit5hUSD:       in.Limit5hUSD,
		Limit5hResetMode: in.Limit5hResetMode,
		LimitDailyUSD:    in.LimitDailyUSD,
		DailyResetMode:   in.DailyResetMode,
		DailyResetTime:   in.DailyResetTime,
		LimitWeeklyUSD:   in.LimitWeeklyUSD,
		LimitMonthlyUSD:  in.LimitMonthlyUSD,
		LimitTotalUSD:    in.LimitTotalUSD,
		CostResetAt:      in.CostResetAt,
	}
}

// buildGates 决定选路门槛（`route.Gates`）的装配。
//
// Gates.Limits（供应商级金额限额）：Node 在 Step 4 的 `filterByLimits` 里逐候选判定。判据窗口、
// 重置模式与理由文案全部复用 `internal/limit`（它已有与 Node 逐字对齐的 costLimit/totalCost
// 读路径），本函数只做「把限额列的选路视图换成现成入参对象」。
//
// 返回的第二个值表示**限额门槛未接上**（用于进 Assembly.Missing，让启动日志可见）：
// 调用方既没自行注入 Gates.Limits，也没提供 `*limit.Service`。这种情况不静默——否则
// 「走 Go 的请求不判供应商额度」会变成只在行为上看得出的差异。
func buildGates(options StoreOptions) (route.Gates, bool) {
	gates := options.RouteOptions.Gates
	if gates.Limits != nil {
		// 调用方（测试或特殊部署）显式注入的优先。
		return gates, false
	}
	service, ok := options.RateLimit.(*limit.Service)
	if !ok {
		return gates, true
	}
	gates.Limits = func(ctx context.Context, p route.Provider) (bool, string) {
		return service.CheckProviderCostLimits(ctx, p.ID, providerCostLimits(p.CostLimits))
	}
	return gates, false
}

// idleTimeoutCache 缓存 providers 的三个热路径口径：静默超时、首字后停滞探测阈值，
// 与提交前速率闸阈值。
//
// 为什么必须缓存：Stream 每发起一次上游读都会问一次静默超时、每进一次门控都会问一次探测阈值，
// 逐次查库会把热路径变成「每 chunk 一次 SQL」。TTL 沿用 providers 域的失效周期，容量等于启用态
// 供应商数，并挂 DomainProviders 失效广播（见 newIdleTimeoutCache）。
//
// 读面用接口而非 *store.Pools：与同包 providerSlowRateSource 同一手法，按行造钉子不必连库。
type idleTimeoutCache struct {
	rows providerRowReader
	// redis 只在「提交前速率闸的阈值需由基线推导」时读一次基线键；未开该闸的渠道一次不发。
	redis  redis.UniversalClient
	ttl    *cfgsync.TTLMap[int64, providerTimeouts]
	logger *logx.Logger
}

// providerTimeouts 是超时缓存的一条值：一次查库同时取回静默超时、首字后停滞探测阈值，
// 与提交前速率闸阈值。
//
// 为什么合并三个口径：它们都在热路径上被逐次询问（静默超时每发起一次上游读问一次，
// 探测阈值与速率闸阈值每进一次门控问一次），分三个缓存会把同一次查库做三遍。
type providerTimeouts struct {
	idleMS       int
	probeSeconds int
	// precommitRate 是提交前速率闸阈值（语义字节/秒）；0 表示不启用。
	precommitRate int
}

// newIdleTimeoutCache 建静默超时缓存，并把缓存挂到 providers 域的失效广播上。
//
// 为何必须挂失效：管理面改供应商（providers_write.go 等十余处）会广播 DomainProviders；不挂的话
// 改探测阈值/静默超时要等一个 TTL（ProviderCacheTTL = 30s）才生效，运维在界面上看到新值而数据面
// 仍用旧值。registry 为 nil（无订阅通道的部署与单测）时退化为只靠 TTL 自愈，与同包低速缓存同。
func newIdleTimeoutCache(rows providerRowReader, redisClient redis.UniversalClient, registry *cfgsync.Registry, logger *logx.Logger) *idleTimeoutCache {
	cache := &idleTimeoutCache{
		rows:   rows,
		redis:  redisClient,
		ttl:    cfgsync.NewTTLMap[int64, providerTimeouts](cfgsync.Spec(cfgsync.DomainProviders).TTL, idleTimeoutCacheSize),
		logger: logger,
	}
	if registry != nil {
		if _, err := registry.Bind(cfgsync.DomainProviders, cache.ttl.Clear); err != nil {
			logger.Error("dataplane.idle_timeout_cache_bind_failed", map[string]any{
				"domain": string(cfgsync.DomainProviders),
				"error":  err.Error(),
			})
		}
	}
	return cache
}

// lookup 返回某供应商的流式静默超时；0 表示不限制（与 Node 的默认一致）。
func (c *idleTimeoutCache) lookup(providerID int64) time.Duration {
	timeouts, ok := c.resolve(providerID)
	if !ok {
		return 0
	}
	return time.Duration(timeouts.idleMS) * time.Millisecond
}

// probeAfterFirstByte 返回某渠道的首字后停滞探测阈值 T（秒）；0 表示不探测。
//
// 它与静默超时同源（同一行 providers，同一次查库）。关断由**监控开关**承载：开关关 ⇒ 0。
// 列 NULL 只是「未覆盖」，此时取出厂值 DefaultProbeAfterFirstByteSeconds（见 timeoutsFromRow）。
func (c *idleTimeoutCache) probeAfterFirstByte(providerID int64) int {
	timeouts, ok := c.resolve(providerID)
	if !ok {
		return 0
	}
	return timeouts.probeSeconds
}

// precommitRate 返回某渠道的提交前速率闸阈值（语义字节/秒）；0 表示不启用。
func (c *idleTimeoutCache) precommitRate(providerID int64) int {
	timeouts, ok := c.resolve(providerID)
	if !ok {
		return 0
	}
	return timeouts.precommitRate
}

// resolve 取缓存或查库，一次解出两个超时口径；ok 为假表示查不到（两口径都按「不限制」处理）。
func (c *idleTimeoutCache) resolve(providerID int64) (providerTimeouts, bool) {
	if c == nil || c.rows == nil || providerID == 0 {
		return providerTimeouts{}, false
	}
	if value, ok := c.ttl.Get(providerID); ok {
		return value, true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	row, err := c.rows.FindProviderByID(ctx, providerID)
	if err != nil || row == nil {
		if err != nil {
			c.logger.Debug("dataplane.idle_timeout_lookup_failed", map[string]any{
				"providerId": providerID,
				"error":      err.Error(),
			})
		}
		return providerTimeouts{}, false
	}
	value := c.timeoutsFromRow(ctx, row)
	c.ttl.Set(providerID, value)
	return value, true
}

// timeoutsFromRow 把一行 providers 折成三个超时口径。
//
// 探测阈值与速率闸受低速监控总闸约束：总闸关即整条低速机制关闭，两者不得继续生效——与
// slowrate.SnapshotConfig.SlowRateConfig 的闸门同口径（那边也是 !Enabled 即整段跳过）。
// 静默超时**不受**该闸约束：它是另一件事，不属低速监控。
func (c *idleTimeoutCache) timeoutsFromRow(ctx context.Context, row *store.Provider) providerTimeouts {
	value := providerTimeouts{idleMS: row.StreamingIdleTimeoutMS}
	if !row.SlowRateMonitorEnabled {
		return value
	}
	// 探测阈值：列 NULL = **未覆盖**（不是「关闭」），故取出厂值。
	//
	// 这里曾写成 `if col != nil { 赋值 }`，于是开关打开而列为 NULL 的渠道 probeSeconds 保持 0
	// ⇒ 整条探测链静默关闭，而运维在界面上看到开关是开的（生产实证：wb 即如此）。
	// 显式设值（含显式设 0 = 不要探测）仍覆盖出厂值，故存量行为不因本修正而变。
	value.probeSeconds = slowrate.DefaultProbeAfterFirstByteSeconds
	if row.SlowRateProbeAfterFirstByteSeconds != nil {
		value.probeSeconds = *row.SlowRateProbeAfterFirstByteSeconds
	}
	value.precommitRate = c.precommitRateFromRow(ctx, row)
	return value
}

// precommitRateFromRow 解出提交前速率闸阈值（语义字节/秒）；0 表示不启用。
//
// 三道前置，任一不满足即 0（宁可 fail-open，不凭猜测裁决）：
//   - 闸必须**显式打开**（列 NULL = 未覆盖 ⇒ false）。它改变首字时延，不随监控开关自动生效；
//   - 阈值来源：列显式设值优先，否则由该组合的基线推导；
//   - 阈值必须为正。
//
// precommitRateFromRow 解出该渠道的提交前速率闸阈值 θ（字节/秒）；0 表示不启用。
//
// 本函数只在超时缓存未命中时被调用，故其副作用（影子期告警）天然按渠道限频。
func (c *idleTimeoutCache) precommitRateFromRow(ctx context.Context, row *store.Provider) int {
	rate := c.derivePrecommitRate(ctx, row)
	// 影子模式使本闸只观测不裁决，且它**优先于**渠道开关：运维把渠道开关打开而影子仍为真时，
	// 「打开」与「生效」不一致。这类静默失效最难察觉（2026-09-22 生产：开关开了很久，慢请求
	// 一条都没被中断），故在此告警一次。
	if rate > 0 && precommitShadowEnabled() && c.logger != nil {
		c.logger.Warn("dataplane.precommit_gate_suppressed_by_shadow", map[string]any{
			"providerId": row.ID,
			"rate":       rate,
		})
	}
	return rate
}

// derivePrecommitRate 是未叠加影子模式的纯取值：渠道开关 → 显式阈值 → 由基线推导。
func (c *idleTimeoutCache) derivePrecommitRate(ctx context.Context, row *store.Provider) int {
	if row.SlowRatePrecommitEnabled == nil || !*row.SlowRatePrecommitEnabled {
		return 0
	}
	if row.SlowRatePrecommitMinBytesPerSecond != nil {
		if *row.SlowRatePrecommitMinBytesPerSecond > 0 {
			return *row.SlowRatePrecommitMinBytesPerSecond
		}
		return 0
	}
	modelKey, ok := precommitModelKey(row)
	if !ok {
		return 0
	}
	baseline, ok := c.precommitBaseline(ctx, row.ID, modelKey)
	if !ok {
		return 0
	}
	return slowrate.DerivePrecommitMinBytesPerSecond(baseline, precommitRatio(row))
}

// precommitModelKey 取该渠道的「渠道×模型」组合键的模型分量；ok 为假表示**不能**凭它推导阈值。
//
// 为何要求恰好一个精确模型：装配缝按 provider 粒度（与既有 ProbeAfterFirstByteFor 同形制），
// 拿不到**本次请求**的模型名，而基线与状态是 provider×model 粒度。多模型渠道下取哪个模型都是
// 猜：若取中的那个模型基线高，而实际请求的是正常就慢的另一个模型，正常流会被判 FailSlowRate
// （524 + 切家）。这不再是「少判」而是**误判**，故多模型渠道一律不启用（返回 0）。
//
// 通配规则（prefix/suffix/contains）展开不出确定模型名，故同样不启用。
func precommitModelKey(row *store.Provider) (string, bool) {
	if row == nil || len(row.AllowedModels) == 0 || string(row.AllowedModels) == "null" {
		return "", false
	}
	var items []any
	if err := json.Unmarshal(row.AllowedModels, &items); err != nil {
		return "", false
	}
	exact := make([]string, 0, 1)
	for _, item := range items {
		if text, ok := item.(string); ok {
			if trimmed := strings.TrimSpace(text); trimmed != "" {
				exact = append(exact, trimmed)
			}
			continue
		}
		record, ok := item.(map[string]any)
		if !ok {
			continue
		}
		matchType, _ := record["matchType"].(string)
		pattern, _ := record["pattern"].(string)
		if matchType != "exact" {
			continue
		}
		if trimmed := strings.TrimSpace(pattern); trimmed != "" {
			exact = append(exact, trimmed)
		}
	}
	// 去重后仍须恰好一个：同一模型写两遍不是「多模型」，但它会让闸静默不启用，不如当作一个。
	if len(exact) == 0 {
		return "", false
	}
	for _, candidate := range exact[1:] {
		if candidate != exact[0] {
			return "", false
		}
	}
	return exact[0], true
}

// precommitRatio 取该渠道的低速系数；未覆盖即出厂默认（0.3）。
func precommitRatio(row *store.Provider) float64 {
	if row.SlowRateRatio != nil && *row.SlowRateRatio > 0 {
		return *row.SlowRateRatio
	}
	return slowrate.DefaultParams().Ratio
}

// precommitBaseline 读该组合的历史基线中位速率（tok/s）。读不到一律 false。
//
// 只认 primary / extended 两种来源（与 route 的 slowRateBaselineUsable 同口径）：
// extended_stale 是「刚从故障/下线恢复、基线取自陈旧窗口」，设计稿明定它只做会话级降级、
// 不做渠道级判定，故不算可用基线。
func (c *idleTimeoutCache) precommitBaseline(ctx context.Context, providerID int64, modelKey string) (float64, bool) {
	if c == nil || c.redis == nil || providerID <= 0 || modelKey == "" {
		return 0, false
	}
	raw, err := c.redis.Get(ctx, route.SlowRateBaselineKey(providerID, modelKey)).Result()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			c.logger.Debug("dataplane.precommit_baseline_read_failed", map[string]any{
				"providerId": providerID, "modelKey": modelKey, "error": err.Error(),
			})
		}
		return 0, false
	}
	var payload struct {
		Median float64 `json:"median"`
		Source string  `json:"source"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		c.logger.Debug("dataplane.precommit_baseline_undecodable", map[string]any{
			"providerId": providerID, "modelKey": modelKey, "error": err.Error(),
		})
		return 0, false
	}
	if payload.Source != "primary" && payload.Source != "extended" {
		return 0, false
	}
	if payload.Median <= 0 {
		return 0, false
	}
	return payload.Median, true
}

// PrecommitShadowDefault 是影子期的出厂取值（false = 按渠道开关裁决）。
//
// 曾默认 true（理由「阈值未标定前先只记录」），但那是错的：影子为真时 precommitRate 直接返回 0，
// 且它**优先于**渠道开关 slow_rate_precommit_enabled，于是运维把渠道开关打开也毫无效果——
// 开关在、行为不在，属本仓最难察觉的静默失效（2026-09-22 生产实测：wb 的开关开了很久，
// 慢请求一条都没被中断）。故出厂值改 false：是否裁决由**渠道开关**决定；只在需要一次纯采集时
// 显式设 CCH_SLOW_PRECOMMIT_SHADOW=1。
//
// 标定数据不受影响：闸开启时（precommitRate > 0）采样器本就继续落标定日志，见 rate_sampler.go。
const PrecommitShadowDefault = false

// precommitShadowEnabled 读影子开关。
//
// 变量带 CCH_ 前缀且是 Go 独有开关，故不进 go/env-parity.txt 的对账清单
// （与 internal/jobs 的 CCH_JOB_* 同一约定）。取值无法识别时回出厂值。
func precommitShadowEnabled() bool {
	raw, ok := os.LookupEnv("CCH_SLOW_PRECOMMIT_SHADOW")
	if !ok {
		return PrecommitShadowDefault
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "no", "off":
		return false
	case "1", "true", "yes", "on":
		return true
	}
	return PrecommitShadowDefault
}

// publicStatusRollupRecorder 建 public-status 投影的事件捕获器（终态结算的旁路）。
//
// 需要三样：Redis 写面（桶的哈希累加 + 覆盖起点 NX）、内部配置快照读面（分组与模型白名单）、
// 以及日志。缺 Redis 时返回 nil——此时 `terminal` 侧整段跳过，不产生任何额外查询。
func publicStatusRollupRecorder(options StoreOptions, logger *logx.Logger) terminal.RollupRecorder {
	if options.Redis == nil {
		logger.Info("dataplane.rollup_recorder_skipped", map[string]any{
			"reason": "redis_unconfigured",
			"effect": "public_status_rollups_not_captured",
		})
		return nil
	}
	store := pubstatus.NewRedisStatusStore(options.Redis, logger)
	if store == nil {
		return nil
	}
	return pubstatus.NewRollupRecorder(
		pubstatus.NewRedisRollupWriter(options.Redis),
		pubstatus.NewSnapshotGroupSource(store, "", options.Now, logger),
		"",
		logger,
		nil,
	)
}

// affinitySwitchesFor 给出逐请求读亲和开关的注入缝。
//
// 为什么必须逐请求读：构造期快照会让「管理面返回 200 且广播失效、运行中选路却不变」，
// 而设计稿 §7 正是把管理面 affinityIgnoreClientSessionId 当作**配置回滚手段**。
//
// 读的是 cfgsync 的 system_settings 快照（60s TTL + 失效广播），不是每请求一次真库查询
// ——与 wsEligibility、dialOptions.HTTP2Enabled 同一手法。
//
// 总闸取 `env || 快照`，快照读取失败时按出厂默认（总闸开、模式为会话优先）fail-open：
// 与 cmd/cchd 的 affinityDecision 同一口径，两侧不一致才是缺陷。
func affinitySwitchesFor(options StoreOptions, settings guard.SettingsSource) func(context.Context) route.AffinitySwitches {
	if options.RouteOptions.AffinitySwitches != nil {
		return options.RouteOptions.AffinitySwitches
	}
	envEnabled := options.AffinityEnvEnabled
	return func(ctx context.Context) route.AffinitySwitches {
		if settings == nil {
			// 无设置读取面：按出厂默认（总闸开、模式为会话优先），与 affinityDecision 同向。
			return route.AffinitySwitches{Enabled: true}
		}
		snapshot, err := settings.FindSystemSettings(ctx)
		if err != nil || snapshot == nil {
			return route.AffinitySwitches{Enabled: true}
		}
		return route.AffinitySwitches{
			Enabled:     envEnabled || snapshot.AffinityEnabled,
			ForcePrefix: snapshot.AffinityIgnoreClientSessionID,
		}
	}
}

// providerConcurrencyTrackingFor 给出逐请求读「供应商并发统计」显示面开关的注入缝。
//
// 它**只管页面是否显示并发数**（以及前端是否 5s 轮询），**不管执法**：执法只看渠道自己
// 有没有设并发上限（见 provider_concurrency.go 的 acquire 闸门说明）。
//
// 为什么逐请求读：构造期快照会让「管理面返回 200 且广播失效、运行中的读写侧却不变」
// （affinityIgnoreClientSessionId 踩过这个坑，见上一条注释）。
// 读的是 cfgsync 的 system_settings 快照（60s TTL + 失效广播），不是每请求一次真库查询
// ——与 affinitySwitchesFor、wsEligibility 同一手法；管理面 PUT 会发
// cfgsync.DomainSystemSettings 失效，故改完下一次请求即生效。
//
// 读取失败时按**关**处理（fail-closed 到「不登记显示用的计数」）：统计是可选增值面，
// 读不到开关时宁可不报数——与 admin 展示侧 providers_health.go 的同名读取同一口径。
// 它**不影响执法**：配了上限的渠道照常判定（那条闸门看的是 providerLimit > 0）。
func providerConcurrencyTrackingFor(
	options StoreOptions,
	settings guard.SettingsSource,
) func(context.Context) bool {
	if options.ProviderConcurrencyTracking != nil {
		return options.ProviderConcurrencyTracking
	}
	return func(ctx context.Context) bool {
		if settings == nil {
			return false
		}
		snapshot, err := settings.FindSystemSettings(ctx)
		if err != nil || snapshot == nil {
			return false
		}
		return snapshot.ProviderLiveStatsEnabled
	}
}
