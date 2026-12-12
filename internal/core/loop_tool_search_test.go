package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/compaction"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/mock"
	"github.com/pengjunchen/go-cli/internal/tools"
)

// nameDescTool is a minimal ToolDefinition with configurable name and
// description, used to populate tool registries in dynamic filtering tests.
type nameDescTool struct {
	name        string
	description string
}

func (t *nameDescTool) Name() string        { return t.name }
func (t *nameDescTool) Description() string { return t.description }
func (t *nameDescTool) Execute(_ context.Context, _ tools.ToolCall) (*tools.ToolResult, error) {
	return &tools.ToolResult{Output: "ok"}, nil
}

var _ tools.ToolDefinition = (*nameDescTool)(nil)

// topToolsProxy models a non-concrete ToolSearch wrapper that preserves the
// ranked-search capability without exposing the concrete ToolSearchTool type.
type topToolsProxy struct {
	tools.ToolDefinition
	provider tools.TopToolsProvider
}

var _ tools.TopToolsProvider = (*topToolsProxy)(nil)

func (p *topToolsProxy) TopTools(ctx context.Context, query string, k int) ([]tools.ToolDefinition, error) {
	return p.provider.TopTools(ctx, query, k)
}

type topToolsProxyRegistry struct {
	tools.ToolRegistry
}

func (r *topToolsProxyRegistry) List(ctx context.Context) ([]tools.ToolDefinition, error) {
	defs, err := r.ToolRegistry.List(ctx)
	if err != nil {
		return nil, err
	}
	for i, def := range defs {
		provider, ok := def.(tools.TopToolsProvider)
		if ok {
			defs[i] = &topToolsProxy{ToolDefinition: def, provider: provider}
		}
	}
	return defs, nil
}

// toolsFromOpts extracts the tool definitions from LLM generation options.
func toolsFromOpts(opts []llm.Option) []llm.ToolDefinition {
	var genOpts llm.GenerationOptions
	for _, opt := range opts {
		opt(&genOpts)
	}
	return genOpts.Tools
}

func TestDynamicToolInjection(t *testing.T) {
	reg := tools.NewDefaultToolRegistry()

	// Register 20 tools with varied names/descriptions.
	for i := 0; i < 20; i++ {
		require.NoError(t, reg.Register(context.Background(), &nameDescTool{
			name:        fmt.Sprintf("tool_%d", i),
			description: fmt.Sprintf("performs operation %d on data", i),
		}))
	}

	// Register a ToolSearchTool so the loop can use it for filtering.
	searchTool := tools.NewToolSearchTool(reg)
	require.NoError(t, reg.Register(context.Background(), searchTool))

	// Mock LLM that returns a single turn (no tool calls).
	model := mock.NewMockLLMServer(mock.NewConversationTemplate(
		"L-DS", "dynamic-search",
		mock.ConversationTurn{AssistantContent: "done"},
	))

	loop := NewLoopAgent(WithLLM(model), WithTools(reg))
	loop.WithToolSearchThreshold(5) // 21 tools > 5, filtering kicks in.

	_, err := loop.Run(context.Background(), Submission{Content: "use tool_3"})
	require.NoError(t, err)

	callLog := model.CallLog()
	require.NotEmpty(t, callLog)

	passedTools := toolsFromOpts(callLog[0].Options)
	assert.LessOrEqual(t, len(passedTools), 5, "should pass at most threshold tools")

	// The most relevant tool (tool_3) should be in the filtered set.
	var names []string
	for _, td := range passedTools {
		names = append(names, td.Name)
	}
	assert.Contains(t, names, "tool_3")
}

func TestDynamicToolFilteringUsesTopToolsProviderProxy(t *testing.T) {
	reg := tools.NewDefaultToolRegistry()
	for i := 0; i < 20; i++ {
		require.NoError(t, reg.Register(context.Background(), &nameDescTool{
			name:        fmt.Sprintf("tool_%d", i),
			description: fmt.Sprintf("performs operation %d on data", i),
		}))
	}
	searchTool := tools.NewToolSearchTool(reg)
	require.NoError(t, reg.Register(context.Background(), searchTool))

	model := mock.NewMockLLMServer(mock.NewConversationTemplate(
		"L-DSP", "dynamic-search-proxy",
		mock.ConversationTurn{AssistantContent: "done"},
	))
	loop := NewLoopAgent(WithLLM(model), WithTools(&topToolsProxyRegistry{ToolRegistry: reg}))
	loop.WithToolSearchThreshold(5)

	_, err := loop.Run(context.Background(), Submission{Content: "use tool_3"})
	require.NoError(t, err)

	callLog := model.CallLog()
	require.NotEmpty(t, callLog)
	passedTools := toolsFromOpts(callLog[0].Options)
	assert.LessOrEqual(t, len(passedTools), 5, "proxy capability should preserve dynamic filtering")

	var names []string
	for _, td := range passedTools {
		names = append(names, td.Name)
	}
	assert.Contains(t, names, "tool_3")
}

func TestBelowThresholdNoSearch(t *testing.T) {
	reg := tools.NewDefaultToolRegistry()

	// Register just 3 tools (below threshold).
	for i := 0; i < 3; i++ {
		require.NoError(t, reg.Register(context.Background(), &nameDescTool{
			name:        fmt.Sprintf("tool_%d", i),
			description: fmt.Sprintf("performs operation %d", i),
		}))
	}

	searchTool := tools.NewToolSearchTool(reg)
	require.NoError(t, reg.Register(context.Background(), searchTool))

	model := mock.NewMockLLMServer(mock.NewConversationTemplate(
		"L-BT", "below-threshold",
		mock.ConversationTurn{AssistantContent: "done"},
	))

	loop := NewLoopAgent(WithLLM(model), WithTools(reg))
	loop.WithToolSearchThreshold(10) // 4 tools < 10, no filtering.

	_, err := loop.Run(context.Background(), Submission{Content: "use tool_1"})
	require.NoError(t, err)

	callLog := model.CallLog()
	require.NotEmpty(t, callLog)

	passedTools := toolsFromOpts(callLog[0].Options)
	// All 4 tools should be passed (no filtering).
	assert.Len(t, passedTools, 4)
}

func TestCompactToolVisibilityPinsEssentialsPromotionsAndRankedFill(t *testing.T) {
	disclosure := toolDisclosure{limit: compactToolVisibilityLimit, pinned: compactToolEssentialNames}
	essentialNames := []string{"read", "write", "edit", "bash", "grep", "find", "ls", "tool_search", "dispatch_subagent", "process_session"}
	catalog := make([]tools.ToolDefinition, 0, 16)
	byName := make(map[string]tools.ToolDefinition)
	for _, name := range essentialNames {
		definition := &nameDescTool{name: name, description: "essential " + name}
		catalog = append(catalog, definition)
		byName[name] = definition
	}
	for _, name := range []string{"promoted_old", "promoted_new", "ranked_a", "ranked_b", "ranked_c"} {
		definition := &nameDescTool{name: name, description: "available " + name}
		catalog = append(catalog, definition)
		byName[name] = definition
	}

	ranked := []tools.ToolDefinition{byName["ranked_a"], byName["ranked_b"], byName["ranked_c"]}
	selected := disclosure.selectDefinitions(ranked, catalog, []string{"promoted_old", "promoted_new"})
	require.Len(t, selected, compactToolVisibilityLimit)
	assert.Equal(t, essentialNames, toolDefinitionNames(selected[:len(essentialNames)]), "essential order is stable")
	assert.Equal(t, []string{"promoted_new", "promoted_old"}, toolDefinitionNames(selected[len(essentialNames):]), "newest successful search promotions take the remaining slots")
	for _, definition := range selected {
		assert.Same(t, byName[definition.Name()], definition, "selection must reuse the current authoritative definition")
	}

	delete(byName, "process_session")
	catalog = catalog[:0]
	for _, name := range essentialNames[:len(essentialNames)-1] {
		catalog = append(catalog, byName[name])
	}
	for _, name := range []string{"promoted_new", "ranked_a", "ranked_b", "ranked_c"} {
		catalog = append(catalog, byName[name])
	}
	selected = disclosure.selectDefinitions(ranked, catalog, []string{"promoted_new"})
	require.Len(t, selected, compactToolVisibilityLimit)
	assert.Equal(t, essentialNames[:len(essentialNames)-1], toolDefinitionNames(selected[:len(essentialNames)-1]))
	assert.Equal(t, []string{"promoted_new", "ranked_a", "ranked_b"}, toolDefinitionNames(selected[len(essentialNames)-1:]))
}

func TestCompactToolPromotionStateInvalidatesAndStaysBoundedAcrossLongRuns(t *testing.T) {
	disclosure := toolDisclosure{limit: compactToolVisibilityLimit, pinned: compactToolEssentialNames}
	catalog := []tools.ToolDefinition{
		&nameDescTool{name: "read"}, &nameDescTool{name: "write"}, &nameDescTool{name: "edit"},
		&nameDescTool{name: "bash"}, &nameDescTool{name: "grep"}, &nameDescTool{name: "find"},
		&nameDescTool{name: "ls"}, &nameDescTool{name: "tool_search"}, &nameDescTool{name: "dispatch_subagent"},
	}
	for index := 0; index < 100; index++ {
		catalog = append(catalog, &nameDescTool{name: fmt.Sprintf("result_%03d", index)})
	}
	state := &toolSearchPromotionState{}
	state.beginRun("run-a", 7, 0, "inspect project")
	for index := 0; index < 100; index++ {
		name := fmt.Sprintf("result_%03d", index)
		state.promote([]string{name}, nil, maxCompactToolPromotions, disclosure)
		selected := disclosure.selectDefinitions(catalog[9:12], catalog, state.snapshot())
		assert.LessOrEqual(t, len(selected), compactToolVisibilityLimit)
		assert.LessOrEqual(t, len(state.snapshot()), maxCompactToolPromotions, disclosure)
		assert.Contains(t, toolDefinitionNames(selected), name, "the newest completed search remains visible")
	}
	assert.Equal(t, []string{"result_097", "result_098", "result_099"}, state.snapshot(), "long runs evict the oldest promoted names")

	state.beginRun("run-a", 7, 1, "inspect project")
	assert.Empty(t, state.snapshot(), "new user input clears prior promotions even when the text is unchanged")
	state.promote([]string{"result_000"}, nil, maxCompactToolPromotions, disclosure)
	state.beginRun("run-a", 8, 1, "inspect project")
	assert.Empty(t, state.snapshot(), "catalog generation change clears prior promotions")
	state.promote([]string{"result_001"}, nil, maxCompactToolPromotions, disclosure)
	state.beginRun("run-b", 8, 1, "inspect project")
	assert.Empty(t, state.snapshot(), "a new run cannot inherit promoted schemas")
}

func TestCompactToolPromotionNoticeNamesOnlySchemasThatFitAfterTenEssentials(t *testing.T) {
	disclosure := toolDisclosure{limit: compactToolVisibilityLimit, pinned: compactToolEssentialNames}
	state := &toolSearchPromotionState{}
	state.beginRun("run-a", 1, 0, "inspect")
	visible := []tools.ToolDefinition{
		&nameDescTool{name: "read"}, &nameDescTool{name: "write"}, &nameDescTool{name: "edit"},
		&nameDescTool{name: "bash"}, &nameDescTool{name: "grep"}, &nameDescTool{name: "find"},
		&nameDescTool{name: "ls"}, &nameDescTool{name: "tool_search"}, &nameDescTool{name: "dispatch_subagent"},
		&nameDescTool{name: "process_session"},
	}
	notice := state.promote([]string{"result_001", "result_002", "result_003"}, visible, compactToolVisibilityLimit, disclosure)
	assert.Contains(t, notice, "result_002, result_003")
	assert.NotContains(t, notice, "result_001")
	assert.Equal(t, []string{"result_002", "result_003"}, state.snapshot())

	catalog := append(append([]tools.ToolDefinition(nil), visible...),
		&nameDescTool{name: "result_001"}, &nameDescTool{name: "result_002"}, &nameDescTool{name: "result_003"})
	selected := disclosure.selectDefinitions(nil, catalog, state.snapshot())
	assert.Len(t, selected, compactToolVisibilityLimit)
	assert.NotContains(t, toolDefinitionNames(selected), "result_001")
	assert.Contains(t, toolDefinitionNames(selected), "result_002")
	assert.Contains(t, toolDefinitionNames(selected), "result_003")
}

func toolDefinitionNames(definitions []tools.ToolDefinition) []string {
	names := make([]string, len(definitions))
	for index, definition := range definitions {
		names[index] = definition.Name()
	}
	return names
}

type schemaNameDescTool struct {
	name        string
	description string
}

func (t *schemaNameDescTool) Name() string        { return t.name }
func (t *schemaNameDescTool) Description() string { return t.description }
func (t *schemaNameDescTool) Parameters() any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"value": map[string]any{"type": "string"},
		},
		"additionalProperties": false,
	}
}
func (t *schemaNameDescTool) PromptGuidelines() []string {
	return []string{"Use " + t.name + " safely."}
}
func (t *schemaNameDescTool) Execute(context.Context, tools.ToolCall) (*tools.ToolResult, error) {
	return &tools.ToolResult{Output: "ok"}, nil
}

func newCompactToolRegistry(t *testing.T) *tools.MiddlewareToolRegistry {
	t.Helper()
	ctx := context.Background()
	base := tools.NewDefaultToolRegistry().(*tools.DefaultToolRegistry) //nolint:errcheck
	registry := tools.NewMiddlewareToolRegistry(base)
	require.NoError(t, registry.SetPreparedToolStages(tools.PreparedToolStages{}))
	require.NoError(t, registry.SetPreparedToolPolicy(func(_ context.Context, request tools.PreparedPolicyRequest) (tools.PreparedPolicyDecision, error) {
		return tools.PreparedPolicyDecision{Allowed: true, Generations: request.Generations}, nil
	}))
	for _, name := range []string{"read", "write", "edit", "bash", "grep", "find", "ls", "dispatch_subagent"} {
		require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: name, description: "essential " + name}))
	}
	for index := 0; index < 24; index++ {
		name := fmt.Sprintf("a_extra_%02d", index)
		require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: name, description: "unrelated fixture capability"}))
	}
	require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: "zz_target", description: "needle_target exact match capability"}))
	require.NoError(t, registry.RegisterTrustedControl(ctx, tools.NewToolSearchTool(registry)))
	return registry
}

func TestCompactToolSearchPromotesExactTrustedResultAndItsGuideline(t *testing.T) {
	ctx := context.Background()
	registry := newCompactToolRegistry(t)
	model := mock.NewMockLLMServer(mock.NewConversationTemplate(
		"compact-promote", "compact tool promotion",
		mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "search-target", Name: "tool_search", Args: map[string]any{"query": "needle_target"}}}},
		mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "invoke-target", Name: "zz_target", Args: map[string]any{"value": "ok"}}}},
		mock.ConversationTurn{AssistantContent: "done"},
	))
	loop := NewLoopAgent(
		WithLLM(model), WithTools(registry), WithMaxIterations(20),
		WithSystemPromptBuilder(NewDefaultSystemPromptBuilder()),
		WithPreferredTools([]string{"a_extra_20", "a_extra_21", "a_extra_22"}),
	).WithToolSearchThreshold(compactToolVisibilityLimit).WithCompactToolVisibility(true)

	events, err := loop.Run(ctx, Submission{Content: "perform generic work"})
	require.NoError(t, err)
	var toolResults []string
	for _, event := range events {
		if event.Kind == "tool_result" {
			toolResults = append(toolResults, event.Content)
		}
	}
	require.NotEmpty(t, toolResults)
	assert.Contains(t, toolResults[0], "Tool schema(s) available in the next request: zz_target.")
	calls := model.CallLog()
	require.Len(t, calls, 3)
	first := toolsFromOpts(calls[0].Options)
	second := toolsFromOpts(calls[1].Options)
	assert.Len(t, first, compactToolVisibilityLimit)
	assert.NotContains(t, toolNamesForLLM(first), "zz_target", "unsearched schemas stay hidden")
	assert.Contains(t, toolNamesForLLM(first), "a_extra_22", "configured preferences use available seats")
	assert.Len(t, second, compactToolVisibilityLimit)
	assert.Contains(t, toolNamesForLLM(second), "zz_target", "a successful trusted search exposes its exact current schema")
	assert.NotContains(t, toolNamesForLLM(second), "a_extra_22", "a preference cannot displace a trusted discovery")
	assert.NotContains(t, calls[0].Messages[0].Content, "Use zz_target safely.")
	assert.Contains(t, calls[1].Messages[0].Content, "Use zz_target safely.", "system-prompt guidelines track the visible schema set")
	target, err := registry.Get(ctx, "zz_target")
	require.NoError(t, err)
	targetParameters, ok := target.(tools.Parameterized)
	require.True(t, ok)
	for _, definition := range second {
		if definition.Name == "zz_target" {
			assert.Equal(t, target.Description(), definition.Description)
			assert.Equal(t, targetParameters.Parameters(), definition.Parameters)
		}
	}
}

func TestDefaultToolSelectionPromotesSearchAndPreservesWireOrder(t *testing.T) {
	ctx := context.Background()
	registry := newCompactToolRegistry(t)
	for index := range 30 {
		name := fmt.Sprintf("a_popular_%02d", index)
		require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: name, description: "perform generic work"}))
	}
	modelForRun := func() *mock.MockLLMServer {
		return mock.NewMockLLMServer(mock.NewConversationTemplate(
			"default-search", "default tool selection",
			mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "search", Name: "tool_search", Args: map[string]any{"query": "needle_target"}}}},
			mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "target", Name: "zz_target", Args: map[string]any{"value": "ok"}}}},
			mock.ConversationTurn{AssistantContent: "done"},
		))
	}
	model := modelForRun()
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithSystemPromptBuilder(NewDefaultSystemPromptBuilder())).WithToolSearchThreshold(30)
	_, err := loop.Run(ctx, Submission{Content: "perform generic work"})
	require.NoError(t, err)
	calls := model.CallLog()
	require.Len(t, calls, 3)
	first := toolsFromOpts(calls[0].Options)
	second := toolsFromOpts(calls[1].Options)
	require.Len(t, first, 30)
	assert.Contains(t, toolNamesForLLM(first), "tool_search")
	assert.NotContains(t, toolNamesForLLM(first), "zz_target")
	assert.NotContains(t, calls[0].Messages[0].Content, "Use zz_target safely.")
	require.Len(t, second, 30)
	assert.Contains(t, toolNamesForLLM(second), "zz_target")
	assert.Contains(t, calls[1].Messages[0].Content, "Use zz_target safely.")
	assert.Equal(t, second, toolsFromOpts(calls[2].Options))
	assert.Equal(t, calls[1].Messages[0].Content, calls[2].Messages[0].Content)

	model = modelForRun()
	loop.SetModel(model)
	_, err = loop.Run(ctx, Submission{Content: "perform generic work"})
	require.NoError(t, err)
	assert.Equal(t, first, toolsFromOpts(model.CallLog()[0].Options), "another run does not inherit previously discovered tools")
}

func TestOrdinaryToolFallbackDoesNotPreferNameLookalikes(t *testing.T) {
	ctx := t.Context()
	registry := newCompactToolRegistry(t)
	require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: tools.ProcessSessionToolName}))
	catalog, err := registry.List(ctx)
	require.NoError(t, err)
	ranked, err := registry.Get(ctx, "a_extra_00")
	require.NoError(t, err)
	disclosure := toolDisclosure{
		limit: 4, pinned: []string{"tool_search"},
		preferred: []string{"zz_target"}, stock: ordinaryStockToolNames,
	}
	selected := disclosure.selectDefinitions([]tools.ToolDefinition{ranked}, catalog, []string{"a_extra_23"})
	require.Equal(t, []string{"tool_search", "a_extra_00", "a_extra_23", "zz_target"}, toolDefinitionNames(selected))
}

type sharedToolSchema struct {
	nameDescTool
	parameters map[string]any
}

func (tool *sharedToolSchema) Parameters() any { return tool.parameters }

func TestToolSchemaCacheIsolatesRegistriesAndRequestOptions(t *testing.T) {
	ctx := t.Context()
	newRegistry := func(marker string) (tools.ToolRegistry, *sharedToolSchema) {
		registry := tools.NewDefaultToolRegistry()
		tool := &sharedToolSchema{
			nameDescTool: nameDescTool{name: "scoped_tool"},
			parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"marker": map[string]any{"type": "string", "const": marker},
				},
			},
		}
		require.NoError(t, registry.Register(ctx, tool))
		return registry, tool
	}
	first, firstTool := newRegistry("initial scope")
	second, _ := newRegistry("second scope")
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("isolated-schema-cache", "schema isolation",
		mock.ConversationTurn{AssistantContent: "first"},
		mock.ConversationTurn{AssistantContent: "second"},
		mock.ConversationTurn{AssistantContent: "third"},
	))
	loop := NewLoopAgent(WithLLM(model), WithTools(first))
	pinned := WithRunGenerationMetadata(ctx, RunGenerationMetadata{GenerationID: "same-revision-name"})
	run := func(registry tools.ToolRegistry) map[string]any {
		t.Helper()
		_, err := loop.Run(WithRunToolRegistry(pinned, registry), Submission{Content: "capture schema"})
		require.NoError(t, err)
		log := model.CallLog()
		definitions := toolsFromOpts(log[len(log)-1].Options)
		require.Len(t, definitions, 1)
		parameters, ok := definitions[0].Parameters.(map[string]any)
		require.True(t, ok)
		properties, ok := parameters["properties"].(map[string]any)
		require.True(t, ok)
		marker, ok := properties["marker"].(map[string]any)
		require.True(t, ok)
		return marker
	}
	firstRequest := run(first)
	require.Equal(t, "initial scope", firstRequest["const"])
	firstRequest["const"] = "changed by request consumer"
	require.Equal(t, "initial scope", firstTool.parameters["properties"].(map[string]any)["marker"].(map[string]any)["const"])
	require.Equal(t, "initial scope", run(first)["const"])
	require.Equal(t, "second scope", run(second)["const"])
}

type mutatingSchemaModel struct {
	llm.BaseChatModel
	t        *testing.T
	prepared []bool
}

func (model *mutatingSchemaModel) ProviderCandidates() []llm.ResolvedCandidateHandle {
	return llm.ProviderCandidatesFromModel(model.BaseChatModel)
}

func (model *mutatingSchemaModel) Stream(ctx context.Context, messages []llm.Message, opts ...llm.Option) (<-chan llm.MessageChunk, error) {
	_, prepared := llm.PreparedRequestPlanFromContext(ctx)
	model.prepared = append(model.prepared, prepared)
	var options llm.GenerationOptions
	var inspected bool
	for _, option := range opts {
		option(&options)
		if inspected || len(options.Tools) == 0 {
			continue
		}
		require.Len(model.t, options.Tools, 1)
		parameters, ok := options.Tools[0].Parameters.(map[string]any)
		require.True(model.t, ok)
		require.Equal(model.t, "object", parameters["type"])
		parameters["type"] = "changed by dispatch consumer"
		inspected = true
	}
	require.True(model.t, inspected, "a dispatch option must expose the tool schema")
	again, ok := toolsFromOpts(opts)[0].Parameters.(map[string]any)
	require.True(model.t, ok)
	require.Equal(model.t, "object", again["type"], "an unrelated application of the options must receive intact schemas")
	return model.BaseChatModel.Stream(ctx, messages, opts...)
}

func TestToolOptionsIsolateLegacyAndResolverContinuations(t *testing.T) {
	for _, resolver := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "resolver"}[resolver], func(t *testing.T) {
			var base llm.BaseChatModel = mock.NewMockLLMServer(mock.NewConversationTemplate("continuation-isolation", "tool schema isolation",
				mock.ConversationTurn{AssistantContent: "partial", FinishReason: "length"},
				mock.ConversationTurn{AssistantContent: " and final", FinishReason: "stop"},
			))
			if resolver {
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					finish, content := "length", "partial"
					if requests.Add(1) > 1 {
						finish, content = "stop", " and final"
					}
					writeSSERecoveryFrame(t, w, fmt.Sprintf(`{"choices":[{"delta":{"content":%q},"finish_reason":%q}]}`, content, finish))
					writeSSERecoveryFrame(t, w, "[DONE]")
				}))
				t.Cleanup(server.Close)
				provider, cleanup := sseRecoveryModel(t, server)
				t.Cleanup(cleanup)
				base = provider
			}
			fixture := &sharedToolSchema{
				nameDescTool: nameDescTool{name: "visible_tool"},
				parameters:   map[string]any{"type": "object"},
			}
			registry := tools.NewDefaultToolRegistry()
			require.NoError(t, registry.Register(t.Context(), fixture))
			model := &mutatingSchemaModel{BaseChatModel: base, t: t}
			loop := NewLoopAgent(WithLLM(model), WithTools(registry))
			loop.SetMidTurnCompaction(nil, nil, compaction.NewHeuristicTokenEstimator(), 10000)
			_, err := loop.Run(t.Context(), Submission{Content: "capture the tools"})
			require.NoError(t, err)
			require.Equal(t, []bool{resolver, false}, model.prepared)
			require.Equal(t, "object", fixture.parameters["type"])
		})
	}
}

func TestRequestPreflightUsesTheRankedPrompt(t *testing.T) {
	for _, test := range []struct {
		name    string
		durable bool
	}{{name: "ordinary"}, {name: "durable", durable: true}} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			registry := tools.NewDefaultToolRegistry()
			require.NoError(t, registry.Register(ctx, &changedGuidelineTool{
				nameDescTool: nameDescTool{name: "first_large"},
				guideline:    strings.Repeat("irrelevant guidance ", 2500),
			}))
			require.NoError(t, registry.Register(ctx, &nameDescTool{name: "ranked_target"}))
			require.NoError(t, registry.Register(ctx, tools.NewToolSearchTool(registry)))
			model := mock.NewMockLLMServer(mock.NewConversationTemplate("projected-prompt", "ranked prompt preflight",
				mock.ConversationTurn{AssistantContent: "done"},
			))
			loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithSystemPromptBuilder(NewDefaultSystemPromptBuilder())).WithToolSearchThreshold(2)
			loop.SetMidTurnCompaction(compaction.NewMidTurnCompact(), compaction.NewTruncatingCompactor(), compaction.NewHeuristicTokenEstimator(), 3000)
			submission := Submission{Type: SubmissionUserMessage, Content: "Use ranked_target."}
			if test.durable {
				sink := &consumerTestSink{}
				owner := newRunOwner(ctx, nil, RunClaim{ID: "ranked-prompt"}, nil)
				owner.ctx = WithRunCommit(owner.ctx, sink, RunCommitBinding{SessionID: "session-1", WorkspaceID: "workspace-1"})
				agent := NewAgentImpl("ranked-prompt", loop)
				_, err := owner.run(time.Second, func(ctx context.Context) (Result, error) {
					return agent.Run(ctx, submission)
				})
				require.NoError(t, err)
				steps, _, _, _ := sink.snapshot()
				require.Equal(t, []string{"input", "terminal"}, steps)
			} else {
				_, err := loop.Run(ctx, submission)
				require.NoError(t, err)
			}
			calls := model.CallLog()
			require.Len(t, calls, 1)
			require.NotContains(t, calls[0].Messages[0].Content, "irrelevant guidance")
			require.ElementsMatch(t, []string{"tool_search", "ranked_target"}, toolNamesForLLM(toolsFromOpts(calls[0].Options)))
		})
	}
}

func TestSearchBatchPromotesInAssistantCallOrder(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	registry := newCompactToolRegistry(t)
	batch := make([]mock.ExpectedToolCall, 4)
	gates := make([]chan struct{}, len(batch))
	callIndices := make(map[string]int, len(batch))
	for index := range batch {
		name := fmt.Sprintf("zz_parallel_%d", index)
		require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: name}))
		batch[index] = mock.ExpectedToolCall{ID: name, Name: "tool_search", Args: map[string]any{"query": name}}
		callIndices[name] = index
		gates[index] = make(chan struct{})
	}
	close(gates[len(gates)-1])
	executionGate := func(next func(context.Context, tools.ToolCall) (*tools.ToolResult, error)) func(context.Context, tools.ToolCall) (*tools.ToolResult, error) {
		return func(ctx context.Context, call tools.ToolCall) (*tools.ToolResult, error) {
			select {
			case <-gates[callIndices[call.ID]]:
				return next(ctx, call)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	require.NoError(t, registry.SetPreparedToolStages(tools.PreparedToolStages{
		ExecutionWrappers: []tools.ToolExecutorWrapper{executionGate}, SynchronousExecutionWrappers: true,
	}))
	completed := make(chan int, len(batch))
	require.NoError(t, registry.SetPreparedToolPolicy(func(_ context.Context, req tools.PreparedPolicyRequest) (tools.PreparedPolicyDecision, error) {
		index := callIndices[req.Call.ToolCall().ID]
		return tools.PreparedPolicyDecision{Allowed: true, Generations: req.Generations, TerminalObserver: func(tools.PreparedTerminalOutcome) error {
			completed <- index
			if index > 0 {
				close(gates[index-1])
			}
			return nil
		}}, nil
	}))
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("parallel-selection", "batch tool discovery",
		mock.ConversationTurn{AssistantToolCalls: batch},
		mock.ConversationTurn{AssistantContent: "done"},
	))
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithExecutionMode(ExecutionModeParallel)).WithToolSearchThreshold(12)
	events, err := loop.Run(ctx, Submission{Content: "perform generic work"})
	require.NoError(t, err)
	require.Len(t, completed, len(batch))
	for index := len(batch) - 1; index >= 0; index-- {
		require.Equal(t, index, <-completed, "the fixture must finish in reverse order")
	}
	calls := model.CallLog()
	require.Len(t, calls, 2)
	names := toolNamesForLLM(toolsFromOpts(calls[1].Options))
	for _, event := range events {
		if event.Kind == "tool_result" && strings.Contains(event.Content, "available in the next request") {
			assert.Contains(t, names, event.ToolCallID, "search receipts may only promise a schema that makes the projection")
		}
	}
	assert.NotContains(t, names, batch[0].ID, "later assistant calls take priority when there are more matches than seats")
	for _, call := range batch[1:] {
		assert.Contains(t, names, call.ID)
	}
}

func TestToolSearchRanksAndListsOnlyTheRestrictedRunCatalog(t *testing.T) {
	ctx := context.Background()
	registry := newCompactToolRegistry(t)
	allowed := []string{"tool_search"}
	for index := range 6 {
		name := fmt.Sprintf("zz_allowed_%02d", index)
		allowed = append(allowed, name)
		require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: name, description: "unrelated fixture capability"}))
	}
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("restricted-search", "restricted tool catalog",
		mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "search", Name: "tool_search", Args: map[string]any{"query": "fixture"}}}},
		mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "denied", Name: "a_extra_00", Args: map[string]any{"value": "no"}}}},
		mock.ConversationTurn{AssistantContent: "done"},
	))
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithAllowedToolNames(allowed),
		WithPreferredTools([]string{"a_extra_00", "zz_allowed_05"})).WithToolSearchThreshold(5)
	events, err := loop.Run(ctx, Submission{Content: "fixture"})
	require.NoError(t, err)
	calls := model.CallLog()
	require.Len(t, calls, 3)
	first := toolNamesForLLM(toolsFromOpts(calls[0].Options))
	require.Len(t, first, 5, "high-scoring entries outside this run must not consume any seats")
	assert.Contains(t, first, "tool_search")
	assert.Contains(t, first, "zz_allowed_05", "preference uses an available seat inside the allowlist")
	for _, name := range first {
		assert.Contains(t, allowed, name)
	}
	var foundSearch, foundDenial bool
	for _, event := range events {
		if event.Kind == "tool_result" && event.ToolCallID == "search" {
			assert.Contains(t, event.Content, "zz_allowed_00")
			assert.NotContains(t, event.Content, "a_extra_")
			foundSearch = true
		}
		if event.Kind == "tool_result" && event.ToolCallID == "denied" {
			assert.True(t, event.IsError)
			assert.Contains(t, event.Content, tools.ErrToolNotFound.Error())
			foundDenial = true
		}
	}
	require.True(t, foundSearch, "missing tool_search result")
	require.True(t, foundDenial, "missing dispatch denial")
}

func TestToolSelectionCombinesSteeringWithTheCurrentTask(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	registry := newCompactToolRegistry(t)
	require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: "zz_correction", description: "correction fixture"}))
	block := &blockingSteerTool{started: make(chan struct{}), release: make(chan struct{})}
	require.NoError(t, registry.Register(ctx, block))
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("steered-search", "steered tool catalog",
		mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "block", Name: "block", Args: map[string]any{}}}},
		mock.ConversationTurn{AssistantContent: "done"},
	))
	steer := make(chan string, 1)
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithSteeringChannel(steer)).WithToolSearchThreshold(compactToolVisibilityLimit).WithCompactToolVisibility(true)
	done := make(chan error, 1)
	go func() {
		_, err := loop.Run(ctx, Submission{Content: "Use block, then investigate zz_target."})
		done <- err
	}()
	select {
	case <-block.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	const correction = "Prefer zz_correction now."
	steer <- correction
	close(block.release)
	require.NoError(t, <-done)
	calls := model.CallLog()
	require.Len(t, calls, 2)
	assert.NotContains(t, toolNamesForLLM(toolsFromOpts(calls[0].Options)), "zz_correction")
	names := toolNamesForLLM(toolsFromOpts(calls[1].Options))
	assert.Contains(t, names, "zz_correction")
	assert.Contains(t, names, "zz_target")
	assert.Equal(t, correction, lastUserQuery(calls[1].Messages))
}

type changedGuidelineTool struct {
	nameDescTool
	guideline string
}

func (t *changedGuidelineTool) PromptGuidelines() []string {
	return []string{t.guideline}
}

func TestSystemPromptRefreshesGuidelinesForTheSameToolName(t *testing.T) {
	builder := NewDefaultSystemPromptBuilder()
	ctx := context.Background()
	first := &changedGuidelineTool{nameDescTool: nameDescTool{name: "scope"}, guideline: "First tool guideline."}
	next := &changedGuidelineTool{nameDescTool: first.nameDescTool, guideline: "Revised tool guideline."}
	assert.Contains(t, builder.Build(ctx, SystemPromptOptions{Tools: []tools.ToolDefinition{first}}), first.guideline)
	nextPrompt := builder.Build(ctx, SystemPromptOptions{Tools: []tools.ToolDefinition{next}})
	assert.Contains(t, nextPrompt, next.guideline)
	assert.NotContains(t, nextPrompt, first.guideline)
}

func TestCompactToolSchemasAndPromptDoNotGrowAcrossHundredModelTurns(t *testing.T) {
	ctx := context.Background()
	registry := newCompactToolRegistry(t)
	require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: "cycle", description: "repeat a bounded cycle"}))
	turns := make([]mock.ConversationTurn, 0, 101)
	for index := 0; index < 100; index++ {
		turns = append(turns, mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{
			ID: fmt.Sprintf("cycle-%03d", index), Name: "cycle", Args: map[string]any{"value": "ok"},
		}}})
	}
	turns = append(turns, mock.ConversationTurn{AssistantContent: "done"})
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("compact-100", "compact hundred turns", turns...))
	loop := NewLoopAgent(
		WithLLM(model), WithTools(registry), WithMaxIterations(120),
		WithSystemPromptBuilder(NewDefaultSystemPromptBuilder()),
	).WithToolSearchThreshold(compactToolVisibilityLimit).WithCompactToolVisibility(true)

	_, err := loop.Run(ctx, Submission{Content: "perform generic work"})
	require.NoError(t, err)
	calls := model.CallLog()
	require.Len(t, calls, 101)
	baselineNames := toolNamesForLLM(toolsFromOpts(calls[0].Options))
	baselineSchemaBytes := llmToolSchemaBytes(t, toolsFromOpts(calls[0].Options))
	baselinePromptBytes := len(calls[0].Messages[0].Content)
	require.Len(t, baselineNames, compactToolVisibilityLimit)
	for index, call := range calls {
		definitions := toolsFromOpts(call.Options)
		assert.Len(t, definitions, compactToolVisibilityLimit, "model iteration %d", index)
		assert.Equal(t, baselineNames, toolNamesForLLM(definitions), "visible names stay fixed without new searches")
		assert.Equal(t, baselineSchemaBytes, llmToolSchemaBytes(t, definitions), "schema bytes stay bounded")
		assert.Equal(t, baselinePromptBytes, len(call.Messages[0].Content), "prompt bytes do not grow with completed cycles")
	}
}

func toolNamesForLLM(definitions []llm.ToolDefinition) []string {
	names := make([]string, len(definitions))
	for index, definition := range definitions {
		names[index] = definition.Name
	}
	return names
}

func llmToolSchemaBytes(t *testing.T, definitions []llm.ToolDefinition) int {
	t.Helper()
	encoded, err := json.Marshal(definitions)
	require.NoError(t, err)
	return len(encoded)
}
