package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/core"
)

func useManagedTestHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

func TestManagedProjectPrefixReuseCountsAndIsolation(t *testing.T) {
	useManagedTestHome(t)
	workspace := t.TempDir()
	cwd := filepath.Join(workspace, "package")
	require.NoError(t, os.MkdirAll(cwd, 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(workspace, ".git"), 0o700))
	head := filepath.Join(workspace, ".git", "HEAD")
	require.NoError(t, os.WriteFile(head, []byte("ref: refs/heads/main\n"), 0o600))
	const guidance = "Run the smallest relevant test before integrated verification.\n"
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "AGENTS.md"), []byte(guidance), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "CLAUDE.md"), []byte(guidance), 0o600))
	private := filepath.Join(t.TempDir(), "private.txt")
	require.NoError(t, os.WriteFile(private, []byte("private symlink destination"), 0o600))
	require.NoError(t, os.Symlink(private, filepath.Join(cwd, "AGENTS.md")))
	snapshot, err := captureManagedProject(t.Context(), cwd, "")
	require.NoError(t, err)
	cache := &managedProjectPrefixCache{}
	task := core.SubAgentConfig{ParentSessionID: "parent", ParentRunID: "same-run", Role: "reviewer", SystemPrompt: core.ReviewerPrompt, Tools: []string{"read", "find"}}
	first, err := cache.resolve(task, "provider", "model", snapshot)
	require.NoError(t, err)
	require.Zero(t, first.savedBytes)
	require.Equal(t, 1, strings.Count(first.text, guidance))
	require.NotContains(t, first.text, "private symlink destination")
	task.Name = "different child ID"
	task.Tools = []string{"find", "read"}
	second, err := cache.resolve(task, "provider", "model", snapshot)
	require.NoError(t, err)
	require.Equal(t, first.text, second.text)
	require.Equal(t, len(first.text), second.savedBytes)
	require.Positive(t, snapshot.dropped)
	t.Logf("2 sibling preparations: 1 prefix reuse, %d rendered bytes reused, %d duplicate instruction bytes removed per request", second.savedBytes, snapshot.dropped)

	require.NoError(t, os.WriteFile(head, []byte("ref: refs/heads/feature\n"), 0o600))
	branch, err := captureManagedProject(t.Context(), cwd, "")
	require.NoError(t, err)
	otherBranch, err := cache.resolve(task, "provider", "model", branch)
	require.NoError(t, err)
	require.Zero(t, otherBranch.savedBytes)
	require.NotEqual(t, second.text, otherBranch.text)

	require.NoError(t, os.Remove(filepath.Join(workspace, "AGENTS.md")))
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "CLAUDE.md"), []byte("Updated workspace guidance."), 0o600))
	updated, err := captureManagedProject(t.Context(), cwd, "")
	require.NoError(t, err)
	newPrefix, err := cache.resolve(task, "provider", "model", updated)
	require.NoError(t, err)
	require.Contains(t, newPrefix.text, "Updated workspace guidance.")
	require.NotContains(t, newPrefix.text, guidance)
	require.Zero(t, newPrefix.savedBytes)

	task.ParentRunID = "later-run"
	laterRun, err := cache.resolve(task, "provider", "model", updated)
	require.NoError(t, err)
	require.Zero(t, laterRun.savedBytes, "new parent runs cannot reuse an earlier run's local cache")
	require.Equal(t, newPrefix.text, laterRun.text, "identical stable context remains identical on the wire")
	otherAssembly, err := (&managedProjectPrefixCache{}).resolve(task, "provider", "model", updated)
	require.NoError(t, err)
	require.Zero(t, otherAssembly.savedBytes, "an independent Assembly has its own cache")
	require.Equal(t, newPrefix.text, otherAssembly.text)
	task.CustomSystemPrompt = true
	task.SystemPrompt = "explicit private brief for this child"
	customFirst, err := cache.resolve(task, "provider", "model", updated)
	require.NoError(t, err)
	customAgain, err := cache.resolve(task, "provider", "model", updated)
	require.NoError(t, err)
	require.Zero(t, customFirst.savedBytes)
	require.Zero(t, customAgain.savedBytes)
	require.NotContains(t, laterRun.text, task.SystemPrompt)
}

func TestManagedProjectPromptRejectsChangedInstructionBeforeReuse(t *testing.T) {
	useManagedTestHome(t)
	cwd := t.TempDir()
	t.Chdir(cwd)
	instruction := filepath.Join(cwd, "AGENTS.md")
	require.NoError(t, os.WriteFile(instruction, []byte("Initial workspace guidance."), 0o600))
	state := &assembleState{managedChildren: newManagedChildGroup()}
	_, prefix, check, err := state.managedChildProjectPrompt(t.Context(), core.SubAgentConfig{ParentRunID: "test-run"}, "model", nil)
	require.NoError(t, err)
	require.Contains(t, prefix, "Initial workspace guidance.")
	require.NoError(t, check(t.Context()))
	require.NoError(t, os.Remove(instruction))
	require.ErrorContains(t, check(t.Context()), "project instructions or Git branch changed")
}

func TestManagedProjectPromptStopsBeforeSendingStaleInstructionsOnWire(t *testing.T) {
	configureDurableCLISessionTest(t)
	useManagedTestHome(t)
	workspace := t.TempDir()
	t.Chdir(workspace)
	instruction := filepath.Join(workspace, "AGENTS.md")
	require.NoError(t, os.WriteFile(instruction, []byte("Initial workspace guidance."), 0o600))
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) != 1 {
			t.Error("stale child prefix reached the provider")
			http.Error(w, "unexpected request", http.StatusInternalServerError)
			return
		}
		if err := os.WriteFile(instruction, []byte("Updated workspace guidance."), 0o600); err != nil {
			t.Error(err)
			http.Error(w, "fixture failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"read","type":"function","function":{"name":"read","arguments":"{\"path\":\"AGENTS.md\"}"}}]}}]}`)
	}))
	defer server.Close()
	cfg := durablePromptConfig(t, server.URL, filepath.Join(t.TempDir(), "store"))
	cfg.Sandbox.AllowedPaths = []string{workspace}
	state := newManagedSubagentTestState(t, cfg, ApproveAuto)
	_, err := state.runManagedSubAgent(t.Context(), core.SubAgentConfig{Name: "check-source", ParentRunID: "parent", Tools: []string{"read"}}, "Read the project instructions.", nil, func(core.AgentEvent) {})
	require.ErrorContains(t, err, "project prompt scope is no longer current")
	require.EqualValues(t, 1, calls.Load())
}

func TestManagedProjectPromptIncludesAuthorizedGlobalAndDurableCwd(t *testing.T) {
	configureDurableCLISessionTest(t)
	home := useManagedTestHome(t)
	global := filepath.Join(home, ".go-cli", "AGENTS.md")
	require.NoError(t, os.MkdirAll(filepath.Dir(global), 0o700))
	require.NoError(t, os.WriteFile(global, []byte("explicit global constraint"), 0o600))
	parent := t.TempDir()
	workspace := filepath.Join(parent, "workspace")
	cwd := filepath.Join(workspace, "nested")
	require.NoError(t, os.MkdirAll(cwd, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(parent, "AGENTS.md"), []byte("outside parent guidance"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "AGENTS.md"), []byte("authorized root constraint"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "CLAUDE.md"), []byte("nested workspace constraint"), 0o600))
	t.Chdir(workspace)
	server, script := newDurablePromptServer(t, `{"choices":[{"message":{"role":"assistant","content":"done"}}]}`)
	cfg := durablePromptConfig(t, server.URL, filepath.Join(t.TempDir(), "store"))
	state := newManagedSubagentTestState(t, cfg, ApproveAuto)
	canonicalRoot, err := filepath.EvalSymlinks(workspace)
	require.NoError(t, err)
	require.Equal(t, canonicalRoot, state.durableSession.manager.root, "the durable root is the canonical startup directory")
	t.Chdir(cwd)
	canonicalCwd, err := filepath.EvalSymlinks(cwd)
	require.NoError(t, err)
	task := core.SubAgentConfig{Name: "scope-check", ParentRunID: "parent", Tools: []string{"read"}}
	_, err = state.runManagedSubAgent(t.Context(), task, "Check the delegated context.", nil, func(core.AgentEvent) {})
	require.NoError(t, err)
	requests := script.requestBodies()
	require.Len(t, requests, 1)
	system := adaptiveWireRequest(t, requests[0]).Messages[0].Content
	for _, want := range []string{"explicit global constraint", "authorized root constraint", "nested workspace constraint", "Current working directory: " + canonicalCwd} {
		require.Contains(t, system, want)
	}
	require.NotContains(t, system, "outside parent guidance")
	require.Less(t, strings.Index(system, "explicit global constraint"), strings.Index(system, "authorized root constraint"))
	require.Less(t, strings.Index(system, "authorized root constraint"), strings.Index(system, "nested workspace constraint"))

	_, _, check, err := state.managedChildProjectPrompt(t.Context(), task, "model", nil)
	require.NoError(t, err)
	require.NoError(t, check(t.Context()))
	require.NoError(t, os.WriteFile(global, []byte("updated global constraint"), 0o600))
	require.ErrorContains(t, check(t.Context()), "project instructions or Git branch changed")
	_, prefix, _, err := state.managedChildProjectPrompt(t.Context(), task, "model", nil)
	require.NoError(t, err)
	require.Contains(t, prefix, "updated global constraint")
	require.NotContains(t, prefix, "explicit global constraint")

	// The nested Git repo supplies branch identity. It cannot narrow away
	// the durable root's instructions or expand the trusted directory scope.
	head := filepath.Join(cwd, ".git", "HEAD")
	require.NoError(t, os.Mkdir(filepath.Dir(head), 0o700))
	require.NoError(t, os.WriteFile(head, []byte("ref: refs/heads/main\n"), 0o600))
	_, prefix, checkNestedHead, err := state.managedChildProjectPrompt(t.Context(), task, "model", nil)
	require.NoError(t, err)
	require.Contains(t, prefix, "authorized root constraint")
	require.NotContains(t, prefix, "outside parent guidance")
	require.NoError(t, os.WriteFile(head, []byte("ref: refs/heads/other\n"), 0o600))
	require.ErrorContains(t, checkNestedHead(t.Context()), "project instructions or Git branch changed")

	t.Chdir(parent)
	_, _, _, err = state.managedChildProjectPrompt(t.Context(), task, "model", nil)
	require.ErrorContains(t, err, "outside the durable workspace")
}

func TestManagedProjectPromptRejectsUntrustedGlobalDirectoryAndBoundsAuthorizedFiles(t *testing.T) {
	home := useManagedTestHome(t)
	workspace := t.TempDir()
	t.Chdir(workspace)
	untrusted := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(untrusted, "AGENTS.md"), []byte("outside global directory"), 0o600))
	configDir := filepath.Join(home, ".go-cli")
	require.NoError(t, os.Symlink(untrusted, configDir))
	state := &assembleState{}
	_, prefix, _, err := state.managedChildProjectPrompt(t.Context(), core.SubAgentConfig{}, "model", nil)
	require.NoError(t, err)
	require.NotContains(t, prefix, "outside global directory")

	require.NoError(t, os.Remove(configDir))
	require.NoError(t, os.Mkdir(configDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "AGENTS.md"), []byte(strings.Repeat("g", maxManagedProjectBytes/2)), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(workspace, "AGENTS.md"), []byte(strings.Repeat("w", maxManagedProjectBytes/2)), 0o600))
	_, _, _, err = state.managedChildProjectPrompt(t.Context(), core.SubAgentConfig{}, "model", nil)
	require.ErrorContains(t, err, "context limit")
}
