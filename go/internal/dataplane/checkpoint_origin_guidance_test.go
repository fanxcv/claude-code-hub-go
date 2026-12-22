package dataplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// checkpointGuidanceMarker 是上游错误帧里的「原文」标记：它绝不允许出现在客户端错误体里。
const checkpointGuidanceMarker = "upstream-detail-marker-7f3"

// checkpointGuidanceSettings 只用于把 `pass_through_upstream_error_message` 摆到两态，
// 以便同时钉住「透传开 → 保留 gate_error 短语」与「透传关 → 通用文案」。
type checkpointGuidanceSettings struct{ passThrough bool }

func (s checkpointGuidanceSettings) FindSystemSettings(context.Context) (*store.SystemSettings, error) {
	return &store.SystemSettings{PassThroughUpstreamErrorMessage: s.passThrough}, nil
}

// checkpointGuidanceFailureSSE 是提交前的 `response.failed` 帧：code 决定是否白名单可回显。
func checkpointGuidanceFailureSSE(code string) compactTestResponse {
	return compactTestSSE(
		`{"type":"response.created","response":{"id":"resp_fail","status":"in_progress"}}`,
		`{"type":"response.failed","response":{"id":"resp_fail","status":"failed","error":{"code":"`+
			code+`","message":"`+checkpointGuidanceMarker+`"}}}`,
	)
}

// checkpointGuidanceClientError 解出客户端实际收到的错误体：文案 + `error.details.checkpoint`。
func checkpointGuidanceClientError(t *testing.T, recorder *httptest.ResponseRecorder) (string, map[string]any) {
	t.Helper()
	var payload struct {
		Error struct {
			Message string         `json:"message"`
			Type    string         `json:"type"`
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("错误体应为 JSON：%v（%s）", err, recorder.Body.String())
	}
	facts, _ := payload.Error.Details["checkpoint"].(map[string]any)
	return payload.Error.Message, facts
}

func checkpointGuidanceCarryBody(item string) string {
	return `{"model":"` + compactTestModel + `","stream":true,"input":[` +
		`{"type":"compaction","encrypted_content":"` + item + `"},` +
		`{"type":"message","role":"user","content":"continue"}]}`
}

// checkpointGuidanceLockedRequest 先压缩一次把签发方登记下来，再发一条携带该检查点的续写。
func checkpointGuidanceLockedRequest(
	t *testing.T,
	failure compactTestResponse,
	attempts int,
	passThrough bool,
) (*httptest.ResponseRecorder, int, int) {
	t.Helper()
	const item = "sealed-detail"
	// 压缩那一次返回检查点 JSON（登记归属），其后每次尝试都返回 failure。
	upstreamA := newCompactTestUpstream(t, failure, checkpointTestCompactionJSON(item))
	upstreamB := newCompactTestUpstream(t, checkpointTestNormalSSE())
	source := &checkpointTestSource{}
	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 1))
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
	candidates.set(8, checkpointTestCandidateSpec{url: upstreamB.server.URL, key: "key-b"})
	handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, true)
	if passThrough {
		// 共享 fixture 固定了设置源；这里只换两次跑都要对比的那个开关。
		handler.options.Base.Settings = checkpointGuidanceSettings{passThrough: true}
	}

	if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
		t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	candidates.set(7, checkpointTestCandidateSpec{
		url: upstreamA.server.URL, key: "key-a", firstByteMS: 1, attempts: attempts,
	})
	candidates.set(8, checkpointTestCandidateSpec{
		url: upstreamB.server.URL, key: "key-b", firstByteMS: 1,
	})
	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 1),
		checkpointTestRouteProvider(8, upstreamB.server.URL, "key-b", 0))

	recorder := checkpointTestPost(t, handler, "/v1/responses", checkpointGuidanceCarryBody(item), checkpointTestClientKey)
	return recorder, upstreamA.hitCount(), upstreamB.hitCount()
}

// TestCheckpointOriginLockedGateErrorReportsRestrictedDetails 钉住签发方锁定续写失败时
// 客户端实际收到的错误：原文案/状态码不变，只多一份受限的 error.details.checkpoint。
func TestCheckpointOriginLockedGateErrorReportsRestrictedDetails(t *testing.T) {
	testCases := []struct {
		name         string
		failure      compactTestResponse
		passThrough  bool
		retryBudget  int
		wantHitsA    int
		wantAttempts float64
		wantCode     string
		wantRecovery string
	}{
		{
			name:         "transient_server_error_after_one_replay",
			failure:      checkpointGuidanceFailureSSE("server_error"),
			passThrough:  true,
			retryBudget:  2,
			wantHitsA:    3,
			wantAttempts: 2,
			wantCode:     "server_error",
			wantRecovery: "retry_later",
		},
		{
			name:         "explicit_overload_is_allowlisted_temporary",
			failure:      checkpointGuidanceFailureSSE("overloaded_error"),
			passThrough:  true,
			retryBudget:  2,
			wantHitsA:    3,
			wantAttempts: 2,
			wantCode:     "overloaded_error",
			wantRecovery: "retry_later",
		},
		{
			name:         "model_not_found_is_allowlisted_permanent_code",
			failure:      checkpointGuidanceFailureSSE("model_not_found"),
			passThrough:  true,
			retryBudget:  2,
			wantHitsA:    2,
			wantAttempts: 1,
			wantCode:     "model_not_found",
			wantRecovery: "restore_origin_or_rebuild_context",
		},
		{
			name:         "unlisted_upstream_code_is_omitted",
			failure:      checkpointGuidanceFailureSSE("invalid_request_error"),
			passThrough:  true,
			retryBudget:  2,
			wantHitsA:    2,
			wantAttempts: 1,
			wantRecovery: "restore_origin_or_rebuild_context",
		},
		{
			name:         "generic_copy_still_carries_no_upstream_text",
			failure:      checkpointGuidanceFailureSSE("server_error"),
			retryBudget:  1,
			wantHitsA:    2,
			wantAttempts: 1,
			wantCode:     "server_error",
			wantRecovery: "retry_later",
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder, hitsA, hitsB := checkpointGuidanceLockedRequest(t, testCase.failure, testCase.retryBudget, testCase.passThrough)
			if recorder.Code != http.StatusBadGateway {
				t.Fatalf("锁定续写应如实失败为 502，实际 %d：%s", recorder.Code, recorder.Body.String())
			}
			if hitsA != testCase.wantHitsA || hitsB != 0 {
				t.Fatalf("签发方命中应为 %d、竞速备选零命中，实际 A=%d B=%d", testCase.wantHitsA, hitsA, hitsB)
			}
			message, facts := checkpointGuidanceClientError(t, recorder)
			if facts == nil {
				t.Fatalf("锁定路径必须给出受限定位信息：%s", recorder.Body.String())
			}
			if got := facts["reason"]; got != "issuer_pinned_gate_error" {
				t.Fatalf("受限原因应为签发方锁定，实际 %v", got)
			}
			if got := facts["attempts"]; got != testCase.wantAttempts {
				t.Fatalf("真实尝试数应为 %v，实际 %v", testCase.wantAttempts, got)
			}
			if got := facts["recovery"]; got != testCase.wantRecovery {
				t.Fatalf("恢复方向应为 %q，实际 %v", testCase.wantRecovery, got)
			}
			if got, _ := facts["upstream_code"].(string); got != testCase.wantCode {
				t.Fatalf("可证的上游 code 应为 %q，实际 %q", testCase.wantCode, got)
			}
			if testCase.passThrough && !strings.Contains(message, "gate_error") {
				t.Fatalf("透传开启时文案须保留原短语 gate_error，实际 %q", message)
			}
			if testCase.passThrough {
				// 可见文案：gate_error 之后直接接上受限原因与恢复方向（Pi 一类客户端只看 message）。
				reason := " 当前检查点仅限原签发渠道，已尝试 " +
					strconv.Itoa(int(testCase.wantAttempts)) + " 次，不能切换其他渠道；"
				advice := "恢复原渠道，或由持有完整历史的客户端重新压缩。"
				if testCase.wantRecovery == "retry_later" {
					advice = "请稍后重试。"
				}
				if !strings.HasSuffix(message, reason+advice) {
					t.Fatalf("可见文案尾部应为受限原因与恢复方向，实际 %q", message)
				}
			}
			if !testCase.passThrough && message != "上游服务暂时不可用，请稍后重试" {
				t.Fatalf("透传关闭时应回到状态码通用文案，实际 %q", message)
			}
			body := recorder.Body.String()
			for _, leak := range []string{
				checkpointGuidanceMarker, "provider-7", "provider-8", "sealed-detail",
				"encrypted_content", "http://", "key-a",
			} {
				if strings.Contains(body, leak) {
					t.Fatalf("受限信息不得包含 %q：%s", leak, body)
				}
			}
		})
	}
}

// TestCheckpointOriginOrdinaryFailureKeepsPlainError 钉住普通（未锁定）请求的失败体不变：
// 同样的门控失败，没有检查点约束就没有新诊断、没有 details。
func TestCheckpointOriginOrdinaryFailureKeepsPlainError(t *testing.T) {
	upstreamA := newCompactTestUpstream(t, checkpointGuidanceFailureSSE("server_error"))
	source := &checkpointTestSource{}
	source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0))
	candidates := newCheckpointTestCandidateSource(nil)
	candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
	handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)
	// 透传开着时客户端文案仍是 gate_error 那句：普通路径不得出现诊断，也不得变文案。
	handler.options.Base.Settings = checkpointGuidanceSettings{passThrough: true}

	streamBody := `{"model":"` + compactTestModel + `","stream":true,"input":[` +
		`{"type":"message","role":"user","content":"hello"}]}`
	recorder := checkpointTestPost(t, handler, "/v1/responses", streamBody, checkpointTestClientKey)
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("普通请求的门控失败仍是 502，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "details") {
		t.Fatalf("普通路径不该出现新诊断：%s", recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "gate_error") {
		t.Fatalf("普通路径的文案口径不变：%s", recorder.Body.String())
	}
}

// TestCheckpointOriginRejectionsCarryMachineGuidance 钉住三种检查点拒绝的机器可读引导：
// 原因标识与那句人话同义，且同样不泄漏渠道、端点与密文。
func TestCheckpointOriginRejectionsCarryMachineGuidance(t *testing.T) {
	t.Run("issuer conflict", func(t *testing.T) {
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

		conflict := checkpointTestPost(t, handler, "/v1/responses", checkpointTestCarryBody("sealed-a", "sealed-b"), checkpointTestClientKey)
		facts := checkpointGuidanceRequireRejection(t, conflict, "issuer_conflict")
		if _, ok := facts["attempts"]; ok {
			t.Fatalf("拒绝路径没有真实尝试，不该出现尝试数：%v", facts)
		}
	})

	t.Run("model mismatch", func(t *testing.T) {
		upstreamA := newCompactTestUpstream(t, compactTestNormalChatSuccess(), checkpointTestCompactionJSON("sealed-a"))
		source := &checkpointTestSource{}
		source.set(checkpointTestRouteProvider(7, upstreamA.server.URL, "key-a", 0))
		candidates := newCheckpointTestCandidateSource(nil)
		candidates.set(7, checkpointTestCandidateSpec{url: upstreamA.server.URL, key: "key-a"})
		handler, _ := newCheckpointTestHandler(t, source, candidates, checkpointTestDefaultAuth(), nil, false)
		if recorder := checkpointTestPost(t, handler, "/v1/responses/compact", checkpointTestCompactEndpointBody(), checkpointTestClientKey); recorder.Code != http.StatusOK {
			t.Fatalf("压缩应成功，实际 %d：%s", recorder.Code, recorder.Body.String())
		}
		mismatchBody := `{"model":"another-model","input":[{"type":"compaction","encrypted_content":"sealed-a"}]}`
		mismatch := checkpointTestPost(t, handler, "/v1/responses", mismatchBody, checkpointTestClientKey)
		checkpointGuidanceRequireRejection(t, mismatch, "model_mismatch")
		if hits := upstreamA.hitCount(); hits != 1 {
			t.Fatalf("模型不符不得出站，实际 A=%d", hits)
		}
	})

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
		checkpointGuidanceRequireRejection(t, blocked, "issuer_unavailable")
		if upstreamA.hitCount() != 1 || upstreamB.hitCount() != 0 {
			t.Fatalf("无兼容路由不得错投，实际 A=%d B=%d", upstreamA.hitCount(), upstreamB.hitCount())
		}
	})
}

// TestCheckpointRealAttemptsSkipsInformationalOutcomes 钉住尝试数的口径：竞速启动与 WS 切换
// 只是信息性留痕，把它们算成一次发送就是杜撰「已经重试过」。
func TestCheckpointRealAttemptsSkipsInformationalOutcomes(t *testing.T) {
	result := &forward.StreamResult{Result: forward.Result{Attempts: []forward.AttemptOutcome{
		{Reason: forward.ReasonHedgeLaunched},
		{Reason: forward.ReasonRetryFailed, StatusCode: http.StatusBadGateway},
		{Reason: forward.ReasonResponsesWSAttempted},
		{Reason: forward.ReasonResponsesWSFallback},
		{Reason: forward.ReasonRequestSuccess, StatusCode: http.StatusOK},
	}}}
	if got := checkpointRealAttempts(result); got != 2 {
		t.Fatalf("真实尝试数应为 2（失败 + 成功），实际 %d", got)
	}
	if got := checkpointRealAttempts(nil); got != 0 {
		t.Fatalf("无结果时尝试数为 0，实际 %d", got)
	}
}

// checkpointGuidanceRequireRejection 断言拒绝体：400 + 人话不变 + 机器可读引导 + 不泄漏。
func checkpointGuidanceRequireRejection(t *testing.T, recorder *httptest.ResponseRecorder, reason string) map[string]any {
	t.Helper()
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("检查点拒绝应为 400，实际 %d：%s", recorder.Code, recorder.Body.String())
	}
	message, facts := checkpointGuidanceClientError(t, recorder)
	if !strings.Contains(message, "checkpoint") || !strings.Contains(message, "移除") {
		t.Fatalf("人话原因与恢复指引不得改动，实际 %q", message)
	}
	if facts == nil {
		t.Fatalf("检查点拒绝必须给出机器可读引导：%s", recorder.Body.String())
	}
	if got := facts["reason"]; got != reason {
		t.Fatalf("拒绝原因标识应为 %q，实际 %v", reason, got)
	}
	if got := facts["recovery"]; got != "restore_origin_or_rebuild_context" {
		t.Fatalf("恢复方向应为重建上下文，实际 %v", got)
	}
	body := recorder.Body.String()
	for _, leak := range []string{"provider-7", "provider-8", "sealed-a", "sealed-b", "key-a", "http://"} {
		if strings.Contains(body, leak) {
			t.Fatalf("拒绝体不得泄漏 %q：%s", leak, body)
		}
	}
	return facts
}
