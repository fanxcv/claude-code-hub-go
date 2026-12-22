package gate

import (
	"strconv"
	"strings"
)

// gateDiagnosticMaxBytes 是尝试留痕摘要的字节上限。
const gateDiagnosticMaxBytes = 160

// diagnosticEvents 是摘要里允许出现的事件名（逐字白名单）。
//
// 白名单而非透传：事件名来自上游，原样落库等于把上游自由字符串写进 errorMessage。
var diagnosticEvents = map[string]bool{
	"error":           true, // Anthropic / OpenAI Chat 的流内错误事件
	"response.error":  true, // Responses 的流内错误事件
	"response.failed": true, // Responses 的整条失败事件
}

// diagnosticCodes 是摘要里允许出现的上游错误码（逐字白名单）。
//
// 覆盖三家的 error.type / error.code / Gemini 的 error.status 文档取值；未列出的值一律
// 省略——上游 code 同样是自由字符串（可能回显密钥），宁少一个字段也不多一个泄漏面。
var diagnosticCodes = map[string]bool{
	// Anthropic / OpenAI
	"invalid_request_error":   true,
	"authentication_error":    true,
	"permission_error":        true,
	"not_found_error":         true,
	"request_too_large":       true,
	"rate_limit_error":        true,
	"rate_limit_exceeded":     true,
	"insufficient_quota":      true,
	"invalid_api_key":         true,
	"model_not_found":         true,
	"context_length_exceeded": true,
	"api_error":               true,
	"server_error":            true,
	"overloaded_error":        true,
	"timeout_error":           true,
	// Gemini 的 error.status（gRPC 状态名）
	"INVALID_ARGUMENT":    true,
	"UNAUTHENTICATED":     true,
	"PERMISSION_DENIED":   true,
	"NOT_FOUND":           true,
	"RESOURCE_EXHAUSTED":  true,
	"FAILED_PRECONDITION": true,
	"OUT_OF_RANGE":        true,
	"UNIMPLEMENTED":       true,
	"INTERNAL":            true,
	"UNAVAILABLE":         true,
	"DEADLINE_EXCEEDED":   true,
}

// DiagnosticSummary 生成门控失败的**尝试留痕**摘要（provider_chain[].errorMessage）。
//
// 与 GateErrorBody 分工：那是客户端可见错误体，gate_error 时含上游原文（既有契约，不改）；
// 本函数产出的串只由固定词、白名单常量与整数状态码组成，任何上游自由字符串都进不来——
// 落库与日志不依赖「上游文案恰好干净」。成功路径从不调用本函数，故不新增解析；失败路径只解析
// 这一个被拒的帧，不复用分类器内部那次解析（那需要改分类热路径的签名，得不偿失）。
func DiagnosticSummary(e *PrecommitError) string {
	if e == nil {
		return ""
	}
	parts := []string{"stream_gate_precommit", "reason=" + string(e.Reason)}
	// 畸形帧的 data 不是 JSON 对象：只记原因，绝不从原文里再抽任何东西。
	if e.Reason == FailGateError {
		if record, ok := parseJSONRecord(e.FrameData); ok {
			if event := diagnosticEvent(e.FrameEvent, record); event != "" {
				parts = append(parts, "event="+event)
			}
			if code := diagnosticCode(record); code != "" {
				parts = append(parts, "code="+code)
			}
			if status := diagnosticUpstreamStatus(record); status != 0 {
				parts = append(parts, "upstream_status="+strconv.Itoa(status))
			}
		}
	}
	summary := strings.Join(parts, " ")
	// 白名单已把长度压在上限内；截断是给未来扩充白名单的硬保证——摘要长度不能只靠
	// 「大概够短」。
	if len(summary) > gateDiagnosticMaxBytes {
		summary = summary[:gateDiagnosticMaxBytes]
	}
	return summary
}

// diagnosticEvent 归一事件名（SSE 事件名优先，无事件行时回退载荷顶层 type），只回白名单内的值。
func diagnosticEvent(event string, record map[string]any) string {
	effective := effectiveEventName(event, record)
	if !diagnosticEvents[effective] {
		return ""
	}
	return effective
}

// IsAmbiguousPrecommitErrorFrame 报告门控失败是否来自无明确错误声明的通用 error 帧。
// 只接受 error / response.error，并要求所有 code/type/status 字段为空，避免把显式永久、
// 鉴权、配额或限流错误误判为可补试的歧义错误。
func IsAmbiguousPrecommitErrorFrame(e *PrecommitError) bool {
	if e == nil || e.Reason != FailGateError {
		return false
	}
	record, ok := parseJSONRecord(e.FrameData)
	if !ok {
		return false
	}
	event := effectiveEventName(e.FrameEvent, record)
	if event != "error" && event != "response.error" {
		return false
	}
	if declared, present := record["type"]; present && declared != nil {
		payloadType, ok := declared.(string)
		if !ok {
			return false
		}
		if trimmed := strings.TrimSpace(payloadType); trimmed != "" && trimmed != event {
			return false
		}
	}
	for _, field := range []string{"error", "response"} {
		if declared, present := record[field]; present && declared != nil {
			if _, ok := declared.(map[string]any); !ok {
				return false
			}
		}
	}
	for _, path := range [...]string{
		"code",
		"status",
		"statusCode",
		"error.statusCode",
		"response.status_code",
		"response.statusCode",
		"response.error.statusCode",
		"error.code",
		"error.type",
		"error.status",
		"error.status_code",
		"response.error.code",
		"response.error.type",
		"response.error.status",
		"response.error.status_code",
		"status_code",
		"response.status",
	} {
		if IsNonEmptyValue(ResolvePath(record, path)) {
			return false
		}
	}
	return true
}

// IsTransientServerErrorFrame 报告门控失败是否来自上游**结构化的临时错误帧**：
// response.failed 事件且错误码字段显式等于 server_error。
//
// 只认显式 code 字段：error.type / error.status 是别的字段（自由类型名与 Gemini 的状态名），
// 拿它们当 code 会把永久错误读成临时错误。事件名、载荷 type/status 与显式错误类型的任何
// 冲突一律不认——本函数唯一的用途是放行一次原渠道重放（forward.Deps.TransientRetryOnly），
// 认错一档就多发一次不可安全重放的请求。
func IsTransientServerErrorFrame(e *PrecommitError) bool {
	if e == nil || e.Reason != FailGateError {
		return false
	}
	record, ok := parseJSONRecord(e.FrameData)
	if !ok {
		return false
	}
	if !transientFailedEvent(e.FrameEvent, record) {
		return false
	}
	if explicitServerErrorCode(record) != "server_error" {
		return false
	}
	// 显式声明的 HTTP 状态与之矛盾时以它为准：上游自己说了 4xx（而 error.code 的数值
	// 写法也是 Gemini 的状态码位），就不是服务端临时故障，不得触发同家补试。
	if status := diagnosticUpstreamStatus(record); status >= 400 && status < 500 {
		return false
	}
	// 显式声明的错误类型与之相反时按冲突处理（保守侧：不重放）。
	for _, path := range [...]string{"response.error.type", "error.type"} {
		if declared, ok := ResolvePath(record, path).(string); ok {
			if trimmed := strings.TrimSpace(declared); trimmed != "" && trimmed != "server_error" {
				return false
			}
		}
	}
	return true
}

// IsOverloadPrecommitErrorFrame 报告门控失败是否来自上游**结构化的显式过载错误帧**。
//
// 只认合法错误事件（error / response.error / response.failed）里允许的 code/type 路径显式声明
// overloaded_error；不读自由文案，未知 code 不归入本档，也不归入歧义档。status/type/code 之间
// 出现矛盾、显式 4xx、鉴权/配额/限流声明、畸形帧或无关事件一律不认。
func IsOverloadPrecommitErrorFrame(e *PrecommitError) bool {
	if e == nil || e.Reason != FailGateError {
		return false
	}
	record, ok := parseJSONRecord(e.FrameData)
	if !ok {
		return false
	}
	event, ok := overloadErrorEvent(e.FrameEvent, record)
	if !ok || !overloadErrorShape(event, record) {
		return false
	}
	if !overloadStatusDeclarationsValid(record) {
		return false
	}
	return overloadErrorCode(record)
}

// overloadErrorEvent 校验事件名与载荷 type 一致，且属于合法错误事件。
func overloadErrorEvent(event string, record map[string]any) (string, bool) {
	effective := effectiveEventName(event, record)
	switch effective {
	case "error", "response.error", "response.failed":
	default:
		return "", false
	}
	if declared, present := record["type"]; present && declared != nil {
		payloadType, ok := declared.(string)
		if !ok {
			return "", false
		}
		if trimmed := strings.TrimSpace(payloadType); trimmed != "" && trimmed != effective {
			return "", false
		}
	}
	return effective, true
}

// overloadErrorShape 校验 error / response 容器形态与 response.failed 的 status 声明。
func overloadErrorShape(event string, record map[string]any) bool {
	for _, field := range []string{"error", "response"} {
		if declared, present := record[field]; present && declared != nil {
			if _, ok := declared.(map[string]any); !ok {
				return false
			}
		}
	}
	if declared := ResolvePath(record, "response.error"); declared != nil {
		if _, ok := declared.(map[string]any); !ok {
			return false
		}
	}
	if status, ok := ResolvePath(record, "response.status").(string); ok {
		if trimmed := strings.TrimSpace(status); trimmed != "" && trimmed != "failed" {
			return false
		}
	}
	return true
}

// overloadErrorCode 校验允许的 code/type 路径：至少一处显式 overloaded_error，其余声明不得冲突。
// 顶层 code 也属于显式 code 声明，必须一并校验，不能因嵌套 overloaded_error 而被忽略。
func overloadErrorCode(record map[string]any) bool {
	found := false
	for _, path := range []string{"error.code", "error.type", "response.error.code", "response.error.type", "code"} {
		raw := ResolvePath(record, path)
		switch value := raw.(type) {
		case nil:
			continue
		case string:
			trimmed := strings.TrimSpace(value)
			if trimmed == "" {
				continue
			}
			if trimmed != "overloaded_error" {
				return false
			}
			found = true
		default:
			// 数值只允许出现在嵌套 code 路径且作为状态码声明，由状态校验负责；其余形态视为畸形。
			if path != "error.code" && path != "response.error.code" {
				return false
			}
			if _, ok := value.(float64); !ok {
				return false
			}
		}
	}
	return found
}

// overloadStatusDeclarationsValid 校验显式状态声明：只允许一致的 5xx（或与过载一致的字符串），
// 拒绝 4xx、非 5xx 与互相矛盾的状态码。
func overloadStatusDeclarationsValid(record map[string]any) bool {
	seen := 0
	for _, path := range []string{
		"error.status_code", "error.statusCode", "error.status",
		"error.code", "response.error.code",
		"status_code", "statusCode", "status",
		"response.error.status_code", "response.error.statusCode", "response.error.status",
		"response.status_code", "response.statusCode", "response.status",
	} {
		raw := ResolvePath(record, path)
		if raw == nil {
			continue
		}
		if path == "response.status" {
			value, ok := raw.(string)
			if !ok {
				return false
			}
			trimmed := strings.TrimSpace(value)
			if trimmed != "" && trimmed != "failed" {
				return false
			}
			continue
		}
		switch value := raw.(type) {
		case float64:
			if value != float64(int(value)) {
				return false
			}
			status := int(value)
			if status < 500 || status > 599 {
				return false
			}
			if seen != 0 && seen != status {
				return false
			}
			seen = status
		case string:
			trimmed := strings.TrimSpace(value)
			if trimmed == "" {
				continue
			}
			if path == "error.code" || path == "response.error.code" {
				// code 的字符串形态由 overloadErrorCode 统一校验。
				continue
			}
			if (path == "error.status" || path == "response.error.status") && trimmed == "overloaded_error" {
				continue
			}
			return false
		default:
			return false
		}
	}
	return true
}

// transientFailedEvent 判定这一帧自称且仅自称「response.failed」。
func transientFailedEvent(event string, record map[string]any) bool {
	kind, _ := record["type"].(string)
	kind = strings.TrimSpace(kind)
	if kind != "" && kind != "response.failed" {
		return false
	}
	if trimmed := strings.TrimSpace(event); trimmed != "" {
		if trimmed != "response.failed" {
			return false
		}
	} else if kind == "" {
		return false
	}
	if status, ok := ResolvePath(record, "response.status").(string); ok {
		if trimmed := strings.TrimSpace(status); trimmed != "" && trimmed != "failed" {
			return false
		}
	}
	return true
}

// explicitServerErrorCode 只从显式 code 字段取错误码（不含 type / status 回退）；
// 任一 code 字段取到的值不是 server_error（含白名单外的未知值）即视为两个字段相互矛盾，
// 一律返回空——只跳过不认识的 code 会让「未知 code + 另一路 server_error」被当成临时错误。
func explicitServerErrorCode(record map[string]any) string {
	found := ""
	for _, path := range [...]string{"response.error.code", "error.code"} {
		code, ok := ResolvePath(record, path).(string)
		if !ok {
			continue
		}
		if strings.TrimSpace(code) != "server_error" {
			return ""
		}
		found = "server_error"
	}
	return found
}

// diagnosticCode 按固定路径取首个命中白名单的错误码。
func diagnosticCode(record map[string]any) string {
	for _, path := range [...]string{
		"error.code",
		"error.type",
		"response.error.code",
		"response.error.type",
		"error.status", // Gemini 把错误码放在 status 里
	} {
		code, ok := ResolvePath(record, path).(string)
		if ok && diagnosticCodes[code] {
			return code
		}
	}
	return ""
}

// diagnosticUpstreamStatus 按固定路径取首个 400–599 的整数状态码；0 表示无可记。
func diagnosticUpstreamStatus(record map[string]any) int {
	for _, path := range [...]string{
		"error.status_code",
		"error.status",
		"status_code",
		"response.error.status_code",
		"error.code", // Gemini 的 code 就是 HTTP 状态码
	} {
		number, ok := ResolvePath(record, path).(float64)
		if !ok {
			continue
		}
		status := int(number)
		// 只认整数：400.5 这类值不是状态码，记下来只会误导归因。
		if float64(status) == number && status >= 400 && status <= 599 {
			return status
		}
	}
	return 0
}
