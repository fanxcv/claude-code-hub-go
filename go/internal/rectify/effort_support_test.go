package rectify

import (
	"strings"
	"testing"
)

func TestEffortCapabilityDetectReasoningEffortRefusal(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		sent      string
		wantOK    bool
		wantTakes string
	}{
		{
			name:      "中文点名字段并列出可选档",
			status:    400,
			body:      `{"error":{"message":"不支持的 reasoning.effort: 'xhigh' (可选: high, low, medium, minimal)","type":"invalid_request_error"}}`,
			sent:      "xhigh",
			wantOK:    true,
			wantTakes: "high,low,medium,minimal",
		},
		{
			name:      "英文点名字段并列出支持档",
			status:    400,
			body:      `{"error":{"message":"Unsupported value: 'xhigh' is not supported for reasoning.effort. Supported values are: 'low' and 'medium'."}}`,
			sent:      "xhigh",
			wantOK:    true,
			wantTakes: "low,medium",
		},
		{
			name:      "双引号枚举",
			status:    400,
			body:      `{"error":{"message":"Unsupported value: \"max\" for reasoning_effort; supported values are: \"low\" and \"medium\"."}}`,
			sent:      "max",
			wantOK:    true,
			wantTakes: "low,medium",
		},
		{
			name:      "纯文本错误",
			status:    422,
			body:      `reasoning.effort 'max' is not supported. Allowed values: low, medium`,
			sent:      "max",
			wantOK:    true,
			wantTakes: "low,medium",
		},
		{
			name:      "JSON param 指向 reasoning_effort",
			status:    422,
			body:      `{"error":{"message":"reasoning_effort must be one of low, medium, high","param":"reasoning_effort"}}`,
			sent:      "max",
			wantOK:    true,
			wantTakes: "low,medium,high",
		},
		{
			name:      "中文仅支持枚举",
			status:    400,
			body:      `{"error":{"message":"reasoning_effort 仅支持 low、medium、high，当前值 max 不允许"}}`,
			sent:      "max",
			wantOK:    true,
			wantTakes: "low,medium,high",
		},
		{
			name:   "没有枚举不学",
			status: 400,
			body:   `{"detail":"reasoning.effort 'max' is not available on your plan"}`,
			sent:   "max",
		},
		{
			name:   "鉴权错误即使提及字段也不学",
			status: 401,
			body:   `{"error":{"message":"unauthorized: reasoning.effort 'max' not supported; supported values are: low, medium"}}`,
			sent:   "max",
		},
		{
			name:   "配额错误即使提及字段也不学",
			status: 429,
			body:   `{"error":{"message":"quota exceeded for reasoning.effort 'max'; supported values are: low, medium"}}`,
			sent:   "max",
		},
		{
			name:   "400 配额文案也不学",
			status: 400,
			body:   `{"error":{"message":"quota exceeded: reasoning.effort 'max' not allowed; supported values are: low, medium"}}`,
			sent:   "max",
		},
		{
			name:   "400 鉴权文案也不学",
			status: 400,
			body:   `{"error":{"message":"invalid api key while validating reasoning_effort 'max' (可选: low, medium)"}}`,
			sent:   "max",
		},
		{
			name:   "正文消息无枚举但调试字段带枚举不学",
			status: 400,
			body:   `{"error":{"message":"reasoning.effort 'max' is not supported","debug":"supported values are: low, medium"}}`,
			sent:   "max",
		},
		{
			name:   "当前档在枚举内不学",
			status: 400,
			body:   `{"error":{"message":"不支持某些参数；reasoning.effort 可选: low, medium, high"}}`,
			sent:   "high",
		},
		{
			name:   "其它字段拒绝不学",
			status: 400,
			body:   `{"error":{"message":"Unsupported value: 'high' is not supported for text.verbosity. Supported values are: 'low' and 'medium'.","param":"text.verbosity"}}`,
			sent:   "high",
		},
		{
			name:   "param 指向其它字段不学",
			status: 400,
			body:   `{"error":{"message":"reasoning_effort unsupported; supported values are: low, medium","param":"text.verbosity"}}`,
			sent:   "max",
		},
		{
			name:   "明确拒绝值不一致不学",
			status: 400,
			body:   `{"error":{"message":"Unsupported value: 'xhigh' is not supported for reasoning.effort. Supported values are: 'low' and 'medium'."}}`,
			sent:   "max",
		},
		{
			name:   "模糊错误不学",
			status: 400,
			body:   `{"error":{"message":"invalid request"}}`,
			sent:   "max",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			takes, ok := DetectReasoningEffortRefusal(tc.status, tc.body, tc.sent)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v，期望 %v（takes=%v）", ok, tc.wantOK, takes)
			}
			if !tc.wantOK {
				if len(takes) != 0 {
					t.Fatalf("未命中仍返回枚举: %v", takes)
				}
				return
			}
			if got := strings.Join(takes, ","); got != tc.wantTakes {
				t.Fatalf("支持档 = %q，期望 %q", got, tc.wantTakes)
			}
		})
	}
}
