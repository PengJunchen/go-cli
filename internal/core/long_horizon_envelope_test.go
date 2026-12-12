package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/compaction"
	"github.com/pengjunchen/go-cli/internal/llm"
)

type longHorizonMetrics struct {
	projections            int
	appendOnlyEdges        int
	matchingPrefixMessages int
	previousMessages       int
	peakMessageEstimate    int
	totalInputEstimate     int
	sameSystem             int
	sameSchemas            int
	initialSystemBytes     int
}

// wrappedLongHorizonCompactor exercises the same durable truncation algorithm
// through its public contract, without its built-in admission tuning.
type wrappedLongHorizonCompactor struct{ compaction.Compactor }

func TestLongHorizonPreparedLoopRetainsBoundedPrefixesAcrossSteerAndCompaction(t *testing.T) {
	const ceiling = 4_500
	var baseline, tuned longHorizonMetrics
	t.Run("minimum-cut", func(t *testing.T) {
		baseline = runLongHorizonPreparedLoop(t, ceiling, 23, wrappedLongHorizonCompactor{compaction.NewTruncatingCompactor()})
	})
	t.Run("growth-reserve", func(t *testing.T) {
		tuned = runLongHorizonPreparedLoop(t, ceiling, 23, compaction.NewTruncatingCompactor())
	})
	require.Equal(t, baseline, tuned, "too little discretionary capacity leaves the original plan in place")
}

func TestLongHorizonPreparedLoopReservesGrowthDuringDurableOmission(t *testing.T) {
	for _, tc := range []struct {
		ceiling    int
		steerAfter int
	}{{ceiling: 6_000, steerAfter: 23}, {ceiling: 16_000, steerAfter: 65}} {
		t.Run(fmt.Sprintf("ceiling-%d", tc.ceiling), func(t *testing.T) {
			var baseline, tuned longHorizonMetrics
			t.Run("minimum-cut", func(t *testing.T) {
				baseline = runLongHorizonPreparedLoop(t, tc.ceiling, tc.steerAfter, wrappedLongHorizonCompactor{compaction.NewUnifiedCompactor()})
			})
			t.Run("growth-reserve", func(t *testing.T) {
				tuned = runLongHorizonPreparedLoop(t, tc.ceiling, tc.steerAfter, compaction.NewUnifiedCompactor())
			})
			require.Less(t, tuned.projections, baseline.projections/2, "leave room for the next complete exchanges")
			require.Greater(t, tuned.appendOnlyEdges, baseline.appendOnlyEdges)
			require.Greater(t, tuned.matchingPrefixMessages, baseline.matchingPrefixMessages)
			require.Greater(t, tuned.matchingPrefixMessages*baseline.previousMessages,
				baseline.matchingPrefixMessages*tuned.previousMessages, "increase the share of previous messages reusable at the same positions")
			require.Less(t, tuned.totalInputEstimate, baseline.totalInputEstimate)
		})
	}
}

func runLongHorizonPreparedLoop(t *testing.T, localCeiling, steerAfter int, compactor compaction.Compactor) longHorizonMetrics {
	t.Helper()
	const steps = 105
	const submission = "Read evidence using zz_target."
	const correction = "Prioritize zz_correction for the rest of the work."
	steering := make(chan string, 1)
	type wireRequest struct {
		Messages []json.RawMessage `json:"messages"`
		Tools    json.RawMessage   `json:"tools"`
	}
	var requestMu sync.Mutex
	var requests []wireRequest
	evidence := strings.Repeat("Verified an intermediate project check. ", 4)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var wire wireRequest
		if json.NewDecoder(request.Body).Decode(&wire) != nil || len(wire.Messages) == 0 {
			http.Error(writer, "missing fixture request", http.StatusBadRequest)
			return
		}
		requestMu.Lock()
		index := len(requests)
		requests = append(requests, wire)
		requestMu.Unlock()

		writer.Header().Set("Content-Type", "text/event-stream")
		if index == steerAfter {
			steering <- correction
		}
		if index < steps {
			writeSSERecoveryFrame(t, writer, fmt.Sprintf(
				`{"choices":[{"delta":{"content":%q,"tool_calls":[{"index":0,"id":"check-%03d","type":"function","function":{"name":"tool_search","arguments":"{\"query\":\"not_a_registered_tool\"}"}}]}}]}`,
				evidence, index))
			writeSSERecoveryFrame(t, writer, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
		} else {
			writeSSERecoveryFrame(t, writer, `{"choices":[{"delta":{"content":"verification complete"}}]}`)
			writeSSERecoveryFrame(t, writer, `{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		}
		writeSSERecoveryFrame(t, writer, "[DONE]")
	}))
	defer server.Close()

	_, base, cleanup := r3RegisterCandidate(t, llm.NewProviderRegistry(), "long-envelope-test",
		llm.ModelInfo{Name: "long-envelope-fixture", InputTokenLimit: 50_000}, server.URL, 128)
	defer cleanup()
	recorder := &r3EnvelopeDispatchRecorder{BaseChatModel: base}
	registry := newCompactToolRegistry(t)
	require.NoError(t, registry.Register(t.Context(), &schemaNameDescTool{
		name: "zz_correction", description: "priority calibration requested at a checkpoint",
	}))
	estimator := durableRuneCountEstimator{}
	loop := NewLoopAgent(WithLLM(attemptGuardedModel{BaseChatModel: recorder}), WithTools(registry), WithMaxIterations(steps+1),
		WithSystemPromptBuilder(NewDefaultSystemPromptBuilder()), WithSteeringChannel(steering)).
		WithToolSearchThreshold(compactToolVisibilityLimit).WithCompactToolVisibility(true)
	loop.SetMidTurnCompaction(nil, compactor, estimator, localCeiling)
	sink := &requestEnvelopeIndexSink{
		consumerTestSink: &consumerTestSink{},
		source:           CompactionSourceSnapshot{Revision: "long-envelope-revision", BranchID: "main"},
	}
	agent := NewAgentImpl("long-envelope", loop)
	owner := newRunOwner(t.Context(), nil, RunClaim{ID: "long-envelope-run"}, nil)
	owner.ctx = WithRunCommit(owner.ctx, sink, RunCommitBinding{SessionID: "long-envelope-session", WorkspaceID: "long-envelope-workspace"})
	result, err := owner.run(15*time.Second, func(ctx context.Context) (Result, error) {
		return agent.Run(ctx, Submission{Type: SubmissionUserMessage, Content: submission})
	})

	plans := recorder.snapshot()
	requestMu.Lock()
	wire := append([]wireRequest(nil), requests...)
	requestMu.Unlock()
	sameSystem, sameSchemas, appendOnly := 0, 0, 0
	matchingPrefixMessages, previousMessages, peakMessageEstimate, totalInputEstimate := 0, 0, 0, 0
	for i, request := range wire {
		if i == 0 {
			continue
		}
		previous := wire[i-1]
		if bytes.Equal(previous.Messages[0], request.Messages[0]) {
			sameSystem++
		}
		if bytes.Equal(previous.Tools, request.Tools) {
			sameSchemas++
		}
		prefix := 0
		for prefix < min(len(previous.Messages), len(request.Messages)) && bytes.Equal(previous.Messages[prefix], request.Messages[prefix]) {
			prefix++
		}
		matchingPrefixMessages += prefix
		previousMessages += len(previous.Messages)
		if prefix == len(previous.Messages) {
			appendOnly++
		}
	}
	for _, dispatch := range plans {
		estimate := dispatch.plan.Estimate()
		peakMessageEstimate = max(peakMessageEstimate, estimate.AccountedMessages.Tokens)
		totalInputEstimate += estimate.AccountedMessages.Tokens + estimate.ToolSchemas.Tokens + estimate.ProtocolFraming.Tokens
	}
	commits, intents, receipts, terminal := sink.snapshot()
	compactions := 0
	for _, commit := range commits {
		if commit == "compaction" {
			compactions++
		}
	}
	initialSystemBytes := 0
	if len(plans) > 0 && len(plans[0].messages) > 0 {
		initialSystemBytes = len(plans[0].messages[0].Content)
	}
	t.Logf("requests=%d initial_system_bytes=%d same_system=%d same_schemas=%d append_only=%d matched_message_prefix=%d/%d peak_message_estimate=%d total_input_estimate=%d projections=%d",
		len(wire), initialSystemBytes, sameSystem, sameSchemas, appendOnly, matchingPrefixMessages, previousMessages, peakMessageEstimate, totalInputEstimate, compactions)
	require.NoError(t, err)
	require.Equal(t, "verification complete", result.Message)
	require.Len(t, wire, steps+1)
	require.Len(t, plans, steps+1)
	require.NotNil(t, terminal)
	require.Equal(t, RunOutcomeSuccess, terminal.Outcome)
	require.Len(t, intents, steps)
	require.Len(t, receipts, steps)
	require.Positive(t, compactions)
	require.Positive(t, appendOnly)
	require.Less(t, appendOnly, steps, "durable omission must eventually change the message prefix")
	// The only intentional early-prefix change is the capability ranking
	// after a real user steer. Compaction itself leaves both headers stable.
	require.GreaterOrEqual(t, sameSystem, steps-1)
	require.Equal(t, steps-1, sameSchemas)
	require.NotContains(t, string(wire[steerAfter].Tools), "zz_correction")
	require.Contains(t, string(wire[steerAfter+1].Tools), "zz_correction")
	require.Contains(t, string(wire[steps].Tools), "zz_correction", "the steering selection survives later history reduction")
	require.Equal(t, correction, lastUserQuery(plans[steerAfter+1].messages), "the next request sees the delivered correction")
	for i, dispatch := range plans {
		estimate := dispatch.plan.Estimate()
		require.True(t, envelopeEstimateFits(estimate), "step %d", i)
		require.LessOrEqual(t, estimate.AccountedMessages.Tokens, fourFifthsFloor(localCeiling))
		require.NoError(t, compaction.ValidateRunRequestIntegrity(messagesToTurnItems(dispatch.messages)), "step %d", i)
		require.Equal(t, submission, dispatch.messages[1].Content, "step %d must retain the exact current input", i)
	}
	return longHorizonMetrics{
		projections: compactions, appendOnlyEdges: appendOnly, matchingPrefixMessages: matchingPrefixMessages,
		previousMessages: previousMessages, peakMessageEstimate: peakMessageEstimate, totalInputEstimate: totalInputEstimate,
		sameSystem: sameSystem, sameSchemas: sameSchemas, initialSystemBytes: initialSystemBytes,
	}
}
