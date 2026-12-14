package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestListUnsettledRequestsQueryShape 钉住未终态候选的双过期判据：建行年龄与活性年龄都按
// 库时钟减，续租写的就是库时钟，两边同源才不会被应用时钟的偏差误判。
func TestListUnsettledRequestsQueryShape(t *testing.T) {
	query := listUnsettledRequestsQuery
	for _, want := range []string{
		"status_code IS NULL",
		"deleted_at IS NULL",
		`created_at < now() - ($1::bigint * interval '1 millisecond')`,
		`COALESCE("updated_at", created_at) < now() - ($1::bigint * interval '1 millisecond')`,
		"(created_at, id) > ($2, $3)",
		"ORDER BY created_at ASC, id ASC",
		"LIMIT $4",
		`COALESCE("updated_at", created_at)`,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("未终态查询必须含 %q，实际:\n%s", want, query)
		}
	}
	if strings.Contains(query, "OFFSET") {
		t.Fatalf("不得用 OFFSET 分页（修不好的行会反复占据首页）:\n%s", query)
	}
	if strings.Contains(query, "UPDATE") || strings.Contains(query, "cost_usd") {
		t.Fatalf("候选查询必须是只读、不碰成本列:\n%s", query)
	}
}

// TestRenewLiveRequestsQueryShape 钉住续租的唯一写面：只写 updated_at，只碰未终态、
// 未删、活性已陈旧的行。多写任何一列都会触发账本/outbox 的派生写入。
func TestRenewLiveRequestsQueryShape(t *testing.T) {
	query := renewLiveRequestsQuery
	for _, want := range []string{
		`SET "updated_at" = now()`,
		"id = ANY($1)",
		"status_code IS NULL",
		"deleted_at IS NULL",
		`COALESCE("updated_at", created_at) < now() - ($2::bigint * interval '1 millisecond')`,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("续租语句必须含 %q，实际:\n%s", want, query)
		}
	}
	for _, forbidden := range []string{"cost_usd", "status_code =", "duration_ms", "error_message", "provider_chain"} {
		if strings.Contains(query, forbidden) {
			t.Fatalf("续租不得写 %q（会触发账本/outbox 派生写入）:\n%s", forbidden, query)
		}
	}
}

// TestRenewLiveRequestsRejectsNonPositiveWindow：陈旧窗口为 0 会让每次续租都重写整批行，
// 必须在触库之前拒绝。
func TestRenewLiveRequestsRejectsNonPositiveWindow(t *testing.T) {
	if _, err := (&Pools{}).RenewLiveRequests(context.Background(), []int64{1}, 0); err == nil {
		t.Fatal("陈旧窗口为 0 必须被拒绝")
	}
	if count, err := (&Pools{}).RenewLiveRequests(context.Background(), nil, time.Minute); err != nil || count != 0 {
		t.Fatalf("空批次应为无操作，实际 count=%d err=%v", count, err)
	}
}

// TestBuildRepairUnsettledQueryShape 钉住补写 CAS 的五项复核：id、未删、未终态、双过期、
// 扫描版本。最后一项是续租保护的关键——扫描之后发生的续租会改写活性时间戳，补写必须落败。
func TestBuildRepairUnsettledQueryShape(t *testing.T) {
	statusCode := 499
	message := "CLIENT_ABORTED"
	marker := "patrol-repaired"
	seen := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	patch := DetailsPatch{StatusCode: &statusCode, ErrorMessage: &message, ErrorStack: &marker}

	query, args := BuildRepairUnsettledQuery(42, patch, 30*time.Minute, seen)
	for _, want := range []string{
		`"updated_at" = now()`,
		`"status_code" = $1`,
		`"error_message" = $2`,
		`"error_stack" = $3`,
		"WHERE id = $4",
		"deleted_at IS NULL",
		"status_code IS NULL",
		`created_at < now() - ($5::bigint * interval '1 millisecond')`,
		`COALESCE("updated_at", created_at) < now() - ($5::bigint * interval '1 millisecond')`,
		`COALESCE("updated_at", created_at) IS NOT DISTINCT FROM $6`,
		"RETURNING id",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("补写 CAS 必须含 %q，实际:\n%s", want, query)
		}
	}
	if strings.Contains(query, "cost_usd") || strings.Contains(query, "duration_ms") {
		t.Fatalf("补写不得写成本或时长:\n%s", query)
	}
	if len(args) != 6 {
		t.Fatalf("参数应为 3 个补写值 + id + 阈值 + 扫描版本，实际 %d", len(args))
	}
	if args[3] != int64(42) {
		t.Fatalf("第 4 个参数应为行 id，实际 %v", args[3])
	}
	if args[4] != int64((30 * time.Minute).Milliseconds()) {
		t.Fatalf("第 5 个参数应为阈值毫秒，实际 %v", args[4])
	}
	if got, ok := args[5].(time.Time); !ok || !got.Equal(seen) {
		t.Fatalf("第 6 个参数应为扫描版本，实际 %v", args[5])
	}
}
