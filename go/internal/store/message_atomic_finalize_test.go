package store

import (
	"strings"
	"testing"
)

// 原子终态语句的 SQL 形状：单条 UPDATE、条件谓词、winner 成本与既有输家合计同句。
// 这条是「终态与计费不可分叉」的静态证据：形状一旦退回两条语句，本用例先红。
func TestAtomicFinalizeSQL(t *testing.T) {
	statusCode := 200
	base := DetailsPatch{StatusCode: &statusCode}
	patch, billed := base.WithWinnerCost("1.25", []byte(`{"total":1.25}`))
	if !billed {
		t.Fatal("合法成本应当被接受")
	}
	patch.InputTokens = int64Ptr(11)

	query, args := BuildDetailsPatchQuery(42, patch)

	if count := strings.Count(query, "UPDATE "); count != 1 {
		t.Fatalf("终态与成本必须同一条 UPDATE，实际 %d 条: %s", count, query)
	}
	if !strings.HasPrefix(query, "UPDATE message_request SET ") || !strings.HasSuffix(query, "RETURNING id") {
		t.Fatalf("语句形状不对: %s", query)
	}
	// 条件谓词是唯一赢家判据，不能退化成无条件覆盖。
	if !strings.Contains(query, "WHERE id = $") || !strings.Contains(query, "AND status_code IS NULL") {
		t.Fatalf("缺少终态谓词: %s", query)
	}
	// winner 成本是「本次金额 + 行上已有的 hedge 输家合计」。
	for _, want := range []string{
		`"cost_usd" = $`,
		"'costUsd'",
		"jsonb_array_elements",
		`COALESCE("hedge_losers", '[]'::jsonb)`,
		`"cost_breakdown" = $`,
	} {
		if !strings.Contains(query, want) {
			t.Fatalf("成本表达式缺少 %s: %s", want, query)
		}
	}

	if got := args[len(args)-1]; got != int64(42) {
		t.Fatalf("最后一个参数应为行 id，实际 %#v", got)
	}
	foundCost, foundBreakdown := false, false
	for _, arg := range args {
		if text, ok := arg.(string); ok && text == formattedCostForTest(t, "1.25") {
			foundCost = true
		}
		if raw, ok := arg.([]byte); ok && string(raw) == `{"total":1.25}` {
			foundBreakdown = true
		}
	}
	if !foundCost || !foundBreakdown {
		t.Fatalf("参数里缺成本或明细: %#v", args)
	}

	// 不带成本时不得出现成本列：否则一条「不计费」的终态会把 cost_usd 写成 NULL/0。
	plain, _ := BuildDetailsPatchQuery(42, base)
	for _, absent := range []string{"cost_usd", "cost_breakdown", "hedge_losers"} {
		if strings.Contains(plain, absent) {
			t.Fatalf("未提供成本时 %s 不得出现在 SET 里: %s", absent, plain)
		}
	}
}

// 无效金额按既有语义整段跳过：终态照写、成本不写、不报错。零价是有效金额，必须写。
func TestWithWinnerCostSkipsInvalidAndKeepsZero(t *testing.T) {
	for _, invalid := range []string{"", "  ", "not-a-number", "NaN"} {
		if _, billed := (DetailsPatch{}).WithWinnerCost(invalid, []byte(`{}`)); billed {
			t.Fatalf("非法金额 %q 不得被当作可写成本", invalid)
		}
	}
	patch, billed := (DetailsPatch{}).WithWinnerCost("0", nil)
	if !billed || patch.CostUSD == nil || *patch.CostUSD != formattedCostForTest(t, "0") {
		t.Fatalf("零价是有效金额，必须写入: %+v", patch)
	}
	if patch.CostBreakdown != nil {
		t.Fatalf("没有明细时不得写 cost_breakdown: %s", patch.CostBreakdown)
	}
}

func formattedCostForTest(t *testing.T, value string) string {
	t.Helper()
	formatted, ok := FormatCostForStorage(value)
	if !ok {
		t.Fatalf("成本 %q 应可格式化", value)
	}
	return formatted
}
