package compaction

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/llm"
)

const durableGrowthCorrection = "Preserve the latest verification instructions."

func durableGrowthFixture(exchanges, steerAfter int, withImage bool) []TurnItem {
	items := anchoredCurrentFixtureItems()[:2]
	runID := items[1].Runtime.Source.RunID
	appendItem := func(item TurnItem) {
		item.Runtime = llm.RuntimeMetadata{
			Source:         llm.SourceRef{Kind: llm.SourceRunTranscript, RunID: runID, TranscriptIndex: uint64(len(items) - 1)},
			ReceiptOutcome: item.ReceiptOutcome,
		}
		items = append(items, item)
	}
	for i := range exchanges {
		callID := fmt.Sprintf("evidence-%d", i)
		appendItem(TurnItem{ID: callID, Role: RoleAssistant, ToolCalls: []llm.ToolCall{{
			ID: callID, Name: "verify", Args: map[string]any{"criterion": "fixture"},
		}}})
		receipt := TurnItem{
			ID: callID + "-receipt", Role: RoleTool, ToolName: "verify", ToolCallID: callID,
			ToolResult: strings.Repeat("completed verification evidence ", 24), ReceiptOutcome: "success",
		}
		if withImage && i == exchanges-1 {
			receipt.ContentBlocks = []llm.ContentBlock{
				{Type: "text", Text: receipt.ToolResult},
				{Type: "image_url", ImageURL: &llm.ImageURL{URL: "data:image/png;base64,iVBORw0KGgo="}},
			}
		}
		appendItem(receipt)
		if i == steerAfter {
			appendItem(TurnItem{ID: "correction", Role: RoleUser, Content: durableGrowthCorrection})
		}
	}
	return items
}

func TestDurableGrowthHeadroomPreservesRecentInputsAndEvidence(t *testing.T) {
	for _, tc := range []struct {
		name        string
		steerAfter  int
		withImage   bool
		wantReserve bool
	}{
		{name: "latest correction and three exchanges stay intact", steerAfter: 7, wantReserve: true},
		{name: "the minimum cut fits but optional growth would consume the latest correction", steerAfter: 0},
		{name: "multimodal history keeps minimum cut", steerAfter: 7, withImage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := durableGrowthFixture(12, tc.steerAfter, tc.withImage)
			estimator := NewHeuristicTokenEstimator()
			hardBudget := EstimateTokens(items, estimator) - EstimateTokens(items[2:4], estimator)/2
			compactor := NewTruncatingCompactor()
			baseline, err := compactor.Compact(t.Context(), items, hardBudget, estimator)
			require.NoError(t, err)
			tuned, err := compactor.Compact(WithDurablePressureHeadroom(t.Context(), compactor), items, hardBudget, estimator)
			require.NoError(t, err)
			require.NoError(t, ValidateRunRequestIntegrity(tuned.Items))
			require.NoError(t, ValidateImageGroupRetention(items, tuned.Items))
			require.Equal(t, items[:2], tuned.Items[:2], "preserve mandatory instructions and exact original submission")
			require.Equal(t, items[len(items)-6:], tuned.Items[len(tuned.Items)-6:], "preserve three recent complete tool exchanges")
			keptCorrection := false
			for _, item := range tuned.Items {
				keptCorrection = keptCorrection || item.Role == RoleUser && item.Content == durableGrowthCorrection
			}
			require.True(t, keptCorrection)
			if tc.wantReserve {
				require.Greater(t, tuned.NewProjection.Through.TranscriptCount, baseline.NewProjection.Through.TranscriptCount)
				require.Less(t, EstimateTokens(tuned.Items, estimator), EstimateTokens(baseline.Items, estimator))
			} else {
				require.Equal(t, baseline, tuned)
			}
		})
	}
}

func BenchmarkDurableGrowthHeadroom(b *testing.B) {
	items := durableGrowthFixture(160, 130, false)
	estimator := NewHeuristicTokenEstimator()
	budget := EstimateTokens(items, estimator) - EstimateTokens(items[2:4], estimator)/2
	compactor := NewTruncatingCompactor()
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "minimum-cut", ctx: b.Context()},
		{name: "growth-reserve", ctx: WithDurablePressureHeadroom(b.Context(), compactor)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				result, err := compactor.Compact(tc.ctx, items, budget, estimator)
				if err != nil || result.NewProjection == nil {
					b.Fatalf("missing durable omission: %v", err)
				}
			}
		})
	}
}
