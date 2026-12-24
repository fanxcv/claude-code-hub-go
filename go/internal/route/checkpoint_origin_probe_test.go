package route

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/redis/go-redis/v9"
)

// checkpointProbeRedis 覆盖检查点恢复探针用例所需的 Redis 命令：
// 熔断状态的 HGetAll（含 pipeline）与探针租约的 SetNX。
type checkpointProbeRedis struct {
	redis.UniversalClient
	hashes map[string]map[string]string
	values map[string]string
}

func (f *checkpointProbeRedis) Pipelined(_ context.Context, fn func(redis.Pipeliner) error) ([]redis.Cmder, error) {
	if err := fn(&checkpointProbePipeline{client: f}); err != nil {
		return nil, err
	}
	return nil, nil
}

type checkpointProbePipeline struct {
	redis.Pipeliner
	client *checkpointProbeRedis
}

func (p *checkpointProbePipeline) HGetAll(_ context.Context, key string) *redis.MapStringStringCmd {
	cmd := redis.NewMapStringStringCmd(context.Background())
	cmd.SetVal(p.client.hashes[key])
	return cmd
}

func (f *checkpointProbeRedis) SetNX(_ context.Context, key string, value any, _ time.Duration) *redis.BoolCmd {
	cmd := redis.NewBoolCmd(context.Background())
	if f.values == nil {
		f.values = map[string]string{}
	}
	if _, exists := f.values[key]; exists {
		cmd.SetVal(false)
		return cmd
	}
	text, _ := value.(string)
	f.values[key] = text
	cmd.SetVal(true)
	return cmd
}

var checkpointProbeNow = time.Date(2026, 12, 24, 3, 15, 0, 0, time.UTC)

// newCheckpointProbeSelector 造带熔断读面的选器；原签发方的熔断开闸状态由 client 给出。
func newCheckpointProbeSelector(t *testing.T, client redis.UniversalClient, providers []Provider) *Selector {
	t.Helper()
	source := &stubSource{providers: providers, byID: map[int64]Provider{}}
	for _, provider := range providers {
		source.byID[provider.ID] = provider
	}
	return NewSelector(Options{
		Source:   source,
		Health:   NewHealthReader(HealthOptions{Redis: client, Now: func() time.Time { return checkpointProbeNow }}),
		SlowRate: NewSlowRateReader(SlowRateOptions{Redis: client}),
		Rand:     func() float64 { return 0 },
	})
}

func circuitOpenClient(providerID int64) *checkpointProbeRedis {
	return &checkpointProbeRedis{hashes: map[string]map[string]string{
		providerStateKey(providerID): {
			"circuitState":     "open",
			"circuitOpenUntil": strconv.FormatInt(checkpointProbeNow.Add(5*time.Minute).UnixMilli(), 10),
		},
	}}
}

func TestCheckpointOriginProbeRestoresTemporarilyExcludedOrigin(t *testing.T) {
	client := circuitOpenClient(7)
	selector := newCheckpointProbeSelector(t, client, []Provider{
		baseProvider(7, convert.ProviderClaude),
		baseProvider(8, convert.ProviderClaude),
	})
	request := Request{
		Model:            "m1",
		ProviderFilter:   func(p Provider) bool { return p.ID == 7 },
		CheckpointOrigin: 7,
	}

	first, err := selector.Select(context.Background(), request)
	if err != nil {
		t.Fatalf("首次探针选路失败: %v", err)
	}
	if first.Provider == nil || first.Provider.ID != 7 {
		t.Fatalf("探针应放回被熔断剔除的唯一候选，实得 %v", first.Provider)
	}
	record, ok := cooldownRecordOf(first.Context, 7)
	if !ok || record.Reason != ReasonNoAlternativeFailOpen {
		t.Fatalf("探针放行的过滤理由 = %+v（存在=%v），期望 %q", record, ok, ReasonNoAlternativeFailOpen)
	}
	if client.values[CheckpointOriginProbeKey(7)] != "1" {
		t.Fatalf("探针租约未写下: %v", client.values)
	}

	second, err := selector.Select(context.Background(), request)
	if err != nil {
		t.Fatalf("第二次选路不应返回错误: %v", err)
	}
	if second.Provider != nil {
		t.Fatalf("探针租约期内不得再次放行，实得 %v", second.Provider)
	}
	waiting, ok := cooldownRecordOf(second.Context, 7)
	if !ok || waiting.Reason != ReasonCircuitOpen {
		t.Fatalf("未领取到探针时应保持熔断理由，实得 %+v（存在=%v）", waiting, ok)
	}
}

func TestCheckpointOriginProbeRequiresPinnedOrigin(t *testing.T) {
	client := circuitOpenClient(7)
	selector := newCheckpointProbeSelector(t, client, []Provider{baseProvider(7, convert.ProviderClaude)})
	result, err := selector.Select(context.Background(), Request{
		Model:          "m1",
		ProviderFilter: func(p Provider) bool { return p.ID == 7 },
	})
	if err != nil {
		t.Fatalf("选路失败: %v", err)
	}
	if result.Provider != nil {
		t.Fatalf("未声明检查点锁定时不得放行被熔断的候选，实得 %v", result.Provider)
	}
	if _, exists := client.values[CheckpointOriginProbeKey(7)]; exists {
		t.Fatal("未声明检查点锁定时不得领取探针")
	}
}

func TestCheckpointOriginProbeSkipsPermanentRejection(t *testing.T) {
	client := circuitOpenClient(7)
	origin := baseProvider(7, convert.ProviderClaude)
	origin.IsEnabled = false
	selector := newCheckpointProbeSelector(t, client, []Provider{
		origin,
		baseProvider(8, convert.ProviderClaude),
	})
	result, err := selector.Select(context.Background(), Request{
		Model:            "m1",
		ProviderFilter:   func(p Provider) bool { return p.ID == 7 },
		CheckpointOrigin: 7,
	})
	if err != nil {
		t.Fatalf("选路失败: %v", err)
	}
	if result.Provider != nil {
		t.Fatalf("永久性剔除不得因探针放行，实得 %v", result.Provider)
	}
	if _, exists := client.values[CheckpointOriginProbeKey(7)]; exists {
		t.Fatal("永久性剔除不得领取探针")
	}
}

func TestCheckpointOriginProbeSkipsWhenHealthyAlternateExists(t *testing.T) {
	client := circuitOpenClient(7)
	selector := newCheckpointProbeSelector(t, client, []Provider{
		baseProvider(7, convert.ProviderClaude),
		baseProvider(8, convert.ProviderClaude),
	})
	result, err := selector.Select(context.Background(), Request{
		Model:            "m1",
		CheckpointOrigin: 7,
	})
	if err != nil {
		t.Fatalf("选路失败: %v", err)
	}
	if result.Provider == nil || result.Provider.ID != 8 {
		t.Fatalf("有健康备选时应选备选而非探针，实得 %v", result.Provider)
	}
	if _, exists := client.values[CheckpointOriginProbeKey(7)]; exists {
		t.Fatal("有健康备选时不得领取探针")
	}
}
