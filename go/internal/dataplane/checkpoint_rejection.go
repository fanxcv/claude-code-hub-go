package dataplane

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/guard"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
)

const (
	checkpointReasonIssuerTemporarilyUnavailable = "issuer_temporarily_unavailable"

	checkpointTemporaryUnavailableMessage = "请求携带的 compaction checkpoint 的原签发上游暂时不可用；请稍后重试"

	// checkpointRetryAfterFallbackSeconds 是读不到原签发方剩余排除时长时的 Retry-After 兜底；
	// checkpointRetryAfterMaxSeconds 是上限：更长的时间让客户端再转一次，不做无限等待。
	checkpointRetryAfterFallbackSeconds = 5
	checkpointRetryAfterMaxSeconds      = 60

	checkpointRetrySkippedRejected       = "checkpoint_constraint_rejected"
	checkpointRetrySkippedReplayUnsafe   = forward.RetryDecisionUnsafeReplay
	checkpointRetrySkippedNonRecoverable = forward.RetryDecisionNonRetryable

	checkpointFilterReasonUnknown     = "unknown_filter_reason"
	checkpointFilterReasonConflicting = "conflicting_filter_reasons"
)

type checkpointRejectionStage string

const (
	checkpointRejectionStageGuardNoProvider    checkpointRejectionStage = "guard_no_provider"
	checkpointRejectionStageInitialSelection   checkpointRejectionStage = "initial_selection"
	checkpointRejectionStageCandidateFilter    checkpointRejectionStage = "candidate_filter"
	checkpointRejectionStageConstraintConflict checkpointRejectionStage = "constraint_conflict"
	checkpointRejectionStageModelMismatch      checkpointRejectionStage = "model_mismatch"
)

func (h *Handler) rejectCheckpointConstraint(
	writer http.ResponseWriter,
	ctx context.Context,
	state *RequestState,
	constraint checkpointConstraint,
	stage checkpointRejectionStage,
	diagnostic *guard.NoProviderDiagnostic,
) {
	path := ""
	if state != nil && state.PC != nil {
		path = state.PC.Path()
	}
	switch constraint.kind {
	case checkpointConstraintConflict:
		stage = checkpointRejectionStageConstraintConflict
	case checkpointConstraintModelMismatch:
		stage = checkpointRejectionStageModelMismatch
	}
	temporary := false
	originFilterReason := ""
	if constraint.kind == checkpointConstraintOrigin && stage != checkpointRejectionStageCandidateFilter {
		temporary, originFilterReason = checkpointOriginTemporaryFilter(state, constraint.origin.providerID, diagnostic)
	}
	reason := checkpointRejectionReason(constraint, temporary)
	status := http.StatusBadRequest
	message := constraint.message()
	recovery := checkpointRecoveryRestoreIssuer
	if temporary {
		status = http.StatusServiceUnavailable
		message = checkpointTemporaryUnavailableMessage
		recovery = checkpointRecoveryRetryLater
	}
	fields := checkpointLogFields(state, path, reason, 0, constraint.replaySafe, checkpointRetrySkippedRejected)
	fields["status"] = status
	fields["conflict"] = constraint.kind == checkpointConstraintConflict || constraint.kind == checkpointConstraintModelMismatch
	fields["rejectionStage"] = string(stage)
	if originFilterReason != "" {
		fields["originFilterReason"] = originFilterReason
	}
	h.logger.Warn("dataplane.checkpoint_origin_rejected", fields)
	h.settleFailure(ctx, state, status, message)
	response := guard.BuildErrorWithDetails(status, message, "", checkpointRejectionDetails(reason, recovery), "")
	if temporary {
		response = response.WithHeader("Retry-After", h.checkpointRetryAfter(ctx, state, constraint.origin.providerID, originFilterReason))
	}
	h.writeGuardResponse(writer, state, response)
}

// checkpointRetryAfter 返回原签发方暂时排除的剩余秒数；读不到时回退到固定值，上限 60 秒。
//
// 为何要读真实值：熔断开闸窗口以分钟计，固定的 5 秒会让客户端按错的时间重试（必然再撞 503）。
func (h *Handler) checkpointRetryAfter(ctx context.Context, state *RequestState, providerID int64, reason string) string {
	wait := h.checkpointOriginWait(ctx, state, providerID, reason)
	seconds := checkpointRetryAfterFallbackSeconds
	if wait > 0 {
		seconds = int((wait + time.Second - 1) / time.Second)
	}
	if seconds < 1 {
		seconds = 1
	}
	if seconds > checkpointRetryAfterMaxSeconds {
		seconds = checkpointRetryAfterMaxSeconds
	}
	return strconv.Itoa(seconds)
}

// checkpointOriginWait 问接线方原签发方当前的剩余排除时长；未接线或拿不到会话身份时返回 0。
func (h *Handler) checkpointOriginWait(ctx context.Context, state *RequestState, providerID int64, reason string) time.Duration {
	if h == nil || h.options.CheckpointOriginWait == nil || state == nil || state.PC == nil {
		return 0
	}
	auth, ok := state.PC.Auth()
	if !ok || auth.KeyID <= 0 {
		return 0
	}
	return h.options.CheckpointOriginWait(ctx, state.sessionID, auth.KeyID, providerID, reason)
}

func checkpointRejectionReason(constraint checkpointConstraint, temporary bool) string {
	if temporary {
		return checkpointReasonIssuerTemporarilyUnavailable
	}
	switch constraint.kind {
	case checkpointConstraintConflict:
		return checkpointReasonIssuerConflict
	case checkpointConstraintModelMismatch:
		return checkpointReasonModelMismatch
	default:
		return checkpointReasonIssuerUnavailable
	}
}

func checkpointRejectionDetails(reason, recovery string) map[string]any {
	return map[string]any{"checkpoint": map[string]any{
		"reason":   reason,
		"recovery": recovery,
	}}
}

// checkpointOriginTemporaryFilter 只从正面、白名单化的实际选路/过滤事实认定原签发方暂时不可用，
// 并返回命中的确切固定理由。仅当原签发方全部匹配记录都属于健康/熔断/冷却档才成立；
// 任何同 id 的永久/未知记录与临时记录并存时 fail closed，候选缺席或文案匹配一律不算。
func checkpointOriginTemporaryFilter(
	state *RequestState,
	originProviderID int64,
	diagnostic *guard.NoProviderDiagnostic,
) (bool, string) {
	if originProviderID <= 0 {
		return false, checkpointFilterReasonUnknown
	}
	hasTemp := false
	hasNonTemp := false
	tempReason := ""
	permanentReason := ""
	hasUnknown := false
	hasConflict := false
	consider := func(id int64, reason route.Reason) {
		if id != originProviderID {
			return
		}
		if checkpointTemporaryFilterReason(reason) {
			if !hasTemp {
				tempReason = string(reason)
			}
			hasTemp = true
			return
		}
		hasNonTemp = true
		fixed := checkpointPermanentFilterReason(reason)
		if fixed == "" {
			hasUnknown = true
			return
		}
		if permanentReason != "" && permanentReason != fixed {
			hasConflict = true
			return
		}
		permanentReason = fixed
	}
	if diagnostic != nil {
		for _, filtered := range diagnostic.Filtered {
			consider(filtered.ID, route.Reason(filtered.Reason))
		}
	}
	if state != nil && state.PC != nil {
		if raw, ok := state.PC.SelectionChainEntry(); ok {
			var item route.ChainItem
			if json.Unmarshal(raw, &item) == nil && item.DecisionContext != nil {
				for _, filtered := range item.DecisionContext.FilteredProviders {
					consider(filtered.ID, filtered.Reason)
				}
			}
		}
	}
	if hasNonTemp {
		switch {
		case hasConflict || (hasUnknown && permanentReason != ""):
			return false, checkpointFilterReasonConflicting
		case hasUnknown:
			return false, checkpointFilterReasonUnknown
		case permanentReason != "":
			return false, permanentReason
		default:
			return false, checkpointFilterReasonUnknown
		}
	}
	if !hasTemp {
		return false, checkpointFilterReasonUnknown
	}
	return true, tempReason
}

func checkpointPermanentFilterReason(reason route.Reason) string {
	switch reason {
	case route.ReasonDisabled,
		route.ReasonExcluded,
		route.ReasonRateLimited,
		route.ReasonScheduleInactive,
		route.ReasonFormatTypeMismatch,
		route.ReasonProtocolConversionDisabled,
		route.ReasonTypeMismatch,
		route.ReasonModelNotAllowed,
		route.ReasonClientRestriction,
		route.ReasonEndpointUnavailable,
		route.ReasonCheckpointOriginMismatch,
		route.ReasonUpstreamModelUnavailable,
		route.ReasonNoAlternativeFailOpen:
		return string(reason)
	default:
		return ""
	}
}

// checkpointTemporaryFilterReason 是 503 的唯一允许清单，口径与选路侧的恢复探针共用
// route.TemporaryExclusionReason；RateLimited 不在其中：该理由同时覆盖金额配额与并发上限，
// 仅凭 ID/Reason 无法证明只是暂时繁忙，故保持保守的既有 400。
func checkpointTemporaryFilterReason(reason route.Reason) bool {
	return route.TemporaryExclusionReason(reason)
}

func (h *Handler) logCheckpointGateError(
	state *RequestState,
	constraint checkpointConstraint,
	result *forward.StreamResult,
	failure *forward.Failure,
) {
	details := checkpointGateErrorDetails(constraint, result, failure)
	if details == nil {
		return
	}
	facts, _ := details["checkpoint"].(map[string]any)
	classification, _ := facts["reason"].(string)
	attempts := checkpointRealAttempts(result)
	path := ""
	if state != nil && state.PC != nil {
		path = state.PC.Path()
	}
	fields := checkpointLogFields(
		state,
		path,
		classification,
		attempts,
		constraint.replaySafe,
		checkpointGateRetrySkippedReason(constraint, failure),
	)
	if code, ok := facts["upstream_code"].(string); ok && code != "" {
		fields["upstreamCode"] = code
	}
	if recovery, ok := facts["recovery"].(string); ok && recovery != "" {
		fields["recovery"] = recovery
	}
	fields["failureClass"] = checkpointFailureClass(failure)
	h.logger.Warn("dataplane.checkpoint_origin_gate_error", fields)
}

func checkpointFailureClass(failure *forward.Failure) string {
	if failure == nil {
		return checkpointRetrySkippedNonRecoverable
	}
	switch {
	case failure.OverloadPrecommitError:
		return "explicit_overload"
	case failure.TransientUpstreamError:
		return "transient_server_error"
	case failure.AmbiguousPrecommitError:
		return "ambiguous_precommit"
	default:
		return checkpointRetrySkippedNonRecoverable
	}
}

func checkpointGateRetrySkippedReason(
	constraint checkpointConstraint,
	failure *forward.Failure,
) string {
	if failure != nil && failure.RetryDecision != "" {
		return failure.RetryDecision
	}
	if !constraint.replaySafe {
		return checkpointRetrySkippedReplayUnsafe
	}
	return checkpointRetrySkippedNonRecoverable
}

func checkpointLogFields(
	state *RequestState,
	path string,
	classification string,
	attempts int,
	replaySafe bool,
	retrySkippedReason string,
) map[string]any {
	fields := map[string]any{
		"path":               path,
		"classification":     classification,
		"attempts":           attempts,
		"replaySafe":         replaySafe,
		"retrySkippedReason": retrySkippedReason,
	}
	if state == nil {
		return fields
	}
	if state.sessionID != "" {
		fields["sessionId"] = state.sessionID
	}
	if state.PC != nil {
		if auth, ok := state.PC.Auth(); ok {
			fields["userId"] = auth.UserID
			fields["keyId"] = auth.KeyID
		}
	}
	return fields
}
