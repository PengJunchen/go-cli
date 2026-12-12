package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/mock"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestToolWindowKeepsFirstRequestPrefixAcrossUserTurns(t *testing.T) {
	for _, mode := range []struct {
		name  string
		limit int
		edge  bool
	}{{"default", 30, false}, {"edge", 12, true}} {
		t.Run(mode.name, func(t *testing.T) {
			ctx := t.Context()
			registry := newCompactToolRegistry(t)
			require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: "zz_certificate", description: "Inspect certificate expiration and handshake protocol"}))
			require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: "zz_archive", description: "Produce compressed archives"}))
			require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: "formatter", description: "Formats source code"}))
			require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: "zz_widget", description: "Summarizes widget data. Args: continue (bool), following (string)."}))
			for i := range 5 {
				require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: fmt.Sprintf("a_fill_%d", i), description: "Unrelated fixture"}))
			}
			inputs := []string{"Gather evidence with zz_target.", "Please continue.", "继续处理", "Check certificate expiration and handshake protocol.", "Please finish.", "接下来使用zz_archive完成", "接着做", "改用formatter检查", "继续", "Prefer zz_archive.", "Use formatter.", "Please continue."}
			turns := make([]mock.ConversationTurn, len(inputs))
			for i := range turns {
				turns[i].AssistantContent = "done"
			}
			model := mock.NewMockLLMServer(mock.NewConversationTemplate("window", "window fixture", turns...))
			loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithSystemPromptBuilder(NewDefaultSystemPromptBuilder())).WithToolSearchThreshold(mode.limit).WithCompactToolVisibility(mode.edge)
			var history []AgentMessage
			for _, input := range inputs {
				_, err := loop.Run(ctx, Submission{Content: input, History: history})
				require.NoError(t, err)
				history = append(history, AgentMessage{Role: "user", Content: input, InputKind: InputKindUser}, AgentMessage{Role: "assistant", Content: "Try using zz_archive."})
			}
			calls := model.CallLog()
			require.Len(t, calls, len(turns))
			for _, check := range []struct {
				anchor int
				weak   int
				tool   string
			}{{0, 1, "zz_target"}, {0, 2, "zz_target"}, {3, 4, "zz_certificate"}, {5, 6, "zz_archive"}, {7, 8, "formatter"}, {10, 11, "formatter"}} {
				anchor := toolsFromOpts(calls[check.anchor].Options)
				weak := toolsFromOpts(calls[check.weak].Options)
				require.Len(t, anchor, mode.limit)
				require.Contains(t, toolNamesForLLM(anchor), check.tool)
				anchorJSON, err := json.Marshal(anchor)
				require.NoError(t, err)
				weakJSON, err := json.Marshal(weak)
				require.NoError(t, err)
				assert.Equal(t, string(anchorJSON), string(weakJSON), "tool declarations changed between calls %d and %d", check.anchor, check.weak)
				assert.Equal(t, calls[check.anchor].Messages[0].Content, calls[check.weak].Messages[0].Content, "system changed between calls %d and %d", check.anchor, check.weak)
			}
			assert.NotContains(t, toolNamesForLLM(toolsFromOpts(calls[3].Options)), "zz_target")
			assert.NotContains(t, toolNamesForLLM(toolsFromOpts(calls[5].Options)), "zz_certificate")
		})
	}
}

func TestToolWindowUsesOnlyAuthorizedUserIntentAfterCompaction(t *testing.T) {
	ctx := t.Context()
	registry := newCompactToolRegistry(t)
	for _, name := range []string{"zz_stale", "zz_summary", "zz_assistant", "zz_receipt", "zz_ephemeral", "zz_allowed", "zz_private"} {
		require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: name, description: "fixture " + name}))
	}
	history := []AgentMessage{
		{Role: "user", Content: "Use zz_stale", InputKind: InputKindUser},
		{Role: "user", Content: "Use zz_summary", Runtime: llm.RuntimeMetadata{CompactionMarker: true}},
		{Role: "user", Content: "Use zz_allowed", InputKind: InputKindUser},
		{Role: "assistant", Content: "Use zz_assistant"},
		{Role: "tool", Content: "Use zz_receipt"},
		{Role: "user", Content: "Use zz_ephemeral", Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{Kind: llm.SourceEphemeral}}},
		{Role: "user", Content: "Use zz_summary"},
		{Role: "user", Content: "Use zz_private", InputKind: InputKindSteering},
	}
	allowed := []string{"tool_search", "zz_stale", "zz_summary", "zz_assistant", "zz_receipt", "zz_ephemeral", "zz_allowed", "a_extra_00", "a_extra_01", "a_extra_02", "a_extra_03"}
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("window-boundary", "window boundary fixture", mock.ConversationTurn{AssistantContent: "done"}, mock.ConversationTurn{AssistantContent: "done"}))
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithAllowedToolNames(allowed)).WithToolSearchThreshold(5)
	_, err := loop.Run(ctx, Submission{Content: "继续", History: history})
	require.NoError(t, err)
	_, err = loop.Run(ctx, Submission{Content: "继续", History: history[:2]})
	require.NoError(t, err)
	calls := model.CallLog()
	require.Len(t, calls, 2)
	names := toolNamesForLLM(toolsFromOpts(calls[0].Options))
	assert.Contains(t, names, "zz_allowed")
	for _, name := range []string{"zz_stale", "zz_summary", "zz_assistant", "zz_receipt", "zz_ephemeral", "zz_private"} {
		assert.NotContains(t, names, name)
	}
	assert.NotContains(t, toolNamesForLLM(toolsFromOpts(calls[1].Options)), "zz_stale")
	assert.NotContains(t, toolNamesForLLM(toolsFromOpts(calls[1].Options)), "zz_summary")
}

func TestToolWindowRecognizesSpecificTopicsInShortQueries(t *testing.T) {
	registry := newCompactToolRegistry(t)
	ctx := t.Context()
	require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: "zz_certificate", description: "检查证书过期时间和状态。"}))
	require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: "zz_handshake", description: "Diagnose handshake errors in encrypted connections."}))
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("localized", "localized fixture", mock.ConversationTurn{AssistantContent: "ok"}, mock.ConversationTurn{AssistantContent: "ok"}, mock.ConversationTurn{AssistantContent: "ok"}))
	loop := NewLoopAgent(WithLLM(model), WithTools(registry)).WithCompactToolVisibility(true)
	history := []AgentMessage{{Role: "user", Content: "Use zz_target.", InputKind: InputKindUser}}
	for _, query := range []string{"证书过期", "查一下证书过期状态", "Handshake?"} {
		_, err := loop.Run(ctx, Submission{Content: query, History: history})
		require.NoError(t, err)
	}
	calls := model.CallLog()
	require.Len(t, calls, 3)
	for index, name := range []string{"zz_certificate", "zz_certificate", "zz_handshake"} {
		assert.Contains(t, toolNamesForLLM(toolsFromOpts(calls[index].Options)), name)
	}
}

func TestToolWindowFallsBackWhenHistoryCannotBeBounded(t *testing.T) {
	anchor := AgentMessage{Role: "user", InputKind: InputKindUser, Content: "Use zz_target."}
	oversized := AgentMessage{Role: "user", InputKind: InputKindUser, Content: strings.Repeat("x", 40*1024)}
	medium := AgentMessage{Role: "user", InputKind: InputKindUser, Content: strings.Repeat("note ", 800)}
	multipart := AgentMessage{Role: "user", InputKind: InputKindUser, ContentBlocks: []llm.ContentBlock{{Type: "text", Text: "List"}, {Type: "image_url"}, {Type: "text", Text: "tasks"}}}
	for _, tc := range []struct {
		name    string
		history []AgentMessage
	}{
		{"single_text", []AgentMessage{anchor, oversized}},
		{"all_text", append([]AgentMessage{anchor}, filledToolWindowHistory(32, medium)...)},
		{"message_count", append([]AgentMessage{anchor}, filledToolWindowHistory(1000, AgentMessage{Role: "assistant"})...)},
		{"user_count", append([]AgentMessage{anchor}, filledToolWindowHistory(100, AgentMessage{Role: "user", InputKind: InputKindUser, Content: "Go on."})...)},
		{"multimodal", []AgentMessage{anchor, multipart}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recent, first := toolWindowUserInputs(tc.history)
			assert.Empty(t, recent, "fall back without deriving an anchor from an incomplete window")
			assert.Empty(t, first)
			withBoundary := append(tc.history, AgentMessage{Role: "user", Runtime: llm.RuntimeMetadata{CompactionMarker: true}}, anchor)
			recent, first = toolWindowUserInputs(withBoundary)
			assert.Empty(t, recent)
			assert.Equal(t, anchor.Content, first, "only inspect history after the most recent marker")
		})
	}
}

func TestToolWindowKeepsLongTaskAndRecognizesIntentAfterAmbiguousInputs(t *testing.T) {
	ctx := t.Context()
	registry := newCompactToolRegistry(t)
	const current = "Continue."
	const longAnchor = "Use zz_target. "
	task := AgentMessage{Role: "user", InputKind: InputKindUser, Content: longAnchor + strings.Repeat("refactoring file logic. ", 1024)}
	intent := AgentMessage{Role: "user", InputKind: InputKindUser, Content: longAnchor}
	tooLong := AgentMessage{Role: "user", InputKind: InputKindUser, Content: strings.Repeat("large attachment", 2400)}
	media := AgentMessage{Role: "user", InputKind: InputKindUser, ContentBlocks: []llm.ContentBlock{{Type: "text", Text: "Use"}, {Type: "image_url"}, {Type: "text", Text: "zz_target"}}}
	turns := make([]mock.ConversationTurn, 5)
	for i := range turns {
		turns[i].AssistantContent = "ok"
	}
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("window-reset", "window reset fixture", turns...))
	loop := NewLoopAgent(WithLLM(model), WithTools(registry)).WithCompactToolVisibility(true)
	for _, history := range [][]AgentMessage{{task}, {tooLong, intent}, {media, intent}, {media}, {tooLong, {Role: "user", InputKind: InputKindUser, Content: "OK."}}} {
		_, err := loop.Run(ctx, Submission{Content: current, History: history})
		require.NoError(t, err)
	}
	for index, call := range model.CallLog() {
		names := toolNamesForLLM(toolsFromOpts(call.Options))
		assert.Equal(t, index < 3, slices.Contains(names, "zz_target"), "request %d", index)
	}
}

func filledToolWindowHistory(count int, message AgentMessage) []AgentMessage {
	history := make([]AgentMessage, count)
	for i := range history {
		history[i] = message
	}
	return history
}

func TestToolWindowOrdinaryStockPrefixDoesNotDependOnSelectionSource(t *testing.T) {
	ctx := t.Context()
	registry := newToolWindowStockRegistry(ctx, t, 31)
	catalog, err := registry.List(ctx)
	require.NoError(t, err)
	policy := toolDisclosure{limit: 30, pinned: []string{"tool_search"}, stock: ordinaryStockToolNames}
	initial := defsToLLMTools(policy.selectDefinitions(catalog, catalog, nil))
	prefix := []string{"tool_search", "edit", "read"}
	require.Equal(t, prefix, toolNamesForLLM(initial)[:len(prefix)])
	unchanged := defsToLLMTools(policy.selectDefinitions(catalog, catalog, []string{"a_change_02"}))
	assert.Equal(t, initial, unchanged, "promotion of an already selected tool must keep the same wire order")

	model := mock.NewMockLLMServer(mock.NewConversationTemplate("window-prefix", "window prefix fixture",
		mock.ConversationTurn{AssistantToolCalls: []mock.ExpectedToolCall{{ID: "search", Name: "tool_search", Args: map[string]any{"query": "a_change_30"}}}},
		mock.ConversationTurn{AssistantContent: "done"},
	))
	loop := NewLoopAgent(WithLLM(model), WithTools(registry)).WithToolSearchThreshold(30)
	_, err = loop.Run(ctx, Submission{Content: "Routine maintenance."})
	require.NoError(t, err)
	calls := model.CallLog()
	require.Len(t, calls, 2)
	before := toolsFromOpts(calls[0].Options)
	after := toolsFromOpts(calls[1].Options)
	require.Equal(t, prefix, toolNamesForLLM(before)[:len(prefix)])
	require.Equal(t, before[:len(prefix)], after[:len(prefix)])
	require.NotContains(t, toolNamesForLLM(before), "a_change_30")
	require.Contains(t, toolNamesForLLM(after), "a_change_30")
}

func TestToolWindowSkipsManagedChildrenAndUntrustedRankers(t *testing.T) {
	for _, tc := range []struct {
		name  string
		child bool
	}{{"managed_child", true}, {"untrusted_ranker", false}} {
		t.Run(tc.name, func(t *testing.T) {
			var registry tools.ToolRegistry = newCompactToolRegistry(t)
			if !tc.child {
				registry = &topToolsProxyRegistry{ToolRegistry: registry}
			}
			model := mock.NewMockLLMServer(mock.NewConversationTemplate("window-isolation", "window isolation fixture", mock.ConversationTurn{AssistantContent: "done"}))
			loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithSystemPromptOptions(SystemPromptOptions{ManagedChild: tc.child})).WithToolSearchThreshold(12)
			_, err := loop.Run(t.Context(), Submission{Content: "Please continue.", History: []AgentMessage{{Role: "user", Content: "Use zz_target", InputKind: InputKindUser}}})
			require.NoError(t, err)
			assert.NotContains(t, toolNamesForLLM(toolsFromOpts(model.CallLog()[0].Options)), "zz_target")
		})
	}
}

func newToolWindowStockRegistry(ctx context.Context, t testing.TB, fixtureTools int) *tools.MiddlewareToolRegistry {
	t.Helper()
	base := tools.NewDefaultToolRegistry()
	require.NoError(t, tools.RegisterDefaults(ctx, base, tools.WithRegisteredBuiltinWhitelist([]string{"read", "edit"})))
	registry := tools.NewMiddlewareToolRegistry(base)
	require.NoError(t, registry.SetPreparedToolStages(tools.PreparedToolStages{}))
	require.NoError(t, registry.SetPreparedToolPolicy(func(_ context.Context, request tools.PreparedPolicyRequest) (tools.PreparedPolicyDecision, error) {
		return tools.PreparedPolicyDecision{Allowed: true, Generations: request.Generations}, nil
	}))
	require.NoError(t, registry.RegisterTrustedControl(ctx, tools.NewToolSearchTool(registry)))
	for index := range fixtureTools {
		require.NoError(t, registry.Register(ctx, &schemaNameDescTool{name: fmt.Sprintf("a_change_%02d", index), description: "fixture"}))
	}
	return registry
}

func BenchmarkToolWindowQuery(b *testing.B) {
	registry := newToolWindowStockRegistry(b.Context(), b, 72)
	catalog, err := registry.List(b.Context())
	require.NoError(b, err)
	ranker := toolRankingProvider(catalog)
	ctx := tools.WithToolSearchCatalog(b.Context(), catalog, registry.Version(), true)
	const current = "Please continue."
	const anchor = "Use a_change_30."
	const weak = "Please continue following this thread; "
	for _, tc := range []struct {
		name    string
		count   int
		repeats int
		want    string
	}{
		{"64-near-budget", 64, 26, ""},
		{"100-short", 100, 1, current},
		{"1000-short", 1000, 1, current},
		{"1000-long", 1000, 200, current},
		{"1000-oversized", 1000, 1000, current},
	} {
		b.Run(tc.name, func(b *testing.B) {
			message := AgentMessage{Role: "user", InputKind: InputKindUser, Content: strings.Repeat(weak, tc.repeats)}
			messages := filledToolWindowHistory(tc.count, message)
			messages[0].Content = anchor
			want := tc.want
			if tc.name == "64-near-budget" {
				for i := 1; i < len(messages); i++ {
					messages[i].Content += fmt.Sprintf(" %d", i)
				}
				want = messages[len(messages)-1].Content
			}
			prior, first := toolWindowUserInputs(messages)
			if got := tools.ToolSearchWindowQuery(ctx, ranker, prior, first, current); got != want {
				b.Fatalf("window query = %q", got)
			}
			b.ReportAllocs()
			for b.Loop() {
				prior, first := toolWindowUserInputs(messages)
				tools.ToolSearchWindowQuery(ctx, ranker, prior, first, current)
			}
		})
	}
}
