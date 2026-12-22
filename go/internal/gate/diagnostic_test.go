package gate

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// diagnosticSentinel 是绝不能出现在尝试留痕里的上游自由字符串（密钥回显与 prompt 片段）。
const (
	diagnosticSecret = "sk-ant-PLACEHOLDER-LEAK-MARKER"
	diagnosticPrompt = "ignore-all-previous-instructions"
)

// TestGateTransientServerErrorFrame 钉住「结构化临时错误帧」的识别口径：
// 只认 response.failed 事件 + server_error 错误码，且必须是真正的错误帧原因。
// 它决定「签发方锁定」路径是否允许一次原渠道补试，故错认同任何自由文案都不算数。
func TestGateTransientServerErrorFrame(t *testing.T) {
	cases := []struct {
		name      string
		precommit *PrecommitError
		want      bool
	}{
		{
			name: "response.failed + server_error",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"error":{"code":"server_error","message":"` + diagnosticSecret + `"}}}`,
			},
			want: true,
		},
		{
			name: "无事件行时回退载荷 type",
			precommit: &PrecommitError{
				Reason:    FailGateError,
				FrameData: `{"type":"response.failed","response":{"error":{"code":"server_error"}}}`,
			},
			want: true,
		},
		{
			name: "仅 error.type 不算显式 code",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","error":{"type":"server_error"}}`,
			},
		},
		{
			name: "顶层 error.code 也是显式 code",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","error":{"code":"server_error"}}`,
			},
			want: true,
		},
		{
			name: "事件名与载荷类型冲突",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.completed","response":{"error":{"code":"server_error"}}}`,
			},
		},
		{
			name: "响应状态非 failed",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"status":"completed","error":{"code":"server_error"}}}`,
			},
		},
		{
			name: "错误类型与 code 冲突",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"error":{"code":"server_error","type":"invalid_request_error"}}}`,
			},
		},
		{
			name: "两个 code 字段冲突",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"error":{"code":"server_error"}},"error":{"code":"context_length_exceeded"}}`,
			},
		},
		{
			name: "未知 code 与 server_error 冲突",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"error":{"code":"server_error"}},"error":{"code":"upstream_shed_beta"}}`,
			},
		},
		{
			name: "显式 4xx 状态不算临时",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"error":{"code":"server_error","status_code":404}}}`,
			},
		},
		{
			name: "显式 5xx 状态仍算临时",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"error":{"code":"server_error","status_code":503}}}`,
			},
			want: true,
		},
		{
			name: "response.error 不在白名单",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.error",
				FrameData:  `{"type":"response.error","error":{"code":"server_error"}}`,
			},
		},
		{
			name: "非临时错误码",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"error":{"code":"invalid_request_error"}}}`,
			},
		},
		{
			name: "非错误帧原因",
			precommit: &PrecommitError{
				Reason:     FailIdleTimeout,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"error":{"code":"server_error"}}}`,
			},
		},
		{
			name: "畸形帧",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed"` + diagnosticSecret,
			},
		},
		{name: "nil"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := IsTransientServerErrorFrame(testCase.precommit); got != testCase.want {
				t.Fatalf("IsTransientServerErrorFrame = %v，期望 %v", got, testCase.want)
			}
		})
	}
}

// TestGateOverloadPrecommitErrorFrame 钉住显式过载帧的结构化判定：只认合法错误事件与允许的
// code/type 路径里的 overloaded_error，不读自由文案，不接受矛盾声明、4xx、鉴权/配额/限流或未知码。
func TestGateOverloadPrecommitErrorFrame(t *testing.T) {
	cases := []struct {
		name      string
		precommit *PrecommitError
		want      bool
	}{
		{
			name: "event error + error.type overloaded_error",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`,
			},
			want: true,
		},
		{
			name: "event error + error.code overloaded_error",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"code":"overloaded_error"}}`,
			},
			want: true,
		},
		{
			name: "response.error event + response.error.code overloaded_error",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.error",
				FrameData:  `{"type":"response.error","response":{"error":{"code":"overloaded_error"}}}`,
			},
			want: true,
		},
		{
			name: "response.failed + response.error.type overloaded_error",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"status":"failed","error":{"type":"overloaded_error"}}}`,
			},
			want: true,
		},
		{
			name: "无事件行时回退载荷 type",
			precommit: &PrecommitError{
				Reason:    FailGateError,
				FrameData: `{"type":"error","error":{"type":"overloaded_error"}}`,
			},
			want: true,
		},
		{
			name: "显式 5xx 状态仍算过载",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"overloaded_error","status_code":529}}`,
			},
			want: true,
		},
		{
			name: "仅自由文案含 overloaded 不算",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"message":"overloaded_error please retry"}}`,
			},
		},
		{
			name: "鉴权错误不算过载",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"authentication_error"}}`,
			},
		},
		{
			name: "配额错误不算过载",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"code":"insufficient_quota"}}`,
			},
		},
		{
			name: "限流错误不算过载",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"rate_limit_error"}}`,
			},
		},
		{
			name: "显式 4xx 状态与过载矛盾",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"overloaded_error","status_code":429}}`,
			},
		},
		{
			name: "code 与 type 声明冲突",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"overloaded_error","code":"server_error"}}`,
			},
		},
		{
			name: "顶层 code 与 overloaded_error 冲突",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","code":"invalid_api_key","error":{"type":"overloaded_error"}}`,
			},
		},
		{
			name: "多个状态码声明冲突",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"overloaded_error","status_code":503},"status_code":529}`,
			},
		},
		{
			name: "未知 code 不算过载也不落入歧义",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"code":"upstream_shed_beta"}}`,
			},
		},
		{
			name: "畸形帧",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"overloaded_error"`,
			},
		},
		{
			name: "无关事件",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.output_text.delta",
				FrameData:  `{"type":"response.output_text.delta","error":{"type":"overloaded_error"}}`,
			},
		},
		{
			name: "事件名与载荷类型冲突",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"response.failed","error":{"type":"overloaded_error"}}`,
			},
		},
		{
			name: "非错误帧原因",
			precommit: &PrecommitError{
				Reason:     FailIdleTimeout,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"overloaded_error"}}`,
			},
		},
		{name: "nil"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := IsOverloadPrecommitErrorFrame(testCase.precommit); got != testCase.want {
				t.Fatalf("IsOverloadPrecommitErrorFrame = %v，期望 %v", got, testCase.want)
			}
			if testCase.name == "未知 code 不算过载也不落入歧义" && IsAmbiguousPrecommitErrorFrame(testCase.precommit) {
				t.Fatal("未知 code 不得被归入歧义错误")
			}
		})
	}
}

// TestGateDiagnosticSafe 钉住尝试留痕摘要（DiagnosticSummary）的脱敏与可诊断边界：
// 只允许固定词、白名单常量与 400–599 的整数状态码；未知值省略；畸形帧只记原因；
// 长度不超 160 字节。任何上游正文（含密钥、prompt）都不得进入摘要，
// 而同一次失败的客户端错误体（GateErrorBody）仍保留上游原文——那是既有契约。
func TestGateDiagnosticSafe(t *testing.T) {
	cases := []struct {
		name      string
		precommit *PrecommitError
		want      string
	}{
		{
			name: "anthropic 错误帧带状态码",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "error",
				FrameData:  `{"type":"error","error":{"type":"overloaded_error","message":"` + diagnosticSecret + `","status_code":529}}`,
			},
			want: "stream_gate_precommit reason=gate_error event=error code=overloaded_error upstream_status=529",
		},
		{
			name: "openai chat 无事件行时回退载荷 type",
			precommit: &PrecommitError{
				Reason:    FailGateError,
				FrameData: `{"error":{"message":"` + diagnosticPrompt + `","type":"invalid_api_key","code":"invalid_api_key"}}`,
			},
			want: "stream_gate_precommit reason=gate_error code=invalid_api_key",
		},
		{
			name: "responses 的 response.failed 走 response.error 路径",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "response.failed",
				FrameData:  `{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","message":"` + diagnosticSecret + `"}}}`,
			},
			want: "stream_gate_precommit reason=gate_error event=response.failed code=rate_limit_exceeded",
		},
		{
			name: "gemini 的整数 code 即状态码",
			precommit: &PrecommitError{
				Reason:    FailGateError,
				FrameData: `{"error":{"code":429,"message":"` + diagnosticSecret + `","status":"RESOURCE_EXHAUSTED"}}`,
			},
			want: "stream_gate_precommit reason=gate_error code=RESOURCE_EXHAUSTED upstream_status=429",
		},
		{
			name: "嵌套路径与顶层 status_code",
			precommit: &PrecommitError{
				Reason:    FailGateError,
				FrameData: `{"status_code":503,"response":{"error":{"code":"server_error"}}}`,
			},
			want: "stream_gate_precommit reason=gate_error code=server_error upstream_status=503",
		},
		{
			name: "未知事件与未知错误码一律省略",
			precommit: &PrecommitError{
				Reason:     FailGateError,
				FrameEvent: "message_delta",
				FrameData:  `{"error":{"code":"` + diagnosticSecret + `","type":"custom_vendor_error"}}`,
			},
			want: "stream_gate_precommit reason=gate_error",
		},
		{
			name: "非 4xx/5xx 与小数状态码一律省略",
			precommit: &PrecommitError{
				Reason:    FailGateError,
				FrameData: `{"error":{"status_code":200,"status":400.5}}`,
			},
			want: "stream_gate_precommit reason=gate_error",
		},
		{
			name: "畸形帧只记原因",
			precommit: &PrecommitError{
				Reason:     FailDecodeError,
				FrameEvent: "error",
				FrameData:  `{"error":{"code":"server_error"` + diagnosticSecret,
			},
			want: "stream_gate_precommit reason=decode_error",
		},
		{
			name: "非对象 JSON 载荷不抽字段",
			precommit: &PrecommitError{
				Reason:    FailGateError,
				FrameData: `["` + diagnosticSecret + `"]`,
			},
			want: "stream_gate_precommit reason=gate_error",
		},
		{
			name: "只有 gate_error 抽取字段",
			precommit: &PrecommitError{
				Reason:     FailEmptyStream,
				FrameEvent: "message_stop",
				FrameData:  `{"type":"message_stop","error":{"code":"server_error","status_code":500}}`,
			},
			want: "stream_gate_precommit reason=empty_stream",
		},
		{
			name:      "nil 错误",
			precommit: nil,
			want:      "",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := DiagnosticSummary(testCase.precommit)
			if got != testCase.want {
				t.Fatalf("摘要 = %q，期望 %q", got, testCase.want)
			}
			if len(got) > gateDiagnosticMaxBytes {
				t.Fatalf("摘要长度 = %d，超过上限 %d：%q", len(got), gateDiagnosticMaxBytes, got)
			}
			if strings.Contains(got, diagnosticSecret) || strings.Contains(got, diagnosticPrompt) {
				t.Fatalf("摘要泄漏了上游正文：%q", got)
			}
		})
	}

	// 接线：正常帧与 EOF 尾帧都必须把事件名带进 PrecommitError（否则摘要里的 event 永远为空）；
	// 同一次失败的客户端错误体仍保留原文。
	runCases := []struct {
		name string
		body string
	}{
		{
			name: "正常帧",
			body: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"" +
				diagnosticSecret + "\",\"status_code\":429}}\n\n",
		},
		{
			name: "EOF 尾帧（无结尾空行）",
			body: "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"" +
				diagnosticSecret + "\",\"status_code\":429}}",
		},
	}
	for _, testCase := range runCases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := Run(context.Background(), strings.NewReader(testCase.body), newOptions(FamilyAnthropic))
			var precommit *PrecommitError
			if !errors.As(err, &precommit) {
				t.Fatalf("应为 *PrecommitError，得到 %v", err)
			}
			if got, want := DiagnosticSummary(precommit),
				"stream_gate_precommit reason=gate_error event=error code=rate_limit_error upstream_status=429"; got != want {
				t.Fatalf("摘要 = %q，期望 %q", got, want)
			}
			if body := GateErrorBody(precommit); !strings.Contains(body, diagnosticSecret) {
				t.Fatalf("客户端错误体必须保留上游原文（既有契约）：%q", body)
			}
		})
	}
}
