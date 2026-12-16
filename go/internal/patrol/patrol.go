package patrol

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// 补写的终态口径。依据见 doc.go：Node 在「客户端先于终态断开」时写下的正是这一对值
// （src/app/v1/_lib/proxy/response-handler.ts:2337-2339）。
const (
	RepairStatusCode   = 499
	RepairErrorMessage = "CLIENT_ABORTED"
)

// MarkerPrefix 是补写行的可追溯标记前缀，落在 error_stack 列。
//
// 为什么用 error_stack 而不是 error_message：error_message 是 usage_ledger 的 is_success
// 判据（fn_upsert_usage_ledger）也是成功率的归一化输入，掺进标记会同时污染两处；而
// error_stack 既不在 trg_upsert_usage_ledger 的 37 列里，也不在 message_request_outbox_aiud
// 的 5 列里，写它不会重写账本行、不会重复产生 outbox 事件。按本前缀即可反查全部被补写的行。
const MarkerPrefix = "patrol:unsettled_settlement_lost"

// 冻结的停止会让退出序列卡死在关依赖之前，那比丢一轮巡检糟得多。
const stopTimeout = 5 * time.Second

// defaultCostGapAfter 为历史缺口扫描留出一小时宽限。
const defaultCostGapAfter = time.Hour

// UnsettledStore 是巡检需要的两件事：找出候选行、对单行补终态。
// 窄接口使循环逻辑（分页、上界、错误容忍）可以脱离数据库单测。
type UnsettledStore interface {
	ListUnsettledRequests(
		ctx context.Context,
		staleAfter time.Duration,
		after store.UnsettledCursor,
		limit int,
	) ([]store.UnsettledRequest, error)
	// RepairUnsettled 返回 false 表示谓词未命中（行已有终态、已被续租或不存在）。
	RepairUnsettled(
		ctx context.Context,
		id int64,
		patch store.DetailsPatch,
		staleAfter time.Duration,
		seenUpdatedAt time.Time,
	) (bool, error)
}

// DBStore 把 UnsettledStore 接到真实库上。
type DBStore struct {
	pools *store.Pools
}

// NewDBStore 建立库存储。
func NewDBStore(pools *store.Pools) *DBStore { return &DBStore{pools: pools} }

// CostGapStore 是可选的「成本缺口扫描」能力：列出终态已提交、成本仍为空（或只有输家
// 成本）的旧行，并按可证事实给出分类。
//
// 不做成 UnsettledStore 的必选方法：那会强制既有实现（测试替身 / 装配点）跟着改，
// 而成本缺口阶段只告警、不写库——Store 未实现它时本轮跳过扫描，补终态职责不受影响。
type CostGapStore interface {
	ListCostGapRequests(
		ctx context.Context,
		cutoff time.Time,
		after store.UnsettledCursor,
		limit int,
	) ([]store.CostGapRequest, error)
}

// LiveLeaseStore 是活流存活续租需要的唯一写面（store.Pools 满足它）。
type LiveLeaseStore interface {
	RenewLiveRequests(ctx context.Context, ids []int64, staleAfter time.Duration) (int, error)
}

// ListCostGapRequests 见 store.Pools.ListCostGapRequests（同一条语句，走 control 分道）。
func (s *DBStore) ListCostGapRequests(
	ctx context.Context,
	cutoff time.Time,
	after store.UnsettledCursor,
	limit int,
) ([]store.CostGapRequest, error) {
	return s.pools.ListCostGapRequests(ctx, cutoff, after, limit)
}

// ListUnsettledRequests 见 store.Pools.ListUnsettledRequests（同一条语句，走 control 分道）。
func (s *DBStore) ListUnsettledRequests(
	ctx context.Context,
	staleAfter time.Duration,
	after store.UnsettledCursor,
	limit int,
) ([]store.UnsettledRequest, error) {
	return s.pools.ListUnsettledRequests(ctx, staleAfter, after, limit)
}

// RepairUnsettled 走 control 分道的条件终态更新（单条 CAS）。
//
// 不用 store.Pools.UpdateDetailsIfUnfinalized（它固定走 writer 分道，且谓词只有
// status_code IS NULL）：writer 预算只有 1 条连接，一轮几十上百条补写会把在途请求的
// 终态写入排在后面——巡检不能以推迟结算为代价。CAS 谓词见
// store.BuildRepairUnsettledQuery：双过期 + 扫描版本，续租在扫描之后发生就落败。
func (s *DBStore) RepairUnsettled(
	ctx context.Context,
	id int64,
	patch store.DetailsPatch,
	staleAfter time.Duration,
	seenUpdatedAt time.Time,
) (bool, error) {
	pool, err := s.pools.Control()
	if err != nil {
		return false, err
	}
	return store.RepairUnsettledIfStale(ctx, pool, id, patch, staleAfter, seenUpdatedAt)
}

// RenewLiveRequests 见 store.Pools.RenewLiveRequests（同一条语句，走 control 分道）。
func (s *DBStore) RenewLiveRequests(
	ctx context.Context,
	ids []int64,
	staleAfter time.Duration,
) (int, error) {
	return s.pools.RenewLiveRequests(ctx, ids, staleAfter)
}

// Options 是巡检的可调参数；零值字段取默认值。
type Options struct {
	// Store 必须提供（无存储即无法巡检）。
	Store UnsettledStore
	// Logger 为 nil 时写 stderr（logx.New(nil)）。
	Logger *logx.Logger
	// UnsettledAfter 是「多久没终态就认定丢了」的阈值，必填且必须为正。
	//
	// 它必须大于本部署可能的最长活跃流时长，否则会先给仍在流中的行补终态，把真实结算挡掉
	// （见 doc.go 的残余风险段）。活流续租把「仍在流中」的判定从纯年龄改成年龄 + 活性：
	// 只要数据面在续租，行就不会过期。
	UnsettledAfter time.Duration
	// CostGapAfter 是「终态已提交多久、成本仍为空才认定是缺口」的宽限。
	//
	// 留宽限是因为成本写入在终态之后异步进行：零值取默认一小时，避免把在途写入报成缺口。
	CostGapAfter time.Duration
	// Interval 是巡检间隔。
	Interval time.Duration
	// BatchSize 是单次查询的行数上限。
	BatchSize int
	// MaxRowsPerRound 是单轮处理的总行数上限（跨页累计）。
	MaxRowsPerRound int
	// RoundTimeout 是单轮的墙钟上限。
	RoundTimeout time.Duration
	// Now 可注入时钟；nil 时用 time.Now。
	//
	// 它只影响补写标记与成本缺口的宽限：候选过期判定在库内按库时钟（now()）完成，
	// 与续租写的时钟同源，否则两边的钟差会被算进「是否过期」。
	Now func() time.Time
}

// Result 是一轮的计数。
type Result struct {
	// Found 是查出的候选行数（含未修成功的）。
	Found int
	// Repaired 是补写成功的行数（谓词命中）。
	Repaired int
	// Skipped 是谓词未命中的行数（行已被真实结算、已被续租或并发巡检终结）。
	Skipped int
	// Failed 是补写报错的行数。
	Failed int
	// CostGapFound 是本轮扫到的成本缺口候选行数（只告警，不补写）。
	CostGapFound int
	// CostGapByReason 是按可证事实分类的计数；当前价格不代表历史定价。
	CostGapByReason map[store.CostGapReason]int
	// CostGapOnlyLosers 是「只有 hedge 输家成本已写」的候选行数（cost_usd 非空、
	// cost_breakdown 为空）。
	CostGapOnlyLosers int
}

// Patrol 是巡检本体。
type Patrol struct {
	store           UnsettledStore
	logger          *logx.Logger
	unsettledAfter  time.Duration
	costGapAfter    time.Duration
	interval        time.Duration
	batchSize       int
	maxRowsPerRound int
	roundTimeout    time.Duration
	now             func() time.Time

	// costGapCursor 是成本缺口扫描的跨轮游标：单轮上限是 2000 行，超过它的积压必须
	// 从上一轮停下的地方继续，否则每轮都重扫同样的首页、后面的行永远轮不到。
	// 一次完整翻页（某页返回空）后归零，下一轮从头再来。
	costGapMu     sync.Mutex
	costGapCursor store.UnsettledCursor

	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
	done    chan struct{}
}

// New 构造巡检；Store 与 UnsettledAfter 必填，其余零值取默认。
func New(options Options) (*Patrol, error) {
	if options.Store == nil {
		return nil, errors.New("patrol: 缺少存储")
	}
	if options.UnsettledAfter <= 0 {
		return nil, errors.New("patrol: 阈值必须为正——0 会让「刚开行」的行也被判为丢失")
	}
	interval := options.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	batchSize := options.BatchSize
	if batchSize <= 0 {
		batchSize = 200
	}
	maxRows := options.MaxRowsPerRound
	if maxRows <= 0 {
		maxRows = 2000
	}
	if maxRows < batchSize {
		maxRows = batchSize
	}
	roundTimeout := options.RoundTimeout
	if roundTimeout <= 0 {
		roundTimeout = 30 * time.Second
	}
	costGapAfter := options.CostGapAfter
	if costGapAfter <= 0 {
		costGapAfter = defaultCostGapAfter
	}
	logger := options.Logger
	if logger == nil {
		logger = logx.New(nil)
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	return &Patrol{
		store:           options.Store,
		logger:          logger,
		unsettledAfter:  options.UnsettledAfter,
		costGapAfter:    costGapAfter,
		interval:        interval,
		batchSize:       batchSize,
		maxRowsPerRound: maxRows,
		roundTimeout:    roundTimeout,
		now:             now,
	}, nil
}

// RunOnce 执行一轮：按 (created_at, id) 游标分页取候选行，逐行补终态。
//
// 上界有三层（批量、单轮总行数、单轮墙钟），任何一层命中就收工——巡检是兜底手段，
// 不能因为堆积量大而变成一次全表长事务。查询失败立即返回错误：继续跑只会重复同一次失败。
func (p *Patrol) RunOnce(ctx context.Context) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, p.roundTimeout)
	defer cancel()

	var result Result
	cursor := store.UnsettledCursor{}
	var firstID, lastID int64

	for result.Found < p.maxRowsPerRound {
		limit := min(p.batchSize, p.maxRowsPerRound-result.Found)
		rows, err := p.store.ListUnsettledRequests(ctx, p.unsettledAfter, cursor, limit)
		if err != nil {
			p.logger.Warn("patrol_failed", map[string]any{
				"stage":    "list",
				"found":    result.Found,
				"repaired": result.Repaired,
				"error":    err.Error(),
			})
			p.logRound(result, firstID, lastID)
			return result, err
		}
		if len(rows) == 0 {
			break
		}
		result.Found += len(rows)
		for _, row := range rows {
			// 游标严格推进：修不好的行不会把后面的行永远挡住。
			cursor = store.UnsettledCursor{CreatedAt: row.CreatedAt, ID: row.ID}
			if firstID == 0 {
				firstID = row.ID
			}
			lastID = row.ID

			applied, repairErr := p.store.RepairUnsettled(
				ctx, row.ID, p.repairPatch(row), p.unsettledAfter, row.UpdatedAt,
			)
			switch {
			case repairErr != nil:
				result.Failed++
				p.logger.Warn("patrol_failed", map[string]any{"id": row.ID, "error": repairErr.Error()})
			case applied:
				result.Repaired++
			default:
				// 谓词未命中：另一个写入者已经终结了这一行（真实结算后到，或并发的巡检轮），
				// 或者扫描之后有实例为它续了租（活跃行不该被补）。
				result.Skipped++
			}
		}
		// 墙钟用尽或进程在退出：本轮就此收手，不带着已取消的上下文继续空转。
		if err := ctx.Err(); err != nil {
			p.logRound(result, firstID, lastID)
			return result, err
		}
	}

	// 先修未终态，防止可选的历史扫描耗尽整轮时间。
	result.CostGapFound, result.CostGapByReason, result.CostGapOnlyLosers = p.scanCostGaps(ctx)
	p.logRound(result, firstID, lastID)
	return result, nil
}

// repairPatch 编译补写载荷：status_code 与 error_message 同语句落库（不变量 P2），
// 追溯标记落 error_stack（不进监视列集）。
func (p *Patrol) repairPatch(row store.UnsettledRequest) store.DetailsPatch {
	statusCode := RepairStatusCode
	message := RepairErrorMessage
	now := p.now()
	age := now.Sub(row.CreatedAt)
	if age < 0 {
		age = 0
	}
	// 只登记事实（何时补的、这行多旧、当时的阈值），不猜原因：巡检看不到断线与进程退出的
	// 区别，写进任何结论都会变成长期误导。
	marker := fmt.Sprintf(
		"%s repaired_at=%s age_ms=%d threshold_ms=%d",
		MarkerPrefix,
		now.UTC().Format(time.RFC3339),
		age.Milliseconds(),
		p.unsettledAfter.Milliseconds(),
	)
	return store.DetailsPatch{
		StatusCode:   &statusCode,
		ErrorMessage: &message,
		ErrorStack:   &marker,
	}
}

// 成本缺口告警的样本上限：每个分类只带前几行 id，够反查即可；带全量会把日志变成数据导出。
const costGapSampleLimit = 5

// scanCostGaps 扫一轮「终态已提交、成本仍为空（或只有输家成本）」的行：只按可证事实
// 分类计数并告警，不改任何行。
//
// 为什么不补写：补成本要复用 terminal 的 ResolveAndComputeCost，而它需要的输入链
// （模型价、long-context 溢价、分组倍率、本波 hedge 结果）只有结算路径手上才有；巡检
// 用近似价重算会静默错账，比留空更糟，也不得直写 usage_ledger（触发器才是它的真源）。
// 因此本阶段只做结构化告警：让人拿分类与样本 id 去查为什么那笔成本没写进去。
// 纯已知非故障分类（非计费、无用量）只记 Debug：它们会每轮重复出现，用 Warn 报只会
// 把真缺口淹掉。
//
// 跨轮游标：单轮上限（默认 2000 行）以内一次翻完并归零；超过它时保留游标，让下一轮从
// 上一轮停下的位置继续——否则积压超过单轮上限时，前 2000 行会被永久重扫，后面的永远漏报。
func (p *Patrol) scanCostGaps(ctx context.Context) (int, map[store.CostGapReason]int, int) {
	costStore, ok := p.store.(CostGapStore)
	if !ok {
		return 0, nil, 0
	}
	cutoff := p.now().Add(-p.costGapAfter)
	p.costGapMu.Lock()
	cursor := p.costGapCursor
	p.costGapMu.Unlock()

	byReason := make(map[store.CostGapReason]int)
	samples := make(map[store.CostGapReason][]int64)
	found := 0
	onlyLosers := 0
	// alertWorthy 统计整批里「需要人看」的行；为 0 才允许把告警降级。
	alertWorthy := 0
	completed := false
	for found < p.maxRowsPerRound {
		limit := min(p.batchSize, p.maxRowsPerRound-found)
		rows, err := costStore.ListCostGapRequests(ctx, cutoff, cursor, limit)
		if err != nil {
			p.logger.Warn("patrol_cost_gap_scan_failed", map[string]any{
				"found": found,
				"error": err.Error(),
			})
			break
		}
		if len(rows) == 0 {
			// 翻到空页即一次完整遍历结束：下一轮从头开始，才能看到新出现的缺口。
			completed = true
			break
		}
		found += len(rows)
		for _, row := range rows {
			cursor = store.UnsettledCursor{CreatedAt: row.CreatedAt, ID: row.ID}
			byReason[row.Reason]++
			if row.OnlyLosers {
				onlyLosers++
			}
			if row.OnlyLosers || !costGapExpected(row.Reason) {
				alertWorthy++
			}
			if len(samples[row.Reason]) < costGapSampleLimit {
				samples[row.Reason] = append(samples[row.Reason], row.ID)
			}
		}
		if ctx.Err() != nil {
			break
		}
	}
	p.costGapMu.Lock()
	if completed {
		p.costGapCursor = store.UnsettledCursor{}
	} else {
		p.costGapCursor = cursor
	}
	p.costGapMu.Unlock()

	if found > 0 {
		fields := map[string]any{
			"found":                 found,
			"byReason":              reasonCounts(byReason),
			"onlyLosers":            onlyLosers,
			"samples":               reasonSamples(samples),
			"cutoffUnix":            cutoff.Unix(),
			"suspectedWriteFailure": byReason[store.CostGapWriteFailed],
		}
		if alertWorthy > 0 {
			p.logger.Warn("patrol_cost_gap_found", fields)
		} else {
			p.logger.Debug("patrol_cost_gap_found", fields)
		}
	}
	return found, byReason, onlyLosers
}

// costGapExpected 判断一条缺口事实是否属于「设计上就不该有成本」的已知非故障形态：
// 只有它们可以把告警降级，其余（缺价、疑似写失败、未知分类）都仍是少账线索。
func costGapExpected(reason store.CostGapReason) bool {
	switch reason {
	case store.CostGapNonBillable, store.CostGapNoUsage:
		return true
	default:
		return false
	}
}

// reasonCounts 把带类型的计数转成日志友好的字符串键（保持字段名稳定）。
func reasonCounts(counts map[store.CostGapReason]int) map[string]int {
	out := make(map[string]int, len(counts))
	for reason, count := range counts {
		out[string(reason)] = count
	}
	return out
}

// reasonSamples 同上：样本 id 按分类列出，反查时不用再猜是哪一类。
func reasonSamples(samples map[store.CostGapReason][]int64) map[string][]int64 {
	out := make(map[string][]int64, len(samples))
	for reason, ids := range samples {
		out[string(reason)] = ids
	}
	return out
}

// logRound 按轮记三个事件：发现、补写、失败（失败也逐行记，见 RunOnce）。
func (p *Patrol) logRound(result Result, firstID, lastID int64) {
	if result.Found == 0 {
		return
	}
	p.logger.Warn("patrol_unsettled_found", map[string]any{
		"found":        result.Found,
		"repaired":     result.Repaired,
		"skipped":      result.Skipped,
		"failed":       result.Failed,
		"staleAfterMs": p.unsettledAfter.Milliseconds(),
		"scannedAt":    p.now().Unix(),
	})
	if result.Repaired > 0 {
		p.logger.Warn("patrol_repaired", map[string]any{
			"repaired": result.Repaired,
			"firstId":  firstID,
			"lastId":   lastID,
			"status":   RepairStatusCode,
		})
	}
}

// Start 起后台巡检：立即跑一轮（阈值本身就是安全边界，不必先等一个间隔），随后按间隔重复。
// 重复调用只生效一次。
func (p *Patrol) Start(ctx context.Context) {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	p.running = true
	p.cancel = cancel
	p.done = make(chan struct{})
	done := p.done
	p.mu.Unlock()

	go func() {
		defer close(done)
		p.runRound(runCtx)
		ticker := time.NewTicker(p.interval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				p.runRound(runCtx)
			}
		}
	}()
}

// Stop 停巡检并有界等待。不做无限等待：退出序列不能被巡检拖住。
func (p *Patrol) Stop() {
	p.mu.Lock()
	cancel, done, running := p.cancel, p.done, p.running
	p.running = false
	p.mu.Unlock()
	if !running {
		return
	}
	if cancel != nil {
		cancel()
	}
	select {
	case <-done:
	case <-time.After(stopTimeout):
		p.logger.Warn("patrol_stop_timeout", map[string]any{"timeoutMs": stopTimeout.Milliseconds()})
	}
}

// runRound 跑一轮并只记日志：轮次失败不该终止后台循环——下一轮的阈值仍然成立。
func (p *Patrol) runRound(ctx context.Context) {
	if _, err := p.RunOnce(ctx); err != nil {
		p.logger.Warn("patrol_round_failed", map[string]any{"error": err.Error()})
	}
}
