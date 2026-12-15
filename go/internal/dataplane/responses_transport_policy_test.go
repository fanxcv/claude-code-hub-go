package dataplane

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/config"
	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

func responsesTransportTestContext(t *testing.T, clientTransport string) *pctx.Context {
	t.Helper()
	headers := http.Header{}
	if clientTransport != "" {
		headers.Set("x-cch-client-transport", clientTransport)
	}
	pc, err := pctx.New(pctx.Init{Method: http.MethodPost, Path: "/v1/responses", Headers: headers})
	if err != nil {
		t.Fatalf("构造 pctx 失败: %v", err)
	}
	return pc
}

func TestResponsesTransportEligibilityMatrix(t *testing.T) {
	policies := map[int64]config.ResponsesTransport{
		101: config.ResponsesTransportWSPrefer,
		102: config.ResponsesTransportHTTP,
		103: config.ResponsesTransportAuto,
	}
	on := hedgeTestSettings{settings: store.SystemSettings{EnableOpenAIResponsesWebsocket: true}}
	off := hedgeTestSettings{settings: store.SystemSettings{EnableOpenAIResponsesWebsocket: false}}
	wsPC := responsesTransportTestContext(t, "websocket")
	httpPC := responsesTransportTestContext(t, "http")

	codex := forward.Provider{ID: 201, Type: convert.ProviderCodex}
	compat := forward.Provider{ID: 101, Type: convert.ProviderOpenAICompatible}
	cases := []struct {
		name     string
		switchOn bool
		pc       *pctx.Context
		provider forward.Provider
		want     bool
	}{
		{name: "默认 codex 保持现状", switchOn: true, pc: wsPC, provider: codex, want: true},
		{name: "默认 openai-compatible 不启用", switchOn: true, pc: wsPC, provider: forward.Provider{ID: 202, Type: convert.ProviderOpenAICompatible}, want: false},
		{name: "http 禁止 codex", switchOn: true, pc: wsPC, provider: forward.Provider{ID: 102, Type: convert.ProviderCodex}, want: false},
		{name: "ws-prefer codex 仍可用", switchOn: true, pc: wsPC, provider: forward.Provider{ID: 101, Type: convert.ProviderCodex}, want: true},
		{name: "ws-prefer openai-compatible 启用", switchOn: true, pc: wsPC, provider: compat, want: true},
		{name: "ws-prefer claude 不启用", switchOn: true, pc: wsPC, provider: forward.Provider{ID: 101, Type: convert.ProviderClaude}, want: false},
		{name: "auto openai-compatible 不启用", switchOn: true, pc: wsPC, provider: forward.Provider{ID: 103, Type: convert.ProviderOpenAICompatible}, want: false},
		{name: "普通 HTTP 客户端不启用", switchOn: true, pc: httpPC, provider: compat, want: false},
		{name: "开关关闭否决 ws-prefer", switchOn: false, pc: wsPC, provider: compat, want: false},
		{name: "开关关闭否决默认 codex", switchOn: false, pc: wsPC, provider: codex, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := off
			if tc.switchOn {
				settings = on
			}
			judge := wsEligibility(settings, policies)
			if got := judge(context.Background(), tc.pc, tc.provider); got != tc.want {
				t.Fatalf("资格判定应为 %v，收到 %v", tc.want, got)
			}
		})
	}
}

func TestResponsesTransportRawResponsesPolicyOnlyDeclaredOpenAICompatible(t *testing.T) {
	policies := map[int64]config.ResponsesTransport{
		101: config.ResponsesTransportWSPrefer,
		102: config.ResponsesTransportHTTP,
		103: config.ResponsesTransportAuto,
	}
	raw := wsResponsesRawFor(policies)
	cases := []struct {
		name     string
		provider forward.Provider
		want     bool
	}{
		{name: "显式 ws-prefer 的 openai-compatible", provider: forward.Provider{ID: 101, Type: convert.ProviderOpenAICompatible}, want: true},
		{name: "显式 ws-prefer 的 codex 仍走原生 Responses", provider: forward.Provider{ID: 101, Type: convert.ProviderCodex}, want: false},
		{name: "http 不启用原始 Responses", provider: forward.Provider{ID: 102, Type: convert.ProviderOpenAICompatible}, want: false},
		{name: "auto 不启用原始 Responses", provider: forward.Provider{ID: 103, Type: convert.ProviderOpenAICompatible}, want: false},
		{name: "未声明供应商不启用原始 Responses", provider: forward.Provider{ID: 204, Type: convert.ProviderOpenAICompatible}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := raw(tc.provider); got != tc.want {
				t.Fatalf("原始 Responses 策略应为 %v，收到 %v", tc.want, got)
			}
		})
	}
}

func applyResponsesTransportPolicy(handler *Handler, candidate *forward.Candidate, policy map[int64]config.ResponsesTransport) {
	handler.options.Forward.WSEligible = wsEligibility(handler.options.Base.Settings, policy)
	handler.options.Forward.WSRawResponses = wsResponsesRawFor(policy)
	handler.options.Forward.WSNativeDelta = wsNativeDeltaFor(policy)
	candidate.ConversionEnabled = true
}

func TestResponsesTransportOpenAICompatibleWSPreferUsesResponsesPlan(t *testing.T) {
	upstream := newWSE2EUpstream(t)
	handler, _, _, candidate := newWSE2EAssembly(t, upstream, wsE2EAssembly{
		providerType:     "openai-compatible",
		hedgeEnabled:     true,
		websocketEnabled: true,
	})
	applyResponsesTransportPolicy(handler, candidate, map[int64]config.ResponsesTransport{
		159: config.ResponsesTransportWSPrefer,
	})

	wsE2ERunTurn(t, handler)
	if got := upstream.wsHits.Load(); got != 1 {
		t.Fatalf("显式 ws-prefer 的 openai-compatible 应发起一次 WS 握手，实际 %d 次（HTTP %d 次）", got, upstream.httpHits.Load())
	}
	if got := upstream.httpHits.Load(); got != 0 {
		t.Fatalf("WS 成功时不得再发 HTTP，实际 %d 次", got)
	}
	select {
	case frame := <-upstream.frames:
		if !strings.Contains(frame, `"type":"response.create"`) || !strings.Contains(frame, `"input"`) {
			t.Fatalf("WS 首帧应是 Responses create 帧，收到 %s", frame)
		}
		if strings.Contains(frame, `"messages"`) {
			t.Fatalf("WS 首帧绝不能是 Chat body，收到 %s", frame)
		}
	default:
		t.Fatal("上游未收到 WS 首帧")
	}
}

func TestResponsesTransportOpenAICompatibleFallbackUsesResponsesSSE(t *testing.T) {
	upstream := newWSE2EUpstream(t)
	upstream.rejectUpgrade = true
	handler, settler, _, candidate := newWSE2EAssembly(t, upstream, wsE2EAssembly{
		providerType:     "openai-compatible",
		hedgeEnabled:     true,
		websocketEnabled: true,
	})
	applyResponsesTransportPolicy(handler, candidate, map[int64]config.ResponsesTransport{
		159: config.ResponsesTransportWSPrefer,
	})

	wsE2ERunTurn(t, handler)
	if got := upstream.wsHits.Load(); got != 1 {
		t.Fatalf("握手应尝试一次，实际 %d 次", got)
	}
	if got := upstream.httpHits.Load(); got != 1 {
		t.Fatalf("握手失败应回落 HTTP SSE 一次，实际 %d 次", got)
	}
	wsE2EAssertFallbackFacts(t, wsE2EChainItems(t, settler), 159)
}

func TestResponsesTransportSwitchVetoesWSPrefer(t *testing.T) {
	upstream := newWSE2EUpstream(t)
	handler, _, notices, candidate := newWSE2EAssembly(t, upstream, wsE2EAssembly{
		providerType:     "openai-compatible",
		hedgeEnabled:     true,
		websocketEnabled: false,
	})
	applyResponsesTransportPolicy(handler, candidate, map[int64]config.ResponsesTransport{
		159: config.ResponsesTransportWSPrefer,
	})

	wsE2ERunTurn(t, handler)
	if got := upstream.wsHits.Load(); got != 0 {
		t.Fatalf("全局开关关闭是否决档，不得发起 WS 握手，实际 %d 次", got)
	}
	if got := upstream.httpHits.Load(); got != 1 {
		t.Fatalf("开关关闭时应回落 HTTP 一次，实际 %d 次", got)
	}
	skips := notices.skips()
	if len(skips) != 1 || skips[0].Cause != forward.WSSkipCauseNotEligible {
		t.Fatalf("应上报一条 not_eligible 跳过事实，得到 %v", skips)
	}
}
