package forward

import (
	"net/http"
	"strings"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
)

func TestCodexRoutingHint(t *testing.T) {
	codexBackend := "https://chatgpt.com/backend-api/codex"
	apiBase := "https://api.openai.com/v1"
	provider := Provider{Type: convert.ProviderCodex}

	if got := codexRoutingHint(provider, codexBackend, "gpt-6.2-sol", "ultrafast"); got != "model=gpt-6.2-sol;tier=ultrafast" {
		t.Fatalf("routing hint = %q", got)
	}
	if got := codexRoutingHint(provider, codexBackend, "gpt-6.2-sol", ""); got != "model=gpt-6.2-sol" {
		t.Fatalf("无档位时 routing hint = %q", got)
	}
	if got := codexRoutingHint(provider, apiBase, "gpt-6.2-sol", "ultrafast"); got != "" {
		t.Fatalf("非 chatgpt.com 后端不应写 routing hint，得到 %q", got)
	}
}

func TestBuildPlanSetsCodexRoutingHintFromOverride(t *testing.T) {
	provider := Provider{
		Type:                       convert.ProviderCodex,
		URL:                        "https://chatgpt.com/backend-api/codex",
		CodexServiceTierPreference: "ultrafast",
	}
	client := ClientRequest{
		Method:  http.MethodPost,
		Path:    "/v1/responses",
		Format:  convert.FormatResponse,
		Model:   "gpt-6.2-sol",
		Body:    []byte(`{"model":"gpt-6.2-sol","input":"hi"}`),
		HasBody: true,
	}
	plan, err := BuildPlan(PlanInput{
		Client:    client,
		Target:    Target{Provider: provider},
		Overrides: NewProviderOverrideApplier("/v1/responses"),
	})
	if err != nil {
		t.Fatalf("BuildPlan 失败: %v", err)
	}
	if got := plan.Headers.Get("x-codex-routing-hint"); got != "model=gpt-6.2-sol;tier=ultrafast" {
		t.Fatalf("x-codex-routing-hint = %q", got)
	}
	if got := string(plan.MaterializedBody()); !strings.Contains(got, `"service_tier":"ultrafast"`) {
		t.Fatalf("出站正文未写入 ultrafast: %s", got)
	}
}
