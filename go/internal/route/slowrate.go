package route

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pubstatus"
	"github.com/redis/go-redis/v9"
)

// 本文件是低速降级在**选路侧**的两个只读面：渠道惩罚（penalty）与「本会话是否在冷却中」。
//
// 写侧在 B2（`internal/slowrate` 的 Recorder），基线产出在 B3（`internal/jobs`）；本文件只读，
// 不写任何键，故不改变那两处的地盘。
//
// 为什么键形制是**照抄**而不是 import：`slowrate` 依赖 `session`（写冷却键），`session` 依赖
// `guard`，`guard` 依赖 `route` —— 本包反向 import `slowrate`（或 `session`）立即成环。
// 于是同一段键形制必然在仓内写两遍，**唯一的防线是测试**：
// `slowrate_keys_mirror_test.go`（external test package）逐字节比对两侧的键，
// 任一侧改了而另一侧没跟上都会红。仓内 affinity 键亦有同类镜像，见 `affinity.go:22` 的说明。

// 低速键的形制：`cch:slow:{<providerID>:<modelKey>}:<suffix>`
// （镜像 `internal/slowrate/recorder.go:314-327` 的 scopeTag/samplesKey/stateKey/baselineKey）。
//
// 花括号是 Redis Cluster 的 hash tag：同一组合的多个键落同一槽，pipeline 才能压成一次往返。
const (
	slowRateKeyPrefix         = "cch:slow:"
	slowRateSamplesSuffix     = ":samples"
	slowRateStateSuffix       = ":state"
	slowRateBaselineSuffix    = ":baseline"
	slowRateCleanStreakSuffix = ":streak"
	// slowRateProbeKeyPrefix 是探针租约键的前缀（形制见 probe_lease.go）。
	slowRateProbeKeyPrefix = "cch:slowprobe:"

	// 状态 Hash 的字段名：与写侧（internal/slowrate）逐字节一致。本包因 import 环不能引用
	// 那边的常量，两侧各写一遍字面量，由外部测试包的镜像钉子比对（slowrate_keys_mirror_test.go）。
	//
	// 后四项（窗长/阈值/步长/上限）是写侧随状态一起落的**生效参数**，在本包只作**回退**：
	// 实时值优先取渠道行（见 slowRateEffectiveParams），故配置改动即时生效；候选只带部分字段
	// （合成视图）时行上没有参数，才回退到这里。出厂默认与归一化判据由
	// slowrate_params_mirror_test.go 与写侧逐值比对。
	SlowRateStateFieldPenalty       = "penalty"
	SlowRateStateFieldWindowMinutes = "windowMinutes"
	SlowRateStateFieldTriggerCount  = "triggerCount"
	SlowRateStateFieldPenaltyStep   = "penaltyStep"
	SlowRateStateFieldPenaltyMax    = "penaltyMax"
	// SlowRateStateFieldQuarantine 是「本组合由**低速隔离**机制标慢过」的标记（值 "1"）。
	//
	// 它只由新代码的慢路径写下：存量 state Hash（旧版本写的、含 penalty 的那些）没有这个字段，
	// 故历史惩罚数据天然不被当作隔离——这正是设计要求的「可区分来源的标记」。
	SlowRateStateFieldQuarantine = "quarantine"

	slowRateCooldownKeyPattern = "session-binding:v1:{%s}:provider:%s:cooldown"
)

// 基线来源取值：与写侧 internal/jobs 的 BaselineSource 逐字一致（本包因 import 环不能引用
// 那边的常量，两侧各写字面量，由 mirror 钉子比对）。
//
// 只有前两者算「可用基线」：primary 是主窗 W1 达标（A0），extended 是回退扩展窗（A2）。
// extended_stale 是 A4（刚从故障/下线恢复，基线取自陈旧窗口）——设计稿明定它只做会话级降级、
// 不做渠道级惩罚，故不在可用之列。
const (
	slowRateSourcePrimary       = "primary"
	slowRateSourceExtended      = "extended"
	slowRateSourceExtendedStale = "extended_stale"
)

// SlowRateModelKey 归一请求模型为「渠道 x 模型」组合键里的模型分量。
//
// 逐字复用 `pubstatus.ResolveSuccessRateModelKey`（写侧 B2 的 dataplane 旁路与基线任务 B3
// 用的是同一个函数）：三处若各自拼一遍，同一模型的不同别名就会各算一套样本与基线，
// 而界面上看不出「基线为何是空的」。
func SlowRateModelKey(requestModel string) string {
	model := requestModel
	return pubstatus.ResolveSuccessRateModelKey(&model, nil)
}

// SlowRateStateKey 是该组合的状态键（Hash，含 slowCount/penalty/enteredAt）。
func SlowRateStateKey(providerID int64, modelKey string) string {
	return slowRateKeyPrefix + slowRateScopeTag(providerID, modelKey) + slowRateStateSuffix
}

// SlowRateBaselineKey 是该组合的历史基线键（String JSON，B3 产出）。
func SlowRateBaselineKey(providerID int64, modelKey string) string {
	return slowRateKeyPrefix + slowRateScopeTag(providerID, modelKey) + slowRateBaselineSuffix
}

// SlowRateCleanStreakKey 是该组合的「连续干净样本」计数键（STRING，INCR 累加）。
//
// 隔离的准入阶梯直接读它：任何一条慢事实（实测慢样本或提交前判废）都会删掉这个键（写侧
// 既有行为），于是「任何慢样本立即回到 0%」是既有语义的自然结果，读侧无需额外判定。
func SlowRateCleanStreakKey(providerID int64, modelKey string) string {
	return slowRateKeyPrefix + slowRateScopeTag(providerID, modelKey) + slowRateCleanStreakSuffix
}

// SlowRateSamplesKey 是该组合的慢样本滑窗键（ZSET，成员为请求 id，分数为写入毫秒）。
//
// 它是**选路惩罚的唯一真源**：惩罚由窗内成员数当场派生，而不是读状态里的快照
// （快照只在写侧推进时刷新，渠道恢复后不再刷新，见 deriveSlowRatePenalty）。
func SlowRateSamplesKey(providerID int64, modelKey string) string {
	return slowRateKeyPrefix + slowRateScopeTag(providerID, modelKey) + slowRateSamplesSuffix
}

func slowRateScopeTag(providerID int64, modelKey string) string {
	return "{" + strconv.FormatInt(providerID, 10) + ":" + modelKey + "}"
}

// SlowRateCooldownKey 是「会话 x 供应商」冷却键，镜像 `session.ProviderCooldownKey`
// （`internal/session/keys.go:52`）。
//
// 必须与写侧**逐字节相同**：写侧在 `internal/slowrate` 里直接调 `session.ProviderCooldownKey`，
// 本侧拼错一个字符就静默失效（表现是「冷却写了但永远不生效」，没有任何报错）。测试钉住它。
func SlowRateCooldownKey(sessionID string, keyID, providerID int64) string {
	// sha256 的输入顺序与编码镜像 `session/keys.go:17-20` 的 bindingHashTag：
	// keyID 十进制 + "\x00" + sessionID，取十六进制全量（不是截断）。
	sum := sha256.Sum256([]byte(strconv.FormatInt(keyID, 10) + "\x00" + sessionID))
	tag := hex.EncodeToString(sum[:])
	return "session-binding:v1:{" + tag + "}:provider:" + strconv.FormatInt(providerID, 10) + ":cooldown"
}

// SlowRateReader 是低速降级的选路侧只读面。
//
// 与 `HealthReader` 同构（同为「Redis 读侧 + fail-open」），装配点见 Options.SlowRate。
type SlowRateReader struct {
	redis  redis.UniversalClient
	logger *logx.Logger
	// now 可注入时钟：活窗计数要拿「当前时刻」当区间上界，测试必须能拨钟。
	now func() time.Time
}

// SlowRateOptions 是 SlowRateReader 的构造参数（同 HealthOptions 的形制）。
type SlowRateOptions struct {
	// Redis 为 nil 时返回 nil 读取器，调用方据此整段跳过（等同未装配）。
	Redis redis.UniversalClient
	// Logger 可空：只影响读失败时的那条 warn。
	Logger *logx.Logger
	// Now 可注入时钟。
	Now func() time.Time
}

// NewSlowRateReader 构造读取器；Redis 为 nil 时返回 nil，调用方据此整段跳过（等同未装配）。
func NewSlowRateReader(opts SlowRateOptions) *SlowRateReader {
	if opts.Redis == nil {
		return nil
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &SlowRateReader{redis: opts.Redis, logger: opts.Logger, now: now}
}

// Assess 批量读候选渠道的本地低速判定（渠道级惩罚 + 隔离态）。
//
// 返回「providerID -> 判定」，只含**惩罚为正或处于隔离**且**基线可用**的渠道：基线键缺失、
// 读失败、坏 JSON、extended_stale（A4）一律不收录（见 slowRateBaselineUsable）；状态读不到
// 同样不收录——调用方按「无判定」继续选路（fail-open）。
//
// 为什么 fail-open 而不是 fail-closed：低速是**软降权**，不是硬故障。Redis 抖动时把候选
// 整批降权（或反过来全部排除）会让一次故障变成选路行为突变，而低速机制本身并不承担
// 「保证不选慢渠道」的职责。
//
// 零开销：`SlowRateMonitorEnabled` 为假的渠道不进 Redis——默认全关时本方法在开头的
// 长度判断处直接返回，选路热路径上一个往返都不产生。
//
// 两段往返，且**与候选数无关**：第一段读状态与基线（每候选两条命令），第二段只对「有过慢历史」
// 的候选发区间计数（ZCount）。分两段是因为区间下界依赖窗长，而窗长要等第一段之后才知道用哪个
// （实时值取自渠道行，回退值取自状态）——构造命令时参数还没定。不用 Lua 合并：多个候选分属
// 不同 hash tag（不同槽），跨槽多键 Lua 不适用，硬合并只会退化成「每候选一次往返」。
//
// 为何是区间计数而不是取回全量成员：本方法**每次选路**都走，而成员数的上界是「一个 TTL
// （2 倍窗长）内的慢样本数」，不是常数；ZCount 只回一个整数，载荷 O(1)。
func (r *SlowRateReader) Assess(
	ctx context.Context,
	candidates []Provider,
	requestModel string,
) map[int64]SlowRateAssessment {
	out := make(map[int64]SlowRateAssessment, len(candidates))
	if r == nil || r.redis == nil || len(candidates) == 0 {
		return out
	}
	modelKey := SlowRateModelKey(requestModel)
	if modelKey == "" {
		return out
	}
	enabled := make([]Provider, 0, len(candidates))
	for _, provider := range candidates {
		if provider.SlowRateMonitorEnabled {
			enabled = append(enabled, provider)
		}
	}
	if len(enabled) == 0 {
		return out
	}

	states := make([]*redis.SliceCmd, len(enabled))
	baselines := make([]*redis.StringCmd, len(enabled))
	// Pipelined 而非 Pipeline+Exec：两者都是单次往返，但闭包形式让「哪些命令属于这一批」
	// 在类型上不可分割，也让测试替身只需实现一个方法。
	_, err := r.redis.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for index, provider := range enabled {
			states[index] = pipe.HMGet(ctx, SlowRateStateKey(provider.ID, modelKey),
				SlowRateStateFieldPenalty,
				SlowRateStateFieldWindowMinutes,
				SlowRateStateFieldTriggerCount,
				SlowRateStateFieldPenaltyStep,
				SlowRateStateFieldPenaltyMax,
				SlowRateStateFieldQuarantine,
			)
			baselines[index] = pipe.Get(ctx, SlowRateBaselineKey(provider.ID, modelKey))
		}
		return nil
	})
	// 返回的 err 是批内第一个失败命令的错误（含 redis.Nil）——Nil 是「键不存在」的正常情形，
	// 不该记为故障。真正的连接/命令错误在这里记一条，但**不中止**：下面逐命令判定，
	// 失败的各自跳过，整体仍 fail-open。
	if err != nil && !errors.Is(err, redis.Nil) {
		r.warn("route.slow_rate_penalty_read_failed", modelKey, err)
	}

	decoded := make([]slowRateState, len(enabled))
	resolved := make([]slowRatePenaltyParams, len(enabled))
	derivable := make([]bool, len(enabled))
	cleanStreaks := make([]int, len(enabled))
	leaseBusy := make([]bool, len(enabled))
	needsCount := make([]int, 0, len(enabled))
	for index := range enabled {
		decoded[index] = decodeSlowRateState(states[index])
		// 闸门钉在「这家有过慢历史」：状态键只由写侧的慢路径创建（见 slowrate.Record 的
		// statePipe），没有它就没有滑窗可数，故未慢过的候选一个 ZCount 都不发。
		if !decoded[index].exists {
			continue
		}
		params, ok := slowRateEffectiveParams(enabled[index], decoded[index])
		if !ok {
			continue
		}
		resolved[index] = params
		derivable[index] = true
		needsCount = append(needsCount, index)
	}

	// 第二段：只对参数齐备的候选发区间计数（参数缺失的走快照回退，不需要计数）。
	liveCounts := make([]int, len(enabled))
	if len(needsCount) > 0 {
		nowMS := r.now().UnixMilli()
		counts := make([]*redis.IntCmd, len(needsCount))
		streaks := make([]*redis.StringCmd, len(needsCount))
		leases := make([]*redis.IntCmd, len(needsCount))
		_, err := r.redis.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for offset, index := range needsCount {
				// 下界取闭区间，与「窗内」的既有定义（score >= now-窗长）逐字一致。
				// 窗长单位是**分钟**（见 slowrate.Params.WindowMinutes）。
				lower := nowMS - int64(resolved[index].windowMinutes)*60*1000
				counts[offset] = pipe.ZCount(
					ctx,
					SlowRateSamplesKey(enabled[index].ID, modelKey),
					strconv.FormatInt(lower, 10),
					"+inf",
				)
				// 连续干净计数与区间计数同批取：它是隔离准入阶梯的唯一输入，
				// 而本批只对「有过慢历史」的候选发命令（通常是 0~1 家），不构成热路径负担。
				streaks[offset] = pipe.Get(ctx, SlowRateCleanStreakKey(enabled[index].ID, modelKey))
				// 探针租约存在性：它是「这次能不能发探针」的**只读**前置闸门。
				// 先读再写的意义在于控写量：无这道闸门就退化成每请求一次 SET NX，
				// 有它之后写入只发生在「读到租约为空」的时刻（每租约期至多一次）。
				leases[offset] = pipe.Exists(ctx, SlowProbeLeaseKey(enabled[index].ID, modelKey))
			}
			return nil
		})
		if err != nil && !errors.Is(err, redis.Nil) {
			r.warn("route.slow_rate_penalty_read_failed", modelKey, err)
		}
		for offset, index := range needsCount {
			// 读失败与「窗内无慢样本」同判（计 0 ⇒ 无惩罚，fail-open）。
			if value, err := counts[offset].Result(); err == nil {
				liveCounts[index] = int(value)
			}
			// 计数键缺失（未慢过之后还没来得及产出干净样本、或已过 TTL）与「0 个干净样本」同判。
			if value, err := streaks[offset].Result(); err == nil {
				if parsed, convErr := strconv.Atoi(value); convErr == nil {
					cleanStreaks[index] = parsed
				}
			}
			// 读不到租约键与「租约空闲」同判（fail-open：最坏是多发一次探针）。
			if value, err := leases[offset].Result(); err == nil {
				leaseBusy[index] = value > 0
			}
		}
	}

	for index := range enabled {
		state := decoded[index]
		if !state.exists {
			continue
		}
		// 参数齐备即由活窗计数当场派生；只有「行与状态都没参数」的旧状态才回退到快照值。
		penalty := state.penalty
		derived := derivable[index]
		if derived {
			penalty = deriveSlowRatePenalty(liveCounts[index], resolved[index])
		}
		if penalty <= 0 && !derived {
			continue
		}
		// 只有**有效**基线才支撑渠道级惩罚：设计稿 §3 对 A3（无基线）明定「不生成 penalty」、
		// 「选路侧该渠道无 penalty」，对 A4（extended_stale）明定不做渠道级惩罚。
		if !slowRateBaselineUsable(baselines[index]) {
			continue
		}
		assessment := SlowRateAssessment{Penalty: penalty}
		// 隔离只对**新机制标过**的组合生效，且要求惩罚来自**活窗派生**：
		//   - 存量 state 没有 quarantine 字段（旧代码写的）⇒ 保留原来的「降优先级」语义，不被隔离；
		//   - 参数缺失而回退快照惩罚（旧数据）同理不入隔离——快照是历史判定，不该升级成真排除。
		if derived && state.quarantined && penalty > 0 {
			assessment.Quarantine = &SlowRateQuarantine{
				AdmissionPermille: quarantinePermilleForStreak(cleanStreaks[index]),
				CleanStreak:       cleanStreaks[index],
				ProbeLeaseFree:    !leaseBusy[index],
			}
		}
		if assessment.Penalty <= 0 && assessment.Quarantine == nil {
			continue
		}
		out[enabled[index].ID] = assessment
	}
	return out
}

// SlowRateAssessment 是选路侧对某候选的一次低速判定结果。
//
// 惩罚与隔离一起返回而不是分两次读：两者的输入（state Hash + 滑窗计数）本来就相同，
// 分两次会让选路热路径多出一整轮往返，还会让「惩罚为 0 但处于隔离」这种组合在两侧之间
// 出现不一致的中间态。
//
// Quarantine 为 nil 表示**不入隔离**（未达阈值、无有效基线、或该组合不在新机制覆盖范围内）。
type SlowRateAssessment struct {
	// Penalty 是渠道级降权量（0 表示无降权）。
	Penalty int
	// Quarantine 非 nil 表示该组合被隔离，值为它的准入档位。
	Quarantine *SlowRateQuarantine
}

// Penalties 是 Assess 的**兼容投影**：只取惩罚为正的组合（既有调用方与接口签名不变）。
//
// 为什么还留着它：管理面的健康投影只需要降权量，让它跟着换签名会把隔离这一新概念无谓地
// 扩散到管理面；隔离的呈现属另一项（报告里记为待接线项）。
func (r *SlowRateReader) Penalties(
	ctx context.Context,
	candidates []Provider,
	requestModel string,
) map[int64]int {
	assessment := r.Assess(ctx, candidates, requestModel)
	out := make(map[int64]int, len(assessment))
	for providerID, item := range assessment {
		if item.Penalty > 0 {
			out[providerID] = item.Penalty
		}
	}
	return out
}

// slowRatePenaltyParams 是派生惩罚所需的四个生效参数（写侧随状态一起落 Hash）。
type slowRatePenaltyParams struct {
	// windowMinutes 是判定滑窗的**分钟**数（与写侧 state 字段同单位）。
	windowMinutes int
	triggerCount  int
	penaltyStep   int
	penaltyMax    int
}

// slowRatePenaltyDefaults 是四个参数的出厂值，**镜像**写侧 `slowrate.DefaultParams()`。
//
// 为什么照抄而不 import：`slowrate` → `session` → `guard` → `route` 成环（见文件头），本包取不到
// 那边的常量。与键形制、冷却标记同一手法、同一道防线：`slowrate_params_mirror_test.go` 从写侧
// 源码里抽出这四个出厂值，与下面的函数逐值比对——只改一侧必红。
func slowRatePenaltyDefaults() slowRatePenaltyParams {
	return slowRatePenaltyParams{
		windowMinutes: 30,
		triggerCount:  3,
		penaltyStep:   10,
		penaltyMax:    30,
	}
}

// normalize 把零值与越界值收敛为出厂默认，判据与写侧 `slowrate.Params.normalize` 的这四个字段
// 逐条同判（四者都是「≤ 0 即取默认」）。读侧必须做同一件事：渠道列可空，NULL 即取出厂值。
func (p slowRatePenaltyParams) normalize() slowRatePenaltyParams {
	def := slowRatePenaltyDefaults()
	if p.windowMinutes <= 0 {
		p.windowMinutes = def.windowMinutes
	}
	if p.triggerCount <= 0 {
		p.triggerCount = def.triggerCount
	}
	if p.penaltyStep <= 0 {
		p.penaltyStep = def.penaltyStep
	}
	if p.penaltyMax <= 0 {
		p.penaltyMax = def.penaltyMax
	}
	return p
}

// slowRatePenaltyParamsFromProvider 取渠道行上的四个实时参数（NULL 记 0，交给 normalize 收敛）。
func slowRatePenaltyParamsFromProvider(provider Provider) slowRatePenaltyParams {
	return slowRatePenaltyParams{
		windowMinutes: slowRateIntPtr(provider.SlowRateWindowMinutes),
		triggerCount:  slowRateIntPtr(provider.SlowRateTriggerCount),
		penaltyStep:   slowRateIntPtr(provider.SlowRatePenaltyStep),
		penaltyMax:    slowRateIntPtr(provider.SlowRatePenaltyMax),
	}
}

// anySet 报告渠道行上是否带了任一参数，即「这是一个有参数列的候选」。
//
// 它区分的是两种候选：库存投影（参数列可空，至少能带出一列）与**合成视图**（管理面的健康
// 投影只填 id 与开关）。合成视图上四个参数全是 nil，此时只能回退状态里记录的生效值。
func (p slowRatePenaltyParams) anySet() bool {
	return p.windowMinutes != 0 || p.triggerCount != 0 || p.penaltyStep != 0 || p.penaltyMax != 0
}

// slowRateIntPtr 解引用可空整数列；nil（NULL）记 0，由 normalize 收敛为出厂值。
func slowRateIntPtr(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

// slowRateEffectiveParams 给出本次判定该用的四个生效参数；第二个返回值为假表示「无从派生」，
// 调用方据此回退到状态里的快照惩罚。
//
// 优先级：渠道行的实时值 > 状态里记录的生效值 > 出厂默认。
//
// 为什么以渠道行为先：渠道行是**配置真源**，写侧判定用的是同一份快照（providers 域失效广播
// 后即刻换新）。读侧若改用状态里的值，配置改动就要等下一次慢样本才被看见——正是「时间窗口
// 改完不生效」的成因（2026-09-22 修）。状态里的值只在候选没有参数列时才是唯一来源。
func slowRateEffectiveParams(provider Provider, state slowRateState) (slowRatePenaltyParams, bool) {
	live := slowRatePenaltyParamsFromProvider(provider)
	if live.anySet() {
		return live.normalize(), true
	}
	if state.hasParams {
		return state.params, true
	}
	return slowRatePenaltyParams{}, false
}

// slowRateState 是读侧对一条状态 Hash 的解析结果。
type slowRateState struct {
	// exists 表示状态键存在，即该组合**真的慢过**（状态键只由写侧的慢路径创建）。
	//
	// 它是「要不要为这家发一次区间计数」的闸门：键不存在就没有滑窗可数，
	// 未慢过的候选一个 ZCount 都不发。
	exists bool
	// penalty 是写侧留下的快照值，**仅在参数缺失**（旧版本写下的状态）时回退使用。
	penalty int
	// quarantined 是「本组合由低速隔离机制标慢过」的标记（state Hash 的 quarantine 字段）。
	//
	// 存量状态没有这个字段（旧代码写的），故历史惩罚数据不会被当作隔离。
	quarantined bool
	// params 齐备时 hasParams 为真，惩罚改由滑窗计数当场派生。
	params    slowRatePenaltyParams
	hasParams bool
}

// decodeSlowRateState 解析 HMGet 的五个字段；任一环节不符预期一律返回零值。
//
// 返回值零值（exists 为假）的含义是「状态键不存在」⇒ 调用方得到惩罚 0（fail-open，与读不到键同判）。
//
// exists 与「字段是否有值」是两件事：HMGET 对不存在的键返回全 nil 且**不带错误**，故只能按
// 「有没有任一字段非 nil」判定键是否存在。
func decodeSlowRateState(cmd *redis.SliceCmd) slowRateState {
	raw, err := cmd.Result()
	if err != nil || len(raw) < 6 {
		return slowRateState{}
	}
	exists := false
	for _, field := range raw {
		if field != nil {
			exists = true
			break
		}
	}
	params := slowRatePenaltyParams{
		windowMinutes: slowRateInt(raw[1]),
		triggerCount:  slowRateInt(raw[2]),
		penaltyStep:   slowRateInt(raw[3]),
		penaltyMax:    slowRateInt(raw[4]),
	}
	return slowRateState{
		exists:      exists,
		penalty:     slowRateInt(raw[0]),
		quarantined: slowRateInt(raw[5]) == 1,
		params:      params,
		// 四项都要为正才派生：写侧 normalize 已保证生效参数非零，缺任一即为旧数据。
		hasParams: params.windowMinutes > 0 && params.triggerCount > 0 &&
			params.penaltyStep > 0 && params.penaltyMax > 0,
	}
}

// slowRateInt 把 HMGet 的元素折成 int；nil（字段不存在）与非数字一律 0。
func slowRateInt(value any) int {
	text, ok := value.(string)
	if !ok {
		return 0
	}
	number, err := strconv.Atoi(text)
	if err != nil {
		return 0
	}
	return number
}

// deriveSlowRatePenalty 由滑窗内的慢样本数派生惩罚：floor(count/阈值)*步长，封顶上限。
//
// 为什么必须当场派生而不能读状态里的快照：快照只在写侧推进时刷新，而渠道恢复后不再产生慢
// 样本、写侧也就不再触达 Redis——快照会一直停在最后一次推进的值，直到状态键 TTL 到期
// （2 倍窗长）。实测表现是「低速降权 +10 出现后一直不消失」。设计稿「恢复」一节要求的正是
// 「惩罚值随样本过期连续衰减」，滑窗计数才是那个真值。
// DeriveSlowRatePenalty 由「滑窗内慢样本数」与四个生效参数派生降权量。
//
// 为什么这个纯函数必须唯一：本公式在**两侧各算一遍**——写侧算完落 state Hash（供管理与
// 回退读），读侧在选路时按活窗计数当场重算（这是 b240609 的修法：惩罚不能只涨不落）。
// 两处若分叉，**界面与选路会看到不同的降权量**，而且静默：错的那侧不报错、用例也照绿。
//
// 本包（route）是唯一可放的公共处：slowrate 可以 import route，反之成环
// （slowrate → session → guard → route）。故写侧也调本函数，而不再自己算一遍。
//
// 形态：先判阈值门（不足触发数即 0），再整数分档乘步长，最后封顶。
// 三处都必须一致：少一个阈值门会让「1 条慢样本」也算降权；少封顶会让慢样本密集时无上限增长。
func DeriveSlowRatePenalty(liveCount, triggerCount, penaltyStep, penaltyMax int) int {
	if triggerCount <= 0 || liveCount < triggerCount {
		return 0
	}
	penalty := (liveCount / triggerCount) * penaltyStep
	if penaltyMax > 0 && penalty > penaltyMax {
		return penaltyMax
	}
	return penalty
}

// deriveSlowRatePenalty 是读侧入口：参数已由 slowRateEffectiveParams 归一（两侧同判），
// 这里只做派生。
func deriveSlowRatePenalty(liveCount int, params slowRatePenaltyParams) int {
	return DeriveSlowRatePenalty(liveCount, params.triggerCount, params.penaltyStep, params.penaltyMax)
}

// CooldownKind 是「本会话对该渠道正在冷却中」的成因。
//
// 为什么必须分种类：同一个冷却键有**四个写入者**，语义不同——
//   - 绑定写入侧（`session.Binder.Clear` 的 cooldown 参数，由供应商侧失败触发，见
//     `terminal/settle.go` 的 `sessionBindingFailure`）写的是下一代的 generation（正整数字符串），
//     这是**故障回避**：刚失败的家本会话先绕开它；
//   - 绑定写入侧的断流分支（`session.sessionBindingWriteback.CooldownOnUpstreamStreamCut`）
//     写固定标记 `stream_cut`，这是**偶发收尾瑕疵的回避**（唯一一条可 fail-open 的冷却）；
//   - 绑定写入侧的未分类预提交分支（`CooldownOnAmbiguousPrecommit`）写固定标记
//     `ambiguous_precommit`，只允许无替代时领取一次有限的恢复探针；
//   - 低速写入侧（`slowrate.Recorder.writeCooldown`）写的是固定标记 `slow`，这是**低速降权**。
//
// 三者的开关也不同：低速那条受「渠道是否开启低速监控」约束（关掉监控就该立即停止该渠道的低速
// 降级），而故障回避与「渠道慢不慢」无关，**不能**被那个开关吞掉——本仓踩过的正是这一条
// （见 InCooldown 的说明）。
type CooldownKind string

const (
	// CooldownProviderError 是供应商侧失败后的会话冷却（绑定写入侧所写）。
	//
	// 命名与 `terminal.AffinityTombstoneProviderError` 同源：同一件事（上游 5xx/超时）在终态侧叫
	// provider error，在选路侧不该换个说法。
	CooldownProviderError CooldownKind = "provider_error"
	// CooldownSlowRate 是低速降权写下的会话冷却（低速写入侧所写）。
	CooldownSlowRate CooldownKind = "slow_rate"
	// CooldownUpstreamStreamCut 是「上游在正文中途失败」（断流或正文中途错误帧）后的会话冷却
	// （绑定写入侧的 CooldownOnUpstreamStreamCut 所写，值与故障冷却不同）。
	//
	// 为何单列：它与故障冷却共用同一个键与 TTL，但成因是上游偶发的收尾瑕疵而非持续故障；
	// 只有它在健康候选为空时允许 fail-open（见 softSignalRejection）。
	CooldownUpstreamStreamCut CooldownKind = "upstream_stream_cut"
	// CooldownAmbiguousPrecommit 是提交前未分类通用 error 帧的会话冷却。
	// 不加入 softSignalRejection：只在无健康候选且无其他软回退时通过一次
	// 原子 Redis SETNX 探针恢复，不是整段 fail-open。
	CooldownAmbiguousPrecommit CooldownKind = "ambiguous_precommit"
)

// SlowRateCooldownMarker 是低速写入侧写进冷却键的固定值，镜像
// `internal/slowrate/recorder.go` 的 `writeCooldown`（那里是字面量 "slow"）。
//
// 为什么本包必须知道它：读侧只能按**值**把两个写入者分开（见 slowRateCooldownKind），而本包
// 不能 import slowrate（slowrate → session → guard → route，成环，见文件头）。故两侧各写一遍，
// 由 `slowrate_keys_mirror_test.go` 的源码结构性钉子比对——与键形制同一手法、同一道防线。
const SlowRateCooldownMarker = "slow"

// UpstreamStreamCutCooldownMarker 是断流写入侧（`session.sessionBindingWriteback.
// CooldownOnUpstreamStreamCut`）写进冷却键的固定值，镜像 `session.UpstreamStreamCutCooldownMarker`。
//
// 与 SlowRateCooldownMarker 同理由：读侧只能按值分流，而本包不能 import `session`（同一条环）。
// 由 `slowrate_keys_mirror_test.go` 的 TestUpstreamStreamCutMarkerMirrorsWriteSide 逐字钉住。
const UpstreamStreamCutCooldownMarker = "stream_cut"

// AmbiguousPrecommitCooldownMarker 镜像 session.AmbiguousPrecommitCooldownMarker。
const AmbiguousPrecommitCooldownMarker = "ambiguous_precommit"

const ambiguousPrecommitProbeTTL = 2 * time.Second

const claimAmbiguousPrecommitProbeLua = `
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
if redis.call('SET', KEYS[2], '1', 'NX', 'PX', ARGV[2]) then return 1 end
return 0
`

// AmbiguousPrecommitProbeKey 是恢复探针的独立租约键；与冷却键分开，TTL 固定为 2 秒。
func AmbiguousPrecommitProbeKey(sessionID string, keyID, providerID int64) string {
	return SlowRateCooldownKey(sessionID, keyID, providerID) + ":probe"
}

// ClaimAmbiguousPrecommitProbe 原子领取一次恢复探针租约；失败或 Redis 故障时 fail-closed。
func (r *SlowRateReader) ClaimAmbiguousPrecommitProbe(ctx context.Context, sessionID string, keyID, providerID int64) bool {
	if r == nil || r.redis == nil || sessionID == "" || keyID == 0 || providerID <= 0 {
		return false
	}
	claimed, err := r.redis.Eval(ctx, claimAmbiguousPrecommitProbeLua, []string{
		SlowRateCooldownKey(sessionID, keyID, providerID),
		AmbiguousPrecommitProbeKey(sessionID, keyID, providerID),
	}, AmbiguousPrecommitCooldownMarker, ambiguousPrecommitProbeTTL.Milliseconds()).Int64()
	if err != nil {
		r.warn("route.ambiguous_precommit_probe_failed", "", err)
		return false
	}
	return claimed == 1
}

// checkpointOriginProbeKeyPrefix 是「压缩检查点原签发方暂时被排除」恢复探针的租约键前缀。
//
// 按**供应商**一张而非按会话：熔断/冷却的暂时性排除是全局状态，限频按家生效，
// 不随会话数放大探针流量。
const checkpointOriginProbeKeyPrefix = "cch:ckptprobe:"

// checkpointOriginProbeTTL 是一次探针租约的有效期：同一家 10 秒内至多被探一次。
const checkpointOriginProbeTTL = 10 * time.Second

// CheckpointOriginProbeKey 是检查点原签发方恢复探针的租约键。
func CheckpointOriginProbeKey(providerID int64) string {
	return checkpointOriginProbeKeyPrefix + strconv.FormatInt(providerID, 10)
}

// ClaimCheckpointOriginProbe 原子领取一次检查点原签发方的恢复探针租约（SET NX PX）。
//
// 失败或 Redis 故障时 fail-closed：宁可继续 503，也不无限制地撞一个已知暂时不可用的渠道。
func (r *SlowRateReader) ClaimCheckpointOriginProbe(ctx context.Context, providerID int64) bool {
	if r == nil || r.redis == nil || providerID <= 0 {
		return false
	}
	claimed, err := r.redis.SetNX(ctx, CheckpointOriginProbeKey(providerID), "1", checkpointOriginProbeTTL).Result()
	if err != nil {
		r.warn("route.checkpoint_origin_probe_failed", "", err)
		return false
	}
	return claimed
}

// CooldownRemaining 返回本会话对某供应商冷却键的剩余时长；无键、已过期或不可读时返回 0。
//
// 只用于把 503 的 Retry-After 对齐到真实窗口：读不到时调用方回退到固定值。
func (r *SlowRateReader) CooldownRemaining(ctx context.Context, sessionID string, keyID, providerID int64) time.Duration {
	if r == nil || r.redis == nil || sessionID == "" || keyID == 0 || providerID <= 0 {
		return 0
	}
	ttl, err := r.redis.PTTL(ctx, SlowRateCooldownKey(sessionID, keyID, providerID)).Result()
	if err != nil || ttl <= 0 {
		return 0
	}
	return ttl
}

// InCooldown 批量判定候选里哪些「对本会话正在冷却期内」，并给出成因。
//
// 语义边界：
//   - 只在本次请求带会话身份时生效（无 sessionID / keyID 即无冷却概念，返回空集）；
//   - **按值分流**（见 slowRateCooldownKind）：低速冷却只对已开启监控的渠道生效（「关掉监控」
//     应当立即停止该渠道的低速降级）；**故障冷却对所有渠道生效**——它的写入者（绑定写入侧）
//     本来就不看低速开关，读侧若也按那个开关过滤，写下去的冷却就永不生效：绑定已清、同一会话
//     可立刻重选刚失败的那一家（2026-09-22 修掉的正是这条）。
//   - 读失败 fail-open：判不出冷却即不排除任何人。
//
// 一次往返：全部候选压进同一个 pipeline。
//
// 代价据实记：改前只对「已开启监控」的候选发 GET（生产上通常仅一两家），改后对所有候选各发一次
// GET。仍是同一个 pipeline（一次往返），载荷随候选数增长；这是「故障冷却必须对所有渠道可读」
// 换来的，不是可以省的往返。
func (r *SlowRateReader) InCooldown(
	ctx context.Context,
	sessionID string,
	keyID int64,
	candidates []Provider,
) map[int64]CooldownKind {
	out := make(map[int64]CooldownKind, len(candidates))
	if r == nil || r.redis == nil || sessionID == "" || keyID == 0 || len(candidates) == 0 {
		return out
	}

	cmds := make([]*redis.StringCmd, len(candidates))
	_, err := r.redis.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for index, provider := range candidates {
			cmds[index] = pipe.Get(ctx, SlowRateCooldownKey(sessionID, keyID, provider.ID))
		}
		return nil
	})
	if err != nil && !errors.Is(err, redis.Nil) {
		r.warn("route.slow_rate_cooldown_read_failed", "", err)
	}
	for index, provider := range candidates {
		// redis.Nil 表示未命中（不是故障），其余错误同样不排除（fail-open）。
		value, err := cmds[index].Result()
		if err != nil {
			continue
		}
		if kind, ok := slowRateCooldownKind(value, provider.SlowRateMonitorEnabled); ok {
			out[provider.ID] = kind
		}
	}
	return out
}

// slowRateCooldownKind 把冷却键的值折算成成因；第二个返回值为假表示「本次不算冷却」。
//
// 判据只有值本身，因为三个写入者的值空间不相交：低速写固定标记 `slow`，断流写固定标记
// `stream_cut`，绑定故障写本次代际（`lua/clear-session-binding.lua` 对 ARGV[3] 有
// `is_positive_integer` 校验，写不出标记值）。
//
// 非标记值一律算故障冷却，而不是「不认识就放过」：键形制含会话与 key，能写进这个键的只有上述
// 三个写入者；真出现第四种值时按故障回避处理更保守，且该键自带 60 秒 TTL，不会长期挂住。
func slowRateCooldownKind(value string, monitorEnabled bool) (CooldownKind, bool) {
	switch value {
	case SlowRateCooldownMarker:
		// 低速写入侧所写：受低速监控开关约束——关掉监控即立即停止该渠道的低速降级。
		if !monitorEnabled {
			return "", false
		}
		return CooldownSlowRate, true
	case UpstreamStreamCutCooldownMarker:
		// 断流写入侧所写：与低速监控开关无关（写入者本来就不看它），无替代候选时可放行。
		return CooldownUpstreamStreamCut, true
	case AmbiguousPrecommitCooldownMarker:
		return CooldownAmbiguousPrecommit, true
	}
	return CooldownProviderError, true
}

// slowRateBaselineSource 取基线 JSON 的 source 字段；键缺失、读失败、非 JSON 一律返回空串。
//
// 空串不是任何一种有效来源（见 slowRateBaselineUsable），调用方据此跳过惩罚：三种情形都意味着
// 「这条基线读不出来」，而读不出来的基线不支撑任何判定。
func slowRateBaselineSource(cmd *redis.StringCmd) string {
	raw, err := cmd.Result()
	if err != nil {
		return ""
	}
	var payload struct {
		Source string `json:"source"`
	}
	if json.Unmarshal([]byte(raw), &payload) != nil {
		return ""
	}
	return payload.Source
}

// slowRateBaselineUsable 报告该基线是否足以支撑一次渠道级惩罚。
//
// 只有 primary（A0：主窗 W1 达标）与 extended（A2：回退扩展窗）算有效。其余一律不支撑：
//   - extended_stale（A4）：基线取自陈旧窗口，设计稿明定不做渠道级惩罚；
//   - 空串：键缺失、读失败、坏 JSON——slowRateBaselineSource 对这三种都返回空串。
//
// 为何**键缺失**也必须跳过（这正是本次修的缺陷）：状态 Hash 与慢样本滑窗里的「慢」，是写入时
// 用当时那条基线判出来的。基线已被判定无效（A3：样本不足，基线任务已撤键），再据它派生的状态
// 施惩罚，等于让陈旧判定继续生效——正是 A3 撤键要消除的东西。
//
// 这与 fail-open 不矛盾：fail-open 指的是「读不到就不降权、该渠道按原有优先级参与选路」，
// 不是「读不到就照旧按陈旧状态降权」。
func slowRateBaselineUsable(cmd *redis.StringCmd) bool {
	switch slowRateBaselineSource(cmd) {
	case slowRateSourcePrimary, slowRateSourceExtended:
		return true
	default:
		return false
	}
}

// warn 记一条选路侧的低速读失败。低速读失败不影响选路结果，故只记日志不返回错误。
func (r *SlowRateReader) warn(event, modelKey string, err error) {
	if r == nil || r.logger == nil {
		return
	}
	fields := map[string]any{"error": err.Error()}
	if modelKey != "" {
		fields["modelKey"] = modelKey
	}
	r.logger.Warn(event, fields)
}
