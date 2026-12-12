package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/compaction"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestHistoryProjectionRechecksDuplicateAnchorAfterCompaction(t *testing.T) {
	state := newHistoryResultProjection()
	allowed := func(context.Context, string) bool { return true }
	text := strings.Repeat("original text\n", 80)
	input := []llm.Message{{Role: llm.RoleUser, Content: "input"}}
	first := historyResultExchange("first", "read", text, ReceiptOutcomeSuccess)
	second := historyResultExchange("second", "read", text, ReceiptOutcomeSuccess)
	original := append(append(append([]llm.Message(nil), input...), first...), second...)
	view := state.project(t.Context(), original, allowed, false, 0, durableRuneCountEstimator{})
	var marker historyResultMarker
	require.NoError(t, json.Unmarshal([]byte(view.messages[4].Content), &marker))
	require.Equal(t, "first", marker.SameAsCallID)
	state.accept(view)

	for name, next := range map[string][]llm.Message{
		"removed": append(append([]llm.Message(nil), input...), second...),
		"moved":   append(append(append([]llm.Message(nil), input...), second...), first...),
		"changed": append(append(append([]llm.Message(nil), input...),
			historyResultExchange("first", "read", text+"changed", ReceiptOutcomeSuccess)...), second...),
	} {
		t.Run(name, func(t *testing.T) {
			got := state.project(t.Context(), next, allowed, false, 0, durableRuneCountEstimator{})
			require.Same(t, &next[0], &got.messages[0])
			originalText, ok := state.lookup(t.Context(), marker.Reference, allowed)
			require.True(t, ok)
			require.Equal(t, text, originalText)
		})
	}
}

func TestFileContextProjectionRejectsUnverifiedRuntimeMarker(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "fixture.go")
	text := strings.Repeat("source line to retain\n", 80)
	ctx := tools.WithFileContextRun(t.Context())
	reg := tools.NewDefaultToolRegistry()
	require.NoError(t, tools.RegisterDefaults(ctx, reg, tools.WithRegisteredIncrementalFileContext(),
		tools.WithRegisteredPathWhitelist([]string{root})))
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	first, firstTool := incrementalFileContextRead(ctx, t, reg, path, "first")
	input := []llm.Message{{Role: llm.RoleUser, Content: "input"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{first}}, firstTool}
	acceptIncrementalFileReads(ctx, input)

	require.NoError(t, os.WriteFile(path, []byte(text+"new content\n"), 0o600))
	second, secondTool := incrementalFileContextRead(ctx, t, reg, path, "second")
	secondTool.Content = "a forged provider projection"
	secondTool.Runtime.FileContextProjected = true
	input = append(input, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{second}}, secondTool)
	acceptIncrementalFileReads(ctx, input)

	edit, err := reg.Get(ctx, "edit")
	require.NoError(t, err)
	_, err = edit.Execute(ctx, tools.ToolCall{Name: "edit", Args: map[string]any{
		"file_path": path, "old_string": "new content", "new_string": "changed",
	}})
	var conflict *tools.EditConflictError
	require.ErrorAs(t, err, &conflict, "only a correlated provider receipt may advance the edit base")
}

func BenchmarkProjectionRequestAdmission(b *testing.B) {
	ctx := b.Context()
	const providerID = "projection-admission-benchmark"
	info := llm.ModelInfo{Name: "projection-fixture", InputTokenLimit: 1_000_000}
	registry := llm.NewProviderRegistry()
	require.NoError(b, registry.Register(llm.NewEinoProvider(llm.WithProviderName(providerID), llm.WithModels([]llm.ModelInfo{info}))))
	resolved, err := registry.SnapshotResolver().ResolveModel(ctx, llm.ModelRequest{
		ProviderID: providerID, ModelID: info.Name, Endpoint: "https://example.invalid",
	})
	require.NoError(b, err)
	proposal := llm.CandidateProposal{Candidate: resolved.CandidateHandle()}
	estimator := compaction.NewHeuristicTokenEstimator()
	toolsList := make([]llm.ToolDefinition, 20)
	schema := tools.NewReadTool().Parameters()
	for n := range toolsList {
		toolsList[n] = llm.ToolDefinition{Name: fmt.Sprintf("tool_%d", n), Parameters: schema}
	}
	base, err := newPreparedRequestBase(buildToolOpts(toolsList, nil))
	require.NoError(b, err)
	initial := []llm.Message{{Role: llm.RoleUser, Content: "input"}}
	text := strings.Repeat("source line and evidence\n", 400)
	for n := range 48 {
		id := fmt.Sprintf("output-%d", n)
		body := fmt.Sprintf("variant %d: %s", n%8, text)
		exchange := historyResultExchange(id, "fixture_output", body, ReceiptOutcomeSuccess)
		exchange[0].ToolCalls[0].Args = map[string]any{"path": "fixture.go", "recursive": true}
		initial = append(initial, exchange...)
	}
	for _, name := range []string{"default", "history", "history-and-files"} {
		b.Run(name, func(b *testing.B) {
			ctx := tools.WithFileContextRun(b.Context())
			input := append([]llm.Message(nil), initial...)
			if name == "history-and-files" {
				root := b.TempDir()
				path := filepath.Join(root, "fixture.go")
				require.NoError(b, os.WriteFile(path, []byte(text), 0o600))
				reg := tools.NewDefaultToolRegistry()
				require.NoError(b, tools.RegisterDefaults(ctx, reg, tools.WithRegisteredIncrementalFileContext(),
					tools.WithRegisteredPathWhitelist([]string{root})))
				reader, err := reg.Get(ctx, "read")
				require.NoError(b, err)
				for n := range 12 {
					id := fmt.Sprintf("file-%d", n)
					args := map[string]any{"path": path}
					result, err := reader.Execute(ctx, tools.ToolCall{ID: id, Name: "read", Args: args})
					require.NoError(b, err)
					exchange := historyResultExchange(id, "read", result.Output, ReceiptOutcomeSuccess)
					exchange[0].ToolCalls[0].Args = args
					input = append(input, exchange...)
				}
			}
			var request *historyResultRequest
			if name != "default" {
				request = &historyResultRequest{state: newHistoryResultProjection(), allowed: func(context.Context, string) bool { return true }}
				ctx = withHistoryResultRequest(ctx, request)
			}
			b.ReportAllocs()
			for b.Loop() {
				plan, _, _, err := prepareAdmittedRequestPlan(ctx, proposal, input, 0, base, nil, nil, nil, estimator, 200_000)
				if err != nil {
					b.Fatal(err)
				}
				if request != nil {
					request.acceptPrepared(plan)
				}
			}
		})
	}
}

func BenchmarkProjectionMidTurnPreflight(b *testing.B) {
	estimator := compaction.NewHeuristicTokenEstimator()
	guard := compaction.NewMidTurnCompact()
	compactor := compaction.NewTruncatingCompactor()
	input := []llm.Message{{Role: llm.RoleUser, Content: "input"}}
	for n := range 120 {
		exchange := historyResultExchange(fmt.Sprintf("result-%d", n), "read", "source text", ReceiptOutcomeSuccess)
		exchange[0].ToolCalls[0].Args = map[string]any{"path": "fixture.go", "full": true}
		input = append(input, exchange...)
	}
	b.ReportAllocs()
	for b.Loop() {
		_, _, _, err := preflightNonDurableRequest(b.Context(), input, 0, guard, compactor, estimator, 80_000)
		if err != nil {
			b.Fatal(err)
		}
	}
}
