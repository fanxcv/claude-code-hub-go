package route

import (
	"context"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
)

// modelUnavailableTestClock 返回可推进的假时钟（到期验证不 sleep）。
type modelUnavailableTestClock struct{ now time.Time }

func (c *modelUnavailableTestClock) Now() time.Time { return c.now }

func modelUnavailableSelector(t *testing.T, clock *modelUnavailableTestClock) (*Selector, *ModelUnavailableHints) {
	t.Helper()
	p7 := baseProvider(7, convert.ProviderClaude)
	p8 := baseProvider(8, convert.ProviderClaude)
	hints := NewModelUnavailableHints(clock.Now)
	selector := NewSelector(Options{
		Source:           &stubSource{providers: []Provider{p7, p8}, byID: map[int64]Provider{7: p7, 8: p8}},
		ModelUnavailable: hints,
		Rand:             (&scriptedRand{values: []float64{0}}).next,
	})
	return selector, hints
}

// TestModelUnavailableSoftYieldsWithinScopeAndExpires 钉住主线：命中提示的家在有替代时让开，
// 其他 key/模型不受影响，TTL 到期后自动恢复。
func TestModelUnavailableSoftYieldsWithinScopeAndExpires(t *testing.T) {
	clock := &modelUnavailableTestClock{now: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)}
	selector, hints := modelUnavailableSelector(t, clock)
	scope := ModelUnavailableScope{KeyID: 42, Format: convert.FormatClaude, Model: "m"}
	hints.MarkUnavailable(scope, 7)

	request := Request{Model: "m", Format: convert.FormatClaude, KeyID: 42}
	result, err := selector.Select(context.Background(), request)
	if err != nil {
		t.Fatalf("选路失败: %v", err)
	}
	if result.Provider == nil || result.Provider.ID != 8 {
		t.Fatalf("命中提示时应让开 7 选 8，实际 %+v", result.Provider)
	}
	if got := reasonOf(t, result.Context, 7); got != ReasonUpstreamModelUnavailable {
		t.Errorf("被让开的家应留临时原因 %q，实际 %q", ReasonUpstreamModelUnavailable, got)
	}

	for _, other := range []Request{
		{Model: "m", Format: convert.FormatClaude, KeyID: 43},
		{Model: "m2", Format: convert.FormatClaude, KeyID: 42},
	} {
		result, err = selector.Select(context.Background(), other)
		if err != nil {
			t.Fatalf("其他维度选路失败: %v", err)
		}
		if result.Provider == nil || result.Provider.ID != 7 {
			t.Fatalf("提示只应隔离命中维度，%+v 不该让开 7", other)
		}
		if got := filteredReasonOrEmpty(result.Context, 7); got != "" {
			t.Errorf("未命中维度不应产生过滤理由，实际 %q", got)
		}
	}

	clock.now = clock.now.Add(modelUnavailableTTL + time.Second)
	result, err = selector.Select(context.Background(), request)
	if err != nil {
		t.Fatalf("到期后选路失败: %v", err)
	}
	if result.Provider == nil || result.Provider.ID != 7 {
		t.Fatalf("提示到期后应恢复 7，实际 %+v", result.Provider)
	}
	if got := filteredReasonOrEmpty(result.Context, 7); got != "" {
		t.Errorf("到期后不应继续留过滤理由，实际 %q", got)
	}
}

// TestModelUnavailableFailsOpenWithoutAlternative 钉住 fail-open：唯一候选、签发方锁定、
// 全部候选命中时都必须回到合法候选，不能把唯一可用渠道排光。
func TestModelUnavailableFailsOpenWithoutAlternative(t *testing.T) {
	scope := ModelUnavailableScope{KeyID: 42, Format: convert.FormatClaude, Model: "m"}
	request := Request{Model: "m", Format: convert.FormatClaude, KeyID: 42}

	t.Run("only candidate", func(t *testing.T) {
		clock := &modelUnavailableTestClock{now: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)}
		provider := baseProvider(7, convert.ProviderClaude)
		hints := NewModelUnavailableHints(clock.Now)
		hints.MarkUnavailable(scope, 7)
		selector := NewSelector(Options{
			Source:           &stubSource{providers: []Provider{provider}, byID: map[int64]Provider{7: provider}},
			ModelUnavailable: hints,
		})
		result, err := selector.Select(context.Background(), request)
		if err != nil {
			t.Fatalf("选路失败: %v", err)
		}
		if result.Provider == nil || result.Provider.ID != 7 {
			t.Fatalf("唯一候选必须 fail-open，实际 %+v", result.Provider)
		}
		if got := filteredReasonOrEmpty(result.Context, 7); got != "" {
			t.Errorf("fail-open 不应留下让位理由，实际 %q", got)
		}
	})

	t.Run("issuer locked", func(t *testing.T) {
		clock := &modelUnavailableTestClock{now: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)}
		selector, hints := modelUnavailableSelector(t, clock)
		hints.MarkUnavailable(scope, 7)
		locked := request
		locked.ProviderFilter = func(provider Provider) bool { return provider.ID == 7 }
		result, err := selector.Select(context.Background(), locked)
		if err != nil {
			t.Fatalf("选路失败: %v", err)
		}
		if result.Provider == nil || result.Provider.ID != 7 {
			t.Fatalf("签发方锁定时必须 fail-open 回签发方，实际 %+v", result.Provider)
		}
	})

	t.Run("all hinted", func(t *testing.T) {
		clock := &modelUnavailableTestClock{now: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)}
		selector, hints := modelUnavailableSelector(t, clock)
		hints.MarkUnavailable(scope, 7)
		hints.MarkUnavailable(scope, 8)
		result, err := selector.Select(context.Background(), request)
		if err != nil {
			t.Fatalf("选路失败: %v", err)
		}
		if result.Provider == nil {
			t.Fatal("全部命中时必须有候选（fail-open）")
		}
		for _, provider := range []int64{7, 8} {
			if got := filteredReasonOrEmpty(result.Context, provider); got != "" {
				t.Errorf("全部命中时 %d 不应被剔除，实际理由 %q", provider, got)
			}
		}
	})
}

// TestModelUnavailableSkipsSessionBinding 钉住会话绑定不得绕过提示：绑定命中但该家有提示时
// 换备用，且绑定因临时原因保留（BypassTransient）。
func TestModelUnavailableSkipsSessionBinding(t *testing.T) {
	clock := &modelUnavailableTestClock{now: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)}
	selector, hints := modelUnavailableSelector(t, clock)
	selector.opts.Affinity = NewAffinityStore(AffinityOptions{Window: 8})
	scope := ModelUnavailableScope{KeyID: 42, Format: convert.FormatClaude, Model: "m"}
	hints.MarkUnavailable(scope, 7)

	request := sessionBindingRequest(7)
	request.KeyID = 42
	result, err := selector.Select(context.Background(), request)
	if err != nil {
		t.Fatalf("选路失败: %v", err)
	}
	if result.Provider == nil || result.Provider.ID != 8 {
		t.Fatalf("会话绑定命中提示家时应换备用 8，实际 %+v", result.Provider)
	}
	if result.SessionBindingBypass != SessionBindingBypassTransient {
		t.Errorf("绑定应因临时原因保留，实际 %v", result.SessionBindingBypass)
	}
}

// TestModelUnavailableSkipsPrefixAffinity 钉住前缀亲和同样不得绕过提示：提名被软让位后
// 回落加权随机，写回事实标记临时以保留原 tip 绑定。
func TestModelUnavailableSkipsPrefixAffinity(t *testing.T) {
	clock := &modelUnavailableTestClock{now: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)}
	selector, hints := modelUnavailableSelector(t, clock)
	selector.opts.Affinity = NewAffinityStore(AffinityOptions{Window: 8})
	request, _ := affinityNominationRequest(t)
	scope := ModelUnavailableScope{KeyID: request.KeyID, Format: request.Format, Model: request.Model}
	hints.MarkUnavailable(scope, 7)

	result, err := selector.Select(context.Background(), request)
	if err != nil {
		t.Fatalf("选路失败: %v", err)
	}
	if result.Provider == nil || result.Provider.ID != 8 {
		t.Fatalf("亲和提名命中提示家时应回落备用 8，实际 %+v", result.Provider)
	}
	if result.Method != MethodWeightedRandom {
		t.Errorf("软让位后应为加权随机，实际 %q", result.Method)
	}
	if result.AffinityWriteback == nil || result.AffinityWriteback.Bypass != AffinityBypassTransient {
		t.Errorf("写回事实应标记临时以保留绑定，实际 %+v", result.AffinityWriteback)
	}
}

// TestModelUnavailableHintsStayBounded 钉住常驻表的两道上限（维度数与单维度渠道数）。
func TestModelUnavailableHintsStayBounded(t *testing.T) {
	hints := NewModelUnavailableHints(nil)
	hints.maxScopes = 2
	hints.maxProviders = 1
	scopeA := ModelUnavailableScope{KeyID: 1, Format: convert.FormatClaude, Model: "a"}
	scopeB := ModelUnavailableScope{KeyID: 2, Format: convert.FormatClaude, Model: "b"}
	scopeC := ModelUnavailableScope{KeyID: 3, Format: convert.FormatClaude, Model: "c"}

	hints.MarkUnavailable(scopeA, 1)
	hints.MarkUnavailable(scopeA, 2)
	if active := hints.UnavailableProviders(scopeA); len(active) != 1 || !active[2] {
		t.Fatalf("单维度渠道数应封顶并保留最新一家，实际 %v", active)
	}
	hints.MarkUnavailable(scopeB, 3)
	hints.MarkUnavailable(scopeC, 4)
	if len(hints.scopes) > hints.maxScopes {
		t.Fatalf("维度数应封顶 %d，实际 %d", hints.maxScopes, len(hints.scopes))
	}
}
