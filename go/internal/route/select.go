package route

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
)

// AffinitySwitches 是一次请求上亲和的生效开关。
//
// 两个开关各自独立（2026-09-21 拆分，见 drizzle/0132）：
//   - Enabled（总闸）：关时**整层**不参与选路（会话绑定与前缀同属亲和）；
//   - ForcePrefix（模式）：真时只跳过会话绑定层，强制前缀指纹粘性。
//
// 为何是逐请求值而不是构造期 bool：设计稿 §7 把管理面 affinityIgnoreClientSessionId
// 明定为**配置回滚手段**，总闸（system_settings.affinity_enabled）同样可在运行时改。
// 构造期快照会让「管理面返回 200 且广播失效、运行中选路却不变」——运维据此回滚必然失败。
type AffinitySwitches struct {
	// Enabled 为假时会话绑定与前缀层都不参与选路。
	Enabled bool
	// ForcePrefix 为真时只跳过会话绑定层（前缀层照旧）。
	ForcePrefix bool
}

// Options 是选路器的构造选项。
type Options struct {
	// Source 提供供应商与端点快照，必填。
	Source Source
	// Health 为 nil 时不做熔断判定（等于「全健康」）。
	Health *HealthReader
	// SlowRate 为 nil 时不启用低速降权（等于全关）。
	//
	// 它与 `SlowRateMonitorEnabled` 是**两层**门：本字段是进程级装配（整个机制开不开），
	// 渠道级开关是逐渠道的（哪几家参与）。未装配时连读表函数都不进，故默认部署零开销。
	SlowRate *SlowRateReader
	// ModelUnavailable 是「上游结构化报 model_not_found」的短时提示表；
	// nil 表示未装配（不记录也不读取）。
	ModelUnavailable *ModelUnavailableHints
	// Affinity 为 nil 时不启用前缀亲和。
	Affinity *AffinityStore
	// AffinityIgnoreClientSessionID 是**模式开关**（对应系统设置 affinityIgnoreClientSessionId）：
	// 为真时强制前缀指纹粘性——会话绑定层整层跳过，与前缀亲和时代行为一致；
	// 为假时会话绑定优先、前缀亲和作兜底。它不管亲和开不开（那是 Affinity 是否装配）。
	//
	// 它同时决定请求日志的 session_identity_kind：为真且请求可指纹化时记 prefix_affinity，
	// 否则记 session_id。
	AffinityIgnoreClientSessionID bool
	// AffinitySwitches 是**逐请求**读亲和开关的注入缝；nil 时回落到 AffinityIgnoreClientSessionID
	// 的静态值（总闸按 Affinity 是否装配判定），即接线前的行为。
	//
	// 实现应复用 system_settings 的 cfgsync 快照（60s TTL + 失效广播），而不是每请求一次真库查询
	// ——仓内同款先例见 dataplane 的 wsEligibility 与 dialOptions.HTTP2Enabled。
	AffinitySwitches func(ctx context.Context) AffinitySwitches
	// Gates 是三个外部维度的钩子，零值即全部不判定。
	Gates Gates
	// Rand 是加权选择的随机源，返回 [0,1)；nil 时用全局随机源。
	// 注入它才能让「同一快照 + 同一随机序列」复现同一选择。
	Rand func() float64
	// Now 可注入时钟。
	Now func() time.Time
	// Logger 为 nil 时不输出。
	Logger *logx.Logger
	// EndpointGate 为真时在候选期排除「厂下无启用端点」的供应商（默认关闭，见 basicFilterRejection）。
	EndpointGate bool
	// SameProtocolWeightK 是同协议候选的权重倍率。
	//
	// 需求（用户）：优先级一致时优先走「不需要协议转换」的供应商，以吃到同协议带来的稳定性。
	// 语义边界（实现必须守住的四条）：
	//   1. 「同协议」复用 convert.IsNativePair —— 与 guard 的格式兼容过滤同一判据
	//      （filter.go 经 ResolveProtocolCompat 调它），不另写近似判断；
	//   2. 只在**同一最高优先组内**生效（selectTopPriority 的结果），不跳优先级；
	//   3. 是偏好而非独占：跨协议候选不被排除，只是权重更低（权重全为 0 的等概率兜底路径
	//      会在同协议子集内取，详见 selectOptimal）；
	//   4. 客户端格式未知（Request.Format == ""）时不判定——那时连格式兼容过滤也不判定，
	//      无法区分同协议。
	//
	// 取值：≤ 1 表示不启用（零值即不启用，保证未装配时不改变行为）；生产取值来自
	// config 的 CCH_SAME_PROTOCOL_WEIGHT_K。
	SameProtocolWeightK int
}

// Selector 是一次进程内共享的选路器，可并发使用。
type Selector struct {
	opts Options
	// warnedGroupPriorities 记录已就「脏 group_priorities」告警过的 (供应商, 键, 类型)。
	//
	// resolve 是**每请求**调用的，而脏值是库里的存量事实：不记已告警过的项，一行脏值
	// 会把日志在每请求上刷一遍（选路器与进程同生命周期，恰好是「每处只报一次」的天然作用域）。
	warnedGroupPriorities sync.Map
}

// Request 是一次选路的输入。它刻意不含请求正文以外的任何 session 内部状态。
type Request struct {
	// Model 是原始请求模型（Node 的 session.getOriginalModel）；空串表示资源类端点不带模型。
	Model string
	// Format 是客户端入站格式；空串表示未知（此时不做格式兼容判定）。
	Format convert.ClientFormat
	// Group 是有效分组（Node 的 getEffectiveProviderGroup：key.providerGroup > user.providerGroup > default）。
	// 空串表示不做分组过滤。
	Group string
	// KeyID 是 API Key 的 ID，用于亲和 scope tag；0 表示不参与亲和。
	KeyID int64
	// Endpoint 是端点维度上下文。
	Endpoint EndpointContext
	// ExcludeIDs 是故障转移排除列表（前序尝试失败的供应商）。
	ExcludeIDs []int64
	// AffinityBody 是已解析的请求正文，仅用于前缀亲和指纹；nil 表示本次不参与亲和。
	// 指纹是按需解析的事实，不是常驻状态：调用方应在亲和开关关闭时直接传 nil。
	AffinityBody map[string]any
	// AffinityFingerprint 是调用方预先算好的指纹链（见 Selector.FingerprintOf）。
	//
	// 为何要这个槽位：正文树在选路之后即可释放（省一份与正文同量级的常驻），而指纹按旧口径
	// 是每次 Select 都从整棵树重算。先算一次放在这里，选路、空闲重选与 F3b 供数共用同一条
	// 链，树释放之后仍能选路。nil 表示调用方没算：回落为按 AffinityBody 现算（旧行为）。
	AffinityFingerprint *FingerprintChain
	// AffinityLookup 是调用方已完成的亲和查找（Node 的 session.affinity.lookup）：
	// 非 nil 时选路直接复用，不再访问 Redis。
	AffinityLookup *AffinityLookup

	// ScheduleGate 是本次请求的调度窗口判定：返回 false 即该供应商不在活动时段内。
	//
	// 为何是请求级而不是 Options.Gates.Schedule：Node 在每次 pickRandomProvider 里
	// `await resolveSystemTimezone()` 后拿**同一个** systemTimezone 逐候选判定
	// （provider-selector.ts:1293,1305）；时区每请求解析一次，才是 Node 的口径。
	// nil 表示不判定（回退到 Options.Gates.Schedule）。
	ScheduleGate func(p Provider) bool
	// ClientGate 是本次请求的供应商客户端名单判定（Node Step 1 的 isClientAllowedDetailed）。
	// 返回 nil 表示该供应商未配名单（Node 在两侧名单都空时直接放行，不做判定）。
	// nil 字段本身表示不判定（回退到 Options.Gates.Client）。
	ClientGate func(p Provider) *ClientRestriction

	// SessionID 是本次请求的客户端会话身份，用于会话级低速冷却的过滤。
	//
	// 为何由调用方传而不是本包自取：会话身份的提取在 session 包，而 session 依赖 guard、
	// guard 依赖本包——本包反向依赖立即成环。这与 AffinityLookup 的注入缝同一模式：
	// 由 guard 适配器（已握有会话身份）填进来。空串表示无会话（不判定冷却，回落到渠道级降权）。
	SessionID string
	// SessionBinding 是本次请求的会话绑定快照（会话存在时非 nil）。
	//
	// ProviderID != 0 时优先于前缀亲和（会话粘性第一优先级）；ProviderID == 0 表示
	// 空绑定（新会话），仍从最小的 effectivePriority 档开始选（设计稿裁决 D）。
	// nil 表示本次无会话身份，跳过会话绑定层。
	//
	// 它是「会话级粘性」的注入缝：绑定读取在 session 包，本包只消费快照
	// （route 不得 import session：session → guard → route 成环）。
	SessionBinding *SessionBindingSnapshot
	// SessionIdentity 是本次会话身份的来源。前缀兜底层按「客户端是否显式带了 id」
	// 决定进不进，而不是按 SessionID 是否为空——会话包在客户端未带 id 时总会生成或
	// 恢复出一个非空 SessionID，按空串判定会让这道兜底永不触发（见 select.go 的注释）。
	// 零值即 SessionIdentityClient：既有调用方不传时行为与接线前逐字一致。
	SessionIdentity SessionIdentity
	// ProviderFilter 是调用方追加的硬过滤（例如检查点签发方限制）：返回 false 的候选在基础过滤阶段排除。
	ProviderFilter func(Provider) bool
	// CheckpointOrigin 非零表示本请求携带的压缩检查点钉死了原签发方（与 ProviderFilter 同源）：
	// 只有该 id 在「被暂时性理由剔除且无其他候选」时才有资格领取一次恢复探针。0 表示未锁定。
	CheckpointOrigin int64
}

// SessionIdentity 是会话身份的来源，决定前缀兜底层是否参与本次选路。
//
// 依据设计稿 §2：「前缀亲和（兜底）：sessionID == "" && fingerprintable」，
// 即它服务的是**客户端未带会话 id** 的请求（curl、不支持会话的旧客户端）。
type SessionIdentity int

const (
	// SessionIdentityClient 是客户端显式携带了会话 id（metadata.user_id / session_id 或
	// Codex 路径）。此情形走会话绑定层，**不**进前缀兜底（设计稿裁决 A：session id 为主）。
	// 取零值：既有调用方不传时行为与接线前逐字一致。
	SessionIdentityClient SessionIdentity = iota
	// SessionIdentityRecovered 是客户端未带 id，但按正文哈希找回了既有会话。
	// 仍属「客户端身份缺失」，故前缀兜底照旧参与（会话绑定命中时它会先短路）。
	SessionIdentityRecovered
	// SessionIdentityGenerated 是客户端未带 id 且未找到既有会话，由网关生成。
	SessionIdentityGenerated
)

// Result 是一次选路的结果与留痕。
type Result struct {
	// Provider 为 nil 表示无可用供应商（Node 返回 null 触发 503）。
	Provider *Provider
	// Context 是决策留痕，直接对应 provider_chain[].decisionContext。
	Context DecisionContext
	// Method 与 Reason 对应 provider_chain[].selectionMethod / reason。
	Method SelectionMethod
	Reason SelectionReason
	// CircuitState 是选中项的健康快照，对应 provider_chain[].circuitState。
	CircuitState CircuitState
	// Affinity 非 nil 表示本次系亲和命中。
	Affinity *AffinityNomination
	// AffinityLookup 是本次请求使用的亲和查找结果（**未命中时也非 nil**）：
	// 终态写回需要它的 IdentityFP 与 Generation 做 generation CAS。
	// 未参与亲和（开关关闭 / 无法指纹化 / 查找不可用）时为 nil。
	AffinityLookup *AffinityLookup
	// AffinityWriteback 是本次请求的亲和终态写回事实（**未命中时也非 nil**）。
	// 接线层把它装进 pctx，终态层在提交后调用；未参与亲和时为 nil。
	AffinityWriteback *AffinityWriteback

	// AffinityIdentity 非 nil 表示本次请求有亲和身份事实（对应 Node 的 session.affinity
	// 存在）。**与 AffinityLookup 不同**：查找不可用（Redis 故障）时仍非 nil，
	// 因为身份事实只依赖指纹链与键，不依赖 Redis。请求日志的 session_identity_kind 取它。
	AffinityIdentity *AffinityIdentity

	// SessionBindingBypass 留痕既有绑定未被采用的原因，不影响终态改绑 winner。
	SessionBindingBypass SessionBindingBypass

	// SlowProbe 非 nil 表示本次是**探针请求**：被隔离的组合因持有探针租约而被定向到。
	//
	// 为何是进程内事实而不进链 JSON：provider_chain 的键集有黄金样本的精确相等断言，
	// 加键即破坏对拍；而它需要被消费的场所（禁用竞速、终态释放租约、日志）全在进程内。
	SlowProbe *SlowProbeGrant

	// timestamp 是结果产出的毫秒时间戳，仅供落链使用，不参与选路语义。
	timestamp int64
}

// NewSelector 构造选路器。
func NewSelector(opts Options) *Selector {
	return &Selector{opts: opts}
}

// Select 是**首次选择**的入口，对应 Node 的 ProxyProviderResolver.ensure 的选择部分，
// 以及紧邻其前的亲和提名（provider-selector.ts:326 tryPrefixAffinityNomination，
// 守卫是 `!session.provider`）。
// （会话复用与故障转移循环属接线波次，本包只负责「给定输入选出供应商并留痕」。）
func (s *Selector) Select(ctx context.Context, req Request) (Result, error) {
	return s.resolve(ctx, req, true) // 首次选择：咨询亲和
}

// SelectFailover 是故障转移 / 重试 / 竞速取候选的入口，对应 Node 的
// ProxyProviderResolver.pickRandomProviderWithExclusion（provider-selector.ts:620）。
//
// 它必须**不咨询亲和**——这是 Node 的既有语义，不是本实现的取舍：Node 只在首次选择时
// 跑一次亲和提名，而故障转移走 forwarder.ts:4880 selectAlternative →
// pickRandomProviderWithExclusion → pickRandomProvider（provider-selector.ts:1168-1515），
// 该函数体内没有任何 affinity 引用，取候选是纯「selectTopPriority 分层 + 同档加权随机」。
//
// Go 先前在故障转移时复用 Select 并带上请求正文，于是先做了一次亲和提名。差别只在
// **亲和 hint 指向一家既非当前主选、又不在排除表的供应商**时才显现（典型成因：兄弟会话
// 刚写回更近的前缀记录）：那时 Go 会跳去那家，而 Node 会按分层重挑。主选总在排除表内的
// 常见情形被 `excluded` 挡住，所以这条分叉长期不可见（用例见 select_failover_affinity_test.go）。
func (s *Selector) SelectFailover(ctx context.Context, req Request) (Result, error) {
	return s.resolve(ctx, req, false) // 故障转移：绝不咨询亲和
}

// warnGroupPrioritiesIssues 就脏 group_priorities 告警（每处值只报一次）。
//
// 为什么告警在这里而不是在读库处：容错解码在 store 的只读层与 route 的桥接处，两者都是
// 纯函数、没有 logger；选路器有（Options.Logger）。做法对齐 guard 侧 error_rules 的既有
// 口径（`guard.error_rules.unknown_match_type`：脏值跳过 + 告警，事件名「域.字段.问题」）。
// 日志里**只带定位信息**（供应商、分组键、jsonb 类型），不带原始值。
func (s *Selector) warnGroupPrioritiesIssues(providers []Provider) {
	logger := s.opts.Logger
	if logger == nil {
		return
	}
	for _, provider := range providers {
		for _, issue := range provider.groupPrioritiesIssues {
			stamp := fmt.Sprintf("%d|%s|%s|%t", provider.ID, issue.Key, issue.JSONType, issue.TopLevel)
			if _, already := s.warnedGroupPriorities.LoadOrStore(stamp, struct{}{}); already {
				continue
			}
			fields := map[string]any{
				"providerId": provider.ID,
				"jsonType":   issue.JSONType,
				"topLevel":   issue.TopLevel,
			}
			if issue.Key != "" {
				fields["group"] = issue.Key
			}
			logger.Warn("route.group_priorities.invalid_value", fields)
		}
	}
}

// resolve 是两个入口的共同实现：硬校验过滤 → 亲和提名（可跳过）→ 同档加权随机。
//
// withAffinity 是两者唯一的差别。用具名形参而非两个近似函数体，是为了让「跳过的到底是
// 哪一段」只有一处定义：亲和提名还会顺带做一次 Redis 查找，而 AffinityStore.Lookup 的 Lua
// 在命中时**原子续期**，那属亲和状态改写——故障转移路径不该触发它。
func (s *Selector) resolve(ctx context.Context, req Request, withAffinity bool) (Result, error) {
	if s.opts.Source == nil {
		return Result{}, errNoSource
	}
	now := s.nowOr()
	nowMS := now.UnixMilli()

	providers, err := s.opts.Source.Providers(ctx)
	if err != nil {
		return Result{}, err
	}
	s.warnGroupPrioritiesIssues(providers)

	excluded := make(map[int64]bool, len(req.ExcludeIDs))
	for _, id := range req.ExcludeIDs {
		excluded[id] = true
	}

	// 低速降级的两次只读（渠道级降权 + 本会话冷却）在过滤之前一次取齐。
	//
	// 为何在过滤前：过滤阶段要用冷却集排除候选，降权阶段要用降权表排序——两者都必须先于
	// 本场的候选遍历。两次读均走 pipeline 且只看开启监控的渠道，未装配或全关时零往返。
	//
	// 为何传全量 providers 而不是过滤后的集：过滤结果依赖冷却集本身（先有鸡先有蛋），
	// 而多读几家未开启渠道的键代价为零（它们不进 Redis）。
	penalties, quarantineStates := s.slowRateAssessments(ctx, providers, req)
	cooldown := s.slowRateCooldown(ctx, providers, req)
	quarantineExcluded := quarantineExclusions(quarantineStates, req.KeyID, req.SessionID, now)
	// underSlowQuarantine 是「本次不得被亲和粘住」的判据：**带隔离态**即真（含闸门放行的家）。
	//
	// 为何不能只看 quarantineExcluded：那只收「闸门拒」的家，而闸门放行（连续干净样本把放行
	// 比例抬到 10%/30% 档）的家仍在 quarantineStates 里、却不进排除集。若亲和闸只认前者，
	// 放行档的慢渠道会被会话绑定/前缀亲和短路选中，其余候选全部 affinitySkipped——生产 1081750
	// 即此形态（慢渠道被粘住，健康候选一个没参与）。
	//
	// 不变量：quarantineExcluded 的键集恒为 quarantineStates 的子集——quarantineExclusions
	// 唯一写入的键来自遍历 states。故本判据等价于「该家是否在 quarantineStates 里」。将来若
	// 把别的排除来源并进 quarantineExcluded，须在此显式扩判据，勿依赖隐式兜底。
	underSlowQuarantine := func(providerID int64) bool {
		_, quarantined := quarantineStates[providerID]
		return quarantined
	}

	filtered := s.applyFilters(ctx, providers, filterInput{
		requestedModel:        req.Model,
		format:                req.Format,
		group:                 req.Group,
		excluded:              excluded,
		endpoints:             req.Endpoint,
		endpointGate:          s.opts.EndpointGate,
		gates:                 s.opts.Gates,
		scheduleGate:          req.ScheduleGate,
		clientGate:            req.ClientGate,
		cooldown:              cooldown,
		quarantined:           quarantineExcluded,
		ambiguousProbe:        s.ambiguousCooldownProbe(req),
		providerFilter:        req.ProviderFilter,
		checkpointOrigin:      req.CheckpointOrigin,
		checkpointOriginProbe: s.checkpointOriginProbe(),
	})
	dc := filtered.context
	healthy, modelUnavailable := s.softenModelUnavailable(req, &dc, filtered.healthy)
	filtered.healthy = healthy

	// 探针租约：被隔离的组合只在「有替代候选」时让开；完全没人探它就会永远停在隔离里
	// （干净样本只能由真的打到它的请求产出）。命中租约的本次请求被**定向**到该渠道。
	//
	// 只在**首次选择**路径上发探针（withAffinity 为真即首次选择）：故障转移路径此时已经
	// 带着排除列表在重挑，再塞一个慢渠道进去会把「换家」变成「回头撞同一家」。
	if withAffinity {
		if grant, probeProvider := s.nominateSlowProbe(ctx, req, filtered, quarantineStates, quarantineExcluded, now); grant != nil {
			dc.SelectedPriority = resolveEffectivePriority(*probeProvider, req.Group, penalties)
			return Result{
				Provider:     probeProvider,
				Context:      dc,
				Method:       MethodWeightedRandom,
				Reason:       ReasonSelectedInitial,
				CircuitState: s.circuitState(ctx, probeProvider.ID),
				SlowProbe:    grant,
				// 探针命中不得改写会话绑定：否则一个被隔离的渠道会靠探针把会话「拽」过去。
				SessionBindingBypass: SessionBindingBypassTransient,
				timestamp:            nowMS,
			}, nil
		}
	}

	// 亲和与会话绑定提名优先于加权随机（Node：显式 session 绑定 > 亲和 > 加权随机）。
	//
	// 故障转移路径整段跳过：此时 lookup / writeback / identity 一概为 nil——既不提名，
	// 也不产生终态写回事实（那会带上 generation 做 CAS），更不做命中续期。
	var (
		nominate         AffinityNomination
		lookup           *AffinityLookup
		writeback        *AffinityWriteback
		affinityIdentity *AffinityIdentity
		nominated        bool
		// bindingBypass 随 Result 交给接线层留痕，说明既有绑定为何未被采用。
		bindingBypass SessionBindingBypass
	)
	// 会话绑定层（第一优先级）：会话存在且已有非空绑定时短路，不查前缀、不跑加权随机。
	//
	// 为何在 filtered 之后：绑定候选必须通过全套硬校验（熔断、停用、分组、模型、端点、
	// 冷却等），而 applyFilters 正是那份校验的产物——在它之前短路等于绕开全部校验。
	// 候选不在 healthy 池时**不短路**，继续走后续层级；备用若成功，终态会改绑。
	//
	// 模式开关（AffinityIgnoreClientSessionID）为真时整层跳过：那就是「强制前缀粘性」
	// 的语义，也是设计 §5 说的 kill switch。缺了这道门，把它置真并不会退回前缀行为
	// （会话绑定短路只看 sessionID），kill switch 形同虚设。
	//
	// 总闸（s.opts.Affinity == nil 即未装配）门控**整层**：会话绑定与前缀同属亲和，
	// 总闸关时两者都不参与选路。缺这道门会出现「总闸报 disabled，会话粘性却在跑」的矛盾态
	// （会话绑定只看 req.SessionBinding，不查 store 是否装配）。
	// 亲和开关逐请求读（见 Options.AffinitySwitches）：总闸与模式都可在运行时由管理面改。
	switches := s.affinitySwitches(ctx)
	if withAffinity && s.opts.Affinity != nil && switches.Enabled {
		if !switches.ForcePrefix {
			bound, nomination := s.nominateBySessionBinding(ctx, req, excluded)
			// 隔离必须能拦住**会话绑定**（否则被粘住的会话会一次次绕过隔离撞回同一家）。
			// 拦下后不直接返回：走后续层级，仍记录本次跳过的原因。
			if nomination == sessionBindingNominated && !underSlowQuarantine(bound.ID) && !modelUnavailable[bound.ID] {
				selectedPriority := resolveEffectivePriority(bound, req.Group, penalties)
				survivors := affinitySurvivors(filtered.healthy, bound.ID, req.Group, penalties)
				dc.SurvivingCandidates = survivors
				dc.ConsideredCandidates = consideredFromSurvivors(survivors)
				dc.PriorityLevels = []int{selectedPriority}
				dc.SelectedPriority = selectedPriority
				dc.CandidatesAtPriority = []Candidate{{
					ID:             bound.ID,
					Name:           bound.Name,
					Weight:         bound.Weight,
					CostMultiplier: bound.CostMultiplier,
				}}
				return Result{
					Provider:     &bound,
					Context:      dc,
					Method:       MethodSessionReuse,
					Reason:       ReasonSelectedInitial,
					CircuitState: s.circuitState(ctx, bound.ID),
					// F3b 供数：会话粘性不写前缀键，但五列仍需指纹链纯计算的事实（设计稿裁决 C）。
					AffinityWriteback: s.f3bCacheScoreFacts(req),
					timestamp:         nowMS,
				}, nil
			}
			// 既有绑定未被采用：判定它是临时原因（熔断/会话冷却/读绑定行失败等）还是结构性原因。
			// 分类仅供留痕；成功终态不论分类都尝试改绑到 winner。
			//
			// 「读绑定行失败」必须由这里显式传入（nomination）：该情形下候选根本没读出来，
			// 不进过滤留痕，靠留痕推断会把它误记成「行已不存在」。
			bindingBypass = sessionBindingBypass(
				dc.FilteredProviders,
				req.SessionBinding,
				nomination == sessionBindingLookupFailed,
			)
			// 闸门放行的隔离家不在 FilteredProviders 里（它没被过滤），上面那条留痕会把它
			// 误记成结构性失效；隔离是临时原因（放行档随连续干净样本抬回），据事实改记 transient。
			if nomination == sessionBindingNominated && underSlowQuarantine(bound.ID) {
				bindingBypass = SessionBindingBypassTransient
			}
		}
		// 前缀层触发条件：客户端身份缺失，或强制前缀模式（忽略会话 ID）。
		//
		// 「客户端身份缺失」而非「SessionID 为空」：会话包在客户端未带 id 时总会生成或恢复
		// 出一个非空 SessionID（session/guard.go），按空串判定会让这道兜底在生产链上
		// **永不触发**——无 id 的客户端（curl、旧客户端）就此失去旧版已有的前缀粘性。
		// 设计稿 §2 正是把该情形定义为前缀兜底，§9 验收项 2 要求其记 prefix_affinity。
		if req.SessionID == "" || req.SessionIdentity != SessionIdentityClient || switches.ForcePrefix {
			nominate, lookup, writeback, affinityIdentity, nominated = s.nominateByAffinity(ctx, req, dc.FilteredProviders, excluded)
		}
		if nominated && modelUnavailable[nominate.Provider.ID] {
			nominated = false
			if writeback != nil {
				writeback.Bypass = AffinityBypassTransient
			}
		}
	}
	if nominated && !underSlowQuarantine(nominate.Provider.ID) {
		// 留痕「因亲和短路而未参与竞争」的那批候选。必须在短路返回之前记下：此后
		// filtered.health 就不再被读过，漏在这里即永久丢失（用户看到的「1/2/3 都没参与决策」
		// 就是漏记造成的）。
		//
		// 优先级一律取**分组覆盖后**的值：分层是拿它算的，记配置值会让「选中哪一档」与
		// priorityLevels 自相矛盾（生产实证：fan 组下配置 4、分层 0，链上却写 selectedPriority=4）。
		// 两个键都写，且由**同一次计算**投影而来（见 consideredFromSurvivors）：consideredCandidates
		// 是跨路径统一的「参与池」（界面读它），survivingCandidates 多带一位 affinitySkipped，
		// 回答「为何未参与竞争」。只写后者的话，统一读前者的界面在亲和行上什么也看不到——
		// 生产 3 小时窗口 1549 行 affinity_hit 正是如此（considered 合计 0、surviving 合计 5108）。
		selectedPriority := resolveEffectivePriority(nominate.Provider, req.Group, penalties)
		survivors := affinitySurvivors(filtered.healthy, nominate.Provider.ID, req.Group, penalties)
		dc.SurvivingCandidates = survivors
		dc.ConsideredCandidates = consideredFromSurvivors(survivors)
		dc.PriorityLevels = []int{selectedPriority}
		dc.SelectedPriority = selectedPriority
		dc.CandidatesAtPriority = []Candidate{{
			ID:             nominate.Provider.ID,
			Name:           nominate.Provider.Name,
			Weight:         nominate.Provider.Weight,
			CostMultiplier: nominate.Provider.CostMultiplier,
		}}
		return Result{
			Provider:             &nominate.Provider,
			Context:              dc,
			Method:               MethodPrefixAffinity,
			Reason:               ReasonSelectedAffinity,
			CircuitState:         s.circuitState(ctx, nominate.Provider.ID),
			Affinity:             &nominate,
			AffinityLookup:       lookup,
			AffinityWriteback:    writeback,
			AffinityIdentity:     affinityIdentity,
			SessionBindingBypass: bindingBypass,
			timestamp:            nowMS,
		}, nil
	}

	if len(filtered.healthy) == 0 {
		return Result{
			Context:              dc,
			Method:               MethodWeightedRandom,
			AffinityLookup:       lookup,
			AffinityWriteback:    writeback,
			AffinityIdentity:     affinityIdentity,
			SessionBindingBypass: bindingBypass,
			timestamp:            nowMS,
		}, nil
	}

	top := selectTopPriority(filtered.healthy, req.Group, penalties)
	dc.PriorityLevels = priorityLevels(filtered.healthy, req.Group, penalties)
	// 与分层同源：排序用的是 resolveEffectivePriority（含分组覆盖），这里若用配置值，就会把
	// 「选中了 0 档」记成「选中了配置档位」，使用者据此误判成「低优先级被选中」。
	dc.SelectedPriority = resolveEffectivePriority(top[0], req.Group, penalties)

	weighting := resolveTierWeights(top, req.Format, s.opts.SameProtocolWeightK)

	dc.CandidatesAtPriority = make([]Candidate, 0, len(top))
	for index, p := range top {
		probability := 0.0
		switch {
		case weighting.total > 0:
			probability = float64(weighting.weights[index]) / float64(weighting.total)
		case weighting.preferSameOnly && weighting.same[index]:
			probability = 1 / float64(weighting.sameCount)
		}
		candidate := Candidate{
			ID:             p.ID,
			Name:           p.Name,
			Weight:         p.Weight,
			CostMultiplier: p.CostMultiplier,
			Probability:    probability,
		}
		if weighting.enabled {
			same := weighting.same[index]
			effective := float64(weighting.weights[index])
			candidate.SameProtocol = &same
			candidate.EffectiveWeight = &effective
		}
		dc.CandidatesAtPriority = append(dc.CandidatesAtPriority, candidate)
	}

	selected := s.selectOptimal(top, weighting)
	dc.ConsideredCandidates = consideredCandidates(filtered.healthy, selected.ID, req.Group, penalties)
	method := MethodWeightedRandom
	if dc.GroupFilterApplied {
		method = MethodGroupFiltered
	}
	return Result{
		Provider:             &selected,
		Context:              dc,
		Method:               method,
		Reason:               ReasonSelectedInitial,
		CircuitState:         s.circuitState(ctx, selected.ID),
		AffinityLookup:       lookup,
		AffinityWriteback:    writeback,
		AffinityIdentity:     affinityIdentity,
		SessionBindingBypass: bindingBypass,
		timestamp:            nowMS,
	}, nil
}

// affinitySwitches 给出本次请求生效的亲和开关。
//
// 未注入逐请求读取面时回落到静态值：总闸按 Affinity 是否装配判定（调用方已先查过），
// 模式取 AffinityIgnoreClientSessionID。这条回落是**接线前的行为**，既有测试与模拟器
// （无请求上下文、无设置快照）依赖它。
func (s *Selector) affinitySwitches(ctx context.Context) AffinitySwitches {
	if s.opts.AffinitySwitches != nil {
		return s.opts.AffinitySwitches(ctx)
	}
	return AffinitySwitches{Enabled: true, ForcePrefix: s.opts.AffinityIgnoreClientSessionID}
}

// consideredCandidates 把「通过全部硬校验的候选池」投影为决策留痕。
//
// 为什么需要（用户实证，2026-09-14）：priorityLevels 只说「有哪些档位」，candidatesAtPriority 只记
// **最高档**的候选。于是「档位更低而落选」的家在链上完全不可见——用户看着链里只有一家，报
// 「我看这个会话的决策链，还是看不到 opencode 那几个渠道参与呢？」，而它们其实都在候选池里。
//
// 顺序沿用通过集自身的顺序（与 filteredProviders、affinitySurvivors 的记法一致），不重排：
// 排序是展示层的事，记录层改动顺序会让同一事实在不同版本产生不同 JSON，白白制造对拍噪声。
//
// 返回 nil 即**无可报之事**：通过集里只有一家，它必然被选中，没有「参与了却没选中」可说。
// 此时键不出现，与黄金样本的键集精确相等断言保持一致（与 survivingCandidates 同一手法）。
func consideredCandidates(
	healthy []Provider,
	selectedID int64,
	userGroup string,
	penalties penaltyTable,
) []ConsideredCandidate {
	if len(healthy) < 2 {
		return nil
	}
	out := make([]ConsideredCandidate, 0, len(healthy))
	for _, p := range healthy {
		out = append(out, consideredCandidate(p, selectedID, userGroup, penalties))
	}
	return out
}

// consideredCandidate 把一家供应商投影为候选留痕（两个数组共用，保证字段同形）。
func consideredCandidate(p Provider, selectedID int64, userGroup string, penalties penaltyTable) ConsideredCandidate {
	return ConsideredCandidate{
		ID:                p.ID,
		Name:              p.Name,
		Priority:          p.EffectivePriority(),
		EffectivePriority: resolveEffectivePriority(p, userGroup, penalties),
		Weight:            p.Weight,
		CostMultiplier:    p.CostMultiplier,
		Selected:          p.ID == selectedID,
		SlowPenalty:       penalties[p.ID],
	}
}

// selectTopPriority 复刻 selectTopPriority：只保留有效优先级最小（数值最小 = 最高优先）的一组。
func selectTopPriority(providers []Provider, userGroup string, penalties penaltyTable) []Provider {
	if len(providers) == 0 {
		return nil
	}
	lowest := resolveEffectivePriority(providers[0], userGroup, penalties)
	for _, p := range providers[1:] {
		if value := resolveEffectivePriority(p, userGroup, penalties); value < lowest {
			lowest = value
		}
	}
	out := make([]Provider, 0, len(providers))
	for _, p := range providers {
		if resolveEffectivePriority(p, userGroup, penalties) == lowest {
			out = append(out, p)
		}
	}
	return out
}

// priorityLevels 复刻 Node 的 priorityLevels：去重后升序。
func priorityLevels(providers []Provider, userGroup string, penalties penaltyTable) []int {
	out := make([]int, 0, len(providers))
	for _, p := range providers {
		out = append(out, resolveEffectivePriority(p, userGroup, penalties))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// tierWeights 是「同一最高有效优先档内」的加权取样参数。
//
// 抽出来是为了让**真实选路与调度模拟共用同一份算法**：模拟器原先按原始权重展示占比，
// 而实选按有效权重（同协议候选乘 K）取样，同一组候选在预览与实际里给出两个份额。
// 留痕口径不变：weights 仍记在候选的 effectiveWeight 上，全零时的抽样兜底也不改留痕。
type tierWeights struct {
	// enabled 表示同协议偏好是否生效（决定留痕要不要带 sameProtocol/effectiveWeight）。
	enabled bool
	// weights 是实际抽样权重（启用偏好时同协议候选已乘 K），int64 避免大权重相加溢出。
	weights []int64
	// same 标记各候选是否同协议（与 weights 同序）。
	same []bool
	// total 是 weights 之和。
	total int64
	// sameCount 是同协议候选数。
	sameCount int
	// preferSameOnly 是「权重全为 0 且存在同协议候选」的退化兜底：只在同协议候选里等概率取
	// （Node 语义：全零时等概率；启用偏好时等概率也该体现偏好）。跨协议候选不被排除，
	// 只是不参与本次取值，留痕里的 effectiveWeight 仍为 0。
	preferSameOnly bool
}

// resolveTierWeights 计算档内加权取样参数。
func resolveTierWeights(providers []Provider, format convert.ClientFormat, k int) tierWeights {
	pref := newSameProtocolPreference(format, k)
	out := tierWeights{
		enabled: pref.enabled,
		weights: make([]int64, len(providers)),
		same:    make([]bool, len(providers)),
	}
	for index, p := range providers {
		weight := int64(p.Weight)
		same := pref.isSame(format, p)
		out.same[index] = same
		if same {
			weight *= int64(pref.k)
			out.sameCount++
		}
		out.weights[index] = weight
		out.total += weight
	}
	out.preferSameOnly = pref.enabled && out.total == 0 && out.sameCount > 0
	return out
}

// selectOptimal 复刻 selectOptimal：先按成本倍率升序稳定排序，再按权重加权随机。
func (s *Selector) selectOptimal(providers []Provider, weighting tierWeights) Provider {
	if len(providers) == 1 {
		return providers[0]
	}
	order := make([]int, len(providers))
	for index := range order {
		order[index] = index
	}
	sort.SliceStable(order, func(a, b int) bool {
		return providers[order[a]].CostMultiplierFloat() < providers[order[b]].CostMultiplierFloat()
	})
	if weighting.preferSameOnly {
		subset := make([]int, 0, len(order))
		for _, index := range order {
			if weighting.same[index] {
				subset = append(subset, index)
			}
		}
		if len(subset) > 0 {
			return s.weightedRandom(providers, weighting.weights, subset)
		}
	}
	return s.weightedRandom(providers, weighting.weights, order)
}

// weightedRandom 复刻 weightedRandom：按 order 给定的顺序对候选加权随机；
// 总权重为 0 时退化为等概率随机取一项（与 Node 的 selectOptimal 一致：
// Node 在那里不重排，因此本函数的 order 参数就是「候选的取值顺序」）。
func (s *Selector) weightedRandom(providers []Provider, weights []int64, order []int) Provider {
	total := int64(0)
	for _, index := range order {
		total += weights[index]
	}
	if total == 0 {
		index := int(s.rand() * float64(len(order)))
		if index >= len(order) {
			index = len(order) - 1
		}
		if index < 0 {
			index = 0
		}
		return providers[order[index]]
	}
	target := s.rand() * float64(total)
	cumulative := int64(0)
	for _, index := range order {
		cumulative += weights[index]
		if target < float64(cumulative) {
			return providers[index]
		}
	}
	return providers[order[len(order)-1]]
}

func (s *Selector) rand() float64 {
	if s.opts.Rand != nil {
		value := s.opts.Rand()
		return clampUnit(value)
	}
	return rand.Float64()
}

func clampUnit(value float64) float64 {
	switch {
	case value < 0:
		return 0
	case value >= 1:
		// 与 Math.random() 一致：取值区间为 [0,1)，1 视为接近 1 的最大值。
		return 0.9999999999999999
	default:
		return value
	}
}

func (s *Selector) circuitState(ctx context.Context, providerID int64) CircuitState {
	if s.opts.Health == nil {
		return StateClosed
	}
	return s.opts.Health.ProviderState(ctx, providerID)
}
