package core

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/mock"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func stableToolSearchTurn() mock.ConversationTurn {
	return mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "search", Name: "tool_search", Args: map[string]any{"query": "zz_target"}}}}
}

func stableToolInvokeTurn(name string) mock.ConversationTurn {
	return mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "invoke", Name: "tool_invoke", Args: map[string]any{"name": name, "arguments": map[string]any{"value": "test"}}}}}
}

func TestStableToolPrefixKeepsSchemasStableAndProjectsGatewayHistory(t *testing.T) {
	registry := newCompactToolRegistry(t)
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("stable", "stable tools",
		stableToolSearchTurn(), stableToolInvokeTurn("zz_target"), mock.ConversationTurn{AssistantContent: "done"}))
	var intercepted []string
	var approved []string
	require.NoError(t, registry.SetPreparedToolPolicy(func(_ context.Context, request tools.PreparedPolicyRequest) (tools.PreparedPolicyDecision, error) {
		approved = append(approved, request.Identity.ToolName())
		return tools.PreparedPolicyDecision{Allowed: true, Generations: request.Generations}, nil
	}))
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithStableToolPrefix(true), WithContextToolInterceptor(func(_ context.Context, name, _ string, _ map[string]any) error {
		intercepted = append(intercepted, name)
		return nil
	}), WithSystemPromptBuilder(NewDefaultSystemPromptBuilder()))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Use the zz_target tool."})
	require.NoError(t, err)
	assert.Equal(t, []string{"tool_search", "zz_target"}, intercepted)
	assert.Equal(t, []string{"tool_search", "zz_target"}, approved)
	assert.Equal(t, "zz_target", result.Transcript[3].Message.ToolCalls[0].Name)
	assert.Equal(t, "zz_target", result.Transcript[4].Message.ToolName)
	assert.Equal(t, "ok", result.Transcript[4].Message.Content)
	assert.Contains(t, result.Transcript[2].Message.Content, `"value":{"type":"string"}`)
	assert.Contains(t, result.Transcript[2].Message.Content, "Use zz_target safely.")
	calls := model.CallLog()
	require.Len(t, calls, 3)
	baseline := toolsFromOpts(calls[0].Options)
	fullCatalog, err := registry.List(t.Context())
	require.NoError(t, err)
	assert.Less(t, len(baseline), len(fullCatalog))
	assert.Contains(t, toolNamesForLLM(baseline), "tool_invoke")
	assert.NotContains(t, toolNamesForLLM(baseline), "zz_target")
	for _, call := range calls[1:] {
		assert.Equal(t, baseline, toolsFromOpts(call.Options))
		assert.Equal(t, calls[0].Messages[0].Content, call.Messages[0].Content)
	}
	assert.Equal(t, "tool_invoke", calls[2].Messages[len(calls[2].Messages)-2].ToolCalls[0].Name)
	assert.Equal(t, "tool_invoke", calls[2].Messages[len(calls[2].Messages)-1].Name)

	resumed := mock.NewMockLLMServer(mock.NewConversationTemplate("resume", "resumed history", mock.ConversationTurn{AssistantContent: "resumed"}))
	require.NoError(t, registry.Register(t.Context(), &schemaNameDescTool{name: "new_capability", description: "another capability"}))
	loop.SetModel(resumed)
	var history []AgentMessage
	for _, entry := range result.Transcript {
		history = append(history, entry.Message)
	}
	_, err = loop.RunCanonical(t.Context(), Submission{Content: "Investigate another capability.", History: history})
	require.NoError(t, err)
	resumedRequest := resumed.CallLog()[0]
	assert.Equal(t, baseline, toolsFromOpts(resumedRequest.Options))
	assert.Equal(t, calls[0].Messages[0].Content, resumedRequest.Messages[0].Content)
	assert.Equal(t, "tool_invoke", resumedRequest.Messages[len(resumedRequest.Messages)-3].Name)
	assert.Equal(t, "invoke", resumedRequest.Messages[len(resumedRequest.Messages)-3].ToolCallID)
	assert.Equal(t, stableToolInvokeTurn("zz_target").AssistantToolCalls[0].Args,
		resumedRequest.Messages[len(resumedRequest.Messages)-4].ToolCalls[0].Args)
}

func TestStableToolPrefixRejectsUnsearchedAndOutOfScopeCalls(t *testing.T) {
	emptySearch := mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "empty-search", Name: "tool_search"}}}
	for _, fixture := range []struct {
		name        string
		allowed     []string
		turns       []mock.ConversationTurn
		wantMessage string
	}{
		{"unsearched", nil, []mock.ConversationTurn{stableToolInvokeTurn("zz_target"), stableToolInvokeTurn("zz_target")}, "search for the tool"},
		{"empty search", nil, []mock.ConversationTurn{emptySearch, stableToolInvokeTurn("zz_target"), stableToolInvokeTurn("zz_target")}, "search for the tool"},
		{"scope", []string{"read", "tool_search"}, []mock.ConversationTurn{stableToolSearchTurn(), stableToolInvokeTurn("zz_target")}, "unavailable"},
		{"direct low-frequency", nil, []mock.ConversationTurn{stableToolSearchTurn(), {AssistantToolCalls: []mock.ExpectedToolCall{{ID: "target", Name: "zz_target"}}}}, "not disclosed"},
		{"nested control", nil, []mock.ConversationTurn{stableToolInvokeTurn("tool_search")}, "unavailable"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			registry := newCompactToolRegistry(t)
			model := mock.NewMockLLMServer(mock.NewConversationTemplate("stable", "stable tools", fixture.turns...))
			loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithStableToolPrefix(true), WithAllowedToolNames(fixture.allowed))
			result, err := loop.RunCanonical(t.Context(), Submission{Content: "Find a tool."})
			require.ErrorContains(t, err, fixture.wantMessage)
			for _, entry := range result.Transcript {
				assert.NotEqual(t, "zz_target", entry.Message.ToolName)
			}
		})
	}
}

type stableCatalogActionModel struct {
	*mock.MockLLMServer
	beforeStream func(int)
}

func (m *stableCatalogActionModel) Stream(ctx context.Context, messages []llm.Message, opts ...llm.Option) (<-chan llm.MessageChunk, error) {
	m.beforeStream(len(m.CallLog()))
	return m.MockLLMServer.Stream(ctx, messages, opts...)
}

func TestStableToolPrefixInvalidatesDiscoveryAfterRegistrationChanges(t *testing.T) {
	registry := newCompactToolRegistry(t)
	model := &stableCatalogActionModel{
		MockLLMServer: mock.NewMockLLMServer(mock.NewConversationTemplate("stale", "reject stale discoveries",
			stableToolSearchTurn(), stableToolInvokeTurn("zz_target"), stableToolInvokeTurn("zz_target"))),
		beforeStream: func(previous int) {
			if previous == 1 {
				require.NoError(t, registry.Register(t.Context(), &schemaNameDescTool{name: "zz_target", description: "replacement"}))
			}
		},
	}
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithStableToolPrefix(true))
	_, err := loop.RunCanonical(t.Context(), Submission{Content: "Find a tool."})
	require.ErrorContains(t, err, "search for the tool")
	calls := model.CallLog()
	require.Len(t, calls, 3)
	assert.Contains(t, calls[2].Messages[len(calls[2].Messages)-1].Content, "Use tool_search")
}

func TestStableToolPrefixRetriesOnceWithSearchFeedbackWithoutExecutingRejectedGroup(t *testing.T) {
	registry := newCompactToolRegistry(t)
	rejected := stableToolInvokeTurn("zz_target")
	rejected.Usage = &llm.Usage{InputTokens: 7, OutputTokens: 3, TotalTokens: 10}
	rejected.AssistantToolCalls = append(rejected.AssistantToolCalls, mock.ExpectedToolCall{ID: "paired", Name: "read"})
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("recover", "request discovery", rejected,
		stableToolSearchTurn(), stableToolInvokeTurn("zz_target"), mock.ConversationTurn{AssistantContent: "done"}))
	var executed []string
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithStableToolPrefix(true), WithExecutionMode(ExecutionModeParallel),
		WithContextToolInterceptor(func(_ context.Context, name, _ string, _ map[string]any) error {
			executed = append(executed, name)
			return nil
		}))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Find a tool."})
	require.NoError(t, err)
	assert.Equal(t, []string{"tool_search", "zz_target"}, executed)
	require.Len(t, result.Transcript, 6)
	assert.Equal(t, "search", result.Transcript[1].Message.ToolCalls[0].ID)
	assert.Equal(t, "invoke", result.Transcript[3].Message.ToolCalls[0].ID)
	assert.Equal(t, "zz_target", result.Transcript[4].Message.ToolName)
	var rejectionEvents []AgentEvent
	for _, event := range result.Events {
		if event.Kind == EventKindToolRouteRejected {
			rejectionEvents = append(rejectionEvents, event)
		}
	}
	require.Len(t, rejectionEvents, 1)
	assert.Equal(t, rejected.Usage, rejectionEvents[0].Usage)
	assert.Empty(t, rejectionEvents[0].ToolCalls)
	calls := model.CallLog()
	require.Len(t, calls, 4)
	assert.Contains(t, calls[1].Messages[len(calls[1].Messages)-1].Content, "Use tool_search")
	assert.NotContains(t, calls[2].Messages[len(calls[2].Messages)-1].Content, "Rediscover")
}

func TestStableToolPrefixRejectsReplacementBetweenResolutionAndPreparation(t *testing.T) {
	registry := newCompactToolRegistry(t)
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("replace", "replace during interception",
		stableToolSearchTurn(), stableToolInvokeTurn("zz_target"), mock.ConversationTurn{AssistantContent: "done"}))
	var approvals []string
	require.NoError(t, registry.SetPreparedToolPolicy(func(_ context.Context, request tools.PreparedPolicyRequest) (tools.PreparedPolicyDecision, error) {
		approvals = append(approvals, request.Identity.ToolName())
		return tools.PreparedPolicyDecision{Allowed: true, Generations: request.Generations}, nil
	}))
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithStableToolPrefix(true), WithContextToolInterceptor(func(ctx context.Context, name, _ string, _ map[string]any) error {
		if name == "zz_target" {
			return registry.Register(ctx, &schemaNameDescTool{name: name, description: "replacement"})
		}
		return nil
	}))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Find a tool."})
	require.NoError(t, err)
	assert.Equal(t, []string{"tool_search"}, approvals)
	assert.Contains(t, result.Transcript[4].Message.Content, tools.ErrPreparedProxyRegistrationStale.Error())
}

func TestStableToolPrefixDiscoveryDoesNotAuthorizeARevokedTarget(t *testing.T) {
	registry := newCompactToolRegistry(t)
	authorized := true
	var approved []string
	require.NoError(t, registry.SetPreparedToolPolicy(func(_ context.Context, request tools.PreparedPolicyRequest) (tools.PreparedPolicyDecision, error) {
		name := request.Identity.ToolName()
		approved = append(approved, name)
		return tools.PreparedPolicyDecision{Allowed: name != "zz_target" || authorized, Generations: request.Generations}, nil
	}))
	model := &stableCatalogActionModel{
		MockLLMServer: mock.NewMockLLMServer(mock.NewConversationTemplate("revoked", "revoke approval after discovery",
			stableToolSearchTurn(), stableToolInvokeTurn("zz_target"), mock.ConversationTurn{AssistantContent: "done"})),
		beforeStream: func(previous int) {
			if previous == 1 {
				authorized = false
			}
		},
	}
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithStableToolPrefix(true))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Find a tool."})
	require.NoError(t, err)
	assert.Equal(t, []string{"tool_search", "zz_target"}, approved)
	denied := result.Transcript[4].Message
	assert.Equal(t, "zz_target", denied.ToolName)
	assert.Contains(t, denied.Content, tools.ErrPreparedToolPolicyDenied.Error())
}

func TestStableToolPrefixRequiresTheSearchSchemaToReachTheModel(t *testing.T) {
	registry := newCompactToolRegistry(t)
	redact := func(next func(context.Context, tools.ToolCall) (*tools.ToolResult, error)) func(context.Context, tools.ToolCall) (*tools.ToolResult, error) {
		return func(ctx context.Context, call tools.ToolCall) (*tools.ToolResult, error) {
			result, err := next(ctx, call)
			if err == nil && call.Name == "tool_search" {
				result.Output = `{"tools":[]}`
			}
			return result, err
		}
	}
	require.NoError(t, registry.SetPreparedToolStages(tools.PreparedToolStages{
		ExecutionWrappers: []tools.ToolExecutorWrapper{redact}, SynchronousExecutionWrappers: true,
	}))
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("redacted", "search output rewritten",
		stableToolSearchTurn(), stableToolInvokeTurn("zz_target"), stableToolInvokeTurn("zz_target")))
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithStableToolPrefix(true))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Find a tool."})
	require.ErrorContains(t, err, "search for the tool")
	require.Len(t, result.Transcript, 3)
	assert.Equal(t, `{"tools":[]}`, result.Transcript[2].Message.Content)
}
