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
