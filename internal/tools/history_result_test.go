package tools

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHistoryResultPagesOriginalUTF8AndRequiresRunLookup(t *testing.T) {
	tool := NewHistoryResultTool(nil)
	reference := rand.Text()
	call := ToolCall{ID: "read-history", Args: map[string]any{"reference": reference}}
	_, err := tool.Execute(t.Context(), call)
	require.Error(t, err)
	text := strings.Repeat("🙂你\n\u0000", 400)
	ctx := WithHistoryResultLookup(t.Context(), func(_ context.Context, id string) (string, bool) {
		return text, id == reference
	})
	var reconstructed strings.Builder
	for {
		result, err := tool.Execute(ctx, call)
		require.NoError(t, err)
		require.Equal(t, call.ID, result.ToolCallID)
		var page historyResultPage
		require.NoError(t, json.Unmarshal([]byte(result.Output), &page))
		require.LessOrEqual(t, len(result.Output), 3600)
		reconstructed.WriteString(page.Text)
		if page.NextOffset == nil {
			break
		}
		call.Args["offset"] = float64(*page.NextOffset)
	}
	require.Equal(t, text, reconstructed.String())
	call.Args["offset"] = float64(1)
	_, err = tool.Execute(ctx, call)
	require.Error(t, err)
	call.Args["offset"] = float64(0)
	_, err = tool.Execute(WithHistoryResultLookup(ctx, nil), call)
	require.Error(t, err)
}
