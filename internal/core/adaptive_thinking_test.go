package core

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/llm"
)

func TestAdaptiveThinkingPreservesActiveWorkThroughShortFollowups(t *testing.T) {
	history := []AgentMessage{
		{Role: "user", Content: "Diagnose the intermittent deadlock and verify the concurrency invariants."},
		{Role: "assistant", Content: "The logs point to the lock order."},
		{Role: "user", Content: "Go on."},
		{Role: "assistant", Content: "The inversion occurs during shutdown."},
	}
	for _, followup := range []string{"Continue.", "Why?", "Yes", "继续"} {
		t.Run(followup, func(t *testing.T) {
			require.Equal(t, llm.ThinkingHigh, initialThinkingLevel(followup, history, false))
		})
	}
	require.Equal(t, llm.ThinkingLow, initialThinkingLevel("What is 2 + 2?", history, false))
}

func TestInheritedSubagentConversationIsBoundedAndExcludesRuntimeData(t *testing.T) {
	ctx := withSubagentParentMessages(t.Context(), []llm.Message{
		{Role: llm.RoleUser, Content: "private oversized older text " + string(make([]byte, 20<<10))},
		{Role: llm.RoleSystem, Content: "private parent policy"},
		{Role: llm.RoleUser, Content: "current branch prose"},
		{Role: llm.RoleAssistant, Content: "private action prose", ToolCalls: []llm.ToolCall{{Name: "write", Args: `{"secret":"private arguments"}`}}},
		{Role: llm.RoleTool, Content: "private tool result"},
		{Role: llm.RoleUser, Content: "private summary", Runtime: llm.RuntimeMetadata{Source: llm.SourceRef{Kind: llm.SourceRunSummary}}},
		{Role: llm.RoleAssistant, Content: "current branch reply"},
	})
	prompt, err := inheritedSubagentPrompt(ctx, "perform the delegated task", "inherit")
	require.NoError(t, err)
	require.Contains(t, prompt, "current branch prose")
	require.Contains(t, prompt, "current branch reply")
	require.NotContains(t, prompt, "private")
	require.True(t, strings.HasSuffix(prompt, delegatedTaskSeparator+"perform the delegated task"))
}

func TestNestedInheritedConversationDoesNotRedelegateAncestorReferences(t *testing.T) {
	ctx := llm.WithRequestPurpose(t.Context(), llm.RequestPurposeSubagent)
	parent := PrependSubagentLineage(delegatedContextHeader+"private ancestor conversation"+delegatedTaskSeparator+"direct parent brief", "private ancestor lineage")
	ctx = withSubagentParentMessages(ctx, []llm.Message{{Role: llm.RoleUser, Content: parent}})
	prompt, err := inheritedSubagentPrompt(ctx, "nested brief", "inherit")
	require.NoError(t, err)
	require.Contains(t, prompt, "direct parent brief")
	require.NotContains(t, prompt, "private ancestor")
}
