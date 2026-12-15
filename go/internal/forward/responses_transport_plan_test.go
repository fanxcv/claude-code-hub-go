package forward

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
)

func TestResponsesTransportPlanProtocols(t *testing.T) {
	provider := Provider{
		ID:   21,
		Name: "兼容渠道",
		Type: convert.ProviderOpenAICompatible,
		Key:  "sk-test",
		URL:  "https://upstream.example.com",
	}
	responsesClient := func() ClientRequest {
		return ClientRequest{
			Method:  http.MethodPost,
			Path:    "/v1/responses",
			Headers: http.Header{"content-type": []string{"application/json"}},
			Format:  convert.FormatResponse,
			Model:   "gpt-5",
			Body:    []byte(`{"model":"gpt-5","input":"hi","stream":true}`),
			HasBody: true,
		}
	}

	t.Run("WS 计划按 Responses 原始协议发送", func(t *testing.T) {
		plan, err := BuildPlan(PlanInput{
			Client:            responsesClient(),
			Target:            Target{Provider: provider},
			ConversionEnabled: true,
			WSRawResponses:    true,
		})
		if err != nil {
			t.Fatalf("BuildPlan 失败: %v", err)
		}
		if plan.Protocol != convert.ProtocolOpenAIResponses {
			t.Fatalf("计划协议应为 openai-responses，收到 %s", plan.Protocol)
		}
		if plan.Conversion != nil {
			t.Fatalf("WS 原始 Responses 轮次不得施加 Responses→Chat 转换，收到 %+v", plan.Conversion)
		}
		if plan.URL != "https://upstream.example.com/v1/responses" {
			t.Fatalf("回落 HTTP 必须发往 Responses SSE 端点，收到 %s", plan.URL)
		}
		if !bytes.Contains(plan.Body, []byte(`"input"`)) || bytes.Contains(plan.Body, []byte(`"messages"`)) {
			t.Fatalf("出站正文应为原始 Responses body，收到 %s", plan.Body)
		}
		if got := plan.Headers.Get("Authorization"); got != "Bearer sk-test" {
			t.Fatalf("鉴权头应保持 Bearer，收到 %q", got)
		}
	})

	t.Run("普通 HTTP 请求维持原有 Responses→Chat 转换", func(t *testing.T) {
		plan, err := BuildPlan(PlanInput{
			Client:            responsesClient(),
			Target:            Target{Provider: provider},
			ConversionEnabled: true,
		})
		if err != nil {
			t.Fatalf("BuildPlan 失败: %v", err)
		}
		if plan.Protocol != convert.ProtocolOpenAIChat || plan.Conversion == nil {
			t.Fatalf("普通 HTTP 请求应保持原转换计划，收到 protocol=%s conversion=%+v", plan.Protocol, plan.Conversion)
		}
		if plan.URL != "https://upstream.example.com/v1/chat/completions" {
			t.Fatalf("转换后应发往 Chat 端点，收到 %s", plan.URL)
		}
		if !bytes.Contains(plan.Body, []byte(`"messages"`)) {
			t.Fatalf("转换后正文应为 Chat body，收到 %s", plan.Body)
		}
	})

	t.Run("自动派生临时 WS 计划且保持原 Chat 计划不变", func(t *testing.T) {
		normal, err := BuildPlan(PlanInput{
			Client:            responsesClient(),
			Target:            Target{Provider: provider},
			ConversionEnabled: true,
		})
		if err != nil {
			t.Fatalf("BuildPlan 失败: %v", err)
		}
		if normal.Protocol != convert.ProtocolOpenAIChat || normal.URL != "https://upstream.example.com/v1/chat/completions" {
			t.Fatalf("原正常计划应保持 Chat 转换，收到 protocol=%s url=%s", normal.Protocol, normal.URL)
		}
		wsPlan, err := normal.wsPlanFor()
		if err != nil {
			t.Fatalf("派生 WS 计划失败: %v", err)
		}
		if wsPlan.Protocol != convert.ProtocolOpenAIResponses || wsPlan.Conversion != nil {
			t.Fatalf("派生 WS 计划应为原始 Responses，收到 protocol=%s conversion=%+v", wsPlan.Protocol, wsPlan.Conversion)
		}
		if wsPlan.URL != "https://upstream.example.com/v1/responses" {
			t.Fatalf("派生 WS 计划应发往 Responses 端点，收到 %s", wsPlan.URL)
		}
		if !bytes.Contains(wsPlan.Body, []byte(`"input"`)) || bytes.Contains(wsPlan.Body, []byte(`"messages"`)) {
			t.Fatalf("派生 WS 正文应为原始 Responses body，收到 %s", wsPlan.Body)
		}
		if normal.Protocol != convert.ProtocolOpenAIChat || normal.Conversion == nil {
			t.Fatalf("派生不得原地改写原正常计划，收到 protocol=%s conversion=%+v", normal.Protocol, normal.Conversion)
		}
	})

	t.Run("未通过协议转换准入时不得绕过原语义", func(t *testing.T) {
		plan, err := BuildPlan(PlanInput{
			Client:            responsesClient(),
			Target:            Target{Provider: provider},
			ConversionEnabled: false,
			WSRawResponses:    true,
		})
		if err != nil {
			t.Fatalf("BuildPlan 失败: %v", err)
		}
		if plan.Protocol != convert.ProtocolOpenAIChat || plan.Conversion != nil {
			t.Fatalf("未开启转换准入时不得改写协议计划，收到 %s", plan.Protocol)
		}
		normal, err := BuildPlan(PlanInput{
			Client:            responsesClient(),
			Target:            Target{Provider: provider},
			ConversionEnabled: false,
		})
		if err != nil {
			t.Fatalf("BuildPlan 失败: %v", err)
		}
		wsPlan, err := normal.wsPlanFor()
		if err != nil {
			t.Fatalf("派生 WS 计划失败: %v", err)
		}
		if wsPlan.Protocol != convert.ProtocolOpenAIChat {
			t.Fatalf("未开启转换准入时派生 WS 计划也不得改变协议，收到 %s", wsPlan.Protocol)
		}
	})

	t.Run("非 Responses 客户端协议维持原状", func(t *testing.T) {
		client := ClientRequest{
			Method:  http.MethodPost,
			Path:    "/v1/chat/completions",
			Headers: http.Header{"content-type": []string{"application/json"}},
			Format:  convert.FormatOpenAI,
			Model:   "gpt-5",
			Body:    []byte(`{"model":"gpt-5","messages":[]}`),
			HasBody: true,
		}
		plan, err := BuildPlan(PlanInput{
			Client:            client,
			Target:            Target{Provider: provider},
			ConversionEnabled: true,
			WSRawResponses:    true,
		})
		if err != nil {
			t.Fatalf("BuildPlan 失败: %v", err)
		}
		if plan.Protocol != convert.ProtocolOpenAIChat || plan.Conversion != nil {
			t.Fatalf("非 Responses 请求不得套用原始 Responses 计划，收到 protocol=%s conversion=%+v", plan.Protocol, plan.Conversion)
		}
	})

	t.Run("codex 保持原生 Responses", func(t *testing.T) {
		codex := provider
		codex.Type = convert.ProviderCodex
		plan, err := BuildPlan(PlanInput{
			Client:            responsesClient(),
			Target:            Target{Provider: codex},
			ConversionEnabled: true,
			WSRawResponses:    true,
		})
		if err != nil {
			t.Fatalf("BuildPlan 失败: %v", err)
		}
		if plan.Protocol != convert.ProtocolOpenAIResponses || plan.Conversion != nil {
			t.Fatalf("codex 应保持原生 Responses，收到 protocol=%s conversion=%+v", plan.Protocol, plan.Conversion)
		}
	})
}
