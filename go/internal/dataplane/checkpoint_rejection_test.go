package dataplane

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
)

type checkpointRejectionSelector struct {
	selection  pctx.ProviderSelection
	err        error
	chainEntry []byte
}

func (s *checkpointRejectionSelector) Select(_ context.Context, pc *pctx.Context) (pctx.ProviderSelection, error) {
	if len(s.chainEntry) > 0 {
		pc.SetSelectionChainEntry(s.chainEntry)
	}
	if s.err != nil {
		return pctx.ProviderSelection{}, s.err
	}
	pc.SetProvider(s.selection)
	return s.selection, nil
}

func (s *checkpointRejectionSelector) WithProviderFilter(func(route.Provider) bool) guard.ProviderSelector {
	return s
}

func checkpointSelectionChainEntry(t *testing.T, filtered []route.Filtered) []byte {
	t.Helper()
	item := route.Result{
		Provider: &route.Provider{ID: 8, Name: "provider-8"},
		Context:  route.DecisionContext{FilteredProviders: filtered},
	}.ChainItem()
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("序列化选路留痕失败: %v", err)
	}
	return encoded
}

func newCheckpointRejectionHandler(t *testing.T, item string) (*Handler, *compactTestUpstream, *compactTestUpstream) {
	t.Helper()
	upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(), checkpointTestCompactionJSON(item))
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
	return handler, upstreamA, upstreamB
}

func TestCheckpointOriginTemporaryFilterReturnsRecoverable503(t *testing.T) {
	const item = "sealed-temp"
	cases := []struct {
		name             string
		diagnostic       *guard.NoProviderDiagnostic
		chainEntry       func(t *testing.T) []byte
		wantStage        string
		wantFilterReason string
	}{
		{
			name: "guard diagnostic circuit open",
			diagnostic: &guard.NoProviderDiagnostic{
				RequestedModel: compactTestModel,
				Filtered: []guard.NoProviderFiltered{
					{ID: 7, Reason: string(route.ReasonCircuitOpen)},
					{ID: 8, Reason: string(route.ReasonCheckpointOriginMismatch)},
				},
			},
			wantStage:        string(checkpointRejectionStageGuardNoProvider),
			wantFilterReason: string(route.ReasonCircuitOpen),
		},
		{
			name: "initial selection context cooldown",
			chainEntry: func(t *testing.T) []byte {
				return checkpointSelectionChainEntry(t, []route.Filtered{
					{ID: 7, Reason: route.ReasonProviderErrorCooldown},
				})
			},
			wantStage:        string(checkpointRejectionStageInitialSelection),
			wantFilterReason: string(route.ReasonProviderErrorCooldown),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler, upstreamA, upstreamB := newCheckpointRejectionHandler(t, item)
			logs := &bytes.Buffer{}
			handler.logger = logx.New(logs)
			hitsA, hitsB := upstreamA.hitCount(), upstreamB.hitCount()
			if tc.diagnostic != nil {
				handler.options.Base.Provider = &checkpointRejectionSelector{
					err: guard.NewNoProviderError(route.DecisionContext{
						RequestedModel:          compactTestModel,
						TotalProviders:          2,
						ModelSupportedProviders: 2,
						FilteredProviders: []route.Filtered{
							{ID: 7, Reason: route.Reason(tc.diagnostic.Filtered[0].Reason)},
						},
					}, "responses"),
				}
			} else {
				handler.options.Base.Provider = &checkpointRejectionSelector{
					selection: pctx.ProviderSelection{
						ProviderID: 8,
						Name:       "provider-8",
						Type:       "codex",
					},
					chainEntry: tc.chainEntry(t),
				}
			}
			recorder := checkpointTestPost(t, handler, "/v1/responses", checkpointGuidanceCarryBody(item), checkpointTestClientKey)
			if recorder.Code != http.StatusServiceUnavailable {
				t.Fatalf("暂时过滤应返回 503，实际 %d：%s", recorder.Code, recorder.Body.String())
			}
			retryAfter := recorder.Header().Get("Retry-After")
			seconds, err := strconv.Atoi(retryAfter)
			if err != nil || seconds <= 0 || seconds > 60 {
				t.Fatalf("Retry-After 应为有界正整数，实际 %q", retryAfter)
			}
			body := recorder.Body.String()
			var payload struct {
				Error struct {
					Type    string         `json:"type"`
					Code    string         `json:"code"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(body), &payload); err != nil {
				t.Fatalf("错误体应为 JSON：%v（%s）", err, body)
			}
			if payload.Error.Type != "service_unavailable_error" || payload.Error.Code != "service_unavailable_error" {
				t.Fatalf("503 类型/码应为 service_unavailable_error，实际 type=%q code=%q", payload.Error.Type, payload.Error.Code)
			}
			facts, _ := payload.Error.Details["checkpoint"].(map[string]any)
			if facts == nil || facts["reason"] != checkpointReasonIssuerTemporarilyUnavailable ||
				facts["recovery"] != checkpointRecoveryRetryLater {
				t.Fatalf("机器可读检查点原因不符：%v", facts)
			}
			for _, leak := range []string{"provider-7", "provider-8", item, "key-a", "http://"} {
				if strings.Contains(body, leak) {
					t.Fatalf("拒绝体不得泄漏 %q：%s", leak, body)
				}
			}
			logOutput := logs.String()
			for _, want := range []string{
				`"classification":"issuer_temporarily_unavailable"`,
				`"rejectionStage":"` + tc.wantStage + `"`,
				`"originFilterReason":"` + tc.wantFilterReason + `"`,
				`"replaySafe":true`,
				`"retrySkippedReason":"checkpoint_constraint_rejected"`,
			} {
				if !strings.Contains(logOutput, want) {
					t.Fatalf("拒绝诊断日志缺字段 %s：%s", want, logOutput)
				}
			}
			if upstreamA.hitCount() != hitsA || upstreamB.hitCount() != hitsB {
				t.Fatalf("拒绝路径不得出站，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
			}
		})
	}
}

func TestCheckpointOriginPermanentOrUnknownFilterStays400(t *testing.T) {
	const item = "sealed-permanent"
	cases := []struct {
		name       string
		filtered   []route.Filtered
		chainEntry bool
		wantReason string
		wantStage  string
	}{
		{name: "disabled origin", filtered: []route.Filtered{{ID: 7, Reason: route.ReasonDisabled}}, wantReason: string(route.ReasonDisabled), wantStage: string(checkpointRejectionStageGuardNoProvider)},
		{name: "model not allowed", filtered: []route.Filtered{{ID: 7, Reason: route.ReasonModelNotAllowed}}, wantReason: string(route.ReasonModelNotAllowed), wantStage: string(checkpointRejectionStageGuardNoProvider)},
		{name: "endpoint unavailable", filtered: []route.Filtered{{ID: 7, Reason: route.ReasonEndpointUnavailable}}, wantReason: string(route.ReasonEndpointUnavailable), wantStage: string(checkpointRejectionStageGuardNoProvider)},
		{name: "quota/rate_limited stays permanent", filtered: []route.Filtered{{ID: 7, Reason: route.ReasonRateLimited}}, wantReason: string(route.ReasonRateLimited), wantStage: string(checkpointRejectionStageGuardNoProvider)},
		{name: "origin absent from filtered", filtered: []route.Filtered{{ID: 8, Reason: route.ReasonCheckpointOriginMismatch}}, wantReason: checkpointFilterReasonUnknown, wantStage: string(checkpointRejectionStageGuardNoProvider)},
		{name: "temp plus permanent matching origin fails closed", filtered: []route.Filtered{{ID: 7, Reason: route.ReasonCircuitOpen}, {ID: 7, Reason: route.ReasonDisabled}}, wantReason: string(route.ReasonDisabled), wantStage: string(checkpointRejectionStageGuardNoProvider)},
		{name: "conflicting permanent reasons", filtered: []route.Filtered{{ID: 7, Reason: route.ReasonDisabled}, {ID: 7, Reason: route.ReasonModelNotAllowed}}, wantReason: checkpointFilterReasonConflicting, wantStage: string(checkpointRejectionStageGuardNoProvider)},
		{name: "unknown matching reason", filtered: []route.Filtered{{ID: 7, Reason: route.Reason("unexpected_filter_reason")}}, wantReason: checkpointFilterReasonUnknown, wantStage: string(checkpointRejectionStageGuardNoProvider)},
		{name: "initial selection context disabled", filtered: []route.Filtered{{ID: 7, Reason: route.ReasonDisabled}}, chainEntry: true, wantReason: string(route.ReasonDisabled), wantStage: string(checkpointRejectionStageInitialSelection)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			handler, upstreamA, upstreamB := newCheckpointRejectionHandler(t, item)
			logs := &bytes.Buffer{}
			handler.logger = logx.New(logs)
			hitsA, hitsB := upstreamA.hitCount(), upstreamB.hitCount()
			if tc.chainEntry {
				handler.options.Base.Provider = &checkpointRejectionSelector{
					selection:  pctx.ProviderSelection{ProviderID: 8, Name: "provider-8", Type: "codex"},
					chainEntry: checkpointSelectionChainEntry(t, tc.filtered),
				}
			} else {
				handler.options.Base.Provider = &checkpointRejectionSelector{
					err: guard.NewNoProviderError(route.DecisionContext{
						RequestedModel:          compactTestModel,
						TotalProviders:          2,
						ModelSupportedProviders: 2,
						FilteredProviders:       tc.filtered,
					}, "responses"),
				}
			}
			recorder := checkpointTestPost(t, handler, "/v1/responses", checkpointGuidanceCarryBody(item), checkpointTestClientKey)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("永久/未知过滤应保持 400，实际 %d：%s", recorder.Code, recorder.Body.String())
			}
			if recorder.Header().Get("Retry-After") != "" {
				t.Fatalf("400 不应带 Retry-After：%q", recorder.Header().Get("Retry-After"))
			}
			message, facts := checkpointGuidanceClientError(t, recorder)
			if !strings.Contains(message, "checkpoint") || !strings.Contains(message, "移除") {
				t.Fatalf("既有 400 人话不得改动：%q", message)
			}
			if facts == nil || facts["reason"] != checkpointReasonIssuerUnavailable ||
				facts["recovery"] != checkpointRecoveryRestoreIssuer {
				t.Fatalf("400 机器可读原因不符：%v", facts)
			}
			logOutput := logs.String()
			for _, want := range []string{
				`"classification":"issuer_unavailable"`,
				`"rejectionStage":"` + tc.wantStage + `"`,
				`"originFilterReason":"` + tc.wantReason + `"`,
			} {
				if !strings.Contains(logOutput, want) {
					t.Fatalf("永久/未知拒绝日志缺安全固定字段 %s：%s", want, logOutput)
				}
			}
			if upstreamA.hitCount() != hitsA || upstreamB.hitCount() != hitsB {
				t.Fatalf("拒绝路径不得出站，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
			}
		})
	}
}

func TestCheckpointOriginCandidateIncompatibilityWinsOverHistoricalTemp(t *testing.T) {
	const item = "sealed-incompatible"
	upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(), checkpointTestCompactionJSON(item))
	source := &checkpointTestSource{}
	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0))
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
	handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)
	if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
		t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	hitsA := upstreamA.hitCount()
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a-rotated"})
	handler.options.Base.Provider = &checkpointRejectionSelector{
		selection:  pctx.ProviderSelection{ProviderID: 7, Name: "provider-7", Type: "codex"},
		chainEntry: checkpointSelectionChainEntry(t, []route.Filtered{{ID: 7, Reason: route.ReasonCircuitOpen}}),
	}
	recorder := checkpointTestPost(t, handler, "/v1/responses", checkpointGuidanceCarryBody(item), checkpointTestClientKey)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("凭据/端点不兼容必须保持 400，即使存在历史临时记录：%d：%s", recorder.Code, recorder.Body.String())
	}
	_, facts := checkpointGuidanceClientError(t, recorder)
	if facts == nil || facts["reason"] != checkpointReasonIssuerUnavailable || facts["recovery"] != checkpointRecoveryRestoreIssuer {
		t.Fatalf("不兼容候选不得转成 503：%v", facts)
	}
	if upstreamA.hitCount() != hitsA {
		t.Fatalf("不兼容候选不得出站，实际 A=%d", upstreamA.hitCount())
	}
}

func TestCheckpointOriginTemporaryFilterRequiresAllOriginRecordsTemporary(t *testing.T) {
	pc, err := pctx.New(pctx.Init{Method: http.MethodPost, Path: "/v1/responses"})
	if err != nil {
		t.Fatal(err)
	}
	state := &RequestState{PC: pc}
	state.PC.SetSelectionChainEntry(checkpointSelectionChainEntry(t, []route.Filtered{{ID: 7, Reason: route.ReasonCircuitOpen}}))
	temporary, reason := checkpointOriginTemporaryFilter(state, 7, &guard.NoProviderDiagnostic{
		Filtered: []guard.NoProviderFiltered{{ID: 7, Reason: string(route.ReasonProviderErrorCooldown)}},
	})
	if !temporary || reason != string(route.ReasonProviderErrorCooldown) {
		t.Fatalf("应返回白名单内确切理由，实际 temporary=%v reason=%q", temporary, reason)
	}
	temporary, reason = checkpointOriginTemporaryFilter(state, 7, nil)
	if !temporary || reason != string(route.ReasonCircuitOpen) {
		t.Fatalf("初选上下文应返回白名单内确切理由，实际 temporary=%v reason=%q", temporary, reason)
	}
	temporary, reason = checkpointOriginTemporaryFilter(state, 7, &guard.NoProviderDiagnostic{
		Filtered: []guard.NoProviderFiltered{{ID: 7, Reason: string(route.ReasonDisabled)}},
	})
	if temporary || reason != string(route.ReasonDisabled) {
		t.Fatalf("临时与永久记录并存必须 fail closed 并保留固定永久原因，实际 temporary=%v reason=%q", temporary, reason)
	}
}

func TestCheckpointTemporaryFilterReasonAllowlist(t *testing.T) {
	for _, reason := range []route.Reason{
		route.ReasonCircuitOpen,
		route.ReasonProviderErrorCooldown,
		route.ReasonAmbiguousPrecommitCooldown,
		route.ReasonSlowRateCooldown,
		route.ReasonSlowRateQuarantine,
		route.ReasonUpstreamStreamCutCooldown,
	} {
		if !checkpointTemporaryFilterReason(reason) {
			t.Fatalf("应列入临时过滤白名单：%s", reason)
		}
	}
	for _, reason := range []route.Reason{
		route.ReasonRateLimited,
		route.ReasonDisabled,
		route.ReasonExcluded,
		route.ReasonScheduleInactive,
		route.ReasonFormatTypeMismatch,
		route.ReasonProtocolConversionDisabled,
		route.ReasonTypeMismatch,
		route.ReasonModelNotAllowed,
		route.ReasonClientRestriction,
		route.ReasonEndpointUnavailable,
		route.ReasonCheckpointOriginMismatch,
		route.ReasonUpstreamModelUnavailable,
		route.ReasonNoAlternativeFailOpen,
		route.Reason("unknown_reason"),
	} {
		if checkpointTemporaryFilterReason(reason) {
			t.Fatalf("不得把非临时/未知理由当作可恢复 503：%s", reason)
		}
	}
}

func TestCheckpointGateErrorLogIncludesFixedDiagnostics(t *testing.T) {
	pc, err := pctx.New(pctx.Init{Method: http.MethodPost, Path: "/v1/responses"})
	if err != nil {
		t.Fatal(err)
	}
	state := &RequestState{PC: pc, sessionID: "session-safe-1"}
	logs := &bytes.Buffer{}
	handler := &Handler{logger: logx.New(logs)}
	constraint := checkpointConstraint{kind: checkpointConstraintOrigin, replaySafe: true}
	result := &forward.StreamResult{Result: forward.Result{Attempts: []forward.AttemptOutcome{
		{Reason: forward.ReasonRetryFailed, StatusCode: http.StatusBadGateway},
		{Reason: forward.ReasonRetryFailed, StatusCode: http.StatusBadGateway},
	}}}
	failure := &forward.Failure{
		StatusCode:             http.StatusBadGateway,
		OverloadPrecommitError: true,
		RetryDecision:          forward.RetryDecisionRecoveryAlreadyUsed,
		Err:                    &gate.PrecommitError{Reason: gate.FailGateError},
	}
	handler.logCheckpointGateError(state, constraint, result, failure)
	output := logs.String()
	for _, want := range []string{
		`"event":"dataplane.checkpoint_origin_gate_error"`,
		`"classification":"issuer_pinned_gate_error"`,
		`"failureClass":"explicit_overload"`,
		`"attempts":2`,
		`"replaySafe":true`,
		`"retrySkippedReason":"recovery_already_used"`,
		`"sessionId":"session-safe-1"`,
	} {
		if !strings.Contains(output, want) {
			t.Fatalf("诊断日志缺字段 %s：%s", want, output)
		}
	}
	for _, forbidden := range []string{"sealed-", "key-a", "http://", "upstream-detail-marker"} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("诊断日志不得含敏感内容 %q：%s", forbidden, output)
		}
	}
}

func TestCheckpointGateRetrySkippedReasonFixed(t *testing.T) {
	if got := checkpointGateRetrySkippedReason(checkpointConstraint{replaySafe: false}, &forward.Failure{
		RetryDecision: forward.RetryDecisionMaxAttemptsOne,
	}); got != forward.RetryDecisionMaxAttemptsOne {
		t.Fatalf("应优先采用转发决策点记录的实际原因，实际 %q", got)
	}
	if got := checkpointGateRetrySkippedReason(checkpointConstraint{replaySafe: false}, &forward.Failure{}); got != checkpointRetrySkippedReplayUnsafe {
		t.Fatalf("不可重放应为 unsafe_replay，实际 %q", got)
	}
	if got := checkpointGateRetrySkippedReason(checkpointConstraint{replaySafe: true}, &forward.Failure{}); got != checkpointRetrySkippedNonRecoverable {
		t.Fatalf("无决策记录时不可恢复错误应为固定原因，实际 %q", got)
	}
}

// TestCheckpointTemporaryRejectionUsesRealRetryAfter 钉住 503 的 Retry-After 对齐到真实剩余窗口：
// 写死的 5 秒在分钟级熔断窗口下会让客户端按错的时间重试（必然再撞 503）。
func TestCheckpointTemporaryRejectionUsesRealRetryAfter(t *testing.T) {
	cases := []struct {
		name string
		wait time.Duration
		want string
	}{
		{name: "real remaining seconds", wait: 42 * time.Second, want: "42"},
		{name: "capped at one minute", wait: 5 * time.Minute, want: "60"},
		{name: "fallback when unknown", wait: 0, want: "5"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const item = "sealed-retry-after"
			handler, _, _ := newCheckpointRejectionHandler(t, item)
			handler.options.CheckpointOriginWait = func(context.Context, string, int64, int64, string) time.Duration {
				return tc.wait
			}
			handler.options.Base.Provider = &checkpointRejectionSelector{
				err: guard.NewNoProviderError(route.DecisionContext{
					RequestedModel:          compactTestModel,
					TotalProviders:          2,
					ModelSupportedProviders: 2,
					FilteredProviders: []route.Filtered{
						{ID: 7, Reason: route.ReasonCircuitOpen},
					},
				}, "responses"),
			}
			recorder := checkpointTestPost(t, handler, "/v1/responses", checkpointGuidanceCarryBody(item), checkpointTestClientKey)
			if recorder.Code != http.StatusServiceUnavailable {
				t.Fatalf("暂时过滤应返回 503，实际 %d：%s", recorder.Code, recorder.Body.String())
			}
			if got := recorder.Header().Get("Retry-After"); got != tc.want {
				t.Fatalf("Retry-After = %q，期望 %q", got, tc.want)
			}
		})
	}
}
