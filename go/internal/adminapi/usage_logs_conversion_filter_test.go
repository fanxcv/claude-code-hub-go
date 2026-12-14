package adminapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// TestParseUsageLogsQueryConversionFilter 钉住两个可选参数的合法值与非法值。
func TestParseUsageLogsQueryConversionFilter(t *testing.T) {
	directions := []struct {
		raw    string
		client string
		target string
	}{
		{"anthropic-messages:openai-chat", "anthropic-messages", "openai-chat"},
		{"anthropic-messages:openai-responses", "anthropic-messages", "openai-responses"},
		{"openai-chat:anthropic-messages", "openai-chat", "anthropic-messages"},
		{"openai-chat:openai-responses", "openai-chat", "openai-responses"},
		{"openai-responses:anthropic-messages", "openai-responses", "anthropic-messages"},
		{"openai-responses:openai-chat", "openai-responses", "openai-chat"},
	}
	for _, direction := range directions {
		request := httptest.NewRequest(http.MethodGet,
			"/api/v1/usage-logs?conversionDirection="+direction.raw+"&conversionFilter=failed", nil)
		query, issues := parseUsageLogsQuery(request)
		if len(issues) != 0 {
			t.Fatalf("合法方向 %q 不应报错: %+v", direction.raw, issues)
		}
		filters := query.filters()
		if filters.ConversionClientProtocol != direction.client ||
			filters.ConversionTargetProtocol != direction.target ||
			filters.ConversionFilter != store.ConversionFilterFailed {
			t.Fatalf("方向 %q 映射不符: %+v", direction.raw, filters)
		}
	}

	// 未传不筛；只传档位时方向对留空。
	request := httptest.NewRequest(http.MethodGet, "/api/v1/usage-logs", nil)
	query, issues := parseUsageLogsQuery(request)
	if len(issues) != 0 || query.filters().HasConversionAuditFilter() {
		t.Fatalf("未传不应施加筛选: %+v %+v", query.filters(), issues)
	}
	request = httptest.NewRequest(http.MethodGet, "/api/v1/usage-logs?conversionFilter=loss", nil)
	query, issues = parseUsageLogsQuery(request)
	if len(issues) != 0 || query.filters().ConversionFilter != store.ConversionFilterLoss {
		t.Fatalf("只传档位应合法: %+v %+v", query.filters(), issues)
	}

	invalidDirections := []string{
		"anthropic-messages:anthropic-messages",
		"openai-chat:openai-chat",
		"anthropic-messages",
		"anthropic-messages:gemini",
		"anthropic-messages:openai-chat:extra",
		"Anthropic-Messages:openai-chat",
	}
	for _, raw := range invalidDirections {
		request = httptest.NewRequest(http.MethodGet,
			"/api/v1/usage-logs?conversionDirection="+raw, nil)
		_, issues = parseUsageLogsQuery(request)
		if len(issues) != 1 || issues[0].Path[0] != "conversionDirection" ||
			issues[0].Code != "invalid_enum_value" {
			t.Fatalf("非法方向 %q 应报 invalid_enum_value: %+v", raw, issues)
		}
	}

	for _, raw := range []string{"bogus", "all", "failed,loss"} {
		request = httptest.NewRequest(http.MethodGet,
			"/api/v1/usage-logs?conversionFilter="+raw, nil)
		_, issues = parseUsageLogsQuery(request)
		if len(issues) != 1 || issues[0].Path[0] != "conversionFilter" ||
			issues[0].Code != "invalid_enum_value" {
			t.Fatalf("非法档位 %q 应报 invalid_enum_value: %+v", raw, issues)
		}
	}
}

// TestParseUsageLogsExportInputConversionFilter 钉住导出体与查询串同口径。
func TestParseUsageLogsExportInputConversionFilter(t *testing.T) {
	parse := func(body string) (usageLogsExportInput, []usageLogsValidationIssue) {
		request := httptest.NewRequest(http.MethodPost, "/api/v1/usage-logs/exports",
			strings.NewReader(body))
		return parseUsageLogsExportCreateBody(request)
	}

	input, issues := parse(
		`{"conversionDirection":"openai-responses:anthropic-messages","conversionFilter":"loss"}`)
	if len(issues) != 0 {
		t.Fatalf("合法导出体不应报错: %+v", issues)
	}
	filters := input.Query.filters()
	if filters.ConversionClientProtocol != "openai-responses" ||
		filters.ConversionTargetProtocol != "anthropic-messages" ||
		filters.ConversionFilter != store.ConversionFilterLoss {
		t.Fatalf("导出体映射不符: %+v", filters)
	}

	// 未传不筛。
	input, issues = parse(`{}`)
	if len(issues) != 0 || input.Query.filters().HasConversionAuditFilter() {
		t.Fatalf("空导出体不应施加筛选: %+v %+v", input.Query.filters(), issues)
	}

	if _, issues = parse(`{"conversionDirection":"openai-chat:openai-chat"}`); len(issues) != 1 ||
		issues[0].Path[0] != "conversionDirection" || issues[0].Code != "invalid_enum_value" {
		t.Fatalf("非法方向应报 invalid_enum_value: %+v", issues)
	}
	if _, issues = parse(`{"conversionFilter":"maybe"}`); len(issues) != 1 ||
		issues[0].Path[0] != "conversionFilter" || issues[0].Code != "invalid_enum_value" {
		t.Fatalf("非法档位应报 invalid_enum_value: %+v", issues)
	}
	if _, issues = parse(`{"conversionDirection":1}`); len(issues) != 1 ||
		issues[0].Code != "invalid_type" {
		t.Fatalf("非字符串方向应报 invalid_type: %+v", issues)
	}
}

// TestUsageLogsConversionFilterStatsCacheKeyIsolation 钉住缓存键必须包含方向对与档位，
// 否则切换筛选条件会命中上一次的统计结果。
func TestUsageLogsConversionFilterStatsCacheKeyIsolation(t *testing.T) {
	fixed := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	module := newStatsCacheTestModule(func() time.Time { return fixed })

	base := store.UsageLogFilters{
		ConversionClientProtocol: "anthropic-messages",
		ConversionTargetProtocol: "openai-chat",
		ConversionFilter:         store.ConversionFilterFailed,
	}
	module.storeCachedStats(base, false, summaryWithRequests(100))
	if got, ok := module.loadCachedStats(base, false); !ok || got.TotalRequests != 100 {
		t.Fatalf("同一筛选应命中：ok=%v total=%d", ok, got.TotalRequests)
	}

	variants := []struct {
		name    string
		filters store.UsageLogFilters
	}{
		{"换方向对", store.UsageLogFilters{
			ConversionClientProtocol: "anthropic-messages",
			ConversionTargetProtocol: "openai-responses",
			ConversionFilter:         store.ConversionFilterFailed,
		}},
		{"换档位", store.UsageLogFilters{
			ConversionClientProtocol: "anthropic-messages",
			ConversionTargetProtocol: "openai-chat",
			ConversionFilter:         store.ConversionFilterLoss,
		}},
		{"去掉档位", store.UsageLogFilters{
			ConversionClientProtocol: "anthropic-messages",
			ConversionTargetProtocol: "openai-chat",
		}},
		{"去掉方向", store.UsageLogFilters{ConversionFilter: store.ConversionFilterFailed}},
		{"不筛选", store.UsageLogFilters{}},
	}
	for _, variant := range variants {
		t.Run(variant.name, func(t *testing.T) {
			if _, ok := module.loadCachedStats(variant.filters, false); ok {
				t.Fatal("不同筛选指纹不应命中同一缓存条目（会串数据）")
			}
		})
	}
}
