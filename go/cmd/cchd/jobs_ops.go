package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/fanxcv/claude-code-hub-go/go/internal/config"
	"github.com/fanxcv/claude-code-hub-go/go/internal/health"
	"github.com/fanxcv/claude-code-hub-go/go/internal/jobs"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pubstatus"
	"github.com/fanxcv/claude-code-hub-go/go/internal/replay"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// 本文件把运维类后台任务（探活 / 清理 / routing trace outbox 回收）接进进程启动。
//
// 为什么驱动放在 cmd 而不是 internal/jobs：那个包只回答「任务是什么」，
// 「什么时候跑、跑几轮、怎么停」属于进程装配。统一调度器（价格同步波次）落地后，
// 这里只需改成把 jobs.OpsTasks 的结果注册进去，任务体一行不用动。
//
// 两条纪律（与数据面同源）：
//
//  1. **就绪不等后台任务**：任务首轮在 goroutine 里跑，启动路径不阻塞。慢的 outbox 行
//     或一次卡住的拨测不该把 /readyz 拖成 503（Node 的同款注释见 routing-trace-outbox.ts:496）。
//  2. **单个任务失败不许拖垮进程**：任何一轮的 error 只记日志，下一个 tick 照常。
//     后台任务挂掉是「功能退化」，把网关一起带走是事故。

// opsShutdownTimeout 是停止后台任务的等待上限。
const opsShutdownTimeout = 5 * time.Second

// opsRuntime 是后台任务的驱动：每任务一个 goroutine + 独立 ticker。
type opsRuntime struct {
	cancel  context.CancelFunc
	wait    *sync.WaitGroup
	redis   redis.UniversalClient
	heavy   *jobs.HeavyBudget
	logger  *logx.Logger
	stopped bool
}

// startOpsRuntime 点亮后台任务集；未配 DSN 时返回 nil（骨架模式没有可跑的任务）。
func startOpsRuntime(
	parent context.Context,
	cfg config.Config,
	pools *store.Pools,
	heavy *jobs.HeavyBudget,
	logger *logx.Logger,
	lookup config.LookupEnvFunc,
) (*opsRuntime, error) {
	if pools == nil {
		logger.Info("ops_jobs_skipped", map[string]any{"reason": "no_dsn"})
		return nil, nil
	}

	redisClient, err := openCommandRedis(cfg)
	if err != nil {
		return nil, err
	}

	// 熔断开闸告警：与数据面共用同一份装配（同一套去重与投递语义）。
	alerts := newCircuitBreakerAlerts(logger, pools, redisClient)

	deps := jobs.OpsDeps{
		Pools:  pools,
		Redis:  redisClient,
		Logger: logger,
		// 熔断记账：探活成功归闭、失败计数。Settings 留空——端点级状态 TTL 不随设置收缩
		// （收缩只作用于厂级 TTL，探活不写厂级状态）。
		// 开闸告警与数据面同源：运维任务也能把熔断打开，对「开闸要不要告警」得同一口径。
		Health: health.NewWriter(health.Options{
			Redis:                         redisClient,
			EndpointCircuitBreakerEnabled: cfg.Env.EnableEndpointCircuitBreaker,
			Logger:                        logger,
			OnProviderOpened:              alerts.OnProviderOpened,
			OnEndpointOpened:              alerts.OnEndpointOpened,
		}),
	}

	options, warnings := jobs.OpsTaskOptionsFromEnv(lookup)
	for _, warning := range warnings {
		logger.Warn("ops_jobs_invalid_env", map[string]any{"value": warning})
	}

	// public-status 投影重建：Node 侧由 instrumentation.ts:749 **无条件**启动的调度器，
	// 没有独立开关；这里同样无条件点亮（任务本体自身会再判一次 Redis 是否可用）。
	//
	// 为何必需：投影（manifest/snapshot）只有这一环在写。停掉 Node 后若不跑它，
	// 公开状态页会停在最后一代，`freshUntil` 到期后逐步降级。
	options.PublicStatusRebuild = true
	options.PublicStatusRetention = func(defaultSeconds int) int {
		// 保留期策略取自系统设置（Node 的 resolveRedisRetentionTtlSeconds + 高并发模式开关）。
		// 读设置失败不阻断重建：退回默认保留期并记一次 warn（宁可多留数据，不可让投影停更）。
		settings, settingsErr := pools.FindSystemSettings(parent)
		if settingsErr != nil {
			logger.Warn("public_status_retention_settings_unavailable", map[string]any{
				"error": settingsErr.Error(),
				"note":  "回退默认保留期（30 天）",
			})
			return defaultSeconds
		}
		return pubstatus.HighConcurrencyRetentionTTL(defaultSeconds, settings.EnableHighConcurrencyMode)
	}

	// replay 过期行清理：走 PG advisory lock（名字与 Node 一致），故这里另建一个只做清理的
	// replay store——它只需要 Redis 句柄与连接池，不与数据面的回放存储抢状态。
	if options.ReplayCleanup == nil {
		replayStore, storeErr := replay.NewStore(replay.StoreOptions{Pools: pools, Redis: redisClient})
		if storeErr != nil {
			logger.Warn("ops_jobs_replay_cleanup_unavailable", map[string]any{"error": storeErr.Error()})
		} else {
			// BatchSize 必须等于 replay.Store.CleanupExpired 的内部批大小（见构造器注释）。
			options.ReplayCleanup = jobs.NewReplayCleanup(
				deps, replayCleanupBatchSize, replayStore.CleanupExpired,
			)
		}
	}

	// outbox 已发布行的保留期清理：无条件点亮（与探活历史清理同判——默认关闭会让表继续只增不减，
	// 而这正是本任务要修的那类静默问题）。保留天数与间隔由 config 层解析并校验，这里只翻译。
	options.OutboxRetention = jobs.NewOpsOutboxEventsRetention(deps, jobs.OpsOutboxEventsRetentionConfig{
		Retention: time.Duration(cfg.OutboxRetention.RetentionDays) * 24 * time.Hour,
		Interval:  cfg.OutboxRetention.Interval,
	})

	tasks := jobs.OpsTasks(deps, options)
	if len(tasks) == 0 {
		logger.Info("ops_jobs_skipped", map[string]any{"reason": "no_tasks"})
		if redisClient != nil {
			_ = redisClient.Close()
		}
		return nil, nil
	}

	ctx, cancel := context.WithCancel(parent)
	runtime := &opsRuntime{
		cancel: cancel,
		wait:   &sync.WaitGroup{},
		redis:  redisClient,
		heavy:  heavy,
		logger: logger,
	}

	for _, task := range tasks {
		interval := task.Every
		if interval <= 0 {
			interval = time.Minute
		}
		run := task.Run
		name := task.Name
		heavy := task.Heavy
		// runRound 返回 false 表示该任务应退出（ctx 已取消）。
		// 重任务拿不到预算时**不等待**：本跳直接跳过，下一跳再试，避免周期性 ops
		// 排在其他任务后面把启动期与夜间批处理拖长。
		runRound := func() bool {
			if heavy {
				if !runtime.heavy.TryAcquire() {
					logger.Info("ops_job_budget_skipped", map[string]any{
						"task":   name,
						"reason": "heavy_budget_full",
						"slots":  runtime.heavy.Slots(),
					})
					return true
				}
				defer runtime.heavy.Release()
			}
			runOpsRound(ctx, logger, name, run)
			return ctx.Err() == nil
		}
		runtime.wait.Add(1)
		go func() {
			defer runtime.wait.Done()
			// 首轮立即执行：等一个完整间隔才动，会让重启后的恢复白等一分钟。
			if !runRound() {
				return
			}
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if !runRound() {
						return
					}
				}
			}
		}()
		logger.Info("ops_job_registered", map[string]any{
			"task":    name,
			"everyMs": interval.Milliseconds(),
			"heavy":   heavy,
		})
	}
	return runtime, nil
}

// replayCleanupBatchSize 与 replay.Store.CleanupExpired 的内部批大小一致（Node 的
// REPLAY_CLEANUP_BATCH_SIZE 也是 100）。
const replayCleanupBatchSize = 100

// opsRoundTimeout 是单轮执行的上限，与 jobs.Scheduler 的 defaultTaskTimeout 对齐（10m）。
//
// 少了这一层，一个卡住的探活（上游不响应且无客户端超时）会把该任务的 goroutine 连同 ticker
// 一起拖住：后续轮次全部跳过，而日志里只会看到「上一轮还没结束」。
//
// 是变量而非常量：用例要把它压到毫秒级，才能验「超时确实取消了任务 ctx」。
var opsRoundTimeout = 10 * time.Minute

// runOpsRound 执行一轮并把结果落日志；错误只降级不冒泡。
func runOpsRound(
	ctx context.Context,
	logger *logx.Logger,
	name string,
	run func(context.Context) (jobs.OpsOutcome, error),
) {
	startedAt := time.Now()
	// 单轮超时只收本轮：父 ctx 仍管进程退出，defer cancel 保证不泄漏定时器。
	roundCtx, cancel := context.WithTimeout(ctx, opsRoundTimeout)
	defer cancel()
	outcome, err := run(roundCtx)
	fields := map[string]any{
		"task":     name,
		"duration": time.Since(startedAt).Milliseconds(),
	}
	for key, value := range outcome.Fields {
		fields[key] = value
	}
	if outcome.Processed > 0 {
		fields["processed"] = outcome.Processed
	}
	if err != nil {
		fields["error"] = err.Error()
		// 超时是与普通失败不同的一类信号：前者说明任务体卡住（或没尊重 ctx），
		// 排查方向是「哪个下游不响应」，不是「任务逻辑错」。给日志一个可判别的字段。
		if errors.Is(err, context.DeadlineExceeded) {
			fields["timeout"] = true
		}
		logger.Warn("ops_job_round_failed", fields)
		return
	}
	logger.Info("ops_job_round_completed", fields)
}

// Stop 停止全部任务并等它们收尾（受退出总截止约束）。
//
// 取消后仍要等：正在跑的一轮可能刚写完探活结果，直接关连接池会把它带着一起消失。
// 等不到就返回错误（退出码非零），而不是静默地把在途轮次留在已关的池上。
func (r *opsRuntime) Stop(ctx context.Context) error {
	if r == nil || r.stopped {
		return nil
	}
	r.stopped = true
	r.cancel()

	waitCtx, cancelWait := context.WithTimeout(ctx, opsShutdownTimeout)
	defer cancelWait()
	done := make(chan struct{})
	go func() {
		r.wait.Wait()
		close(done)
	}()
	var waitErr error
	select {
	case <-done:
	case <-waitCtx.Done():
		waitErr = fmt.Errorf("ops 后台任务未在退出截止内停下: %w", waitCtx.Err())
		r.logger.Warn("ops_jobs_stop_timeout", map[string]any{
			"timeoutMs": opsShutdownTimeout.Milliseconds(),
			"error":     waitCtx.Err().Error(),
		})
	}
	if r.redis != nil {
		if err := r.redis.Close(); err != nil {
			r.logger.Warn("ops_jobs_redis_close_failed", map[string]any{"error": err.Error()})
		}
	}
	return waitErr
}

// Cancel 只发取消信号，不等收尾：退出序列先停写，再在总截止内等任务退出。
func (r *opsRuntime) Cancel() {
	if r == nil {
		return
	}
	r.cancel()
}
