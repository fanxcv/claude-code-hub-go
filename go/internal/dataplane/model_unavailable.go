package dataplane

import (
	"context"
	"errors"

	"github.com/fanxcv/claude-code-hub-go/go/internal/forward"
	"github.com/fanxcv/claude-code-hub-go/go/internal/gate"
	"github.com/fanxcv/claude-code-hub-go/go/internal/route"
)

// wrapRecordFailure 在原有熔断记账之外，把「上游提交前用结构化错误码明确报
// model_not_found」记成短时提示，供后续同 key、同协议、同模型的选路软让位。
//
// 原有回调只调用一次；提示只认可证的 gate_error + 精确 code，不从自由文案猜测。
func wrapRecordFailure(
	facts SelectionFacts,
	hints *route.ModelUnavailableHints,
	record func(context.Context, *forward.Failure),
) func(context.Context, *forward.Failure) {
	scope := route.ModelUnavailableScope{
		KeyID:  facts.KeyID,
		Format: facts.Format,
		Model:  facts.Model,
	}
	return func(ctx context.Context, failure *forward.Failure) {
		if record != nil {
			record(ctx, failure)
		}
		if isUpstreamModelUnavailable(failure) {
			hints.MarkUnavailable(scope, failure.ProviderID)
		}
	}
}

// isUpstreamModelUnavailable 判定失败是否为可证的上游 model_not_found。
//
// checkpointProvenUpstreamCode 只负责取白名单 code（它本身不查门控类型），故这里必须先
// 确认失败来自提交前的 gate_error；普通 404、server_error、超时与错误文案一律不算。
func isUpstreamModelUnavailable(failure *forward.Failure) bool {
	if failure == nil {
		return false
	}
	var precommit *gate.PrecommitError
	if !errors.As(failure.Err, &precommit) || precommit.Reason != gate.FailGateError {
		return false
	}
	return checkpointProvenUpstreamCode(failure) == checkpointCodeModelNotFound
}
