package core

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/pengjunchen/go-cli/internal/tools"
)

func TestSystemPromptIncludesSubagentStrategy(t *testing.T) {
	builder := NewDefaultSystemPromptBuilder()
	prompt := builder.Build(context.Background(), SystemPromptOptions{Tools: []tools.ToolDefinition{&nameDescTool{name: "dispatch_subagent"}}})

	assert.Contains(t, prompt, "Sub-Agent Delegation Strategy")
	assert.Contains(t, prompt, "dispatch_subagent")
	assert.Contains(t, prompt, "researcher")
	assert.Contains(t, prompt, "implementer")
	assert.Contains(t, prompt, "reviewer")
	assert.Contains(t, prompt, "tester")
}

func TestSystemPromptSubagentStrategyContainsRecursionConstraints(t *testing.T) {
	builder := NewDefaultSystemPromptBuilder()
	prompt := builder.Build(context.Background(), SystemPromptOptions{Tools: []tools.ToolDefinition{&nameDescTool{name: "dispatch_subagent"}}})

	assert.Contains(t, prompt, "Recursion constraints")
	assert.Contains(t, prompt, "depth limit")
	assert.Contains(t, prompt, "tool whitelist")
}

func TestSystemPromptSubagentStrategyContainsAggregationGuidelines(t *testing.T) {
	builder := NewDefaultSystemPromptBuilder()
	prompt := builder.Build(context.Background(), SystemPromptOptions{Tools: []tools.ToolDefinition{&nameDescTool{name: "dispatch_subagent"}}})

	idx := strings.Index(prompt, "Result aggregation guidelines")
	assert.Greater(t, idx, 0, "prompt should contain result aggregation guidelines")
	rest := prompt[idx:]
	assert.Contains(t, rest, "parallel")
	assert.Contains(t, rest, "synthesize")
}

func TestSubagentStrategyKeepsCoupledWorkAndFinalVerificationWithParent(t *testing.T) {
	builder := NewDefaultSystemPromptBuilder()
	prompt := builder.Build(t.Context(), SystemPromptOptions{Tools: []tools.ToolDefinition{tools.NewSubagentTool(nil)}})

	assert.Contains(t, prompt, "Follow user and project delegation requirements")
	assert.Contains(t, prompt, "Handle short lookups, tightly coupled edits, and final integrated verification yourself")
	assert.Contains(t, prompt, "Delegate self-contained work that can gather evidence independently or benefits from separate context")
	assert.Contains(t, prompt, "resolve conflicts, verify integrated changes as needed, and report what remains unverified")
}
