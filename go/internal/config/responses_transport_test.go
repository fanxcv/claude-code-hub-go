package config

import (
	"strings"
	"testing"
)

func TestResponsesTransportConfigParsesPolicyMap(t *testing.T) {
	cfg, err := Load(envMap(map[string]string{
		"CCH_RESPONSES_TRANSPORTS": " 1=http , 2=ws-prefer, 3=auto ",
	}))
	if err != nil {
		t.Fatalf("合法配置应可装载: %v", err)
	}
	if len(cfg.ResponsesTransports) != 3 {
		t.Fatalf("应解析出 3 条策略，收到 %v", cfg.ResponsesTransports)
	}
	want := map[int64]ResponsesTransport{
		1: ResponsesTransportHTTP,
		2: ResponsesTransportWSPrefer,
		3: ResponsesTransportAuto,
	}
	for id, expected := range want {
		if got := cfg.ResponsesTransports[id]; got != expected {
			t.Errorf("供应商 %d 的策略应为 %q，收到 %q", id, expected, got)
		}
	}

	cfg, err = Load(envMap(map[string]string{"CCH_RESPONSES_TRANSPORTS": "   "}))
	if err != nil {
		t.Fatalf("空值应视为未设置: %v", err)
	}
	if len(cfg.ResponsesTransports) != 0 {
		t.Fatalf("空值不得启用任何策略，收到 %v", cfg.ResponsesTransports)
	}
}

func TestResponsesTransportConfigRejectsMalformed(t *testing.T) {
	cases := map[string]string{
		"未知策略":   "1=ws",
		"缺策略":    "1=",
		"缺ID":    "=http",
		"非整数ID":  "abc=http",
		"零ID":    "0=http",
		"负ID":    "-1=ws-prefer",
		"缺等号":    "1",
		"空条目":    "1=http,",
		"重复ID":   "1=http,1=ws-prefer",
		"大小写不匹配": "1=WS-PREFER",
		"带多余等号":  "1=http=ws-prefer",
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Load(envMap(map[string]string{"CCH_RESPONSES_TRANSPORTS": raw}))
			if err == nil {
				t.Fatalf("坏配置 %q 必须启动失败，不得静默启用", raw)
			}
			if !strings.Contains(err.Error(), "CCH_RESPONSES_TRANSPORTS") {
				t.Fatalf("错误信息应指明变量名，收到 %v", err)
			}
		})
	}
}

func TestWSNativeDeltaConfigParsesPolicy(t *testing.T) {
	cfg, err := Load(envMap(map[string]string{
		"CCH_RESPONSES_TRANSPORTS": "7=ws-delta,8=ws-prefer",
	}))
	if err != nil {
		t.Fatalf("ws-delta 应与 ws-prefer 一样是合法策略: %v", err)
	}
	if got := cfg.ResponsesTransports[7]; got != ResponsesTransportWSDelta {
		t.Fatalf("供应商 7 应为 ws-delta，收到 %q", got)
	}
	if got := cfg.ResponsesTransports[8]; got != ResponsesTransportWSPrefer {
		t.Fatalf("供应商 8 应为 ws-prefer，收到 %q", got)
	}
}
