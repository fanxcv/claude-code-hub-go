package main

import (
	"os"
	"regexp"
	"testing"
)

// 本文件是**源码结构性钉子**：断言 cmd/cchd 真的把 MAX_RETRY_ATTEMPTS_DEFAULT 填进了
// dataplane.StoreOptions.Limits.DefaultRetryAttempts。
//
// 为什么必须有它：这条链分两段——内侧（StoreOptions.Limits → forward.Deps.Limits → 实际尝试
// 次数，由 internal/forward/retry_config_test.go 钉住）与**本文件钉的外侧**：启动装配有没有填
// 这个字段。外侧漏一行时内侧用例全绿，而生产上该环境变量是一份死的第二真源，尝试次数恒为 2。
// 同类教训见同目录 session_binding_ttl_wiring_nail_test.go 与 inflight_bytes_wiring_nail_test.go。
//
// 为何正则要连着 Limits 字面量：只钉赋值行会漏掉「填到了别的结构上」这类走样；间隙上限
// 200 字节远小于整段构造，足以确认它落在 Limits 里。
var retryAttemptsWiringOuter = regexp.MustCompile(
	`(?s)Limits:\s+forward\.Limits\{.{0,200}?` +
		`DefaultRetryAttempts:\s+int\(options\.Cfg\.Env\.MaxRetryAttemptsDefault\),`)

func TestRetryConfigWiringFillsStoreOptions(t *testing.T) {
	const path = "dataplane.go"
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败：%v", path, err)
	}
	if !retryAttemptsWiringOuter.Match(source) {
		t.Fatalf("dataplane.go 里找不到「MAX_RETRY_ATTEMPTS_DEFAULT → " +
			"StoreOptions.Limits.DefaultRetryAttempts」的接线：\n" +
			"  期望在 NewStoreBacked 的 StoreOptions 字面量里形如\n" +
			"  `Limits: forward.Limits{DefaultRetryAttempts: int(options.Cfg.Env.MaxRetryAttemptsDefault)},`\n" +
			"  该行缺失时该环境变量不生效，尝试次数恒为 forward 的工厂默认 2。")
	}
}
