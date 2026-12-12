//go:build darwin || linux

package cli

import (
	"context"
	"encoding/json"
	"fmt"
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
	"golang.org/x/sys/unix"

	"github.com/pengjunchen/go-cli/internal/core"
	"github.com/pengjunchen/go-cli/internal/session"
)

func TestDurableQuietProcessSessionRepeatedRead(t *testing.T) {
	for _, tc := range []struct {
		name         string
		waitMS       int
		releaseRead  int
		ignoreOutput bool
		terminate    bool
		wantReads    int
	}{
		{name: "two extra reads and final output", waitMS: 1000, releaseRead: 4, wantReads: 4},
		{name: "a read with output grants no further repeat", waitMS: 1000, releaseRead: 3, ignoreOutput: true, wantReads: 3},
		{name: "run budget exhausted", waitMS: 1000, wantReads: 4},
		{name: "immediate polls", wantReads: 2},
		{name: "short waits", waitMS: 50, wantReads: 2},
		{name: "strict termination", waitMS: 1000, terminate: true, wantReads: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configureDurableCLISessionTest(t)
			root := t.TempDir()
			t.Chdir(root)
			gatePath := filepath.Join(root, "release")
			require.NoError(t, unix.Mkfifo(gatePath, 0o600))
			gate, err := os.OpenFile(gatePath, os.O_RDWR, 0)
			require.NoError(t, err)
			defer gate.Close()

			const marker = "quiet-command-finished"
			var proposed atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Messages []struct {
						Role       string          `json:"role"`
						Content    json.RawMessage `json:"content"`
						ToolCallID string          `json:"tool_call_id"`
					} `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, "invalid provider request", http.StatusBadRequest)
					return
				}
				for _, message := range request.Messages {
					if !tc.ignoreOutput && message.Role == "tool" && strings.Contains(string(message.Content), marker) {
						writeQuietProcessSSE(w, map[string]any{"content": "fixture completed"}, "stop")
						return
					}
				}
				id := processSessionResultIDFromRawMessages(request.Messages)
				callID := "process-start"
				args := map[string]any{"operation": "start", "command": `read -r line < release; printf '%s' "$line"`}
				if id != "" {
					readNumber := int(proposed.Add(1))
					if readNumber == tc.releaseRead {
						if _, err := io.WriteString(gate, marker+"\n"); err != nil {
							http.Error(w, "could not release process", http.StatusInternalServerError)
							return
						}
					}
					callID = fmt.Sprintf("quiet-read-%d", readNumber)
					args = map[string]any{"operation": "read", "session_id": id, "offset": 0, "wait_ms": tc.waitMS}
				}
				encoded, _ := json.Marshal(args)
				writeQuietProcessSSE(w, map[string]any{"tool_calls": []any{map[string]any{
					"index": 0, "id": callID, "type": "function",
					"function": map[string]string{"name": "process_session", "arguments": string(encoded)},
				}}}, "tool_calls")
			}))
			defer server.Close()

			store := filepath.Join(root, "sessions")
			cfg := durablePromptConfig(t, server.URL, store)
			cfg.Git.WorkDir = root
			cfg.Sandbox.AllowedPaths = []string{root}
			if tc.terminate {
				cfg.Production.LoopDetector.Disposition = "terminate"
			}
			writer := &processSessionLongRunWriter{}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			err = newPromptCmd(writer).Run(ctx, cfg, []string{"--output=json", "--approve=auto", "--no-sandbox", "Read the quiet command until it prints."})
			if tc.releaseRead > 0 && !tc.ignoreOutput {
				require.NoError(t, err)
				require.EqualValues(t, tc.wantReads, proposed.Load())
			} else {
				require.ErrorContains(t, err, "loopdetection: detected repeated response")
				require.EqualValues(t, tc.wantReads+1, proposed.Load())
			}
			if tc.releaseRead > 0 {
				require.Contains(t, writer.String(), marker)
			}

			catalog, err := session.ListSessionCatalog(t.Context(), store)
			require.NoError(t, err)
			require.Len(t, catalog, 1)
			var receipts, actions int
			for _, row := range readParallelProcessSessionJournal(t, store, catalog[0].SessionID) {
				if !strings.HasPrefix(row.ToolCallID, "quiet-read-") {
					continue
				}
				if row.ReceiptOutcome == core.ReceiptOutcomeSuccess {
					receipts++
				}
				if row.ProcessSessionAction != nil {
					actions++
				}
			}
			require.Equal(t, tc.wantReads, receipts)
			require.Equal(t, tc.wantReads, actions)
		})
	}
}

func writeQuietProcessSSE(w http.ResponseWriter, delta map[string]any, finishReason string) {
	w.Header().Set("Content-Type", "text/event-stream")
	delta["role"] = "assistant"
	chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta}}})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", chunk, finishReason)
}
