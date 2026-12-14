package store

import (
	"reflect"
	"strings"
	"testing"
)

// TestConversionFilterPredicateMatchesSameElement 钉住方向对与档位落在同一条 EXISTS 内：
// 拆成两条独立 EXISTS 会命中「A 元素方向对、B 元素失败」的行。
func TestConversionFilterPredicateMatchesSameElement(t *testing.T) {
	b := &usageLogConditionBuilder{}
	b.addConversionAuditCondition("m.special_settings", UsageLogFilters{
		ConversionClientProtocol: "anthropic-messages",
		ConversionTargetProtocol: "openai-chat",
		ConversionFilter:         ConversionFilterFailed,
	})
	if len(b.conditions) != 1 {
		t.Fatalf("应只追加一条谓词，实际 %d: %+v", len(b.conditions), b.conditions)
	}
	condition := b.conditions[0]
	if strings.Count(condition, "EXISTS") != 1 {
		t.Fatalf("方向与档位必须在同一条 EXISTS 内: %s", condition)
	}
	for _, fragment := range []string{
		"m.special_settings",
		"elem->>'clientProtocol' = $1",
		"elem->>'targetProtocol' = $2",
		"elem->>'type' = $3",
	} {
		if !strings.Contains(condition, fragment) {
			t.Fatalf("谓词缺少 %q: %s", fragment, condition)
		}
	}
	wantArgs := []any{"anthropic-messages", "openai-chat", "protocol_conversion_failed"}
	if !reflect.DeepEqual(b.args, wantArgs) {
		t.Fatalf("参数应为 %v，实际 %v", wantArgs, b.args)
	}
}

// TestConversionFilterFailedAndLossMatchOnlyOwnType 钉住 failed/loss 各自只匹配对应 type。
func TestConversionFilterFailedAndLossMatchOnlyOwnType(t *testing.T) {
	cases := []struct {
		filter UsageLogConversionFilter
		want   string
	}{
		{ConversionFilterFailed, "protocol_conversion_failed"},
		{ConversionFilterLoss, "protocol_conversion_loss"},
	}
	for _, testCase := range cases {
		b := &usageLogConditionBuilder{}
		b.addConversionAuditCondition("m.special_settings", UsageLogFilters{
			ConversionFilter: testCase.filter,
		})
		if len(b.conditions) != 1 || len(b.args) != 1 || b.args[0] != testCase.want {
			t.Fatalf("档位 %q 应只参数化 %q: %+v args=%v",
				testCase.filter, testCase.want, b.conditions, b.args)
		}
		if strings.Contains(b.conditions[0], "clientProtocol") ||
			strings.Contains(b.conditions[0], "targetProtocol") {
			t.Fatalf("未给方向时不应带协议谓词: %s", b.conditions[0])
		}
	}
}

// TestConversionFilterDirectionOnlyCoversAllThreeTypes 钉住只给方向时三类审计条目都算命中。
func TestConversionFilterDirectionOnlyCoversAllThreeTypes(t *testing.T) {
	b := &usageLogConditionBuilder{}
	b.addConversionAuditCondition("m.special_settings", UsageLogFilters{
		ConversionClientProtocol: "openai-chat",
		ConversionTargetProtocol: "anthropic-messages",
	})
	if len(b.conditions) != 1 {
		t.Fatalf("应追加一条谓词: %+v", b.conditions)
	}
	condition := b.conditions[0]
	for _, auditType := range []string{
		"protocol_conversion", "protocol_conversion_failed", "protocol_conversion_loss",
	} {
		if !strings.Contains(condition, "'"+auditType+"'") {
			t.Fatalf("方向谓词应覆盖 %q: %s", auditType, condition)
		}
	}
	if strings.Contains(condition, "elem->>'type' = $") {
		t.Fatalf("未给档位时不应限定单个 type: %s", condition)
	}
}

// TestConversionFilterAbsentAddsNoCondition 钉住未筛选时零额外谓词（也就不产生额外查询）。
func TestConversionFilterAbsentAddsNoCondition(t *testing.T) {
	if (UsageLogFilters{}).HasConversionAuditFilter() {
		t.Fatal("未筛选不应报告需要转换谓词")
	}
	b := &usageLogConditionBuilder{}
	b.addConversionAuditCondition("m.special_settings", UsageLogFilters{})
	if len(b.conditions) != 0 || len(b.args) != 0 {
		t.Fatalf("未筛选不应追加条件: %+v args=%v", b.conditions, b.args)
	}
}

// TestConversionFilterPlaceholdersFollowExistingArgs 钉住占位符编号接着既有参数走。
func TestConversionFilterPlaceholdersFollowExistingArgs(t *testing.T) {
	b := &usageLogConditionBuilder{}
	b.addValue("m.user_id = %s", int64(7))
	b.addConversionAuditCondition("m.special_settings", UsageLogFilters{
		ConversionClientProtocol: "anthropic-messages",
		ConversionTargetProtocol: "openai-chat",
		ConversionFilter:         ConversionFilterLoss,
	})
	condition := b.conditions[1]
	for _, fragment := range []string{
		"elem->>'clientProtocol' = $2",
		"elem->>'targetProtocol' = $3",
		"elem->>'type' = $4",
	} {
		if !strings.Contains(condition, fragment) {
			t.Fatalf("占位符应从既有参数之后编号，缺少 %q: %s", fragment, condition)
		}
	}
	wantArgs := []any{int64(7), "anthropic-messages", "openai-chat", "protocol_conversion_loss"}
	if !reflect.DeepEqual(b.args, wantArgs) {
		t.Fatalf("参数应为 %v，实际 %v", wantArgs, b.args)
	}
}
