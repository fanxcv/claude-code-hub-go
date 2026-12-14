package store

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// 本文件钉住写语句的重试判据：哪些错误值得再发一次。分类错了的两种后果都是实打实的——
// 把永久错误重试三遍只是白耗往返，把瞬时错误判成永久则直接丢一次本可成功的写入。
func TestIsPermanentError(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		permanent bool
	}{
		{name: "nil", err: nil, permanent: false},
		{name: "非 PG 错误按瞬时", err: errors.New("connection reset by peer"), permanent: false},
		{name: "包装后仍可识别", err: fmt.Errorf("store: 终态更新失败: %w", &pgconn.PgError{Code: "23505"}), permanent: true},
		{name: "数据异常 22P02", err: &pgconn.PgError{Code: "22P02"}, permanent: true},
		{name: "约束违反 23505", err: &pgconn.PgError{Code: "23505"}, permanent: true},
		{name: "语法或访问规则 42501", err: &pgconn.PgError{Code: "42501"}, permanent: true},
		{name: "序列化失败 40001", err: &pgconn.PgError{Code: "40001"}, permanent: false},
		{name: "死锁 40P01", err: &pgconn.PgError{Code: "40P01"}, permanent: false},
		{name: "连接异常 08006", err: &pgconn.PgError{Code: "08006"}, permanent: false},
		{name: "查询取消 57014", err: &pgconn.PgError{Code: "57014"}, permanent: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := IsPermanentError(testCase.err); got != testCase.permanent {
				t.Fatalf("IsPermanentError(%v) = %v, want %v", testCase.err, got, testCase.permanent)
			}
		})
	}
}
