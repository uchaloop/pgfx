package pgfx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/puddle/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errStatementTimeout = &pgconn.PgError{Code: "57014"}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

type unwrapProbe struct {
	calls  atomic.Int32
	unwrap func() error
}

type traceRecorder struct{ starts, ends int }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.now = c.now.Add(d)
}

func (*unwrapProbe) Error() string { return "test failure" }

func (p *unwrapProbe) Unwrap() error {
	p.calls.Add(1)
	if p.unwrap != nil {
		return p.unwrap()
	}

	return io.EOF
}

func (r *traceRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	r.starts++

	return ctx
}

func (r *traceRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {
	r.ends++
}

func makeTestBreaker(t *testing.T, cfg BreakerConfig) (*Breaker, *testClock) {
	t.Helper()

	clock := &testClock{now: time.Unix(1_700_000_000, 0)}

	breaker := makeBreaker(cfg)
	breaker.now = clock.Now

	return breaker, clock
}

func finish(t *testing.T, breaker *Breaker, err error) {
	t.Helper()

	_, attempt, errAttempt := breaker.Attempt(t.Context())
	require.NoError(t, errAttempt)

	attempt.Done(err)
}

func isRefused(breaker *Breaker) bool {
	_, attempt, err := breaker.Attempt(context.Background())
	if err == nil {
		attempt.Release()

		return false
	}

	return errors.Is(err, ErrBreakerOpen)
}

func TestBreakerConfigValidate(t *testing.T) {
	tests := []struct {
		name      string
		breaker   BreakerConfig
		isInvalid bool
	}{
		{name: "disabled", breaker: BreakerConfig{}},
		{name: "enabled", breaker: BreakerConfig{Failures: 3, OpenFor: time.Second}},
		{name: "negative failures", breaker: BreakerConfig{Failures: -1}, isInvalid: true},
		{name: "missing open time", breaker: BreakerConfig{Failures: 3}, isInvalid: true},
		{name: "negative open time", breaker: BreakerConfig{OpenFor: -1}, isInvalid: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Host:     "127.0.0.1:1",
				Database: "x",
				TLS:      TLSConfig{Mode: "disable"},
				Breaker:  tt.breaker,
			}

			err := cfg.Validate()
			if tt.isInvalid {
				require.ErrorContains(t, err, "breaker")

				return
			}

			require.NoError(t, err)

			db := makeTestPool(t, cfg)
			assert.Equal(t, (tt.breaker.Failures > 0), (BreakerFor(db) != nil))
		})
	}

	assert.Nil(t, BreakerFor(nil))
}

func TestAttemptOutcome(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want outcome
	}{
		{
			name: "harmless server error and lost connection",
			err:  errors.Join(&pgconn.PgError{Code: "42P01"}, &pgconn.ConnectError{}),
			want: outcomeFailure,
		},
		{
			name: "canceled wins",
			err:  errors.Join(context.Canceled, &pgconn.ConnectError{}),
			want: outcomeNeutral,
		},
		{name: "server answered", err: &pgconn.PgError{Code: "23505"}, want: outcomeSuccess},
		{name: "decode EOF", err: pgx.ScanArgError{Err: io.EOF}, want: outcomeNeutral},
		{name: "application error", err: errors.New("decode"), want: outcomeNeutral},
		{name: "nil", want: outcomeSuccess},
		{name: "statement timeout", err: &pgconn.PgError{Code: "57014"}, want: outcomeFailure},
		{name: "deadline", err: context.DeadlineExceeded, want: outcomeFailure},
		{name: "unavailable server", err: &pgconn.PgError{Code: "57P01"}, want: outcomeFailure},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})
			finish(t, breaker, io.EOF)
			finish(t, breaker, tt.err)

			switch tt.want {
			case outcomeSuccess:
				finish(t, breaker, io.EOF)
				finish(t, breaker, io.EOF)
			case outcomeNeutral:
				finish(t, breaker, io.EOF)
			}

			_, _, err := breaker.Attempt(t.Context())
			require.ErrorIs(t, err, ErrBreakerOpen)
		})
	}
}

func TestClassifyScanArgBoundary(t *testing.T) {
	for _, err := range []error{
		pgx.ScanArgError{Err: io.EOF},
		pgx.ScanArgError{Err: &net.OpError{Op: "read", Net: "tcp", Err: io.EOF}},
		pgx.ScanArgError{Err: &pgconn.PgError{Code: "42P01"}},
	} {
		result, _ := classifyError(err)
		assert.Equal(t, outcomeNeutral, result)
	}
}

func TestAttemptOpensAfterFailures(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})
	finish(t, breaker, io.EOF)
	finish(t, breaker, nil)

	finish(t, breaker, io.EOF)
	finish(t, breaker, io.EOF)
	_, _, err := breaker.Attempt(t.Context())
	require.ErrorIs(t, err, ErrBreakerOpen)

}

func openBreaker(t *testing.T, breaker *Breaker, clock *testClock) {
	t.Helper()

	for range breaker.cfg.Failures {
		finish(t, breaker, &pgconn.ConnectError{})
	}

	clock.Advance(breaker.cfg.OpenFor)
}

func TestAttemptHalfOpenSingleProbe(t *testing.T) {
	tests := []struct {
		name     string
		errProbe error
		isClosed bool
	}{
		{name: "failed probe reopens", errProbe: &pgconn.ConnectError{}},
		{name: "successful probe closes", isClosed: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			breaker, clock := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
			finish(t, breaker, io.EOF)
			clock.Advance(time.Second - time.Nanosecond)
			_, _, err := breaker.Attempt(t.Context())
			require.ErrorIs(t, err, ErrBreakerOpen)
			clock.Advance(time.Nanosecond)

			var (
				granted atomic.Int32
				probe   atomic.Pointer[Attempt]
				wg      sync.WaitGroup
			)

			for range 50 {
				wg.Go(func() {
					_, attempt, err := breaker.Attempt(t.Context())
					if err == nil {
						granted.Add(1)
						probe.Store(attempt)
					} else {
						assert.ErrorIs(t, err, ErrBreakerOpen)
					}
				})
			}

			wg.Wait()

			require.EqualValues(t, 1, granted.Load())

			probe.Load().Done(tt.errProbe)

			if !tt.isClosed {
				clock.Advance(time.Second - time.Nanosecond)
				_, _, err := breaker.Attempt(t.Context())
				require.ErrorIs(t, err, ErrBreakerOpen)
				clock.Advance(time.Nanosecond)
				_, next, err := breaker.Attempt(t.Context())
				require.NoError(t, err)
				next.Release()

				return
			}

			_, first, err := breaker.Attempt(t.Context())
			require.NoError(t, err)
			_, second, err := breaker.Attempt(t.Context())
			require.NoError(t, err)
			first.Release()
			second.Release()
		})
	}
}

func TestAttemptNeutralKeepsState(t *testing.T) {
	tests := []struct {
		name string
		end  func(*Attempt)
	}{
		{name: "application error", end: func(a *Attempt) {
			a.Done(errors.New("application error"))
		}},
		{name: "release", end: (*Attempt).Release},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			breaker, clock := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
			openBreaker(t, breaker, clock)
			_, probe, err := breaker.Attempt(t.Context())
			require.NoError(t, err)
			tt.end(probe)

			_, next, err := breaker.Attempt(t.Context())
			require.NoError(t, err)
			_, _, err = breaker.Attempt(t.Context())
			require.ErrorIs(t, err, ErrBreakerOpen)
			next.Done(nil)
			assert.False(t, isRefused(breaker))
		})
	}
}

func TestAttemptLateDoneIgnored(t *testing.T) {
	breaker, clock := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
	openBreaker(t, breaker, clock)

	_, first, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	clock.Advance(time.Second)

	_, second, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	first.Done(nil)

	require.True(t, isRefused(breaker))

	second.Done(nil)

	assert.False(t, isRefused(breaker))
}

func TestAttemptReleaseDuringDone(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
	_, attempt, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	started := make(chan struct{})
	resume := make(chan struct{})
	done := make(chan struct{})
	cause := &unwrapProbe{unwrap: func() error {
		close(started)
		<-resume

		return io.EOF
	}}
	go func() {
		defer close(done)
		attempt.Done(cause)
	}()

	select {
	case <-started:
	case <-done:
		t.Fatal("Done skipped classification")
	}
	attempt.Release()
	close(resume)
	<-done
	require.False(t, isRefused(breaker))
}

func TestAttemptDoneTwice(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})
	_, attempt, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	cause := new(unwrapProbe)
	attempt.Done(cause)
	attempt.Done(cause)
	require.Equal(t, int32(1), cause.calls.Load())
	require.False(t, isRefused(breaker))
	finish(t, breaker, io.EOF)
	_, _, err = breaker.Attempt(t.Context())
	require.ErrorIs(t, err, ErrBreakerOpen)

}

func TestAttemptReleaseOnce(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})

	_, released, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	cause := new(unwrapProbe)
	released.Release()
	released.Done(cause)
	require.Zero(t, cause.calls.Load())

	require.False(t, isRefused(breaker))

	_, done, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	done.Done(&pgconn.ConnectError{})
	done.Release()

	assert.True(t, isRefused(breaker))
}

func TestAttemptNested(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})

	ctx, outer, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	nestedCtx, nested, err := breaker.Attempt(ctx)
	require.NoError(t, err)
	require.Same(t, ctx, nestedCtx)

	cause := new(unwrapProbe)
	nested.Done(cause)
	require.Zero(t, cause.calls.Load())
	outer.Done(cause)

	require.False(t, isRefused(breaker))

	finish(t, breaker, &pgconn.ConnectError{})

	assert.True(t, isRefused(breaker))
}

func TestAttemptCtxAfterDone(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
	ctx, outer, err := breaker.Attempt(t.Context())
	require.NoError(t, err)
	_, nested, err := breaker.Attempt(ctx)
	require.NoError(t, err)
	nested.Done(io.EOF)
	outer.Done(nil)

	_, next, err := breaker.Attempt(ctx)
	require.NoError(t, err)
	next.Done(io.EOF)
	_, _, err = breaker.Attempt(ctx)
	require.ErrorIs(t, err, ErrBreakerOpen)

}

func TestAttemptNestedStaleProbe(t *testing.T) {
	breaker, clock := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
	openBreaker(t, breaker, clock)

	outerCtx, outer, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	clock.Advance(time.Second)

	_, current, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	_, nested, err := breaker.Attempt(outerCtx)
	require.NoError(t, err)

	nested.Done(nil)
	outer.Done(nil)

	require.True(t, isRefused(breaker))

	current.Done(nil)

	assert.False(t, isRefused(breaker))
}

func TestNilBreakerGrants(t *testing.T) {
	var breaker *Breaker

	for range 4 {
		ctx, attempt, err := breaker.Attempt(t.Context())
		require.NoError(t, err)
		require.NotNil(t, ctx)
		require.NotNil(t, attempt)
		attempt.Done(io.EOF)
		attempt.Release()
	}

}

func TestClassifyCancelInsideDecodeBoundary(t *testing.T) {
	errInner := errors.Join(pgx.ScanArgError{Err: context.Canceled}, io.EOF)

	for _, err := range []error{errInner, fmt.Errorf("read: %w", errInner)} {
		result, _ := classifyError(err)
		assert.Equal(t, outcomeFailure, result)
	}
}

func TestRowCountResetsFailures(t *testing.T) {
	for _, errResult := range []error{pgx.ErrNoRows, pgx.ErrTooManyRows} {
		b := makeBreaker(BreakerConfig{Failures: 2, OpenFor: time.Minute})
		for _, err := range []error{puddle.ErrClosedPool, errResult, puddle.ErrClosedPool, nil} {
			_, attempt, errStart := b.Attempt(t.Context())
			require.NoError(t, errStart)
			attempt.Done(err)
		}
	}
}

func traceQuery(ctx context.Context, tracer pgx.QueryTracer, err error) {
	ctx = tracer.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: err})
}

func TestStateTracerAcquireSuccessNeutral(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})
	tracer := stateTracer{breaker: breaker}

	for range 2 {
		ctx := tracer.TraceAcquireStart(t.Context(), nil, pgxpool.TraceAcquireStartData{})
		tracer.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{})

		traceQuery(t.Context(), tracer, errStatementTimeout)
	}

	assert.True(t, isRefused(breaker))
}

func TestStateTracerSkipsAttemptEvents(t *testing.T) {
	own, _ := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
	other, _ := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})

	ctx, attempt, err := own.Attempt(t.Context())
	require.NoError(t, err)
	defer attempt.Release()

	traceQuery(ctx, stateTracer{breaker: own}, errStatementTimeout)
	traceQuery(ctx, stateTracer{breaker: other}, errStatementTimeout)

	require.False(t, isRefused(own))

	assert.True(t, isRefused(other))
}

func TestStateTracerBatchOnce(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})
	tracer := stateTracer{breaker: breaker}

	ctx := tracer.TraceBatchStart(t.Context(), nil, pgx.TraceBatchStartData{})
	tracer.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{Err: errStatementTimeout})
	tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{Err: errStatementTimeout})
	tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{Err: errStatementTimeout})

	require.False(t, isRefused(breaker))

	traceQuery(t.Context(), tracer, errStatementTimeout)

	assert.True(t, isRefused(breaker))
}

func TestStateTracerKeepsUserTracer(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})
	recorder := &traceRecorder{}

	opts := makeOptions(WithTracer(recorder))
	opts.state = &connState{breaker: breaker}

	tracer := opts.buildTracer()
	traceQuery(t.Context(), tracer, errStatementTimeout)

	require.EqualValues(t, 1, recorder.starts)
	require.EqualValues(t, 1, recorder.ends)

	acquire, ok := tracer.(pgxpool.AcquireTracer)
	require.True(t, ok)

	ctx := acquire.TraceAcquireStart(t.Context(), nil, pgxpool.TraceAcquireStartData{})
	acquire.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{Err: &pgconn.ConnectError{}})

	assert.True(t, isRefused(breaker))
}

func TestStateTracerWithoutBreaker(t *testing.T) {
	opts := makeOptions()
	opts.state = &connState{}
	assert.Nil(t, opts.buildTracer())
}

func TestStateTracerStaleGeneration(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Hour})
	tracer := stateTracer{breaker: breaker}

	ctx := tracer.TraceQueryStart(t.Context(), nil, pgx.TraceQueryStartData{})

	finish(t, breaker, &pgconn.ConnectError{})
	tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})

	assert.True(t, isRefused(breaker))
}

func TestStateTracerSuppressionFixedAtStart(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
	tracer := stateTracer{breaker: breaker}

	ctx, attempt, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	queryCtx := tracer.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{})
	attempt.Done(nil)
	tracer.TraceQueryEnd(queryCtx, nil, pgx.TraceQueryEndData{Err: errStatementTimeout})

	require.False(t, isRefused(breaker))

	traceQuery(ctx, tracer, errStatementTimeout)

	assert.True(t, isRefused(breaker))
}

func TestStateTracerHalfOpenIgnored(t *testing.T) {
	breaker, clock := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
	tracer := stateTracer{breaker: breaker}
	openBreaker(t, breaker, clock)

	traceQuery(t.Context(), tracer, nil)

	_, probe, err := breaker.Attempt(t.Context())
	require.NoError(t, err)
	defer probe.Release()

	_, _, err = breaker.Attempt(t.Context())
	require.ErrorIs(t, err, ErrBreakerOpen)
}

func TestStateTracerCopyFrom(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})
	tracer := stateTracer{breaker: breaker}
	complete := func(err error) {
		ctx := tracer.TraceCopyFromStart(t.Context(), nil, pgx.TraceCopyFromStartData{})
		tracer.TraceCopyFromEnd(ctx, nil, pgx.TraceCopyFromEndData{Err: err})
	}
	complete(errStatementTimeout)
	complete(nil)
	complete(errStatementTimeout)
	require.False(t, isRefused(breaker))
	complete(errStatementTimeout)
	assert.True(t, isRefused(breaker))
}
