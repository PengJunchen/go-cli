package core

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/compaction"
	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestDurableRequestEnvelopePricesGatewayDuringTruncation(t *testing.T) {
	ctx := t.Context()
	estimator := durableRuneCountEstimator{}
	const runID = "gateway-budget-run"
	const current = "continue with the current changes"
	call := llm.ToolCall{ID: "previous", Name: "task_list", Args: map[string]any{}, ViaToolInvoke: true}
	history := []AgentMessage{
		{Role: "user", Content: strings.Repeat("earlier data ", 50)},
		{Role: "assistant", Content: strings.Repeat("discardable tail ", 30)},
		{Role: "assistant", ToolCalls: []llm.ToolCall{call}},
		{Role: "tool", ToolCallID: call.ID, ToolName: call.Name, Content: "tasks listed", ReceiptOutcome: ReceiptOutcomeSuccess},
	}
	source := CompactionSourceSnapshot{
		Revision: "gateway-budget-history", BranchID: "main", Messages: history,
		SourceEntryIDs: []string{"previous-input", "padding", "gateway-call", "gateway-receipt"},
	}
	require.NoError(t, source.Validate())
	sink := &consumerTestSink{}
	consumer := &runCommitConsumer{ctx: ctx, runID: runID, source: &source, sink: sink}

	messages := []llm.Message{{Role: llm.RoleSystem, Content: "system", Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{Kind: llm.SourceEphemeral}}}}
	for i, entry := range history {
		messages = append(messages, llm.Message{
			Role: llm.Role(entry.Role), Content: entry.Content, ToolCalls: entry.ToolCalls, ToolCallID: entry.ToolCallID, Name: entry.ToolName,
			Runtime: llm.RuntimeMetadata{ReceiptOutcome: entry.ReceiptOutcome, Source: llm.SourceRef{
				Kind: llm.SourcePriorPublished, HistoryRevision: source.Revision, BranchID: source.BranchID,
				SourceEntryID: source.SourceEntryIDs[i], PriorOrdinal: uint64(i),
			}},
		})
	}
	messages = append(messages, llm.Message{Role: llm.RoleUser, Content: current, Runtime: consumer.transcriptMetadata(0, "")})
	marker := llm.Message{Role: llm.RoleUser, Content: compaction.UntrustedSummaryContext(compaction.DurableTruncationMarker)}
	firstCut := append([]llm.Message{messages[0], marker}, messages[2:]...)
	budget, _, err := estimateProviderMessages(firstCut, estimator, 0)
	require.NoError(t, err)
	wireTokens, _, err := estimateProviderMessages(projectStableToolHistory(firstCut), estimator, 0)
	require.NoError(t, err)
	require.Greater(t, wireTokens, budget, "the first canonical cut must fit only before the gateway is projected")
	ceiling := (budget*5 + 3) / 4
	require.Equal(t, budget, fourFifthsFloor(ceiling))

	candidate := requestEnvelopeCandidate(t, llm.ModelInfo{Name: "gateway-budget-model", InputTokenLimit: 1_000_000})
	plan, compacted, currentIndex, err := prepareAdmittedRequestPlan(ctx, llm.CandidateProposal{Candidate: candidate},
		messages, len(messages)-1, preparedRequestBase{}, consumer, nil,
		compaction.NewTruncatingCompactor(), estimator, ceiling,
	)
	require.NoError(t, err)
	require.Equal(t, messages[len(messages)-1], compacted[currentIndex])
	require.Equal(t, call, compacted[2].ToolCalls[0], "the durable request must retain the canonical target and call arguments")
	require.Equal(t, call.Name, compacted[3].Name)
	require.Equal(t, tools.StableToolInvokeName, plan.Messages()[2].ToolCalls[0].Name)
	require.Equal(t, tools.StableToolInvokeName, plan.Messages()[3].Name)
	require.True(t, envelopeEstimateFits(plan.Estimate()))
	require.Len(t, consumer.projections, 1)
	require.EqualValues(t, 2, consumer.projections[0].Through.PriorHistoryCount)
}
