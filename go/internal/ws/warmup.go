package ws

import (
	"encoding/json"
	"strings"
)

// warmupResponseIDPrefix 让连接本地预热的合成 id 与原生存储 id 可分：
// 带此前缀的 previous_response_id 永不转发真实上游，只按连接局部历史还原。
const warmupResponseIDPrefix = "resp_warmup_"

func isLocalWarmupResponseID(responseID string) bool {
	return strings.HasPrefix(responseID, warmupResponseIDPrefix)
}

// runWarmup 在连接本地完成 generate:false 的预热：不调用数据面处理器，
// 只回标准生命周期事件并把预热输入存入同一份有界连接局部历史。
func (c *connection) runWarmup(frame decodedFrame) {
	input := json.RawMessage(`[]`)
	if raw, ok := frame.fields["input"]; ok && !isJSONNull(raw) {
		if !isContinuationInput(raw) {
			c.history.clear()
			c.emitError("invalid_request_error", "Warmup input must be a string or array of input items")
			return
		}
		input = cloneRaw(raw)
	}

	responseID := warmupResponseIDPrefix + newSessionID()
	created, createdErr := marshalWarmupEvent("response.created", responseID, frame.model, "in_progress")
	completed, completedErr := marshalWarmupEvent("response.completed", responseID, frame.model, "completed")
	if createdErr != nil || completedErr != nil {
		c.history.clear()
		c.emitError("invalid_frame", "Warmup response could not be encoded")
		return
	}
	if !c.writeWarmupFrame(created) || !c.writeWarmupFrame(completed) {
		return
	}

	snapshot := newContinuationSnapshot(responseID, frame.model, input, json.RawMessage(`[]`))
	if snapshot == nil {
		c.history.clear()
		return
	}
	c.history.commit(snapshot)
}

func marshalWarmupEvent(eventType, responseID, model, status string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"type": eventType,
		"response": map[string]any{
			"id":     responseID,
			"object": "response",
			"status": status,
			"model":  model,
			"output": []any{},
			"usage": map[string]any{
				"input_tokens":  0,
				"output_tokens": 0,
				"total_tokens":  0,
			},
		},
	})
}

func (c *connection) writeWarmupFrame(payload []byte) bool {
	if err := c.writeFrame(c.ctx, payload); err != nil {
		reason := "outbound_send_error"
		if c.ctx.Err() != nil {
			// 与 emitError / turnWriter.sendFrame 同口径：客户端断开导致的写失败不算服务端故障。
			reason = "client_cancelled"
		}
		c.log.Warn("ws_send_failed", map[string]any{
			"sessionId": c.sessionID,
			"reason":    reason,
			"error":     err.Error(),
		})
		c.cancel()
		return false
	}
	return true
}
