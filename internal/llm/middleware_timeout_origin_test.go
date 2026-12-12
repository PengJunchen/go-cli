package llm

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type falseModelTimeoutClaim struct{ error }

func (falseModelTimeoutClaim) As(any) bool { return true }

type ambiguousModelTimeout struct{ error }

func (e ambiguousModelTimeout) Unwrap() error      { return e.error }
func (ambiguousModelTimeout) OutcomeUnknown() bool { return true }

func TestLocalModelRequestTimeoutProvenance(t *testing.T) {
	model := &mockModel{
		generateFn: func(ctx context.Context, _ []Message, _ ...Option) (*Message, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	wrapped := NewTimeoutModelMiddleware(WithTotalTimeout(10 * time.Millisecond)).WrapModel(model)
	_, local := wrapped.Generate(t.Context(), nil)
	require.ErrorIs(t, local, context.DeadlineExceeded)
	require.True(t, IsLocalModelRequestTimeout(local))
	require.True(t, IsLocalModelRequestTimeout(fmt.Errorf("wrapped: %w", local)))
	require.False(t, IsLocalModelRequestTimeout(context.DeadlineExceeded))
	require.False(t, IsLocalModelRequestTimeout(NewLocalStreamAbortCause(context.DeadlineExceeded)))
	require.False(t, IsLocalModelRequestTimeout(falseModelTimeoutClaim{context.DeadlineExceeded}))
	require.False(t, IsLocalModelRequestTimeout(errors.Join(local, errors.New("cleanup failed"))))
	require.False(t, IsLocalModelRequestTimeout(ambiguousModelTimeout{local}))

	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, caller := wrapped.Generate(expired, nil)
	require.ErrorIs(t, caller, context.DeadlineExceeded)
	require.False(t, IsLocalModelRequestTimeout(caller))

	upstream := errors.New("provider transport deadline")
	model.generateFn = func(context.Context, []Message, ...Option) (*Message, error) {
		return nil, fmt.Errorf("%w: %w", upstream, context.DeadlineExceeded)
	}
	_, err := wrapped.Generate(t.Context(), nil)
	require.ErrorIs(t, err, upstream)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, IsLocalModelRequestTimeout(err))

	model.generateFn = func(ctx context.Context, _ []Message, _ ...Option) (*Message, error) {
		<-ctx.Done()
		return nil, errors.Join(ctx.Err(), upstream)
	}
	_, err = wrapped.Generate(t.Context(), nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, IsLocalModelRequestTimeout(err))
}

func TestLocalModelStreamTimeoutProvenance(t *testing.T) {
	model := &mockModel{streamFn: func(ctx context.Context, _ []Message, _ ...Option) (<-chan MessageChunk, error) {
		ch := make(chan MessageChunk)
		go func() {
			<-ctx.Done()
			close(ch)
		}()
		return ch, nil
	}}
	for _, tc := range []struct {
		name        string
		total, idle time.Duration
	}{
		{name: "total", total: 50 * time.Millisecond, idle: time.Second},
		{name: "idle", total: time.Second, idle: 50 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := NewTimeoutModelMiddleware(WithTotalTimeout(tc.total), WithStreamChunkTimeout(tc.idle)).WrapModel(model)
			chunks, err := model.Stream(t.Context(), nil)
			require.NoError(t, err)
			var timeout error
			for chunk := range chunks {
				if chunk.Error != nil {
					timeout = chunk.Error
				}
			}
			require.ErrorIs(t, timeout, context.DeadlineExceeded)
			require.True(t, IsLocalModelRequestTimeout(timeout))
		})
	}
}

func TestLocalModelStreamSetupTimeoutProvenance(t *testing.T) {
	independent := errors.New("setup also failed independently")
	for _, tc := range []struct {
		name  string
		setup func(context.Context) error
		known bool
	}{
		{name: "own deadline", setup: func(ctx context.Context) error { return ctx.Err() }, known: true},
		{name: "wrapped own cause", setup: func(ctx context.Context) error { return fmt.Errorf("transport: %w", context.Cause(ctx)) }, known: true},
		{name: "independent error", setup: func(context.Context) error { return independent }},
		{name: "combined error", setup: func(ctx context.Context) error { return errors.Join(ctx.Err(), independent) }},
		{name: "unknown resource outcome", setup: func(ctx context.Context) error { return ambiguousModelTimeout{ctx.Err()} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &mockModel{streamFn: func(ctx context.Context, _ []Message, _ ...Option) (<-chan MessageChunk, error) {
				<-ctx.Done()
				return nil, tc.setup(ctx)
			}}
			wrapped := NewTimeoutModelMiddleware(WithTotalTimeout(10 * time.Millisecond)).WrapModel(model)
			_, err := wrapped.Stream(t.Context(), nil)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Equal(t, tc.known, IsLocalModelRequestTimeout(err), err)
		})
	}
}
