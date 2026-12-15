package route

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// Provider 是选路视角的供应商，字段集是 store.Provider 的子集加上两个判读方法。
//
// 读取一律走 store 的只读视图（已含 provider_vendor_id、group_priorities、
// protocol_conversion_enabled、disable_session_reuse 四个选路必需列），本包不再自持 SQL。
type Provider struct {
	ID           int64                `json:"id"`
	Name         string               `json:"name"`
	ProviderType convert.ProviderType `json:"provider_type"`
	URL          string               `json:"url"`
	// CredentialDigest 是上游凭据的不可逆摘要（不持有原文），用于区分同一行的账号切换。
	CredentialDigest [32]byte `json:"-"`
	IsEnabled        bool     `json:"is_enabled"`
	Weight           int      `json:"weight"`
	Priority         *int     `json:"priority"`
	// CostMultiplier 是 numeric 列：PostgreSQL 的 row_to_json 对 numeric 既可能给数字也可能给字符串，
	// 用 json.Number 才两者皆容（用 string 会在真实库上直接反序列化失败）。
	CostMultiplier  json.Number    `json:"cost_multiplier"`
	GroupTag        *string        `json:"group_tag"`
	GroupPriorities map[string]int `json:"group_priorities"`
	// groupPrioritiesIssues 记录本条供应商 group_priorities 里被丢弃的坏值（空即无脏值）。
	//
	// 不导出：它只是从 store 桥接到选路器告警点的诊断信息，不是选路输入，也不该出去
	// 被序列化。store 侧不告警（只读层没有 logger），而选路器有（Options.Logger）——
	// 脏值必须**可见**，否则用户只会看到「某一家的覆盖莫名不生效」。
	groupPrioritiesIssues     []store.GroupPrioritiesIssue
	AllowedModels             json.RawMessage `json:"allowed_models"`
	ProviderVendorID          *int64          `json:"provider_vendor_id"`
	ProtocolConversionEnabled *bool           `json:"protocol_conversion_enabled"`
	DisableSessionReuse       bool            `json:"disable_session_reuse"`
	// ActiveTimeStart/End 是供应商活动时段（Node 的 provider.activeTimeStart/End）。
	// 判定函数见 ProviderActiveNow；接线点见 Options.Gates.Schedule 与 Request.ScheduleGate。
	ActiveTimeStart *string `json:"active_time_start"`
	ActiveTimeEnd   *string `json:"active_time_end"`
	// AllowedClients/BlockedClients 是供应商级客户端名单的**原文**：解析与模式匹配属
	// `internal/guard`（它已有一份与 TS 逐条对齐的 client-detector 移植，见 guard/client.go），
	// 本包只负责把它们带到选路处，不重复实现匹配。
	AllowedClients json.RawMessage `json:"allowed_clients"`
	BlockedClients json.RawMessage `json:"blocked_clients"`
	// 低速降级（逐渠道开关，默认全关）。选路侧只读，不参与本包判定。
	SlowRateMonitorEnabled bool `json:"slow_rate_monitor_enabled"`
	// SlowRateWindowMinutes 是判定滑窗（默认 30 分钟）；SlowRateBaselineWindowDays 是基线主窗
	// （默认 3 天）。JSON 名沿旧（`slow_rate_window_seconds` 等），值存新单位。
	SlowRateWindowMinutes      *int `json:"slow_rate_window_seconds"`
	SlowRateBaselineWindowDays *int `json:"slow_rate_baseline_window_seconds"`
	// SlowRateMinSamples 是基线样本下限（默认 100，基线任务读）。
	SlowRateMinSamples *int `json:"slow_rate_min_samples"`
	// SlowRateTriggerCount 是触发阈值（默认 3，样本写入器读）。两列语义不同，不可混用。
	SlowRateTriggerCount *int     `json:"slow_rate_trigger_count"`
	SlowRateRatio        *float64 `json:"slow_rate_ratio_per_mille"`
	SlowRatePenaltyStep  *int     `json:"slow_rate_penalty_step"`
	SlowRatePenaltyMax   *int     `json:"slow_rate_penalty_max"`
	// SlowRateRecoveryRequests 是恢复策略阈值（默认 10）。
	SlowRateRecoveryRequests *int `json:"slow_rate_recovery_requests"`
	// SlowRateProbeAfterFirstByteSeconds 是首字后停滞探测阈值 T（秒）；NULL = 不探测。
	SlowRateProbeAfterFirstByteSeconds *int `json:"slow_rate_probe_after_first_byte_seconds"`
	// CostLimits 是供应商级金额限额（Node 的 filterByLimits 判定）。
	CostLimits ProviderCostLimits `json:"-"`
}

// ProviderCostLimits 是供应商级金额限额的选路视角（字段名与 Node 的入参对象同名）：
// `providers.limit_5h_usd` / `limit_5h_reset_mode` / `limit_daily_usd` / `daily_reset_mode` /
// `daily_reset_time` / `limit_weekly_usd` / `limit_monthly_usd` / `limit_total_usd` /
// `total_cost_reset_at`。
//
// 为什么用 *float64 而不是 json.Number：本结构体只给判定器消费（判定器要数值），
// 原始数字文本已在落链与展示路径上由 CostMultiplier 那套保留，这里不必再保一份文本。
type ProviderCostLimits struct {
	Limit5hUSD       *float64
	Limit5hResetMode *string
	LimitDailyUSD    *float64
	DailyResetMode   *string
	DailyResetTime   *string
	LimitWeeklyUSD   *float64
	LimitMonthlyUSD  *float64
	LimitTotalUSD    *float64
	// CostResetAt 对应 `providers.total_cost_reset_at`：既是周期限额的成本重置标记，
	// 也是总额度的重置时刻（Node 在两次调用里传的是同一个字段）。
	CostResetAt *time.Time
}

// CredentialDigest 计算上游凭据的不可逆归属摘要。
func CredentialDigest(key string) [32]byte {
	sum := sha256.Sum256([]byte("cch-provider-credential:v1\x00" + key))
	return sum
}

// EffectivePriority 返回未做分组覆盖时的优先级（对应 Node 的 provider.priority ?? 0）。
func (p Provider) EffectivePriority() int {
	if p.Priority == nil {
		return 0
	}
	return *p.Priority
}

// ConversionEnabled 报告该供应商是否开启了协议转换（Node 用 `=== true` 判定，缺省即关闭）。
func (p Provider) ConversionEnabled() bool {
	return p.ProtocolConversionEnabled != nil && *p.ProtocolConversionEnabled
}

// CostMultiplierFloat 是成本倍率的数值投影，仅用于排序；落链与展示一律保留原始数字。
func (p Provider) CostMultiplierFloat() float64 {
	value, err := strconv.ParseFloat(p.CostMultiplier.String(), 64)
	if err != nil {
		return 0
	}
	return value
}

// Endpoint 是 provider_endpoints 的选路视角（只用到端点可用性所需的列）。
type Endpoint struct {
	ID        int64 `json:"id"`
	VendorID  int64 `json:"vendor_id"`
	IsEnabled bool  `json:"is_enabled"`
}

// Source 提供一次选路所需的全部只读快照。
//
// 三个方法都可被 cfgsync.KeyedCache 包住；实现必须允许并发调用，且不得在调用间保留请求级状态。
type Source interface {
	// Providers 返回全部启用态供应商（对应 Node 的 session.getProvidersSnapshot / findAllProviders）。
	Providers(ctx context.Context) ([]Provider, error)
	// Provider 返回单个供应商（含禁用态），用于亲和提名的硬校验。
	Provider(ctx context.Context, id int64) (*Provider, error)
	// Endpoints 返回某供应商厂与类型的启用态端点，按 sort_order 升序。
	Endpoints(ctx context.Context, vendorID int64, providerType convert.ProviderType) ([]Endpoint, error)
}

// StoreSource 是 Source 的 PostgreSQL 实现，只做类型桥接，查询全部委托给 store 的只读视图。
type StoreSource struct {
	pools *store.Pools
}

// NewStoreSource 用已建好的连接池构造数据源。
func NewStoreSource(pools *store.Pools) *StoreSource {
	return &StoreSource{pools: pools}
}

// Providers 复刻 findEnabledProviders 的读取面（与 store.FindEnabledProviders 同序同过滤）。
func (s *StoreSource) Providers(ctx context.Context) ([]Provider, error) {
	rows, err := s.pools.FindEnabledProviders(ctx)
	if err != nil {
		return nil, err
	}
	providers := make([]Provider, 0, len(rows))
	for _, row := range rows {
		providers = append(providers, providerFromStore(row))
	}
	return providers, nil
}

// ErrProviderNotFound 表示按 id 查供应商时**该行不存在**，与「查询失败」相对。
//
// 为什么必须把这一支显式标出来：候选被跳过时两种情形都表现为 error，但排障分类不同——
// 「行已不存在」是结构性失效，「读失败」（DB 抖动/超时）是临时原因（见 SessionBindingBypass）。
var ErrProviderNotFound = errors.New("route: 供应商不存在")

// providerLookupError 把 store 的「无行」哨兵译成 route 的 ErrProviderNotFound，其余错误原样透传。
//
// 为什么单独成函数：这一支的翻译就是缺陷本体（原先压平成普通 error，调用方再也分不出
// 「行不存在」与「读失败」），独立成函数才能用**纯单测**钉住它——否则钉子只能用 stub 源，
// 真实读取面把哨兵压平了也不会红。
//
// 两个哨兵都用 %w 保留（Go 1.20+ 多 %w）：调用方既能 errors.Is 到 route 的哨兵，也不丢 store 的链。
func providerLookupError(id int64, err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w (id=%d): %w", ErrProviderNotFound, id, err)
	}
	return err
}

// Provider 复刻 findProviderById 的读取面。
func (s *StoreSource) Provider(ctx context.Context, id int64) (*Provider, error) {
	row, err := s.pools.FindProviderByID(ctx, id)
	if err != nil {
		return nil, providerLookupError(id, err)
	}
	provider := providerFromStore(*row)
	return &provider, nil
}

// Endpoints 复刻 findEnabledProviderEndpointsByVendorAndType 的读取面。
func (s *StoreSource) Endpoints(
	ctx context.Context,
	vendorID int64,
	providerType convert.ProviderType,
) ([]Endpoint, error) {
	rows, err := s.pools.FindEnabledProviderEndpointsByVendorAndType(ctx, vendorID, string(providerType))
	if err != nil {
		return nil, err
	}
	endpoints := make([]Endpoint, 0, len(rows))
	for _, row := range rows {
		endpoints = append(endpoints, Endpoint{ID: row.ID, VendorID: row.VendorID, IsEnabled: row.IsEnabled})
	}
	return endpoints, nil
}

// providerFromStore 把只读视图投影到选路视角。
//
// priority 与 protocol_conversion_enabled 在库里分别是 NOT NULL 的 integer 与 boolean，
// 这里补成指针只为沿用选路侧既有的「缺省即 0 / 缺省即关闭」判读口径（Node 用 `=== true`），
// 因此桥接出的指针永不落在 nil 上。
func providerFromStore(row store.Provider) Provider {
	priority := row.Priority
	conversionEnabled := row.ProtocolConversionEnabled
	// 容错解码：脏值跳过并留给选路器告警，**不**让它把整批候选拖没（详见 store.DecodeGroupPriorities）。
	groupPriorities, groupPriorityIssues := store.DecodeGroupPriorities(row.GroupPriorities)
	return Provider{
		ID:                                 row.ID,
		Name:                               row.Name,
		ProviderType:                       convert.ProviderType(row.ProviderType),
		URL:                                row.URL,
		CredentialDigest:                   CredentialDigest(row.Key),
		IsEnabled:                          row.IsEnabled,
		Weight:                             row.Weight,
		Priority:                           &priority,
		CostMultiplier:                     row.CostMultiplier,
		GroupTag:                           row.GroupTag,
		GroupPriorities:                    groupPriorities,
		groupPrioritiesIssues:              groupPriorityIssues,
		AllowedModels:                      row.AllowedModels,
		ProviderVendorID:                   row.ProviderVendorID,
		ProtocolConversionEnabled:          &conversionEnabled,
		DisableSessionReuse:                row.DisableSessionReuse,
		ActiveTimeStart:                    row.ActiveTimeStart,
		ActiveTimeEnd:                      row.ActiveTimeEnd,
		AllowedClients:                     row.AllowedClients,
		BlockedClients:                     row.BlockedClients,
		SlowRateMonitorEnabled:             row.SlowRateMonitorEnabled,
		SlowRateWindowMinutes:              row.SlowRateWindowMinutes,
		SlowRateBaselineWindowDays:         row.SlowRateBaselineWindowDays,
		SlowRateMinSamples:                 row.SlowRateMinSamples,
		SlowRateTriggerCount:               row.SlowRateTriggerCount,
		SlowRateRatio:                      row.SlowRateRatio,
		SlowRatePenaltyStep:                row.SlowRatePenaltyStep,
		SlowRatePenaltyMax:                 row.SlowRatePenaltyMax,
		SlowRateRecoveryRequests:           row.SlowRateRecoveryRequests,
		SlowRateProbeAfterFirstByteSeconds: row.SlowRateProbeAfterFirstByteSeconds,
		CostLimits: ProviderCostLimits{
			Limit5hUSD:       numberPtr(row.Limit5hUSD),
			Limit5hResetMode: row.Limit5hResetMode,
			LimitDailyUSD:    numberPtr(row.LimitDailyUSD),
			DailyResetMode:   row.DailyResetMode,
			DailyResetTime:   row.DailyResetTime,
			LimitWeeklyUSD:   numberPtr(row.LimitWeeklyUSD),
			LimitMonthlyUSD:  numberPtr(row.LimitMonthlyUSD),
			LimitTotalUSD:    numberPtr(row.LimitTotalUSD),
			CostResetAt:      row.TotalCostResetAt,
		},
	}
}

// numberPtr 把 row_to_json 读出的数值列投影为 *float64（NULL 保持 nil，表示**未设限额**）。
//
// 解析失败也返回 nil：`store` 侧的读取视图已保证这些字段只在 JSON number 或 null 上取值，
// 真正会出现非数字形态的只有脏数据；把脏数据当「无限额」与 Node 的 `!limit || limit <= 0`
// 分支同向（都放行该维度），不会因此把请求拦死。
func numberPtr(value *json.Number) *float64 {
	if value == nil {
		return nil
	}
	parsed, err := strconv.ParseFloat(value.String(), 64)
	if err != nil {
		return nil
	}
	return &parsed
}

// ProviderFromStore 是 store 读到选路视角供应商的**唯一投影入口**。
//
// 导出它是为了让管理面（调度模拟器）能复用同一份字段映射，而不是在管理面再拼一遍
// ——14 个字段的投影抄第二份就是漂移源。
func ProviderFromStore(row store.Provider) Provider { return providerFromStore(row) }
