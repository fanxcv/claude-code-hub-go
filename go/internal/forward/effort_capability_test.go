package forward

import (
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
)

type effortRecorder struct {
	mu      sync.Mutex
	hits    int
	models  []string
	efforts []string
}

type effortReply struct {
	status      int
	contentType string
	body        string
}

func newEffortServer(t *testing.T, recorder *effortRecorder, reply func(model, effort string) effortReply) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		model, effort := observedEffort(body)
		recorder.mu.Lock()
		recorder.hits++
		recorder.models = append(recorder.models, model)
		recorder.efforts = append(recorder.efforts, effort)
		recorder.mu.Unlock()
		resp := reply(model, effort)
		contentType := resp.contentType
		if contentType == "" {
			contentType = "application/json"
		}
		w.Header().Set("content-type", contentType)
		w.WriteHeader(resp.status)
		_, _ = io.WriteString(w, resp.body)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (r *effortRecorder) hitCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hits
}

func (r *effortRecorder) seenEfforts() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.efforts...)
}

func (r *effortRecorder) seenModels() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.models...)
}

func observedEffort(body []byte) (string, string) {
	var payload struct {
		Model           string `json:"model"`
		ReasoningEffort string `json:"reasoning_effort"`
		Reasoning       struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
		OutputConfig struct {
			Effort string `json:"effort"`
		} `json:"output_config"`
	}
	_ = json.Unmarshal(body, &payload)
	effort := payload.ReasoningEffort
	if effort == "" {
		effort = payload.Reasoning.Effort
	}
	if effort == "" {
		effort = payload.OutputConfig.Effort
	}
	return payload.Model, effort
}

func effortChatClient(model, effort string) ClientRequest {
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"ping"}],"reasoning_effort":%q}`, model, effort)
	client := chatClient(body)
	client.Model = model
	return client
}

func effortResponsesClient(model, effort string, stream bool) ClientRequest {
	body := fmt.Sprintf(`{"model":%q,"input":"ping","stream":%t,"reasoning":{"effort":%q}}`, model, stream, effort)
	client := responsesClient(body)
	client.Model = model
	return client
}

func effortCandidate(id int64, name, url, key string, providerType convert.ProviderType, maxRetry int) *Candidate {
	return &Candidate{Provider: Provider{
		ID:               id,
		Name:             name,
		Type:             providerType,
		Key:              key,
		URL:              url,
		MaxRetryAttempts: intPointer(maxRetry),
	}}
}

// TestEffortCapabilityFailsOverKeepingRequestedLevel 验证首次拒绝后按既有选路换到支持原档的渠道，
// 下一轮同档不再向已知不支持的渠道拨号，且强度不发生任何暗降。
func TestEffortCapabilityFailsOverKeepingRequestedLevel(t *testing.T) {
	const (
		providerA = int64(940040101)
		providerB = int64(940040102)
		model     = "effort-cap-model-a"
	)
	recorderA := &effortRecorder{}
	serverA := newEffortServer(t, recorderA, func(_, _ string) effortReply {
		return effortReply{status: http.StatusBadRequest, body: `{"error":{"message":"不支持的 reasoning.effort: 'max' (可选: high, low, medium, minimal)","type":"invalid_request_error","trace":"UPSTREAM_RAW_SECRET"}}`}
	})
	recorderB := &effortRecorder{}
	serverB := newEffortServer(t, recorderB, func(_, _ string) effortReply {
		return effortReply{status: http.StatusOK, body: `{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`}
	})

	candidateA := effortCandidate(providerA, "渠道甲", serverA.URL, "sk-effort-a", convert.ProviderOpenAICompatible, 2)
	candidateB := effortCandidate(providerB, "渠道乙", serverB.URL, "sk-effort-b", convert.ProviderOpenAICompatible, 1)

	var selectCalls int32
	var failures int32
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  PlanFacts{Client: effortChatClient(model, "max")},
		Limits: Limits{RetryDelay: time.Millisecond},
		Select: func(_ context.Context, excludeIDs []int64) (*Candidate, error) {
			atomic.AddInt32(&selectCalls, 1)
			for _, id := range excludeIDs {
				if id == providerA {
					return candidateB, nil
				}
			}
			return nil, nil
		},
		RecordFailure: func(context.Context, *Failure) {
			atomic.AddInt32(&failures, 1)
		},
	}

	first, err := Forward(context.Background(), nil, candidateA, deps)
	if err != nil {
		t.Fatalf("换到支持原档的渠道应成功: %v", err)
	}
	if first.Provider.ID != providerB {
		t.Fatalf("最终渠道 = %d，期望 %d", first.Provider.ID, providerB)
	}
	if got := recorderA.hitCount(); got != 1 {
		t.Fatalf("渠道甲被调 %d 次，期望 1（不支持档位不得同家重试）", got)
	}
	if got := recorderB.hitCount(); got != 1 {
		t.Fatalf("渠道乙被调 %d 次，期望 1", got)
	}
	if got := strings.Join(recorderB.seenEfforts(), ","); got != "max" {
		t.Fatalf("渠道乙收到的强度 = %q，期望原样 max", got)
	}
	if len(first.Attempts) != 2 {
		t.Fatalf("留痕 = %d 条，期望 2: %+v", len(first.Attempts), first.Attempts)
	}
	rejected := first.Attempts[0]
	if rejected.ProviderID != providerA || rejected.Category != CategoryProviderUnsupportedInput || rejected.Reason != ReasonUnsupported {
		t.Fatalf("首次拒绝留痕不对: %+v", rejected)
	}
	if !strings.Contains(rejected.Message, "reasoning.effort") || !strings.Contains(rejected.Message, `"max"`) ||
		!strings.Contains(rejected.Message, "high, low, medium, minimal") {
		t.Fatalf("诊断信息缺少字段/档位/枚举: %q", rejected.Message)
	}
	if strings.Contains(rejected.Message, "UPSTREAM_RAW_SECRET") {
		t.Fatalf("诊断信息泄漏了原始错误体: %q", rejected.Message)
	}

	second, err := Forward(context.Background(), nil, candidateA, deps)
	if err != nil {
		t.Fatalf("第二轮仍应换到支持渠道成功: %v", err)
	}
	if second.Provider.ID != providerB {
		t.Fatalf("第二轮最终渠道 = %d", second.Provider.ID)
	}
	if got := recorderA.hitCount(); got != 1 {
		t.Fatalf("第二轮不应再向已知不支持的渠道拨号，实际累计 %d 次", got)
	}
	if got := recorderB.hitCount(); got != 2 {
		t.Fatalf("第二轮支持渠道被调累计 %d 次，期望 2", got)
	}
	if got := strings.Join(recorderB.seenEfforts(), ","); got != "max,max" {
		t.Fatalf("两轮实际发送强度 = %q，期望均为 max", got)
	}
	for _, attempt := range second.Attempts {
		if attempt.ProviderID == providerA {
			t.Fatalf("已知不支持的候选不应留失败留痕: %+v", attempt)
		}
	}
	if atomic.LoadInt32(&selectCalls) != 2 {
		t.Fatalf("Select 调用 %d 次，期望 2（每轮切换一次）", selectCalls)
	}
	if got := atomic.LoadInt32(&failures); got != 0 {
		t.Fatalf("能力不匹配不得计入供应商健康度，实际 %d 次", got)
	}
}

// TestEffortCapabilityExhaustedDiagnosticAndCachedSkip 验证无支持渠道时返回安全可诊断的参数不匹配错误，
// 且下一轮同档直接诊断、不重拨上游。
func TestEffortCapabilityExhaustedDiagnosticAndCachedSkip(t *testing.T) {
	const (
		providerID = int64(940040111)
		model      = "effort-cap-model-b"
	)
	recorder := &effortRecorder{}
	server := newEffortServer(t, recorder, func(_, effort string) effortReply {
		if effort == "high" {
			return effortReply{status: http.StatusOK, body: `{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`}
		}
		return effortReply{status: http.StatusBadRequest, body: `{"error":{"message":"不支持的 reasoning.effort: 'max' (可选: low, medium, high)","trace":"UPSTREAM_RAW_SECRET"}}`}
	})
	candidate := effortCandidate(providerID, "渠道甲", server.URL, "sk-effort-b", convert.ProviderOpenAICompatible, 3)
	var failures int32
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  PlanFacts{Client: effortChatClient(model, "max")},
		Limits: Limits{RetryDelay: time.Millisecond},
		RecordFailure: func(context.Context, *Failure) {
			atomic.AddInt32(&failures, 1)
		},
	}

	result, err := Forward(context.Background(), nil, candidate, deps)
	if err == nil {
		t.Fatal("没有支持渠道时应返回错误，不得伪造成功")
	}
	if result == nil || len(result.Attempts) != 1 {
		t.Fatalf("应留下 1 条真实尝试留痕，实际 %+v", result)
	}
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("错误应可识别为 *Failure: %v", err)
	}
	if failure.StatusCode != http.StatusBadRequest || failure.Category != CategoryProviderUnsupportedInput || !failure.Internal {
		t.Fatalf("诊断失败归因不对: %+v", failure)
	}
	if failure.Body != "" {
		t.Fatalf("安全诊断失败不得携带原始错误体: %q", failure.Body)
	}
	if !strings.Contains(failure.Message, "reasoning.effort") || !strings.Contains(failure.Message, `"max"`) ||
		!strings.Contains(failure.Message, "low, medium, high") {
		t.Fatalf("诊断信息不完整: %q", failure.Message)
	}
	if strings.Contains(failure.Message, "UPSTREAM_RAW_SECRET") {
		t.Fatalf("诊断信息泄漏原始错误体: %q", failure.Message)
	}
	if !strings.Contains(err.Error(), "reasoning.effort") || strings.Contains(err.Error(), "UPSTREAM_RAW_SECRET") {
		t.Fatalf("错误文案应可诊断且不含原始错误体: %q", err.Error())
	}
	if got := recorder.hitCount(); got != 1 {
		t.Fatalf("不得同家重试，实际调用 %d 次（重试上限 3）", got)
	}

	secondResult, err := Forward(context.Background(), nil, candidate, deps)
	if err == nil {
		t.Fatal("缓存已记住不支持，第二轮仍应返回参数不匹配错误")
	}
	if secondResult != nil {
		t.Fatalf("已知不支持且无候选时不应产生新尝试结果: %+v", secondResult)
	}
	var secondFailure *Failure
	if !errors.As(err, &secondFailure) || secondFailure.StatusCode != http.StatusBadRequest ||
		!strings.Contains(secondFailure.Message, "low, medium, high") {
		t.Fatalf("第二轮缓存诊断不对: %v", err)
	}
	if got := recorder.hitCount(); got != 1 {
		t.Fatalf("第二轮不应再浪费上游调用，实际累计 %d 次", got)
	}
	if got := atomic.LoadInt32(&failures); got != 0 {
		t.Fatalf("能力不匹配不得计入供应商健康度，实际 %d 次", got)
	}

	deps.Facts = PlanFacts{Client: effortChatClient(model, "xhigh")}
	if _, err := Forward(context.Background(), nil, candidate, deps); err == nil {
		t.Fatal("同范围另一不在支持枚举内的档位也应直接诊断")
	} else {
		var otherUnsupported *Failure
		if !errors.As(err, &otherUnsupported) || !strings.Contains(otherUnsupported.Message, `"xhigh"`) ||
			!strings.Contains(otherUnsupported.Message, "low, medium, high") {
			t.Fatalf("另一档位缓存诊断不对: %v", err)
		}
	}
	if got := recorder.hitCount(); got != 1 {
		t.Fatalf("已知支持枚举外的档位不应拨号，实际累计 %d 次", got)
	}

	deps.Facts = PlanFacts{Client: effortChatClient(model, "high")}
	if _, err := Forward(context.Background(), nil, candidate, deps); err != nil {
		t.Fatalf("枚举内的档位应正常放行并成功: %v", err)
	}
	if got := recorder.hitCount(); got != 2 {
		t.Fatalf("枚举内的档位应真实拨号，实际累计 %d 次（期望 2）", got)
	}
}

// TestEffortCapabilityNoLearnWithoutEnumOrFromNonValidationStatus 验证无明确枚举、鉴权/配额状态不学习。
func TestEffortCapabilityNoLearnWithoutEnumOrFromNonValidationStatus(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "无明确枚举",
			status: http.StatusBadRequest,
			body:   `{"error":{"message":"reasoning.effort 'max' is not supported on this model","param":"reasoning.effort"}}`,
		},
		{
			name:   "配额拒绝",
			status: http.StatusTooManyRequests,
			body:   `{"error":{"message":"quota exceeded: reasoning_effort 'max'; supported values are: low, medium"}}`,
		},
		{
			name:   "鉴权拒绝",
			status: http.StatusUnauthorized,
			body:   `{"error":{"message":"authentication failed: reasoning_effort 'max' unsupported; supported values are: low, medium"}}`,
		},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := int64(940040120 + index)
			model := fmt.Sprintf("effort-cap-model-c%d", index)
			recorder := &effortRecorder{}
			server := newEffortServer(t, recorder, func(_, _ string) effortReply {
				return effortReply{status: tc.status, body: tc.body}
			})
			candidate := effortCandidate(id, "渠道丙", server.URL, fmt.Sprintf("sk-effort-c%d", index), convert.ProviderOpenAICompatible, 1)
			deps := Deps{
				Dial:   newTestDial(t),
				Facts:  PlanFacts{Client: effortChatClient(model, "max")},
				Limits: Limits{RetryDelay: time.Millisecond},
			}
			for round := 0; round < 2; round++ {
				if _, err := Forward(context.Background(), nil, candidate, deps); err == nil {
					t.Fatalf("第 %d 轮应失败", round+1)
				}
			}
			if got := recorder.hitCount(); got != 2 {
				t.Fatalf("未学习场景每轮都应真实拨号（累计 %d 次，期望 2）", got)
			}
		})
	}
}

// TestEffortCapabilityLeavesUnspecifiedAndOtherParametersAlone 验证未指定档位与其它参数拒绝都不进入学习。
func TestEffortCapabilityLeavesUnspecifiedAndOtherParametersAlone(t *testing.T) {
	cases := []struct {
		name   string
		client ClientRequest
		body   string
	}{
		{
			name: "未指定档位",
			client: func() ClientRequest {
				client := chatClient(`{"model":"effort-cap-model-unset","messages":[{"role":"user","content":"ping"}]}`)
				client.Model = "effort-cap-model-unset"
				return client
			}(),
			body: `{"error":{"message":"reasoning.effort 'max' is not supported; supported values are: low, medium"}}`,
		},
		{
			name:   "其它参数被拒",
			client: effortChatClient("effort-cap-model-other", "max"),
			body:   `{"error":{"message":"Unsupported value: 'high' is not supported for text.verbosity. Supported values are: 'low' and 'medium'.","param":"text.verbosity"}}`,
		},
	}
	for index, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &effortRecorder{}
			server := newEffortServer(t, recorder, func(_, _ string) effortReply {
				return effortReply{status: http.StatusBadRequest, body: tc.body}
			})
			candidate := effortCandidate(int64(940040180+index), "渠道", server.URL, fmt.Sprintf("sk-effort-other-%d", index), convert.ProviderOpenAICompatible, 1)
			deps := Deps{
				Dial:   newTestDial(t),
				Facts:  PlanFacts{Client: tc.client},
				Limits: Limits{RetryDelay: time.Millisecond},
			}
			for round := 0; round < 2; round++ {
				if _, err := Forward(context.Background(), nil, candidate, deps); err == nil {
					t.Fatalf("第 %d 轮应失败", round+1)
				}
			}
			if got := recorder.hitCount(); got != 2 {
				t.Fatalf("不应学习该拒绝，两轮都应真实拨号（累计 %d 次，期望 2）", got)
			}
		})
	}
}

// TestEffortCapabilityExpiresAndRetries 验证记忆有 TTL，过期后重新尝试上游。
func TestEffortCapabilityExpiresAndRetries(t *testing.T) {
	const (
		providerID = int64(940040131)
		model      = "effort-cap-model-exp"
	)
	recorder := &effortRecorder{}
	server := newEffortServer(t, recorder, func(_, _ string) effortReply {
		return effortReply{status: http.StatusBadRequest, body: `{"error":{"message":"reasoning.effort 'max' not supported; supported values are: low, medium"}}`}
	})
	candidate := effortCandidate(providerID, "渠道丁", server.URL, "sk-effort-exp", convert.ProviderOpenAICompatible, 1)
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var failures int32
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  PlanFacts{Client: effortChatClient(model, "max")},
		Limits: Limits{RetryDelay: time.Millisecond},
		Now:    func() time.Time { return clock },
		RecordFailure: func(context.Context, *Failure) {
			atomic.AddInt32(&failures, 1)
		},
	}

	if _, err := Forward(context.Background(), nil, candidate, deps); err == nil {
		t.Fatal("首次拒绝应返回失败")
	}
	if got := recorder.hitCount(); got != 1 {
		t.Fatalf("首次应真实拨号 1 次，实际 %d", got)
	}

	clock = clock.Add(effortCapabilityTTL - time.Second)
	if _, err := Forward(context.Background(), nil, candidate, deps); err == nil {
		t.Fatal("过期前仍应返回诊断失败")
	}
	if got := recorder.hitCount(); got != 1 {
		t.Fatalf("过期前不应再次拨号，实际累计 %d 次", got)
	}

	clock = clock.Add(2 * time.Second)
	if _, err := Forward(context.Background(), nil, candidate, deps); err == nil {
		t.Fatal("过期后重试仍被拒，应返回失败")
	}
	if got := recorder.hitCount(); got != 2 {
		t.Fatalf("过期后应重新尝试上游，实际累计 %d 次（期望 2）", got)
	}
	if got := atomic.LoadInt32(&failures); got != 0 {
		t.Fatalf("能力不匹配不得计入供应商健康度，实际 %d 次", got)
	}
}

// TestEffortCapabilityScopeKeyIsolation 钉住缓存键隔离的所有维度：Provider、重定向后实际模型、
// 目标端点、凭据范围、协议与档位，任一不同都不得共用学习结果。
func TestEffortCapabilityScopeKeyIsolation(t *testing.T) {
	client := effortChatClient("m-scope", "max")
	provider := Provider{
		ID:   940040141,
		Name: "范围渠道",
		Type: convert.ProviderOpenAICompatible,
		Key:  "sk-scope-a",
		URL:  "https://upstream.example.com",
	}
	endpoint := Endpoint{ID: 7, URL: "https://upstream.example.com/v1"}
	build := func(c ClientRequest, p Provider, e Endpoint) *Plan {
		t.Helper()
		plan, err := BuildPlan(PlanInput{Client: c, Target: Target{Provider: p, Endpoint: e}, ConversionEnabled: true})
		if err != nil {
			t.Fatalf("BuildPlan 失败: %v", err)
		}
		return plan
	}
	baseKey, effort, ok := planEffortKey(build(client, provider, endpoint))
	if !ok || effort != "max" {
		t.Fatalf("基准计划应识别 max: ok=%v effort=%q", ok, effort)
	}
	if again, _, ok := planEffortKey(build(client, provider, endpoint)); !ok || again != baseKey {
		t.Fatal("同范围同档位应得到同一缓存键")
	}

	otherProviderID := provider
	otherProviderID.ID++
	if key, _, _ := planEffortKey(build(client, otherProviderID, endpoint)); key == baseKey {
		t.Fatal("不同 Provider 不得共用缓存键")
	}

	otherKey := provider
	otherKey.Key = "sk-scope-b"
	if key, _, _ := planEffortKey(build(client, otherKey, endpoint)); key == baseKey {
		t.Fatal("不同凭据范围不得共用缓存键")
	}

	otherEndpointID := endpoint
	otherEndpointID.ID++
	if key, _, _ := planEffortKey(build(client, provider, otherEndpointID)); key == baseKey {
		t.Fatal("不同端点 id 不得共用缓存键")
	}
	otherEndpointURL := endpoint
	otherEndpointURL.URL = "https://upstream.example.com/v2"
	if key, _, _ := planEffortKey(build(client, provider, otherEndpointURL)); key == baseKey {
		t.Fatal("不同端点 URL 不得共用缓存键")
	}

	otherModel := effortChatClient("m-scope-2", "max")
	if key, _, _ := planEffortKey(build(otherModel, provider, endpoint)); key == baseKey {
		t.Fatal("不同实际模型不得共用缓存键")
	}

	redirectA := provider
	redirectA.ModelRedirects = json.RawMessage(`[{"matchType":"exact","source":"m-scope","target":"upstream-a"}]`)
	redirectB := provider
	redirectB.ModelRedirects = json.RawMessage(`[{"matchType":"exact","source":"m-scope","target":"upstream-b"}]`)
	redirectKeyA, _, okA := planEffortKey(build(client, redirectA, endpoint))
	redirectKeyB, _, okB := planEffortKey(build(client, redirectB, endpoint))
	if !okA || !okB || redirectKeyA == baseKey || redirectKeyB == baseKey || redirectKeyA == redirectKeyB {
		t.Fatalf("重定向后实际模型未参与缓存键隔离: ok=%v/%v", okA, okB)
	}
	redirectSameTarget := provider
	redirectSameTarget.ModelRedirects = json.RawMessage(`[{"matchType":"exact","source":"m-scope-other","target":"upstream-a"}]`)
	otherSourceClient := effortChatClient("m-scope-other", "max")
	if key, _, ok := planEffortKey(build(otherSourceClient, redirectSameTarget, endpoint)); !ok || key != redirectKeyA {
		t.Fatalf("重定向到同一实际模型应共享缓存键: ok=%v", ok)
	}

	otherEffort := effortChatClient("m-scope", "high")
	if key, _, ok := planEffortKey(build(otherEffort, provider, endpoint)); !ok || key != baseKey {
		t.Fatalf("同一能力范围的不同档位应共用范围键、由支持枚举判断命中: ok=%v", ok)
	}

	otherProtocol := provider
	otherProtocol.Type = convert.ProviderCodex
	responsesClient := effortResponsesClient("m-scope", "max", false)
	if key, _, ok := planEffortKey(build(responsesClient, otherProtocol, endpoint)); !ok || key == baseKey {
		t.Fatalf("不同协议线不得共用缓存键: ok=%v", ok)
	}
}

// TestEffortCapabilityCacheIsBoundedAndExpires 验证记忆容量有界、按最早过期淘汰，且到期自动失效。
func TestEffortCapabilityCacheIsBoundedAndExpires(t *testing.T) {
	clock := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	cache := newEffortCapabilityCache(time.Minute, 2)
	key1 := effortCapabilityKey{providerID: 1}
	key2 := effortCapabilityKey{providerID: 2}
	key3 := effortCapabilityKey{providerID: 3}
	cache.remember(key1, []string{"low"}, clock)
	cache.remember(key2, []string{"low", "medium"}, clock.Add(time.Second))
	cache.remember(key3, []string{"high"}, clock.Add(2*time.Second))
	if got := len(cache.entries); got != 2 {
		t.Fatalf("缓存容量应有界为 2，实际 %d", got)
	}
	if _, ok := cache.lookup(key1, clock.Add(2*time.Second)); ok {
		t.Fatal("容量满时应淘汰最早过期的条目")
	}
	if supported, ok := cache.lookup(key2, clock.Add(2*time.Second)); !ok || strings.Join(supported, ",") != "low,medium" {
		t.Fatalf("未过期条目不应丢失: ok=%v supported=%v", ok, supported)
	}
	if _, ok := cache.lookup(key2, clock.Add(time.Minute+time.Second)); ok {
		t.Fatal("超过 TTL 的条目应失效")
	}
}

// TestEffortCapabilityRedirectedModelIsolation 验证重定向后的实际模型不同则不共用学习结果。
func TestEffortCapabilityRedirectedModelIsolation(t *testing.T) {
	const providerID = int64(940040151)
	recorder := &effortRecorder{}
	server := newEffortServer(t, recorder, func(model, _ string) effortReply {
		if model == "upstream-a" {
			return effortReply{status: http.StatusBadRequest, body: `{"error":{"message":"不支持的 reasoning.effort: 'max' (可选: low, high)","type":"invalid_request_error"}}`}
		}
		return effortReply{status: http.StatusOK, body: `{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`}
	})
	provider := Provider{
		ID:               providerID,
		Name:             "重定向渠道",
		Type:             convert.ProviderOpenAICompatible,
		Key:              "sk-effort-redirect",
		URL:              server.URL,
		MaxRetryAttempts: intPointer(1),
		ModelRedirects: json.RawMessage(`[
			{"matchType":"exact","source":"client-a","target":"upstream-a"},
			{"matchType":"exact","source":"client-b","target":"upstream-b"}
		]`),
	}
	clientA := effortChatClient("client-a", "max")
	clientB := effortChatClient("client-b", "max")
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  PlanFacts{Client: clientA},
		Limits: Limits{RetryDelay: time.Millisecond},
	}
	candidate := &Candidate{Provider: provider}

	if _, err := Forward(context.Background(), nil, candidate, deps); err == nil {
		t.Fatal("upstream-a 应拒绝 max")
	}
	if _, err := Forward(context.Background(), nil, candidate, deps); err == nil {
		t.Fatal("同范围第二轮应命中缓存诊断")
	}
	if got := recorder.hitCount(); got != 1 {
		t.Fatalf("同模型同档位第二轮不应再拨号，累计 %d 次", got)
	}

	deps.Facts = PlanFacts{Client: clientB}
	result, err := Forward(context.Background(), nil, candidate, deps)
	if err != nil {
		t.Fatalf("重定向到另一个实际模型应重新尝试并成功: %v", err)
	}
	if result.Provider.ID != providerID {
		t.Fatalf("最终渠道 = %d", result.Provider.ID)
	}
	if got := strings.Join(recorder.seenModels(), ","); got != "upstream-a,upstream-b" {
		t.Fatalf("上游实际收到模型 = %q", got)
	}
	if got := strings.Join(recorder.seenEfforts(), ","); got != "max,max" {
		t.Fatalf("重定向后仍须保持原强度 max，实收 %q", got)
	}
}

// TestEffortCapabilityUsesFinalRequestBodyAfterOverride 验证显式供应商覆写优先：
// 学习/跳过基于覆写后的最终实际请求值，不基于客户端原始值。
func TestEffortCapabilityUsesFinalRequestBodyAfterOverride(t *testing.T) {
	const (
		providerID = int64(940040161)
		model      = "gpt-effort-override"
	)
	recorder := &effortRecorder{}
	server := newEffortServer(t, recorder, func(_, effort string) effortReply {
		if effort == "high" {
			return effortReply{status: http.StatusBadRequest, body: `{"error":{"message":"Unsupported value: 'high' is not supported for reasoning.effort. Supported values are: 'max' and 'low'."}}`}
		}
		return effortReply{status: http.StatusOK, body: `{"id":"resp_1","output":[{"type":"message","content":[]}]}`}
	})
	client := effortResponsesClient(model, "max", false)
	provider := Provider{
		ID:                             providerID,
		Name:                           "覆写渠道",
		Type:                           convert.ProviderCodex,
		Key:                            "sk-effort-override",
		URL:                            server.URL,
		MaxRetryAttempts:               intPointer(1),
		CodexReasoningEffortPreference: "high",
	}
	candidate := &Candidate{Provider: provider}
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  PlanFacts{Client: client, Overrides: NewProviderOverrideApplier("/v1/responses")},
		Limits: Limits{RetryDelay: time.Millisecond},
	}

	for round := 0; round < 2; round++ {
		if _, err := Forward(context.Background(), nil, candidate, deps); err == nil {
			t.Fatalf("第 %d 轮覆写后的 high 被拒，应失败", round+1)
		}
	}
	if got := strings.Join(recorder.seenEfforts(), ","); got != "high" {
		t.Fatalf("客户端 max 经显式覆写后应只发送 high 并只拨一次，实收 %q", got)
	}

	candidate.Provider.CodexReasoningEffortPreference = "max"
	deps.Facts.Overrides = NewProviderOverrideApplier("/v1/responses")
	if _, err := Forward(context.Background(), nil, candidate, deps); err != nil {
		t.Fatalf("覆写改为 max 后不应复用 high 的学习结果，应真实发送并成功: %v", err)
	}
	if got := strings.Join(recorder.seenEfforts(), ","); got != "high,max" {
		t.Fatalf("覆写改为 max 后实际发送强度不对: %q", got)
	}
}

// TestEffortCapabilityHedgeSkipsKnownUnsupportedWithoutDial 验证竞速路径同样学习、换路，且下一轮跳过已知不支持候选。
func TestEffortCapabilityHedgeSkipsKnownUnsupportedWithoutDial(t *testing.T) {
	const (
		providerA = int64(940040171)
		providerB = int64(940040172)
		model     = "gpt-effort-hedge"
	)
	recorderA := &effortRecorder{}
	serverA := newEffortServer(t, recorderA, func(_, _ string) effortReply {
		return effortReply{status: http.StatusBadRequest, body: `{"error":{"message":"Unsupported value: 'max' is not supported for reasoning.effort. Supported values are: 'low' and 'medium'.","param":"reasoning.effort"}}`}
	})
	recorderB := &effortRecorder{}
	chunks := strings.Join(responsesStreamChunks(), "")
	serverB := newEffortServer(t, recorderB, func(_, _ string) effortReply {
		return effortReply{status: http.StatusOK, contentType: "text/event-stream", body: chunks}
	})

	initial := effortCandidate(providerA, "竞速甲", serverA.URL, "sk-effort-h1", convert.ProviderCodex, 1)
	second := effortCandidate(providerB, "竞速乙", serverB.URL, "sk-effort-h2", convert.ProviderCodex, 1)
	initial.Provider.FirstByteTimeoutStreamingMS = 0
	client := effortResponsesClient(model, "max", true)

	var failures int32
	run := func() *StreamResult {
		t.Helper()
		harness := newHedgeHarness(t)
		harness.deps.Facts = PlanFacts{Client: client}
		harness.deps.RecordFailure = func(context.Context, *Failure) {
			atomic.AddInt32(&failures, 1)
		}
		harness.options.Format = convert.FormatResponse
		harness.setSelect([]*Candidate{second})
		result, err := ForwardStreamHedge(context.Background(), harness.pc, initial, harness.deps, harness.options, harness.cfg)
		if err != nil {
			t.Fatalf("竞速应换到支持原档的渠道: %v", err)
		}
		if result == nil || result.Stream == nil {
			t.Fatalf("应拿到可读流: %+v", result)
		}
		if _, completion := consumeStream(t, result.Stream); completion.Err != nil {
			t.Fatalf("流终态异常: %v", completion.Err)
		}
		return result
	}

	first := run()
	if first.Provider.ID != providerB {
		t.Fatalf("首轮胜者 = %d，期望 %d", first.Provider.ID, providerB)
	}
	if got := recorderA.hitCount(); got != 1 {
		t.Fatalf("竞速甲应被拒一次，实际 %d", got)
	}
	if got := recorderB.hitCount(); got != 1 {
		t.Fatalf("竞速乙应被调一次，实际 %d", got)
	}
	if got := strings.Join(recorderB.seenEfforts(), ","); got != "max" {
		t.Fatalf("竞速乙收到强度 = %q，期望原样 max", got)
	}

	secondResult := run()
	if secondResult.Provider.ID != providerB {
		t.Fatalf("第二轮胜者 = %d，期望 %d", secondResult.Provider.ID, providerB)
	}
	if got := recorderA.hitCount(); got != 1 {
		t.Fatalf("第二轮不应再向已知不支持的竞速甲拨号，累计 %d 次", got)
	}
	if got := recorderB.hitCount(); got != 2 {
		t.Fatalf("第二轮竞速乙累计 %d 次，期望 2", got)
	}
	for _, attempt := range secondResult.Attempts {
		if attempt.ProviderID == providerA {
			t.Fatalf("被缓存跳过的候选不应留失败留痕: %+v", attempt)
		}
	}
	if got := atomic.LoadInt32(&failures); got != 0 {
		t.Fatalf("竞速能力不匹配不得计入供应商健康度，实际 %d 次", got)
	}
}
