//go:build darwin || linux

package core_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/core"
	"github.com/pengjunchen/go-cli/internal/mock"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestVerificationEvidenceDurableCompileFailureAndRecovery(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	const workspace = "verification-compile"
	_, prepared, sink := prepareRunCommitSession(t, root, workspace, "compile and repair")
	t.Cleanup(func() { assert.NoError(t, prepared.Close()) })
	require.NoError(t, os.WriteFile(filepath.Join(root, "Makefile"), []byte("build:\n\tgo tool compile -o verified.o verification.go\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "verification.go"), []byte("package verification\nvar Value = missingSymbol\n"), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	base := tools.NewDefaultToolRegistry().(*tools.DefaultToolRegistry) //nolint:errcheck
	deferred := tools.NewDeferredToolRegistryAdapter(base)
	require.NoError(t, tools.RegisterDefaults(ctx, deferred,
		tools.WithRegisteredBuiltinWhitelist([]string{"bash"}),
		tools.WithRegisteredBashSandbox(tools.AllowAllSandbox{}),
	))
	registry := tools.NewMiddlewareToolRegistry(deferred)
	require.NoError(t, registry.SetPreparedToolPolicy(func(_ context.Context, request tools.PreparedPolicyRequest) (tools.PreparedPolicyDecision, error) {
		return tools.PreparedPolicyDecision{Allowed: true, Generations: request.Generations}, nil
	}))
	require.NoError(t, registry.SetPreparedToolStages(tools.PreparedToolStages{}))
	enter := "cd '" + strings.ReplaceAll(root, "'", "'\\''") + "' && "
	command := func(id, command string) mock.ConversationTurn {
		return mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{
			ID: id, Name: "bash", Args: map[string]any{"command": enter + command},
		}}}
	}
	const premature = "The compiler found no errors."
	const final = "The source was fixed and the build passed."
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("verification", "compile and repair",
		command("compile-first", "make build"),
		mock.ConversationTurn{AssistantContent: premature},
		command("repair", "printf 'package verification\nvar Value = 1\n' > verification.go"),
		command("compile-second", "make build"),
		mock.ConversationTurn{AssistantContent: final},
	))
	agent := core.NewAgentImpl("verification", core.NewLoopAgent(core.WithLLM(model), core.WithTools(registry)))
	harness := core.NewHarnessImpl(agent, core.WithHarnessEventBus(core.NewMemoryEventBus()))
	stream, err := harness.Submit(core.WithRunCommit(ctx, sink, core.RunCommitBinding{SessionID: prepared.View().SessionID, WorkspaceID: workspace}), "Compile, fix any errors, then rerun the build.")
	require.NoError(t, err)
	events := <-collectAgentEvents(stream)
	result, err := stream.Result()
	require.NoError(t, err)
	require.Equal(t, final, result.Content)
	require.Equal(t, 5, model.CallCount())
	require.FileExists(t, filepath.Join(root, "verified.o"))
	var visibleFinal, diagnostic bool
	for _, event := range events {
		assert.NotContains(t, event.Content, premature)
		if event.Kind == "message" && !event.Incremental && event.Content == final {
			assert.Equal(t, core.VerificationPassed, event.VerificationStatus)
			visibleFinal = true
		}
		if event.Kind == "tool_result" && event.ToolCallID == "compile-first" {
			assert.Equal(t, core.ReceiptOutcomeError, event.ReceiptOutcome)
			assert.Contains(t, event.Content, "undefined: missingSymbol")
			diagnostic = true
		}
	}
	assert.True(t, visibleFinal)
	assert.True(t, diagnostic)
	snapshot, err := prepared.Snapshot()
	require.NoError(t, err)
	for _, row := range snapshot.DurableEntries {
		assert.NotContains(t, row.Content, premature)
		assert.NotContains(t, row.Content, "Runtime verification evidence for this turn")
	}
}
