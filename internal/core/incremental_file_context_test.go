package core

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestIncrementalFileContextCompactedOrTruncatedAnchors(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "fixture.go")
	text := strings.Repeat("source line to retain\n", 80)
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	ctx := tools.WithFileContextRun(t.Context())
	reg := tools.NewDefaultToolRegistry()
	require.NoError(t, tools.RegisterDefaults(ctx, reg, tools.WithRegisteredIncrementalFileContext(), tools.WithRegisteredPathWhitelist([]string{root})))
	firstCall, firstTool := incrementalFileContextRead(ctx, t, reg, path, "first")
	secondCall, secondTool := incrementalFileContextRead(ctx, t, reg, path, "second")
	input := llm.Message{Role: llm.RoleUser, Content: "read fixture"}
	firstAssistant := llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{firstCall}}
	secondAssistant := llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{secondCall}}

	canonical := []llm.Message{input, firstAssistant, firstTool, secondAssistant, secondTool}
	projected := projectIncrementalFileReads(ctx, canonical)
	require.Contains(t, projected[4].Content, "unchanged from receipt \"first\"")
	require.Equal(t, text, canonical[4].Content)

	truncated := append([]llm.Message(nil), canonical...)
	truncated[2].Content = text[:300] + successfulReceiptTruncatedMarker
	require.Equal(t, text, projectIncrementalFileReads(ctx, truncated)[4].Content)
	compacted := []llm.Message{{Role: llm.RoleUser, Content: "compacted summary", Runtime: llm.RuntimeMetadata{CompactionMarker: true}}, secondAssistant, secondTool}
	require.Equal(t, text, projectIncrementalFileReads(ctx, compacted)[2].Content)

	parallel := []llm.Message{input, {Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{firstCall, secondCall}}, firstTool, secondTool}
	require.Equal(t, text, projectIncrementalFileReads(ctx, parallel)[3].Content)

	child := tools.WithFileContextRun(ctx)
	require.Equal(t, text, projectIncrementalFileReads(child, canonical)[4].Content)
}

func TestIncrementalFileContextFilesystemReadFailureForcesFreshText(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "fixture.go")
	text := strings.Repeat("source line to retain\n", 80)
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	ctx := tools.WithFileContextRun(t.Context())
	reg := tools.NewDefaultToolRegistry()
	require.NoError(t, tools.RegisterDefaults(ctx, reg, tools.WithRegisteredIncrementalFileContext(), tools.WithRegisteredPathWhitelist([]string{root})))
	firstCall, firstTool := incrementalFileContextRead(ctx, t, reg, path, "first")
	require.NoError(t, os.Remove(path))
	reader, err := reg.Get(ctx, "read")
	require.NoError(t, err)
	_, err = reader.Execute(ctx, tools.ToolCall{ID: "missing", Name: "read", Args: map[string]any{"path": path}})
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
	retryCall, retryTool := incrementalFileContextRead(ctx, t, reg, path, "retry")
	canonical := []llm.Message{
		{Role: llm.RoleUser, Content: "read fixture"},
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{firstCall}}, firstTool,
		{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{retryCall}}, retryTool,
	}
	projected := projectIncrementalFileReads(ctx, canonical)
	require.Equal(t, text, projected[4].Content)
	acceptIncrementalFileReads(ctx, projected)
	lastCall, lastTool := incrementalFileContextRead(ctx, t, reg, path, "last")
	canonical = append(canonical, llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{lastCall}}, lastTool)
	require.Contains(t, projectIncrementalFileReads(ctx, canonical)[6].Content, "unchanged from receipt \"retry\"")
}

func incrementalFileContextRead(ctx context.Context, t *testing.T, registry tools.ToolRegistry, path, id string) (llm.ToolCall, llm.Message) {
	t.Helper()
	arguments := map[string]any{"path": path}
	reader, err := registry.Get(ctx, "read")
	require.NoError(t, err)
	result, err := reader.Execute(ctx, tools.ToolCall{ID: id, Name: "read", Args: arguments})
	require.NoError(t, err)
	return llm.ToolCall{ID: id, Name: "read", Args: arguments}, llm.Message{
		Role: llm.RoleTool, Name: "read", ToolCallID: id, Content: result.Output,
		Runtime: llm.RuntimeMetadata{ReceiptOutcome: ReceiptOutcomeSuccess},
	}
}
