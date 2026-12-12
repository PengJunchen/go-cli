package cli

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/config"
	"github.com/pengjunchen/go-cli/internal/core"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/mock"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestStableToolPrefixMaterializesAlreadyConnectedMCPDefinitions(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("stable=%t", enabled), func(t *testing.T) {
			peer := newMCPGenerationPeer(t, []string{"lookup"}, "mock MCP result", false, false, false)
			_, _, _, cfg := setupMCPGenerationProject(t, []byte(fmt.Sprintf(`{"servers":[{"name":"generation-server","url":%q}]}`, peer.server.URL)))
			cfg.Runtime.StableToolPrefix = &enabled
			deferred := tools.NewDeferredToolRegistryAdapter(tools.NewDefaultToolRegistry())
			owner := &assemblyMCPResources{}
			t.Cleanup(func() { assert.NoError(t, owner.closeClients(context.Background())) })
			require.NoError(t, registerMCPSourceWithReload(t.Context(), cfg, deferred, owner, false))
			registry := newMCPGenerationPreparedRegistry(t, deferred)
			definitions, err := registry.List(t.Context())
			require.NoError(t, err)
			require.Len(t, definitions, 1)
			assert.Equal(t, "mcp__generation-server__lookup", definitions[0].Name())
			assert.Equal(t, enabled, tools.IsDiscoverableToolDefinition(definitions[0]))
			assert.Zero(t, peer.calls.Load(), "publishing the schema must not call the remote tool")
		})
	}
}

func TestStableToolPrefixReloadRequiresItsAssemblyMode(t *testing.T) {
	var defaultConfig, legacyConfig, stableConfig config.Config
	legacy, stable := false, true
	legacyConfig.Runtime.StableToolPrefix = &legacy
	stableConfig.Runtime.StableToolPrefix = &stable
	assert.False(t, coldConfigurationChanged(&defaultConfig, &legacyConfig))
	assert.True(t, coldConfigurationChanged(&legacyConfig, &stableConfig))
	assert.True(t, coldConfigurationChanged(&stableConfig, &legacyConfig))
}

func TestStableToolPrefixLazyMCPActivationKeepsTheSameToolSchemas(t *testing.T) {
	peer := newMCPGenerationPeer(t, []string{"lookup"}, "mock MCP result", false, false, false)
	_, _, _, cfg := setupMCPGenerationProject(t, []byte(fmt.Sprintf(`{"servers":[{"name":"lazy","url":%q}]}`, peer.server.URL)))
	stable := true
	cfg.Runtime.StableToolPrefix = &stable
	cfg.MCP.Loading = "lazy"
	cfg.Provider = newAssembleTestConfig(t).Provider
	assembly, err := AssembleAgent(t.Context(), cfg, "openai", "test-model", io.Discard, WithApproveMode(ApproveAuto))
	require.NoError(t, err)
	t.Cleanup(assembly.Cleanup)
	assert.Zero(t, peer.requests.Load())

	const target = "mcp__lazy__lookup"
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("stable-lazy-mcp", "progressive capability registration",
		mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "activate", Name: "mcp_discover", Args: map[string]any{"server": "lazy"}}}},
		mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "search", Name: "tool_search", Args: map[string]any{"query": target}}}},
		mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "invoke", Name: "tool_invoke", Args: map[string]any{"name": target, "arguments": map[string]any{}}}}},
		mock.ConversationTurn{AssistantContent: "done"},
	))
	assembly.LoopAgent.SetModel(model)
	runCtx, lease, err := assembly.dynamicRuntime.AcquireRun(t.Context())
	require.NoError(t, err)
	t.Cleanup(lease.Release)
	result, err := assembly.LoopAgent.RunCanonical(runCtx, core.Submission{Content: "Look it up"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, peer.calls.Load())
	assert.Equal(t, target, result.Transcript[6].Message.ToolName)
	require.Contains(t, result.Transcript[4].Message.Content, target)
	requests := model.CallLog()
	require.Len(t, requests, 4)
	baseline, err := llm.MaterializeGenerationOptions(requests[0].Options...)
	require.NoError(t, err)
	for _, request := range requests[1:] {
		options, err := llm.MaterializeGenerationOptions(request.Options...)
		require.NoError(t, err)
		assert.Equal(t, baseline.Tools, options.Tools)
		assert.Equal(t, requests[0].Messages[0].Content, request.Messages[0].Content)
	}
	for _, definition := range baseline.Tools {
		assert.NotEqual(t, target, definition.Name)
	}
}
