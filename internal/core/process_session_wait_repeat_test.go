package core

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

type unversionedQuietWaitRegistry struct{ tools.ToolRegistry }

func TestProcessSessionQuietWaitPermitRequiresUnchangedScope(t *testing.T) {
	registry := tools.NewDefaultToolRegistry()
	versioned, ok := registry.(interface{ Version() int })
	require.True(t, ok)
	ctx := WithProcessSessionQuietWaitRepeat(WithRunGenerationMetadata(t.Context(), RunGenerationMetadata{GenerationID: "runtime"}), true)
	scope := quietWaitScope(ctx, 1, versioned.Version())
	previous := &completedProcessSessionQuietWait{
		response: llm.Message{FinishReason: "tool_calls", ToolCalls: []llm.ToolCall{{
			ID: "read", Name: tools.ProcessSessionToolName, Args: map[string]any{"operation": "read", "wait_ms": 1000},
		}}},
		proof: &tools.PreparedProcessSessionQuietWait{}, scope: scope,
	}
	var used atomic.Int32
	require.NotSame(t, ctx, previous.permit(ctx, registry, scope, &used), "the stable scope can arm a permit; the real proof is revalidated at consumption")
	t.Run("input change", func(t *testing.T) {
		changed := quietWaitScope(ctx, 2, versioned.Version())
		require.Same(t, ctx, previous.permit(ctx, registry, changed, &used))
	})
	t.Run("runtime generation change", func(t *testing.T) {
		changedCtx := WithRunGenerationMetadata(ctx, RunGenerationMetadata{GenerationID: "replacement"})
		changed := quietWaitScope(changedCtx, 1, versioned.Version())
		require.Same(t, changedCtx, previous.permit(changedCtx, registry, changed, &used))
	})
	t.Run("unversioned or changed catalog", func(t *testing.T) {
		require.Same(t, ctx, previous.permit(ctx, unversionedQuietWaitRegistry{registry}, scope, &used))
		changed := quietWaitScope(ctx, 1, versioned.Version()+1)
		require.Same(t, ctx, previous.permit(ctx, registry, changed, &used))
	})
	t.Run("strict or cancelled invocation", func(t *testing.T) {
		changedCtx := WithProcessSessionQuietWaitRepeat(ctx, false)
		require.Same(t, changedCtx, previous.permit(changedCtx, registry, scope, &used))
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		require.Same(t, cancelled, previous.permit(cancelled, registry, scope, &used))
	})
	used.Store(maxProcessSessionQuietWaitRepeats)
	require.Same(t, ctx, previous.permit(ctx, registry, scope, &used))
}
