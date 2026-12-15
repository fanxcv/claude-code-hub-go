package forward

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/fanxcv/claude-code-hub-go/go/internal/convert"
	"github.com/fanxcv/claude-code-hub-go/go/internal/dial"
)

const (
	maxClientTurnMetadataBytes = 32 << 10
	maxClientTurnIdentifier    = 128
)

// ClientTurnMetadata 是客户端显式声明的轮次身份，仅用于内存隔离，不落盘、不输出。
type ClientTurnMetadata struct {
	ThreadID string
	TurnID   string
}

// ExtractClientTurn 从请求的 client_metadata 或 x-codex-turn-metadata 头提取显式 thread/turn。
// 缺失、类型不符、超长或带控制字符一律丢弃，不猜测。
func ExtractClientTurn(clientMetadata any, headers http.Header) ClientTurnMetadata {
	var turn ClientTurnMetadata
	if metadata, ok := clientMetadata.(map[string]any); ok {
		if raw, ok := metadata["x-codex-turn-metadata"]; ok {
			switch value := raw.(type) {
			case string:
				turn.mergeJSON(value)
			case map[string]any:
				turn.mergeMap(value)
			}
		}
		turn.mergeMap(metadata)
	}
	if (turn.ThreadID == "" || turn.TurnID == "") && headers != nil {
		if raw := turnHeaderValueFold(headers, "x-codex-turn-metadata"); raw != "" {
			turn.mergeJSON(raw)
		}
	}
	if !validClientTurnValue(turn.ThreadID) || !validClientTurnValue(turn.TurnID) {
		return ClientTurnMetadata{}
	}
	return turn
}

func (t *ClientTurnMetadata) mergeJSON(raw string) {
	if len(raw) == 0 || len(raw) > maxClientTurnMetadataBytes {
		return
	}
	var parsed map[string]any
	if json.Unmarshal([]byte(raw), &parsed) != nil {
		return
	}
	if nested, ok := parsed["client_metadata"].(map[string]any); ok {
		t.mergeMap(nested)
	}
	t.mergeMap(parsed)
}

func (t *ClientTurnMetadata) mergeMap(metadata map[string]any) {
	if metadata == nil {
		return
	}
	if t.ThreadID == "" {
		if value, ok := metadata["thread_id"].(string); ok {
			t.ThreadID = value
		}
	}
	if t.TurnID == "" {
		if value, ok := metadata["turn_id"].(string); ok {
			t.TurnID = value
		}
	}
}

func validClientTurnValue(value string) bool {
	if value == "" || len(value) > maxClientTurnIdentifier || !utf8.ValidString(value) {
		return false
	}
	if strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func turnHeaderValueFold(headers http.Header, name string) string {
	for key, values := range headers {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				return value
			}
		}
	}
	return ""
}

func stripTurnStateHeader(headers http.Header) http.Header {
	if headers == nil {
		return nil
	}
	found := false
	for name := range headers {
		if strings.EqualFold(name, dial.CodexTurnStateHeader) {
			found = true
			break
		}
	}
	if !found {
		return headers
	}
	cloned := headers.Clone()
	for name := range cloned {
		if strings.EqualFold(name, dial.CodexTurnStateHeader) {
			delete(cloned, name)
		}
	}
	return cloned
}

func newCodexTurnStateBinding(client ClientRequest, provider Provider, target string) *dial.TurnStateBinding {
	if provider.Type != convert.ProviderCodex || client.UserID <= 0 || client.KeyID <= 0 {
		return nil
	}
	return dial.NewTurnStateBinding(dial.TurnStateInput{
		UserID:         client.UserID,
		KeyID:          client.KeyID,
		ProviderID:     provider.ID,
		Credential:     provider.Key,
		AccountHeaders: provider.CustomHeaders,
		Target:         target,
		Thread:         client.Turn.ThreadID,
		Turn:           client.Turn.TurnID,
	})
}
