package ws

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	previousResponseField = "previous_response_id"
	conversationField     = "conversation"

	// 快照同时按字节与条目数设限：超限时不保存并丢弃旧链，避免单连接无限增长。
	maxContinuationSnapshotBytes = 4 * 1024 * 1024
	maxContinuationItems         = 4096
)

// decodedFrame 是校验并改写后的 response.create 帧字段。
type decodedFrame struct {
	fields                map[string]json.RawMessage
	model                 string
	hasPreviousResponseID bool
	warmup                bool
}

// continuationTurn 记录本轮展开后的完整输入，供成功终态后生成新快照。
type continuationTurn struct {
	model      string
	input      json.RawMessage
	inputValid bool
}

// continuationSnapshot 是单条连接最近一次完整成功轮次的快照。
type continuationSnapshot struct {
	responseID string
	model      string
	input      json.RawMessage
	output     json.RawMessage
	items      int
	bytes      int
}

// continuationHistory 只存在于 connection 内：严禁跨 socket，也不按请求头或 session id 共享。
type continuationHistory struct {
	latest *continuationSnapshot
}

func (h *continuationHistory) clear() {
	h.latest = nil
}

func (h *continuationHistory) lookup(responseID, model string) (*continuationSnapshot, string) {
	snapshot := h.latest
	if snapshot == nil {
		return nil, "missing"
	}
	if snapshot.responseID != responseID {
		return nil, "not_latest"
	}
	if snapshot.model != model {
		return nil, "model_mismatch"
	}
	return snapshot, ""
}

func (h *continuationHistory) commit(snapshot *continuationSnapshot) {
	h.latest = snapshot
}

// prepareTurn 仅对显式 store:false 的无状态轮次做连接局部历史还原。
// 原生存储轮次与带显式会话状态的轮次一律直通并重置快照，避免改写原生语义。
func (c *connection) prepareTurn(frame decodedFrame) ([]byte, *continuationTurn, *frameFailure) {
	storeRaw, storePresent := frame.fields["store"]
	storeFalse := storePresent && bytes.Equal(bytes.TrimSpace(storeRaw), []byte("false"))
	previousRaw, previousPresent := frame.fields[previousResponseField]
	previousIsNull := previousPresent && isJSONNull(previousRaw)
	if previousIsNull {
		previousPresent = false
	}
	var previousID string
	previousIsWarmup := previousPresent && json.Unmarshal(previousRaw, &previousID) == nil && isLocalWarmupResponseID(previousID)

	if !storeFalse && !previousIsWarmup {
		c.history.clear()
		c.logContinuation("passthrough", "store_not_false", 0, 0)
		return encodeFrameFields(frame.fields, nil)
	}
	if conversationRaw, ok := frame.fields[conversationField]; ok && isMeaningfulRaw(conversationRaw) && !previousIsWarmup {
		c.history.clear()
		c.logContinuation("passthrough", "explicit_state", 0, 0)
		return encodeFrameFields(frame.fields, nil)
	}
	if previousIsNull {
		delete(frame.fields, previousResponseField)
	}

	inputRaw, inputPresent := frame.fields["input"]

	if !previousPresent {
		var snapshotInput json.RawMessage
		if inputPresent && isContinuationInput(inputRaw) {
			snapshotInput = cloneRaw(inputRaw)
		}
		c.history.clear()
		c.logContinuation("full", "", 0, 0)
		turn := &continuationTurn{model: frame.model, input: snapshotInput, inputValid: snapshotInput != nil}
		return encodeFrameFields(frame.fields, turn)
	}

	if err := json.Unmarshal(previousRaw, &previousID); err != nil || strings.TrimSpace(previousID) == "" {
		c.history.clear()
		c.logContinuation("miss", "invalid_previous_response_id", 0, 0)
		return nil, nil, previousNotFoundFailure()
	}

	snapshot, reason := c.history.lookup(previousID, frame.model)
	if snapshot == nil {
		c.history.clear()
		c.logContinuation("miss", reason, 0, 0)
		return nil, nil, previousNotFoundFailure()
	}
	if !inputPresent || !isContinuationInput(inputRaw) {
		c.history.clear()
		c.logContinuation("invalid", "invalid_input", 0, 0)
		return nil, nil, &frameFailure{
			code:    "invalid_request_error",
			message: "Continuation input must be a string or array of input items",
		}
	}

	expanded, items, err := expandContinuationInput(snapshot, inputRaw)
	if err != nil {
		c.history.clear()
		c.logContinuation("invalid", "expand_failed", 0, 0)
		return nil, nil, &frameFailure{
			code:    "invalid_request_error",
			message: "Failed to expand continuation input",
		}
	}

	frame.fields["input"] = expanded
	delete(frame.fields, previousResponseField)
	// 旧链在展开后立即作废；只有本轮完整成功才会在 finish 中提交新快照。
	c.history.clear()
	c.logContinuation("hit", "", len(expanded), items)
	if !storeFalse {
		return encodeFrameFields(frame.fields, nil)
	}
	turn := &continuationTurn{model: frame.model, input: expanded, inputValid: true}
	return encodeFrameFields(frame.fields, turn)
}

func encodeFrameFields(fields map[string]json.RawMessage, turn *continuationTurn) ([]byte, *continuationTurn, *frameFailure) {
	encoded, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, &frameFailure{
			code:    "invalid_frame",
			message: fmt.Sprintf("Frame could not be re-encoded: %s", err.Error()),
		}
	}
	return encoded, turn, nil
}

func previousNotFoundFailure() *frameFailure {
	return &frameFailure{
		code:    "previous_response_not_found",
		message: "Previous response is not available for continuation",
	}
}

func (c *connection) logContinuation(outcome, reason string, expandedBytes, items int) {
	fields := map[string]any{
		"sessionId":     c.sessionID,
		"outcome":       outcome,
		"hit":           outcome == "hit",
		"expandedBytes": expandedBytes,
	}
	if reason != "" {
		fields["reason"] = reason
	}
	if items > 0 {
		fields["items"] = items
	}
	c.log.Info("ws_continuation", fields)
}

func (t *turnWriter) captureSSECompleted(data []byte) {
	if t.continuation == nil {
		return
	}
	var envelope struct {
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		t.candidate = nil
		return
	}
	t.captureResponseObject(envelope.Response)
}

func (t *turnWriter) captureResponseObject(raw json.RawMessage) {
	if t.continuation == nil || !t.continuation.inputValid {
		t.candidate = nil
		return
	}
	responseID, output, ok := parseCompletedResponseObject(raw)
	if !ok {
		t.candidate = nil
		return
	}
	t.candidate = newContinuationSnapshot(responseID, t.continuation.model, t.continuation.input, output)
}

func (t *turnWriter) commitContinuation() {
	if t.failed || t.failureLocked || t.continuation == nil || classifyWSEventType(t.terminalType) != wsEventCompleted || t.candidate == nil {
		t.conn.history.clear()
		return
	}
	t.conn.history.commit(t.candidate)
}

func parseCompletedResponseObject(raw json.RawMessage) (string, json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", nil, false
	}
	var response map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &response); err != nil || response == nil {
		return "", nil, false
	}
	if statusRaw, ok := response["status"]; ok && !isJSONNull(statusRaw) {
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
	if !ok || !isOutputItems(output) {
		return "", nil, false
	}
	return responseID, output, true
}

func newContinuationSnapshot(responseID, model string, input, output json.RawMessage) *continuationSnapshot {
	if strings.TrimSpace(responseID) == "" || !isContinuationInput(input) || !isOutputItems(output) {
		return nil
	}
	inputCopy := cloneRaw(input)
	outputCopy := cloneRaw(output)
	totalItems := continuationItemCount(inputCopy) + continuationItemCount(outputCopy)
	totalBytes := len(responseID) + len(inputCopy) + len(outputCopy)
	if totalItems > maxContinuationItems || totalBytes > maxContinuationSnapshotBytes {
		return nil
	}
	return &continuationSnapshot{
		responseID: responseID,
		model:      model,
		input:      inputCopy,
		output:     outputCopy,
		items:      totalItems,
		bytes:      totalBytes,
	}
}

func expandContinuationInput(snapshot *continuationSnapshot, delta json.RawMessage) (json.RawMessage, int, error) {
	items := make([]json.RawMessage, 0, snapshot.items)
	var err error
	items, err = appendContinuationItems(items, snapshot.input)
	if err != nil {
		return nil, 0, err
	}
	output, ok := parseRawArray(snapshot.output)
	if !ok {
		return nil, 0, fmt.Errorf("stored continuation output is not an array")
	}
	items = append(items, output...)
	items, err = appendContinuationItems(items, delta)
	if err != nil {
		return nil, 0, err
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return nil, 0, err
	}
	return encoded, len(items), nil
}

func appendContinuationItems(items []json.RawMessage, raw json.RawMessage) ([]json.RawMessage, error) {
	if isJSONString(raw) {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, err
		}
		message, err := json.Marshal(struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		}{Role: "user", Content: text})
		if err != nil {
			return nil, err
		}
		return append(items, message), nil
	}
	parsed, ok := parseRawArray(raw)
	if !ok {
		return nil, fmt.Errorf("continuation input is not a string or array")
	}
	return append(items, parsed...), nil
}

func isMeaningfulRaw(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	switch trimmed[0] {
	case '"':
		var text string
		return json.Unmarshal(trimmed, &text) == nil && text != ""
	case '[':
		items, ok := parseRawArray(trimmed)
		return !ok || len(items) > 0
	case '{':
		var object map[string]json.RawMessage
		return json.Unmarshal(trimmed, &object) != nil || len(object) > 0
	default:
		return true
	}
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func isJSONString(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return false
	}
	var text string
	return json.Unmarshal(trimmed, &text) == nil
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

func isInputArray(raw json.RawMessage) bool {
	items, ok := parseRawArray(raw)
	if !ok {
		return false
	}
	for _, item := range items {
		trimmed := bytes.TrimSpace(item)
		if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '"') {
			return false
		}
	}
	return true
}

func isContinuationInput(raw json.RawMessage) bool {
	return isJSONString(raw) || isInputArray(raw)
}

func isOutputItems(raw json.RawMessage) bool {
	items, ok := parseRawArray(raw)
	if !ok {
		return false
	}
	for _, item := range items {
		trimmed := bytes.TrimSpace(item)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return false
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &object); err != nil || object == nil {
			return false
		}
	}
	return true
}

func continuationItemCount(raw json.RawMessage) int {
	if isJSONString(raw) {
		return 1
	}
	items, ok := parseRawArray(raw)
	if !ok {
		return 0
	}
	return len(items)
}

func cloneRaw(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	return append(json.RawMessage(nil), trimmed...)
}
