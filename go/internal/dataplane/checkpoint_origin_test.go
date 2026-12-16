package dataplane

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
)

const checkpointTestClientKey = "checkpoint-client-key"

type checkpointTestSource struct {
	mu        sync.RWMutex
	providers []route.Provider
}

func (s *checkpointTestSource) set(providers ...route.Provider) {
	s.mu.Lock()
	s.providers = append([]route.Provider(nil), providers...)
	s.mu.Unlock()
}

func (s *checkpointTestSource) Providers(context.Context) ([]route.Provider, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]route.Provider(nil), s.providers...), nil
}

func (s *checkpointTestSource) Provider(_ context.Context, id int64) (*route.Provider, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, provider := range s.providers {
		if provider.ID == id {
			copied := provider
			return &copied, nil
		}
	}
	return nil, route.ErrProviderNotFound
}

func (s *checkpointTestSource) Endpoints(context.Context, int64, convert.ProviderType) ([]route.Endpoint, error) {
	return nil, nil
}

func checkpointTestRouteProvider(id int64, rawURL, key string, priority int) route.Provider {
	return route.Provider{
		ID:               id,
		Name:             fmt.Sprintf("provider-%d", id),
		ProviderType:     convert.ProviderCodex,
		URL:              rawURL,
		CredentialDigest: route.CredentialDigest(key),
		IsEnabled:        true,
		Weight:           1,
		Priority:         &priority,
		CostMultiplier:   json.Number("1"),
	}
}

type checkpointTestProviderSelector struct {
	selector *route.Selector
	model    string
	filter   func(route.Provider) bool
}

func newCheckpointTestProviderSelector(source route.Source) *checkpointTestProviderSelector {
	return &checkpointTestProviderSelector{
		selector: route.NewSelector(route.Options{Source: source, Rand: func() float64 { return 0 }}),
		model:    compactTestModel,
	}
}

func (s *checkpointTestProviderSelector) WithProviderFilter(filter func(route.Provider) bool) guard.ProviderSelector {
	view := *s
	view.filter = filter
	return &view
}

func (s *checkpointTestProviderSelector) Select(ctx context.Context, pc *pctx.Context) (pctx.ProviderSelection, error) {
	keyID := int64(0)
	if auth, ok := pc.Auth(); ok {
		keyID = auth.KeyID
	}
	result, err := s.selector.Select(ctx, route.Request{
		Model:          s.model,
		Format:         convert.FormatResponse,
		KeyID:          keyID,
		ProviderFilter: s.filter,
	})
	if err != nil {
		return pctx.ProviderSelection{}, err
	}
	if result.Provider == nil {
		return pctx.ProviderSelection{}, guard.NewNoProviderError(result.Context, string(convert.FormatResponse))
	}
	selection := pctx.ProviderSelection{
		ProviderID: result.Provider.ID,
		Name:       result.Provider.Name,
		Type:       string(result.Provider.ProviderType),
		Endpoint:   result.Provider.URL,
	}
	pc.SetProvider(selection)
	return selection, nil
}

type checkpointTestCandidateSpec struct {
	url         string
	key         string
	endpoints   []forward.Endpoint
	firstByteMS int
	// attempts 是该渠道的重试上限（含首发）；0 取 1，即禁用重试。
	attempts int
}

type checkpointTestCandidateSource struct {
	mu       sync.RWMutex
	specs    map[int64]checkpointTestCandidateSpec
	selector *route.Selector
	model    string
}

func newCheckpointTestCandidateSource(selector *route.Selector) *checkpointTestCandidateSource {
	return &checkpointTestCandidateSource{
		specs:    map[int64]checkpointTestCandidateSpec{},
		selector: selector,
		model:    compactTestModel,
	}
}

func (c *checkpointTestCandidateSource) set(id int64, spec checkpointTestCandidateSpec) {
	c.mu.Lock()
	c.specs[id] = spec
	c.mu.Unlock()
}

func (c *checkpointTestCandidateSource) candidate(id int64) *forward.Candidate {
	c.mu.RLock()
	spec, ok := c.specs[id]
	c.mu.RUnlock()
	if !ok {
		return nil
	}
	attempts := spec.attempts
	if attempts <= 0 {
		attempts = 1
	}
	endpoints := append([]forward.Endpoint(nil), spec.endpoints...)
	return &forward.Candidate{
		Provider: forward.Provider{
			ID:                          id,
			Name:                        fmt.Sprintf("provider-%d", id),
			Type:                        convert.ProviderCodex,
			URL:                         spec.url,
			Key:                         spec.key,
			Endpoints:                   endpoints,
			MaxRetryAttempts:            &attempts,
			FirstByteTimeoutStreamingMS: spec.firstByteMS,
		},
		Endpoints: endpoints,
	}
}

func (c *checkpointTestCandidateSource) Candidate(
	_ context.Context,
	selection pctx.ProviderSelection,
	_ SelectionFacts,
) (*forward.Candidate, route.Result, error) {
	candidate := c.candidate(selection.ProviderID)
	if candidate == nil {
		return nil, route.Result{}, nil
	}
	return candidate, route.Result{Provider: &route.Provider{ID: selection.ProviderID}}, nil
}

func (c *checkpointTestCandidateSource) Failover(
	ctx context.Context,
	facts SelectionFacts,
) (*forward.Candidate, route.Result, error) {
	result, err := c.selector.SelectFailover(ctx, route.Request{
		Model:          c.model,
		Format:         convert.FormatResponse,
		Group:          facts.Group,
		KeyID:          facts.KeyID,
		ExcludeIDs:     facts.ExcludeIDs,
		ProviderFilter: facts.ProviderFilter,
	})
	if err != nil {
		return nil, result, err
	}
	if result.Provider == nil {
		return nil, result, nil
	}
	candidate := c.candidate(result.Provider.ID)
	if candidate == nil {
		return nil, route.Result{}, nil
	}
	return candidate, result, nil
}

type checkpointTestAuth struct {
	keys map[string]guard.AuthResolution
}

func (a checkpointTestAuth) ResolveAPIKey(_ context.Context, key string) (guard.AuthResolution, error) {
	if resolved, ok := a.keys[key]; ok {
		return resolved, nil
	}
	return guard.AuthResolution{}, guard.ErrKeyNotFound
}

func (a checkpointTestAuth) User(_ context.Context, id int64) (guard.User, error) {
	return guard.User{ID: id, Name: fmt.Sprintf("user-%d", id), IsEnabled: true}, nil
}

func (a checkpointTestAuth) MarkUserExpired(context.Context, int64) error { return nil }

func checkpointTestDefaultAuth() checkpointTestAuth {
	return checkpointTestAuth{keys: map[string]guard.AuthResolution{
		checkpointTestClientKey: {
			User: guard.User{ID: 1, Name: "user-1", IsEnabled: true},
			Key:  guard.Key{ID: 2, Name: "key-2", UserID: 1},
		},
	}}
}

func newCheckpointTestHandler(
	t *testing.T,
	source *checkpointTestSource,
	candidates *checkpointTestCandidateSource,
	auth checkpointTestAuth,
	now func() time.Time,
	hedgeEnabled bool,
) (*Handler, *fakeSettler) {
	t.Helper()
	dialClient, err := dial.New(dial.Options{})
	if err != nil {
		t.Fatalf("拨号器构造失败: %v", err)
	}
	providerSelector := newCheckpointTestProviderSelector(source)
	if candidates == nil {
		candidates = newCheckpointTestCandidateSource(providerSelector.selector)
	} else {
		candidates.selector = providerSelector.selector
		candidates.model = compactTestModel
	}
	settings := guard.SettingsSource(fakeSettings{})
	settler := &fakeSettler{}
	handler, err := New(Options{
		Logger: logx.New(nil),
		Base: guard.Deps{
			Auth:           auth,
			Users:          auth,
			Settings:       settings,
			Sensitive:      fakeEmptySource{},
			Filters:        fakeEmptySource{},
			Provider:       providerSelector,
			MessageContext: &fakeMessageWriter{},
		},
		Candidates: candidates,
		Settlers: func(*RequestState) Settler {
			return settler
		},
		Forward: forward.Deps{Dial: dialClient},
		Stream:  forward.StreamOptions{Budget: gate.DefaultBudget()},
		Hedge:   HedgeWiring{Enabled: hedgeEnabled, Logger: logx.New(nil)},
		Now:     now,
	})
	if err != nil {
		t.Fatalf("数据面构造失败: %v", err)
	}
	return handler, settler
}

func checkpointTestPost(
	t *testing.T,
	handler *Handler,
	path, body, apiKey string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", apiKey)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func checkpointTestCompactionSSE(item string) compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","encrypted_content":"`+item+`"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"compaction","encrypted_content":"`+item+`"}]}}`,
	)
}

func checkpointTestCompactionJSON(item string) compactTestResponse {
	return compactTestResponse{
		status:      http.StatusOK,
		contentType: "application/json",
		body: `{"id":"cmp_1","object":"response.compaction","status":"completed","output":[` +
			`{"type":"compaction","encrypted_content":"` + item + `"}]}`,
	}
}

func checkpointTestNormalSSE() compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
		`{"type":"response.output_text.delta","delta":"ok"}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`,
	)
}

func checkpointTestStreamCompactionBody() string {
	return `{"model":"` + compactTestModel + `","stream":true,"input":[` +
		`{"type":"message","role":"user","content":"hi"},{"type":"compaction_trigger"}]}`
}

func checkpointTestCompactEndpointBody() string {
	return `{"model":"` + compactTestModel + `","input":[{"type":"message","role":"user","content":"hi"}]}`
}

func checkpointTestCarryBody(items ...string) string {
	encoded := make([]string, 0, len(items)+1)
	for _, item := range items {
		encoded = append(encoded, `{"type":"compaction","encrypted_content":"`+item+`"}`)
	}
	encoded = append(encoded, `{"type":"message","role":"user","content":"continue"}`)
	return `{"model":"` + compactTestModel + `","input":[` + strings.Join(encoded, ",") + `]}`
}

func checkpointTestNormalBody() string {
	return `{"model":"` + compactTestModel + `","input":[{"type":"message","role":"user","content":"hello"}]}`
}

func TestCheckpointOriginStreamCompactionBindsIssuerAndReroutesReturn(t *testing.T) {
	upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(),
		checkpointTestCompactionSSE("sealed-a"),
	)
	upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
	source := &checkpointTestSource{}
	providersA := checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0)
	providersB := checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1)
	source.set(providersA, providersB)
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
	candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
	handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

	first := checkpointTestPost(t, handler, "/v1/responses", checkpointTestStreamCompactionBody(), checkpointTestClientKey)
	if first.Code != http.StatusOK {
		t.Fatalf("压缩请求应成功，实际 %d：%s", first.Code, first.Body.String())
	}
	if upstreamA.hitCount() != 1 || upstreamB.hitCount() != 0 {
		t.Fatalf("压缩应落到签发方 A，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}

	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))

	carried := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-a"), checkpointTestClientKey)
	if carried.Code != http.StatusOK {
		t.Fatalf("携带检查点的请求应成功，实际 %d：%s", carried.Code, carried.Body.String())
	}
	if upstreamA.hitCount() != 2 || upstreamB.hitCount() != 0 {
		t.Fatalf("携带检查点应回到签发方 A，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}

	plain := checkpointTestPost(t, handler, "/v1/responses", checkpointTestNormalBody(), checkpointTestClientKey)
	if plain.Code != http.StatusOK {
		t.Fatalf("普通请求应成功，实际 %d：%s", plain.Code, plain.Body.String())
	}
	if upstreamA.hitCount() != 2 || upstreamB.hitCount() != 1 {
		t.Fatalf("普通请求应沿原路径落到 B，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}
}

func TestCheckpointOriginUnaryAndOrdinaryResponsesRegister(t *testing.T) {
	ordinaryOutput := `{"id":"resp_2","object":"response","status":"completed","output":[` +
		`{"type":"compaction","encrypted_content":"sealed-ordinary"}]}`
	upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(),
		checkpointTestCompactionJSON("sealed-unary"),
		compactTestResponse{status: http.StatusOK, contentType: "application/json", body: ordinaryOutput},
	)
	upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
	source := &checkpointTestSource{}
	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
	candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
	handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

	compact := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey)
	if compact.Code != http.StatusOK {
		t.Fatalf("unary 压缩应成功，实际 %d：%s", compact.Code, compact.Body.String())
	}
	ordinary := checkpointTestPost(t, handler, "/v1/responses", checkpointTestNormalBody(), checkpointTestClientKey)
	if ordinary.Code != http.StatusOK {
		t.Fatalf("普通 Responses 应成功，实际 %d：%s", ordinary.Code, ordinary.Body.String())
	}
	if upstreamA.hitCount() != 2 || upstreamB.hitCount() != 0 {
		t.Fatalf("两次签发都应落到 A，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}

	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))
	for _, item := range []string{"sealed-unary", "sealed-ordinary"} {
		recorder := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody(item), checkpointTestClientKey)
		if recorder.Code != http.StatusOK {
			t.Fatalf("携带 %s 应成功，实际 %d：%s", item, recorder.Code, recorder.Body.String())
		}
	}
	if upstreamA.hitCount() != 4 || upstreamB.hitCount() != 0 {
		t.Fatalf("unary 与普通 Responses 检查点都应回到 A，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}
}

func TestCheckpointOriginUnavailableAndCredentialMismatchDoNotMisroute(t *testing.T) {
	t.Run("issuer unavailable", func(t *testing.T) {
		upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(), checkpointTestCompactionJSON("sealed-a"))
		upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
		source := &checkpointTestSource{}
		source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
			checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
		candidates := newCheckpointTestCandidateSource(nil)
		candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
		candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
		handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

		if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
			t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
		}
		source.set(checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))

		blocked := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-a"), checkpointTestClientKey)
		if blocked.Code != http.StatusBadRequest {
			t.Fatalf("无兼容路由应安全拒绝，实际 %d：%s", blocked.Code, blocked.Body.String())
		}
		text := blocked.Body.String()
		for _, want := range []string{"checkpoint", "移除", "重试"} {
			if !strings.Contains(text, want) {
				t.Fatalf("错误应能指导恢复（缺 %q）：%s", want, text)
			}
		}
		for _, leak := range []string{"provider-7", "provider-8", upstreamA.server.URL, upstreamB.server.URL, "sealed-a"} {
			if strings.Contains(text, leak) {
				t.Fatalf("错误体不得泄漏 %q：%s", leak, text)
			}
		}
		if upstreamA.hitCount() != 1 || upstreamB.hitCount() != 0 {
			t.Fatalf("无兼容路由不得错投，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
		}
	})

	t.Run("credential changed", func(t *testing.T) {
		upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(), checkpointTestCompactionJSON("sealed-cred"))
		upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
		source := &checkpointTestSource{}
		source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
			checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
		candidates := newCheckpointTestCandidateSource(nil)
		candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
		candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
		handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

		if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
			t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
		}
		source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a-rotated", 0),
			checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))
		candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a-rotated"})

		blocked := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-cred"), checkpointTestClientKey)
		if blocked.Code != http.StatusBadRequest {
			t.Fatalf("凭据变化后不得沿用旧归属，实际 %d：%s", blocked.Code, blocked.Body.String())
		}
		if upstreamA.hitCount() != 1 || upstreamB.hitCount() != 0 {
			t.Fatalf("凭据变化后不得错投，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
		}
	})
}

func TestCheckpointOriginConflictAndModelMismatchRejectSafely(t *testing.T) {
	upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(), checkpointTestCompactionJSON("sealed-a"))
	upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess(), checkpointTestCompactionJSON("sealed-b"))
	source := &checkpointTestSource{}
	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
	candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
	handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

	if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
		t.Fatalf("A 压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))
	if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
		t.Fatalf("B 压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	hitsA, hitsB := upstreamA.hitCount(), upstreamB.hitCount()

	conflict := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-a", "sealed-b"), checkpointTestClientKey)
	if conflict.Code != http.StatusBadRequest || !strings.Contains(conflict.Body.String(), "checkpoint") {
		t.Fatalf("归属冲突应安全拒绝，实际 %d：%s", conflict.Code, conflict.Body.String())
	}
	if upstreamA.hitCount() != hitsA || upstreamB.hitCount() != hitsB {
		t.Fatalf("归属冲突不得出站，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}

	mismatchBody := `{"model":"another-model","input":[{"type":"compaction","encrypted_content":"sealed-a"}]}`
	mismatch := checkpointTestPost(t, handler, "/v1/responses", mismatchBody, checkpointTestClientKey)
	if mismatch.Code != http.StatusBadRequest || !strings.Contains(mismatch.Body.String(), "checkpoint") {
		t.Fatalf("模型不匹配应安全拒绝，实际 %d：%s", mismatch.Code, mismatch.Body.String())
	}
	if upstreamA.hitCount() != hitsA || upstreamB.hitCount() != hitsB {
		t.Fatalf("模型不匹配不得出站，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}
}

func TestCheckpointOriginTenantUnknownAndExpiryFollowOriginalPath(t *testing.T) {
	upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(), checkpointTestCompactionJSON("sealed-a"))
	upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
	source := &checkpointTestSource{}
	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
	candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
	auth := checkpointTestAuth{keys: map[string]guard.AuthResolution{
		"client-same": {
			User: guard.User{ID: 1, Name: "user-1", IsEnabled: true},
			Key:  guard.Key{ID: 2, Name: "key-2", UserID: 1},
		},
		"client-other-key": {
			User: guard.User{ID: 1, Name: "user-1", IsEnabled: true},
			Key:  guard.Key{ID: 3, Name: "key-3", UserID: 1},
		},
		"client-other-user": {
			User: guard.User{ID: 2, Name: "user-2", IsEnabled: true},
			Key:  guard.Key{ID: 4, Name: "key-4", UserID: 2},
		},
	}}
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	handler, _ := newCheckpointTestHandler(t, source, candidates, auth, func() time.Time { return now }, false)

	if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), "client-same"); recorder.Code != http.StatusOK {
		t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))

	cases := []struct {
		name   string
		apiKey string
		body   string
	}{
		{"unknown item", "client-same", checkpointTestCarryBody("unknown-item")},
		{"other key same user", "client-other-key", checkpointTestCarryBody("sealed-a")},
		{"other user", "client-other-user", checkpointTestCarryBody("sealed-a")},
	}
	for _, tc := range cases {
		recorder := checkpointTestPost(t, handler, "/v1/responses", tc.body, tc.apiKey)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s 应沿原路径成功，实际 %d：%s", tc.name, recorder.Code, recorder.Body.String())
		}
	}
	if upstreamA.hitCount() != 1 || upstreamB.hitCount() != len(cases) {
		t.Fatalf("未知/他租户检查点应走原路径，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}

	now = now.Add(checkpointOriginTTL + time.Second)
	expired := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-a"), "client-same")
	if expired.Code != http.StatusOK {
		t.Fatalf("过期检查点应沿原路径成功，实际 %d：%s", expired.Code, expired.Body.String())
	}
	if upstreamA.hitCount() != 1 || upstreamB.hitCount() != len(cases)+1 {
		t.Fatalf("过期检查点应沿原路径到 B，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}
}

func TestCheckpointOriginAbnormalAndCancelledResponsesDoNotRegister(t *testing.T) {
	responses := map[string]compactTestResponse{
		"failed":    compactTestStreamFailed(),
		"truncated": compactTestStreamTruncated(),
		"incomplete": compactTestSSE(
			`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","encrypted_content":"sealed-bad"}}`,
			`{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","output":[{"type":"compaction","encrypted_content":"sealed-bad"}]}}`,
		),
	}
	for name, scripted := range responses {
		t.Run(name, func(t *testing.T) {
			upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(), scripted)
			upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
			source := &checkpointTestSource{}
			source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
				checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
			candidates := newCheckpointTestCandidateSource(nil)
			candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
			candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
			handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

			_ = checkpointTestPost(t, handler, "/v1/responses", checkpointTestStreamCompactionBody(), checkpointTestClientKey)
			source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
				checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))
			carried := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-bad"), checkpointTestClientKey)
			if carried.Code != http.StatusOK {
				t.Fatalf("%s 终态不得登记检查点，携带请求应沿原路径成功，实际 %d：%s", name, carried.Code, carried.Body.String())
			}
			if upstreamA.hitCount() != 1 || upstreamB.hitCount() != 1 {
				t.Fatalf("%s 终态不应登记归属，实际 A=%d B=%d", name, upstreamA.hitCount(), upstreamB.hitCount())
			}
		})
	}

	t.Run("cancelled", func(t *testing.T) {
		ready := make(chan struct{}, 1)
		var hits atomic.Int64
		upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			hits.Add(1)
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.WriteHeader(http.StatusOK)
			flusher, _ := writer.(http.Flusher)
			_, _ = io.WriteString(writer,
				"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"type\":\"compaction\",\"encrypted_content\":\"sealed-cancel\"}}\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case ready <- struct{}{}:
			default:
			}
			<-request.Context().Done()
		}))
		t.Cleanup(upstream.Close)

		upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
		source := &checkpointTestSource{}
		source.set(checkpointTestRouteProvider(7, upstream.URL, "key-a", 0),
			checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
		candidates := newCheckpointTestCandidateSource(nil)
		candidates.set(7, checkpointTestCandidateSpec{url: upstream.URL, key: "key-a"})
		candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
		handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

		done := make(chan struct{})
		front := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			handler.ServeHTTP(writer, request)
			close(done)
		}))
		defer front.Close()

		ctx, cancel := context.WithCancel(context.Background())
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, front.URL+"/v1/responses",
			strings.NewReader(checkpointTestStreamCompactionBody()))
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("x-api-key", checkpointTestClientKey)
		response, err := front.Client().Do(request)
		if err != nil {
			t.Fatalf("发起请求失败: %v", err)
		}
		reader := bufio.NewReader(response.Body)
		for {
			line, readErr := reader.ReadString('\n')
			if strings.Contains(line, "sealed-cancel") {
				cancel()
				_ = response.Body.Close()
				break
			}
			if readErr != nil {
				t.Fatalf("取消前未读到检查点帧: %v", readErr)
			}
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("取消后 handler 未在 3s 内退出")
		}
		cancel()

		source.set(checkpointTestRouteProvider(7, upstream.URL, "key-a", 1),
			checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))
		carried := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-cancel"), checkpointTestClientKey)
		if carried.Code != http.StatusOK {
			t.Fatalf("取消不得登记检查点，携带请求应沿原路径成功，实际 %d：%s", carried.Code, carried.Body.String())
		}
		if hits.Load() != 1 || upstreamB.hitCount() != 1 {
			t.Fatalf("取消不应登记归属，实际 A=%d B=%d", hits.Load(), upstreamB.hitCount())
		}
	})
}

func TestCheckpointOriginFailoverAndHedgeStayOnIssuer(t *testing.T) {
	t.Run("failover", func(t *testing.T) {
		upstreamA := newCompactTestUpstream(t, compactTestFailResponse(),
			checkpointTestCompactionJSON("sealed-failover"),
		)
		upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
		source := &checkpointTestSource{}
		source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
			checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
		candidates := newCheckpointTestCandidateSource(nil)
		candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
		candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
		handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

		if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
			t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
		}
		source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
			checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))
		carried := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-failover"), checkpointTestClientKey)
		if carried.Code == http.StatusOK {
			t.Fatalf("签发方失败时不得无错成功：%s", carried.Body.String())
		}
		if upstreamA.hitCount() != 2 || upstreamB.hitCount() != 0 {
			t.Fatalf("故障转移不得把检查点投给 B，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
		}
	})

	t.Run("hedge", func(t *testing.T) {
		upstreamA := newCheckpointTestScriptedUpstream(t, []checkpointTestScriptedResponse{
			{response: checkpointTestCompactionJSON("sealed-hedge")},
			{delay: 40 * time.Millisecond, response: checkpointTestNormalSSE()},
		})
		upstreamB := newCheckpointTestScriptedUpstream(t, []checkpointTestScriptedResponse{
			{response: checkpointTestNormalSSE()},
		})
		source := &checkpointTestSource{}
		source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
			checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
		candidates := newCheckpointTestCandidateSource(nil)
		candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
		candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b", firstByteMS: 1})
		handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, true)

		if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
			t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
		}
		candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a", firstByteMS: 1})
		source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
			checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))

		carried := checkpointTestPost(t, handler, "/v1/responses",
			`{"model":"`+compactTestModel+`","stream":true,"input":[`+
				`{"type":"compaction","encrypted_content":"sealed-hedge"},`+
				`{"type":"message","role":"user","content":"continue"}]}`,
			checkpointTestClientKey)
		if carried.Code != http.StatusOK {
			t.Fatalf("竞速下应仍由签发方 A 完成，实际 %d：%s", carried.Code, carried.Body.String())
		}
		if upstreamA.hitCount() != 2 || upstreamB.hitCount() != 0 {
			t.Fatalf("竞速备选不得错投 B，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
		}
	})
}

// checkpointTestTransientFailureSSE 是上游**结构化的临时错误**：HTTP 200 的 SSE 流在提交
// 任何有效内容之前以 response.failed + server_error 结束（门控把它判成预提交错误帧）。
func checkpointTestTransientFailureSSE() compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_fail","status":"in_progress"}}`,
		`{"type":"response.failed","response":{"id":"resp_fail","status":"failed","error":{"code":"server_error","message":"upstream hiccup"}}}`,
	)
}

// checkpointTestPermanentFailureSSE 是同一位置上的**非临时**错误帧（客户端输入类）：
// 用来钉住「补试只认 server_error 这一档结构化的临时错误」。
func checkpointTestPermanentFailureSSE() compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_fail","status":"in_progress"}}`,
		`{"type":"response.failed","response":{"id":"resp_fail","status":"failed","error":{"code":"invalid_request_error","message":"bad input"}}}`,
	)
}

// checkpointTestCommittedFailureSSE 先交付一段有效内容再失败：已提交，任何补试都不发生。
func checkpointTestCommittedFailureSSE() compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_fail","status":"in_progress"}}`,
		`{"type":"response.output_text.delta","delta":"partial"}`,
		`{"type":"response.failed","response":{"id":"resp_fail","status":"failed","error":{"code":"server_error","message":"after commit"}}}`,
	)
}

// TestCheckpointOriginPinnedStreamRetriesTransientFailure 钉住「检查点把候选锁到唯一签发方」
// 时的重试语义。
//
// 竞速在单签发方上不可能起第二路（选路被检查点约束拒绝），而竞速本身不做同家重试，
// 于是「上游一次性 5xx / 预提交 server_error 帧」会把一条本可完成的续写直接打死。
// 故此路径改走串行，且只对上述**结构化临时错误帧**在原渠道顺序补试，受 MaxRetryAttempts
// （含首发，1 即禁用）约束：非临时错误帧、已提交的流、限次耗尽都不补试，竞速备选 B
// 一次都不许被拨到。
func TestCheckpointOriginPinnedStreamRetriesTransientFailure(t *testing.T) {
	const carryItem = "sealed-retry"
	carryBody := `{"model":"` + compactTestModel + `","stream":true,"input":[` +
		`{"type":"compaction","encrypted_content":"` + carryItem + `"},` +
		`{"type":"message","role":"user","content":"continue"}]}`

	testCases := []struct {
		name string
		// body 为空时用 carryBody。
		body    string
		failure compactTestResponse
		// persistent 为真表示上游此后每次都返回 failure（用于钉住发送总量硬上限）。
		persistent bool
		attempts   int
		wantOK     bool
		wantHitsA  int
		wantRetry  bool
	}{
		{
			name:      "transient_server_error_retries_same_issuer",
			failure:   checkpointTestTransientFailureSSE(),
			attempts:  2,
			wantOK:    true,
			wantHitsA: 3,
			wantRetry: true,
		},
		{
			name:       "retry_budget_ten_caps_at_two_sends",
			failure:    checkpointTestTransientFailureSSE(),
			persistent: true,
			attempts:   10,
			wantHitsA:  3,
		},
		{
			name:      "retry_budget_one_disables_replay",
			failure:   checkpointTestTransientFailureSSE(),
			attempts:  1,
			wantHitsA: 2,
		},
		{
			name:      "non_transient_frame_not_replayed",
			failure:   checkpointTestPermanentFailureSSE(),
			attempts:  2,
			wantHitsA: 2,
		},
		{
			name:      "committed_content_not_replayed",
			failure:   checkpointTestCommittedFailureSSE(),
			attempts:  2,
			wantOK:    true,
			wantHitsA: 2,
		},
		{
			name: "trailing_compaction_trigger_not_replayed",
			body: `{"model":"` + compactTestModel + `","stream":true,"input":[` +
				`{"type":"compaction","encrypted_content":"` + carryItem + `"},` +
				`{"type":"compaction_trigger"}]}`,
			failure:   checkpointTestTransientFailureSSE(),
			attempts:  10,
			wantHitsA: 2,
		},
		{
			name: "hosted_tool_not_replayed",
			body: `{"model":"` + compactTestModel + `","stream":true,"input":[` +
				`{"type":"compaction","encrypted_content":"` + carryItem + `"},` +
				`{"type":"message","role":"user","content":"continue"}],` +
				`"tools":[{"type":"web_search"}]}`,
			failure:   checkpointTestTransientFailureSSE(),
			attempts:  10,
			wantHitsA: 2,
		},
		{
			name: "local_function_tool_still_replayed",
			body: `{"model":"` + compactTestModel + `","stream":true,"input":[` +
				`{"type":"compaction","encrypted_content":"` + carryItem + `"},` +
				`{"type":"message","role":"user","content":"continue"}],` +
				`"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`,
			failure:   checkpointTestTransientFailureSSE(),
			attempts:  2,
			wantOK:    true,
			wantHitsA: 3,
			wantRetry: true,
		},
		{
			name: "unknown_tool_type_not_replayed",
			body: `{"model":"` + compactTestModel + `","stream":true,"input":[` +
				`{"type":"compaction","encrypted_content":"` + carryItem + `"},` +
				`{"type":"message","role":"user","content":"continue"}],` +
				`"tools":[{"type":"future_hosted_tool"}]}`,
			failure:   checkpointTestTransientFailureSSE(),
			attempts:  10,
			wantHitsA: 2,
		},
		{
			name: "nested_tools_under_function_not_replayed",
			body: `{"model":"` + compactTestModel + `","stream":true,"input":[` +
				`{"type":"compaction","encrypted_content":"` + carryItem + `"},` +
				`{"type":"message","role":"user","content":"continue"}],` +
				`"tools":[{"type":"function","name":"lookup","tools":[{"type":"web_search"}]}]}`,
			failure:   checkpointTestTransientFailureSSE(),
			attempts:  10,
			wantHitsA: 2,
		},
		{
			name: "additional_tools_hosted_not_replayed",
			body: `{"model":"` + compactTestModel + `","stream":true,"input":[` +
				`{"type":"compaction","encrypted_content":"` + carryItem + `"},` +
				`{"type":"additional_tools","tools":[{"type":"mcp"}]}]}`,
			failure:   checkpointTestTransientFailureSSE(),
			attempts:  10,
			wantHitsA: 2,
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			var upstreamA *compactTestUpstream
			if testCase.persistent {
				upstreamA = newCompactTestUpstream(t, testCase.failure, checkpointTestCompactionJSON(carryItem))
			} else {
				upstreamA = newCompactTestUpstream(t, checkpointTestNormalSSE(),
					checkpointTestCompactionJSON(carryItem), testCase.failure)
			}
			upstreamB := newCompactTestUpstream(t, checkpointTestNormalSSE())
			source := &checkpointTestSource{}
			source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
				checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
			candidates := newCheckpointTestCandidateSource(nil)
			candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
			candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
			handler, settler := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, true)

			if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
				t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
			}
			// 压缩那一次的结算不算：下面只比较携带请求带来的增量。
			settler.mu.Lock()
			baselineStream := len(settler.stream)
			baselineNonStream := len(settler.nonStream)
			settler.mu.Unlock()
			// 首字节阈值必须 > 0 才参与竞速；把签发方设成参与竞速、并让 B 成为选路首选，
			// 才能证明「补试只发生在原渠道」。
			candidates.set(7, checkpointTestCandidateSpec{
				url: upstreamA.server.URL, key: "key-a", firstByteMS: 1, attempts: testCase.attempts,
			})
			candidates.set(8, checkpointTestCandidateSpec{
				url: upstreamB.server.URL, key: "key-b", firstByteMS: 1,
			})
			source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
				checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))

			requestBody := carryBody
			if testCase.body != "" {
				requestBody = testCase.body
			}
			carried := checkpointTestPost(t, handler, "/v1/responses", requestBody, checkpointTestClientKey)
			if testCase.wantOK != (carried.Code == http.StatusOK) {
				t.Fatalf("状态码期望 200=%v，实际 %d：%s", testCase.wantOK, carried.Code, carried.Body.String())
			}
			if upstreamA.hitCount() != testCase.wantHitsA || upstreamB.hitCount() != 0 {
				t.Fatalf("原渠道命中应为 %d、竞速备选零命中，实际 A=%d B=%d",
					testCase.wantHitsA, upstreamA.hitCount(), upstreamB.hitCount())
			}

			settler.mu.Lock()
			streamSettled := append([]forward.StreamOutcome(nil), settler.stream[baselineStream:]...)
			nonStreamSettled := append([]settledNonStream(nil), settler.nonStream[baselineNonStream:]...)
			settler.mu.Unlock()
			if len(streamSettled)+len(nonStreamSettled) != 1 {
				t.Fatalf("终态必须只结算一次，实际 stream=%d nonStream=%d", len(streamSettled), len(nonStreamSettled))
			}
			if testCase.wantRetry {
				if len(streamSettled) != 1 {
					t.Fatalf("补试成功应经流式结算缝落一次，实际 stream=%d", len(streamSettled))
				}
				attempts := streamSettled[0].Attempts
				if len(attempts) != 2 ||
					attempts[0].Reason != forward.ReasonRetryFailed ||
					attempts[1].Reason != forward.ReasonRequestSuccess {
					t.Fatalf("补试须留下两次真实留痕（失败 + 成功），实际 %+v", attempts)
				}
			}
		})
	}
}

type checkpointTestScriptedResponse struct {
	delay    time.Duration
	response compactTestResponse
}

type checkpointTestScriptedUpstream struct {
	server *httptest.Server
	mu     sync.Mutex
	hits   int
	script []checkpointTestScriptedResponse
}

func newCheckpointTestScriptedUpstream(
	t *testing.T,
	script []checkpointTestScriptedResponse,
) *checkpointTestScriptedUpstream {
	t.Helper()
	upstream := &checkpointTestScriptedUpstream{script: script}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.ReadAll(request.Body)
		upstream.mu.Lock()
		index := upstream.hits
		upstream.hits++
		response := compactTestResponse{status: http.StatusOK, contentType: "application/json", body: `{}`}
		if index < len(upstream.script) {
			response = upstream.script[index].response
		}
		delay := time.Duration(0)
		if index < len(upstream.script) {
			delay = upstream.script[index].delay
		}
		upstream.mu.Unlock()
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-request.Context().Done():
				return
			}
		}
		if response.contentType != "" {
			writer.Header().Set("Content-Type", response.contentType)
		}
		status := response.status
		if status == 0 {
			status = http.StatusOK
		}
		writer.WriteHeader(status)
		_, _ = io.WriteString(writer, response.body)
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

func (u *checkpointTestScriptedUpstream) hitCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

func TestCheckpointOriginEndpointIsolation(t *testing.T) {
	endpointA := newCompactTestUpstream(t, compactTestNormalChatSuccess(), checkpointTestCompactionJSON("sealed-endpoint"))
	endpointB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
	source := &checkpointTestSource{}
	source.set(checkpointTestRouteProvider(7, endpointA.server.URL, "key-a", 0))
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{
		url:       endpointA.server.URL,
		key:       "key-a",
		endpoints: []forward.Endpoint{{ID: 11, URL: endpointA.server.URL}},
	})
	handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

	if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
		t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	candidates.set(7, checkpointTestCandidateSpec{
		url: endpointA.server.URL,
		key: "key-a",
		endpoints: []forward.Endpoint{
			{ID: 12, URL: endpointB.server.URL},
			{ID: 11, URL: endpointA.server.URL},
		},
	})
	carried := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-endpoint"), checkpointTestClientKey)
	if carried.Code != http.StatusOK {
		t.Fatalf("端点过滤后应回到签发端点，实际 %d：%s", carried.Code, carried.Body.String())
	}
	if endpointA.hitCount() != 2 || endpointB.hitCount() != 0 {
		t.Fatalf("不得投给另一端点，实际 A=%d B=%d", endpointA.hitCount(), endpointB.hitCount())
	}

	candidates.set(7, checkpointTestCandidateSpec{
		url:       endpointA.server.URL,
		key:       "key-a",
		endpoints: []forward.Endpoint{{ID: 12, URL: endpointB.server.URL}},
	})
	blocked := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-endpoint"), checkpointTestClientKey)
	if blocked.Code != http.StatusBadRequest {
		t.Fatalf("签发端点不可用应安全拒绝，实际 %d：%s", blocked.Code, blocked.Body.String())
	}
	if endpointA.hitCount() != 2 || endpointB.hitCount() != 0 {
		t.Fatalf("签发端点不可用时不得投给其他端点，实际 A=%d B=%d", endpointA.hitCount(), endpointB.hitCount())
	}
}

func TestCheckpointOriginCompactGuardFallbackDoesNotBypassShortCircuit(t *testing.T) {
	upstreamA := newCompactTestUpstream(t, compactTestFailResponse())
	upstreamB := newCompactTestUpstream(t, compactTestFailResponse())
	source := &checkpointTestSource{}
	source.set(checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
	candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
	handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

	for i := 0; i < compactFailureThreshold; i++ {
		recorder := checkpointTestPost(t, handler, "/v1/responses",
			compactTriggerBody(compactTestSessionID, false), checkpointTestClientKey)
		if recorder.Code == http.StatusBadRequest {
			t.Fatalf("第 %d 次 B 失败不应被短路：%s", i+1, recorder.Body.String())
		}
	}
	if upstreamB.hitCount() != compactFailureThreshold {
		t.Fatalf("B 应失败三次，实际 %d", upstreamB.hitCount())
	}
	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
	blocked := checkpointTestPost(t, handler, "/v1/responses",
		compactTriggerBody(compactTestSessionID, false), checkpointTestClientKey)
	if blocked.Code == http.StatusOK {
		t.Fatalf("A 失败后不得绕过 B 的短路伪装成功：%s", blocked.Body.String())
	}
	if upstreamB.hitCount() != compactFailureThreshold {
		t.Fatalf("故障转移不得绕过 B 的短路，实际 B=%d", upstreamB.hitCount())
	}
	if upstreamA.hitCount() != 1 {
		t.Fatalf("初始 A 应尝试一次，实际 %d", upstreamA.hitCount())
	}
}

func TestCheckpointOriginStreamObserverLimitIsIndeterminate(t *testing.T) {
	detector := newCompactionStreamDetector()
	pad := strings.Repeat("x", compactFrameBufferMax+1)
	detector.push([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"pad\":\"" + pad + "\"}\n\n"))
	if !detector.isIndeterminate() {
		t.Fatal("超过解析上限的流观察器应标记为无法确定")
	}
}

type checkpointTerminalWriter struct {
	mu        sync.Mutex
	header    http.Header
	status    int
	body      bytes.Buffer
	terminal  bool
	blocked   chan struct{}
	release   chan struct{}
	once      sync.Once
	failWrite bool
}

func newCheckpointTerminalWriter(failWrite bool) *checkpointTerminalWriter {
	return &checkpointTerminalWriter{
		header:    http.Header{},
		blocked:   make(chan struct{}),
		release:   make(chan struct{}),
		failWrite: failWrite,
	}
}

func (w *checkpointTerminalWriter) Header() http.Header { return w.header }

func (w *checkpointTerminalWriter) WriteHeader(status int) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = status
	}
	w.mu.Unlock()
}

func (w *checkpointTerminalWriter) Write(payload []byte) (int, error) {
	if bytes.Contains(payload, []byte(`"type":"response.completed"`)) {
		w.mu.Lock()
		w.terminal = true
		w.mu.Unlock()
		if w.failWrite {
			return 0, errors.New("checkpoint test write failure")
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.Write(payload)
}

func (w *checkpointTerminalWriter) Flush() {
	w.mu.Lock()
	terminal := w.terminal
	w.mu.Unlock()
	if !terminal {
		return
	}
	w.once.Do(func() {
		close(w.blocked)
		<-w.release
	})
}

func (w *checkpointTerminalWriter) releaseFlush() { close(w.release) }

func (w *checkpointTerminalWriter) bodyString() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.body.String()
}

func (w *checkpointTerminalWriter) statusCode() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status
}

func TestCheckpointOriginTerminalConstrainsBeforeDelivery(t *testing.T) {
	upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(), compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"compaction","encrypted_content":"sealed-race"}}`,
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[]}}`,
	))
	upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
	source := &checkpointTestSource{}
	source.set(
		checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1),
	)
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
	candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
	handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

	writer := newCheckpointTerminalWriter(false)
	released := false
	defer func() {
		if !released {
			writer.releaseFlush()
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(checkpointTestStreamCompactionBody()))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("x-api-key", checkpointTestClientKey)
		handler.ServeHTTP(writer, request)
	}()
	select {
	case <-writer.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("终态帧 flush 未到达阻塞屏障")
	}
	if !strings.Contains(writer.bodyString(), "sealed-race") {
		t.Fatal("客户端此时应已收到检查点终态")
	}

	source.set(
		checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0),
	)
	carried := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-race"), checkpointTestClientKey)
	if carried.Code != http.StatusOK {
		t.Fatalf("携带检查点请求应成功，实际 %d：%s", carried.Code, carried.Body.String())
	}
	if upstreamA.hitCount() != 2 || upstreamB.hitCount() != 0 {
		t.Fatalf("终态交付后旧流结束前，下一请求必须已受候选约束回 A，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}

	writer.releaseFlush()
	released = true
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("释放后旧请求未在 5s 内结束")
	}
	if writer.statusCode() != http.StatusOK {
		t.Fatalf("旧请求状态应为 200，实际 %d", writer.statusCode())
	}
	later := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-race"), checkpointTestClientKey)
	if later.Code != http.StatusOK {
		t.Fatalf("终态成功后续请求应成功，实际 %d：%s", later.Code, later.Body.String())
	}
	if upstreamA.hitCount() != 3 || upstreamB.hitCount() != 0 {
		t.Fatalf("成功登记的旧归属不得被清理，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}
}

func TestCheckpointOriginFailedDeliveryDiscardsProvisional(t *testing.T) {
	upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(),
		checkpointTestCompactionJSON("sealed-old"),
		checkpointTestCompactionSSE("sealed-fail"),
		checkpointTestCompactionSSE("sealed-old"),
	)
	upstreamB := newCompactTestUpstream(t, compactTestNormalChatSuccess())
	source := &checkpointTestSource{}
	source.set(
		checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1),
	)
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
	candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
	handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)

	if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
		t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	for index := range []string{"sealed-fail", "sealed-old"} {
		writer := newCheckpointTerminalWriter(true)
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(checkpointTestStreamCompactionBody()))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("x-api-key", checkpointTestClientKey)
		handler.ServeHTTP(writer, request)
		if upstreamA.hitCount() != index+2 {
			t.Fatalf("第 %d 次写失败流应落到 A，实际 A=%d", index+1, upstreamA.hitCount())
		}
	}

	source.set(
		checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0),
	)
	failed := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-fail"), checkpointTestClientKey)
	if failed.Code != http.StatusOK {
		t.Fatalf("写失败后的携带请求应沿原路径成功，实际 %d：%s", failed.Code, failed.Body.String())
	}
	if upstreamB.hitCount() != 1 || upstreamA.hitCount() != 3 {
		t.Fatalf("写失败不得留下新归属，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}
	kept := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-old"), checkpointTestClientKey)
	if kept.Code != http.StatusOK {
		t.Fatalf("旧归属的携带请求应成功，实际 %d：%s", kept.Code, kept.Body.String())
	}
	if upstreamA.hitCount() != 4 || upstreamB.hitCount() != 1 {
		t.Fatalf("写失败不得误删已成功登记的旧归属，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
	}
}

func TestCheckpointOriginCacheIsBoundedAndTenantScoped(t *testing.T) {
	now := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	cache := newCheckpointOriginCache(func() time.Time { return now })
	origin := checkpointOrigin{providerID: 1, credential: [32]byte{1}, endpoint: [32]byte{2}}
	digest := checkpointDigestOf("shared")
	cache.put(1, 2, digest, origin, "model-a")
	if _, ok := cache.lookup(2, 2, digest); ok {
		t.Fatal("不同用户不得读取同一检查点归属")
	}
	if _, ok := cache.lookup(1, 3, digest); ok {
		t.Fatal("不同 Key 不得读取同一检查点归属")
	}
	for index := 0; index < checkpointOriginMaxEntries+10; index++ {
		cache.put(1, 2, checkpointDigest{byte(index >> 8), byte(index)}, origin, "model-a")
	}
	if len(cache.entries) > checkpointOriginMaxEntries {
		t.Fatalf("缓存应有界，实际 %d 条", len(cache.entries))
	}
}
