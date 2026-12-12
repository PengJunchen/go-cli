package core

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/tools"
)

type fixturePendingChild struct {
	done <-chan struct{}
	err  error
}

func (e fixturePendingChild) Error() string                  { return e.err.Error() }
func (e fixturePendingChild) Unwrap() error                  { return e.err }
func (e fixturePendingChild) ExecutionDone() <-chan struct{} { return e.done }
func (fixturePendingChild) OutcomeUnknown() bool             { return true }

func TestManagedParallelPendingChildCancelsWaitingSibling(t *testing.T) {
	ordinary := errors.New("an earlier sibling failed")
	cause := errors.New("child cleanup has not joined")
	resource := make(chan struct{})
	waiting := make(chan struct{})
	admitted := make(chan struct{}, 1)
	ordinaryStarted := make(chan struct{})
	// Keep the exclusive workspace turn pinned until the concrete resource joins.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	ctx = WithRunCommit(ctx, &consumerTestSink{}, RunCommitBinding{SessionID: "parallel-parent", WorkspaceID: "workspace"})
	dispatcher := NewDefaultSubagentDispatcher(NewManagedSubAgentFactory(
		func(child context.Context, config SubAgentConfig, _ string, _ <-chan string, _ func(AgentEvent)) (AgentMessage, error) {
			switch config.Name {
			case "ordinary":
				close(ordinaryStarted)
				return AgentMessage{}, ordinary
			case "pending":
				release, err := config.AcquireWorkspaceTurn(child, nil, "")
				if err != nil {
					return AgentMessage{}, err
				}
				close(admitted)
				go func() { <-resource; release() }()
				<-waiting
				<-ordinaryStarted
				return AgentMessage{}, fixturePendingChild{done: resource, err: cause}
			default:
				<-admitted
				close(waiting)
				release, err := config.AcquireWorkspaceTurn(child, nil, "")
				if release != nil {
					release()
				}
				return AgentMessage{}, err
			}
		},
	))
	defer close(resource)

	results, err := dispatcher.ParallelDispatch(ctx, []SubagentTask{{ID: "ordinary"}, {ID: "pending"}, {ID: "waiting"}})
	require.NoError(t, ctx.Err(), "pending sibling cleanup must wake the waiting child before the caller's deadline")
	require.ErrorIs(t, results[2].Error, context.Canceled)
	require.ErrorIs(t, err, cause)
	require.ErrorIs(t, err, ordinary)
	var pending tools.PendingExecutionError
	require.ErrorAs(t, err, &pending)
	require.True(t, pending.OutcomeUnknown())
	require.Equal(t, (<-chan struct{})(resource), pending.ExecutionDone())
}

func TestManagedParallelJoinsEveryPendingChild(t *testing.T) {
	first, second := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	started := make(chan struct{}, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	dispatcher := NewDefaultSubagentDispatcher(NewManagedSubAgentFactory(
		func(_ context.Context, config SubAgentConfig, _ string, _ <-chan string, _ func(AgentEvent)) (AgentMessage, error) {
			started <- struct{}{}
			<-release
			done := first
			if config.Name == "second" {
				done = second
			}
			return AgentMessage{}, fixturePendingChild{done: done, err: errors.New(config.Name)}
		},
	))
	definition, err := NewManagedSubagentTool(dispatcher)
	require.NoError(t, err)
	registry := tools.NewMiddlewareToolRegistry(tools.NewDefaultToolRegistry())
	require.NoError(t, registry.SetPreparedToolStages(tools.PreparedToolStages{}))
	require.NoError(t, registry.SetPreparedToolPolicy(func(_ context.Context, req tools.PreparedPolicyRequest) (tools.PreparedPolicyDecision, error) {
		return tools.PreparedPolicyDecision{Allowed: true, Generations: req.Generations}, nil
	}))
	require.NoError(t, registry.RegisterTrustedInlineControl(ctx, definition))
	invocation, err := registry.PrepareToolCall(ctx, tools.ToolCall{
		ID: "parent", Name: "dispatch_subagent",
		Args: map[string]any{"tasks": []any{
			map[string]any{"id": "first", "prompt": "first task"},
			map[string]any{"id": "second", "prompt": "second task"},
		}},
	})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := invocation.Dispatch(ctx)
		done <- err
	}()
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("children did not start")
		}
	}
	close(release)
	select {
	case err = <-done:
	case <-ctx.Done():
		t.Fatal("dispatcher did not return the pending children")
	}
	var pending tools.PendingExecutionError
	require.ErrorAs(t, err, &pending)
	require.ErrorContains(t, err, "second")
	require.True(t, invocation.DispatchCommitted())
	close(first)
	select {
	case <-pending.ExecutionDone():
		t.Fatal("one child cannot close the group's completion")
	default:
	}
	select {
	case <-invocation.CompletionSignal().Done():
		t.Fatal("a prepared action cannot finish before every pending child")
	default:
	}
	close(second)
	select {
	case <-pending.ExecutionDone():
	case <-ctx.Done():
		t.Fatal("all child completions should settle the group")
	}
	select {
	case <-invocation.CompletionSignal().Done():
	case <-ctx.Done():
		t.Fatal("the prepared action did not observe its pending resources join")
	}
	require.Empty(t, invocation.CompletionSignal().Proof(), "joining cannot turn an unknown action into a proof")
}

func TestManagedParallelPreservesUnknownOutcomeAfterOrdinaryError(t *testing.T) {
	ordinary := errors.New("first child failed")
	unknown := managedUnknownOutcome{}
	dispatcher := NewDefaultSubagentDispatcher(NewManagedSubAgentFactory(
		func(_ context.Context, cfg SubAgentConfig, _ string, _ <-chan string, _ func(AgentEvent)) (AgentMessage, error) {
			if cfg.Name == "ordinary" {
				return AgentMessage{}, ordinary
			}
			return AgentMessage{}, unknown
		},
	))
	_, err := dispatcher.ParallelDispatch(t.Context(), []SubagentTask{{ID: "ordinary"}, {ID: "unknown"}})
	require.True(t, hasUnknownToolOutcome(err))
	require.ErrorIs(t, err, unknown)
	require.ErrorIs(t, err, ordinary)
}

func TestManagedPendingChildRetainsDispatcherSlotUntilJoin(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		name := "single"
		if parallel {
			name = "parallel"
		}
		t.Run(name, func(t *testing.T) {
			done := make(chan struct{})
			var runs atomic.Int32
			cause := errors.New("owns resources")
			dispatcher := NewDefaultSubagentDispatcher(NewManagedSubAgentFactory(
				func(context.Context, SubAgentConfig, string, <-chan string, func(AgentEvent)) (AgentMessage, error) {
					if runs.Add(1) == 1 {
						return AgentMessage{}, fixturePendingChild{done: done, err: cause}
					}
					return AgentMessage{}, nil
				},
			))
			dispatcher.sem = make(chan struct{}, 1)
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			var err error
			if parallel {
				_, err = dispatcher.ParallelDispatch(ctx, []SubagentTask{{ID: "one"}, {ID: "two"}})
			} else {
				_, err = dispatcher.Dispatch(ctx, SubagentTask{ID: "one"})
			}
			require.ErrorIs(t, err, cause)
			require.NoError(t, ctx.Err())
			require.EqualValues(t, 1, runs.Load())
			require.Len(t, dispatcher.sem, 1, "pending cleanup still consumes the dispatcher's slot")
			require.Empty(t, dispatcher.ListRunning(), "the child callbacks have returned")
			close(done)
			require.Eventually(t, func() bool { return len(dispatcher.sem) == 0 }, time.Second, time.Millisecond)
			_, err = dispatcher.Dispatch(ctx, SubagentTask{ID: "after-join"})
			require.NoError(t, err)
			require.EqualValues(t, 2, runs.Load())
		})
	}
}
