package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/core"
	"github.com/pengjunchen/go-cli/internal/session"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestManagedChildModelTimeoutPreservesCompletedWork(t *testing.T) {
	for _, scenario := range []string{"local-deadline", "caller-canceled"} {
		t.Run(scenario, func(t *testing.T) {
			configureDurableCLISessionTest(t)
			workspace := t.TempDir()
			t.Chdir(workspace)
			store := filepath.Join(t.TempDir(), "sessions")
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()

			const (
				delegationID            = "parent-delegate"
				writeID                 = "child-write-once"
				unsealedID              = "unsealed-child-write"
				unsealedFile            = "unsealed.txt"
				unsealedContentSentinel = "fixture unsealed content"
			)
			delegation := durableApprovalToolResponse(t, delegationID, "dispatch_subagent", map[string]any{
				"prompt": "Write the child marker and continue.",
				"role":   "implementer",
			})
			write := durableApprovalToolResponse(t, writeID, "write", map[string]any{
				"path": "marker.txt", "content": "child marker",
			})
			var requests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				request, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					return
				}
				switch requests.Add(1) {
				case 1:
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, delegation)
				case 2:
					if !strings.Contains(string(request), "Write the child marker and continue.") {
						t.Error("the second request did not come from the child run")
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, write)
				case 3:
					if !strings.Contains(string(request), writeID) {
						t.Error("the child provider did not receive its completed write")
					}
					writeAssemblyStreamHeaders(w)
					writeAssemblyChunk(w, map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"index": 0, "id": unsealedID, "type": "function",
							"function": map[string]any{"name": "write", "arguments": `{"path":"` + unsealedFile + `","content":"` + unsealedContentSentinel + `"}`},
						}},
					}, nil)
					writeAssemblyChunk(w, map[string]any{}, "tool_calls")
					// Hold HTTP 200 without [DONE]. The candidate must not dispatch.
					if scenario == "caller-canceled" {
						cancel()
					}
					<-r.Context().Done()
				case 4:
					if scenario == "caller-canceled" {
						t.Error("the canceled caller dispatched another provider request")
					}
					body := string(request)
					for _, value := range []string{delegationID, "child model request timed out", "physical_session_id"} {
						if !strings.Contains(body, value) {
							t.Errorf("parent did not receive %q in its error receipt", value)
						}
					}
					if strings.Contains(body, unsealedContentSentinel) || strings.Contains(body, unsealedID) {
						t.Error("the unsealed child response leaked into the parent provider request")
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"parent continued"},"finish_reason":"stop"}]}`)
				default:
					t.Error("the provider request or a child action was replayed")
					http.Error(w, "unexpected fixture request", http.StatusBadRequest)
				}
			}))
			defer provider.Close()

			cfg := durablePromptConfig(t, provider.URL, store)
			cfg.Sandbox.AllowedPaths = []string{workspace}
			cfg.Production.ModelTimeout.Total = "2s"
			cfg.Production.ModelTimeout.StreamIdle = "250ms"
			var out bytes.Buffer
			runErr := newPromptCmd(&out).Run(ctx, cfg, []string{"-approve=auto", "Delegate a write."})
			marker, err := os.ReadFile(filepath.Join(workspace, "marker.txt"))
			require.NoError(t, err)
			require.Equal(t, "child marker", string(marker))
			_, err = os.Lstat(filepath.Join(workspace, unsealedFile))
			require.ErrorIs(t, err, os.ErrNotExist)
			if scenario == "caller-canceled" {
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.Error(t, runErr)
				require.EqualValues(t, 3, requests.Load())
				require.NotContains(t, out.String(), "child model request timed out")
				return
			}

			require.NoError(t, ctx.Err())
			require.NoError(t, runErr)
			require.EqualValues(t, 4, requests.Load(), "the child request and write must not be retried")
			require.Contains(t, out.String(), "parent continued")
			parentID := physicalSessionIDFromOutput(t, out.String())
			files, err := filepath.Glob(filepath.Join(store, "sessions", "*.jsonl"))
			require.NoError(t, err)
			require.Len(t, files, 2)
			var childID string
			for _, file := range files {
				id := strings.TrimSuffix(filepath.Base(file), ".jsonl")
				if id != parentID {
					childID = id
				}
			}
			require.NotEmpty(t, childID)
			childReceipt := assertManagedChildTimeoutJournal(ctx, t, store, childID, writeID, unsealedID, core.RunOutcomeError, tools.CompletionQueuedJobJoined)
			require.Equal(t, core.ReceiptOutcomeSuccess, childReceipt.ReceiptOutcome)
			parentReceipt := assertManagedChildTimeoutJournal(ctx, t, store, parentID, delegationID, unsealedID, core.RunOutcomeSuccess, tools.CompletionInlinePipelineJoined)
			require.Equal(t, core.ReceiptOutcomeError, parentReceipt.ReceiptOutcome)
			require.Contains(t, parentReceipt.Content, "child model request timed out")
			require.Contains(t, parentReceipt.Content, "physical_session_id): "+childID)
		})
	}
}

func assertManagedChildTimeoutJournal(ctx context.Context, t *testing.T, store, id, callID, unsealedID string, wantOutcome core.RunOutcome, wantProof tools.PreparedCompletionProof) session.SessionEntry {
	t.Helper()
	reopened, err := newDurableCLISession(ctx, store, "inspect", id, "")
	require.NoError(t, err, "the managed assembly released the exact session")
	defer func() { require.NoError(t, reopened.requestClose(ctx)) }()
	snapshot, err := reopened.snapshotSelected()
	require.NoError(t, err)
	pending, err := session.InspectPendingActions(snapshot)
	require.NoError(t, err)
	require.Empty(t, pending)

	var receipt, execution, resolution session.SessionEntry
	var terminalOutcomes []core.RunOutcome
	for _, row := range snapshot.DurableEntries {
		require.NotEqual(t, unsealedID, row.ToolCallID)
		if row.CheckpointKind == session.CheckpointRunTerminal {
			terminalOutcomes = append(terminalOutcomes, row.RunOutcome)
		}
		if row.ToolCallID != callID {
			continue
		}
		if row.ReceiptOutcome != "" {
			require.Empty(t, receipt.ID, "the action must produce exactly one receipt")
			receipt = row
		}
		if row.CompletionProof == wantProof {
			require.Empty(t, execution.ID, "the action must dispatch only once")
			execution = row
		}
	}
	require.Equal(t, []core.RunOutcome{wantOutcome}, terminalOutcomes)
	require.NotEmpty(t, receipt.ID)
	require.NotEmpty(t, execution.ID)
	for _, row := range snapshot.DurableEntries {
		if row.ActionID == execution.ActionID && row.ExecutionResolution != nil {
			require.Empty(t, resolution.ID)
			resolution = row
		}
	}
	require.NotNil(t, resolution.ExecutionResolution)
	require.Equal(t, core.ResolutionLocalResourcesStopped, resolution.ExecutionResolution.Evidence)
	require.Equal(t, execution.ID, resolution.ExecutionResolution.EvidenceRef)
	return receipt
}

func TestManagedChildModelTimeoutRequiresExactSettledPublication(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*core.RunStatus, *core.DurablePublication)
	}{
		{name: "unknown outcome", change: func(s *core.RunStatus, _ *core.DurablePublication) { s.Outcome = core.RunOutcomeUnknown }},
		{name: "canceled outcome", change: func(s *core.RunStatus, _ *core.DurablePublication) { s.Outcome = core.RunOutcomeCancelled }},
		{name: "active resources", change: func(s *core.RunStatus, _ *core.DurablePublication) { s.ExecutionState = core.RunExecutionDeliveredLive }},
		{name: "pending worker", change: func(s *core.RunStatus, _ *core.DurablePublication) { s.PendingWorkers = 1 }},
		{name: "different owner run", change: func(s *core.RunStatus, _ *core.DurablePublication) { s.RunID = "other" }},
		{name: "different published run", change: func(_ *core.RunStatus, p *core.DurablePublication) { p.RunID = "other" }},
		{name: "different physical session", change: func(_ *core.RunStatus, p *core.DurablePublication) { p.SessionID = "other" }},
		{name: "missing generation", change: func(_ *core.RunStatus, p *core.DurablePublication) { p.OwnerGeneration = "" }},
		{name: "pending publication", change: func(_ *core.RunStatus, p *core.DurablePublication) { p.State = core.DurablePublicationPending }},
		{name: "failed publication", change: func(_ *core.RunStatus, p *core.DurablePublication) { p.State = core.DurablePublicationFailed }},
		{name: "unbound run", change: func(_ *core.RunStatus, p *core.DurablePublication) { p.State = core.DurablePublicationUnbound }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status := core.RunStatus{RunID: "run", Outcome: core.RunOutcomeError, ExecutionState: core.RunExecutionQuiescent}
			publication := core.DurablePublication{State: core.DurablePublicationSynced, RunID: "run", SessionID: "session", OwnerGeneration: "owner"}
			require.True(t, managedChildTimeoutPublicationMatches(status, publication, "run", "session"))
			tc.change(&status, &publication)
			require.False(t, managedChildTimeoutPublicationMatches(status, publication, "run", "session"))
		})
	}
}

func TestManagedChildModelTimeoutRequiresJoinedAssemblyAndActiveCaller(t *testing.T) {
	closeFailure := errors.New("fixture close failed")
	for _, tc := range []struct {
		name              string
		closeErr          error
		cancelDuringClose bool
	}{
		{name: "known", closeErr: nil},
		{name: "close error", closeErr: closeFailure},
		{name: "late caller cancellation", cancelDuringClose: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			factory := core.NewManagedSubAgentFactory(func(ctx context.Context, _ core.SubAgentConfig, _ string, _ <-chan string, _ func(core.AgentEvent)) (core.AgentMessage, error) {
				candidate := settledManagedChildModelTimeout{ctx: ctx, cause: context.DeadlineExceeded}
				err := finishManagedChild(candidate, func() error {
					if tc.cancelDuringClose {
						cancel()
					}
					return tc.closeErr
				}, func() {})
				return core.AgentMessage{}, err
			})
			child, err := factory.Create(parent, "child", core.SubAgentConfig{})
			require.NoError(t, err)
			events, err := child.Run(parent, "fixture")
			require.NoError(t, err)
			for range events {
			}
			_, err = child.Wait(t.Context())
			if tc.closeErr == nil && !tc.cancelDuringClose {
				require.ErrorIs(t, err, errManagedChildModelTimeout)
				require.NotErrorIs(t, err, context.DeadlineExceeded)
			} else {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				require.NotErrorIs(t, err, errManagedChildModelTimeout)
				if tc.closeErr != nil {
					require.ErrorIs(t, err, tc.closeErr)
				}
			}
		})
	}
}
