package guard

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// 本文件钉住「按解压后长度预分配读缓冲」不改变读体语义：正文逐字节相同，短读与读错
// 仍按 io.ReadAll 的口径返回已读前缀与错误。
//
// 预分配只应影响分配次数与字节数；一旦它改变内容或错误口径，就是拿正确性换性能。

func TestReadBodyHintKeepsContent(t *testing.T) {
	body := []byte(`{"model":"claude-sonnet-4-5","messages":[]}`)
	cases := []struct {
		name string
		body []byte
		hint int64
	}{
		{name: "长度准确", body: body, hint: int64(len(body))},
		{name: "长度过长（正文提前结束）", body: body, hint: 4096},
		{name: "长度过短（正文更长）", body: body, hint: 3},
		{name: "未知长度", body: body, hint: 0},
		{name: "空正文", body: nil, hint: 16},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readBody(bytes.NewReader(tc.body), tc.hint)
			if err != nil {
				t.Fatalf("读取失败: %v", err)
			}
			if !bytes.Equal(got, tc.body) {
				t.Fatalf("正文 = %q，期望 %q", got, tc.body)
			}
		})
	}
}

// readErrorAfter 先交付 data，再返回固定错误（模拟上游/入站流中途失败）。
type readErrorAfter struct {
	data []byte
	err  error
}

func (r *readErrorAfter) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestReadBodyHintReturnsPrefixOnReadError(t *testing.T) {
	sentinel := errors.New("入站流中途失败")
	reader := &readErrorAfter{data: []byte("0123456789"), err: sentinel}
	got, err := readBody(reader, 32)
	if !errors.Is(err, sentinel) {
		t.Fatalf("错误应原样返回，实得 %v", err)
	}
	if string(got) != "0123456789" {
		t.Fatalf("出错时应返回已读前缀，实得 %q", got)
	}

	// 与 io.ReadAll 的口径对齐：同一条流在未预分配时也返回同一份前缀。
	again, err := io.ReadAll(&readErrorAfter{data: []byte("0123456789"), err: sentinel})
	if !errors.Is(err, sentinel) || !bytes.Equal(again, got) {
		t.Fatalf("预分配改变了错误语义：readBody=%q/%v io.ReadAll=%q/%v", got, err, again, err)
	}
}
