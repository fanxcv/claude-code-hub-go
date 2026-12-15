package rectify

import (
	"encoding/json"
	"regexp"
	"strings"
)

// 本文件只做「明确参数校验拒绝」的识别：上游以 400/422 点名字段、给出支持档枚举，
// 且当前真实档不在枚举内时，才允许转发层记住这条能力事实。鉴权、配额、模糊报错、
// 未给枚举或字段不是 reasoning.effort / reasoning_effort 的文案一律不认。

var (
	effortFieldPattern  = regexp.MustCompile(`(?i)reasoning[._]effort`)
	effortDeniedPattern = regexp.MustCompile(
		`(?i)not supported|unsupported|not available|isn'?t available|not allowed|not permitted|not valid|invalid\b|must be one of|should be one of|expected one of|not one of|not in\b|only supports?|unknown|unrecognized|不支持|不支援|无效|無效|不允许|不允許|不可用|不在|仅支持|只支持`,
	)
	effortUnsupportedValuePattern = regexp.MustCompile(
		`(?i)unsupported value:?\s*\\?['"\x60]?([a-z0-9_-]+)\\?['"\x60]?`,
	)
	effortSupportedPattern = regexp.MustCompile(
		`(?i)(?:supported values are|(?:allowed|valid|supported) (?:values|levels|options)|expected one of|must be one of|可选值?|可選值?|支持的值|允许的值|允許的值|仅支持|只支持)\s*(?:are|is)?\s*[:：]?\s*([^.)\]}。）\n，；;]*)`,
	)
	effortQuotedValuePattern = regexp.MustCompile(
		`\\?['"\x60]([A-Za-z][A-Za-z0-9_-]{0,31})\\?['"\x60]`,
	)
	effortWordPattern = regexp.MustCompile(`[A-Za-z][A-Za-z0-9_-]{0,31}`)
)

var effortStopWords = map[string]struct{}{
	"allowed": {}, "and": {}, "are": {}, "available": {}, "be": {}, "effort": {},
	"efforts": {}, "expected": {}, "for": {}, "is": {}, "level": {}, "levels": {},
	"model": {}, "must": {}, "of": {}, "one": {}, "only": {}, "option": {},
	"options": {}, "or": {}, "supported": {}, "that": {}, "the": {}, "this": {},
	"to": {}, "valid": {}, "value": {}, "values": {}, "with": {},
}

// DetectReasoningEffortRefusal 把一次真实 400/422 响应识别为「当前实际发送的思考档位被拒」，
// 并在上游明确列出合法支持档枚举时返回该枚举。判据刻意保守：
//   - 只认 400/422；
//   - 正文必须点名 reasoning.effort 或 reasoning_effort（JSON param 指向别处即否）；
//   - 正文必须有明确拒绝措辞，且列出非空支持档；当前发送档在枚举内时否；
//   - 正文若明确写 Unsupported value: 'x'，x 必须与当前发送档一致。
func DetectReasoningEffortRefusal(statusCode int, body, sent string) ([]string, bool) {
	if statusCode != 400 && statusCode != 422 {
		return nil, false
	}
	sent = strings.ToLower(strings.TrimSpace(sent))
	if sent == "" || body == "" {
		return nil, false
	}
	text, param := effortRefusalText(body)
	if param != "" && !effortFieldPattern.MatchString(param) {
		return nil, false
	}
	combined := text
	if param != "" && !effortFieldPattern.MatchString(text) {
		combined = text + " " + param
	}
	if !effortFieldPattern.MatchString(combined) || !effortDeniedPattern.MatchString(text) {
		return nil, false
	}
	if looksLikeAuthOrQuotaRejection(combined) {
		return nil, false
	}
	if match := effortUnsupportedValuePattern.FindStringSubmatch(text); match != nil && !strings.EqualFold(match[1], sent) {
		return nil, false
	}
	supported := supportedEfforts(text)
	if len(supported) == 0 {
		return nil, false
	}
	for _, level := range supported {
		if level == sent {
			return nil, false
		}
	}
	return supported, true
}

func looksLikeAuthOrQuotaRejection(body string) bool {
	lower := strings.ToLower(body)
	for _, marker := range []string{
		"quota", "rate limit", "rate_limit", "too many requests", "unauthorized", "authentication",
		"invalid api key", "insufficient", "billing", "credit", "permission denied", "access denied",
		"配额", "额度", "余额", "欠费", "鉴权", "认证", "权限",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func effortRefusalText(body string) (string, string) {
	trimmed := strings.TrimSpace(body)
	start := strings.IndexByte(trimmed, '{')
	if start < 0 {
		return trimmed, ""
	}
	var decoded struct {
		Message string          `json:"message"`
		Detail  string          `json:"detail"`
		Msg     string          `json:"msg"`
		Param   string          `json:"param"`
		Error   json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(trimmed[start:]), &decoded) != nil {
		return trimmed, ""
	}
	param := decoded.Param
	parts := make([]string, 0, 4)
	if len(decoded.Error) > 0 {
		var nested struct {
			Message string `json:"message"`
			Param   string `json:"param"`
		}
		if json.Unmarshal(decoded.Error, &nested) == nil {
			if param == "" {
				param = nested.Param
			}
			if nested.Message != "" {
				parts = append(parts, nested.Message)
			}
		} else {
			var errorText string
			if json.Unmarshal(decoded.Error, &errorText) == nil && errorText != "" {
				parts = append(parts, errorText)
			}
		}
	}
	for _, candidate := range []string{decoded.Message, decoded.Detail, decoded.Msg} {
		if candidate != "" {
			parts = append(parts, candidate)
		}
	}
	if len(parts) == 0 {
		return trimmed, param
	}
	return strings.Join(parts, " "), param
}

func supportedEfforts(body string) []string {
	for _, match := range effortSupportedPattern.FindAllStringSubmatch(body, -1) {
		segment := match[1]
		efforts := make([]string, 0, 4)
		seen := make(map[string]struct{}, 4)
		add := func(raw string) {
			level := strings.ToLower(strings.TrimSpace(raw))
			if level == "" {
				return
			}
			if _, stop := effortStopWords[level]; stop {
				return
			}
			if _, duplicate := seen[level]; duplicate {
				return
			}
			seen[level] = struct{}{}
			efforts = append(efforts, level)
		}
		if quoted := effortQuotedValuePattern.FindAllStringSubmatch(segment, -1); len(quoted) > 0 {
			for _, value := range quoted {
				add(value[1])
			}
		} else {
			for _, word := range effortWordPattern.FindAllString(segment, -1) {
				add(word)
			}
		}
		if len(efforts) > 0 {
			return efforts
		}
	}
	return nil
}
