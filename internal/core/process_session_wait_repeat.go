package core

import (
	"context"
	"sync/atomic"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

const maxProcessSessionQuietWaitRepeats = 2

type processSessionQuietWaitRepeatKey struct{}

// WithProcessSessionQuietWaitRepeat configures bounded repeated-response
// recovery for proven waits in a durable invocation.
func WithProcessSessionQuietWaitRepeat(ctx context.Context, enabled bool) context.Context {
	return context.WithValue(ctx, processSessionQuietWaitRepeatKey{}, enabled)
}

type processSessionWaitScope struct {
	inputGeneration int
	catalogVersion  int
	generation      RunGenerationMetadata
}

func quietWaitScope(ctx context.Context, inputGeneration, catalogVersion int) processSessionWaitScope {
	generation, _ := RunGenerationMetadataFromContext(ctx)
	return processSessionWaitScope{inputGeneration: inputGeneration, catalogVersion: catalogVersion, generation: generation}
}

type completedProcessSessionQuietWait struct {
	response llm.Message
	proof    *tools.PreparedProcessSessionQuietWait
	runID    string
	binding  RunCommitBinding
	scope    processSessionWaitScope
}

func captureCompletedProcessSessionQuietWait(ctx context.Context, consumer *runCommitConsumer, response *llm.Message, receipt AgentMessage, ordinal uint64, scope processSessionWaitScope) *completedProcessSessionQuietWait {
	if allowed, _ := ctx.Value(processSessionQuietWaitRepeatKey{}).(bool); !allowed || consumer == nil || ctx.Err() != nil ||
		response == nil || response.FinishReason != "tool_calls" || response.Content != "" || len(response.ToolCalls) != 1 || len(consumer.completedTools) != 1 {
		return nil
	}
	call := response.ToolCalls[0]
	action := consumer.completedTools[call.ID]
	binding := consumer.binding
	if action.quietWait == nil || action.actionID == "" || call.ID == "" || action.callID != call.ID || action.ordinal != ordinal ||
		action.runID == "" || action.runID != consumer.runID || action.runID != RunIDFromContext(ctx) ||
		action.ownerGeneration == "" || action.ownerGeneration != binding.OwnerGeneration ||
		receipt.Role != string(llm.RoleTool) || receipt.ToolCallID != call.ID || receipt.ReceiptOutcome != ReceiptOutcomeSuccess ||
		!action.quietWait.MatchesCall(toToolsCall(call)) {
		return nil
	}
	return &completedProcessSessionQuietWait{
		response: cloneLLMMessage(*response), proof: action.quietWait,
		runID: action.runID, binding: binding, scope: scope,
	}
}

func (previous *completedProcessSessionQuietWait) permit(ctx context.Context, registry tools.ToolRegistry, scope processSessionWaitScope, used *atomic.Int32) context.Context {
	catalog, versioned := registry.(interface{ Version() int })
	allowed, _ := ctx.Value(processSessionQuietWaitRepeatKey{}).(bool)
	if !allowed || previous == nil || previous.proof == nil || previous.scope != scope || !versioned ||
		ctx.Err() != nil || catalog.Version() != scope.catalogVersion || used.Load() >= maxProcessSessionQuietWaitRepeats {
		return ctx
	}
	return llm.WithRepeatedResponsePermit(ctx, previous.response, func(candidateCtx context.Context) bool {
		if candidateCtx.Err() != nil || CheckRunGeneration(candidateCtx) != nil || RunIDFromContext(candidateCtx) != previous.runID ||
			catalog.Version() != scope.catalogVersion || quietWaitScope(candidateCtx, scope.inputGeneration, scope.catalogVersion) != scope ||
			!previous.proof.MatchesOwner(previous.runID, previous.binding.WorkspaceID, previous.binding.OwnerGeneration) {
			return false
		}
		count := used.Load()
		return count < maxProcessSessionQuietWaitRepeats && used.CompareAndSwap(count, count+1)
	})
}
