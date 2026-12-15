package dataplane

import (
	"context"
	"strings"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/egress"
	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pctx"
	"github.com/fanxcv/claude-code-hub-go/go/internal/pubstatus"
	"github.com/fanxcv/claude-code-hub-go/go/internal/session"
)

// sessionActivityWriteTimeout 是流提交时刷新活动阶段的写入上限。
// 它只发生在窄接点（不是逐 token），且有界：Redis 抖动不拖住首字节交付。
const sessionActivityWriteTimeout = 100 * time.Millisecond

// sessionActivityState 是一次请求的活动轨迹；只在请求 goroutine 内读写。
type sessionActivityState struct {
	activity  session.SessionActivity
	stream    *forward.Stream
	startedAt time.Time
}

func newSessionActivityState(facts TelemetryFacts, now time.Time) *sessionActivityState {
	if facts.SessionID == "" {
		return nil
	}
	started := facts.StartedAt
	if started.IsZero() {
		started = now
	}
	activity := session.SessionActivity{
		Stage:              session.SessionActivityStageRouting,
		CallKind:           facts.CallKind,
		StartedAt:          started.UnixMilli(),
		UpdatedAt:          now.UnixMilli(),
		RequestBytes:       facts.RequestBytes,
		Model:              facts.Model,
		ClientTransport:    facts.ClientTransport,
		ThreadID:           facts.ClientMetadata.ThreadID,
		ParentThreadID:     facts.ClientMetadata.ParentThreadID,
		ForkedFromThreadID: facts.ClientMetadata.ForkedFromThreadID,
		TurnID:             facts.ClientMetadata.TurnID,
	}
	if activity.CallKind == "" {
		activity.CallKind = session.SessionActivityCallNormal
	}
	return &sessionActivityState{activity: activity, startedAt: started}
}

func (s *sessionActivityState) snapshot() session.SessionActivity {
	if s == nil {
		return session.SessionActivity{}
	}
	return s.activity
}

func (s *sessionActivityState) setProvider(providerID int64, providerName string) {
	if s == nil || providerID <= 0 {
		return
	}
	s.activity.ProviderID = providerID
	s.activity.ProviderName = providerName
	s.activity.Stage = session.SessionActivityStageWaitingUpstream
	s.activity.UpdatedAt = time.Now().UnixMilli()
}

func (s *sessionActivityState) recordResult(result *forward.StreamResult, now time.Time) bool {
	if s == nil || result == nil {
		return false
	}
	if result.Provider.ID > 0 {
		s.activity.ProviderID = result.Provider.ID
		s.activity.ProviderName = result.Provider.Name
	}
	s.applyAttempts(result.Attempts, result.Provider.ID)
	if result.Stream != nil {
		s.stream = result.Stream
		s.applyObservation(result.Stream.Observation())
		s.activity.Stage = session.SessionActivityStageStreaming
		s.activity.UpdatedAt = now.UnixMilli()
		return true
	}
	if len(result.Body) > 0 && s.activity.ResponseBytes == 0 {
		s.activity.ResponseBytes = int64(len(result.Body))
	}
	if !result.EndedAt.IsZero() && !s.startedAt.IsZero() {
		if duration := result.EndedAt.Sub(s.startedAt); duration > 0 {
			s.activity.DurationMS = duration.Milliseconds()
		}
	}
	s.activity.UpdatedAt = now.UnixMilli()
	return false
}

func (s *sessionActivityState) applyAttempts(attempts []forward.AttemptOutcome, winnerID int64) {
	if len(attempts) == 0 {
		return
	}
	s.activity.Attempts = len(attempts)
	if len(attempts) > 1 {
		s.activity.Retries = len(attempts) - 1
	}
	chosen := len(attempts) - 1
	if winnerID > 0 {
		for index := len(attempts) - 1; index >= 0; index-- {
			if attempts[index].ProviderID == winnerID {
				chosen = index
				break
			}
		}
	}
	attempt := attempts[chosen]
	if winnerID == 0 && attempt.ProviderID > 0 {
		s.activity.ProviderID = attempt.ProviderID
		s.activity.ProviderName = attempt.ProviderName
	}
	if ws := attempt.WS; ws != nil {
		s.applyWSFacts(ws)
	}
}

func (s *sessionActivityState) applyWSFacts(ws *forward.AttemptWSFacts) {
	if ws.ClientTransport != "" {
		s.activity.ClientTransport = ws.ClientTransport
	}
	if ws.Attempted {
		value := true
		s.activity.UpstreamWSAttempted = &value
	}
	if ws.Connected {
		value := true
		s.activity.UpstreamWSConnected = &value
	}
	if ws.Reused {
		value := true
		s.activity.UpstreamWSReused = &value
	}
	if ws.ConnectMS != nil {
		value := *ws.ConnectMS
		s.activity.UpstreamWSConnectMS = &value
	}
	if ws.DowngradedToHTTP {
		value := true
		s.activity.DowngradedToHTTP = &value
	}
	if ws.DowngradeReason != "" {
		s.activity.DowngradeReason = ws.DowngradeReason
	}
}

func (s *sessionActivityState) applyObservation(observation forward.Observation) {
	if observation.TTFT > 0 {
		s.activity.TTFTMS = observation.TTFT.Milliseconds()
	}
	if observation.FirstByte > 0 {
		s.activity.FirstByteMS = observation.FirstByte.Milliseconds()
	}
	if observation.Bytes > 0 {
		s.activity.ResponseBytes = observation.Bytes
	}
	if observation.UsageSeen && observation.Usage.OutputTokens != nil && *observation.Usage.OutputTokens > 0 {
		s.activity.OutputTokens = int64(*observation.Usage.OutputTokens)
	}
}

func (s *sessionActivityState) finalize(state *RequestState, status string, now time.Time) {
	if s == nil {
		return
	}
	if status == "" {
		code := 0
		if state != nil {
			code = state.responseStatus
			if code == 0 {
				code = state.failureStatus
			}
		}
		if code >= 200 && code < 300 {
			status = session.SessionActivityStageCompleted
		} else {
			status = session.SessionActivityStageError
		}
	}
	s.activity.Stage = status
	s.activity.UpdatedAt = now.UnixMilli()

	if s.stream != nil {
		s.applyObservation(s.stream.Observation())
	}
	if !s.startedAt.IsZero() {
		ended := now
		if state != nil && state.PC != nil {
			if settlement, ok := state.PC.Settlement(); ok && !settlement.At.IsZero() {
				ended = settlement.At
			}
		}
		if duration := ended.Sub(s.startedAt); duration > 0 {
			s.activity.DurationMS = duration.Milliseconds()
		}
	}
	s.applyTokensPerSecond()
}

func (s *sessionActivityState) applyTokensPerSecond() {
	if s.activity.OutputTokens <= 0 || s.activity.DurationMS <= 0 || s.activity.FirstByteMS <= 0 {
		return
	}
	tokens := s.activity.OutputTokens
	duration := float64(s.activity.DurationMS)
	firstByte := float64(s.activity.FirstByteMS)
	if rate := pubstatus.ComputeTokensPerSecond(&tokens, &duration, &firstByte); rate != nil {
		value := *rate
		s.activity.TokensPerSecond = &value
	}
}

// observeSessionActivityResult 在转发结果交付点刷新活动事实；流提交时立即落一次 Redis。
func (h *Handler) observeSessionActivityResult(
	ctx context.Context, state *RequestState, result *forward.StreamResult,
) {
	if h == nil || h.options.Telemetry == nil || state == nil || state.telemetry.activity == nil || result == nil {
		return
	}
	if !state.telemetry.activity.recordResult(result, nowOr(h.options.Now)) {
		return
	}
	recorder, ok := h.options.Telemetry.(SessionActivityRecorder)
	if !ok {
		return
	}
	recorder.RecordSessionActivity(ctx, state.telemetry, state.telemetry.activity.snapshot())
}

// clientTransportOf 给出客户端实际传输层；数据面入口默认是 HTTP，WS 隧道由标记判定。
func clientTransportOf(pc *pctx.Context) string {
	if forward.IsWebSocketClientRequest(pc) {
		return "websocket"
	}
	return "http"
}

// activityCallKind 区分压缩调用与普通调用（路径或 Responses 压缩触发帧）。
func activityCallKind(path string, body map[string]any) string {
	if strings.ToLower(egress.NormalizePath(path)) == "/v1/responses/compact" {
		return session.SessionActivityCallCompaction
	}
	if body != nil {
		if items, ok := body["input"].([]any); ok {
			for _, item := range items {
				entry, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if kind, ok := entry["type"].(string); ok && kind == "compaction_trigger" {
					return session.SessionActivityCallCompaction
				}
			}
		}
	}
	return session.SessionActivityCallNormal
}
