package config

import "testing"

// CCH_RESPONSES_TRANSPORTS 已撤除：旧手工名单不再解析，也不再因合法或畸形值阻断启动。
func TestResponsesTransportManualEnvIsIgnored(t *testing.T) {
	for _, raw := range []string{"1=http,2=ws-prefer,3=ws-delta", "1=ws", "not-a-policy"} {
		t.Run(raw, func(t *testing.T) {
			if _, err := Load(envMap(map[string]string{"CCH_RESPONSES_TRANSPORTS": raw})); err != nil {
				t.Fatalf("已撤除的手工配置不得影响装载: %v", err)
			}
		})
	}
}
