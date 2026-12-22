package forward

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/ingress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// Category 是错误分类，逐项对齐 errors.ts 的 ErrorCategory。
//
// 分类决定三件事：是否重试当前供应商、重试耗尽后是否切换供应商、是否计入熔断器。
type Category int

const (
	// CategoryProviderError 表示供应商问题（真实 4xx/5xx HTTP 错误、空响应、
	// 以 400 回传的存储容量故障）。计熔断器；重试当前供应商；耗尽后切换。
	CategoryProviderError Category = iota
	// CategorySystemError 表示系统/网络问题（连接失败、DNS、超时、连接被重置）。
	// 默认不计熔断器（Node 侧由 ENABLE_CIRCUIT_BREAKER_ON_NETWORK_ERRORS 决定）；
	// 重试当前供应商并推进端点索引；耗尽后切换。
	CategorySystemError
	// CategoryClientAbort 表示客户端主动中断。不重试、不切换、不计熔断。
	CategoryClientAbort
	// CategoryNonRetryableClientError 表示客户端输入错误（由错误规则命中判定）。
	// 不重试、不切换、不计熔断。
	CategoryNonRetryableClientError
	// CategoryResourceNotFound 表示上游 404。不计熔断；可重试；耗尽后切换。
	CategoryResourceNotFound
	// CategoryLocalOverload 表示本地准入过载（数据库连接池准入、入站内存准入）。
	// 不重试、不切换、不计任何熔断器——问题在本进程，惩罚供应商是错的。
	CategoryLocalOverload
	// CategoryProviderUnsupportedInput 表示上游**明确声明该客户端输入形态不受支持**
	// （例如「image URLs are not currently supported, please use base64 encoded data instead」）。
	//
	// 属性：**不在同一供应商重试、但允许换供应商**。判据是「同一份必然再被拒」应用在**这一家**：
	// 同家重试只是把同一份输反复送上去，而候选池里另一家可能本来就支持该形态。也不计熔断器
	// ——供应商拒绝一种它不支持的输入形态，不是它的健康度问题。
	CategoryProviderUnsupportedInput
	// CategoryProviderSaturated 表示该供应商的并发会话额度已满（providers.limit_concurrent_sessions）：
	// 本次尝试**没有发出去**，名额没占上（见 limit.CheckAndTrackProviderAttempt 的原子判定）。
	//
	// 属性：**不在同一家重试、但换家**。判据是「这家此刻就是满的」——立刻重试还是满的，
	// 而别家可能还有空位；不计熔断器，因为「满」是容量事实、不是健康度问题，
	// 记成故障会把健康渠道的熔断器打开（与 Node 对并发拒绝不惩罚供应商的口径一致）。
	//
	// 为什么**不能**复用 CategoryLocalOverload：那一档的语义是「问题在本进程」，
	// 而它的 SwitchesProvider() 为假（见下）且 hedge 会在该类失败时立刻收束整场竞速
	// （见 hedge.go 的收束分支）——正好把「换一家」这个唯一正确的动作掐掉。
	CategoryProviderSaturated
	// CategorySlowRate 表示**我们主动判定的慢**：提交前停滞探测（FailSlowProbe）或分级速率闸
	// （FailSlowRate）判定该家这一次的产出不达标。上游并未报错（没有真实 4xx/5xx），慢是实测结论。
	//
	// 属性：**不在同一家重试（立即换家）**、且换家；**不计熔断器**。
	//
	// 三属性各自的理由：
	//   - 不同家重试：「这一家此刻慢」与「这一份输入会被拒」无关，但同一家**同一刻**大概率还是慢；
	//     而同家重试要白等一个 RetryDelay 再加上一次完整的判慢周期——生产实测单条请求因此拖到
	//     390s/220s/202s，而客户端拿到的却是 HTTP 200。立即换家才是对的。
	//   - 不计熔断：「慢」不是「错」。慢渠道该走低速降权/隔离那条路（它有自己的滑窗、惩罚与恢复），
	//     而不是被打成硬故障——进了熔断器就没有渐进恢复的机会了。
	//
	// 只对**主动判慢**成立：真实的 4xx/5xx、空响应、上游断开仍是 CategoryProviderError，
	// 行为逐字不变（仍同家重试）。
	CategorySlowRate
)

// String 返回与 Node 侧错误分类同名的英文标识，供日志与落链使用。
//
// 跨语言约束：`CategoryNonRetryableClientError` 必须返回 `client_error_non_retryable`——
// 该词同时是链上 reason（见 chainreason.go 的词表说明）与 Node 排除词表的条目；
// 历史实现返回的 `non_retryable_client_error` 是 Go 自造词，会让消费者把它算成失败。
func (c Category) String() string {
	switch c {
	case CategoryProviderError:
		return "provider_error"
	case CategorySystemError:
		return ReasonSystemError
	case CategoryClientAbort:
		return ReasonClientAbort
	case CategoryNonRetryableClientError:
		return ReasonClientErrorNonRetryable
	case CategoryResourceNotFound:
		return ReasonResourceNotFound
	case CategoryProviderUnsupportedInput:
		return ReasonUnsupported
	case CategoryLocalOverload:
		return "local_overload"
	case CategoryProviderSaturated:
		return ReasonConcurrentLimitFailed
	case CategorySlowRate:
		// 本词仅作 Go 侧日志与错误文案标识，**不落** provider_chain：链上 reason 由
		// reasonForCategory 给出（此档仍写 vendor_type_all_timeout，与改造前逐字一致），
		// 故不引入新的跨语言词。
		return "slow_rate"
	default:
		return "unknown"
	}
}

// RetriesSameProvider 报告该分类是否在重试当前供应商。
func (c Category) RetriesSameProvider() bool {
	switch c {
	case CategoryProviderError, CategorySystemError, CategoryResourceNotFound:
		return true
	case CategorySlowRate:
		// 显式写出而不是依赖 default：「慢」必须在同一家上不重试，而将来若有人把本分类
		// 并进上面的允许集，就在这里当场可读得出来。
		return false
	default:
		return false
	}
}

// SwitchesProvider 报告该分类在重试耗尽后是否切换到下一个供应商。
func (c Category) SwitchesProvider() bool {
	switch c {
	case CategoryProviderError, CategorySystemError, CategoryResourceNotFound, CategoryProviderUnsupportedInput,
		CategoryProviderSaturated, CategorySlowRate:
		return true
	default:
		return false
	}
}

// CountsTowardCircuit 报告该分类在重试耗尽时是否计入供应商熔断器。
//
// 网络错误（CategorySystemError）在 Node 侧默认不计入，由开关决定，故此处返回 false，
// 计入与否由 Deps.CountNetworkFailureTowardCircuit 在调用点决定。
func (c Category) CountsTowardCircuit() bool {
	switch c {
	case CategoryProviderError:
		return true
	case CategorySlowRate:
		// 「慢」不是「错」：计熔断会让一次慢峰把渠道打成硬故障，反而丧失渐进恢复的机会。
		// 显式写出是为了拖住将来把本分类并进 ProviderError 的动作（那会静默回归）。
		return false
	default:
		return false
	}
}

// RetryableStatusMarker 是「以 400 回传的上游存储容量故障」标记，逐条对齐
// errors.ts 的 RETRYABLE_UPSTREAM_STORAGE_ERROR_MARKERS。
var RetryableStatusMarker = []string{
	"disk storage creation failed",
	"disk free-space floor reached",
}

// RuleMatcher 判定上游错误内容是否命中错误规则。
//
// Node 侧由数据库错误规则驱动（cfgsync 的 error_rules 通道），命中即归为
// CategoryNonRetryableClientError。为 nil 时不做规则匹配——此时客户端输入错误会被
// 归为 CategoryProviderError，退化为「重试并切换」，与 Node 冷启动规则未装载时的行为一致。
type RuleMatcher interface {
	Matches(content string) bool
}

// RuleCategoryMatcher 是 RuleMatcher 的可选扩展：报告**命中的全部规则的 category 列**（去重）。
//
// 为何需要它：「命中即终止」对「Prompt 超限」「内容过滤」是对的（换一家也一样会被拒），
// 但对「本供应商不支持该输入形态」就错了——后者是供应商局部能力缺口，换家可能成。
// 两族规则在库里只差 category 一列，所以区分只能由规则自身给出。
//
// 报全部而非一条：多族同时命中时取哪一档属转发语义，归 forward 决定；实现方只做结构
// 匹配，不该知道哪一档更保守。未实现本接口、或未命中时，一律按
// CategoryNonRetryableClientError 处理（与扩展前行为一致）。
type RuleCategoryMatcher interface {
	MatchedCategories(content string) []string
}

// RuleCategoryProviderUnsupportedInput 是「上游不支持该输入形态」类规则的 category 取值。
//
// 真源在 store（默认规则那一族与匹配后的瞬时措辞否定判定同属一处），此处只是转发常量；
// 管理面的取值域（adminapi 的 a14ErrorRuleCategories）与前端 zod 镜像同表维护。
const RuleCategoryProviderUnsupportedInput = store.RuleCategoryProviderUnsupportedInput

// CategoryForRuleCategory 把错误规则的 category 列映射为转发分类。
//
// 只有 provider_unsupported_input 一档不是「客户输入错误」；其余（含空值与未知值）都按不可
// 重试的客户端错误处理——这是引入本映射之前的既有语义，不得因为出现新词而改变。
func CategoryForRuleCategory(ruleCategory string) Category {
	if strings.EqualFold(strings.TrimSpace(ruleCategory), RuleCategoryProviderUnsupportedInput) {
		return CategoryProviderUnsupportedInput
	}
	return CategoryNonRetryableClientError
}

// BodyErrorDetector 判定「HTTP 200 但正文实为错误」的上游响应（Node 的 fake-200 检测）。
//
// 实体属后续波次；为 nil 时不做检测，这类响应被当作成功，缺口记录在 Result.DetectorMissing。
type BodyErrorDetector interface {
	// Detect 返回推断出的状态码、错误文案与是否命中；未命中返回 false。
	Detect(protocol string, isSSE bool, body string) (statusCode int, message string, ok bool)
}

// Failure 是一次尝试失败的完整归因，承载重试决策与落链所需的全部事实。
const (
	// ProbeSlowKindStall 表示判慢来自「首字后停滞」探测：自首个非空 chunk 起 T 秒零内容。
	ProbeSlowKindStall = "stall"
	// ProbeSlowKindRate 表示判慢来自分级速率闸：有语义内容但速率不达标。
	ProbeSlowKindRate = "rate"
)

// RetryDecision 固定取值：转发循环在失败决策点实际采用的「不再发送」原因。
const (
	RetryDecisionNoReplay               = "no_replay"
	RetryDecisionPassthrough            = "passthrough"
	RetryDecisionClientAbort            = "client_abort"
	RetryDecisionNonRetryable           = "non_retryable"
	RetryDecisionUnsafeReplay           = "unsafe_replay"
	RetryDecisionMaxAttemptsOne         = "max_attempts_one"
	RetryDecisionTransientRetryOnly     = "transient_retry_only"
	RetryDecisionBudgetExhausted        = "budget_exhausted"
	RetryDecisionRecoveryAlreadyUsed    = "recovery_already_used"
	RetryDecisionRequestBudgetExhausted = "request_budget_exhausted"
	RetryDecisionNotEligible            = "not_eligible"
)

type Failure struct {
	// Category 是分类结果，决定重试与切换。
	Category Category
	// StatusCode 是上游 HTTP 状态码；0 表示没有上游响应（传输层失败）。
	StatusCode int
	// Message 是错误文案；来自上游正文的提取结果，或传输层错误描述。
	Message string
	// Body 是上游正文，已按 BodyLimit 截断。
	Body string
	// ChainMessage 是尝试留痕（provider_chain[].errorMessage）要写的说明；空串表示沿用 Message。
	//
	// 只有门控失败单独给值：Message 是客户端可见文案（gate_error 时即上游原文，属既有契约），
	// 而尝试留痕要可查且不得带任何上游自由字符串，两者因此分开。
	ChainMessage string
	// Synthetic 为真表示状态码由 200 正文推断而来（fake-200），不是真实传输状态。
	Synthetic bool
	// EmptyResponse 为真表示上游返回了空正文（Node 的 EmptyResponseError）。
	EmptyResponse bool
	// Internal 为真表示错误由本进程产生（计划构造失败、本地过载），没有上游参与。
	Internal bool
	// NoReplay 为真表示请求已发往上游、结果不确定，不得重试、切换或回退重放。
	NoReplay bool
	// RequestScoped 为真表示失败由请求内容决定，同一请求在任何供应商上都复现。
	//
	// 它仍然 failover（客户端确实拿不到可用响应），但不计入供应商健康度：把「毒性请求」
	// 记成供应商故障，会让客户端重试把健康供应商的熔断器打开。判定口径见
	// gate.IsRequestScopedGateFailure。
	RequestScoped bool
	// TransientUpstreamError 为真表示失败来自上游**结构化的临时错误帧**：门控提交前收到
	// response.failed 且错误码为 server_error（判据见 gate.IsTransientServerErrorFrame）。
	//
	// 它不是“可重试分类”之外的另一套分类，而是「同一个请求换一次可能就成」的上游自述。
	// 唯一的读方是 Deps.TransientRetryOnly 路径上的同家补试判定——其余路径不看这个字段。
	TransientUpstreamError bool
	// AmbiguousPrecommitError 为真表示门控提交前收到无明确永久/临时声明的通用
	// event=error，且既有规则分类仍为供应商错误/502。它不等于可重试：还需调用方
	// 确认正文可安全重放，且只允许一次独立于供应商重试上限的同家补试。
	AmbiguousPrecommitError bool
	// OverloadPrecommitError 为真表示门控提交前收到结构化的显式 overloaded_error
	// 错误帧（判据见 gate.IsOverloadPrecommitErrorFrame）。它同样不等于可重试：
	// 仅在调用方确认正文可安全重放时允许一次独立于供应商重试上限的同家补试。
	OverloadPrecommitError bool
	// RetryDecision 是转发循环在最终失败时记录的固定重试决策（为何没有再次发送）。
	// 只写固定常量，供诊断日志直接读取，不从尝试次数事后推断。
	RetryDecision string

	ProviderID   int64
	ProviderName string
	EndpointID   int64
	EndpointURL  string
	// ConcurrencyCurrent / ConcurrencyLimit 只在 CategoryProviderSaturated 上有值：
	// 前者是拒绝当时的并发会话读数，后者是该渠道配的上限。终态用它拼 429 信封的
	// current / limit 两字段（见 dataplane 的 saturationRateLimitBlock）。
	ConcurrencyCurrent int
	ConcurrencyLimit   int
	// ProbeSlow 为真表示本次尝试因**主动判慢**被丢弃：首字节已到，但自首字节起
	// 超过探测阈值仍未产出可提交内容（stall），或已有内容但速率达不到分级速率闸的阈值（rate）。
	// 它不是传输故障，而是「这家在磨」的实测结论。
	ProbeSlow bool
	// ProbeSlowKind 区分判慢来源：stall（首字后停滞）与 rate（分级速率闸）。
	// ProbeSlow 为假时为空串。
	ProbeSlowKind string
	// ProbeElapsedMS 是自首字节起、直到判废的时长（毫秒）；ProbeSlow 为假时无意义。
	ProbeElapsedMS int
	// ProbeSlowBytesPerSecond 是速率闸判慢时的实测速率（字节/秒）；非 rate 来源为 0。
	ProbeSlowBytesPerSecond int
	Attempt                 int

	// Err 是底层错误，保留 errors.Is 链路。
	Err error
}

// Error 实现 error；文案不含密钥与请求正文（Internal 失败的 Message 由本进程生成，可一并展示）。
func (f *Failure) Error() string {
	if f == nil {
		return "forward: 尝试失败"
	}
	target := f.ProviderName
	if target == "" {
		target = fmt.Sprintf("provider#%d", f.ProviderID)
	}
	if f.StatusCode > 0 {
		if f.Internal && f.Message != "" {
			return fmt.Sprintf("forward: %s 返回 %d（%s，第 %d 次尝试）：%s", target, f.StatusCode, f.Category, f.Attempt, f.Message)
		}
		return fmt.Sprintf("forward: %s 返回 %d（%s，第 %d 次尝试）", target, f.StatusCode, f.Category, f.Attempt)
	}
	return fmt.Sprintf("forward: %s 失败（%s，第 %d 次尝试）：%s", target, f.Category, f.Attempt, f.Message)
}

// attemptMessage 取尝试留痕要写的说明：门控失败用脱敏摘要，其余沿用 Message。
func attemptMessage(failure *Failure) string {
	if failure.ChainMessage != "" {
		return failure.ChainMessage
	}
	return failure.Message
}

// Unwrap 暴露底层错误。
func (f *Failure) Unwrap() error {
	if f == nil {
		return nil
	}
	return f.Err
}

// IsLocalOverloadError 报告错误是否属于「本进程过载」——数据库连接池准入与入站内存准入。
//
// 两者都必须先于传输层判定：Node 侧注释明确写了「避免重试上游或惩罚 Provider/endpoint circuit」。
func IsLocalOverloadError(err error) bool {
	if err == nil {
		return false
	}
	var admission *store.AdmissionError
	if errors.As(err, &admission) {
		return true
	}
	return ingress.IsCapacityError(err)
}

// IsClientAbortError 报告错误是否代表客户端主动中断。
//
// 判定顺序对齐 Node：真实上游 5xx 优先于中断启发式（调用方在 Classify 里先判状态码），
// 这里只负责「取消」这一类。
func IsClientAbortError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	return errors.Is(err, dial.ErrContextCanceled)
}

// ClassifyInput 是一次失败归因所需的全部输入。
type ClassifyInput struct {
	// StatusCode 是上游 HTTP 状态码；0 表示没有上游响应。
	StatusCode int
	// Synthetic 为真表示状态码由 200 正文推断而来，不能作为权威传输状态。
	Synthetic bool
	// Err 是底层错误（传输层或本地错误）。
	Err error
	// Body 是上游正文，用于 400 存储容量标记与错误规则匹配。
	Body string
	// EmptyResponse 为真表示上游返回了空正文（Node 的 EmptyResponseError）。
	EmptyResponse bool
	// ProviderLocalModelUnavailable 为真表示上游以 404 报「本账号池不支持该模型」，
	// 属供应商局部能力缺口而非请求错误。
	ProviderLocalModelUnavailable bool
	// Rules 为 nil 时跳过错误规则匹配。
	Rules RuleMatcher
}

// Classify 按 errors.ts 的 categorizeErrorAsync 优先级链给出分类。
//
// 顺序不可调整，每一步都有明确理由（均出自 Node 侧注释）：
//  1. 真实上游 5xx 永远是供应商故障，必须先于中断与传输启发式——否则 5xx 正文里的
//     "canceled"/"timeout" 字样会把供应商故障误判成客户端行为。
//  2. 客户端中断：不重试、不切换。
//  3. 本地准入过载：问题在本进程，不重试上游也不惩罚供应商。
//  4. 传输错误：始终系统错误，不受正文内容影响。
//  5. 供应商局部模型缺口（404）：可换供应商重试，不按客户端错误处理。
//  6. 以 400 回传的存储容量故障：属供应商故障，必须先于宽泛的客户端错误规则。
//  7. 错误规则命中：按规则的 category 分档——默认是不重试不切换的客户端输入错误，
//     只有「上游不支持该输入形态」那一档换成「不重试但可换家」（见 RuleCategoryMatcher）。
//  8. 其余 HTTP 错误：404 单列，其余都是供应商故障。
//  9. 空响应：供应商故障。
//  10. 兜底：系统错误。
func Classify(in ClassifyInput) Category {
	if in.StatusCode >= 500 && in.StatusCode < 600 && !in.Synthetic {
		return CategoryProviderError
	}
	if IsClientAbortError(in.Err) {
		return CategoryClientAbort
	}
	if IsLocalOverloadError(in.Err) {
		return CategoryLocalOverload
	}
	if in.Err != nil && isTransportError(in.Err) {
		return CategorySystemError
	}
	if in.ProviderLocalModelUnavailable {
		return CategoryResourceNotFound
	}
	if in.StatusCode == 400 && !in.Synthetic && hasStorageCapacityMarker(in.Body) {
		return CategoryProviderError
	}
	if category, matched := classifyByRules(in.Rules, in.Body); matched {
		return category
	}
	if in.StatusCode > 0 {
		if in.StatusCode == 404 {
			return CategoryResourceNotFound
		}
		return CategoryProviderError
	}
	if in.EmptyResponse {
		return CategoryProviderError
	}
	return CategorySystemError
}

// classifyByRules 在规则命中时给出分类；第二个返回值为「是否命中」。
//
// 判据取两族的并集而非「第一条命中」：装载顺序由规则的 (priority, id) 决定，那是运营可改的
// 数据，把语义挂在它上面会让「改个优先级」悄悄换掉重试行为。同一正文同时命中两族时取更保守
// 的一档（不可重试），于是本函数只能让**此前没有任何规则命中**的文案多一条「换家」机会，
// 不会改变任何既有命中文案的走向。
func classifyByRules(rules RuleMatcher, body string) (Category, bool) {
	if rules == nil || !rules.Matches(body) {
		return CategoryNonRetryableClientError, false
	}
	categorizer, ok := rules.(RuleCategoryMatcher)
	if !ok {
		return CategoryNonRetryableClientError, true
	}
	categories := categorizer.MatchedCategories(body)
	if len(categories) == 0 {
		return CategoryNonRetryableClientError, true
	}
	for _, ruleCategory := range categories {
		if CategoryForRuleCategory(ruleCategory) != CategoryProviderUnsupportedInput {
			return CategoryNonRetryableClientError, true
		}
	}
	return CategoryProviderUnsupportedInput, true
}

func hasStorageCapacityMarker(body string) bool {
	lower := strings.ToLower(body)
	if lower == "" {
		return false
	}
	for _, marker := range RetryableStatusMarker {
		if !strings.Contains(lower, marker) {
			return false
		}
	}
	return true
}

// isTransportError 报告错误是否来自传输层（拨号包的可判别分类）。
func isTransportError(err error) bool {
	for _, target := range []error{
		dial.ErrConnect,
		dial.ErrConnectTimeout,
		dial.ErrHeadersTimeout,
		dial.ErrBodyIdleTimeout,
		dial.ErrUpstreamClosed,
		dial.ErrUnsupportedUpstreamTransport,
		dial.ErrRequestBuild,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}
