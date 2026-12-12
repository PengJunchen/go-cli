//go:build e2e && (darwin || linux)

package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRealBinaryStableGatewaySearchRetryApprovalAndResume(t *testing.T) {
	binary := buildCLIForBinaryE2E(t)
	peer, calls := newBinaryStableGatewayMCPPeer(t)
	const target = "mcp__stable-peer__lookup"
	search := func(id string) binaryCompletion {
		return binaryCompletion{Tool: &binaryToolCall{ID: id, Name: "tool_search", Args: map[string]any{"query": target}}}
	}
	invoke := func(id string) binaryCompletion {
		return binaryCompletion{Tool: &binaryToolCall{ID: id, Name: "tool_invoke", Args: map[string]any{"name": target, "arguments": map[string]any{"key": "fixture"}}}}
	}
	provider, script := newBinaryMockProvider(t,
		invoke("undiscovered"), search("first-search"), invoke("remote-error"), invoke("remote-retry"),
		binaryCompletion{Text: "found the fixture"},
		invoke("stale-history"), search("new-search"), invoke("approval-denied"),
		binaryCompletion{Text: "approval was denied"},
	)
	fixture := newBinaryFixture(t, provider.URL, filepath.Join(t.TempDir(), "sessions"))
	configFile := filepath.Join(fixture.home, ".go-cli", "config.yaml")
	configText, err := os.ReadFile(configFile)
	require.NoError(t, err)
	configText = fmt.Appendf(configText, "runtime:\n  stable_tool_prefix: true\nmcp:\n  servers:\n    - name: stable-peer\n      url: %q\n", peer.URL)
	require.NoError(t, os.WriteFile(configFile, configText, 0o600))

	first := runBinaryPrompt(t, binary, fixture, "--output", "text", "--approve", "auto", "Find the fixture with the MCP tool.")
	successfulBinaryRun(t, first)
	assert.Contains(t, first.stdout, "found the fixture")
	assert.Contains(t, first.stdout, target)
	require.EqualValues(t, 2, calls.Load())
	physicalID := binarySessionID(t, first.stdout)
	rows, err := os.ReadFile(filepath.Join(fixture.sessionPath, "sessions", physicalID+".jsonl"))
	require.NoError(t, err)
	assert.Contains(t, string(rows), `"via_tool_invoke":true`)

	second := runBinaryGatewayResumeWithApproval(t, binary, fixture, physicalID, target)
	successfulBinaryRun(t, second)
	assert.Contains(t, second.stdout, `"kind":"tool_route_rejected"`)
	assert.Contains(t, second.stdout, `"kind":"tool_call","content":"`+target+`"`)
	assert.Contains(t, second.stdout, `"tool_call_id":"approval-denied"`)
	assert.Contains(t, second.stdout, "approval was denied")
	assert.NotContains(t, second.stdout, "stale-history")
	require.EqualValues(t, 2, calls.Load(), "routing a discovered schema must not authorize MCP execution")

	requests := script.userRequests()
	require.Len(t, requests, 9)
	assert.Contains(t, requests[1].Raw, "Rediscover the needed tool")
	assert.NotContains(t, requests[1].Raw, "undiscovered")
	assert.Contains(t, findBinaryToolResult(t, requests[2], "first-search"), target)
	assert.Contains(t, findBinaryToolResult(t, requests[3], "remote-error"), "temporary fixture error")
	assert.Contains(t, findBinaryToolResult(t, requests[4], "remote-retry"), "fixture result")
	assert.Contains(t, requests[6].Raw, "Rediscover the needed tool")
	assert.NotContains(t, requests[6].Raw, "stale-history")
	assert.Contains(t, findBinaryToolResult(t, requests[8], "approval-denied"), "denied")
	for _, request := range requests[1:] {
		assert.Equal(t, requests[0].Body["tools"], request.Body["tools"])
	}
	for _, replay := range []binaryProviderRequest{requests[4], requests[5], requests[8]} {
		assertBinaryGatewayWireCall(t, replay, "remote-error", target)
		assertBinaryGatewayWireCall(t, replay, "remote-retry", target)
	}
	assertBinaryGatewayWireCall(t, requests[8], "approval-denied", target)
}

func runBinaryGatewayResumeWithApproval(t *testing.T, binary string, fixture binaryFixture, physicalID, target string) binaryRunResult {
	t.Helper()
	master, slave, closePTY := openLongTaskPTY(t)
	defer closePTY()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "prompt", "--output", "json", "--approve", "ask", "--resume-session", physicalID, "Look up the fixture again.")
	cmd.Dir, cmd.Env, cmd.Stdin = fixture.workdir, binaryE2EEnvironment(fixture.home), slave
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	stderr, err := cmd.StderrPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	capture := newLongTaskPTYCapture(stderr)
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	capture.waitContains(t, "Tool 'tool_search' wants to execute", 10*time.Second)
	_, err = master.WriteString("y\n")
	require.NoError(t, err)
	capture.waitContains(t, "Tool '"+target+"' wants to execute", 10*time.Second)
	_, err = master.WriteString("n\n")
	require.NoError(t, err)
	<-capture.done
	err = cmd.Wait()
	return binaryRunResult{stdout: stdout.String(), stderr: capture.output(), err: err}
}

func assertBinaryGatewayWireCall(t *testing.T, request binaryProviderRequest, id, target string) {
	t.Helper()
	messages, ok := request.Body["messages"].([]any)
	require.True(t, ok)
	var foundCall, foundReceipt bool
	for _, row := range messages {
		message := row.(map[string]any)
		if message["role"] == "tool" && message["tool_call_id"] == id {
			assert.Equal(t, "tool_invoke", message["name"])
			foundReceipt = true
		}
		calls, _ := message["tool_calls"].([]any)
		for _, raw := range calls {
			call := raw.(map[string]any)
			if call["id"] != id {
				continue
			}
			function := call["function"].(map[string]any)
			assert.Equal(t, "tool_invoke", function["name"])
			assert.JSONEq(t, fmt.Sprintf(`{"name":%q,"arguments":{"key":"fixture"}}`, target), function["arguments"].(string))
			foundCall = true
		}
	}
	assert.True(t, foundCall, "missing wire call %s", id)
	assert.True(t, foundReceipt, "missing wire receipt %s", id)
}

func newBinaryStableGatewayMCPPeer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad MCP fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.Method {
		case "initialize":
			result = json.RawMessage(`{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"stable-e2e","version":"1"}}`)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
			return
		case "tools/list":
			result = json.RawMessage(`{"tools":[{"name":"lookup","description":"Lookup a fixture key","inputSchema":{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]}}]}`)
		case "tools/call":
			assert.Equal(t, "lookup", req.Params.Name)
			assert.Equal(t, map[string]any{"key": "fixture"}, req.Params.Arguments)
			if calls.Add(1) == 1 {
				result = json.RawMessage(`{"isError":true,"content":[{"type":"text","text":"temporary fixture error"}]}`)
			} else {
				result = json.RawMessage(`{"content":[{"type":"text","text":"fixture result"}]}`)
			}
		default:
			t.Errorf("unexpected MCP method %q", req.Method)
			http.Error(w, "unexpected MCP fixture request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(peer.Close)
	return peer, &calls
}
