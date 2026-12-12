//go:build darwin || linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/pengjunchen/go-cli/internal/core"
	"github.com/pengjunchen/go-cli/internal/session"
)

func TestDurableProcessSessionReadWaitPublishesOutputAndClosesLease(t *testing.T) {
	configureDurableCLISessionTest(t)
	root := t.TempDir()
	t.Chdir(root)
	gatePath := filepath.Join(root, "release")
	require.NoError(t, unix.Mkfifo(gatePath, 0o600))
	gate, err := os.OpenFile(gatePath, os.O_RDWR, 0)
	require.NoError(t, err)
	defer gate.Close()

	var turns atomic.Int32
	released := make(chan error, 1)
	const delayedOutput = "delayed-process-output"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Tools    json.RawMessage `json:"tools"`
			Messages []struct {
				Role       string          `json:"role"`
				Content    json.RawMessage `json:"content"`
				ToolCallID string          `json:"tool_call_id"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid model request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		response := `{"choices":[{"message":{"role":"assistant","content":"fixture completed"}}]}`
		switch turns.Add(1) {
		case 1:
			if !bytes.Contains(request.Tools, []byte(`"wait_ms"`)) {
				http.Error(w, "process-session wait schema missing", http.StatusBadRequest)
				return
			}
			response = durableApprovalToolResponseUnsafe("process-start", "process_session", map[string]any{
				"operation": "start", "command": `read -r line < release; printf '%s' "$line"; exit 7`,
			})
		case 2:
			id := processSessionResultIDFromRawMessages(request.Messages)
			if id == "" {
				http.Error(w, "process session missing", http.StatusBadRequest)
				return
			}
			time.AfterFunc(200*time.Millisecond, func() {
				_, writeErr := io.WriteString(gate, delayedOutput+"\n")
				released <- writeErr
			})
			response = durableApprovalToolResponseUnsafe("process-read-wait", "process_session", map[string]any{
				"operation": "read", "session_id": id, "offset": 0, "wait_ms": 5000,
			})
		case 3:
			id := processSessionResultIDFromRawMessages(request.Messages)
			response = durableApprovalToolResponseUnsafe("process-read-exit", "process_session", map[string]any{
				"operation": "read", "session_id": id, "offset": len(delayedOutput), "wait_ms": 5000,
			})
		}
		_, _ = io.WriteString(w, response)
	}))
	defer server.Close()
	store := filepath.Join(root, "sessions")
	cfg := durablePromptConfig(t, server.URL, store)
	cfg.Git.WorkDir = root
	cfg.Sandbox.AllowedPaths = []string{root}
	writer := &processSessionLongRunWriter{}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	require.NoError(t, newPromptCmd(writer).Run(ctx, cfg, []string{"--output=json", "--approve=auto", "--no-sandbox", "Wait for the quiet command to produce output."}))
	require.EqualValues(t, 4, turns.Load())
	select {
	case err := <-released:
		require.NoError(t, err)
	default:
		t.Fatal("the read returned before the fixture wrote process output")
	}
	output := writer.String()
	require.Contains(t, output, delayedOutput)
	require.NotContains(t, output, `"kind":"process_session_handoff"`)

	catalog, err := session.ListSessionCatalog(t.Context(), store)
	require.NoError(t, err)
	require.Len(t, catalog, 1)
	rows := readParallelProcessSessionJournal(t, store, catalog[0].SessionID)
	var receiptFound, actionFound, exitFound bool
	for _, row := range rows {
		if row.ToolCallID == "process-read-exit" && row.ReceiptOutcome == core.ReceiptOutcomeSuccess {
			var terminalRead struct {
				Status   string `json:"status"`
				ExitCode *int   `json:"exit_code"`
			}
			require.NoError(t, json.Unmarshal([]byte(row.Content), &terminalRead))
			require.Equal(t, "exited", terminalRead.Status)
			require.NotNil(t, terminalRead.ExitCode)
			require.Equal(t, 7, *terminalRead.ExitCode)
			exitFound = true
		}
		if row.ToolCallID != "process-read-wait" {
			continue
		}
		receiptFound = receiptFound || row.ReceiptOutcome == core.ReceiptOutcomeSuccess
		actionFound = actionFound || (row.ProcessSessionAction != nil && row.ProcessSessionAction.Operation == "read")
	}
	require.True(t, receiptFound)
	require.True(t, actionFound)
	require.True(t, exitFound)
	reopened, err := newDurableCLISession(t.Context(), store, "inspect-process-wait", catalog[0].SessionID, "")
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.requestClose(context.Background())) }()
	snapshot, err := reopened.snapshotSelected()
	require.NoError(t, err)
	pending, err := session.InspectPendingActions(snapshot)
	require.NoError(t, err)
	require.Empty(t, pending)
}
