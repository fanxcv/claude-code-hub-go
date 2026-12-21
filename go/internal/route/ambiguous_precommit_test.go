package route

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type probeErrorRedis struct {
	*slowRateRedis
}

func (f *probeErrorRedis) Eval(context.Context, string, []string, ...any) *redis.Cmd {
	cmd := redis.NewCmd(context.Background())
	cmd.SetErr(errors.New("redis probe unavailable"))
	return cmd
}

func TestAmbiguousPrecommitProbeOnce(t *testing.T) {
	if !transientRejection(ReasonAmbiguousPrecommitCooldown) {
		t.Fatal("短暂歧义错误冷却不得永久驱逐前缀亲和绑定")
	}
	redisClient := &slowRateRedis{values: map[string]string{
		SlowRateCooldownKey("s1", 7, 1): AmbiguousPrecommitCooldownMarker,
	}}
	selector := newSlowRateSelector(t, redisClient, []Provider{slowRateProvider(1)})
	request := Request{Model: "m1", SessionID: "s1", KeyID: 7}

	result, err := selector.Select(context.Background(), request)
	if err != nil {
		t.Fatalf("首次探针选路失败: %v", err)
	}
	if result.Provider == nil || result.Provider.ID != 1 {
		t.Fatalf("首次探针应放行唯一候选，实得 %v", result.Provider)
	}
	record, ok := cooldownRecordOf(result.Context, 1)
	if !ok || record.Reason != ReasonNoAlternativeFailOpen {
		t.Fatalf("探针放行的过滤理由 = %+v（存在=%v），期望 %q", record, ok, ReasonNoAlternativeFailOpen)
	}
	probeKey := AmbiguousPrecommitProbeKey("s1", 7, 1)
	if probeKey == SlowRateCooldownKey("s1", 7, 1) {
		t.Fatal("探针租约键必须与 60 秒冷却键分开")
	}
	if redisClient.values[probeKey] != "1" {
		t.Fatalf("探针租约未写下: %v", redisClient.values)
	}
	if redisClient.probeTTL <= 0 || redisClient.probeTTL > 2*time.Second {
		t.Fatalf("探针租约 TTL = %v，期望不超过 2 秒", redisClient.probeTTL)
	}

	second, err := selector.Select(context.Background(), request)
	if err != nil {
		t.Fatalf("第二次选路不应返回错误: %v", err)
	}
	if second.Provider != nil {
		t.Fatalf("重复请求不得再次领取探针，实得 %v", second.Provider)
	}
	waiting, ok := cooldownRecordOf(second.Context, 1)
	if !ok || waiting.Reason != ReasonAmbiguousPrecommitCooldown {
		t.Fatalf("重复请求应保持冷却理由，实得 %+v（存在=%v）", waiting, ok)
	}
	redisClient.mu.Lock()
	delete(redisClient.values, probeKey)
	redisClient.values[SlowRateCooldownKey("s1", 7, 1)] = "42"
	redisClient.mu.Unlock()
	reader := NewSlowRateReader(SlowRateOptions{Redis: redisClient})
	if reader.ClaimAmbiguousPrecommitProbe(context.Background(), "s1", 7, 1) {
		t.Fatal("读取冷却快照后若变为硬故障，探针不得穿透新的冷却")
	}
}

func TestAmbiguousPrecommitProbeConcurrentClaim(t *testing.T) {
	redisClient := &slowRateRedis{values: map[string]string{
		SlowRateCooldownKey("s1", 7, 1): AmbiguousPrecommitCooldownMarker,
	}}
	reader := NewSlowRateReader(SlowRateOptions{Redis: redisClient})
	var winners atomic.Int32
	var group sync.WaitGroup
	for i := 0; i < 8; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			if reader.ClaimAmbiguousPrecommitProbe(context.Background(), "s1", 7, 1) {
				winners.Add(1)
			}
		}()
	}
	group.Wait()
	if got := winners.Load(); got != 1 {
		t.Fatalf("并发领取成功次数 = %d，期望 1", got)
	}
}

func TestAmbiguousPrecommitProbeSkipsWhenHealthyAlternate(t *testing.T) {
	redisClient := &slowRateRedis{values: map[string]string{
		SlowRateCooldownKey("s1", 7, 1): AmbiguousPrecommitCooldownMarker,
	}}
	selector := newSlowRateSelector(t, redisClient, []Provider{slowRateProvider(1), slowRateProvider(2)})
	result, err := selector.Select(context.Background(), Request{Model: "m1", SessionID: "s1", KeyID: 7})
	if err != nil {
		t.Fatalf("选路失败: %v", err)
	}
	if result.Provider == nil || result.Provider.ID != 2 {
		t.Fatalf("有健康备选时应直接选择备选，实得 %v", result.Provider)
	}
	record, ok := cooldownRecordOf(result.Context, 1)
	if !ok || record.Reason != ReasonAmbiguousPrecommitCooldown {
		t.Fatalf("有健康备选时不得改写为探针理由，实得 %+v（存在=%v）", record, ok)
	}
	if _, exists := redisClient.values[AmbiguousPrecommitProbeKey("s1", 7, 1)]; exists {
		t.Fatal("有健康备选时不得领取探针")
	}
}

func TestAmbiguousPrecommitProbeDoesNotSoftenHardFault(t *testing.T) {
	redisClient := &slowRateRedis{values: map[string]string{
		SlowRateCooldownKey("s1", 7, 1): "42",
	}}
	selector := newSlowRateSelector(t, redisClient, []Provider{slowRateProvider(1)})
	result, err := selector.Select(context.Background(), Request{Model: "m1", SessionID: "s1", KeyID: 7})
	if err != nil {
		t.Fatalf("选路失败: %v", err)
	}
	if result.Provider != nil {
		t.Fatalf("普通故障冷却不得因探针逻辑放行，实得 %v", result.Provider)
	}
	if _, exists := redisClient.values[AmbiguousPrecommitProbeKey("s1", 7, 1)]; exists {
		t.Fatal("普通故障冷却不得领取探针")
	}
}

func TestAmbiguousPrecommitProbeFailsClosedOnRedisError(t *testing.T) {
	redisClient := &probeErrorRedis{slowRateRedis: &slowRateRedis{values: map[string]string{
		SlowRateCooldownKey("s1", 7, 1): AmbiguousPrecommitCooldownMarker,
	}}}
	selector := newSlowRateSelector(t, redisClient, []Provider{slowRateProvider(1)})
	result, err := selector.Select(context.Background(), Request{Model: "m1", SessionID: "s1", KeyID: 7})
	if err != nil {
		t.Fatalf("选路失败: %v", err)
	}
	if result.Provider != nil {
		t.Fatalf("探针租约领取失败必须 fail-closed，实得 %v", result.Provider)
	}
}

func TestAmbiguousPrecommitProbeSkippedWhenSoftFallbackExists(t *testing.T) {
	redisClient := &slowRateRedis{values: map[string]string{
		SlowRateCooldownKey("s1", 7, 1): AmbiguousPrecommitCooldownMarker,
		SlowRateCooldownKey("s1", 7, 2): UpstreamStreamCutCooldownMarker,
	}}
	selector := newSlowRateSelector(t, redisClient, []Provider{slowRateProvider(1), slowRateProvider(2)})
	result, err := selector.Select(context.Background(), Request{Model: "m1", SessionID: "s1", KeyID: 7})
	if err != nil {
		t.Fatalf("选路失败: %v", err)
	}
	if result.Provider == nil || result.Provider.ID != 2 {
		t.Fatalf("已有软信号回退时应选回退渠道，实得 %v", result.Provider)
	}
	if _, exists := redisClient.values[AmbiguousPrecommitProbeKey("s1", 7, 1)]; exists {
		t.Fatal("已有软信号回退时不得领取未分类预提交探针")
	}
}
