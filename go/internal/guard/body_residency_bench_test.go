package guard

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
)

// 本文件量「正文访问器」这一层的分配与稳态驻留：读体（B/op、allocs/op）与改写后的活堆。
//
// 为什么单列：正文是网关里唯一与请求大小同阶的驻留，任何一次多余的整份复制都会直接放大
// 峰值与准入预算的系数；用同一份语料在改动前后跑同一组 benchmark，才能把「省了多少」变成
// 可复核的数字，而不是一句「应该更快」。

// BenchmarkBodyAccessorReadPlain 量无编码正文从入站流读进访问器的分配。
//
// 语料是生产形态的 claude 正文（一条消息承担绝大部分字节）：无编码时 content-length 即
// 解压后长度，读体可以按它一次分配，而不是 io.ReadAll 的倍增扩容。
func BenchmarkBodyAccessorReadPlain(b *testing.B) {
	benchmarkBodyAccessorRead(b, heapProbePayload(8<<20), "")
}

// BenchmarkBodyAccessorReadGzip 量带编码正文的读体：解压后长度不可预知，不应预分配。
func BenchmarkBodyAccessorReadGzip(b *testing.B) {
	benchmarkBodyAccessorRead(b, gzipBenchPayload(b, heapProbePayload(8<<20)), "gzip")
}

func benchmarkBodyAccessorRead(b *testing.B, payload []byte, encoding string) {
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		pc, err := newBodyBenchContext(b, payload, encoding)
		if err != nil {
			b.Fatalf("构造上下文失败: %v", err)
		}
		b.StartTimer()
		accessor, err := NewBodyAccessor(pc, BodyAccessOptions{})
		if err != nil {
			b.Fatalf("构造正文访问器失败: %v", err)
		}
		accessor.ReleaseTree()
		accessor.Release()
	}
}

// BenchmarkBodyAccessorPatchResidency 量「一次改写 + 取字节 + 释放树」之后的活堆。
//
// 释放树之后仍然活着的只有正文字节本身：未优化时是「入站原字节 + 补丁字节」两份，
// 优化后补丁字节同时充当后续补丁的基线，稳态只剩一份。
func BenchmarkBodyAccessorPatchResidency(b *testing.B) {
	payload := heapProbePayload(8 << 20)
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		pc, err := newBodyBenchContext(b, payload, "")
		if err != nil {
			b.Fatalf("构造上下文失败: %v", err)
		}
		accessor, err := NewBodyAccessor(pc, BodyAccessOptions{})
		if err != nil {
			b.Fatalf("构造正文访问器失败: %v", err)
		}
		tree, err := accessor.JSON()
		if err != nil {
			b.Fatalf("取树失败: %v", err)
		}
		tree["model"] = "claude-opus-4-1"
		if err := accessor.Store(tree); err != nil {
			b.Fatalf("写回失败: %v", err)
		}
		if _, err := accessor.Bytes(); err != nil {
			b.Fatalf("取字节失败: %v", err)
		}
		accessor.ReleaseTree()
		accessor.Release()
		runtime.GC()
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		// 读数期间访问器必须仍然可达：否则编译器会把它判死，GC 量到的是「已回收」。
		runtime.KeepAlive(accessor)
		b.StartTimer()
		b.ReportMetric(float64(stats.HeapAlloc)/(1<<20), "MiB-live")
	}
}

// newBodyBenchContext 造一个声明了长度（与生产入站同形）的请求上下文。
func newBodyBenchContext(b *testing.B, payload []byte, encoding string) (*pctx.Context, error) {
	b.Helper()
	header := http.Header{}
	header.Set("Content-Length", strconv.Itoa(len(payload)))
	if encoding != "" {
		header.Set("Content-Encoding", encoding)
	}
	return pctx.New(pctx.Init{
		Method: "POST", Path: "/v1/messages", Headers: header,
		Body: io.NopCloser(bytes.NewReader(payload)),
	})
}

// gzipBenchPayload 把语料压成 content-encoding: gzip 的入站形态。
func gzipBenchPayload(b *testing.B, payload []byte) []byte {
	b.Helper()
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if _, err := writer.Write(payload); err != nil {
		b.Fatalf("压缩语料失败: %v", err)
	}
	if err := writer.Close(); err != nil {
		b.Fatalf("关闭压缩器失败: %v", err)
	}
	return buffer.Bytes()
}
