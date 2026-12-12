package tools

import "context"

type preparedProcessSessionReadInvocationKey struct{}
type preparedProcessSessionReadExecutingKey struct{}

// PreparedProcessSessionQuietWait proves that an exact prepared local read
// waited at the output tail for at least one second and timed out without data.
type PreparedProcessSessionQuietWait struct {
	invocation *preparedInvocation
	lease      ProcessSessionLeaseSnapshot
}

// MatchesCall checks the exact prepared argument digest and call identity.
func (e *PreparedProcessSessionQuietWait) MatchesCall(call ToolCall) bool {
	return e != nil && e.invocation != nil && matchesFrozenCall(call, e.invocation.call)
}

// MatchesOwner requires the original owner and a healthy manager-owned lease.
// A healthy join also qualifies so a final read can retrieve output after exit.
func (e *PreparedProcessSessionQuietWait) MatchesOwner(runID, workspaceID, ownerGeneration string) bool {
	if e == nil || e.lease.RunID != runID || e.lease.WorkspaceID != workspaceID || e.lease.OwnerGeneration != ownerGeneration {
		return false
	}
	tool := preparedLocalProcessSessionRead(e.invocation)
	if tool == nil {
		return false
	}
	live, closing, err := tool.localManager().leaseLifecycle(e.lease)
	return err == nil && (live || closing)
}

// PreparedProcessSessionQuietWaitFor recognizes only the result of the exact
// dispatched and synchronously joined builtin read, without using metadata.
func PreparedProcessSessionQuietWaitFor(invocation PreparedInvocation, result *ToolResult) *PreparedProcessSessionQuietWait {
	p, ok := invocation.(*preparedInvocation)
	if !ok || preparedLocalProcessSessionRead(p) == nil || result == nil || result.IsError || !p.DispatchCommitted() ||
		p.CompletionSignal().Proof() != CompletionInlinePipelineJoined || result.ToolCallID != p.call.id {
		return nil
	}
	evidence := result.processSessionQuietWait
	if evidence == nil || evidence.invocation != p || evidence.lease.Identity == nil || result.ProcessSessionLease == nil {
		return nil
	}
	// The durable action receives the same lease attested by the executor.
	lease := *result.ProcessSessionLease
	if lease.Identity == nil || *lease.Identity != *evidence.lease.Identity {
		return nil
	}
	lease.Identity = evidence.lease.Identity
	if lease != evidence.lease {
		return nil
	}
	return evidence
}

func preparedLocalProcessSessionRead(p *preparedInvocation) *ProcessSessionTool {
	if p == nil || p.identity.RegistrationSource() != RegistrationSourceBuiltin ||
		p.identity.ToolName() != ProcessSessionToolName || p.completionProof != CompletionInlinePipelineJoined {
		return nil
	}
	operation, _ := p.call.args["operation"].(string)
	tool, ok := p.definition.(*ProcessSessionTool)
	if operation != ProcessSessionOperationRead || !ok || tool.localManager() == nil {
		return nil
	}
	return tool
}

func withPreparedProcessSessionReadInvocation(ctx context.Context, p *preparedInvocation) context.Context {
	if preparedLocalProcessSessionRead(p) == nil || !p.DispatchCommitted() {
		return ctx
	}
	return context.WithValue(ctx, preparedProcessSessionReadInvocationKey{}, p)
}

func withPreparedProcessSessionReadExecution(ctx context.Context, definition ToolDefinition) context.Context {
	tool, ok := definition.(*ProcessSessionTool)
	if !ok || tool == nil {
		return ctx
	}
	p, _ := ctx.Value(preparedProcessSessionReadInvocationKey{}).(*preparedInvocation)
	if preparedLocalProcessSessionRead(p) != tool || !p.DispatchCommitted() {
		return ctx
	}
	return context.WithValue(ctx, preparedProcessSessionReadExecutingKey{}, p)
}

func (t *ProcessSessionTool) bindQuietWait(ctx context.Context, callID string, lease ProcessSessionLeaseSnapshot) *PreparedProcessSessionQuietWait {
	p, _ := ctx.Value(preparedProcessSessionReadExecutingKey{}).(*preparedInvocation)
	if preparedLocalProcessSessionRead(p) != t || p.call.id != callID || ctx.Err() != nil ||
		!p.DispatchCommitted() || lease.Identity == nil {
		return nil
	}
	return &PreparedProcessSessionQuietWait{invocation: p, lease: CloneProcessSessionLeaseSnapshot(lease)}
}
