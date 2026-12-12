package llm

import (
	"context"
	"sync/atomic"
)

type repeatedResponsePermitKey struct{}

type repeatedResponsePermit struct {
	fingerprint string
	priorCallID string
	claimed     atomic.Bool
	consume     func(context.Context) bool
}

// WithRepeatedResponsePermit supplies one next model invocation with a
// caller-owned permit for an exact, complete repeated tool response. The
// caller consumes its run budget only if the detector would reject it.
func WithRepeatedResponsePermit(ctx context.Context, previous Message, consume func(context.Context) bool) context.Context {
	eligible := &RepeatedResponseError{}
	markCompleteRepeatedToolResponse(eligible, previous.FinishReason, previous.ToolCalls)
	if consume == nil || previous.Content != "" || !eligible.eligible {
		return ctx
	}
	fingerprint, err := responseFingerprint(previous.Content, previous.ToolCalls)
	if err != nil {
		return ctx
	}
	return context.WithValue(ctx, repeatedResponsePermitKey{}, &repeatedResponsePermit{
		fingerprint: fingerprint, priorCallID: previous.ToolCalls[0].ID, consume: consume,
	})
}

func claimRepeatedResponsePermit(ctx context.Context) *repeatedResponsePermit {
	permit, _ := ctx.Value(repeatedResponsePermitKey{}).(*repeatedResponsePermit)
	if permit == nil || !permit.claimed.CompareAndSwap(false, true) || ctx.Err() != nil || ContinuationNoReplay(ctx) {
		return nil
	}
	return permit
}

func (permit *repeatedResponsePermit) allows(ctx context.Context, err error, calls []ToolCall) bool {
	repeated, ok := err.(*RepeatedResponseError)
	// eligible attests that calls contains exactly one complete tool call.
	return permit != nil && ok && repeated.eligible && ctx.Err() == nil &&
		repeated.fingerprint == permit.fingerprint && calls[0].ID != permit.priorCallID && permit.consume(ctx)
}
