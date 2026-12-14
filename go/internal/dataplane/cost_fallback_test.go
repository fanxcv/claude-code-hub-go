package dataplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
	"github.com/fanxcv/claude-code-hub-go/go/internal/terminal"
)

const (
	// requestedPrice / redirectedPrice 是主备两个模型的不同单价：
	// 用量 1000 输入 + 500 输出时分别得到 0.002 与 0.004。
	requestedPrice  = `{"input_cost_per_token":0.000001,"output_cost_per_token":0.000002}`
	redirectedPrice = `{"input_cost_per_token":0.000002,"output_cost_per_token":0.000004}`
)

// switchableSettings 让同一 resolver 的设置读取在测试阶段间切换。
type switchableSettings struct {
	mu       sync.Mutex
	settings store.SystemSettings
	err      error
}

func (s *switchableSettings) set(settings store.SystemSettings, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settings = settings
	s.err = err
}

func (s *switchableSettings) FindSystemSettings(context.Context) (*store.SystemSettings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return nil, s.err
	}
	settings := s.settings
	return &settings, nil
}

// switchablePrices 按模型切换价格、合法缺行与查询故障。
type switchablePrices struct {
	mu      sync.Mutex
	byModel map[string]string
	err     map[string]error
	calls   int
}

func newSwitchablePrices(byModel map[string]string) *switchablePrices {
	return &switchablePrices{byModel: byModel, err: map[string]error{}}
}

func (p *switchablePrices) setPrice(model, raw string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.byModel[model] = raw
}

func (p *switchablePrices) setFail(model string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.err[model] = err
}

func (p *switchablePrices) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *switchablePrices) FindModelPrice(_ context.Context, model string) (*store.ModelPrice, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if err := p.err[model]; err != nil {
		return nil, err
	}
	raw, ok := p.byModel[model]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &store.ModelPrice{ModelName: model, PriceData: json.RawMessage(raw)}, nil
}

// secretFailingGroups 让分组取数带一个可检索的敏感串，供脱敏断言。
type secretFailingGroups struct{}

func (secretFailingGroups) FindGroupMultipliers(context.Context, []string) (map[string]float64, error) {
	return nil, errors.New("group secret failure")
}

// TestCostFallbackRecovery 钉住故障与合法缺值分开处理后的取价行为：
// 真失败不缓存、恢复后立即重试；无行是合法缺值，按负缓存并回落备选。
func TestCostFallbackRecovery(t *testing.T) {
	ctx := context.Background()

	t.Run("价格故障不缓存，恢复后立即按同一模型计费", func(t *testing.T) {
		prices := newSwitchablePrices(map[string]string{"m": requestedPrice})
		resolver := newCostResolverWith(fakeCostSettings{source: "redirected"}, prices, &fakeCostGroups{}, nil)
		input := costInput{RequestedModel: "m", RedirectedModel: "m", Usage: usageAt(1000, 500)}

		prices.setFail("m", errors.New("db down"))
		if cost := resolver.resolve(ctx, input); cost != nil {
			t.Fatalf("取价失败时不该计费，得到 %+v", cost)
		}
		if calls := prices.callCount(); calls != 1 {
			t.Fatalf("首次失败应回源 1 次，实际 %d 次", calls)
		}

		prices.setFail("m", nil)
		cost := resolver.resolve(ctx, input)
		if cost == nil || cost.Total != "0.002" {
			t.Fatalf("恢复后应计费 0.002，得到 %+v", cost)
		}
		if calls := prices.callCount(); calls != 2 {
			t.Fatalf("失败不得写缓存，恢复后应再回源 1 次，实际 %d 次", calls)
		}
		if cost := resolver.resolve(ctx, input); cost == nil {
			t.Fatal("成功结果应写缓存")
		}
		if calls := prices.callCount(); calls != 2 {
			t.Fatalf("成功结果应命中缓存，实际回源 %d 次", calls)
		}
	})

	t.Run("合法缺值回落备选并写负缓存", func(t *testing.T) {
		prices := newSwitchablePrices(map[string]string{"requested": requestedPrice})
		resolver := newCostResolverWith(fakeCostSettings{source: "redirected"}, prices, &fakeCostGroups{}, nil)
		input := costInput{RequestedModel: "requested", RedirectedModel: "redirected", Usage: usageAt(1000, 500)}

		cost := resolver.resolve(ctx, input)
		if cost == nil || cost.Total != "0.002" {
			t.Fatalf("主模型缺行时应回落备选并计费 0.002，得到 %+v", cost)
		}
		if calls := prices.callCount(); calls != 2 {
			t.Fatalf("主模型缺行 + 备选命中应回源 2 次，实际 %d 次", calls)
		}
		if cost := resolver.resolve(ctx, input); cost == nil {
			t.Fatal("第二次仍应按备选价格计费")
		}
		if calls := prices.callCount(); calls != 2 {
			t.Fatalf("主备两条结论都应缓存，实际回源 %d 次", calls)
		}
	})

	t.Run("主备异价各按自己的基准", func(t *testing.T) {
		cases := []struct {
			source string
			want   string
		}{
			{"redirected", "0.004"},
			{"original", "0.002"},
		}
		for _, testCase := range cases {
			prices := newSwitchablePrices(map[string]string{
				"requested": requestedPrice, "redirected": redirectedPrice,
			})
			resolver := newCostResolverWith(fakeCostSettings{source: testCase.source}, prices, &fakeCostGroups{}, nil)
			cost := resolver.resolve(ctx, costInput{
				RequestedModel: "requested", RedirectedModel: "redirected", Usage: usageAt(1000, 500),
			})
			if cost == nil || cost.Total != testCase.want {
				t.Fatalf("%s 基准应为 %s，得到 %+v", testCase.source, testCase.want, cost)
			}
		}
	})

	t.Run("分组倍率 0 不等于按 1 计", func(t *testing.T) {
		prices := newSwitchablePrices(map[string]string{"m": requestedPrice})
		groups := &fakeCostGroups{byName: map[string]float64{"free": 0}}
		resolver := newCostResolverWith(fakeCostSettings{source: "redirected"}, prices, groups, nil)

		free := resolver.resolve(ctx, costInput{
			RequestedModel: "m", RedirectedModel: "m", Usage: usageAt(1000, 500),
			ProviderGroupTag: "free", UserGroup: "free",
		})
		if free == nil || free.Total != "0" {
			t.Fatalf("0 倍率应免费，得到 %+v", free)
		}
		var breakdown terminal.StoredCostBreakdown
		if err := json.Unmarshal(free.Breakdown, &breakdown); err != nil {
			t.Fatalf("成本明细不是合法 JSON: %v", err)
		}
		if breakdown.GroupMultiplier != 0 {
			t.Fatalf("明细分组倍率 = %v，期望 0", breakdown.GroupMultiplier)
		}

		noIntersection := resolver.resolve(ctx, costInput{
			RequestedModel: "m", RedirectedModel: "m", Usage: usageAt(1000, 500),
			ProviderGroupTag: "vip", UserGroup: "vip",
		})
		if noIntersection == nil || noIntersection.Total != "0.002" {
			t.Fatalf("无倍率分组应按 1 计，得到 %+v", noIntersection)
		}
	})

	t.Run("设置故障用默认策略，恢复后开关生效", func(t *testing.T) {
		settings := &switchableSettings{}
		prices := newSwitchablePrices(map[string]string{"m": requestedPrice})
		resolver := newCostResolverWith(settings, prices, &fakeCostGroups{}, nil)
		input := costInput{RequestedModel: "m", RedirectedModel: "m", StatusCode: 500, Usage: usageAt(1000, 500)}

		settings.set(store.SystemSettings{}, errors.New("db down"))
		if cost := resolver.resolve(ctx, input); cost != nil {
			t.Fatalf("设置读不到时非成功请求不应计费，得到 %+v", cost)
		}
		// 故障默认值按原 TTL 保存；删键模拟 TTL 到期后仍失败。
		resolver.source.Delete(billingSourceKey)
		if cost := resolver.resolve(ctx, input); cost != nil {
			t.Fatalf("设置仍失败时非成功请求不应计费，得到 %+v", cost)
		}

		settings.set(store.SystemSettings{
			BillingModelSource:        "redirected",
			BillNonSuccessfulRequests: true,
		}, nil)
		resolver.source.Delete(billingSourceKey)
		if cost := resolver.resolve(ctx, input); cost == nil {
			t.Fatal("设置恢复后非成功请求应按开关计费")
		}
	})
}

// TestCostFallbackWarnings 钉住告警口径：按原因独立限频、跨窗口恢复、字段脱敏，合法缺值不告警。
func TestCostFallbackWarnings(t *testing.T) {
	ctx := context.Background()

	t.Run("三个原因各自限频且互不压制", func(t *testing.T) {
		var output bytes.Buffer
		settings := &switchableSettings{}
		settings.set(store.SystemSettings{}, errors.New("settings secret failure"))
		prices := newSwitchablePrices(map[string]string{"healthy": requestedPrice})
		prices.setFail("secret-model", errors.New("price secret failure"))
		resolver := newCostResolverWith(settings, prices, secretFailingGroups{}, logx.New(&output))
		clock := time.Unix(1_700_000_000, 0)
		resolver.now = func() time.Time { return clock }

		brokenInput := costInput{
			RequestedModel: "secret-model", RedirectedModel: "secret-model",
			Usage: usageAt(1000, 500), ProviderGroupTag: "secret-group", UserGroup: "secret-group",
		}
		healthyInput := costInput{
			RequestedModel: "healthy", RedirectedModel: "healthy",
			Usage: usageAt(1000, 500), ProviderGroupTag: "secret-group", UserGroup: "secret-group",
		}

		resolver.resolve(ctx, brokenInput)  // 设置失败 + 取价失败
		resolver.resolve(ctx, healthyInput) // 设置命中默认值 + 分组失败
		counts := warningEventCounts(t, output.String())
		for _, event := range []string{
			"dataplane.billing_source_lookup_failed",
			"dataplane.model_price_lookup_failed",
			"dataplane.group_multiplier_lookup_failed",
		} {
			if counts[event] != 1 {
				t.Fatalf("%s = %d 条，期望 1 条（各自独立限频）", event, counts[event])
			}
		}

		// 同一窗口第二批：三条都被压制。
		resolver.resolve(ctx, brokenInput)
		resolver.resolve(ctx, healthyInput)
		counts = warningEventCounts(t, output.String())
		for event, count := range counts {
			if count != 1 {
				t.Fatalf("同窗口 %s 应仍为 1 条，实际 %d 条", event, count)
			}
		}

		// 跨窗口恢复：三个原因各再放行一条。
		clock = clock.Add(time.Minute)
		resolver.source.Delete(billingSourceKey)
		resolver.resolve(ctx, brokenInput)
		resolver.resolve(ctx, healthyInput)
		counts = warningEventCounts(t, output.String())
		for _, event := range []string{
			"dataplane.billing_source_lookup_failed",
			"dataplane.model_price_lookup_failed",
			"dataplane.group_multiplier_lookup_failed",
		} {
			if counts[event] != 2 {
				t.Fatalf("跨窗口 %s = %d 条，期望 2 条", event, counts[event])
			}
		}

		if strings.Contains(output.String(), "secret") {
			t.Fatalf("告警不得带原始错误、模型或分组名：%s", output.String())
		}
	})

	t.Run("合法缺值不告警", func(t *testing.T) {
		var output bytes.Buffer
		prices := newSwitchablePrices(map[string]string{"fallback": requestedPrice})
		resolver := newCostResolverWith(fakeCostSettings{source: "redirected"}, prices, &fakeCostGroups{}, logx.New(&output))
		cost := resolver.resolve(ctx, costInput{
			RequestedModel: "fallback", RedirectedModel: "missing", Usage: usageAt(1000, 500),
		})
		if cost == nil {
			t.Fatal("主模型缺行时应回落备选并计费")
		}
		if counts := warningEventCounts(t, output.String()); len(counts) != 0 {
			t.Fatalf("合法缺值不应产生失败告警，收到 %v", counts)
		}
	})

	t.Run("并发同原因只放行一条且只回源一次", func(t *testing.T) {
		var output bytes.Buffer
		prices := newBlockingFailurePrices()
		resolver := newCostResolverWith(fakeCostSettings{source: "redirected"}, prices, &fakeCostGroups{}, logx.New(&output))

		const callers = 16
		var waitGroup sync.WaitGroup
		for index := 0; index < callers; index++ {
			waitGroup.Add(1)
			go func() {
				defer waitGroup.Done()
				if _, ok := resolver.priceFor(ctx, "m"); ok {
					t.Error("取价失败不应返回价格")
				}
			}()
		}
		<-prices.started
		// 给其余调用者进入同键在途合并的时间。
		time.Sleep(20 * time.Millisecond)
		close(prices.release)
		waitGroup.Wait()

		if got := prices.calls.Load(); got != 1 {
			t.Fatalf("同键并发应只回源 1 次，实际 %d 次", got)
		}
		if got := warningEventCounts(t, output.String())["dataplane.model_price_lookup_failed"]; got != 1 {
			t.Fatalf("并发失败应只告警 1 条，实际 %d 条", got)
		}
	})
}

// blockingFailurePrices 让首次取价阻塞，直到测试放行，用来稳定复现同键并发冷读。
type blockingFailurePrices struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingFailurePrices() *blockingFailurePrices {
	return &blockingFailurePrices{started: make(chan struct{}), release: make(chan struct{})}
}

func (p *blockingFailurePrices) FindModelPrice(context.Context, string) (*store.ModelPrice, error) {
	p.calls.Add(1)
	p.once.Do(func() { close(p.started) })
	<-p.release
	return nil, errors.New("db down")
}

// warningEventCounts 数出 JSON 日志里每个 warn 事件的行数。
func warningEventCounts(t *testing.T, output string) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if line == "" {
			continue
		}
		var record struct {
			Level string `json:"level"`
			Event string `json:"event"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("日志行不是合法 JSON: %v (%q)", err, line)
		}
		if record.Level == string(logx.LevelWarn) {
			counts[record.Event]++
		}
	}
	return counts
}
