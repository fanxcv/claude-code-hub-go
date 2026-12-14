package dataplane

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// TestPriceCacheMergesColdLoads 钉住价格缓存的同键冷读合并：
// 并发未命中只回源一次，且计费结果与逐次回源一致。
func TestPriceCacheMergesColdLoads(t *testing.T) {
	ctx := context.Background()
	reader := &gatedPriceReader{
		started: make(chan struct{}),
		release: make(chan struct{}),
		price:   requestedPrice,
	}
	resolver := newCostResolverWith(fakeCostSettings{source: "redirected"}, reader, &fakeCostGroups{}, nil)

	const callers = 16
	var waitGroup sync.WaitGroup
	for index := 0; index < callers; index++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			if data, ok := resolver.priceFor(ctx, "m"); !ok || len(data) == 0 {
				t.Error("冷读应返回价格")
			}
		}()
	}
	<-reader.started
	// 给其余调用者进入同键在途合并的时间。
	time.Sleep(20 * time.Millisecond)
	close(reader.release)
	waitGroup.Wait()

	if got := reader.calls.Load(); got != 1 {
		t.Fatalf("同键并发应只回源 1 次，实际 %d 次", got)
	}

	cost := resolver.resolve(ctx, costInput{RequestedModel: "m", RedirectedModel: "m", Usage: usageAt(1000, 500)})
	if cost == nil || cost.Total != "0.002" {
		t.Fatalf("缓存命中后应计费 0.002，得到 %+v", cost)
	}
	if got := reader.calls.Load(); got != 1 {
		t.Fatalf("第二次计费应命中缓存，实际回源 %d 次", got)
	}
}

// gatedPriceReader 让首次取价阻塞到测试放行，用来稳定复现并发冷读。
type gatedPriceReader struct {
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
	once    sync.Once
	price   string
}

func (g *gatedPriceReader) FindModelPrice(context.Context, string) (*store.ModelPrice, error) {
	g.calls.Add(1)
	g.once.Do(func() { close(g.started) })
	<-g.release
	return &store.ModelPrice{PriceData: json.RawMessage(g.price)}, nil
}

// TestPriceCacheNegativeEntriesAvoidRepeatLookups 钉住负缓存：
// 缺行只回源一次，且计费仍按「无价格」跳过，不因缓存形态变化而漂移。
func TestPriceCacheNegativeEntriesAvoidRepeatLookups(t *testing.T) {
	ctx := context.Background()
	prices := newSwitchablePrices(nil)
	resolver := newCostResolverWith(fakeCostSettings{source: "redirected"}, prices, &fakeCostGroups{}, nil)

	for attempt := 0; attempt < 3; attempt++ {
		if _, ok := resolver.priceFor(ctx, "missing"); ok {
			t.Fatalf("第 %d 次缺行查询不应返回价格", attempt+1)
		}
	}
	if calls := prices.callCount(); calls != 1 {
		t.Fatalf("负结果应缓存，实际回源 %d 次", calls)
	}

	if cost := resolver.resolve(ctx, costInput{
		RequestedModel: "missing", RedirectedModel: "missing", Usage: usageAt(1000, 500),
	}); cost != nil {
		t.Fatalf("无价格时不该计费，得到 %+v", cost)
	}
	if calls := prices.callCount(); calls != 1 {
		t.Fatalf("计费路径也应命中负缓存，实际回源 %d 次", calls)
	}
}

// TestPriceCacheByteBoundKeepsOversizedPriceOutOfCache 钉住字节上界：
// 超上界的合法大值不入缓存，但必须照常返回并参与计费。
func TestPriceCacheByteBoundKeepsOversizedPriceOutOfCache(t *testing.T) {
	ctx := context.Background()
	large := `{"input_cost_per_token":0.000001,"output_cost_per_token":0.000002,"padding":"` +
		strings.Repeat("x", priceCacheMaxBytes) + `"}`
	prices := newSwitchablePrices(map[string]string{"m": large})
	resolver := newCostResolverWith(fakeCostSettings{source: "redirected"}, prices, &fakeCostGroups{}, nil)
	input := costInput{RequestedModel: "m", RedirectedModel: "m", Usage: usageAt(1000, 500)}

	cost := resolver.resolve(ctx, input)
	if cost == nil || cost.Total != "0.002" {
		t.Fatalf("大价格必须照常计费，得到 %+v", cost)
	}
	if got := resolver.priceTTL.Size(); got != 0 {
		t.Fatalf("超上界的大值不应入缓存，Size = %d", got)
	}
	if got := resolver.priceTTL.Bytes(); got != 0 {
		t.Fatalf("超上界的大值不应占字节，Bytes = %d", got)
	}

	// 不入缓存只是回源：第二次仍拿到同一价格、同一计费结果。
	cost = resolver.resolve(ctx, input)
	if cost == nil || cost.Total != "0.002" {
		t.Fatalf("第二次仍应按大价格计费，得到 %+v", cost)
	}
	if calls := prices.callCount(); calls != 2 {
		t.Fatalf("大值不入缓存应回源 2 次，实际 %d 次", calls)
	}

	// 正常大小的价格能入缓存，且总量不超上界。
	prices.setPrice("small", requestedPrice)
	if _, ok := resolver.priceFor(ctx, "small"); !ok {
		t.Fatal("正常价格应命中")
	}
	if got := resolver.priceTTL.Bytes(); got > priceCacheMaxBytes {
		t.Fatalf("Bytes = %d，超过上界 %d", got, priceCacheMaxBytes)
	}
}

// TestGroupCacheKeepsMissUncached 钉住「分组缺行不写负缓存」：
// 命中只回源一次，缺行每次都要重新确认，避免新建分组被旧结论挡住。
func TestGroupCacheKeepsMissUncached(t *testing.T) {
	ctx := context.Background()
	groups := &countingGroups{byName: map[string]float64{"vip": 2}}
	resolver := newCostResolverWith(fakeCostSettings{source: "redirected"}, newSwitchablePrices(nil), groups, nil)

	for attempt := 0; attempt < 2; attempt++ {
		if got := resolver.groupMultiplier(ctx, "vip", "vip"); got == nil || *got != 2 {
			t.Fatalf("命中分组倍率应为 2，得到 %v", got)
		}
	}
	if calls := groups.calls.Load(); calls != 1 {
		t.Fatalf("命中结果应缓存，实际回源 %d 次", calls)
	}

	for attempt := 0; attempt < 2; attempt++ {
		if got := resolver.groupMultiplier(ctx, "missing", "missing"); got != nil {
			t.Fatalf("缺行应回落 nil（按 1 计），得到 %v", *got)
		}
	}
	if calls := groups.calls.Load(); calls != 3 {
		t.Fatalf("缺行不得写负缓存，两次缺行应各回源一次，实际总回源 %d 次", calls)
	}
}

// countingGroups 记录分组倍率查询次数。
type countingGroups struct {
	calls  atomic.Int32
	byName map[string]float64
}

func (g *countingGroups) FindGroupMultipliers(_ context.Context, names []string) (map[string]float64, error) {
	g.calls.Add(1)
	out := map[string]float64{}
	for _, name := range names {
		if value, ok := g.byName[name]; ok {
			out[name] = value
		}
	}
	return out, nil
}
