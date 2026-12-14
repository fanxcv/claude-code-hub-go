package main

import (
	"os"
	"regexp"
	"testing"
)

// 本文件是**源码结构性钉子**：断言 cmd/cchd 真的把 config.MaxStreams 填进了
// dataplane.StoreOptions.MaxStreams。
//
// 为什么必须有它：装配内侧（StoreOptions.MaxStreams → 名额闸门）由
// internal/dataplane/stream_admission_test.go 钉住，但**外侧**这一行漏填时内侧用例与
// ingress 的限流用例全绿，而生产上 CCH_GO_MAX_STREAMS 是一份死的第二真源——名额闸门
// 恒为 nil，等于静默不限流。同类教训见 inflight_bytes_wiring_nail_test.go。
var maxStreamsWiringOuter = regexp.MustCompile(
	`(?m)^\s*MaxStreams:\s+options\.Cfg\.MaxStreams,\s*$`)

func TestMaxStreamsWiringFillsStoreOptions(t *testing.T) {
	const path = "dataplane.go"
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取 %s 失败：%v", path, err)
	}
	if !maxStreamsWiringOuter.Match(source) {
		t.Fatalf("dataplane.go 里找不到「config.MaxStreams → " +
			"StoreOptions.MaxStreams」的接线：\n" +
			"  期望在 NewStoreBacked 的 StoreOptions 字面量里形如\n" +
			"  `MaxStreams: options.Cfg.MaxStreams,`\n" +
			"  该行缺失时配置值不生效，进程级流式名额闸门恒为 nil。")
	}
}
