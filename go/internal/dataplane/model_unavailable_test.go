package dataplane

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
)

func precommitFailure(reason gate.FailReason, body string) *forward.Failure {
	return &forward.Failure{Err: &gate.PrecommitError{Reason: reason}, Body: body}
}

// TestIsUpstreamModelUnavailableRecognizesOnlyProvenGateErrors 钉住判据：只认提交前 gate_error
// 里精确的 error.code / response.error.code = model_not_found，不猜自由文案与普通错误。
func TestIsUpstreamModelUnavailableRecognizesOnlyProvenGateErrors(t *testing.T) {
	cases := []struct {
		name    string
		failure *forward.Failure
		want    bool
	}{
		{
			name:    "error.code",
			failure: precommitFailure(gate.FailGateError, `{"error":{"code":"model_not_found"}}`),
			want:    true,
		},
		{
			name:    "response.error.code",
			failure: precommitFailure(gate.FailGateError, `{"response":{"error":{"code":"model_not_found"}}}`),
			want:    true,
		},
		{
			name:    "其他 code",
			failure: precommitFailure(gate.FailGateError, `{"error":{"code":"invalid_request_error"}}`),
		},
		{
			name:    "自由文案",
			failure: precommitFailure(gate.FailGateError, `{"error":{"message":"model not found"}}`),
		},
		{
			name:    "非 gate_error",
			failure: precommitFailure(gate.FailEmptyStream, `{"error":{"code":"model_not_found"}}`),
		},
		{
			name:    "server_error",
			failure: &forward.Failure{TransientUpstreamError: true, Body: `{"error":{"code":"server_error"}}`},
		},
		{
			name:    "nil",
			failure: nil,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := isUpstreamModelUnavailable(testCase.failure); got != testCase.want {
				t.Errorf("isUpstreamModelUnavailable = %v，期望 %v", got, testCase.want)
			}
		})
	}
}

// TestWrapRecordFailureKeepsCircuitRecordingAndMarksScope 钉住接缝：原熔断记账恰好调用一次，
// 提示按 key/格式/模型隔离，非 model_not_found 失败不写提示。
func TestWrapRecordFailureKeepsCircuitRecordingAndMarksScope(t *testing.T) {
	hints := route.NewModelUnavailableHints(nil)
	facts := SelectionFacts{KeyID: 2, Format: convert.FormatClaude, Model: "m"}
	var calls atomic.Int64
	record := wrapRecordFailure(facts, hints, func(context.Context, *forward.Failure) {
		calls.Add(1)
	})
	scope := route.ModelUnavailableScope{KeyID: 2, Format: convert.FormatClaude, Model: "m"}

	record(context.Background(), &forward.Failure{
		ProviderID: 7,
		Err:        &gate.PrecommitError{Reason: gate.FailGateError},
		Body:       `{"error":{"code":"model_not_found"}}`,
	})
	if got := calls.Load(); got != 1 {
		t.Fatalf("原熔断记账应恰好调用一次，实际 %d", got)
	}
	active := hints.UnavailableProviders(scope)
	if !active[7] {
		t.Fatalf("model_not_found 应记入提示，实际 %v", active)
	}

	record(context.Background(), &forward.Failure{
		ProviderID: 8,
		Err:        &gate.PrecommitError{Reason: gate.FailGateError},
		Body:       `{"error":{"code":"invalid_request_error"}}`,
	})
	if got := calls.Load(); got != 2 {
		t.Fatalf("原熔断记账应继续被调用，实际 %d", got)
	}
	if hints.UnavailableProviders(scope)[8] {
		t.Error("非 model_not_found 不得写入提示")
	}
	if hints.UnavailableProviders(route.ModelUnavailableScope{KeyID: 3, Format: facts.Format, Model: facts.Model})[7] {
		t.Error("提示必须按 key 隔离")
	}
}

// TestModelUnavailableGateErrorMarksHintThroughForward 走真实数据面：上游流内 response.failed
// 带 model_not_found 时，转发回调应保留熔断记账并写入提示表。
func TestModelUnavailableGateErrorMarksHintThroughForward(t *testing.T) {
	upstream := newCompactTestUpstream(t, compactTestSSE(
		`{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"model_not_found","message":"model not found"}}}`,
	))
	source := &checkpointTestSource{}
	source.set(checkpointTestRouteProvider(7, upstream.server.URL, "key-a", 0))
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstream.server.URL, key: "key-a"})
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	handler, _ := newCheckpointTestHandler(
		t, source, candidates, checkpointTestDefaultAuth(), func() time.Time { return now }, false,
	)
	hints := route.NewModelUnavailableHints(func() time.Time { return now })
	handler.options.ModelUnavailable = hints
	var recorded atomic.Int64
	handler.options.Forward.RecordFailure = func(context.Context, *forward.Failure) {
		recorded.Add(1)
	}

	body := `{"model":"` + compactTestModel + `","stream":true,"input":[` +
		`{"type":"message","role":"user","content":"hi"}]}`
	recorder := checkpointTestPost(t, handler, "/v1/responses", body, checkpointTestClientKey)
	if recorder.Code == http.StatusOK {
		t.Fatalf("带 model_not_found 的流不应成功，实际 200：%s", recorder.Body.String())
	}
	if got := recorded.Load(); got != 1 {
		t.Fatalf("原熔断记账应恰好调用一次，实际 %d", got)
	}
	scope := route.ModelUnavailableScope{KeyID: 2, Format: convert.FormatResponse, Model: compactTestModel}
	if !hints.UnavailableProviders(scope)[7] {
		t.Errorf("真实转发失败后应写入提示，实际 %v", hints.UnavailableProviders(scope))
	}
	if hints.UnavailableProviders(route.ModelUnavailableScope{KeyID: 2, Format: convert.FormatResponse, Model: "other"})[7] {
		t.Error("提示必须按请求模型隔离")
	}
}
