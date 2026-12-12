package llm

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepeatedResponsePermitDoesNotResetHistory(t *testing.T) {
	var nextID int
	inner := &mockModel{generateFn: func(context.Context, []Message, ...Option) (*Message, error) {
		nextID++
		return quietWaitTestResponse(strconv.Itoa(nextID), 0), nil
	}}
	model := NewLoopDetectionModelMiddleware().WrapModel(inner)
	ctx := t.Context()
	_, err := model.Generate(ctx, nil)
	require.NoError(t, err)
	previous, err := model.Generate(ctx, nil)
	require.NoError(t, err)

	var consumed int
	permitted := WithRepeatedResponsePermit(ctx, *previous, func(context.Context) bool { consumed++; return true })
	response, err := model.Generate(permitted, nil)
	require.NoError(t, err)
	require.Equal(t, "3", response.ToolCalls[0].ID)
	require.Equal(t, 1, consumed)
	_, err = model.Generate(permitted, nil)
	require.ErrorContains(t, err, "count=4")
	require.Equal(t, 1, consumed)
}

func TestRepeatedResponsePermitOnlyAppliesToNextInvocation(t *testing.T) {
	var nextID int
	inner := &mockModel{generateFn: func(context.Context, []Message, ...Option) (*Message, error) {
		nextID++
		return quietWaitTestResponse(strconv.Itoa(nextID), 0), nil
	}}
	model := NewLoopDetectionModelMiddleware().WrapModel(inner)
	previous, err := model.Generate(t.Context(), nil)
	require.NoError(t, err)
	permitted := WithRepeatedResponsePermit(t.Context(), *previous, func(context.Context) bool {
		t.Fatal("a permit must be unused below the threshold and discarded before a second model invocation")
		return false
	})
	_, err = model.Generate(permitted, nil)
	require.NoError(t, err)
	_, err = model.Generate(permitted, nil)
	require.ErrorContains(t, err, "count=3")
}

func TestRepeatedResponsePermitCannotCarryOverFromContinuation(t *testing.T) {
	inner := &mockModel{generateFn: func(context.Context, []Message, ...Option) (*Message, error) {
		return quietWaitTestResponse("candidate", 0), nil
	}}
	model := NewLoopDetectionModelMiddleware().WrapModel(inner)
	for i := 0; i < 2; i++ {
		_, err := model.Generate(t.Context(), nil)
		require.NoError(t, err)
	}
	permitted := WithRepeatedResponsePermit(t.Context(), *quietWaitTestResponse("prior", 0), func(context.Context) bool {
		t.Fatal("a permit must neither authorize continuation nor survive the attempted invocation")
		return false
	})
	_, err := model.Generate(WithContinuationNoReplay(permitted), nil)
	require.ErrorContains(t, err, "count=3")
	_, err = model.Generate(permitted, nil)
	require.ErrorContains(t, err, "count=4")
}

func TestRepeatedResponsePermitRejectsDifferentOrIncompleteCandidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Message)
	}{
		{name: "different arguments", change: func(msg *Message) { msg.ToolCalls[0].Args = map[string]any{"offset": 19} }},
		{name: "ordinary tool", change: func(msg *Message) { msg.ToolCalls[0].Name = "read" }},
		{name: "reused call ID", change: func(msg *Message) { msg.ToolCalls[0].ID = "prior" }},
		{name: "truncated", change: func(msg *Message) { msg.FinishReason = "length" }},
		{name: "additional call", change: func(msg *Message) {
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{ID: "extra", Name: "bash", Args: map[string]any{"command": "true"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := &mockModel{generateFn: func(context.Context, []Message, ...Option) (*Message, error) {
				candidate := quietWaitTestResponse("candidate", 0)
				tc.change(candidate)
				return candidate, nil
			}}
			model := NewLoopDetectionModelMiddleware().WrapModel(inner)
			for i := 0; i < 2; i++ {
				_, err := model.Generate(t.Context(), nil)
				require.NoError(t, err)
			}
			permitted := WithRepeatedResponsePermit(t.Context(), *quietWaitTestResponse("prior", 0), func(context.Context) bool {
				t.Fatal("a different or incomplete response must not consume the permit")
				return false
			})
			_, err := model.Generate(permitted, nil)
			require.ErrorContains(t, err, "count=3")
		})
	}
}

func quietWaitTestResponse(id string, offset int) *Message {
	return &Message{FinishReason: "tool_calls", ToolCalls: []ToolCall{{
		ID: id, Name: "process_session", Args: map[string]any{"operation": "read", "wait_ms": 1000, "offset": offset},
	}}}
}
