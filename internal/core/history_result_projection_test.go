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

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/compaction"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func historyResultExchange(id, name, content, outcome string) []llm.Message {
	return []llm.Message{
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{ID: id, Name: name}}},
		{Role: llm.RoleTool, ToolCallID: id, Name: name, Content: content,
			Runtime: llm.RuntimeMetadata{ReceiptOutcome: outcome}},
	}
}

func TestHistoryResultProjectionStableAppendAndScope(t *testing.T) {
	ctx := t.Context()
	state := newHistoryResultProjection()
	state.scope = "session-one\x00branch-main"
	allowed := func(_ context.Context, name string) bool { return name == "read" }
	input := []llm.Message{{Role: llm.RoleSystem, Content: "system"}, {Role: llm.RoleUser, Content: "latest"}}
	text := strings.Repeat("原始工具回执\n", 120)
	initial := append(input, historyResultExchange("one", "read", text, ReceiptOutcomeSuccess)...)
	first := state.project(ctx, initial, allowed, false, 0, durableRuneCountEstimator{})
	require.Equal(t, initial, first.messages)
	state.accept(first)
	duplicated := append(initial, historyResultExchange("two", "read", text, ReceiptOutcomeSuccess)...)
	second := state.project(ctx, duplicated, allowed, false, 0, durableRuneCountEstimator{})
	require.Equal(t, first.messages, second.messages[:len(first.messages)])
	require.Equal(t, duplicated[4], second.messages[4])
	require.Equal(t, "two", second.messages[5].ToolCallID)
	require.Equal(t, text, duplicated[5].Content)
	var marker historyResultMarker
	require.NoError(t, json.Unmarshal([]byte(second.messages[5].Content), &marker))
	require.Equal(t, "duplicate_tool_result", marker.Kind)
	require.Equal(t, "one", marker.SameAsCallID)
	reloadedState := newHistoryResultProjection()
	reloadedState.scope = state.scope
	restored := reloadedState.project(ctx, duplicated, allowed, false, 0, durableRuneCountEstimator{})
	require.Equal(t, second.messages, restored.messages, "reloading equally scoped visible history yields the same reference bytes")
	reloadedState.accept(restored)
	_, ok := reloadedState.lookup(ctx, marker.Reference, allowed)
	require.True(t, ok)
	otherBranch := newHistoryResultProjection()
	otherBranch.scope = "session-one\x00branch-fork"
	otherBranch.accept(otherBranch.project(ctx, duplicated, allowed, false, 0, durableRuneCountEstimator{}))
	_, ok = otherBranch.lookup(ctx, marker.Reference, allowed)
	require.False(t, ok)
	_, ok = state.lookup(ctx, marker.Reference, allowed)
	require.False(t, ok, "unaccepted projections do not expose references")
	state.accept(second)
	got, ok := state.lookup(ctx, marker.Reference, allowed)
	require.True(t, ok)
	require.Equal(t, text, got)
	_, ok = state.lookup(ctx, marker.Reference, func(context.Context, string) bool { return false })
	require.False(t, ok)
	_, ok = newHistoryResultProjection().lookup(ctx, marker.Reference, allowed)
	require.False(t, ok)
	// The reference still resolves after canonical compaction drops both receipts.
	state.accept(state.project(ctx, input, allowed, false, 0, durableRuneCountEstimator{}))
	got, ok = state.lookup(ctx, marker.Reference, allowed)
	require.True(t, ok)
	require.Equal(t, text, got)
}

func TestHistoryResultProjectionDurableOverflowRetryDoesNotPublishSummary(t *testing.T) {
	const currentInput = "Check the existing project findings."
	text := strings.Repeat("An earlier large result.\n", 240)
	source := CompactionSourceSnapshot{Revision: "history-overflow-rev", BranchID: "main"}
	for i := range 4 {
		id := fmt.Sprintf("output-%d", i)
		body := id
		if i == 0 {
			body = text
		}
		source.Messages = append(source.Messages,
			AgentMessage{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Name: "fixture_output"}}},
			AgentMessage{Role: "tool", ToolCallID: id, ToolName: "fixture_output", Content: body, ReceiptOutcome: ReceiptOutcomeSuccess},
		)
		source.SourceEntryIDs = append(source.SourceEntryIDs, id+"-call", id+"-receipt")
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Messages []llm.Message }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if len(request.Messages) != 10 || request.Messages[9].Content != currentInput {
			t.Error("request lost a complete historical exchange or current input")
		}
		if requests.Add(1) == 1 {
			if len(request.Messages) >= 3 && request.Messages[2].Content != text {
				t.Error("initial request replaced an old result before confirmed pressure")
			}
			writeSSERecoveryFrame(t, w, `{"error":{"message":"context length exceeded","code":"context_length_exceeded"}}`)
			return
		}
		var marker historyResultMarker
		if len(request.Messages) < 3 || json.Unmarshal([]byte(request.Messages[2].Content), &marker) != nil || marker.Kind != "older_tool_result" || request.Messages[2].ToolCallID != "output-0" {
			t.Error("overflow retry did not carry a recoverable result reference")
		}
		writeSSERecoveryFrame(t, w, `{"choices":[{"delta":{"content":"done"}}]}`)
		writeSSERecoveryFrame(t, w, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		writeSSERecoveryFrame(t, w, "[DONE]")
	}))
	defer server.Close()
	model, cleanup := buildOverflowTestModel(t, server)
	defer cleanup()
	registry := newPreparedConsumerRegistry(t, "read")
	require.NoError(t, registry.RegisterTrustedInlineControl(t.Context(), &historyResultFixtureTool{}))
	require.NoError(t, registry.RegisterTrustedControl(t.Context(), tools.NewHistoryResultTool(nil)))
	loop := NewLoopAgent(WithLLM(model), WithTools(registry), WithSystemPrompt("system"), WithMaxIterations(1))
	loop.SetMidTurnCompaction(nil, compaction.NewTruncatingCompactor(), durableRuneCountEstimator{}, 10000)
	// A separately constructed agent hydrates the durable published view.
	agent := NewAgentImpl("history-overflow", loop)
	require.NoError(t, agent.SetHistoryFromSourceSnapshot(source))
	sink := &overflowProjectionSink{consumerTestSink: &consumerTestSink{}, source: &source}
	owner := newRunOwner(t.Context(), nil, RunClaim{ID: "history-overflow-run"}, nil)
	owner.ctx = WithRunCommit(owner.ctx, sink, RunCommitBinding{SessionID: "history-session", WorkspaceID: "history-workspace"})
	result, err := owner.run(10*time.Second, func(ctx context.Context) (Result, error) {
		return agent.Run(ctx, Submission{Type: SubmissionUserMessage, Content: currentInput})
	})
	require.NoError(t, err)
	require.Equal(t, "done", result.Message)
	require.EqualValues(t, 2, requests.Load())
	require.False(t, sink.committed.Load())
	require.Equal(t, text, source.Messages[1].Content)
}

type historyResultFixtureTool struct{ output string }

func (*historyResultFixtureTool) Name() string        { return "fixture_output" }
func (*historyResultFixtureTool) Description() string { return "Return a fixture result." }
func (tool *historyResultFixtureTool) Execute(_ context.Context, call tools.ToolCall) (*tools.ToolResult, error) {
	return &tools.ToolResult{Output: tool.output, ToolCallID: call.ID}, nil
}

func TestHistoryResultProjectionPreparedLoopPreservesDurableReceipts(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprintf("durable=%v", durable), func(t *testing.T) {
			text := strings.Repeat("Confirmed line of historical tool evidence.\n", 35)
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct{ Messages []llm.Message }
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					http.Error(w, "invalid fixture request", http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				toolCall := func(id, name, args string) {
					writeSSERecoveryFrame(t, w, fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":%q,"type":"function","function":{"name":%q,"arguments":%q}}]}}]}`, id, name, args))
					writeSSERecoveryFrame(t, w, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
				}
				switch requests.Add(1) {
				case 1:
					toolCall("first-output", "fixture_output", "{}")
				case 2:
					if last := request.Messages[len(request.Messages)-1]; last.ToolCallID != "first-output" || last.Content != text {
						t.Error("first receipt is not the original result")
					}
					toolCall("second-output", "fixture_output", "{}")
				case 3:
					last := request.Messages[len(request.Messages)-1]
					var marker historyResultMarker
					if err := json.Unmarshal([]byte(last.Content), &marker); err != nil || marker.Kind != "duplicate_tool_result" || last.ToolCallID != "second-output" {
						t.Error("second receipt is not a correlated duplicate reference")
					}
					toolCall("lookup", tools.HistoryResultToolName, fmt.Sprintf(`{"reference":%q}`, marker.Reference))
				case 4:
					var page struct{ Text string }
					last := request.Messages[len(request.Messages)-1]
					if err := json.Unmarshal([]byte(last.Content), &page); err != nil || len(page.Text) == 0 || !strings.HasPrefix(text, page.Text) || last.ToolCallID != "lookup" {
						t.Error("history reader did not return original result text")
					}
					writeSSERecoveryFrame(t, w, `{"choices":[{"delta":{"content":"done"}}]}`)
					writeSSERecoveryFrame(t, w, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
				default:
					t.Error("unexpected request")
				}
				writeSSERecoveryFrame(t, w, "[DONE]")
			}))
			defer server.Close()
			_, model, cleanup := r3RegisterCandidate(t, llm.NewProviderRegistry(), "result-lookup-fixture",
				llm.ModelInfo{Name: "lookup-fixture", InputTokenLimit: 100_000}, server.URL, 128)
			defer cleanup()
			registry := newPreparedConsumerRegistry(t, "read")
			require.NoError(t, registry.RegisterTrustedInlineControl(t.Context(), &historyResultFixtureTool{output: text}))
			require.NoError(t, registry.RegisterTrustedControl(t.Context(), tools.NewHistoryResultTool(nil)))
			loop := NewLoopAgent(WithLLM(attemptGuardedModel{BaseChatModel: model}), WithTools(registry), WithSystemPrompt("system"), WithMaxIterations(4))
			loop.SetMidTurnCompaction(nil, compaction.NewTruncatingCompactor(), durableRuneCountEstimator{}, 3400)
			var transcript CanonicalRunResult
			run := func(ctx context.Context) (Result, error) {
				var err error
				transcript, err = loop.RunCanonical(ctx, Submission{Type: SubmissionUserMessage, Content: "Read the stored evidence."})
				return Result{}, err
			}
			if durable {
				sink := &requestEnvelopeIndexSink{consumerTestSink: &consumerTestSink{}, source: CompactionSourceSnapshot{Revision: "history-rev", BranchID: "main"}}
				owner := newRunOwner(t.Context(), nil, RunClaim{ID: "history-run"}, nil)
				owner.ctx = WithRunCommit(owner.ctx, sink, RunCommitBinding{SessionID: "history-session", WorkspaceID: "history-workspace"})
				_, err := owner.run(10*time.Second, run)
				require.NoError(t, err)
				steps, _, _, _ := sink.snapshot()
				require.NotContains(t, steps, "compaction", "reference projection alone does not publish durable compaction")
			} else {
				_, err := run(t.Context())
				require.NoError(t, err)
			}
			require.EqualValues(t, 4, requests.Load())
			var originals int
			for _, entry := range transcript.Transcript {
				if entry.Message.ToolCallID == "first-output" || entry.Message.ToolCallID == "second-output" {
					require.Equal(t, text, entry.Message.Content)
					originals++
				}
			}
			require.Equal(t, 2, originals)
		})
	}
}

func TestHistoryResultProjectionPressurePreservesTailAndRichExchanges(t *testing.T) {
	state := newHistoryResultProjection()
	allowed := func(context.Context, string) bool { return true }
	text := strings.Repeat("中文 line\n", 900)
	input := []llm.Message{{Role: llm.RoleUser, Content: "first"}}
	input = append(input, historyResultExchange("old", "read", text, ReceiptOutcomeSuccess)...)
	media := historyResultExchange("image", "read", text, ReceiptOutcomeSuccess)
	media[0].ContentBlocks = []llm.ContentBlock{{Type: "image_url"}}
	input = append(input, media...)
	input = append(input, historyResultExchange("failed", "read", text, ReceiptOutcomeError)...)
	input = append(input, historyResultExchange("unscoped", "helper", "failed: "+text, "")...)
	input = append(input, llm.Message{Role: llm.RoleUser, Content: "steer"})
	for _, id := range []string{"recent1", "recent2", "recent3"} {
		input = append(input, historyResultExchange(id, "read", id, ReceiptOutcomeSuccess)...)
	}
	view := state.project(t.Context(), input, allowed, true, 10_000, durableRuneCountEstimator{})
	require.Equal(t, input[:2], view.messages[:2])
	require.Equal(t, input[3:], view.messages[3:])
	var marker historyResultMarker
	require.NoError(t, json.Unmarshal([]byte(view.messages[2].Content), &marker))
	require.Equal(t, "older_tool_result", marker.Kind)
	require.Equal(t, len(text), marker.Bytes)
	require.NotEmpty(t, marker.Head)
	require.NotEmpty(t, marker.Tail)
	require.Less(t, len(view.messages[2].Content), len(text)/2)
	state.accept(view)
	got, ok := state.lookup(t.Context(), marker.Reference, allowed)
	require.True(t, ok)
	require.Equal(t, text, got)
}

func TestHistoryResultProjectionForecastRequiresSameCandidateReportedMiss(t *testing.T) {
	_, model, cleanup := r3RegisterCandidate(t, llm.NewProviderRegistry(), "result-forecast-fixture",
		llm.ModelInfo{Name: "forecast-fixture", InputTokenLimit: 100_000}, "http://127.0.0.1:1", 128)
	defer cleanup()
	candidate := llm.ProviderCandidatesFromModel(model)[0]
	proposal := llm.CandidateProposal{Candidate: candidate}
	plan, err := llm.NewPreparedRequestPlan(proposal, candidate.ModelSpec(), nil, llm.GenerationOptions{}, llm.RequestEnvelopeEstimate{})
	require.NoError(t, err)
	state := newHistoryResultProjection()
	const budget = 10_000
	text := strings.Repeat("confirmed recent output\n", 10)
	input := []llm.Message{{Role: llm.RoleUser, Content: "input"}}
	for _, id := range []string{"one", "two", "three"} {
		input = append(input, historyResultExchange(id, "read", text, ReceiptOutcomeSuccess)...)
	}
	forecast := func(plan *llm.PreparedRequestPlan) int {
		return state.forecastBudget(plan, input, durableRuneCountEstimator{}, budget)
	}
	require.Equal(t, budget, forecast(plan))
	state.observeCache(plan, &llm.Usage{InputTokens: 1000, CacheReadInputTokens: 800, CacheReadInputTokensReported: true})
	require.Equal(t, budget, forecast(plan))
	state.observeCache(plan, &llm.Usage{InputTokens: 1000, CacheReadInputTokensReported: true})
	require.Less(t, forecast(plan), budget)
	changedTools, err := llm.NewPreparedRequestPlan(proposal, candidate.ModelSpec(), nil, llm.GenerationOptions{Tools: []llm.ToolDefinition{{Name: "read"}}}, llm.RequestEnvelopeEstimate{})
	require.NoError(t, err)
	require.Equal(t, budget, forecast(changedTools))
	state.observeCache(plan, &llm.Usage{InputTokens: 1000})
	require.Equal(t, budget, forecast(plan))
}
