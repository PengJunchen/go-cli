package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/session"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestManagedChildCloseHandsOffPendingOwnership(t *testing.T) {
	childGroup := newManagedChildGroup()
	require.True(t, childGroup.acquire())
	parentIdle := childGroup.closeAdmission()
	childDone := make(chan struct{})
	workspaceReleased := make(chan struct{})
	closeCause := errors.New("fixture child cleanup is still owned")
	runCause := errors.New("fixture run also carries pending work")
	runDone := make(chan struct{})
	close(runDone)
	runErr := managedChildClosePending{cause: runCause, done: runDone}
	closeErr := finishManagedChild(runErr, func() error {
		select {
		case <-childDone:
			return nil
		default:
			return &assemblyClosePendingError{cause: closeCause, done: childDone}
		}
	}, func() {
		close(workspaceReleased)
		childGroup.release()
	})
	require.ErrorIs(t, closeErr, ErrAssemblyClosePending)
	require.ErrorIs(t, closeErr, closeCause)
	require.ErrorIs(t, closeErr, runCause)
	var pending tools.PendingExecutionError
	require.ErrorAs(t, closeErr, &pending)
	require.True(t, pending.OutcomeUnknown())
	for _, done := range []<-chan struct{}{parentIdle, workspaceReleased, pending.ExecutionDone()} {
		select {
		case <-done:
			t.Fatal("child cleanup has not joined")
		default:
		}
	}
	close(childDone)
	select {
	case <-pending.ExecutionDone():
	case <-time.After(2 * time.Second):
		t.Fatal("child cleanup completion did not reach the caller")
	}
	for _, done := range []<-chan struct{}{parentIdle, workspaceReleased} {
		select {
		case <-done:
		default:
			t.Fatal("child cleanup completed without releasing ownership")
		}
	}
}

func TestDurableParallelSubagentsCoordinateWorkspaceAccess(t *testing.T) {
	for _, tc := range []struct {
		name        string
		scopedReads bool
		cancel      bool
		quarantine  bool
	}{
		{name: "researchers retain search tools and take turns"},
		{name: "scoped readers overlap", scopedReads: true},
		{name: "scoped readers use existing admission proofs", scopedReads: true, quarantine: true},
		{name: "waiting sibling is canceled", cancel: true},
		{name: "durable unresolved action still blocks a sibling", quarantine: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configureDurableCLISessionTest(t)
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			t.Chdir(root)
			require.NoError(t, os.WriteFile(filepath.Join(root, "fixture.txt"), []byte("parallel-reader-canary\n"), 0o600))

			tasks := []map[string]any{
				{"prompt": "parallel child one", "role": "researcher"},
				{"prompt": "parallel child two", "role": "researcher"},
			}
			firstTool, secondTool := "grep", "find"
			firstArgs := map[string]any{"path": ".", "pattern": "parallel-reader-canary"}
			secondArgs := map[string]any{"path": ".", "pattern": "fixture.txt"}
			if tc.scopedReads {
				tasks[0]["tools"] = []string{"read"}
				tasks[1]["tools"] = []string{"ls"}
				firstTool, secondTool = "read", "ls"
				firstArgs = map[string]any{"path": "fixture.txt"}
				secondArgs = map[string]any{"path": "."}
			}
			parent := sequentialCLIResponse(t, "parallel", "dispatch_subagent", map[string]any{"tasks": tasks})
			first := sequentialCLIResponse(t, "child-one", firstTool, firstArgs)
			second := sequentialCLIResponse(t, "child-two", secondTool, secondArgs)
			childRequests := make(chan string, 16)
			childReceipts := make(chan string, 16)
			parentReceipts := make(chan string, 16)
			release := make(chan struct{})
			const childAnswer = `{"choices":[{"message":{"role":"assistant","content":"child finished"}}]}`
			const parentAnswer = `{"choices":[{"message":{"role":"assistant","content":"parent finished"}}]}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Messages []struct {
						Role       string `json:"role"`
						Content    any    `json:"content"`
						ToolCallID string `json:"tool_call_id"`
					} `json:"messages"`
					Tools []struct {
						Function struct {
							Name string `json:"name"`
						} `json:"function"`
					} `json:"tools"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, "decode request", http.StatusBadRequest)
					return
				}
				response, callID := parent, "parallel"
				for _, message := range request.Messages {
					content, _ := message.Content.(string)
					if message.Role == "user" && strings.Contains(content, "parallel child one") {
						response, callID = first, "child-one"
					}
					if message.Role == "user" && strings.Contains(content, "parallel child two") {
						response, callID = second, "child-two"
					}
				}
				for _, message := range request.Messages {
					if message.Role == "tool" && message.ToolCallID == callID {
						content, _ := message.Content.(string)
						if callID == "parallel" {
							parentReceipts <- content
							response = parentAnswer
						} else {
							childReceipts <- content
							response = childAnswer
						}
						break
					}
				}
				if callID != "parallel" && response != childAnswer {
					var advertised []string
					for _, tool := range request.Tools {
						advertised = append(advertised, tool.Function.Name)
					}
					want := []string{"grep", "find"}
					if tc.scopedReads {
						want = []string{firstTool}
						if callID == "child-two" {
							want = []string{secondTool}
						}
					}
					for _, name := range want {
						if !slices.Contains(advertised, name) {
							t.Errorf("%s has no %s tool schema in %v", callID, name, advertised)
						}
					}
					childRequests <- callID
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, response)
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			cfg := durablePromptConfig(t, server.URL, filepath.Join(t.TempDir(), "store"))
			var out bytes.Buffer
			done := make(chan error, 1)
			runExited := make(chan struct{})
			defer func() {
				cancel()
				select {
				case <-runExited:
				case <-time.After(5 * time.Second):
					t.Error("parallel group still running during test cleanup")
				}
			}()
			go func() {
				defer close(runExited)
				done <- newPromptCmd(&out).Run(ctx, cfg, []string{"-approve=auto", "run parallel children"})
			}()
			awaitChild := func() string {
				t.Helper()
				select {
				case id := <-childRequests:
					return id
				case <-ctx.Done():
					t.Fatal("timed out waiting for a provider request from a child")
					return ""
				}
			}
			started := awaitChild()
			if tc.scopedReads {
				require.NotEqual(t, started, awaitChild(), "both scoped readers should reach the provider before either finishes")
			} else {
				select {
				case sibling := <-childRequests:
					t.Fatalf("sibling %s overlapped the run of %s", sibling, started)
				case <-time.After(300 * time.Millisecond):
				case <-ctx.Done():
					t.Fatal("timed out while holding the first child")
				}
			}
			if tc.cancel {
				cancel()
				select {
				case err := <-done:
					require.ErrorIs(t, err, context.Canceled)
				case <-time.After(5 * time.Second):
					t.Fatal("parallel group did not join after cancellation")
				}
				require.Empty(t, childRequests, "a sibling canceled in admission must not start a provider attempt")
				return
			}
			if tc.quarantine {
				seedParallelWorkspaceUnknown(ctx, t, root)
			}
			close(release)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("parallel group did not finish")
			}
			require.Contains(t, out.String(), "parent finished")
			require.Len(t, parentReceipts, 1)
			receipt := <-parentReceipts
			if tc.quarantine && !tc.scopedReads {
				require.Contains(t, receipt, session.ErrWorkspaceQuarantined.Error())
				require.Empty(t, childReceipts, "no sibling tool can run through an unresolved effect")
				return
			}
			require.Equal(t, 2, strings.Count(receipt, "child finished"))
			require.Len(t, childReceipts, 2)
			receipts := <-childReceipts + <-childReceipts
			require.Contains(t, receipts, "fixture.txt")
			require.Contains(t, receipts, "parallel-reader-canary")
		})
	}
}

func seedParallelWorkspaceUnknown(ctx context.Context, t *testing.T, root string) {
	t.Helper()
	workspace, err := session.WorkspaceIDForCanonicalRoot(root)
	require.NoError(t, err)
	index, err := session.NewWorkspaceQuarantineIndex()
	require.NoError(t, err)
	ref := session.PendingActionRef{
		WorkspaceID: workspace, SessionID: "external-session", RunID: "external-run",
		ActionBatchID: "external-batch", ActionID: "external-action", ToolCallID: "external-call",
	}
	result, err := index.BeginDispatchBatch(ctx, session.WorkspaceDispatchBatch{
		WorkspaceID: workspace, SessionID: ref.SessionID, RunID: ref.RunID, ActionBatchID: ref.ActionBatchID,
		Actions: []session.WorkspaceDispatchAction{{Action: ref}},
	})
	require.NoError(t, err)
	require.Equal(t, session.WorkspaceDispatchCommittedNow, result)
}
