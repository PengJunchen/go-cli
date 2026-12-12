// Package llm middleware_timeout.go - TimeoutModelMiddleware enforces total and
// per-chunk timeouts on a BaseChatModel.
package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// TimeoutModelMiddleware enforces a total deadline on Generate/Stream and a
// per-chunk idle timeout on Stream. When either timeout fires the context is
// canceled so the underlying model can clean up promptly.
type TimeoutModelMiddleware struct {
	totalTimeout       time.Duration
	streamChunkTimeout time.Duration
	logger             *slog.Logger
}

// Compile-time assertion that TimeoutModelMiddleware satisfies ModelMiddleware.
var _ ModelMiddleware = (*TimeoutModelMiddleware)(nil)

// TimeoutOption configures TimeoutModelMiddleware at construction time.
type TimeoutOption func(*TimeoutModelMiddleware)

// WithTotalTimeout sets the overall deadline for a single Generate or Stream
// call.
func WithTotalTimeout(d time.Duration) TimeoutOption {
	return func(m *TimeoutModelMiddleware) { m.totalTimeout = d }
}

// WithStreamChunkTimeout sets the maximum idle period between consecutive
// stream chunks.
func WithStreamChunkTimeout(d time.Duration) TimeoutOption {
	return func(m *TimeoutModelMiddleware) { m.streamChunkTimeout = d }
}

// WithTimeoutLogger overrides the default logger.
func WithTimeoutLogger(logger *slog.Logger) TimeoutOption {
	return func(m *TimeoutModelMiddleware) { m.logger = logger }
}

// NewTimeoutModelMiddleware creates a TimeoutModelMiddleware with sensible
// defaults: 30s total timeout, 10s chunk timeout.
func NewTimeoutModelMiddleware(opts ...TimeoutOption) *TimeoutModelMiddleware {
	m := &TimeoutModelMiddleware{
		totalTimeout:       30 * time.Second,
		streamChunkTimeout: 10 * time.Second,
		logger:             slog.Default(),
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// Name returns "timeout".
func (m *TimeoutModelMiddleware) Name() string { return "timeout" }

// WrapModel returns a BaseChatModel that enforces timeouts.
func (m *TimeoutModelMiddleware) WrapModel(next BaseChatModel) BaseChatModel {
	return &timeoutModel{
		next:               next,
		totalTimeout:       m.totalTimeout,
		streamChunkTimeout: m.streamChunkTimeout,
		logger:             m.logger,
	}
}

// timeoutModel is the wrapped BaseChatModel produced by TimeoutModelMiddleware.
type timeoutModel struct {
	next               BaseChatModel
	totalTimeout       time.Duration
	streamChunkTimeout time.Duration
	logger             *slog.Logger
}

// Compile-time assertion that timeoutModel satisfies BaseChatModel.
var _ BaseChatModel = (*timeoutModel)(nil)

type localModelRequestTimeout struct{ cause error }

func (e *localModelRequestTimeout) Error() string { return e.cause.Error() }
func (e *localModelRequestTimeout) Unwrap() error { return e.cause }

const maxModelTimeoutErrorDepth = 32

// IsLocalModelRequestTimeout identifies the stock model middleware's own
// request budget expiry. A transport, caller deadline, or combined failure
// cannot independently attest this outcome.
func IsLocalModelRequestTimeout(err error) bool {
	for depth := 0; err != nil && depth < maxModelTimeoutErrorDepth; depth++ {
		if outcome, ok := err.(interface{ OutcomeUnknown() bool }); ok && outcome.OutcomeUnknown() {
			return false
		}
		if timeout, ok := err.(*localModelRequestTimeout); ok {
			return timeout != nil && timeout.cause != nil
		}
		err = errors.Unwrap(err)
	}
	return false
}

// Only the deadline cause installed for this request or an unambiguous
// cancellation can accompany a proven budget expiry. Leave independent,
// joined and unknown failures intact.
func modelRequestStoppedByBudget(err, budgetCause error) bool {
	for depth := 0; err != nil && depth < maxModelTimeoutErrorDepth; depth++ {
		if outcome, ok := err.(interface{ OutcomeUnknown() bool }); ok && outcome.OutcomeUnknown() {
			return false
		}
		if err == budgetCause || err == context.Canceled || err == context.DeadlineExceeded {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}

// Generate wraps the context with totalTimeout before calling next. If the
// context deadline is exceeded, a wrapped timeout error is returned.
func (t *timeoutModel) Generate(ctx context.Context, msgs []Message, opts ...Option) (*Message, error) {
	parent := ctx
	expired := &localModelRequestTimeout{cause: fmt.Errorf("timeout: generate exceeded %s: %w", t.totalTimeout, context.DeadlineExceeded)}
	ctx, cancel := context.WithTimeoutCause(ctx, t.totalTimeout, expired)
	defer cancel()

	msg, err := t.next.Generate(ctx, msgs, opts...)
	if ctx.Err() != nil {
		t.logger.Debug("middleware.timeout",
			"op", "generate",
			"status", "timeout",
			"total", t.totalTimeout.String(),
		)
		if parent.Err() == nil && context.Cause(ctx) == expired && (err == nil || modelRequestStoppedByBudget(err, expired)) {
			return nil, expired
		}
		return nil, fmt.Errorf("timeout: generate exceeded %s: %w", t.totalTimeout, ctx.Err())
	}
	return msg, err
}

// Stream starts the totalTimeout budget before calling the wrapped model and
// monitors chunk arrival times. If no chunk arrives within streamChunkTimeout
// the context is canceled and the output channel is closed. Initial setup errors
// are returned directly; mid-stream timeouts manifest as a closed output channel.
func (t *timeoutModel) Stream(ctx context.Context, msgs []Message, opts ...Option) (<-chan MessageChunk, error) {
	parentCtx := ctx
	totalErr := &localModelRequestTimeout{cause: fmt.Errorf("timeout: stream exceeded %s: %w", t.totalTimeout, context.DeadlineExceeded)}
	budgetCause := NewLocalStreamAbortCause(totalErr)
	budgetCtx, stopBudget := context.WithTimeoutCause(
		parentCtx,
		t.totalTimeout,
		budgetCause,
	)
	ownBudgetExpired := func() bool { return parentCtx.Err() == nil && context.Cause(budgetCtx) == budgetCause }
	streamCtx, cancel := context.WithCancelCause(budgetCtx)
	attemptCause := func(fallback error) error {
		if cause := context.Cause(streamCtx); cause != nil {
			return cause
		}
		if cause := context.Cause(parentCtx); cause != nil {
			cancel(cause)
			return cause
		}
		if cause := context.Cause(budgetCtx); cause != nil {
			cancel(cause)
			return cause
		}
		if parentCtx.Err() != nil {
			cancel(parentCtx.Err())
			return parentCtx.Err()
		}
		if budgetCtx.Err() != nil {
			cancel(budgetCtx.Err())
			return budgetCtx.Err()
		}
		if fallback != nil {
			cancelStreamAttempt(parentCtx, cancel, fallback)
			if cause := context.Cause(streamCtx); cause != nil {
				return cause
			}
			return NewLocalStreamAbortCause(fallback)
		}
		return nil
	}
	abortSetup := func(source <-chan MessageChunk, failure error) error {
		firstCause := attemptCause(failure)
		resultErr := failure
		if firstCause != nil {
			if failure == nil {
				resultErr = firstCause
			} else if !errors.Is(firstCause, failure) {
				// Preserve a prior immutable context cause while retaining a
				// later setup error for errors.Is/errors.As classification.
				resultErr = errors.Join(firstCause, failure)
			}
			// If the setup failure caused this attempt cancellation, keep the
			// original error as the primary returned error.
		}
		if firstCause == budgetCause && ownBudgetExpired() && modelRequestStoppedByBudget(failure, budgetCause) {
			resultErr = &localModelRequestTimeout{cause: resultErr}
		}
		drainMessageChunks(source)
		cancel(nil)
		stopBudget()
		return resultErr
	}

	ch, err := t.next.Stream(streamCtx, msgs, opts...)
	if err != nil {
		return nil, abortSetup(ch, err)
	}
	if ch == nil {
		err = fmt.Errorf("timeout: model returned a nil stream")
		return nil, abortSetup(nil, err)
	}
	if parentCtx.Err() != nil || budgetCtx.Err() != nil {
		return nil, abortSetup(ch, nil)
	}

	out := make(chan MessageChunk, 64)
	go func() {
		defer func() {
			cancel(nil)
			stopBudget()
			close(out)
		}()
		var finalChunk *MessageChunk
		terminalErrorSent := false
		emitError := func(err error) {
			if err == nil || terminalErrorSent {
				return
			}
			terminalErrorSent = true
			// On cancellation, retain the failure marker even when a slow
			// consumer left the bounded output queue full. Buffered partial
			// chunks may be dropped, but a timeout can never look successful.
			if len(out) == cap(out) {
				select {
				case <-out:
				default:
				}
			}
			select {
			case out <- MessageChunk{Error: err}:
			default:
			}
		}

		chunkTimer := time.NewTimer(t.streamChunkTimeout)
		defer chunkTimer.Stop()
		fail := func(failure error) {
			emitError(failure)
			cancelStreamAttempt(parentCtx, cancel, failure)
			drainMessageChunks(ch)
		}

		for {
			select {
			case <-parentCtx.Done():
				t.logger.Debug("middleware.timeout",
					"op", "stream",
					"status", "canceled",
				)
				cause := context.Cause(parentCtx)
				if cause == nil {
					cause = parentCtx.Err()
				}
				fail(fmt.Errorf("timeout: stream canceled: %w", cause))
				return
			case <-budgetCtx.Done():
				if parentCtx.Err() != nil {
					cause := context.Cause(parentCtx)
					if cause == nil {
						cause = parentCtx.Err()
					}
					fail(fmt.Errorf("timeout: stream canceled: %w", cause))
					return
				}
				t.logger.Debug("middleware.timeout",
					"op", "stream",
					"status", "timeout",
					"reason", "total",
				)
				fail(totalErr)
				return
			case <-chunkTimer.C:
				if callerCause := context.Cause(parentCtx); callerCause != nil {
					fail(fmt.Errorf("timeout: stream canceled: %w", callerCause))
					return
				}
				t.logger.Debug("middleware.timeout",
					"op", "stream",
					"status", "timeout",
					"reason", "chunk_idle",
				)
				idleErr := fmt.Errorf("timeout: stream idle exceeded %s: %w", t.streamChunkTimeout, context.DeadlineExceeded)
				fail(&localModelRequestTimeout{cause: idleErr})
				return
			case chunk, ok := <-ch:
				if (!ok || chunk.Error != nil) && ownBudgetExpired() && (!ok || modelRequestStoppedByBudget(chunk.Error, budgetCause)) {
					fail(totalErr)
					return
				}
				if !ok {
					if finalChunk == nil {
						emitError(fmt.Errorf("timeout: stream closed without a final chunk"))
						cancelStreamAttempt(parentCtx, cancel, errors.New("stream closed without a final chunk"))
						return
					}
					cancel(nil)
					select {
					case out <- *finalChunk:
					case <-parentCtx.Done():
						cause := context.Cause(parentCtx)
						if cause == nil {
							cause = parentCtx.Err()
						}
						emitError(fmt.Errorf("timeout: stream canceled: %w", cause))
					case <-budgetCtx.Done():
						if parentCtx.Err() != nil {
							cause := context.Cause(parentCtx)
							if cause == nil {
								cause = parentCtx.Err()
							}
							emitError(fmt.Errorf("timeout: stream canceled: %w", cause))
						} else {
							emitError(totalErr)
						}
					}
					return
				}
				// Reset the chunk timer for the next chunk.
				if !chunkTimer.Stop() {
					select {
					case <-chunkTimer.C:
					default:
					}
				}
				chunkTimer.Reset(t.streamChunkTimeout)
				if chunk.Error != nil {
					fail(chunk.Error)
					return
				}
				if finalChunk != nil {
					fail(fmt.Errorf("timeout: stream emitted data after its final chunk"))
					return
				}
				if chunk.Final {
					final := chunk
					final.Content = ""
					finalChunk = &final
					if chunk.Content == "" {
						continue
					}
					contentOnly := chunk
					contentOnly.Final = false
					contentOnly.ToolCalls = nil
					contentOnly.FinishReason = ""
					contentOnly.Usage = nil
					chunk = contentOnly
				}
				select {
				case out <- chunk:
				case <-parentCtx.Done():
					cause := context.Cause(parentCtx)
					if cause == nil {
						cause = parentCtx.Err()
					}
					fail(fmt.Errorf("timeout: stream canceled: %w", cause))
					return
				case <-budgetCtx.Done():
					if parentCtx.Err() != nil {
						cause := context.Cause(parentCtx)
						if cause == nil {
							cause = parentCtx.Err()
						}
						fail(fmt.Errorf("timeout: stream canceled: %w", cause))
						return
					}
					fail(totalErr)
					return
				}
			}
		}
	}()

	return out, nil
}
