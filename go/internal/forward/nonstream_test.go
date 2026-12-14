package forward

import (
	"bytes"
	"net/http"
	"testing"
)

// 本文件钉住「按上游声明长度预分配读缓冲」不改变任何可观察语义：正文逐字节相同、
// 截断仍按 limit 报告、声明长度失真（过长/过短/非法）都只是容量提示。
//
// 预分配只应影响分配次数与字节数；一旦它改变内容或截断判定，就是拿正确性换性能。

func TestReadAllBoundedHintKeepsContentAndTruncation(t *testing.T) {
	body := []byte("0123456789")
	cases := []struct {
		name      string
		body      []byte
		limit     int64
		hint      int64
		want      []byte
		oversized bool
	}{
		{name: "声明长度准确", body: body, limit: 0, hint: 10, want: body},
		{name: "声明长度过长（正文提前结束）", body: body, limit: 0, hint: 4096, want: body},
		{name: "声明长度过短（正文更长）", body: body, limit: 0, hint: 3, want: body},
		{name: "无声明长度", body: body, limit: 0, hint: 0, want: body},
		{name: "空正文", body: nil, limit: 0, hint: 16, want: []byte{}},
		{name: "超限仍截断", body: body, limit: 4, hint: 10, want: body[:4], oversized: true},
		{name: "声明长度超限（容量夹到 limit+1）", body: body, limit: 4, hint: 1 << 20, want: body[:4], oversized: true},
		{name: "未超限且 limit 生效", body: body, limit: 10, hint: 10, want: body},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, oversized, err := readAllBounded(bytes.NewReader(tc.body), tc.limit, tc.hint)
			if err != nil {
				t.Fatalf("读取失败: %v", err)
			}
			if oversized != tc.oversized {
				t.Fatalf("oversized = %v，期望 %v", oversized, tc.oversized)
			}
			if !bytes.Equal(got, tc.want) {
				t.Fatalf("正文 = %q，期望 %q", got, tc.want)
			}
		})
	}
}

func TestResponseBodyHintClampsToLimit(t *testing.T) {
	cases := []struct {
		name   string
		header http.Header
		limit  int64
		want   int64
	}{
		{name: "合法长度", header: http.Header{"Content-Length": []string{"123"}}, limit: 1024, want: 123},
		{name: "缺头", header: http.Header{}, limit: 1024, want: 0},
		{name: "非法值", header: http.Header{"Content-Length": []string{"12x"}}, limit: 1024, want: 0},
		{name: "负值", header: http.Header{"Content-Length": []string{"-1"}}, limit: 1024, want: 0},
		// 虚报一个巨大长度时，预分配不得超过本函数会读到的最多字节（limit+1），
		// 也不得超过预分配上限（1 MiB）。
		{name: "超过 limit", header: http.Header{"Content-Length": []string{"1048576"}}, limit: 1024, want: 1025},
		{name: "超过预分配上限", header: http.Header{"Content-Length": []string{"8388608"}}, limit: 64 << 20, want: maxResponseBodyHint},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := responseBodyHint(tc.header, tc.limit); got != tc.want {
				t.Fatalf("hint = %d，期望 %d", got, tc.want)
			}
		})
	}
}
