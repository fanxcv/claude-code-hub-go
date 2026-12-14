package forward

import (
	"bytes"
	"net/http"
	"strconv"
	"testing"
)

// BenchmarkReadAllBoundedUpstreamJSON 量非流式上游正文的读入分配。
//
// 语料是生产形态的非流式响应（JSON、带 content-length）：上游声明了长度时读缓冲可以一次
// 分配，而 io.ReadAll 的倍增扩容会把同一份正文复制数遍。判据是 B/op 与 allocs/op，
// 正文内容与截断语义由 readAllBounded 的用例钉住。
func BenchmarkReadAllBoundedUpstreamJSON(b *testing.B) {
	benchmarkReadAllBounded(b, 256<<10)
}

func BenchmarkReadAllBoundedUpstreamJSON1MiB(b *testing.B) {
	benchmarkReadAllBounded(b, 1<<20)
}

func benchmarkReadAllBounded(b *testing.B, size int) {
	pattern := []byte(`{"type":"message","content":"abcdefghij"}`)
	payload := bytes.Repeat(pattern, size/len(pattern)+1)[:size]
	header := http.Header{}
	header.Set("Content-Length", strconv.Itoa(len(payload)))
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		body, oversized, err := readAllBounded(
			bytes.NewReader(payload), 64<<20, responseBodyHint(header, 64<<20),
		)
		if err != nil || oversized || len(body) != len(payload) {
			b.Fatalf("读取失败: err=%v oversized=%v len=%d", err, oversized, len(body))
		}
	}
}
