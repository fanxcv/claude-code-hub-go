package forward

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
)

func newAmbiguousTestFacts() PlanFacts {
	body := `{"model":"gpt-5-codex","input":"ping","stream":true}`
	return PlanFacts{Client: ClientRequest{
		Method:  http.MethodPost,
		Path:    "/v1/responses",
		Headers: newClientHeaders("content-type", "application/json"),
		Format:  convert.FormatResponse,
		Model:   "gpt-5-codex",
		Body:    []byte(body),
		HasBody: true,
	}}
}

func newAmbiguousTestPctx(t *testing.T) *pctx.Context {
	t.Helper()
	pc, err := pctx.New(pctx.Init{
		Method:  http.MethodPost,
		Path:    "/v1/responses",
		Headers: newClientHeaders("content-type", "application/json"),
	})
	if err != nil {
		t.Fatalf("构造 pctx 失败: %v", err)
	}
	return pc
}

func ambiguousTestCandidate(serverURL string, maxRetry int) *Candidate {
	return &Candidate{Provider: Provider{
		ID:               1,
		Name:             "provider",
		Type:             convert.ProviderCodex,
		Key:              "sk-test",
		URL:              serverURL,
		MaxRetryAttempts: &maxRetry,
	}}
}

func ambiguousErrorServer(t *testing.T, failAlways bool, followingError ...string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit := hits.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if hit > 1 && len(followingError) > 0 && followingError[0] != "" {
			_, _ = io.WriteString(w, followingError[0])
			return
		}
		if failAlways || hit == 1 {
			_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"upstream failure\"}}\n\n")
			return
		}
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

func TestForwardStreamRetriesAmbiguousPrecommitOnce(t *testing.T) {
	server, hits := ambiguousErrorServer(t, false)
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  newAmbiguousTestFacts(),
		Limits: Limits{RetryDelay: time.Millisecond},
	}
	result, err := ForwardStream(context.Background(), newAmbiguousTestPctx(t),
		ambiguousTestCandidate(server.URL, 10),
		deps,
		StreamOptions{Format: convert.FormatResponse, AmbiguousRetrySafe: true},
	)
	if err != nil {
		t.Fatalf("首次失败后一次补试应成功: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("上游尝试次数 = %d，期望 2", got)
	}
	if result.Stream == nil {
		t.Fatal("补试成功应返回可读流")
	}
	if _, outcome := consumeStream(t, result.Stream); outcome.Kind != TerminalCompleted {
		t.Fatalf("补试成功的终态 = %v", outcome.Kind)
	}
}

func TestForwardStreamBoundsAmbiguousRetryToOne(t *testing.T) {
	cases := []struct {
		name           string
		maxRetry       int
		allowReplay    bool
		wantHits       int32
		followingError string
	}{
		{name: "provider limit 10 still only one extra", maxRetry: 10, allowReplay: true, wantHits: 2},
		{name: "changed error cannot extend the extra retry", maxRetry: 10, allowReplay: true, wantHits: 2,
			followingError: "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"temporarily unavailable\"}}}\n\n"},
		{name: "explicit limit 1 respected", maxRetry: 1, allowReplay: true, wantHits: 1},
		{name: "unsafe replay disabled", maxRetry: 10, allowReplay: false, wantHits: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, hits := ambiguousErrorServer(t, true, tc.followingError)
			deps := Deps{
				Dial:   newTestDial(t),
				Facts:  newAmbiguousTestFacts(),
				Limits: Limits{RetryDelay: time.Millisecond},
			}
			_, err := ForwardStream(context.Background(), newAmbiguousTestPctx(t),
				ambiguousTestCandidate(server.URL, tc.maxRetry),
				deps,
				StreamOptions{Format: convert.FormatResponse, AmbiguousRetrySafe: tc.allowReplay},
			)
			if err == nil || !strings.Contains(err.Error(), "所有供应商均尝试失败") {
				t.Fatalf("全部失败应返回耗尽错误，实得 %v", err)
			}
			var failure *Failure
			if !errors.As(err, &failure) || failure.AmbiguousPrecommitError != (tc.followingError == "") {
				t.Fatalf("最终失败应保留最后一次尝试的分类，实得 %+v", failure)
			}
			if got := hits.Load(); got != tc.wantHits {
				t.Fatalf("上游尝试次数 = %d，期望 %d", got, tc.wantHits)
			}
		})
	}
}

func precommitFrameServer(t *testing.T, firstFrame, followingFrame string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hit := hits.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if hit == 1 {
			_, _ = io.WriteString(w, firstFrame)
			return
		}
		if followingFrame != "" {
			_, _ = io.WriteString(w, followingFrame)
			return
		}
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
		_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

const (
	overloadPrecommitFrame    = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n"
	serverErrorPrecommitFrame = "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"temporarily unavailable\"}}}\n\n"
	authPrecommitFrame        = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\",\"message\":\"bad key\"}}\n\n"
	quotaPrecommitFrame       = "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"insufficient_quota\",\"message\":\"no quota\"}}\n\n"
	rateLimitPrecommitFrame   = "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"slow down\"}}\n\n"
	unknownCodePrecommitFrame = "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"upstream_shed_beta\",\"message\":\"unknown\"}}\n\n"
)

func TestForwardStreamRetriesExplicitOverloadOnce(t *testing.T) {
	server, hits := precommitFrameServer(t, overloadPrecommitFrame, "")
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  newAmbiguousTestFacts(),
		Limits: Limits{RetryDelay: time.Millisecond},
	}
	result, err := ForwardStream(context.Background(), newAmbiguousTestPctx(t),
		ambiguousTestCandidate(server.URL, 10),
		deps,
		StreamOptions{Format: convert.FormatResponse, AmbiguousRetrySafe: true},
	)
	if err != nil {
		t.Fatalf("显式 overloaded_error 一次补试应成功: %v", err)
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("上游尝试次数 = %d，期望 2", got)
	}
	if result.Stream == nil {
		t.Fatal("补试成功应返回可读流")
	}
	if _, outcome := consumeStream(t, result.Stream); outcome.Kind != TerminalCompleted {
		t.Fatalf("补试成功的终态 = %v", outcome.Kind)
	}
}

func TestForwardStreamOverloadRecoveryBoundaries(t *testing.T) {
	cases := []struct {
		name           string
		firstFrame     string
		followingFrame string
		maxRetry       int
		allowReplay    bool
		retryOnly      bool
		wantHits       int32
		wantDecision   string
	}{
		{name: "second failure changes to server_error still two sends", firstFrame: overloadPrecommitFrame,
			followingFrame: serverErrorPrecommitFrame, maxRetry: 10, allowReplay: true, wantHits: 2, wantDecision: RetryDecisionRecoveryAlreadyUsed},
		{name: "persistent overload still two sends", firstFrame: overloadPrecommitFrame,
			followingFrame: overloadPrecommitFrame, maxRetry: 10, allowReplay: true, wantHits: 2, wantDecision: RetryDecisionRecoveryAlreadyUsed},
		{name: "explicit limit 1 respected", firstFrame: overloadPrecommitFrame, maxRetry: 1, allowReplay: true, wantHits: 1, wantDecision: RetryDecisionMaxAttemptsOne},
		{name: "unsafe replay disabled", firstFrame: overloadPrecommitFrame, maxRetry: 10, allowReplay: false, wantHits: 1, wantDecision: RetryDecisionUnsafeReplay},
		{name: "auth frame no overload recovery", firstFrame: authPrecommitFrame, maxRetry: 10, allowReplay: true, retryOnly: true, wantHits: 1, wantDecision: RetryDecisionTransientRetryOnly},
		{name: "quota frame no overload recovery", firstFrame: quotaPrecommitFrame, maxRetry: 10, allowReplay: true, retryOnly: true, wantHits: 1, wantDecision: RetryDecisionTransientRetryOnly},
		{name: "rate-limit frame no overload recovery", firstFrame: rateLimitPrecommitFrame, maxRetry: 10, allowReplay: true, retryOnly: true, wantHits: 1, wantDecision: RetryDecisionTransientRetryOnly},
		{name: "unknown code no overload recovery", firstFrame: unknownCodePrecommitFrame, maxRetry: 10, allowReplay: true, retryOnly: true, wantHits: 1, wantDecision: RetryDecisionTransientRetryOnly},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, hits := precommitFrameServer(t, tc.firstFrame, tc.followingFrame)
			deps := Deps{
				Dial:               newTestDial(t),
				Facts:              newAmbiguousTestFacts(),
				Limits:             Limits{RetryDelay: time.Millisecond},
				TransientRetryOnly: tc.retryOnly,
			}
			result, err := ForwardStream(context.Background(), newAmbiguousTestPctx(t),
				ambiguousTestCandidate(server.URL, tc.maxRetry),
				deps,
				StreamOptions{Format: convert.FormatResponse, AmbiguousRetrySafe: tc.allowReplay},
			)
			if err == nil {
				t.Fatal("边界用例均应返回失败")
			}
			var failure *Failure
			if !errors.As(err, &failure) || failure.RetryDecision != tc.wantDecision {
				t.Fatalf("重试决策应为 %q，实际 %+v", tc.wantDecision, failure)
			}
			if result != nil && result.Stream != nil {
				_ = result.Stream.Close()
			}
			if got := hits.Load(); got != tc.wantHits {
				t.Fatalf("上游尝试次数 = %d，期望 %d", got, tc.wantHits)
			}
		})
	}
}

func TestForwardStreamDoesNotReplayOverloadAfterCommit(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
		_, _ = io.WriteString(w, overloadPrecommitFrame)
	}))
	t.Cleanup(server.Close)
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  newAmbiguousTestFacts(),
		Limits: Limits{RetryDelay: time.Millisecond},
	}
	result, err := ForwardStream(context.Background(), newAmbiguousTestPctx(t),
		ambiguousTestCandidate(server.URL, 10),
		deps,
		StreamOptions{Format: convert.FormatResponse, AmbiguousRetrySafe: true},
	)
	if err != nil {
		t.Fatalf("提交后失败不应阻断返回流: %v", err)
	}
	if result.Stream == nil {
		t.Fatal("提交后应返回流")
	}
	_, _ = consumeStream(t, result.Stream)
	if got := hits.Load(); got != 1 {
		t.Fatalf("已交付正文后不得补试，上游尝试次数 = %d", got)
	}
}

func TestForwardLoopOverloadRecoveryDoesNotFailover(t *testing.T) {
	calls := 0
	selectCalls := 0
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  newAmbiguousTestFacts(),
		Limits: Limits{RetryDelay: time.Millisecond},
		Select: func(context.Context, []int64) (*Candidate, error) {
			selectCalls++
			next := ambiguousTestCandidate("http://127.0.0.1:2", 10)
			next.Provider.ID = 2
			return next, nil
		},
	}
	execute := func(_ context.Context, provider Provider, _ *Plan, outcome *AttemptOutcome) (*attemptResponse, *Failure) {
		calls++
		failure := &Failure{
			Category:   CategoryProviderError,
			StatusCode: http.StatusBadGateway,
			ProviderID: provider.ID,
			Attempt:    outcome.Attempt,
			Message:    "precommit failure",
		}
		if calls == 1 {
			failure.OverloadPrecommitError = true
		} else {
			failure.TransientUpstreamError = true
		}
		return nil, failure
	}
	_, err := forwardLoop(context.Background(), newAmbiguousTestPctx(t),
		ambiguousTestCandidate("http://127.0.0.1:1", 10), deps, true, execute,
		func(*Result, *attemptResponse) {})
	if err == nil {
		t.Fatal("全部失败应返回错误")
	}
	if calls != 2 || selectCalls != 0 {
		t.Fatalf("恢复后第二失败不得换家：execute=%d select=%d，期望 2/0", calls, selectCalls)
	}
}

func TestForwardLoopOverloadRecoveryOnlyOnFirstRequestSend(t *testing.T) {
	calls := 0
	selectCalls := 0
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  newAmbiguousTestFacts(),
		Limits: Limits{RetryDelay: time.Millisecond},
		Select: func(context.Context, []int64) (*Candidate, error) {
			selectCalls++
			next := ambiguousTestCandidate("http://127.0.0.1:2", 1)
			next.Provider.ID = int64(selectCalls + 1)
			return next, nil
		},
	}
	execute := func(_ context.Context, provider Provider, _ *Plan, outcome *AttemptOutcome) (*attemptResponse, *Failure) {
		calls++
		if provider.ID >= 3 {
			return &attemptResponse{}, nil
		}
		return nil, &Failure{
			Category:               CategoryProviderError,
			StatusCode:             http.StatusBadGateway,
			ProviderID:             provider.ID,
			Attempt:                outcome.Attempt,
			OverloadPrecommitError: provider.ID == 2,
			Message:                "precommit failure",
		}
	}
	_, err := forwardLoop(context.Background(), newAmbiguousTestPctx(t),
		ambiguousTestCandidate("http://127.0.0.1:1", 1), deps, true, execute,
		func(*Result, *attemptResponse) {})
	if err == nil {
		t.Fatal("全部失败应返回错误")
	}
	var failure *Failure
	if !errors.As(err, &failure) || failure.RetryDecision != RetryDecisionRequestBudgetExhausted {
		t.Fatalf("非首次请求发送不得再启补试，实际 %+v", failure)
	}
	if calls != 2 || selectCalls != 1 {
		t.Fatalf("请求预算耗尽后不得落向第三个供应商：execute=%d select=%d，期望 2/1", calls, selectCalls)
	}
}

func TestForwardLoopNoReplayOverloadNotRetried(t *testing.T) {
	calls := 0
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  newAmbiguousTestFacts(),
		Limits: Limits{RetryDelay: time.Millisecond},
	}
	execute := func(_ context.Context, provider Provider, _ *Plan, outcome *AttemptOutcome) (*attemptResponse, *Failure) {
		calls++
		return nil, &Failure{
			Category:               CategoryProviderError,
			StatusCode:             http.StatusBadGateway,
			NoReplay:               true,
			OverloadPrecommitError: true,
			ProviderID:             provider.ID,
			Attempt:                outcome.Attempt,
			Message:                "uncertain send",
		}
	}
	_, err := forwardLoop(context.Background(), newAmbiguousTestPctx(t),
		ambiguousTestCandidate("http://127.0.0.1:1", 10), deps, true, execute,
		func(*Result, *attemptResponse) {})
	if err == nil {
		t.Fatal("不可重放失败应返回错误")
	}
	var failure *Failure
	if !errors.As(err, &failure) || failure.RetryDecision != RetryDecisionNoReplay {
		t.Fatalf("NoReplay 应记录固定重试决策，实际 %+v", failure)
	}
	if calls != 1 {
		t.Fatalf("NoReplay 不得补试：execute=%d，期望 1", calls)
	}
}

func TestForwardStreamDoesNotReplayAfterCommit(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\n")
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"late failure\"}}\n\n")
	}))
	t.Cleanup(server.Close)
	deps := Deps{
		Dial:   newTestDial(t),
		Facts:  newAmbiguousTestFacts(),
		Limits: Limits{RetryDelay: time.Millisecond},
	}
	result, err := ForwardStream(context.Background(), newAmbiguousTestPctx(t),
		ambiguousTestCandidate(server.URL, 10),
		deps,
		StreamOptions{Format: convert.FormatResponse, AmbiguousRetrySafe: true},
	)
	if err != nil {
		t.Fatalf("提交后失败不应阻断返回流: %v", err)
	}
	if result.Stream == nil {
		t.Fatal("提交后应返回流")
	}
	_, _ = consumeStream(t, result.Stream)
	if got := hits.Load(); got != 1 {
		t.Fatalf("已交付正文后不得重放，上游尝试次数 = %d", got)
	}
}
