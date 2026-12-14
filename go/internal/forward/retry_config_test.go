package forward

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
)

// 本文件钉住「供应商未配置 maxRetryAttempts 时，尝试次数来自 Limits.DefaultRetryAttempts」。
//
// 为什么要有它：生产装配（cmd/cchd）把这个字段接到 MAX_RETRY_ATTEMPTS_DEFAULT，故这里正是
// 那个环境变量真正生效的那一段——没有它，接线漏一行也只有源码钉子能发现，实际次数无人验证。
//
// 计数口径：上游命中数与 Result.Attempts 都**含首发**，且串行流式与非流式共用 forwardLoop，
// 两条路径各取一例。

// failingUpstream 计数的固定 502 上游：每次都记一次命中，从不成功。
func failingUpstream(t *testing.T, hits *int32) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(hits, 1)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
	}))
	t.Cleanup(server.Close)
	return server
}

// defaultRetryCandidate 构造一个**未配置** maxRetryAttempts 的候选（取 Limits 默认值）。
func defaultRetryCandidate(url string) *Candidate {
	return &Candidate{Provider: Provider{
		ID: 1, Name: "默认重试", Type: convert.ProviderClaude, Key: "sk-test", URL: url,
	}}
}

// TestRetryConfigAttempts 表列默认值的取值、供应商显式覆盖优先、以及越界夹取。
func TestRetryConfigAttempts(t *testing.T) {
	cases := []struct {
		name     string
		limits   Limits
		override *int
		want     int
	}{
		{name: "默认 4 次（含首发）", limits: Limits{DefaultRetryAttempts: 4}, want: 4},
		{name: "显式 1 次：供应商覆盖默认", limits: Limits{DefaultRetryAttempts: 4}, override: intPtr(1), want: 1},
		{name: "显式 3 次：供应商覆盖默认 2", limits: Limits{DefaultRetryAttempts: 2}, override: intPtr(3), want: 3},
		{name: "未装配默认值取工厂默认 2", limits: Limits{}, want: 2},
		{name: "超过上界夹到 10", limits: Limits{DefaultRetryAttempts: 99}, want: 10},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var hits int32
			candidate := defaultRetryCandidate(failingUpstream(t, &hits).URL)
			candidate.Provider.MaxRetryAttempts = testCase.override

			limits := testCase.limits
			limits.RetryDelay = time.Millisecond
			result, err := Forward(context.Background(), nil, candidate, Deps{
				Dial:   newTestDial(t),
				Facts:  newTestFacts(),
				Limits: limits,
			})
			if err == nil {
				t.Fatal("上游恒 502，最终失败必须有 error")
			}
			if result == nil {
				t.Fatal("已发生尝试就必须交回结果（尝试留痕在里面）")
			}
			if got := int(atomic.LoadInt32(&hits)); got != testCase.want {
				t.Fatalf("上游命中 %d 次，期望 %d（尝试次数含首发）", got, testCase.want)
			}
			if len(result.Attempts) != testCase.want {
				t.Fatalf("尝试留痕 %d 条，期望 %d", len(result.Attempts), testCase.want)
			}
			if len(result.TotalProvidersAttempted) != 1 {
				t.Fatalf("内层重试不是换供应商：已尝试供应商 = %v", result.TotalProvidersAttempted)
			}
		})
	}

	// 流式路径读的是同一个默认值（两条路径共用 forwardLoop）。
	t.Run("流式共用同一个默认值", func(t *testing.T) {
		var hits int32
		candidate := defaultRetryCandidate(failingUpstream(t, &hits).URL)
		result, err := ForwardStream(context.Background(), newTestPctx(t), candidate, Deps{
			Dial:   newTestDial(t),
			Facts:  newStreamFacts(),
			Limits: Limits{RetryDelay: time.Millisecond, DefaultRetryAttempts: 4},
		}, StreamOptions{Format: convert.FormatClaude})
		if err == nil {
			t.Fatal("上游恒 502，最终失败必须有 error")
		}
		if result == nil {
			t.Fatal("已发生尝试就必须交回结果")
		}
		if got := int(atomic.LoadInt32(&hits)); got != 4 {
			t.Fatalf("上游命中 %d 次，期望 4", got)
		}
		if len(result.Attempts) != 4 {
			t.Fatalf("尝试留痕 %d 条，期望 4", len(result.Attempts))
		}
	})
}
