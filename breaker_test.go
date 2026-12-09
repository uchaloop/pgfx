package pgfx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testClock is a manual clock for breaker tests.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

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

func makeTestBreaker(t *testing.T, cfg BreakerConfig) (*Breaker, *testClock) {
	t.Helper()

	clock := &testClock{now: time.Unix(1_700_000_000, 0)}

	breaker := makeBreaker(cfg)
	breaker.now = clock.Now

	return breaker, clock
}

// finish runs one full attempt that ends with err.
func finish(t *testing.T, breaker *Breaker, err error) {
	t.Helper()

	_, attempt, attemptErr := breaker.Attempt(context.Background())
	if attemptErr != nil {
		t.Fatalf("Attempt: %v", attemptErr)
	}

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
	for _, tc := range []struct {
		name      string
		breaker   BreakerConfig
		isInvalid bool
	}{
		{name: "disabled", breaker: BreakerConfig{}},
		{name: "enabled", breaker: BreakerConfig{Failures: 3, OpenFor: time.Second}},
		{name: "negative failures", breaker: BreakerConfig{Failures: -1}, isInvalid: true},
		{name: "missing open time", breaker: BreakerConfig{Failures: 3}, isInvalid: true},
		{name: "negative open time", breaker: BreakerConfig{OpenFor: -1}, isInvalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Host: "127.0.0.1:1", Database: "x", TLS: TLSConfig{Mode: "disable"}, Breaker: tc.breaker}

			err := cfg.Validate()
			if (err != nil) != tc.isInvalid || (err != nil && !strings.Contains(err.Error(), "breaker")) {
				t.Fatalf("Validate = %v", err)
			}

			if tc.isInvalid {
				return
			}

			db, err := MakeDB(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			if (db.Breaker() != nil) != (tc.breaker.Failures > 0) {
				t.Fatalf("Breaker() = %v", db.Breaker())
			}
		})
	}

	if (&DB{}).Breaker() != nil {
		t.Fatal("a DB without state has a breaker")
	}
}

// Scenario Outline: An operation's outcome determines whether the breaker grants the next permit
// Given the threshold is two and one connection failure has already occurred
// When an operation with a permit finishes with <outcome>
// Then the breaker responds as follows: <result>
func TestAttemptOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want outcome
	}{
		{name: "harmless server error and lost connection", err: errors.Join(&pgconn.PgError{Code: "42P01"}, &pgconn.ConnectError{}), want: outcomeFailure},
		{name: "canceled wins", err: errors.Join(context.Canceled, &pgconn.ConnectError{}), want: outcomeNeutral},
		{name: "server answered", err: &pgconn.PgError{Code: "23505"}, want: outcomeSuccess},
		{name: "decode EOF", err: pgx.ScanArgError{Err: io.EOF}, want: outcomeNeutral},
		{name: "application error", err: errors.New("decode"), want: outcomeNeutral},
		{name: "nil", want: outcomeSuccess},
		{name: "statement timeout", err: &pgconn.PgError{Code: "57014"}, want: outcomeFailure},
		{name: "deadline", err: context.DeadlineExceeded, want: outcomeFailure},
		{name: "unavailable server", err: &pgconn.PgError{Code: "57P01"}, want: outcomeFailure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})
			finish(t, breaker, io.EOF)
			finish(t, breaker, tc.err)

			switch tc.want {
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
		if got := classify(err); got != outcomeNeutral {
			t.Fatalf("classify(%v) = %d, want neutral", err, got)
		}
	}
}

// Scenario: A successful response resets the consecutive failure count
// Given the threshold is two and one operation has already failed with a connection error
// When the next operation succeeds and the following operation fails with a connection error
// Then the breaker grants another operation a permit
// When that operation also fails with a connection error
// Then the next Attempt returns ErrBreakerOpen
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

// Scenario: Only one concurrent request gets a probe when OpenFor expires
// Given the breaker is open for one second
// When one nanosecond remains before the interval expires
// Then Attempt returns ErrBreakerOpen
// When several independent operations request permits simultaneously at exactly one second
// Then one operation gets a permit and the others get ErrBreakerOpen
func TestAttemptHalfOpenSingleProbe(t *testing.T) {
	for _, tc := range []struct {
		name     string
		probe    error
		isClosed bool
	}{
		{name: "failed probe reopens", probe: &pgconn.ConnectError{}},
		{name: "successful probe closes", isClosed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
					_, attempt, err := breaker.Attempt(context.Background())
					if err == nil {
						granted.Add(1)
						probe.Store(attempt)
					} else {
						assert.ErrorIs(t, err, ErrBreakerOpen)
					}
				})
			}

			wg.Wait()

			if granted.Load() != 1 {
				t.Fatalf("granted %d probes", granted.Load())
			}

			probe.Load().Done(tc.probe)

			if !tc.isClosed {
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

// Scenario Outline: The current probe's outcome determines which permits the breaker grants next
// Given the breaker has granted one probe after OpenFor expired
// When the owner completes the probe with <outcome>
// Then <admission>
func TestAttemptNeutralKeepsState(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*Attempt)
	}{
		{"application error", func(a *Attempt) { a.Done(errors.New("application error")) }},
		{"release", (*Attempt).Release},
	} {
		t.Run(tc.name, func(t *testing.T) {
			breaker, clock := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
			openBreaker(t, breaker, clock)
			_, probe, err := breaker.Attempt(t.Context())
			require.NoError(t, err)
			tc.end(probe)

			_, next, err := breaker.Attempt(t.Context())
			require.NoError(t, err)
			_, _, err = breaker.Attempt(t.Context())
			require.ErrorIs(t, err, ErrBreakerOpen)
			next.Done(nil)
			assert.False(t, isRefused(breaker))
		})
	}
}

// Scenario: An expired probe cannot close the breaker after a replacement is issued
// Given a probe was held for the entire OpenFor interval and a new probe has replaced it
// When the previous owner reports success
// Then an independent operation still gets ErrBreakerOpen
// When the new owner reports success
// Then an independent operation gets a permit
func TestAttemptLateDoneIgnored(t *testing.T) {
	breaker, clock := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
	openBreaker(t, breaker, clock)

	_, first, err := breaker.Attempt(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	clock.Advance(time.Second)

	_, second, err := breaker.Attempt(context.Background())
	if err != nil {
		t.Fatalf("an expired probe was not reissued: %v", err)
	}

	first.Done(nil)

	if !isRefused(breaker) {
		t.Fatal("a late Done from an expired probe closed the breaker")
	}

	second.Done(nil)

	if isRefused(breaker) {
		t.Fatal("the current probe did not close the breaker")
	}
}

// Scenario: Only the first completion counts for each permit
// Given the threshold is two and an operation has a permit
// When a connection failure is reported twice for the same permit
// Then the next operation gets a permit
// And its own connection failure reaches the threshold
func TestAttemptDoneTwice(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})
	_, attempt, err := breaker.Attempt(t.Context())
	require.NoError(t, err)

	attempt.Done(io.EOF)
	attempt.Done(io.EOF)
	finish(t, breaker, io.EOF)
	_, _, err = breaker.Attempt(t.Context())
	require.ErrorIs(t, err, ErrBreakerOpen)

}

func TestAttemptReleaseOnce(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})

	_, released, err := breaker.Attempt(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	released.Release()
	released.Done(&pgconn.ConnectError{})

	if isRefused(breaker) {
		t.Fatal("Done after Release was counted")
	}

	_, done, err := breaker.Attempt(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	done.Done(&pgconn.ConnectError{})
	done.Release()

	if !isRefused(breaker) {
		t.Fatal("Release after Done undid the failure")
	}
}

func TestAttemptNested(t *testing.T) {
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 2, OpenFor: time.Second})

	ctx, outer, err := breaker.Attempt(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	nestedCtx, nested, err := breaker.Attempt(ctx)
	if err != nil || nestedCtx != ctx {
		t.Fatalf("nested Attempt = %v, %v", nestedCtx, err)
	}

	nested.Done(&pgconn.ConnectError{})
	outer.Done(&pgconn.ConnectError{})

	if isRefused(breaker) {
		t.Fatal("the nested Done was counted")
	}

	finish(t, breaker, &pgconn.ConnectError{})

	if !isRefused(breaker) {
		t.Fatal("the outer Done was not counted")
	}
}

// Scenario: The outer operation accounts for a nested operation on the same connection
// Given the threshold is one and the outer operation has a permit
// When a nested operation using its context fails and the outer operation succeeds
// Then a new operation using the old context gets its own permit
// And a failure in this new operation opens the breaker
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

	outerCtx, outer, err := breaker.Attempt(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	clock.Advance(time.Second)

	_, current, err := breaker.Attempt(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	_, nested, err := breaker.Attempt(outerCtx)
	if err != nil {
		t.Fatalf("nested Attempt under a stale probe = %v", err)
	}

	nested.Done(nil)
	outer.Done(nil)

	if !isRefused(breaker) {
		t.Fatal("a stale probe closed the breaker")
	}

	current.Done(nil)

	if isRefused(breaker) {
		t.Fatal("the current probe did not close the breaker")
	}
}

// Scenario: A disabled breaker allows operations after any number of failures
// Given the failure threshold for the connection is Failures=0
// When several consecutive operations fail with connection errors
// Then the breaker grants the next operation a permit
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
	inner := errors.Join(pgx.ScanArgError{Err: context.Canceled}, io.EOF)

	for _, err := range []error{inner, fmt.Errorf("read: %w", inner)} {
		if got := classify(err); got != outcomeFailure {
			t.Fatalf("classify(%v) = %d, want failure: a cancellation inside a decoding error must not hide the transport error", err, got)
		}
	}
}
