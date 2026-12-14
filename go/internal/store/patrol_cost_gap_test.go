package store

import (
	"strings"
	"testing"
)

// TestListCostGapRequestsQueryShape 钉住成本缺口查询的谓词、分类与分页形态：
// 终态已提交 + 成本为空（或只有输家成本）+ 未软删 + 阈值 + (created_at,id) 行值游标，
// 且不得用 OFFSET。
//
// 同时钉住设计性 NULL 行的排除：谓词里必须原样嵌入 BillingCondition（被拦截行 / 回放行 /
// 不计费端点三类的唯一定义处）。warmup 行与 count_tokens 行都属这三类：前者的 blocked_by
// 非空，后者是 NonBillingEndpoints 之一，故它们每轮被计成「成本缺口」是误报。
//
// 分类按可证事实落成 SQL（行内事实 + 价格表存在性）：巡检只消费 reason，不再各自猜。
func TestListCostGapRequestsQueryShape(t *testing.T) {
	query := listCostGapRequestsQuery
	if !strings.Contains(query, BillingCondition) {
		t.Fatalf("成本缺口查询必须复用账本计费口径 BillingCondition（排除设计性 NULL 行），实际:\n%s", query)
	}
	for _, want := range []string{
		"status_code IS NOT NULL",
		"cost_usd IS NULL",
		"cost_breakdown IS NULL",
		"deleted_at IS NULL",
		"created_at < $1",
		"(mr.created_at, mr.id) > ($2, $3)",
		"ORDER BY c.created_at ASC, c.id ASC",
		"LIMIT $4",
		"model_prices",
		"jsonb_typeof(p.price_data) = 'object'",
		"'non_billable'",
		"'no_usage'",
		"'pending_price'",
		"'suspected_write_failure'",
		"mr.hedge_losers -> 0 IS NOT NULL",
		"'unknown'",
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("成本缺口查询必须含 %q，实际:\n%s", want, query)
		}
	}
	if strings.Contains(query, "OFFSET") {
		t.Fatalf("不得用 OFFSET 分页（失败行会反复占据首页）:\n%s", query)
	}
	if strings.Contains(query, "UPDATE") || strings.Contains(query, "usage_ledger") {
		t.Fatalf("缺口扫描必须是只读查询:\n%s", query)
	}
	// 「只有输家已写」只在 winner 成本本应存在时才纳入：2xx + 有用量 + 有价格。
	if !strings.Contains(query, "only_losers AND c.succeeded AND c.has_usage AND c.has_price") {
		t.Fatalf("只输家形态必须按「winner 成本本应存在」收窄，实际:\n%s", query)
	}
}
