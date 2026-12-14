package adminapi

import (
	"strings"

	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// conversionDirections 是允许的六种有向协议对（客户端协议:目标协议）；同协议不成对。
var conversionDirections = []struct {
	client string
	target string
}{
	{"anthropic-messages", "openai-chat"},
	{"anthropic-messages", "openai-responses"},
	{"openai-chat", "anthropic-messages"},
	{"openai-chat", "openai-responses"},
	{"openai-responses", "anthropic-messages"},
	{"openai-responses", "openai-chat"},
}

// parseConversionDirection 校验 conversionDirection 并拆出两端协议。
func parseConversionDirection(raw string) (string, string, *usageLogsValidationIssue) {
	for _, pair := range conversionDirections {
		if raw == pair.client+":"+pair.target {
			return pair.client, pair.target, nil
		}
	}
	expected := make([]string, 0, len(conversionDirections))
	for _, pair := range conversionDirections {
		expected = append(expected, "'"+pair.client+":"+pair.target+"'")
	}
	return "", "", &usageLogsValidationIssue{
		Path: []any{"conversionDirection"},
		Code: "invalid_enum_value",
		Message: "Invalid enum value. Expected " + strings.Join(expected, " | ") +
			", received '" + raw + "'",
	}
}

// parseConversionFilter 校验 conversionFilter 的档位。
func parseConversionFilter(raw string) (store.UsageLogConversionFilter, *usageLogsValidationIssue) {
	switch store.UsageLogConversionFilter(raw) {
	case store.ConversionFilterFailed, store.ConversionFilterLoss:
		return store.UsageLogConversionFilter(raw), nil
	default:
		return "", &usageLogsValidationIssue{
			Path:    []any{"conversionFilter"},
			Code:    "invalid_enum_value",
			Message: "Invalid enum value. Expected 'failed' | 'loss', received '" + raw + "'",
		}
	}
}
