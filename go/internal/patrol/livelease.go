package patrol

import (
	"context"
	"sync"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
)

// 活流存活续租：数据面把「行已开、终态未落库」的 id 登记在这里，后台按固定节奏把
// updated_at 推到现在，让巡检的「双过期」判据（见 store.ListUnsettledRequests）把在途
// 长流排除在候选之外。协议的另一半在 store/patrol.go。
//
// 三条边界：
//   - 不逐帧写：续租只按时间节奏发生，与流帧数无关，也不持有正文；
//   - 续租失败保留登记，下次重试；
//   - 每个 id 只登记一次，按批更新；仅由结算释放，不以流持续时间判死。
const (
	// DefaultLiveLeaseRenewEvery 是续租的出厂节奏：巡检默认阈值 30 分钟，5 分钟给一轮
	// 续租留 6 次机会。部署侧按阈值/6 推导（见 cmd/cchd 的 liveLeaseRenewEvery）。
	DefaultLiveLeaseRenewEvery = 5 * time.Minute
	// defaultLiveLeaseBatchSize 是单条 UPDATE 的 id 上限，避免一次续租拼出过大的数组。
	defaultLiveLeaseBatchSize = 512
	// liveLeaseWriteTimeout 是单批续租的墙钟上限：库不可用时不能让定时器协程卡住。
	liveLeaseWriteTimeout = 10 * time.Second
)

// LiveLeaseOptions 是续租器的构造参数；零值取默认。
type LiveLeaseOptions struct {
	// Store 必须提供（无存储即无法续租）。
	Store LiveLeaseStore
	// Logger 为 nil 时写 stderr（logx.New(nil)）。
	Logger *logx.Logger
	// RenewEvery 是续租节奏；<=0 取 DefaultLiveLeaseRenewEvery。
	//
	// 它必须明显小于巡检阈值（建议阈值/6）：阈值之内至少要有数次续租，单次失败才不会
	// 让活跃行直接过期。
	RenewEvery time.Duration
	// BatchSize 是单条 UPDATE 的 id 上限；<=0 取 defaultLiveLeaseBatchSize。
	BatchSize int
}

// LiveLeaseKeeper 是进程级续租器：一个定时器、一张在途 id 表。
type LiveLeaseKeeper struct {
	store      LiveLeaseStore
	logger     *logx.Logger
	renewEvery time.Duration
	staleAfter time.Duration
	batchSize  int

	mu      sync.Mutex
	held    map[int64]struct{}
	started bool
	cancel  context.CancelFunc
	done    chan struct{}
}

// NewLiveLeaseKeeper 构造续租器；Store 为 nil 时返回 nil（调用方的 Track/Release 是空操作）。
func NewLiveLeaseKeeper(options LiveLeaseOptions) *LiveLeaseKeeper {
	if options.Store == nil {
		return nil
	}
	renewEvery := options.RenewEvery
	if renewEvery <= 0 {
		renewEvery = DefaultLiveLeaseRenewEvery
	}
	batchSize := options.BatchSize
	if batchSize <= 0 {
		batchSize = defaultLiveLeaseBatchSize
	}
	logger := options.Logger
	if logger == nil {
		logger = logx.New(nil)
	}
	return &LiveLeaseKeeper{
		store:      options.Store,
		logger:     logger,
		renewEvery: renewEvery,
		// 陈旧窗口取节奏的一半：每拍都能续上（上一拍写的时间戳已超过半个节奏），
		// 而重复登记/多实例在同一窗口内退化成空写。
		staleAfter: renewEvery / 2,
		batchSize:  batchSize,
		held:       make(map[int64]struct{}),
	}
}

// Track 登记一个在途行标识。重复登记不占额外空间。
func (k *LiveLeaseKeeper) Track(id int64) {
	if k == nil || id <= 0 {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.held[id] = struct{}{}
}

// Release 注销一个在途行标识（终态实际落库或写入失败后调用，必须幂等）。
func (k *LiveLeaseKeeper) Release(id int64) {
	if k == nil || id <= 0 {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.held, id)
}

// Tracked 返回当前登记的 id 数（观测与测试用）。
func (k *LiveLeaseKeeper) Tracked() int {
	if k == nil {
		return 0
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.held)
}

// Start 起后台续租；重复调用只生效一次。
func (k *LiveLeaseKeeper) Start(ctx context.Context) {
	if k == nil {
		return
	}
	k.mu.Lock()
	if k.started {
		k.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	k.started = true
	k.cancel = cancel
	k.done = make(chan struct{})
	done := k.done
	k.mu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(k.renewEvery)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				k.renewHeld(runCtx)
			}
		}
	}()
}

// Stop 停续租并有界等待（与巡检同一个收口节奏）。
func (k *LiveLeaseKeeper) Stop() {
	if k == nil {
		return
	}
	k.mu.Lock()
	cancel, done, started := k.cancel, k.done, k.started
	k.started = false
	k.mu.Unlock()
	if !started {
		return
	}
	if cancel != nil {
		cancel()
	}
	select {
	case <-done:
	case <-time.After(stopTimeout):
		k.logger.Warn("patrol_live_lease_stop_timeout", map[string]any{"timeoutMs": stopTimeout.Milliseconds()})
	}
}

// renewHeld 续租一次：只在锁内取快照，按批写回。
//
// 续租失败不删登记、不写任何行：下一拍重试。库不可用时巡检同样写不进去；库可用但本实例
// 续租失败（如 control 分道耗尽）时，别实例的巡检可能把这一行当丢失行——这是协议里
// 无法用行内事实区分的残余窗口，只能靠告警暴露（见 doc.go 的残余风险）。
func (k *LiveLeaseKeeper) renewHeld(ctx context.Context) {
	k.mu.Lock()
	ids := make([]int64, 0, len(k.held))
	for id := range k.held {
		ids = append(ids, id)
	}
	k.mu.Unlock()
	if len(ids) == 0 || ctx.Err() != nil {
		return
	}

	renewed := 0
	for start := 0; start < len(ids); start += k.batchSize {
		end := min(start+k.batchSize, len(ids))
		batch := ids[start:end]
		writeCtx, cancel := context.WithTimeout(ctx, liveLeaseWriteTimeout)
		count, err := k.store.RenewLiveRequests(writeCtx, batch, k.staleAfter)
		cancel()
		if err != nil {
			k.logger.Warn("patrol_live_lease_renew_failed", map[string]any{
				"count": len(batch),
				"error": err.Error(),
			})
			continue
		}
		renewed += count
	}
	k.logger.Debug("patrol_live_lease_renewed", map[string]any{
		"held":    len(ids),
		"renewed": renewed,
	})
}
