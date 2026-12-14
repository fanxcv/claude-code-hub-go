package forward

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
)

// gateParitySecret 是绝不能出现在尝试留痕里的上游正文片段。
const gateParitySecret = "sk-ant-PLACEHOLDER-LEAK-MARKER"

// gateParityResponse 是一份会被门控拒绝的上游响应：事件名、白名单内的错误码、4xx 状态码，
// 外加一段绝不能落库的正文。
func gateParityResponse() *dial.Response {
	frame := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"" +
		gateParitySecret + "\",\"status_code\":429}}\n\n"
	return &dial.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(frame)),
	}
}

const gateParityChainMessage = "stream_gate_precommit reason=gate_error event=error code=rate_limit_error upstream_status=429"

// TestGateAttemptParity 钉住串行路径的门控失败留痕：客户端可见的 Failure.Message 与状态码
// 逐字不变，而尝试留痕（provider_chain[].errorMessage）只写白名单摘要——可诊断，且不含
// 上游正文；决策输入用完之后原始帧引用已释放。
func TestGateAttemptParity(t *testing.T) {
	outcome := &AttemptOutcome{ProviderID: 7, ProviderName: "供应商甲", Attempt: 1}
	_, failure := Deps{}.gateStreamAttempt(
		context.Background(), gateParityResponse(), &Plan{}, outcome, StreamOptions{}, gate.FamilyAnthropic)
	if failure == nil {
		t.Fatal("门控应拒绝这份上游错误帧")
	}

	if failure.Message != "Stream content gate rejected upstream before first valid content (gate_error)" {
		t.Fatalf("客户端文案被改动：%q", failure.Message)
	}
	if failure.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("状态码 = %d，期望 429（错误帧里认出的 4xx）", failure.StatusCode)
	}
	if failure.RequestScoped {
		t.Fatal("gate_error 不是请求作用域失败")
	}
	if failure.ChainMessage != gateParityChainMessage {
		t.Fatalf("尝试摘要 = %q，期望 %q", failure.ChainMessage, gateParityChainMessage)
	}
	if got := attemptMessage(failure); got != gateParityChainMessage {
		t.Fatalf("尝试留痕取到的说明 = %q，期望摘要", got)
	}
	if strings.Contains(failure.ChainMessage, gateParitySecret) {
		t.Fatalf("尝试摘要泄漏了上游正文：%q", failure.ChainMessage)
	}
	// 客户端错误体仍保留上游原文（响应不变），脱敏边界只在留痕侧。
	if !strings.Contains(failure.Body, gateParitySecret) {
		t.Fatalf("客户端错误体丢了上游原文：%q", failure.Body)
	}
	// 错误规则/整流用完之后，原始帧引用必须释放。
	if precommit := asPrecommit(failure.Err); precommit == nil || precommit.FrameData != "" {
		t.Fatalf("原始帧引用未释放：%+v", failure.Err)
	}
}

// TestHedgeGateAttemptParity 钉住竞速路径的门控失败留痕：门控入口产出的失败与串行同口径，
// 落链写的是摘要而不是客户端文案。胜者已裁决（winnerCommitted）故只留痕、不再拉备选。
func TestHedgeGateAttemptParity(t *testing.T) {
	race := &hedgeRace{
		options: StreamOptions{
			GateMode:       gate.ModeEnforce,
			FamilyResolved: true,
			Family:         gate.FamilyAnthropic,
			Now:            time.Now,
		},
		now:             time.Now,
		cfg:             HedgeOptions{MaxInFlight: 1},
		winnerCommitted: true,
	}
	attempt := &hedgeAttempt{
		seq:       1,
		provider:  Provider{ID: 7, Name: "供应商甲"},
		endpoint:  Endpoint{ID: 714},
		plan:      &Plan{URL: "http://upstream.example.com/v1/messages"},
		startedAt: time.Now(),
	}
	outcome := &AttemptOutcome{ProviderID: 7, ProviderName: "供应商甲", Attempt: 1}

	_, failure := race.runGateOrFirstChunk(attempt, context.Background(), gateParityResponse(), attempt.plan, outcome)
	if failure == nil {
		t.Fatal("竞速路径应拒绝同一份错误帧")
	}
	if failure.Message != "Stream content gate rejected upstream before first valid content (gate_error)" {
		t.Fatalf("客户端文案被改动：%q", failure.Message)
	}
	if failure.ChainMessage != gateParityChainMessage {
		t.Fatalf("尝试摘要 = %q，期望 %q", failure.ChainMessage, gateParityChainMessage)
	}

	race.finishAttemptFailed(attempt, failure)
	if len(race.outcomes) != 1 {
		t.Fatalf("应落一条尝试留痕，实际 %d 条：%+v", len(race.outcomes), race.outcomes)
	}
	if got := race.outcomes[0].Message; got != gateParityChainMessage {
		t.Fatalf("竞速留痕写的是 %q，期望脱敏摘要", got)
	}
	if strings.Contains(race.outcomes[0].Message, gateParitySecret) {
		t.Fatalf("竞速留痕泄漏了上游正文：%q", race.outcomes[0].Message)
	}
}
