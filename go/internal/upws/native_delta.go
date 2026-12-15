package upws

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// 连接槽内原生增量历史的上界：超限则丢弃历史，下一轮自动全量发送。
const (
	maxNativeHistoryBytes = 4 * 1024 * 1024
	maxNativeHistoryItems = 4096
	// Codex 每轮都会刷新该时间戳，但它不改变请求语义，比较参数时按不存在处理。
	nativeMetadataTimestampKey = "x-codex-ws-stream-request-start-ms"
)

// nativeBase 是一次真实出站全量请求里可安全用于下次增量判定的信息。
type nativeBase struct {
	model      string
	input      json.RawMessage
	params     []byte
	inputItems int
}

// nativeSnapshot 是最近一次完整干净 response.completed 的可复用快照，
// 只随入口连接的 sessionSlot 存活，不跨连接、不按请求头共享。
type nativeSnapshot struct {
	responseID string
	model      string
	input      json.RawMessage
	output     json.RawMessage
	params     []byte
	items      int
	bytes      int
}

// parseNativeBase 从真实出站 body 提取可复用信息；不满足原生增量前提时返回全量原因。
func parseNativeBase(body []byte) (*nativeBase, string) {
	fields, ok := parseJSONObject(body)
	if !ok {
		return nil, "invalid_body"
	}
	return nativeBaseFromFields(fields)
}

func nativeBaseFromFields(fields map[string]json.RawMessage) (*nativeBase, string) {
	store, ok := fields["store"]
	if !ok || !bytes.Equal(bytes.TrimSpace(store), []byte("false")) {
		return nil, "store_not_false"
	}
	if raw, present := fields["conversation"]; present && !isJSONNull(raw) {
		return nil, "conversation_present"
	}
	if raw, present := fields["previous_response_id"]; present && !isJSONNull(raw) {
		return nil, "previous_present"
	}
	modelRaw, ok := fields["model"]
	if !ok {
		return nil, "missing_model"
	}
	var model string
	if err := json.Unmarshal(modelRaw, &model); err != nil || strings.TrimSpace(model) == "" {
		return nil, "invalid_model"
	}
	inputRaw, ok := fields["input"]
	if !ok {
		return nil, "missing_input"
	}
	inputItems, ok := countNativeInputItems(inputRaw)
	if !ok {
		return nil, "invalid_input"
	}
	paramsMap := make(map[string]json.RawMessage, len(fields))
	for key, value := range fields {
		switch key {
		case "input", "previous_response_id", "type":
			continue
		case "client_metadata":
			normalized, keep := normalizeClientMetadata(value)
			if !keep {
				continue
			}
			paramsMap[key] = normalized
		default:
			paramsMap[key] = value
		}
	}
	paramsRaw, err := json.Marshal(paramsMap)
	if err != nil {
		return nil, "invalid_params"
	}
	params, ok := canonicalJSON(paramsRaw, false)
	if !ok {
		return nil, "invalid_params"
	}
	return &nativeBase{
		model:      model,
		input:      cloneRawMessage(inputRaw),
		params:     params,
		inputItems: inputItems,
	}, ""
}

func normalizeClientMetadata(raw json.RawMessage) (json.RawMessage, bool) {
	fields, ok := parseJSONObject(raw)
	if !ok {
		return raw, true
	}
	delete(fields, nativeMetadataTimestampKey)
	if len(fields) == 0 {
		return nil, false
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return raw, true
	}
	return encoded, true
}

// buildNativeDelta 在真实全量出站 body 上判断能否缩为标准 previous_response_id + 新增 input。
// 返回的新 body 是独立字节，不修改原 body；失败时调用方仍发送原全量 body。
// 无论能否缩为增量，都会返回该全量 body 对应的 base（前提是满足原生条件）供终态后存快照。
func buildNativeDelta(body []byte, snapshot *nativeSnapshot) ([]byte, *nativeBase, bool, string) {
	fields, ok := parseJSONObject(body)
	if !ok {
		return nil, nil, false, "invalid_body"
	}
	base, reason := nativeBaseFromFields(fields)
	if base == nil {
		return nil, nil, false, reason
	}
	if snapshot == nil {
		return nil, base, false, "no_history"
	}
	if base.model != snapshot.model {
		return nil, base, false, "model_mismatch"
	}
	if !bytes.Equal(base.params, snapshot.params) {
		return nil, base, false, "params_changed"
	}
	currentItems, ok := parseInputArray(fields["input"])
	if !ok {
		return nil, base, false, "input_not_array"
	}
	expected, ok := snapshotPrefixItems(snapshot)
	if !ok {
		return nil, base, false, "invalid_history"
	}
	if len(currentItems) <= len(expected) {
		return nil, base, false, "no_new_input"
	}
	for index := range expected {
		if !sameHistoryItem(currentItems[index], expected[index]) {
			return nil, base, false, "history_mismatch"
		}
	}
	tail := currentItems[len(expected):]
	encodedTail, err := json.Marshal(tail)
	if err != nil {
		return nil, base, false, "encode_failed"
	}
	encodedPrevious, err := json.Marshal(snapshot.responseID)
	if err != nil {
		return nil, base, false, "encode_failed"
	}
	fields["input"] = encodedTail
	fields["previous_response_id"] = encodedPrevious
	delta, err := json.Marshal(fields)
	if err != nil {
		return nil, base, false, "encode_failed"
	}
	return delta, base, true, ""
}

func newNativeSnapshot(base *nativeBase, responseID string, output json.RawMessage) *nativeSnapshot {
	if base == nil {
		return nil
	}
	responseID = strings.TrimSpace(responseID)
	if responseID == "" {
		return nil
	}
	outputItems, ok := parseOutputItems(output)
	if !ok {
		return nil
	}
	items := base.inputItems + len(outputItems)
	if items > maxNativeHistoryItems {
		return nil
	}
	outputCopy := cloneRawMessage(output)
	totalBytes := len(base.input) + len(outputCopy) + len(base.params) + len(responseID)
	if totalBytes > maxNativeHistoryBytes {
		return nil
	}
	return &nativeSnapshot{
		responseID: responseID,
		model:      base.model,
		input:      cloneRawMessage(base.input),
		output:     outputCopy,
		params:     append([]byte(nil), base.params...),
		items:      items,
		bytes:      totalBytes,
	}
}

func snapshotPrefixItems(snapshot *nativeSnapshot) ([]json.RawMessage, bool) {
	if snapshot == nil {
		return nil, false
	}
	inputItems, ok := historyInputItems(snapshot.input)
	if !ok {
		return nil, false
	}
	outputItems, ok := parseOutputItems(snapshot.output)
	if !ok {
		return nil, false
	}
	items := make([]json.RawMessage, 0, len(inputItems)+len(outputItems))
	items = append(items, inputItems...)
	items = append(items, outputItems...)
	return items, true
}

func historyInputItems(raw json.RawMessage) ([]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return nil, false
		}
		message, err := json.Marshal(struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{Role: "user", Content: text})
		if err != nil {
			return nil, false
		}
		return []json.RawMessage{message}, true
	}
	return parseInputArray(trimmed)
}

func countNativeInputItems(raw json.RawMessage) (int, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, false
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return 0, false
		}
		return 1, true
	}
	items, ok := parseInputArray(trimmed)
	if !ok {
		return 0, false
	}
	return len(items), true
}

func parseInputArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	items, ok := parseRawArray(raw)
	if !ok {
		return nil, false
	}
	for _, item := range items {
		trimmed := bytes.TrimSpace(item)
		if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '"') {
			return nil, false
		}
		if trimmed[0] == '{' {
			if _, valid := parseJSONObject(trimmed); !valid {
				return nil, false
			}
		}
	}
	return items, true
}

func parseOutputItems(raw json.RawMessage) ([]json.RawMessage, bool) {
	items, ok := parseRawArray(raw)
	if !ok {
		return nil, false
	}
	for _, item := range items {
		trimmed := bytes.TrimSpace(item)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return nil, false
		}
		if _, valid := parseJSONObject(trimmed); !valid {
			return nil, false
		}
	}
	return items, true
}

func parseRawArray(raw json.RawMessage) ([]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, false
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, false
	}
	return items, true
}

func parseJSONObject(raw []byte) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields == nil {
		return nil, false
	}
	return fields, true
}

func parseCompletedEvent(frame []byte) (string, json.RawMessage, bool) {
	fields, ok := parseJSONObject(frame)
	if !ok {
		return "", nil, false
	}
	responseRaw, ok := fields["response"]
	if !ok {
		return "", nil, false
	}
	return parseCompletedResponseObject(responseRaw)
}

func parseCompletedResponseObject(raw json.RawMessage) (string, json.RawMessage, bool) {
	response, ok := parseJSONObject(raw)
	if !ok {
		return "", nil, false
	}
	if statusRaw, present := response["status"]; present && !isJSONNull(statusRaw) {
		var status string
		if json.Unmarshal(statusRaw, &status) != nil || status != "completed" {
			return "", nil, false
		}
	}
	idRaw, ok := response["id"]
	if !ok {
		return "", nil, false
	}
	var responseID string
	if json.Unmarshal(idRaw, &responseID) != nil || strings.TrimSpace(responseID) == "" {
		return "", nil, false
	}
	output, ok := response["output"]
	if !ok {
		return "", nil, false
	}
	if _, valid := parseOutputItems(output); !valid {
		return "", nil, false
	}
	return responseID, cloneRawMessage(output), true
}

func isPreviousResponseNotFoundFrame(frame []byte) bool {
	fields, ok := parseJSONObject(frame)
	if !ok {
		return false
	}
	eventType := rawJSONStringField(fields, "type")
	if eventType != "error" && eventType != "response.failed" {
		return false
	}
	if errorCodeEquals(fields, "previous_response_not_found") {
		return true
	}
	return matchErrorObject(fields, objectHasPreviousResponseNotFoundMessage)
}

// nativeDeltaRejectionReason 判定增量的首帧是否是可安全全量恢复的明确拒绝。
// 第二个返回值标记该连接是否应短期降级为始终全量（参数明确不支持）。
func nativeDeltaRejectionReason(frame []byte) (string, bool) {
	if isPreviousResponseNotFoundFrame(frame) {
		return "previous_response_not_found", false
	}
	if isPreviousResponseIDRejectedFrame(frame) {
		return "previous_response_id_rejected", true
	}
	return "", false
}

func isPreviousResponseIDRejectedFrame(frame []byte) bool {
	fields, ok := parseJSONObject(frame)
	if !ok {
		return false
	}
	eventType := rawJSONStringField(fields, "type")
	if eventType != "error" && eventType != "response.failed" {
		return false
	}
	return matchErrorObject(fields, objectRejectsPreviousResponseID)
}

func matchErrorObject(fields map[string]json.RawMessage, match func(map[string]json.RawMessage) bool) bool {
	if match(fields) {
		return true
	}
	if raw, present := fields["error"]; present {
		if nested, ok := parseJSONObject(raw); ok && matchErrorObject(nested, match) {
			return true
		}
	}
	if raw, present := fields["response"]; present {
		if response, ok := parseJSONObject(raw); ok {
			if rawError, has := response["error"]; has {
				if nested, ok := parseJSONObject(rawError); ok && matchErrorObject(nested, match) {
					return true
				}
			}
		}
	}
	return false
}

func objectHasPreviousResponseNotFoundMessage(fields map[string]json.RawMessage) bool {
	message := strings.ToLower(rawJSONStringField(fields, "message"))
	if message == "" {
		return false
	}
	namesResponse := strings.Contains(message, "previous_response_id") || strings.Contains(message, "previous response")
	return namesResponse && (strings.Contains(message, "not found") || strings.Contains(message, "does not exist"))
}

func objectRejectsPreviousResponseID(fields map[string]json.RawMessage) bool {
	param := strings.ToLower(strings.TrimSpace(rawJSONStringField(fields, "param")))
	code := strings.ToLower(strings.TrimSpace(rawJSONStringField(fields, "code")))
	message := strings.ToLower(rawJSONStringField(fields, "message"))
	namesParameter := param == "previous_response_id" ||
		strings.Contains(message, "previous_response_id") ||
		strings.Contains(code, "previous_response_id")
	if !namesParameter {
		return false
	}
	return rejectionText(code) || rejectionText(message)
}

func rejectionText(text string) bool {
	if text == "" {
		return false
	}
	for _, marker := range []string{
		"unsupported",
		"not support",
		"n't support",
		"unknown",
		"unrecognized",
		"unexpected",
		"not permit",
		"not allow",
		"extra inputs are not permitted",
		"invalid parameter",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func rawJSONStringField(fields map[string]json.RawMessage, key string) string {
	raw, present := fields[key]
	if !present {
		return ""
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	return value
}

func errorCodeEquals(fields map[string]json.RawMessage, want string) bool {
	if raw, present := fields["code"]; present {
		var code string
		if json.Unmarshal(raw, &code) == nil && code == want {
			return true
		}
	}
	for _, key := range []string{"error", "response"} {
		raw, present := fields[key]
		if !present {
			continue
		}
		nested, ok := parseJSONObject(raw)
		if !ok {
			continue
		}
		if key == "response" {
			if rawErr, hasErr := nested["error"]; hasErr {
				if inner, valid := parseJSONObject(rawErr); valid && errorCodeEquals(inner, want) {
					return true
				}
			}
			continue
		}
		if errorCodeEquals(nested, want) {
			return true
		}
	}
	return false
}

func sameHistoryItem(left, right json.RawMessage) bool {
	leftCanonical, ok := canonicalJSON(left, true)
	if !ok {
		return false
	}
	rightCanonical, ok := canonicalJSON(right, true)
	if !ok {
		return false
	}
	return bytes.Equal(leftCanonical, rightCanonical)
}

func canonicalJSON(raw []byte, dropEmptyMetadata bool) ([]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	normalized := normalizeJSONValue(value, dropEmptyMetadata)
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func normalizeJSONValue(value any, dropEmptyMetadata bool) any {
	switch typed := value.(type) {
	case map[string]any:
		normalized := make(map[string]any, len(typed))
		for key, item := range typed {
			if dropEmptyMetadata && (key == "annotations" || key == "logprobs") {
				if list, ok := item.([]any); ok && len(list) == 0 {
					continue
				}
			}
			normalized[key] = normalizeJSONValue(item, dropEmptyMetadata)
		}
		return normalized
	case []any:
		normalized := make([]any, len(typed))
		for index, item := range typed {
			normalized[index] = normalizeJSONValue(item, dropEmptyMetadata)
		}
		return normalized
	default:
		return value
	}
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func cloneRawMessage(raw json.RawMessage) json.RawMessage {
	return append(json.RawMessage(nil), bytes.TrimSpace(raw)...)
}
