package upws

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/transportstats"
	"github.com/fanxcv/claude-code-hub-go/go/internal/transportstats/transportstatstest"
)

// TestDialWSCountsNativeDeltaChoices 用真实的两轮拨号钉住计数落点：
// 首轮无历史只能是 full，同会话第二轮才允许 delta；首帧被拒时另记 miss，随后的全量重发复用同一请求，
// 不额外记一次 full（也不是额外请求）。delta 与 miss 都记在「选择/识别」处，早于写帧与恢复发帧，
// 所以它们不代表已发出、更不代表成功。
func TestDialWSCountsNativeDeltaChoices(t *testing.T) {
	cases := []struct {
		name      string
		respond   func(connID, seq int, frame map[string]any) []string
		wantFull  uint64
		wantDelta uint64
		wantMiss  uint64
	}{
		{
			name: "增量选中",
			respond: func(connID, seq int, _ map[string]any) []string {
				return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
			},
			wantFull:  1,
			wantDelta: 1,
		},
		{
			name: "首帧被拒后回退全量",
			respond: func(connID, seq int, _ map[string]any) []string {
				switch seq {
				case 2:
					return []string{`{"type":"error","error":{"code":"previous_response_not_found","message":"gone"}}`}
				case 3:
					return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), "recovered")
				default:
					return wsNativeDeltaEvents(fmt.Sprintf("resp_%d_%d", connID, seq), fmt.Sprintf("reply-%d", seq))
				}
			},
			wantFull:  1,
			wantDelta: 1,
			wantMiss:  1,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			upstream := newWSNativeDeltaUpstream(t, testCase.respond)
			dialer := newWSReuseTestDialer()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			session := WithSession(ctx)
			headers := http.Header{"Authorization": []string{"Bearer sk-test"}}
			user1 := wsNativeDeltaUser("turn 1")
			firstBody := wsNativeDeltaBody(t, []json.RawMessage{user1}, nil)

			before := transportstats.Snapshot()
			wsNativeDeltaDialRequest(t, dialer, session, Request{
				EndpointURL: upstream.server.URL + "/v1/responses",
				Headers:     headers,
				Body:        firstBody,
				SessionID:   "sess-stats",
				ProviderID:  1,
				EndpointID:  10,
				NativeDelta: true,
			})
			assistant1 := wsNativeDeltaAssistant("resp_1_1", "reply-1")
			user2 := wsNativeDeltaUser("turn 2")
			secondBody := wsNativeDeltaBody(t, []json.RawMessage{user1, assistant1, user2}, nil)
			wsNativeDeltaDialRequest(t, dialer, session, Request{
				EndpointURL: upstream.server.URL + "/v1/responses",
				Headers:     headers,
				Body:        secondBody,
				SessionID:   "sess-stats",
				ProviderID:  1,
				EndpointID:  10,
				NativeDelta: true,
			})
			after := transportstats.Snapshot()

			transportstatstest.AssertDelta(t, before, after, testCase.wantFull, "nativeDelta", "full")
			transportstatstest.AssertDelta(t, before, after, testCase.wantDelta, "nativeDelta", "delta")
			transportstatstest.AssertDelta(t, before, after, testCase.wantMiss, "nativeDelta", "miss")
		})
	}
}
