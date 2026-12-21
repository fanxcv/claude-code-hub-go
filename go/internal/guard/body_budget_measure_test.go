package guard

import (
	"bytes"
	"compress/gzip"
	"runtime"
	"strings"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/ingress"
)

func measureGzipPayload(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if _, err := writer.Write(payload); err != nil {
		t.Fatalf("压缩语料失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭压缩器失败: %v", err)
	}
	return buffer.Bytes()
}

// TestMeasureBodyBudgetAccounting 是第 2 项的离线量化：同一份 1 MiB 正文在
// 明文/gzip 与声明长度/未知长度组合下，读体前记账与读后实际解码量的差异。
// 只记录当前契约，不改变准入行为。
func TestMeasureBodyBudgetAccounting(t *testing.T) {
	const payloadBytes = 1 << 20
	body := `{"messages":["` + strings.Repeat("a", payloadBytes-len(`{"messages":[""]}`)) + `"]}`
	plain := []byte(body)
	compressed := measureGzipPayload(t, plain)

	cases := []struct {
		name          string
		payload       []byte
		encoding      string
		declareLength bool
	}{
		{name: "明文带长度", payload: plain, declareLength: true},
		{name: "gzip带长度", payload: compressed, encoding: "gzip", declareLength: true},
		{name: "明文无长度", payload: plain},
		{name: "gzip无长度", payload: compressed, encoding: "gzip"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			admission := ingress.NewAdmission(ingress.AdmissionOptions{
				MaxInflightBodyBytes: 160 << 20,
				Multiplier:           3,
				Pressure:             func() (uint64, uint64, bool) { return 0, 1 << 40, true },
			})
			accessor, err := NewBodyAccessor(
				bodyTestContext(t, testCase.payload, testCase.encoding, testCase.declareLength),
				BodyAccessOptions{
					Admission: admission,
					Ingress: ingress.Options{
						MaxDecodedBytes:    100 << 20,
						MaxCompressedBytes: 100 << 20,
					},
				},
			)
			if err != nil {
				t.Fatalf("构造正文访问器失败: %v", err)
			}
			defer accessor.Release()

			cost := admission.Stats().Body.ActiveBytes
			readBytes, decodedBytes := accessor.BodyCounts()
			t.Logf("%s: wire=%d decoded=%d activeCost=%d multiplier=3",
				testCase.name, readBytes, decodedBytes, cost)
			if decodedBytes != int64(len(plain)) {
				t.Fatalf("解码字节 = %d，期望 %d", decodedBytes, len(plain))
			}
			switch testCase.name {
			case "明文带长度":
				if cost != int64(len(plain))*3 {
					t.Fatalf("明文带长度成本 = %d，期望 %d", cost, int64(len(plain))*3)
				}
			case "gzip带长度":
				if cost != int64(len(compressed))*3 {
					t.Fatalf("gzip带长度成本 = %d，期望压缩体×3 = %d", cost, int64(len(compressed))*3)
				}
			case "明文无长度", "gzip无长度":
				if cost != 0 {
					t.Fatalf("未知长度成本 = %d，期望 0（当前契约）", cost)
				}
			}
		})
	}
}

// TestMeasureDiagnosticSnapshotRetainsBodyTree 是第 4 项的离线量化：
// 快照持有的 map 与 BodyAccessor 共用同一棵树；从访问器释放树后，快照引用仍持有整棵树。
// 只验证结构持有关系并记录堆量级，不改诊断契约。
func TestMeasureDiagnosticSnapshotRetainsBodyTree(t *testing.T) {
	const payloadBytes = 512 << 10
	body := `{"messages":["` + strings.Repeat("b", payloadBytes-len(`{"messages":[""]}`)) + `"]}`
	payload := []byte(body)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	admission := ingress.NewAdmission(ingress.AdmissionOptions{
		MaxInflightBodyBytes: 32 << 20,
		Multiplier:           3,
		Pressure:             func() (uint64, uint64, bool) { return 0, 1 << 40, true },
	})
	accessor, err := NewBodyAccessor(
		bodyTestContext(t, payload, "", true),
		BodyAccessOptions{
			Admission: admission,
			Ingress: ingress.Options{
				MaxDecodedBytes:    16 << 20,
				MaxCompressedBytes: 16 << 20,
			},
		},
	)
	if err != nil {
		t.Fatalf("构造正文访问器失败: %v", err)
	}
	tree, err := accessor.JSON()
	if err != nil {
		t.Fatalf("解析正文树失败: %v", err)
	}
	// 模拟 dataplane 的 requestSnapshotBody：保存同一个 map 引用。
	snapshot := tree
	accessor.ReleaseTree()
	if _, err := accessor.JSON(); err == nil {
		t.Fatal("ReleaseTree 后访问器不应再返回树")
	}
	messages, ok := snapshot["messages"]
	if !ok || messages == nil {
		t.Fatal("快照引用应仍持有正文树（ReleaseTree 只清访问器引用）")
	}
	items, ok := messages.([]any)
	if !ok || len(items) == 0 {
		t.Fatalf("快照 messages 异常: %T", messages)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	t.Logf("snapshot tree retained: payload=%d heapDelta=%d", len(payload), delta)
	runtime.KeepAlive(snapshot)
	accessor.Release()
}
