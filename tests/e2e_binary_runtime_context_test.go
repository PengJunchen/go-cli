//go:build e2e && (darwin || linux)

package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/session"
)

func TestRealBinaryRuntimeContextAcrossLongSession(t *testing.T) {
	const lastTurn = 105
	const rejected = "UNVERIFIED_SUCCESS_CANARY"
	const finalJSON = `{"status":"verified","artifact":"approved.txt"}`
	source := strings.Repeat("fixture source line with a stable local value\n", 30)
	payload := strings.Repeat("café payload from the command's durable receipt\n", 22)
	tool := func(id, name string, args map[string]any) binaryCompletion {
		return binaryCompletion{Tool: &binaryToolCall{ID: id, Name: name, Args: args}}
	}
	bash := func(id, command string) binaryCompletion {
		return tool(id, "bash", map[string]any{"command": command})
	}
	write := func(id, path string) binaryCompletion {
		return tool(id, "write", map[string]any{"path": path, "content": "reviewed\n"})
	}
	read := func(id string) binaryCompletion {
		return tool(id, "read", map[string]any{"path": "source.txt"})
	}
	type modelStep struct {
		turn  int
		reply binaryCompletion
	}
	steps := []modelStep{
		{1, read("initial-read")}, {1, read("repeat-read")},
		{1, bash("initial-command", "cat payload.txt")}, {1, bash("repeat-command", "cat payload.txt")},
		{1, tool("page-one", "history_result", nil)}, {1, tool("page-two", "history_result", nil)},
		{1, tool("find-task-list", "tool_search", map[string]any{"query": "task_list"})},
		{1, tool("invoke-task-list", "tool_invoke", map[string]any{"name": "task_list", "arguments": map[string]any{}})},
		{1, binaryCompletion{Text: "FIRST_TASK_COMPLETE"}},
	}
	for turn := 2; turn < lastTurn-1; turn++ {
		reply := fmt.Sprintf("progress %d %s", turn, strings.Repeat("completed an ordinary follow-up with local context ", 12))
		steps = append(steps, modelStep{turn, binaryCompletion{Text: reply}})
	}
	steps = append(steps,
		modelStep{lastTurn - 1, write("blocked-write", "forbidden.txt")},
		modelStep{lastTurn - 1, binaryCompletion{Text: "READ_ONLY_TASK_COMPLETE"}},
		modelStep{lastTurn, bash("failing-check", "make test")},
		modelStep{lastTurn, binaryCompletion{Text: rejected}},
		modelStep{lastTurn, write("corrected-write", "approved.txt")},
		modelStep{lastTurn, bash("passing-check", "make test")},
		modelStep{lastTurn, binaryCompletion{Text: finalJSON}},
	)

	var mu sync.Mutex
	var bodies [][]byte
	var reference string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			http.Error(w, "unreadable provider request", http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		index := len(bodies)
		bodies = append(bodies, body)
		if index >= len(steps) {
			t.Errorf("unexpected provider request %d", index+1)
			http.Error(w, "unexpected provider request", http.StatusBadRequest)
			return
		}
		step := steps[index]
		request, err := r1bDecodeRequest(body)
		turn, found := r1bCurrentTurn(request)
		if err != nil || !found || turn != step.turn {
			t.Errorf("provider request %d has turn %d, want %d (decode error: %v)", index+1, turn, step.turn, err)
			http.Error(w, "unexpected submitted turn", http.StatusBadRequest)
			return
		}
		assert.True(t, request.Stream)
		if step.reply.Tool != nil {
			switch step.reply.Tool.ID {
			case "page-one":
				var marker struct {
					Kind      string `json:"kind"`
					Reference string `json:"reference"`
				}
				assert.NoError(t, json.Unmarshal([]byte(r1bToolText(request, "repeat-command")), &marker))
				assert.Equal(t, "duplicate_tool_result", marker.Kind)
				assert.NotEmpty(t, marker.Reference)
				reference = marker.Reference
				step.reply = tool("page-one", "history_result", map[string]any{"reference": reference})
			case "page-two":
				text, offset := runtimeContextPage(t, request, "page-one")
				assert.True(t, strings.HasPrefix(payload, text))
				assert.Equal(t, len(text), offset)
				step.reply = tool("page-two", "history_result", map[string]any{"reference": reference, "offset": offset})
			}
		}
		writeBinaryVerificationCompletion(t, w, step.reply, request.Stream, 20)
	}))
	t.Cleanup(server.Close)
	fixture := newBinaryFixture(t, server.URL, filepath.Join(t.TempDir(), "durable"))
	t.Cleanup(func() {
		if t.Failed() {
			log, err := os.ReadFile(filepath.Join(fixture.workdir, ".go-cli", "logs", "go-cli.log"))
			if err != nil {
				t.Log(err)
				return
			}
			for _, line := range strings.Split(string(log), "\n") {
				if strings.Contains(line, "envelope") || strings.Contains(line, "generate_error") {
					t.Log(line)
					break
				}
			}
		}
	})
	configPath := filepath.Join(fixture.home, ".go-cli", "config.yaml")
	configText, err := os.ReadFile(configPath)
	require.NoError(t, err)
	configText = append(configText, []byte(`
runtime:
  stable_tool_prefix: true
  history_result_projection: true
  incremental_file_context: true
  adaptive_thinking: true
compaction:
  strategy: truncating
  max_tokens: 4096
memory:
  enabled: false
approval:
  mode: auto
`)...)
	require.NoError(t, os.WriteFile(configPath, configText, 0o600))
	for name, contents := range map[string]string{
		"source.txt": source, "payload.txt": payload,
		"Makefile": "test:\n\t@grep -qx reviewed approved.txt 2>/dev/null || (echo FIXTURE_CHECK_FAILED >&2; exit 1)\n\t@echo FIXTURE_CHECK_PASSED\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(fixture.workdir, name), []byte(contents), 0o600))
	}
	var input strings.Builder
	input.WriteString("R1B_TURN=001 Audit the source and retrieve the fixture data.\n")
	for turn := 2; turn < lastTurn-1; turn++ {
		fmt.Fprintf(&input, "R1B_TURN=%03d continue the same audit\n", turn)
	}
	input.WriteString("/plan enter investigate before changing files\n")
	fmt.Fprintf(&input, "R1B_TURN=%03d Switch tasks and inspect the release process in read-only mode.\n", lastTurn-1)
	input.WriteString("/plan exit I have reviewed the scope\n")
	const correction = "Correction: work on approved.txt only and return the verified outcome as JSON."
	fmt.Fprintf(&input, "R1B_TURN=%03d %s\nexit\n", lastTurn, correction)
	binary := buildLongTaskRaceBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "interactive", "--no-onboarding", "--no-sandbox")
	command.Dir, command.Env, command.Stdin = fixture.workdir, binaryE2EEnvironment(fixture.home), strings.NewReader(input.String())
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	require.NoError(t, command.Run(), "CLI stderr: %s", stderr.String())
	require.NoError(t, ctx.Err())
	require.NotContains(t, stderr.String(), "DATA RACE")
	require.Contains(t, stdout.String(), "Session ended.")
	require.False(t, strings.Contains(stdout.String(), "> Error:"), "the interactive CLI reported a failed turn")
	require.True(t, strings.Contains(stdout.String(), "READ_ONLY_TASK_COMPLETE"))
	require.Contains(t, stdout.String(), "verified")
	require.NotContains(t, stdout.String(), rejected)
	require.NoFileExists(t, filepath.Join(fixture.workdir, "forbidden.txt"))
	approved, err := os.ReadFile(filepath.Join(fixture.workdir, "approved.txt"))
	require.NoError(t, err)
	require.Equal(t, "reviewed\n", string(approved))

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, bodies, len(steps), "extra generations would increase provider usage")
	first, err := r1bDecodeRequest(bodies[3])
	require.NoError(t, err)
	require.Equal(t, source, r1bToolText(first, "initial-read"))
	require.Contains(t, r1bToolText(first, "repeat-read"), "unchanged from receipt")
	pages, err := r1bDecodeRequest(bodies[6])
	require.NoError(t, err)
	firstPage, _ := runtimeContextPage(t, pages, "page-one")
	secondPage, _ := runtimeContextPage(t, pages, "page-two")
	require.True(t, strings.HasPrefix(payload, firstPage+secondPage))
	require.Greater(t, len(firstPage+secondPage), 900)
	require.Contains(t, r1bToolText(pages, "initial-command"), "café payload")
	var stableTools json.RawMessage
	for _, body := range bodies[:9] {
		var wire struct {
			Tools json.RawMessage `json:"tools"`
		}
		require.NoError(t, json.Unmarshal(body, &wire))
		if stableTools == nil {
			stableTools = wire.Tools
			require.Contains(t, string(stableTools), `"name":"tool_invoke"`)
			require.NotContains(t, string(stableTools), `"name":"task_list"`)
		}
		require.Equal(t, stableTools, wire.Tools, "discovery must preserve model tool declarations")
	}
	invoked, err := r1bDecodeRequest(bodies[8])
	require.NoError(t, err)
	require.Contains(t, r1bToolText(invoked, "find-task-list"), `"name":"task_list"`)
	var invokedReceipt bool
	for _, message := range invoked.Messages {
		invokedReceipt = invokedReceipt || (message.Role == "tool" && message.ToolCallID == "invoke-task-list")
	}
	require.True(t, invokedReceipt, "the empty task list still produces a tool response")
	for _, expected := range []struct {
		index  int
		effort string
	}{
		{0, "medium"}, {4, "high"}, {len(bodies) - 7, "medium"}, {len(bodies) - 4, "high"},
	} {
		var wire struct {
			ReasoningEffort string `json:"reasoning_effort"`
		}
		require.NoError(t, json.Unmarshal(bodies[expected.index], &wire))
		require.Equal(t, expected.effort, wire.ReasoningEffort, "provider request %d", expected.index+1)
	}
	final, err := r1bDecodeRequest(bodies[len(bodies)-1])
	require.NoError(t, err)
	require.NotContains(t, string(bodies[len(bodies)-1]), "R1B_TURN=001")
	require.Contains(t, string(bodies[len(bodies)-1]), correction)
	require.NotContains(t, string(bodies[len(bodies)-1]), rejected)
	require.Contains(t, r1bToolText(final, "failing-check"), "FIXTURE_CHECK_FAILED")
	require.Contains(t, r1bToolText(final, "passing-check"), "FIXTURE_CHECK_PASSED")

	files, err := filepath.Glob(filepath.Join(fixture.sessionPath, "sessions", "*.jsonl"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	physical := strings.TrimSuffix(filepath.Base(files[0]), ".jsonl")
	saved, err := session.InspectPhysicalSession(t.Context(), fixture.sessionPath, physical)
	require.NoError(t, err)
	pending, err := session.InspectPendingActions(saved)
	require.NoError(t, err)
	require.Empty(t, pending)
	var compactions int
	var finalReply string
	receipts := map[string]session.SessionEntry{}
	for _, row := range saved.DurableEntries {
		require.NotContains(t, row.Content, rejected)
		if row.Type == session.EntryTypeCompaction {
			compactions++
		}
		if row.Type == session.EntryTypeTool && row.ActionState == "" {
			receipts[row.ToolCallID] = row
		}
		if row.Type == session.EntryTypeAssistant && len(row.ToolCalls) == 0 {
			finalReply = row.Content
		}
	}
	require.Positive(t, compactions)
	require.JSONEq(t, finalJSON, finalReply)
	require.Equal(t, source, receipts["repeat-read"].Content, "durable receipt retains full source")
	require.Equal(t, receipts["initial-command"].Content, receipts["repeat-command"].Content)
	require.Contains(t, receipts["repeat-command"].Content, "café payload")
	require.Equal(t, "task_list", receipts["invoke-task-list"].ToolName)
	require.Equal(t, "success", receipts["invoke-task-list"].ReceiptOutcome)
	require.Equal(t, "interrupted", receipts["blocked-write"].ReceiptOutcome)
	require.Equal(t, session.DispatchStateNotDispatched, receipts["blocked-write"].DispatchState)
	require.Equal(t, "success", receipts["passing-check"].ReceiptOutcome)
}

func runtimeContextPage(t *testing.T, request r1bRequest, id string) (string, int) {
	t.Helper()
	var page struct {
		Text       string `json:"text"`
		NextOffset int    `json:"next_offset"`
	}
	assert.NoError(t, json.Unmarshal([]byte(r1bToolText(request, id)), &page))
	assert.Positive(t, page.NextOffset)
	return page.Text, page.NextOffset
}
