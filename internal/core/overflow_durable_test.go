package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/compaction"
	"github.com/pengjunchen/go-cli/internal/llm"
)

type overflowProjectionSink struct {
	*consumerTestSink
	source    *CompactionSourceSnapshot
	committed atomic.Bool
}

var overflowPrior = strings.Repeat("published evidence ", 100)

func (sink *overflowProjectionSink) CompactionSourceSnapshot() (CompactionSourceSnapshot, error) {
	if sink.source != nil {
		return sink.source.Clone(), nil
	}
	return CompactionSourceSnapshot{
		Revision:       "overflow-revision",
		BranchID:       "main",
		Messages:       []AgentMessage{{Role: string(llm.RoleUser), Content: overflowPrior}},
		SourceEntryIDs: []string{"overflow-prior-entry"},
	}, nil
}

func (sink *overflowProjectionSink) CommitCompaction(ctx context.Context, projection CompactionProjection) error {
	if err := sink.consumerTestSink.CommitCompaction(ctx, projection); err != nil {
		return err
	}
	sink.committed.Store(true)
	return nil
}

type overflowSummaryCompactor struct {
	onCompact         func(context.Context, []compaction.TurnItem)
	cutThroughCurrent bool
	summary           string
}

func (compactor overflowSummaryCompactor) Compact(ctx context.Context, items []compaction.TurnItem, _ int, _ compaction.TokenEstimator) (compaction.CompactionResult, error) {
	if compactor.onCompact != nil {
		compactor.onCompact(ctx, items)
	}
	var runID string
	through := llm.SourceThrough{}
	var retained []compaction.TurnItem
	for index, item := range items {
		source := item.Runtime.Source
		switch source.Kind {
		case llm.SourcePriorPublished:
			if source.PriorOrdinal+1 > through.PriorHistoryCount {
				through.PriorHistoryCount = source.PriorOrdinal + 1
			}
		case llm.SourceRunTranscript:
			runID = source.RunID
			if compactor.cutThroughCurrent {
				if source.TranscriptIndex+1 > through.TranscriptCount {
					through.TranscriptCount = source.TranscriptIndex + 1
				}
			} else {
				retained = append(retained, item)
			}
		case llm.SourceNone:
			if index == len(items)-1 {
				retained = append(retained, item)
			}
		}
	}
	summary := compactor.summary
	if summary == "" {
		summary = "compacted context"
	}
	resultItems := []compaction.TurnItem{
		items[0],
		{
			ID:           "overflow-summary",
			Role:         compaction.RoleUser,
			Content:      summary,
			IsCompaction: true,
			Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{
				Kind: llm.SourceRunSummary, RunID: runID, Through: through,
			}},
		},
	}
	resultItems = append(resultItems, retained...)
	result := compaction.CompactionResult{
		Items:         resultItems,
		Strategy:      compaction.StrategySummary,
		NewProjection: &compaction.NewProjection{Summary: summary, Through: through},
	}
	return result, nil
}

func TestDurableOverflowRetryWaitsForSynchronizedProjection(t *testing.T) {
	const imageURL = "data:image/png;base64,iVBORw0KGgo="
	const control = "This retry must retain the available evidence."
	source := CompactionSourceSnapshot{
		Revision: "overflow-revision", BranchID: "main",
		Messages: []AgentMessage{
			{Role: "user", Content: overflowPrior},
			{Role: "assistant", Content: "historical answer"},
			{Role: "user", Content: "prior image request"},
			{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "image-call", Name: "read"}}},
			{
				Role: "tool", ToolCallID: "image-call", ToolName: "read", ReceiptOutcome: ReceiptOutcomeSuccess,
				ContentBlocks: []llm.ContentBlock{{Type: "image_url", ImageURL: &llm.ImageURL{URL: imageURL}}},
			},
		},
		SourceEntryIDs: []string{"old-user", "old-assistant", "image-user", "image-call", "image-result"},
	}
	sink := &overflowProjectionSink{consumerTestSink: &consumerTestSink{}, source: &source}
	var requests atomic.Int32
	var secondRequestSawProjection atomic.Bool
	var secondRequestSawCurrent atomic.Bool
	var secondRequestDroppedPrior atomic.Bool
	var secondRequestSawImageAndControl atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "failed to read request", http.StatusBadRequest)
			return
		}
		var request struct {
			Messages []struct {
				Role    llm.Role        `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		requestNumber := requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if requestNumber == 1 {
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"context length exceeded\",\"code\":\"context_length_exceeded\"}}\n\n")
			return
		}
		secondRequestSawProjection.Store(sink.committed.Load())
		currentInputCount := 0
		controlCount := 0
		containsPrior := false
		for _, message := range request.Messages {
			var content string
			if json.Unmarshal(message.Content, &content) != nil {
				continue
			}
			if content == "current durable request" {
				currentInputCount++
			}
			if message.Role == llm.RoleSystem && content == control {
				controlCount++
			}
			containsPrior = containsPrior || content == overflowPrior
		}
		secondRequestSawCurrent.Store(currentInputCount == 1)
		secondRequestDroppedPrior.Store(!containsPrior)
		secondRequestSawImageAndControl.Store(controlCount == 1 &&
			strings.Contains(string(body), imageURL) && strings.Contains(string(body), `"tool_call_id":"image-call"`))
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"durable recovery\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer server.Close()

	model, cleanup := buildOverflowTestModel(t, server)
	defer cleanup()
	recorder := &attemptResultRecorder{}
	loop := NewLoopAgent(WithLLM(model), WithMaxIterations(1), WithProviderAttemptRecorder(recorder.record), WithMultimodalTokenReserve(256))
	loop.SetMidTurnCompaction(nil, compaction.NewTruncatingCompactor(), compaction.NewHeuristicTokenEstimator(), 10000)
	agent := NewAgentImpl("durable-overflow", loop)
	require.NoError(t, agent.SetHistoryFromSourceSnapshot(source))
	owner := newRunOwner(context.Background(), nil, RunClaim{ID: "overflow-run"}, nil)
	owner.ctx = WithRunCommit(owner.ctx, sink, RunCommitBinding{SessionID: "overflow-session", WorkspaceID: "overflow-workspace"})

	result, runErr := owner.run(time.Second, func(ctx context.Context) (Result, error) {
		ctx = context.WithValue(ctx, editLoopRecoveryControlKey{}, llm.Message{
			Role: llm.RoleSystem, Content: control,
			Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{Kind: llm.SourceEphemeral}},
		})
		return agent.Run(ctx, Submission{Type: SubmissionUserMessage, Content: "current durable request"})
	})
	require.NoError(t, runErr)
	require.Equal(t, "durable recovery", result.Message)
	require.Equal(t, 2, int(requests.Load()))
	require.True(t, secondRequestSawProjection.Load(), "the durable projection must be committed before the retry crosses client.Do")
	require.True(t, secondRequestSawCurrent.Load(), "the overflow retry must retain the exact current input exactly once")
	require.True(t, secondRequestDroppedPrior.Load(), "the built-in compactor must actually reduce history")
	require.True(t, secondRequestSawImageAndControl.Load(), "the protected image exchange and tail control must survive")
	steps, _, _, _ := sink.snapshot()
	require.Contains(t, steps, "compaction")
	require.Len(t, recorder.snapshot(), 2)
}

func TestDurableOverflowRetryDoesNotCommitAnUnadmittableSummary(t *testing.T) {
	sink := &overflowProjectionSink{consumerTestSink: &consumerTestSink{}}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "context_length_exceeded", http.StatusBadRequest)
	}))
	defer server.Close()

	model, cleanup := buildOverflowTestModel(t, server)
	defer cleanup()
	loop := NewLoopAgent(WithLLM(model), WithMaxIterations(1), WithSystemPrompt("rules"))
	loop.SetMidTurnCompaction(nil, overflowSummaryCompactor{summary: strings.Repeat("oversized ", 1000)}, durableRuneCountEstimator{}, 10000)
	agent := NewAgentImpl("oversized-overflow-recovery", loop)
	source, err := sink.CompactionSourceSnapshot()
	require.NoError(t, err)
	require.NoError(t, agent.SetHistoryFromSourceSnapshot(source))
	owner := newRunOwner(t.Context(), nil, RunClaim{ID: "oversized-overflow-run"}, nil)
	owner.ctx = WithRunCommit(owner.ctx, sink, RunCommitBinding{SessionID: "overflow-session", WorkspaceID: "overflow-workspace"})

	_, err = owner.run(time.Second, func(ctx context.Context) (Result, error) {
		return agent.Run(ctx, Submission{Type: SubmissionUserMessage, Content: "current request"})
	})
	require.ErrorIs(t, err, ErrRequestEnvelopeRejected)
	require.EqualValues(t, 1, requests.Load())
	require.False(t, sink.committed.Load())
	steps, _, _, _ := sink.snapshot()
	require.Equal(t, []string{"input", "terminal"}, steps)
}

func TestDurableOverflowRetryDoesNotCommitAfterRevocation(t *testing.T) {
	sink := &overflowProjectionSink{consumerTestSink: &consumerTestSink{}}
	var requests atomic.Int32
	var revoked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "context_length_exceeded", http.StatusBadRequest)
	}))
	defer server.Close()

	model, cleanup := buildOverflowTestModel(t, server)
	defer cleanup()
	loop := NewLoopAgent(WithLLM(model), WithMaxIterations(1), WithSystemPrompt("rules"))
	loop.SetMidTurnCompaction(nil, overflowSummaryCompactor{
		onCompact: func(context.Context, []compaction.TurnItem) { revoked.Store(true) },
	}, durableRuneCountEstimator{}, 10000)
	agent := NewAgentImpl("overflow-revocation", loop)
	source, err := sink.CompactionSourceSnapshot()
	require.NoError(t, err)
	require.NoError(t, agent.SetHistoryFromSourceSnapshot(source))
	revokedErr := errors.New("capabilities revoked during staged compaction")
	ctx := WithRunCapabilityGuard(t.Context(), providerGenerationAdmissionGuard{check: func() error {
		if revoked.Load() {
			return revokedErr
		}
		return nil
	}})
	owner := newRunOwner(ctx, nil, RunClaim{ID: "overflow-revocation-run"}, nil)
	owner.ctx = WithRunCommit(owner.ctx, sink, RunCommitBinding{SessionID: "overflow-session", WorkspaceID: "overflow-workspace"})

	_, err = owner.run(time.Second, func(ctx context.Context) (Result, error) {
		return agent.Run(ctx, Submission{Type: SubmissionUserMessage, Content: "current request"})
	})
	require.ErrorIs(t, err, revokedErr)
	require.True(t, revoked.Load(), "revoke after the provider rejection has reached compaction")
	require.EqualValues(t, 1, requests.Load())
	require.False(t, sink.committed.Load())
	steps, intents, receipts, _ := sink.snapshot()
	require.NotContains(t, steps, "compaction")
	require.Empty(t, intents)
	require.Empty(t, receipts)
}

func TestDurableOverflowCannotRetryWhenOnlyCurrentInputRemains(t *testing.T) {
	sink := &overflowProjectionSink{
		consumerTestSink: &consumerTestSink{},
		source:           &CompactionSourceSnapshot{Revision: "new-conversation", BranchID: "main"},
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "context_length_exceeded", http.StatusBadRequest)
	}))
	defer server.Close()

	model, cleanup := buildOverflowTestModel(t, server)
	defer cleanup()
	recorder := &attemptResultRecorder{}
	loop := NewLoopAgent(WithLLM(model), WithMaxIterations(1), WithSystemPrompt("rules"), WithProviderAttemptRecorder(recorder.record))
	loop.SetMidTurnCompaction(nil, compaction.NewTruncatingCompactor(), durableRuneCountEstimator{}, 10000)
	agent := NewAgentImpl("overflow-without-removable-history", loop)
	owner := newRunOwner(t.Context(), nil, RunClaim{ID: "overflow-unremovable-current"}, nil)
	owner.ctx = WithRunCommit(owner.ctx, sink, RunCommitBinding{SessionID: "overflow-session", WorkspaceID: "overflow-workspace"})

	_, err := owner.run(time.Second, func(ctx context.Context) (Result, error) {
		return agent.Run(ctx, Submission{Type: SubmissionUserMessage, Content: "the complete current input must remain"})
	})
	require.ErrorIs(t, err, ErrRequestEnvelopeRejected)
	require.ErrorIs(t, err, compaction.ErrRequiresTruncating)
	var rejected *llm.FinishedProviderAttemptError
	require.ErrorAs(t, err, &rejected)
	require.Equal(t, llm.FailureOverflow, rejected.Result.Failure)
	require.EqualValues(t, 1, requests.Load(), "the same or a larger request must not be dispatched")
	require.Len(t, recorder.snapshot(), 1)
	require.False(t, sink.committed.Load())
	steps, intents, receipts, _ := sink.snapshot()
	require.Equal(t, []string{"input", "terminal"}, steps)
	require.Empty(t, intents)
	require.Empty(t, receipts)
}

func TestDurableOverflowRetryRejectsProjectionThatConsumesCurrentInput(t *testing.T) {
	sink := &overflowProjectionSink{consumerTestSink: &consumerTestSink{}}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "context_length_exceeded", http.StatusBadRequest)
	}))
	defer server.Close()

	model, cleanup := buildOverflowTestModel(t, server)
	defer cleanup()
	var compactions atomic.Int32
	recorder := &attemptResultRecorder{}
	loop := NewLoopAgent(WithLLM(model), WithMaxIterations(1), WithProviderAttemptRecorder(recorder.record))
	loop.SetMidTurnCompaction(nil, overflowSummaryCompactor{
		cutThroughCurrent: true,
		onCompact:         func(context.Context, []compaction.TurnItem) { compactions.Add(1) },
	}, compaction.NewHeuristicTokenEstimator(), 10000)
	agent := NewAgentImpl("durable-overflow-current-input", loop)
	require.NoError(t, agent.SetHistoryFromSourceSnapshot(CompactionSourceSnapshot{
		Revision: "overflow-revision", BranchID: "main",
		Messages:       []AgentMessage{{Role: string(llm.RoleUser), Content: "prior durable context"}},
		SourceEntryIDs: []string{"overflow-prior-entry"},
	}))
	owner := newRunOwner(context.Background(), nil, RunClaim{ID: "overflow-current-input-run"}, nil)
	owner.ctx = WithRunCommit(owner.ctx, sink, RunCommitBinding{SessionID: "overflow-session", WorkspaceID: "overflow-workspace"})

	_, runErr := owner.run(time.Second, func(ctx context.Context) (Result, error) {
		return agent.Run(ctx, Submission{Type: SubmissionUserMessage, Content: "current durable request"})
	})
	require.ErrorIs(t, runErr, ErrDurableCompactionUnsupported)
	require.Equal(t, 1, int(requests.Load()), "a cut-through-current projection must stop before overflow retry dispatch")
	require.Equal(t, int32(1), compactions.Load(), "the rejected path must exercise durable overflow compaction")
	require.False(t, sink.committed.Load(), "an unsupported projection must not be committed")
	steps, _, _, _ := sink.snapshot()
	require.Contains(t, steps, "input")
	require.NotContains(t, steps, "compaction")
	require.Contains(t, steps, "terminal")
	require.Len(t, recorder.snapshot(), 1)
}

func TestDurableOverflowRetryFailsClosedWithoutCapturedSourceSnapshot(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "context_length_exceeded", http.StatusBadRequest)
	}))
	defer server.Close()

	model, cleanup := buildOverflowTestModel(t, server)
	defer cleanup()
	loop := NewLoopAgent(WithLLM(model), WithMaxIterations(1))
	loop.SetMidTurnCompaction(nil, overflowSummaryCompactor{}, compaction.NewHeuristicTokenEstimator(), 10000)
	agent := NewAgentImpl("durable-overflow-no-source", loop)
	owner := newRunOwner(context.Background(), nil, RunClaim{ID: "overflow-no-source-run"}, nil)
	owner.ctx = WithRunCommit(owner.ctx, &consumerTestSink{}, RunCommitBinding{SessionID: "overflow-session", WorkspaceID: "overflow-workspace"})

	_, runErr := owner.run(time.Second, func(ctx context.Context) (Result, error) {
		return agent.Run(ctx, Submission{Type: SubmissionUserMessage, Content: "current durable request"})
	})
	require.ErrorIs(t, runErr, ErrRunCommitCompactionProjectionUnavailable)
	require.Equal(t, 1, int(requests.Load()), "no second HTTP request may occur without a captured source view")
}

func buildOverflowTestModel(t *testing.T, server *httptest.Server) (llm.BaseChatModel, func()) {
	t.Helper()
	registry := llm.NewProviderRegistry()
	require.NoError(t, registry.Register(llm.NewEinoProvider(
		llm.WithProviderName("core-durable-overflow-test"),
		llm.WithHTTPClient(server.Client()),
	)))
	resolved, err := registry.SnapshotResolver().ResolveModel(context.Background(), llm.ModelRequest{
		ProviderID: "core-durable-overflow-test",
		ModelID:    "core-durable-overflow-model",
		Endpoint:   server.URL,
	})
	require.NoError(t, err)
	model, cleanup, err := resolved.Build(context.Background())
	require.NoError(t, err)
	model = llm.NewOverflowRecoveryMiddleware(llm.WithOverflowMaxRetries(3)).WrapModel(model)
	return attemptGuardedModel{BaseChatModel: model}, cleanup
}
