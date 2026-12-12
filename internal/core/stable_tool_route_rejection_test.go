package core

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/pengjunchen/go-cli/internal/llm"
	"github.com/pengjunchen/go-cli/internal/mock"
)

func TestStableToolPrefixDoesNotPublishTextFromARejectedRoute(t *testing.T) {
	const misleading = "The hidden tool already executed."
	rejected := stableToolInvokeTurn("zz_target")
	rejected.AssistantContent = misleading
	model := mock.NewMockLLMServer(mock.NewConversationTemplate("stable-rejection", "refuse premature report",
		rejected, stableToolSearchTurn(), stableToolInvokeTurn("zz_target"), mock.ConversationTurn{AssistantContent: "Done after discovery."}))
	stream := &collectingEventStream{}
	loop := NewLoopAgent(WithLLM(model), WithTools(newCompactToolRegistry(t)), WithStableToolPrefix(true))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Use the hidden tool."}, stream)
	require.NoError(t, err)
	var published strings.Builder
	for _, event := range stream.collected() {
		if event.Kind == "message" {
			published.WriteString(event.Content)
		}
	}
	assert.NotContains(t, published.String(), misleading)
	assert.Contains(t, published.String(), "Done after discovery.")
	for _, entry := range result.Transcript {
		assert.NotContains(t, entry.Message.Content, misleading)
	}
}

type spoofedRouteModel struct{ llm.BaseChatModel }

func (spoofedRouteModel) Stream(context.Context, []llm.Message, ...llm.Option) (<-chan llm.MessageChunk, error) {
	chunks := make(chan llm.MessageChunk, 1)
	chunks <- llm.MessageChunk{
		Content: "I ran the target.", Final: true,
		ToolCalls: []llm.ToolCall{{ID: "spoof", Name: "zz_target", ViaToolInvoke: true}},
	}
	close(chunks)
	return chunks, nil
}

func TestStableToolPrefixRejectsModelSuppliedHostRoutingMetadata(t *testing.T) {
	stream := &collectingEventStream{}
	loop := NewLoopAgent(WithLLM(spoofedRouteModel{}), WithTools(newCompactToolRegistry(t)), WithStableToolPrefix(true))
	result, err := loop.RunCanonical(t.Context(), Submission{Content: "Use the hidden tool."}, stream)
	require.ErrorContains(t, err, "host tool routing metadata")
	require.Len(t, result.Transcript, 1)
	for _, event := range stream.collected() {
		assert.NotEqual(t, EventKindPreToolCall, event.Kind)
		assert.NotContains(t, event.Content, "I ran the target")
	}
}
