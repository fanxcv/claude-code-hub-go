package adminapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/fanxcv/claude-code-hub-go/go/internal/logx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/session"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

type activityListStub struct {
	identities []string
	activities map[string]session.SessionActivity
	err        error
}

func (s *activityListStub) ObservedActiveSessions(context.Context) ([]string, error) {
	return s.identities, nil
}

func (s *activityListStub) ObservedConcurrentCounts(context.Context, []string) (map[string]int, error) {
	return map[string]int{}, nil
}

func (s *activityListStub) AllSessionIDs(context.Context) ([]string, error) { return nil, nil }

func (s *activityListStub) ObservedSessionActivities(
	_ context.Context, identities []string,
) (map[string]session.SessionActivity, error) {
	if s.err != nil {
		return nil, s.err
	}
	out := map[string]session.SessionActivity{}
	for _, identity := range identities {
		if activity, ok := s.activities[identity]; ok {
			out[identity] = activity
		}
	}
	return out, nil
}

type activityLegacyReader struct{}

func (activityLegacyReader) ObservedActiveSessions(context.Context) ([]string, error) {
	return []string{"sess-legacy"}, nil
}
func (activityLegacyReader) ObservedConcurrentCounts(context.Context, []string) (map[string]int, error) {
	return map[string]int{}, nil
}
func (activityLegacyReader) AllSessionIDs(context.Context) ([]string, error) { return nil, nil }

func TestSessionActivityListAttachesActivityToExistingRows(t *testing.T) {
	digests := session.DigestClientMetadata(map[string]any{
		"thread_id":        "thread-child",
		"parent_thread_id": "thread-parent",
		"turn_id":          "turn-1",
	}, 11, 22)
	activity := session.SessionActivity{
		Stage:           session.SessionActivityStageStreaming,
		CallKind:        session.SessionActivityCallCompaction,
		ProviderID:      7,
		ProviderName:    "假供应商",
		Attempts:        2,
		Retries:         1,
		ThreadID:        digests.ThreadID,
		ParentThreadID:  digests.ParentThreadID,
		TurnID:          digests.TurnID,
		ClientTransport: "websocket",
	}
	reader := &activityListStub{
		identities: []string{"sess-a", "sess-b", "sess-c"},
		activities: map[string]session.SessionActivity{
			"sess-a": activity,
			"sess-c": {Stage: session.SessionActivityStageCompleted, CallKind: session.SessionActivityCallNormal},
		},
	}
	api := &sessionAPI{observations: reader, logger: logx.New(nil)}
	summaries := []store.AdminSessionSummary{
		{SessionID: "sess-a", SessionIdentityKind: "session_id", UserID: 11, KeyID: 22},
		{SessionID: "sess-b", SessionIdentityKind: "session_id", UserID: 11, KeyID: 22},
		{SessionID: "sess-c", SessionIdentityKind: "session_id", UserID: 11, KeyID: 22},
	}
	rows := make([]activeSessionBody, 0, len(summaries))
	for _, summary := range summaries {
		rows = append(rows, buildActiveSessionBody(summary, 1))
	}
	api.attachSessionActivities(context.Background(), summaries, rows)

	if rows[0].Activity == nil || rows[0].Activity.Stage != session.SessionActivityStageStreaming {
		t.Fatalf("有活动快照的行应带 activity 对象: %+v", rows[0])
	}
	if rows[1].Activity != nil {
		t.Fatalf("无活动快照的行应保持兼容（省略 activity）: %+v", rows[1])
	}
	if rows[2].Activity == nil || rows[2].Activity.ThreadID != "" || rows[2].Activity.ParentThreadID != "" {
		t.Fatalf("无 metadata 的活动应保留 activity 且不伪造关联字段: %+v", rows[2])
	}
	if rows[0].Activity.ParentThreadID != digests.ParentThreadID ||
		rows[0].Activity.ThreadID != digests.ThreadID {
		t.Fatalf("活动应只带安全摘要，收到 %+v", rows[0].Activity)
	}

	encoded, err := json.Marshal(sessionsListBody{Items: rows})
	if err != nil {
		t.Fatalf("序列化列表失败: %v", err)
	}
	raw := string(encoded)
	for _, field := range []string{
		`"sessionId"`, `"concurrentCount"`, `"activity"`, `"stage":"streaming"`,
		`"callKind":"compaction"`, `"parentThreadId":"` + digests.ParentThreadID + `"`,
		`"attempts":2`, `"retries":1`,
	} {
		if !strings.Contains(raw, field) {
			t.Fatalf("API 响应应包含字段 %s: %s", field, raw)
		}
	}
	if strings.Contains(raw, "thread-child") || strings.Contains(raw, "thread-parent") || strings.Contains(raw, "turn-1") {
		t.Fatalf("API 响应不得泄露原始客户端标识: %s", raw)
	}
	// 无数据的时间字段不得写成假 0。
	activityJSON, err := json.Marshal(rows[0].Activity)
	if err != nil {
		t.Fatalf("序列化 activity 失败: %v", err)
	}
	for _, field := range []string{`"durationMs":0`, `"ttftMs":0`, `"firstByteMs":0`, `"tokensPerSecond":0`} {
		if strings.Contains(string(activityJSON), field) {
			t.Fatalf("无数据时不得写出假 0 字段 %s: %s", field, activityJSON)
		}
	}
}

func TestSessionActivityListCompatibilityWhenReaderMissingOrFails(t *testing.T) {
	// 1. 旧读面未实现可选扩展：行照旧，不出现 activity。
	legacyAPI := &sessionAPI{observations: activityLegacyReader{}, logger: logx.New(nil)}
	summaries := []store.AdminSessionSummary{{SessionID: "sess-legacy", SessionIdentityKind: "session_id", UserID: 11}}
	rows := []activeSessionBody{buildActiveSessionBody(summaries[0], 0)}
	legacyAPI.attachSessionActivities(context.Background(), summaries, rows)
	if rows[0].Activity != nil {
		t.Fatalf("旧读面不应产生 activity: %+v", rows[0])
	}

	// 2. 活动读取失败：原字段与行不变，只记 warn。
	failingAPI := &sessionAPI{
		observations: &activityListStub{err: context.DeadlineExceeded},
		logger:       logx.New(nil),
	}
	failingAPI.attachSessionActivities(context.Background(), summaries, rows)
	if rows[0].SessionID != "sess-legacy" || rows[0].Activity != nil {
		t.Fatalf("活动读失败不得破坏原行: %+v", rows[0])
	}

	// 3. summaries 与 rows 数量不一致时不做错位关联。
	mismatchAPI := &sessionAPI{
		observations: &activityListStub{activities: map[string]session.SessionActivity{
			"sess-legacy": {Stage: session.SessionActivityStageCompleted},
		}},
		logger: logx.New(nil),
	}
	mismatchAPI.attachSessionActivities(context.Background(), nil, rows)
	if rows[0].Activity != nil {
		t.Fatalf("缺少对齐的 summaries 时不得附加活动: %+v", rows[0])
	}
}
