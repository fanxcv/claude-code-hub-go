package config

import (
	"testing"
)

// TestRetryDefaultParsingCompatibility 钉住 MAX_RETRY_ATTEMPTS_DEFAULT 的解析口径。
//
// 该变量此前是「无人消费的契约残留」，接线（启动装配填 forward.Limits.DefaultRetryAttempts）
// 之后它的解析行为就成了生产行为：缺省沿用契约默认 2，1/10 原值保留，小数在配置层保留
// 原数值（装配侧向下取整），空串按数值契约被拒绝。
func TestRetryDefaultParsingCompatibility(t *testing.T) {
	cases := []struct {
		name    string
		values  map[string]string
		want    float64
		wantErr bool
	}{
		{name: "缺省取契约默认 2", values: nil, want: 2},
		{name: "显式 1 原值保留", values: map[string]string{"MAX_RETRY_ATTEMPTS_DEFAULT": "1"}, want: 1},
		{name: "显式 10 原值保留", values: map[string]string{"MAX_RETRY_ATTEMPTS_DEFAULT": "10"}, want: 10},
		{name: "小数 3.9 保留原数值", values: map[string]string{"MAX_RETRY_ATTEMPTS_DEFAULT": "3.9"}, want: 3.9},
		{name: "空串按数值契约被拒", values: map[string]string{"MAX_RETRY_ATTEMPTS_DEFAULT": ""}, wantErr: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			env, err := LoadEnv(lookupMap(testCase.values))
			if testCase.wantErr {
				if err == nil {
					t.Fatal("应被拒绝，实际装载通过")
				}
				return
			}
			if err != nil {
				t.Fatalf("装载失败: %v", err)
			}
			if env.MaxRetryAttemptsDefault != testCase.want {
				t.Fatalf("MaxRetryAttemptsDefault = %v，期望 %v", env.MaxRetryAttemptsDefault, testCase.want)
			}
		})
	}
}
