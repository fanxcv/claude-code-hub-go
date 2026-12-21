package dataplane

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
)

func routeResultWithHealthyCount(count int) route.Result {
	return route.Result{Context: route.DecisionContext{AfterHealthCheck: count}}
}

func TestSingleSelectedCandidateRequiresOneHealthyProvider(t *testing.T) {
	state := &RequestState{}
	if singleSelectedCandidate(state, 7) {
		t.Fatal("没有选路留痕时不得认定为唯一候选")
	}
	state.recordSelection(7, routeResultWithHealthyCount(1))
	if !singleSelectedCandidate(state, 7) {
		t.Fatal("afterHealthCheck=1 应认定为唯一候选")
	}
	state.recordSelection(8, routeResultWithHealthyCount(2))
	if singleSelectedCandidate(state, 8) {
		t.Fatal("afterHealthCheck=2 不得认定为唯一候选")
	}
}

func TestAmbiguousRetryReplaySafetyRejectsHostedTools(t *testing.T) {
	hosted := map[string]any{
		"model": "gpt-5-codex",
		"input": "ping",
		"tools": []any{map[string]any{"type": "web_search"}},
	}
	if checkpointContinuationReplaySafe("/v1/responses", hosted) {
		t.Fatal("托管工具请求不得视为可安全重放")
	}
	local := map[string]any{
		"model": "gpt-5-codex",
		"input": "ping",
		"tools": []any{map[string]any{"type": "function", "name": "lookup"}},
	}
	if !checkpointContinuationReplaySafe("/v1/responses", local) {
		t.Fatal("仅本地 function 工具的普通 Responses 请求应允许一次补试")
	}
	compaction := map[string]any{
		"model": "gpt-5-codex",
		"input": []any{map[string]any{"type": "compaction_trigger"}},
	}
	if checkpointContinuationReplaySafe("/v1/responses", compaction) {
		t.Fatal("压缩触发请求不得视为可安全重放")
	}
}

func TestSingleCandidateHedgeRetriesOnlySafePrecommit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		first     compactTestResponse
		wantHits  int
		wantError bool
	}{
		{name: "ambiguous precommit gets one retry",
			first: compactTestSSE(`{"type":"error","error":{"message":"upstream failure"}}`), wantHits: 2},
		{name: "real HTTP 502 stays single attempt",
			first:    compactTestResponse{status: http.StatusBadGateway, contentType: "application/json", body: `{"error":{"message":"unavailable"}}`},
			wantHits: 1, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := newCheckpointTestScriptedUpstream(t, []checkpointTestScriptedResponse{
				{response: tc.first}, {response: checkpointTestNormalSSE()},
			})
			source := &checkpointTestSource{}
			source.set(checkpointTestRouteProvider(7, upstream.server.URL, "test-key", 0))
			candidates := newCheckpointTestCandidateSource(nil)
			candidates.set(7, checkpointTestCandidateSpec{url: upstream.server.URL, key: "test-key", attempts: 10, firstByteMS: 1000})
			handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, true)
			pc, err := pctx.New(pctx.Init{Method: http.MethodPost, Path: "/v1/responses"})
			if err != nil {
				t.Fatal(err)
			}
			state := &RequestState{PC: pc}
			state.recordSelection(7, routeResultWithHealthyCount(1))
			deps := handler.options.Forward
			deps.Facts = forward.PlanFacts{Client: forward.ClientRequest{
				Method: http.MethodPost, Path: "/v1/responses", Headers: pc.Headers().Clone(), Format: convert.FormatResponse,
				Model: compactTestModel, Body: []byte(`{"model":"` + compactTestModel + `","stream":true,"input":"ping"}`), HasBody: true,
			}}
			deps.Limits.RetryDelay = time.Millisecond
			candidate := candidates.candidate(7)
			spec := routeSpec{Policy: guard.ChatPolicy()}
			if _, enabled := handler.hedgeDecision(context.Background(), spec, deps, candidate, state); !enabled {
				t.Fatal("夹具必须先满足竞速开启条件，才能验证唯一候选的串行回退")
			}
			options := handler.options.Stream
			options.Format = convert.FormatResponse
			options.AmbiguousRetrySafe = true
			stream, err := handler.forwardStream(context.Background(), pc, candidate, deps, options, spec, state, checkpointConstraint{})
			if (err != nil) != tc.wantError {
				t.Fatalf("转发错误 = %v，期望失败=%v", err, tc.wantError)
			}
			if stream != nil && stream.Stream != nil {
				_ = stream.Stream.Close()
			}
			if got := upstream.hitCount(); got != tc.wantHits {
				t.Fatalf("发送次数 = %d，期望 %d", got, tc.wantHits)
			}
		})
	}
}
