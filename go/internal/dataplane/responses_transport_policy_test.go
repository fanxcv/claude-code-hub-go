package dataplane

import (
	"context"
	"net/http"
	"strings"
	"testing"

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
	on := hedgeTestSettings{settings: store.SystemSettings{EnableOpenAIResponsesWebsocket: true}}
	off := hedgeTestSettings{settings: store.SystemSettings{EnableOpenAIResponsesWebsocket: false}}
	wsPC := responsesTransportTestContext(t, "websocket")
	httpPC := responsesTransportTestContext(t, "http")
	cases := []struct {
		name     string
		settings hedgeTestSettings
		pc       *pctx.Context
		provider forward.Provider
		want     bool
	}{
		{name: "codex 自动允许", settings: on, pc: wsPC, provider: forward.Provider{ID: 201, Type: convert.ProviderCodex}, want: true},
		{name: "openai-compatible 自动允许", settings: on, pc: wsPC, provider: forward.Provider{ID: 202, Type: convert.ProviderOpenAICompatible}, want: true},
		{name: "claude 不启用", settings: on, pc: wsPC, provider: forward.Provider{ID: 203, Type: convert.ProviderClaude}, want: false},
		{name: "普通 HTTP 客户端不启用", settings: on, pc: httpPC, provider: forward.Provider{ID: 202, Type: convert.ProviderOpenAICompatible}, want: false},
		{name: "开关关闭否决 codex", settings: off, pc: wsPC, provider: forward.Provider{ID: 201, Type: convert.ProviderCodex}, want: false},
		{name: "开关关闭否决 openai-compatible", settings: off, pc: wsPC, provider: forward.Provider{ID: 202, Type: convert.ProviderOpenAICompatible}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			judge := wsEligibility(tc.settings)
			if got := judge(context.Background(), tc.pc, tc.provider); got != tc.want {
				t.Fatalf("资格判定应为 %v，收到 %v", tc.want, got)
			}
		})
	}
}

func TestResponsesTransportOpenAICompatibleAutoUsesResponsesPlan(t *testing.T) {
	upstream := newWSE2EUpstream(t)
	handler, settler, _, candidate := newWSE2EAssembly(t, upstream, wsE2EAssembly{
		providerType:     "openai-compatible",
		firstByteMS:      60000,
		hedgeEnabled:     true,
		websocketEnabled: true,
	})
	candidate.ConversionEnabled = true
	wsE2EAssertHedgePrecondition(t, handler, candidate)

	wsE2ERunTurn(t, handler)
	if got := upstream.wsHits.Load(); got != 1 {
		t.Fatalf("无配置的 openai-compatible 应自动发起一次 WS 握手，实际 %d 次（HTTP %d 次）", got, upstream.httpHits.Load())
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
	_, _, wsPaths := upstream.requestSnapshot()
	if len(wsPaths) != 1 || wsPaths[0] != "/v1/responses" {
		t.Fatalf("WS 计划应发往 /v1/responses，实际路径 %v", wsPaths)
	}
	wsE2EAssertConnectedFacts(t, wsE2EChainItems(t, settler))
}

func TestResponsesTransportOpenAICompatibleFallbackUsesOriginalChatPlan(t *testing.T) {
	upstream := newWSE2EUpstream(t)
	upstream.rejectUpgradeStatus = http.StatusUpgradeRequired
	handler, settler, _, candidate := newWSE2EAssembly(t, upstream, wsE2EAssembly{
		providerType:     "openai-compatible",
		hedgeEnabled:     true,
		websocketEnabled: true,
	})
	candidate.ConversionEnabled = true

	wsE2ERunTurn(t, handler)
	if got := upstream.wsHits.Load(); got != 1 {
		t.Fatalf("握手应尝试一次，实际 %d 次", got)
	}
	if got := upstream.httpHits.Load(); got != 1 {
		t.Fatalf("握手失败应回落 HTTP 一次，实际 %d 次", got)
	}
	httpPaths, httpBodies, wsPaths := upstream.requestSnapshot()
	if len(httpPaths) != 1 || httpPaths[0] != "/v1/chat/completions" {
		t.Fatalf("Chat-only 渠道回落必须走原 Chat 计划 /v1/chat/completions，实际路径 %v", httpPaths)
	}
	if len(httpBodies) != 1 || !strings.Contains(httpBodies[0], `"messages"`) || strings.Contains(httpBodies[0], `"input"`) {
		t.Fatalf("回落 HTTP 正文应为原 Chat 转换计划，实际 %v", httpBodies)
	}
	if len(wsPaths) != 1 || wsPaths[0] != "/v1/responses" {
		t.Fatalf("WS 试探应发往 /v1/responses，实际路径 %v", wsPaths)
	}
	wsE2EAssertFallbackFacts(t, wsE2EChainItems(t, settler), 159)

	// 端点失败短缓存仍在：下一轮不再发起 WS 握手，继续走原 Chat 计划。
	wsE2ERunTurn(t, handler)
	if got := upstream.wsHits.Load(); got != 1 {
		t.Fatalf("端点进入失败缓存后不应重复握手，实际 %d 次", got)
	}
	if got := upstream.httpHits.Load(); got != 2 {
		t.Fatalf("第二轮应直接走一次 HTTP，实际累计 %d 次", got)
	}
	httpPaths, _, _ = upstream.requestSnapshot()
	if len(httpPaths) != 2 || httpPaths[1] != "/v1/chat/completions" {
		t.Fatalf("缓存命中后的 HTTP 仍应走 Chat 计划，实际路径 %v", httpPaths)
	}
}

func TestResponsesTransportGlobalSwitchVetoesAuto(t *testing.T) {
	upstream := newWSE2EUpstream(t)
	handler, _, notices, candidate := newWSE2EAssembly(t, upstream, wsE2EAssembly{
		providerType:     "openai-compatible",
		hedgeEnabled:     true,
		websocketEnabled: false,
	})
	candidate.ConversionEnabled = true

	wsE2ERunTurn(t, handler)
	if got := upstream.wsHits.Load(); got != 0 {
		t.Fatalf("全局开关关闭是否决档，不得发起 WS 握手，实际 %d 次", got)
	}
	if got := upstream.httpHits.Load(); got != 1 {
		t.Fatalf("开关关闭时应回落 HTTP 一次，实际 %d 次", got)
	}
	httpPaths, _, _ := upstream.requestSnapshot()
	if len(httpPaths) != 1 || httpPaths[0] != "/v1/chat/completions" {
		t.Fatalf("开关关闭时应走原 Chat 计划，实际路径 %v", httpPaths)
	}
	skips := notices.skips()
	if len(skips) != 1 || skips[0].Cause != forward.WSSkipCauseNotEligible {
		t.Fatalf("应上报一条 not_eligible 跳过事实，得到 %v", skips)
	}
}
