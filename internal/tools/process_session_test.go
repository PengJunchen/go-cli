package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/verify"
)

func newTestProcessSessionManager(ownerCtx context.Context, t *testing.T, maxOutput int) *LocalProcessSessionManager {
	t.Helper()
	manager, err := NewLocalProcessSessionManager(ownerCtx, ProcessSessionManagerConfig{
		OwnerID:     "owner-test",
		WorkspaceID: "workspace-test",
		Workdir:     t.TempDir(),
		Sandbox:     AllowAllSandbox{},
		MaxOutput:   maxOutput,
		ScopeResolver: func(context.Context) (ProcessSessionScope, error) {
			return ProcessSessionScope{OwnerID: "owner-test", WorkspaceID: "workspace-test", RunID: "agent-run-test"}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close(context.Background())) })
	return manager
}

func TestProcessSessionLocalPromptGuidelinesRequireSupportedPlatform(t *testing.T) {
	ctx := t.Context()
	tool := NewProcessSessionTool(newTestProcessSessionManager(ctx, t, 4096))
	registry := NewDefaultToolRegistry()
	require.NoError(t, registry.Register(ctx, tool))
	definition, err := registry.Get(ctx, ProcessSessionToolName)
	require.NoError(t, err)
	guideliner, ok := definition.(PromptGuideliner)
	require.True(t, ok)
	if ownedCommandPlatformSupported() {
		require.Contains(t, strings.Join(guideliner.PromptGuidelines(), "\n"), "process_session start for cold builds")
		return
	}

	_, err = tool.Execute(ctx, ToolCall{Name: ProcessSessionToolName, Args: map[string]any{
		"operation": ProcessSessionOperationStart, "command": "true",
	}})
	require.ErrorIs(t, err, ErrProcessSessionsUnsupported)
	require.Empty(t, guideliner.PromptGuidelines())
}

func TestProcessSessionToolStartReadStatusStopOwnsProcessAfterToolContextReturns(t *testing.T) {
	defer verify.AssertNoGoroutineLeak(t)()
	ownerCtx, cancelOwner := context.WithCancel(context.Background())
	defer cancelOwner()
	manager := newTestProcessSessionManager(ownerCtx, t, 4096)
	tool := NewProcessSessionTool(manager)

	callCtx, cancelCall := context.WithCancel(context.Background())
	started, err := tool.Execute(callCtx, ToolCall{Name: "process_session", Args: map[string]any{
		"operation": "start", "command": "printf 'ready\\n'; exec sleep 60",
	}})
	require.NoError(t, err)
	cancelCall()
	sessionID, ok := started.Metadata["session_id"].(string)
	require.True(t, ok)
	require.NotEmpty(t, sessionID)
	assert.NotContains(t, sessionID, "/")

	var output *ToolResult
	require.Eventually(t, func() bool {
		var readErr error
		output, readErr = tool.Execute(context.Background(), ToolCall{Name: "process_session", Args: map[string]any{
			"operation": "read", "session_id": sessionID, "offset": 0, "max_bytes": 128,
		}})
		return readErr == nil && strings.Contains(output.Output, "ready")
	}, time.Second, 5*time.Millisecond)
	assert.Equal(t, ProcessSessionRunning, started.Metadata["status"])
	assert.EqualValues(t, 0, output.Metadata["offset"])
	assert.EqualValues(t, 6, output.Metadata["next_offset"])

	status, err := tool.Execute(context.Background(), ToolCall{Name: "process_session", Args: map[string]any{
		"operation": "status", "session_id": sessionID,
	}})
	require.NoError(t, err)
	assert.Equal(t, ProcessSessionRunning, status.Metadata["status"])

	stopped, err := tool.Execute(context.Background(), ToolCall{Name: "process_session", Args: map[string]any{
		"operation": "stop", "session_id": sessionID,
	}})
	require.NoError(t, err)
	assert.Equal(t, ProcessSessionStopped, stopped.Metadata["status"])
	finalStatus, err := tool.Execute(context.Background(), ToolCall{Name: "process_session", Args: map[string]any{
		"operation": "status", "session_id": sessionID,
	}})
	require.NoError(t, err)
	assert.Equal(t, ProcessSessionStopped, finalStatus.Metadata["status"])
}

func TestProcessSessionReadWaitReturnsRetainedOutputAtRequestedOffset(t *testing.T) {
	manager := newTestProcessSessionManager(t.Context(), t, 4)
	tool := NewProcessSessionTool(manager)
	started, err := manager.Start(t.Context(), "exec sleep 60")
	require.NoError(t, err)
	session, err := manager.lookup(t.Context(), started.SessionID)
	require.NoError(t, err)
	session.output.append([]byte("ab"))
	call := ToolCall{Args: map[string]any{
		"operation": "read", "session_id": started.SessionID, "offset": 2, "max_bytes": 3,
	}}
	initial, err := tool.Execute(t.Context(), call)
	require.NoError(t, err)
	require.EqualValues(t, 2, initial.Metadata["next_offset"])
	call.Args["wait_ms"] = 5000
	appendOutput := time.AfterFunc(50*time.Millisecond, func() { session.output.append([]byte("12345")) })
	defer appendOutput.Stop()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result, err := tool.Execute(ctx, call)
	require.NoError(t, err)
	require.EqualValues(t, 3, result.Metadata["offset"])
	require.EqualValues(t, 6, result.Metadata["next_offset"])
	require.Equal(t, true, result.Metadata["truncated"])
	require.Contains(t, result.Output, `"output":"234"`)

	call.Args["offset"] = 6
	result, err = tool.Execute(ctx, call)
	require.NoError(t, err, "retained bytes must be returned immediately even with wait_ms")
	require.Contains(t, result.Output, `"output":"5"`)
}

func TestProcessSessionReadWaitCancellationAndStop(t *testing.T) {
	manager := newTestProcessSessionManager(t.Context(), t, 1024)
	tool := NewProcessSessionTool(manager)
	started, err := manager.Start(t.Context(), "exec sleep 60")
	require.NoError(t, err)
	call := ToolCall{Args: map[string]any{
		"operation": "read", "session_id": started.SessionID, "wait_ms": 5000,
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	result, err := tool.Execute(ctx, call)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, result)
	snapshot, err := manager.Status(t.Context(), started.SessionID)
	require.NoError(t, err)
	require.Equal(t, ProcessSessionRunning, snapshot.Status)

	call.Args["wait_ms"] = 30
	start := time.Now()
	result, err = tool.Execute(t.Context(), call)
	require.NoError(t, err)
	require.GreaterOrEqual(t, time.Since(start), 30*time.Millisecond)
	require.EqualValues(t, 0, result.Metadata["next_offset"])
	require.Equal(t, ProcessSessionRunning, result.Metadata["status"])
	require.NotContains(t, result.Metadata, "exit_code")
	require.NotContains(t, result.Output, `"exit_code"`)

	stopResult := make(chan error, 1)
	stop := time.AfterFunc(50*time.Millisecond, func() {
		_, stopErr := manager.Stop(t.Context(), started.SessionID)
		stopResult <- stopErr
	})
	defer stop.Stop()
	call.Args["wait_ms"] = 5000
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelWait()
	result, err = tool.Execute(waitCtx, call)
	require.NoError(t, err)
	require.NoError(t, <-stopResult)
	require.Equal(t, ProcessSessionStopped, result.Metadata["status"])
	_, err = tool.Execute(waitCtx, call)
	require.NoError(t, err, "an already stopped session must return without waiting")
}

func TestProcessSessionReadWaitIncludesTailAtNaturalExit(t *testing.T) {
	manager := newTestProcessSessionManager(t.Context(), t, 1024)
	tool := NewProcessSessionTool(manager)
	started, err := manager.Start(t.Context(), "printf 'first '; sleep 0.05; printf final; exit 7")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var output strings.Builder
	var offset int64
	for {
		result, err := tool.Execute(ctx, ToolCall{Args: map[string]any{
			"operation": "read", "session_id": started.SessionID, "offset": offset, "wait_ms": 1000,
		}})
		require.NoError(t, err)
		var read struct {
			Output     string               `json:"output"`
			Status     ProcessSessionStatus `json:"status"`
			NextOffset int64                `json:"next_offset"`
			TotalBytes int64                `json:"total_bytes"`
			ExitCode   *int                 `json:"exit_code"`
		}
		require.NoError(t, json.Unmarshal([]byte(result.Output), &read))
		output.WriteString(read.Output)
		offset = read.NextOffset
		if read.Status == ProcessSessionExited {
			require.Equal(t, offset, read.TotalBytes)
			require.Equal(t, "first final", output.String())
			require.NotNil(t, read.ExitCode)
			require.Equal(t, 7, *read.ExitCode)
			require.Equal(t, 7, result.Metadata["exit_code"])
			require.Equal(t, ProcessSessionLeaseActive, result.ProcessSessionLease.Phase)
			status, err := tool.Execute(ctx, ToolCall{Args: map[string]any{
				"operation": "status", "session_id": started.SessionID,
			}})
			require.NoError(t, err)
			require.Equal(t, 7, status.Metadata["exit_code"])
			require.Contains(t, status.Output, `"exit_code":7`)
			break
		}
		require.Nil(t, read.ExitCode)
	}
}

func TestProcessSessionOmitsExitCodeWhenCleanupIsUnconfirmed(t *testing.T) {
	manager := newTestProcessSessionManager(t.Context(), t, 1024)
	scope, err := manager.resolveScope(t.Context())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	session := &managedProcessSession{
		id: "unconfirmed-cleanup", manager: manager, originRunID: scope.RunID,
		ctx: ctx, cancel: cancel,
		output: newProcessSessionBuffer(1024), done: make(chan struct{}),
	}
	session.output.append([]byte("partial output"))
	exit := 0
	session.finish(managedLocalResult{readersJoined: true, cleanupErr: errProcessCleanupUnconfirmed}, &exit)
	manager.sessions[session.id] = session
	defer delete(manager.sessions, session.id)

	tool := NewProcessSessionTool(manager)
	result, err := tool.Execute(t.Context(), ToolCall{Args: map[string]any{
		"operation": "read", "session_id": session.id, "wait_ms": 1000,
	}})
	require.NoError(t, err)
	require.Contains(t, result.Output, `"output":"partial output"`)
	require.Equal(t, ProcessSessionExited, result.Metadata["status"])
	require.NotContains(t, result.Metadata, "exit_code")
	require.NotContains(t, result.Output, `"exit_code"`)
	require.Equal(t, ProcessSessionLeaseActive, result.ProcessSessionLease.Phase)
	require.False(t, result.ProcessSessionLease.GroupAbsent)
	status, err := tool.Execute(t.Context(), ToolCall{Args: map[string]any{
		"operation": "status", "session_id": session.id,
	}})
	require.NoError(t, err)
	require.Equal(t, ProcessSessionExited, status.Metadata["status"])
	require.NotContains(t, status.Metadata, "exit_code", "status must use the same cleanup proof as read")
	require.NotContains(t, status.Output, `"exit_code"`)
	require.False(t, status.ProcessSessionLease.GroupAbsent)

	stopped, err := manager.Stop(t.Context(), session.id)
	require.ErrorIs(t, err, ErrProcessSessionCompletionUnknown)
	require.Nil(t, stopped.ExitCode)
}

func TestProcessSessionReadWaitValidatesArguments(t *testing.T) {
	manager := newTestProcessSessionManager(t.Context(), t, 1024)
	type foreignRunKey struct{}
	resolveScope := manager.config.ScopeResolver
	manager.config.ScopeResolver = func(ctx context.Context) (ProcessSessionScope, error) {
		scope, err := resolveScope(ctx)
		if ctx.Value(foreignRunKey{}) != nil {
			scope.RunID = "other-run"
		}
		return scope, err
	}
	tool := NewProcessSessionTool(manager)
	started, err := manager.Start(t.Context(), "exec sleep 60")
	require.NoError(t, err)
	args := map[string]any{"operation": "read", "session_id": started.SessionID}
	for _, wait := range []any{-1, 20001, 1.5, "100", nil} {
		args["wait_ms"] = wait
		_, err := tool.Execute(t.Context(), ToolCall{Args: args})
		require.ErrorIs(t, err, ErrProcessSessionOperation, "invalid wait %v", wait)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	args["wait_ms"] = 0
	_, err = tool.Execute(ctx, ToolCall{Args: args})
	require.NoError(t, err)
	args["offset"], args["wait_ms"] = 1, 20000
	_, err = tool.Execute(ctx, ToolCall{Args: args})
	require.ErrorContains(t, err, "offset exceeds total bytes")
	delete(args, "offset")
	for _, operation := range []string{"status", "stop"} {
		args["operation"] = operation
		_, err := tool.Execute(ctx, ToolCall{Args: args})
		require.ErrorIs(t, err, ErrProcessSessionOperation)
	}
	_, err = tool.Execute(ctx, ToolCall{Args: map[string]any{
		"operation": "start", "command": "true", "wait_ms": 0,
	}})
	require.ErrorIs(t, err, ErrProcessSessionOperation)

	type wrappedManager struct{ ProcessSessionOperations }
	otherTool := NewProcessSessionTool(wrappedManager{manager})
	require.NotContains(t, otherTool.Parameters().(map[string]any)["properties"], "wait_ms")
	args["operation"] = "read"
	foreignRun := context.WithValue(ctx, foreignRunKey{}, true)
	_, err = tool.Execute(foreignRun, ToolCall{Args: args})
	require.ErrorIs(t, err, ErrProcessSessionScopeDenied)
	_, err = otherTool.Execute(ctx, ToolCall{Args: args})
	require.ErrorIs(t, err, ErrProcessSessionOperation)
}

func TestProcessSessionAdmissionAllowsHealthyJoinUntilAckAndRevokesOnFailure(t *testing.T) {
	for _, test := range []struct {
		name        string
		observerErr error
	}{
		{name: "healthy closure acknowledgement"},
		{name: "closure persistence failure revokes admission", observerErr: errors.New("closure persistence failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			ownerCtx, cancelOwner := context.WithCancel(context.Background())
			defer cancelOwner()
			closureEntered := make(chan ProcessSessionLeaseSnapshot, 1)
			closureRelease := make(chan struct{})
			observerReturned := make(chan error, 1)
			action := ProcessSessionActionRef{
				SessionID: "physical-session", WorkspaceID: "workspace-test", RunID: "agent-run-test",
				ActionBatchID: "batch-start", ActionID: "action-start", OwnerGeneration: "owner-generation",
				AssistantTranscriptOrdinal: 0, ToolCallID: "call-start",
				SchemaDigest: [32]byte{1}, ArgumentDigest: [32]byte{2},
			}
			manager, err := NewLocalProcessSessionManager(ownerCtx, ProcessSessionManagerConfig{
				OwnerID: "owner-test", WorkspaceID: "workspace-test", Workdir: t.TempDir(), Sandbox: AllowAllSandbox{},
				ScopeResolver: func(context.Context) (ProcessSessionScope, error) {
					return ProcessSessionScope{OwnerID: "owner-test", WorkspaceID: "workspace-test", RunID: "agent-run-test"}, nil
				},
			})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, manager.Close(context.Background())) })
			observer := func(_ context.Context, lease ProcessSessionLeaseSnapshot) error {
				if lease.Phase != ProcessSessionLeaseStopped {
					return nil
				}
				closureEntered <- lease
				<-closureRelease
				observerReturned <- test.observerErr
				return test.observerErr
			}
			startCtx := WithProcessSessionAction(context.Background(), action, observer)
			started, err := manager.Start(startCtx, "exec sleep 30")
			require.NoError(t, err)
			invocation := ProcessSessionInvocation{manager: manager, operation: "start"}
			var published ProcessSessionLeaseSnapshot
			require.NoError(t, invocation.WithStartLeasePublication(started.SessionID, func(snapshot ProcessSessionLeaseSnapshot) error {
				published = snapshot
				return nil
			}))
			require.Equal(t, ProcessSessionLeaseActive, published.Phase)
			capability, ok := manager.ManagerAdmissionCapability(action.RunID, action.OwnerGeneration)
			require.True(t, ok)

			stopDone := make(chan error, 1)
			go func() {
				_, stopErr := manager.Stop(context.Background(), started.SessionID)
				stopDone <- stopErr
			}()
			var stopped ProcessSessionLeaseSnapshot
			select {
			case stopped = <-closureEntered:
			case <-time.After(5 * time.Second):
				t.Fatal("process-session closure observer did not start")
			}
			assert.Equal(t, ProcessSessionLeaseStopped, stopped.Phase)
			assert.False(t, capability.AllowsLease(published), "physical-liveness checks must reject a joined process")
			assert.True(t, capability.AllowsLeaseForAdmission(published), "the exact durable Active lease remains admitted while healthy closure persistence is owned")
			select {
			case <-manager.SessionClosed(started.SessionID):
				t.Fatal("session closure was acknowledged before its durable observer returned")
			default:
			}

			close(closureRelease)
			select {
			case observerErr := <-observerReturned:
				if test.observerErr == nil {
					require.NoError(t, observerErr)
				} else {
					require.ErrorIs(t, observerErr, test.observerErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("process-session closure observer did not return")
			}
			select {
			case stopErr := <-stopDone:
				require.NoError(t, stopErr)
			case <-time.After(5 * time.Second):
				t.Fatal("process-session stop did not finish")
			}
			if test.observerErr == nil {
				select {
				case <-manager.SessionClosed(started.SessionID):
				case <-time.After(5 * time.Second):
					t.Fatal("durable closure acknowledgement did not arrive")
				}
				assert.False(t, capability.AllowsLeaseForAdmission(published), "the acknowledgement revokes the former Active lease")
			} else {
				assert.Eventually(t, func() bool { return !capability.AllowsLeaseForAdmission(published) }, 5*time.Second, time.Millisecond,
					"a failed closure observer must revoke admission")
				select {
				case <-manager.SessionClosed(started.SessionID):
					t.Fatal("failed closure persistence must not acknowledge the lease")
				default:
				}
			}
		})
	}
}

func TestProcessSessionOutputIsBoundedAndCursorReportsDroppedPrefix(t *testing.T) {
	manager := newTestProcessSessionManager(context.Background(), t, 8)
	tool := NewProcessSessionTool(manager)

	started, err := tool.Execute(context.Background(), ToolCall{Name: "process_session", Args: map[string]any{
		"operation": "start", "command": "printf '0123456789'; exit 0",
	}})
	require.NoError(t, err)
	sessionID := started.Metadata["session_id"].(string)

	var output *ToolResult
	require.Eventually(t, func() bool {
		var readErr error
		output, readErr = tool.Execute(context.Background(), ToolCall{Name: "process_session", Args: map[string]any{
			"operation": "read", "session_id": sessionID, "offset": 0, "max_bytes": 8,
		}})
		return readErr == nil && output.Metadata["status"] == ProcessSessionExited
	}, time.Second, 5*time.Millisecond)
	var readResult struct {
		Output string `json:"output"`
	}
	require.NoError(t, json.Unmarshal([]byte(output.Output), &readResult))
	assert.Equal(t, "23456789", readResult.Output)
	assert.True(t, output.Metadata["truncated"].(bool))
	assert.EqualValues(t, 2, output.Metadata["output_start_offset"])
	assert.EqualValues(t, 10, output.Metadata["total_bytes"])
	assert.EqualValues(t, 10, output.Metadata["next_offset"])
}

func TestProcessSessionToolRejectsInvalidAndUnknownOperations(t *testing.T) {
	tool := NewProcessSessionTool(newTestProcessSessionManager(context.Background(), t, 1024))

	_, err := tool.Execute(context.Background(), ToolCall{Name: "process_session", Args: map[string]any{"operation": "detach"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "operation")

	_, err = tool.Execute(context.Background(), ToolCall{Name: "process_session", Args: map[string]any{
		"operation": "status", "session_id": "unknown",
	}})
	require.ErrorIs(t, err, ErrProcessSessionNotFound)

	_, err = tool.Execute(context.Background(), ToolCall{Name: "process_session", Args: map[string]any{
		"operation": "start", "command": "printf no", "session_id": "not-allowed",
	}})
	require.Error(t, err)
}

func TestProcessSessionStartAppliesBashSandboxBeforeStartingAnything(t *testing.T) {
	ownerCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sandbox := processSessionRejectingSandbox{err: errors.New("sandbox denied")}
	manager, err := NewLocalProcessSessionManager(ownerCtx, ProcessSessionManagerConfig{
		OwnerID: "owner", WorkspaceID: "workspace", Workdir: t.TempDir(), Sandbox: sandbox,
		ScopeResolver: func(context.Context) (ProcessSessionScope, error) {
			return ProcessSessionScope{OwnerID: "owner", RunID: "agent-run", WorkspaceID: "workspace"}, nil
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Close(context.Background())) })
	tool := NewProcessSessionTool(manager)

	_, err = tool.Execute(context.Background(), ToolCall{Name: "process_session", Args: map[string]any{
		"operation": "start", "command": "printf forbidden",
	}})
	require.Error(t, err)
	assert.ErrorIs(t, err, sandbox.err)
	assert.Empty(t, manager.sessions)
}

func TestProcessSessionAdmissionRequiresExactManagerOwnedLease(t *testing.T) {
	if !ownedCommandPlatformSupported() {
		t.Skip("local process-group ownership is unsupported")
	}
	ownerCtx, cancelOwner := context.WithCancel(context.Background())
	defer cancelOwner()
	manager := newTestProcessSessionManager(ownerCtx, t, 1024)
	ref := ProcessSessionActionRef{
		SessionID: "durable-session", WorkspaceID: "workspace-test", RunID: "agent-run-test",
		ActionBatchID: "batch", ActionID: "action", OwnerGeneration: "generation",
		AssistantTranscriptOrdinal: 1, ToolCallID: "call", SchemaDigest: [32]byte{1}, ArgumentDigest: [32]byte{2},
	}
	tool := NewProcessSessionTool(manager)
	started, err := tool.Execute(WithProcessSessionAction(context.Background(), ref, nil), ToolCall{
		Name: "process_session", Args: map[string]any{"operation": "start", "command": "exec sleep 30"},
	})
	require.NoError(t, err)
	require.NotNil(t, started.ProcessSessionLease)
	capability, ok := manager.ManagerAdmissionCapability(ref.RunID, ref.OwnerGeneration)
	require.True(t, ok)

	valid := CloneProcessSessionLeaseSnapshot(*started.ProcessSessionLease)
	assert.True(t, capability.AllowsLease(valid))

	for name, mutate := range map[string]func(*ProcessSessionLeaseSnapshot){
		"other owner":            func(lease *ProcessSessionLeaseSnapshot) { lease.OwnerID = "forged-owner" },
		"other session":          func(lease *ProcessSessionLeaseSnapshot) { lease.SessionID = "forged-session" },
		"other action":           func(lease *ProcessSessionLeaseSnapshot) { lease.Action.ActionID = "forged-action" },
		"other arguments":        func(lease *ProcessSessionLeaseSnapshot) { lease.Action.ArgumentDigest[0] ^= 1 },
		"other process identity": func(lease *ProcessSessionLeaseSnapshot) { lease.Identity.LeaderPID++ },
		"inactive phase":         func(lease *ProcessSessionLeaseSnapshot) { lease.Phase = ProcessSessionLeaseStopped },
	} {
		t.Run(name, func(t *testing.T) {
			forged := CloneProcessSessionLeaseSnapshot(valid)
			mutate(&forged)
			assert.False(t, capability.AllowsLease(forged))
		})
	}
}

func TestProcessSessionCompletedHistoryIsBoundedAndDoesNotConsumeActiveCapacity(t *testing.T) {
	if !ownedCommandPlatformSupported() {
		t.Skip("local process-group ownership is unsupported")
	}
	manager := newTestProcessSessionManager(context.Background(), t, 1024)
	const runs = processSessionHistoryCount + 8
	ids := make([]string, 0, runs)
	for index := 0; index < runs; index++ {
		started, err := manager.Start(context.Background(), "exit 0")
		require.NoError(t, err, "completed sessions must not consume active process capacity")
		ids = append(ids, started.SessionID)
		require.Eventually(t, func() bool {
			status, statusErr := manager.Status(context.Background(), started.SessionID)
			return statusErr == nil && status.Status == ProcessSessionExited
		}, time.Second, 5*time.Millisecond)
	}
	manager.mu.Lock()
	retained := len(manager.sessions)
	active := manager.activeSessionCountLocked()
	manager.mu.Unlock()
	assert.LessOrEqual(t, retained, processSessionHistoryCount)
	assert.Zero(t, active)
	_, err := manager.Status(context.Background(), ids[0])
	assert.ErrorIs(t, err, ErrProcessSessionNotFound, "old completed output is explicitly unavailable after bounded eviction")
	for _, id := range ids[len(ids)-processSessionHistoryCount:] {
		_, err := manager.Status(context.Background(), id)
		assert.NoError(t, err, "recent completion history remains readable")
	}
}

type processSessionRejectingSandbox struct{ err error }

func (s processSessionRejectingSandbox) Validate(context.Context, string, string) error { return s.err }
