package dial

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func codexTurnStateTestBinding(turn string) *TurnStateBinding {
	return NewTurnStateBinding(TurnStateInput{
		UserID:     101,
		KeyID:      202,
		ProviderID: 303,
		Credential: "sk-test",
		AccountHeaders: map[string]string{
			"chatgpt-account-id": "acct-test",
		},
		Target: "http://upstream.example.com/v1/responses",
		Thread: "thread-test",
		Turn:   turn,
	})
}

func TestCodexTurnStateValidationTTLBoundAndDiagnostics(t *testing.T) {
	savedStore := codexTurnStates
	current := time.Unix(1700000000, 0)
	codexTurnStates = &turnStateStore{
		entries: make(map[string]turnStateEntry),
		now:     func() time.Time { return current },
	}
	t.Cleanup(func() { codexTurnStates = savedStore })

	base := TurnStateInput{
		UserID:     1,
		KeyID:      2,
		ProviderID: 3,
		Credential: "sk-test",
		AccountHeaders: map[string]string{
			"chatgpt-account-id": "acct-test",
		},
		Target: "http://upstream.example.com/v1/responses",
		Thread: "thread-a",
		Turn:   "turn-a",
	}
	invalidInputs := []struct {
		name string
		edit func(*TurnStateInput)
	}{
		{"missing-user", func(in *TurnStateInput) { in.UserID = 0 }},
		{"missing-key", func(in *TurnStateInput) { in.KeyID = 0 }},
		{"missing-provider", func(in *TurnStateInput) { in.ProviderID = 0 }},
		{"missing-thread", func(in *TurnStateInput) { in.Thread = "" }},
		{"missing-turn", func(in *TurnStateInput) { in.Turn = "" }},
		{"whitespace-thread", func(in *TurnStateInput) { in.Thread = " thread " }},
		{"control-thread", func(in *TurnStateInput) { in.Thread = "thread\x01" }},
		{"long-thread", func(in *TurnStateInput) { in.Thread = strings.Repeat("a", maxTurnIdentifierBytes+1) }},
		{"missing-target", func(in *TurnStateInput) { in.Target = "" }},
		{"missing-account", func(in *TurnStateInput) { in.Credential = ""; in.AccountHeaders = nil }},
	}
	for _, testCase := range invalidInputs {
		t.Run(testCase.name, func(t *testing.T) {
			input := base
			testCase.edit(&input)
			if binding := NewTurnStateBinding(input); binding != nil {
				t.Fatalf("非法输入不应构造隔离键: %+v", input)
			}
		})
	}
	if binding := NewTurnStateBinding(base); binding == nil {
		t.Fatal("有效输入应构造隔离键")
	}

	binding := codexTurnStateTestBinding("turn-validation")
	invalidStates := []struct {
		name    string
		status  int
		headers http.Header
	}{
		{"missing", http.StatusOK, http.Header{}},
		{"non-success", http.StatusUnauthorized, http.Header{CodexTurnStateHeader: []string{"valid-state"}}},
		{"space", http.StatusOK, http.Header{CodexTurnStateHeader: []string{"bad state"}}},
		{"control", http.StatusOK, http.Header{CodexTurnStateHeader: []string{"bad\nstate"}}},
		{"too-long", http.StatusOK, http.Header{CodexTurnStateHeader: []string{strings.Repeat("a", maxCodexTurnStateBytes+1)}}},
		{"multiple", http.StatusOK, http.Header{CodexTurnStateHeader: []string{"a", "b"}}},
		{"non-ascii", http.StatusOK, http.Header{CodexTurnStateHeader: []string{"state-\u00e9"}}},
	}
	before := TurnStateStats()
	for _, testCase := range invalidStates {
		t.Run(testCase.name, func(t *testing.T) {
			RecordTurnState(binding, &http.Response{StatusCode: testCase.status, Header: testCase.headers})
			if value, ok := LookupTurnState(binding); ok {
				t.Fatalf("非法/缺失状态不应被记录，得到 %q", value)
			}
		})
	}
	validResponse := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{CodexTurnStateHeader: []string{"state_VALID-123.45=+"}},
	}
	RecordTurnState(binding, validResponse)
	value, ok := LookupTurnState(binding)
	if !ok || value != "state_VALID-123.45=+" {
		t.Fatalf("合法状态读取不符: value=%q ok=%v", value, ok)
	}
	after := TurnStateStats()
	if after.Stored <= before.Stored || after.Used <= before.Used || after.Invalid <= before.Invalid {
		t.Fatalf("诊断计数应记录存储/使用/非法次数: before=%+v after=%+v", before, after)
	}
	if diagnosticText := fmt.Sprintf("%+v", after); strings.Contains(diagnosticText, "state_VALID") ||
		strings.Contains(diagnosticText, "turn-validation") {
		t.Fatalf("诊断不得包含状态或标识原值: %s", diagnosticText)
	}

	wsBinding := codexTurnStateTestBinding("turn-ws")
	RecordTurnState(wsBinding, &http.Response{
		StatusCode: http.StatusSwitchingProtocols,
		Header:     http.Header{CodexTurnStateHeader: []string{"ws-state"}},
	})
	if got, ok := LookupTurnState(wsBinding); !ok || got != "ws-state" {
		t.Fatalf("WS 握手成功响应状态应被记录: value=%q ok=%v", got, ok)
	}

	ttlBinding := codexTurnStateTestBinding("turn-ttl")
	RecordTurnState(ttlBinding, &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{CodexTurnStateHeader: []string{"ttl-state"}},
	})
	current = current.Add(turnStateTTL - time.Second)
	if _, ok := LookupTurnState(ttlBinding); !ok {
		t.Fatal("TTL 内状态应可读取并续期")
	}
	current = current.Add(turnStateTTL - time.Second)
	if _, ok := LookupTurnState(ttlBinding); !ok {
		t.Fatal("续期后仍应在 TTL 内")
	}
	current = current.Add(turnStateTTL + time.Second)
	if value, ok := LookupTurnState(ttlBinding); ok {
		t.Fatalf("超过 TTL 的状态应过期，得到 %q", value)
	}

	for i := 0; i < turnStateMaxEntries+64; i++ {
		bound := codexTurnStateTestBinding(fmt.Sprintf("turn-bound-%d", i))
		RecordTurnState(bound, &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{CodexTurnStateHeader: []string{fmt.Sprintf("state-%d", i)}},
		})
	}
	if len(codexTurnStates.entries) > turnStateMaxEntries {
		t.Fatalf("内存条目应保持有界: got=%d max=%d", len(codexTurnStates.entries), turnStateMaxEntries)
	}
	if entries := TurnStateStats().Entries; entries > turnStateMaxEntries {
		t.Fatalf("诊断条目数应保持有界: got=%d max=%d", entries, turnStateMaxEntries)
	}
}
