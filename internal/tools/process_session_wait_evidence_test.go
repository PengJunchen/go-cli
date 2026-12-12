//go:build darwin || linux

package tools

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPreparedProcessSessionQuietWaitRequiresExactResultAndOwner(t *testing.T) {
	ctx := t.Context()
	manager := newTestProcessSessionManager(ctx, t, 1024)
	scope, err := manager.resolveScope(ctx)
	require.NoError(t, err)
	ownerGeneration := "test-generation"
	startCtx := WithProcessSessionAction(ctx, ProcessSessionActionRef{
		SessionID: "durable-session", WorkspaceID: scope.WorkspaceID, RunID: scope.RunID,
		ActionID: "start-action", OwnerGeneration: ownerGeneration,
	}, nil)
	started, err := manager.Start(startCtx, "exec sleep 60")
	require.NoError(t, err)

	tool := NewProcessSessionTool(manager)
	base := NewDefaultToolRegistry().(*DefaultToolRegistry) //nolint:errcheck
	require.NoError(t, base.registerTrustedLocalProcess(ctx, tool))
	registry := NewMiddlewareToolRegistry(base)
	configurePreparedRegistry(t, registry, allowPreparedCall, PreparedToolStages{})
	call := ToolCall{ID: "read-call", Name: ProcessSessionToolName, Args: map[string]any{
		"operation": "read", "session_id": started.SessionID, "offset": 0, "wait_ms": 1000,
	}}
	prepared, err := registry.PrepareToolCall(ctx, call)
	require.NoError(t, err)
	result, err := prepared.Dispatch(ctx)
	require.NoError(t, err)
	evidence := PreparedProcessSessionQuietWaitFor(prepared, result)
	require.NotNil(t, evidence)
	require.True(t, evidence.MatchesCall(call))
	call.Args["offset"] = 1
	require.False(t, evidence.MatchesCall(call))
	call.Args["offset"] = 0
	require.True(t, evidence.MatchesOwner(scope.RunID, scope.WorkspaceID, ownerGeneration))
	require.False(t, evidence.MatchesOwner("other-run", scope.WorkspaceID, ownerGeneration))
	require.False(t, evidence.MatchesOwner(scope.RunID, "other-workspace", ownerGeneration))
	require.False(t, evidence.MatchesOwner(scope.RunID, scope.WorkspaceID, "other-generation"))

	forge := &ToolResult{ToolCallID: result.ToolCallID, Output: result.Output, Metadata: result.Metadata, ProcessSessionLease: result.ProcessSessionLease}
	require.Nil(t, PreparedProcessSessionQuietWaitFor(prepared, forge))
	withoutLease := *result
	withoutLease.ProcessSessionLease = nil
	require.Nil(t, PreparedProcessSessionQuietWaitFor(prepared, &withoutLease), "the durable action must receive the attested lease")
	_, err = manager.Stop(ctx, started.SessionID)
	require.NoError(t, err)
	require.True(t, evidence.MatchesOwner(scope.RunID, scope.WorkspaceID, ownerGeneration), "the healthy joined session can supply its final bytes")
	other, err := registry.PrepareToolCall(ctx, call)
	require.NoError(t, err)
	otherResult, err := other.Dispatch(ctx)
	require.NoError(t, err)
	require.Nil(t, PreparedProcessSessionQuietWaitFor(other, result), "same wire arguments and call ID cannot transfer evidence")
	require.Nil(t, PreparedProcessSessionQuietWaitFor(other, otherResult), "the completed session returns without a timed wait")
}
