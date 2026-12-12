package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAdaptiveThinkingProviderWire(t *testing.T) {
	const simple = "What is 2 + 2?"
	const normal = "Outline a weekly exercise schedule that fits a rotating work calendar."
	const complex = "Diagnose the intermittent deadlock and verify the concurrency invariants."
	const answer = `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`
	for _, tc := range []struct {
		name, prompt, configured, flag, parent, child string
		adaptive                                      bool
	}{
		{name: "disabled by default", prompt: simple, parent: "medium", child: "medium"},
		{name: "lightweight", prompt: simple, adaptive: true, parent: "low", child: "low"},
		{name: "routine", prompt: normal, adaptive: true, parent: "medium", child: "low"},
		{name: "complex", prompt: complex, adaptive: true, parent: "high", child: "low"},
		{name: "fixed config", prompt: simple, configured: "high", adaptive: true, parent: "high", child: "high"},
		{name: "explicit none", prompt: simple, configured: "high", flag: "none", adaptive: true},
		{name: "fixed flag", prompt: simple, configured: "low", flag: "high", adaptive: true, parent: "high", child: "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configureDurableCLISessionTest(t)
			t.Chdir(t.TempDir())
			server, script := newDurablePromptServer(t,
				`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"child","type":"function","function":{"name":"dispatch_subagent","arguments":"{\"prompt\":\"What is 2 + 2?\",\"tools\":[\"read\"]}"}}]}}]}`,
				answer, answer,
			)
			cfg := durablePromptConfig(t, server.URL, filepath.Join(t.TempDir(), "store"))
			if tc.adaptive {
				require.NoError(t, json.Unmarshal([]byte(`{"adaptive_thinking":true}`), &cfg.Runtime))
			}
			cfg.Agent.Thinking = tc.configured
			args := []string{"-approve=auto"}
			if tc.flag != "" {
				args = append(args, "--thinking", tc.flag)
			}
			args = append(args, tc.prompt)
			require.NoError(t, newPromptCmd(io.Discard).Run(t.Context(), cfg, args))
			requests := script.requestBodies()
			require.Len(t, requests, 3)
			require.Equal(t, tc.parent, adaptiveWireRequest(t, requests[0]).Effort)
			require.Equal(t, tc.child, adaptiveWireRequest(t, requests[1]).Effort)
			if tc.flag == "none" {
				require.NotContains(t, requests[0], `"reasoning_effort"`)
				require.NotContains(t, requests[1], `"reasoning_effort"`)
			}
		})
	}
}

func TestManagedSubagentScopedStablePrefixOnWire(t *testing.T) {
	configureDurableCLISessionTest(t)
	home := useManagedTestHome(t)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".go-cli"), 0o700))
	parent := t.TempDir()
	workspace := filepath.Join(parent, "workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	t.Chdir(workspace)
	const project = "workspace guidance only"
	const global = "private global instruction canary"
	const homeCanary = "private ordinary home instruction canary"
	const outside = "private directory instruction canary"
	const conversation = "private parent request canary"
	outsideGlobal := filepath.Join(parent, "unapproved-global.md")
	require.NoError(t, os.WriteFile(outsideGlobal, []byte(global), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(home, "AGENTS.md"), []byte(homeCanary), 0o600))
	require.NoError(t, os.Symlink(outsideGlobal, filepath.Join(home, ".go-cli", "AGENTS.md")))
	require.NoError(t, os.WriteFile(filepath.Join(parent, "CLAUDE.md"), []byte(outside), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "AGENTS.md"), []byte(project), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "CLAUDE.md"), []byte(project), 0o600))
	const answer = `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`
	server, script := newDurablePromptServer(t,
		`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"child","type":"function","function":{"name":"dispatch_subagent","arguments":"{\"parallel\":true,\"tasks\":[{\"prompt\":\"alpha work\",\"role\":\"researcher\",\"tools\":[\"read\"]},{\"prompt\":\"beta work\",\"role\":\"researcher\",\"tools\":[\"read\"]},{\"prompt\":\"gamma work\",\"role\":\"reviewer\",\"tools\":[\"read\"]},{\"prompt\":\"delta work\",\"role\":\"researcher\",\"tools\":[\"grep\"]}]}"}}]}}]}`,
		answer, answer, answer, answer, answer,
	)
	cfg := durablePromptConfig(t, server.URL, filepath.Join(t.TempDir(), "store"))
	require.NoError(t, newPromptCmd(io.Discard).Run(t.Context(), cfg, []string{"-approve=auto", conversation}))
	requests := script.requestBodies()
	require.Len(t, requests, 6)
	assertSubagentContextModeWireCompatibility(t, requests[0])
	prefixes := make(map[string]string)
	systems := make(map[string]string)
	for _, body := range requests[1:5] {
		var task string
		for _, name := range []string{"alpha", "beta", "gamma", "delta"} {
			if strings.Contains(body, name+" work") {
				task = name
			}
		}
		require.NotEmpty(t, task)
		require.Contains(t, body, "parent_run_id")
		require.NotContains(t, body, global)
		require.NotContains(t, body, homeCanary)
		require.NotContains(t, body, outside)
		require.NotContains(t, body, conversation)
		system := adaptiveWireRequest(t, body).Messages[0].Content
		require.Equal(t, 1, strings.Count(system, project))
		require.NotContains(t, system, "parent_run_id")
		systems[task] = system
		prefixes[task], _, _ = strings.Cut(system, "\n")
	}
	require.Equal(t, systems["alpha"], systems["beta"])
	require.NotEqual(t, prefixes["alpha"], prefixes["gamma"])
	require.NotEqual(t, prefixes["alpha"], prefixes["delta"])
}

func assertSubagentContextModeWireCompatibility(t *testing.T, body string) {
	t.Helper()
	const baselineDescription = "Independent task context (default), or inherit parent conversation as reference data without its permissions."
	type contextModeProperties struct {
		Mode struct {
			Description string `json:"description"`
		} `json:"context_mode"`
	}
	var request struct {
		Tools []struct {
			Function struct {
				Name       string `json:"name"`
				Parameters struct {
					Properties struct {
						contextModeProperties
						Tasks struct {
							Items struct {
								Properties contextModeProperties `json:"properties"`
							} `json:"items"`
						} `json:"tasks"`
					} `json:"properties"`
				} `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	for _, tool := range request.Tools {
		if tool.Function.Name == "dispatch_subagent" {
			properties := tool.Function.Parameters.Properties
			require.Equal(t, baselineDescription, properties.Mode.Description, "top-level context_mode stays wire-compatible")
			require.Equal(t, baselineDescription, properties.Tasks.Items.Properties.Mode.Description, "task-level context_mode stays wire-compatible")
			return
		}
	}
	t.Fatal("parent request omitted the dispatch_subagent tool")
}

func adaptiveWireRequest(t *testing.T, body string) struct {
	Effort   string `json:"reasoning_effort"`
	Messages []struct {
		Content string `json:"content"`
	} `json:"messages"`
} {
	t.Helper()
	var request struct {
		Effort   string `json:"reasoning_effort"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &request))
	return request
}

func TestAdaptiveThinkingEscalatesAfterFailedCheckOnWire(t *testing.T) {
	configureDurableCLISessionTest(t)
	workspace := t.TempDir()
	t.Chdir(workspace)
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "Makefile"), []byte("test:\n\t@false\n"), 0o600))
	server, script := newDurablePromptServer(t,
		`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"verify","type":"function","function":{"name":"bash","arguments":"{\"command\":\"make test\"}"}}]}}]}`,
		`{"choices":[{"message":{"role":"assistant","content":"UNRESOLVED\nThe test command failed."}}]}`,
	)
	cfg := durablePromptConfig(t, server.URL, filepath.Join(t.TempDir(), "store"))
	cfg.Sandbox.AllowedPaths = []string{workspace}
	require.NoError(t, json.Unmarshal([]byte(`{"adaptive_thinking":true}`), &cfg.Runtime))
	require.NoError(t, newPromptCmd(io.Discard).Run(t.Context(), cfg, []string{"-approve=auto", "Run the project's tests."}))
	requests := script.requestBodies()
	require.Len(t, requests, 2)
	require.Equal(t, "medium", adaptiveWireRequest(t, requests[0]).Effort)
	require.Equal(t, "high", adaptiveWireRequest(t, requests[1]).Effort)
	require.Contains(t, requests[1], "failed with exit code")
}

func TestInteractiveAdaptiveThinkingUsesSubmittedHistoryOnWire(t *testing.T) {
	configureDurableCLISessionTest(t)
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Chdir(t.TempDir())
	const answer = `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`
	server, script := newDurablePromptServer(t, answer, answer, answer)
	cfg := durablePromptConfig(t, server.URL, filepath.Join(t.TempDir(), "store"))
	require.NoError(t, json.Unmarshal([]byte(`{"adaptive_thinking":true}`), &cfg.Runtime))
	var output bytes.Buffer
	editor := &scriptedLineEditor{results: []lineReadResult{
		{line: "Diagnose the intermittent deadlock and verify the concurrency invariants."},
		{line: "Why?"},
		{line: "What is 2 + 2?"},
		{line: "exit"},
	}}
	cmd := newInteractiveCmd(nil, &output)
	cmd.lineEditor = editor
	repl := &REPLSession{cmd: cmd, out: &output, lineEditor: editor}
	require.NoError(t, repl.Run(t.Context(), cfg, []string{"--no-onboarding", "--approve=auto"}))
	requests := script.requestBodies()
	require.Len(t, requests, 3)
	require.Equal(t, "high", adaptiveWireRequest(t, requests[0]).Effort)
	require.Equal(t, "high", adaptiveWireRequest(t, requests[1]).Effort)
	require.Equal(t, "low", adaptiveWireRequest(t, requests[2]).Effort)
}
