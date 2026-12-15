package adminapi

import (
	"context"

	"github.com/fanxcv/claude-code-hub-go/go/internal/session"
	"github.com/fanxcv/claude-code-hub-go/go/internal/store"
)

// SessionActivityReader 是会话观测读侧的可选扩展：按身份批量读最新活动轨迹。
// 未实现时列表兼容旧形状（不出现 activity 字段）。
type SessionActivityReader interface {
	ObservedSessionActivities(ctx context.Context, sessionIdentities []string) (map[string]session.SessionActivity, error)
}

// attachSessionActivities 只给已通过所有权过滤的行附加活动，读失败退化为无 activity。
func (api *sessionAPI) attachSessionActivities(
	ctx context.Context, summaries []store.AdminSessionSummary, rows []activeSessionBody,
) {
	if api.observations == nil || len(rows) == 0 || len(summaries) < len(rows) {
		return
	}
	reader, ok := api.observations.(SessionActivityReader)
	if !ok {
		return
	}
	identities := make([]string, len(rows))
	for index := range rows {
		identities[index] = summaries[index].SessionID
	}
	activities, err := reader.ObservedSessionActivities(ctx, identities)
	if err != nil {
		if api.logger != nil {
			api.logger.Warn("sessions_list_activity_failed", map[string]any{"error": err.Error()})
		}
		return
	}
	for index := range rows {
		activity, found := activities[summaries[index].SessionID]
		if !found || activity.Stage == "" {
			continue
		}
		copied := activity
		rows[index].Activity = &copied
	}
}
