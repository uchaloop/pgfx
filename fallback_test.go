package pgfx

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/puddle/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx/page"
)

func TestReadWithFallbackErrors(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		isFallback bool
	}{
		{name: "TLS", err: x509.UnknownAuthorityError{}, isFallback: true},
		{name: "closed", err: pgconn.ErrConnClosed, isFallback: true},
		{name: "network", err: &net.OpError{Op: "read", Net: "tcp", Err: io.EOF}, isFallback: true},
		{name: "wrapped EOF", err: fmt.Errorf("read: %w", io.EOF), isFallback: true},
		{name: "unavailable", err: &pgconn.PgError{Code: "57P03"}, isFallback: true},
		{name: "too many connections", err: &pgconn.PgError{Code: "53300"}, isFallback: true},
		{name: "authentication", err: &pgconn.PgError{Code: "28P01"}, isFallback: true},
		{name: "no rows", err: pgx.ErrNoRows},
		{name: "constraint", err: &pgconn.PgError{Code: "23505"}},
		{name: "syntax", err: &pgconn.PgError{Code: "42601"}},
		{name: "statement timeout", err: &pgconn.PgError{Code: "57014"}},
		{name: "serialization", err: &pgconn.PgError{Code: "40001"}},
		{name: "deadline", err: context.DeadlineExceeded},
		{name: "canceled", err: context.Canceled},
		{name: "decoding EOF", err: pgx.ScanArgError{Err: io.EOF}},
		{name: "breaker open", err: ErrBreakerOpen, isFallback: true},
		{name: "hook", err: &connectHookError{err: errors.New("hook failed")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			replica, primary := new(pgxpool.Pool), new(pgxpool.Pool)
			var calls int

			value, err := ReadWithFallback(
				t.Context(),
				[]*pgxpool.Pool{replica, primary},
				func(ctx context.Context, db *pgxpool.Pool) (int, error) {
					calls++
					if calls == 1 {
						require.Same(t, replica, db)

						return 99, tt.err
					}

					require.Same(t, primary, db)

					return 7, nil
				},
			)
			if tt.isFallback {
				require.NoError(t, err)
				assert.Equal(t, 2, calls)
				assert.Equal(t, 7, value)

				return
			}

			require.ErrorIs(t, err, tt.err)
			assert.Equal(t, 1, calls)
			assert.Zero(t, value)
		})
	}
}

func TestReadWithFallbackJoinedErrors(t *testing.T) {
	tests := []struct {
		name       string
		errSecond  error
		isFallback bool
	}{
		{name: "all unavailable", errSecond: ErrBreakerOpen, isFallback: true},
		{name: "mixed", errSecond: pgx.ErrNoRows, isFallback: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errCause := errors.Join(io.EOF, tt.errSecond)
			var calls int

			value, err := ReadWithFallback(
				t.Context(),
				[]*pgxpool.Pool{{}, {}},
				func(context.Context, *pgxpool.Pool) (int, error) {
					calls++
					if calls == 1 {
						return 99, errCause
					}

					return 7, nil
				},
			)

			if tt.isFallback {
				require.NoError(t, err)
				assert.Equal(t, 2, calls)
				assert.Equal(t, 7, value)

				return
			}

			require.Same(t, errCause, err)
			assert.Equal(t, 1, calls)
			assert.Zero(t, value)
		})
	}

}

func TestReadWithFallbackCancellation(t *testing.T) {
	tests := []struct {
		name      string
		isBefore  bool
		wantCalls int
	}{
		{name: "before read", isBefore: true, wantCalls: 0},
		{name: "during read", isBefore: false, wantCalls: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			if tt.isBefore {
				cancel()
			}

			var calls int

			value, err := ReadWithFallback(
				ctx,
				[]*pgxpool.Pool{{}, {}},
				func(context.Context, *pgxpool.Pool) (int, error) {
					calls++
					cancel()

					return 99, io.EOF
				},
			)

			require.ErrorIs(t, err, context.Canceled)
			assert.Zero(t, value)
			assert.Equal(t, tt.wantCalls, calls)
		})
	}

}

func TestReadWithFallbackConnectTimeout(t *testing.T) {
	cfg, err := pgconn.ParseConfig("host=127.0.0.1 sslmode=disable")
	require.NoError(t, err)
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, context.DeadlineExceeded }
	_, errConnect := pgconn.ConnectConfig(t.Context(), cfg)
	require.ErrorIs(t, errConnect, context.DeadlineExceeded)
	var calls int

	_, err = ReadWithFallback(
		t.Context(),
		[]*pgxpool.Pool{{}, {}},
		func(context.Context, *pgxpool.Pool) (int, error) {
			calls++
			if calls == 1 {
				return 0, fmt.Errorf("read: %w", errConnect)
			}

			return 1, nil
		},
	)
	require.NoError(t, err)
	assert.EqualValues(t, 2, calls)
}

func TestReadWithFallbackRejectsInput(t *testing.T) {
	value, err := ReadWithFallback(
		t.Context(),
		nil,
		func(context.Context, *pgxpool.Pool) (int, error) {
			require.Fail(t, "unexpected read")

			return 1, nil
		},
	)
	require.ErrorIs(t, err, ErrNoPool)
	assert.Zero(t, value)
}

func TestReadWithFallbackOrder(t *testing.T) {
	tests := []struct {
		name string
		want []int
	}{
		{name: "first succeeds", want: []int{0}},
		{name: "second succeeds", want: []int{0, 1}},
		{name: "third succeeds", want: []int{0, 1, 2}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbs := []*pgxpool.Pool{{}, {}, {}}
			ctx := t.Context()
			var order []int

			value, err := ReadWithFallback(
				ctx,
				dbs,
				func(attemptCtx context.Context, db *pgxpool.Pool) (int, error) {
					require.Same(t, ctx, attemptCtx)
					for i, candidate := range dbs {
						if db == candidate {
							order = append(order, i)
							break
						}
					}

					if db != dbs[tt.want[len(tt.want)-1]] {
						return 99, io.EOF
					}

					return 7, nil
				},
			)

			require.NoError(t, err)
			assert.Equal(t, 7, value)
			assert.Equal(t, tt.want, order)
		})
	}

}

func TestReadWithFallbackStopsOnQueryError(t *testing.T) {
	cause := &pgconn.PgError{Code: "42P01"}
	var calls int

	value, err := ReadWithFallback(
		t.Context(),
		[]*pgxpool.Pool{{}, {}},
		func(context.Context, *pgxpool.Pool) (int, error) {
			calls++

			return 99, cause
		},
	)

	require.Same(t, cause, err)
	assert.Zero(t, value)
	assert.Equal(t, 1, calls)
}

func TestReadWithFallbackLabels(t *testing.T) {
	tests := []struct {
		name   string
		names  []string
		labels []string
		causes []error
	}{
		{
			name:   "stop on second",
			names:  []string{"db", "", "db"},
			labels: []string{"read db (1 of 3)", "read database 2 of 3"},
			causes: []error{io.EOF, &pgconn.PgError{Code: "42P01"}},
		},
		{
			name:   "duplicated and empty",
			names:  []string{"m", "", "m"},
			labels: []string{"read m (1 of 3)", "read database 2 of 3", "read m (3 of 3)"},
			causes: []error{io.EOF, ErrBreakerOpen, pgconn.ErrConnClosed},
		},
		{
			name:   "unique",
			names:  []string{"a", "b"},
			labels: []string{"read a", "read b"},
			causes: []error{io.EOF, ErrBreakerOpen},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls int

			pools := make([]*pgxpool.Pool, len(tt.names))
			for i, name := range tt.names {
				pool := new(pgxpool.Pool)
				pools[i] = pool
				if len(name) != 0 {
					poolStates.Store(pool, &connState{name: name})
					t.Cleanup(func() {
						poolStates.Delete(pool)
					})
				}
			}

			value, err := ReadWithFallback(
				t.Context(),
				pools,
				func(_ context.Context, db *pgxpool.Pool) (int, error) {
					require.Less(t, calls, len(tt.causes))
					require.Same(t, pools[calls], db)
					errCause := tt.causes[calls]
					calls++

					return 99, errCause
				},
			)

			require.Error(t, err)
			assert.Zero(t, value)
			assert.Equal(t, len(tt.causes), calls)
			for i, errCause := range tt.causes {
				assert.ErrorIs(t, err, errCause)
				assert.Contains(t, err.Error(), tt.labels[i]+":")
			}

			if calls < len(pools) {
				assert.NotContains(t, err.Error(), "read db (3 of 3)")
			}
		})
	}
}

func TestIsUnavailable(t *testing.T) {
	cfg, err := pgconn.ParseConfig("host=127.0.0.1 sslmode=disable")
	require.NoError(t, err)

	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, context.DeadlineExceeded }

	_, errConnectDeadline := pgconn.ConnectConfig(t.Context(), cfg)

	tests := []struct {
		name       string
		err        error
		isExpected bool
	}{
		{name: "server shutdown", err: &pgconn.PgError{Code: "57P01"}, isExpected: true},
		{name: "breaker open", err: fmt.Errorf("x: %w", ErrBreakerOpen), isExpected: true},
		{name: "connect deadline", err: errConnectDeadline, isExpected: true},
		{name: "undefined table", err: &pgconn.PgError{Code: "42P01"}},
		{name: "statement timeout", err: &pgconn.PgError{Code: "57014"}},
		{name: "canceled", err: context.Canceled},
		{name: "deadline", err: context.DeadlineExceeded},
		{name: "decoding EOF", err: pgx.ScanArgError{Err: io.EOF}},
		{name: "nil"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.isExpected, IsUnavailable(tt.err))
		})
	}
}

func TestReadUnavailableDeadlineWrappers(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		isConnect  bool
		isExpected bool
	}{
		{
			name:       "connect deadline",
			err:        fmt.Errorf("dial: %w", context.DeadlineExceeded),
			isConnect:  true,
			isExpected: true,
		},
		{name: "callback deadline", err: fmt.Errorf("read: %w", context.DeadlineExceeded)},
		{name: "hook deadline", err: &connectHookError{err: context.DeadlineExceeded}, isConnect: true},
		{
			name:      "mixed connect errors",
			err:       errors.Join(context.DeadlineExceeded, &pgconn.PgError{Code: "42601"}),
			isConnect: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.err
			if tt.isConnect {
				err = &net.OpError{Op: "dial", Net: "tcp", Err: err}
			}

			assert.Equal(t, tt.isExpected, IsUnavailable(err))
		})
	}
}

func TestReadWithFallbackConnectionLimit(t *testing.T) {
	cfg, err := pgconn.ParseConfig("host=127.0.0.1 sslmode=disable")
	require.NoError(t, err)

	cause := &pgconn.PgError{Code: "53300", Message: "too many connections"}
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return nil, cause
	}
	_, err = pgconn.ConnectConfig(t.Context(), cfg)
	connectErr, isConnectError := errors.AsType[*pgconn.ConnectError](err)
	require.True(t, isConnectError)
	require.ErrorIs(t, err, cause)

	replica, primary := new(pgxpool.Pool), new(pgxpool.Pool)
	var calls int

	value, err := ReadWithFallback(
		t.Context(),
		[]*pgxpool.Pool{replica, primary},
		func(ctx context.Context, db *pgxpool.Pool) (int, error) {
			calls++
			if db == replica {
				return 99, fmt.Errorf("read: %w", connectErr)
			}

			require.Same(t, primary, db)

			return 42, nil
		},
	)
	require.NoError(t, err)
	require.EqualValues(t, 2, calls)
	assert.EqualValues(t, 42, value)
}

func TestOperationDeadlines(t *testing.T) {
	for _, op := range []string{"read", "write", "dial"} {
		err := &net.OpError{Op: op, Net: "tcp", Err: context.DeadlineExceeded}
		require.Equal(t, op == "dial", IsUnavailable(err), op)
	}
}

// Keep wire codes independent of the constants used by the implementation.
func TestSQLStateAvailabilityPolicy(t *testing.T) {
	for _, code := range []string{
		"08000",
		"08001",
		"08003",
		"08004",
		"08006",
		"08007",
		"08P01",
		"28000",
		"28P01",
		"3D000",
		"53300",
		"57P01",
		"57P02",
		"57P03",
		"57P04",
	} {
		err := &pgconn.PgError{Code: code}
		assert.True(t, IsUnavailable(err), code)
		result, _ := classifyError(err)
		assert.Equal(t, outcomeFailure, result, code)
	}

	for _, code := range []string{"08002", "23505", "40001", "53000", "57P05"} {
		err := &pgconn.PgError{Code: code}
		assert.False(t, IsUnavailable(err), code)
		result, _ := classifyError(err)
		assert.Equal(t, outcomeSuccess, result, code)
	}

	canceled := &pgconn.PgError{Code: "57014"}
	assert.False(t, IsUnavailable(canceled))
	result, _ := classifyError(canceled)
	assert.Equal(t, outcomeFailure, result)
}

func TestReadWithFallback2Order(t *testing.T) {
	t.Parallel()
	primary, replica := new(pgxpool.Pool), new(pgxpool.Pool)
	var calls int

	a, b, err := ReadWithFallback2(
		t.Context(),
		[]*pgxpool.Pool{replica, primary},
		func(_ context.Context, p *pgxpool.Pool) (int, int, error) {
			calls++
			if calls == 1 {
				require.Same(t, replica, p)

				return 1, 2, puddle.ErrClosedPool
			}

			require.Same(t, primary, p)

			return 3, 4, nil
		},
	)
	require.NoError(t, err)
	require.Equal(t, 3, a)
	require.Equal(t, 4, b)
	calls = 0
	a, b, err = ReadWithFallback2(
		t.Context(),
		[]*pgxpool.Pool{primary, replica},
		func(_ context.Context, p *pgxpool.Pool) (int, int, error) {
			require.Same(t, primary, p)
			calls++

			return 1, 2, pgx.ErrNoRows
		},
	)
	require.ErrorIs(t, err, pgx.ErrNoRows)
	require.Zero(t, a)
	require.Zero(t, b)
	require.Equal(t, 1, calls)
}

func TestFallbackBreaker(t *testing.T) {
	cfg := makeValidConfig()
	cfg.Breaker = BreakerConfig{Failures: 1, OpenFor: time.Minute}
	p := makeTestPool(t, cfg)
	b := BreakerFor(p)
	_, attempt, err := b.Attempt(t.Context())
	require.NoError(t, err)
	attempt.Done(pgx.ErrTxClosed)
	_, attempt, err = b.Attempt(t.Context())
	require.NoError(t, err)
	attempt.Done(&pgconn.PgError{Code: "57P03"})
	_, err = ReadWithFallback(
		t.Context(),
		[]*pgxpool.Pool{p},
		func(context.Context, *pgxpool.Pool) (int, error) {
			require.Fail(t, "breaker bypassed")

			return 0, nil
		},
	)
	require.ErrorIs(t, err, ErrBreakerOpen)
}

func TestFallbackClosedPool(t *testing.T) {
	p := makeTestPool(t, makeValidConfig())
	p.Close()
	second := new(pgxpool.Pool)
	value, err := ReadWithFallback(
		t.Context(),
		[]*pgxpool.Pool{p, second},
		func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
			if pool == second {
				return 42, nil
			}

			return FetchValue[int](ctx, pool, "SELECT 1")
		},
	)
	require.NoError(t, err)
	require.Equal(t, 42, value)
	_, err = FetchValueWithFallback[int](t.Context(), []*pgxpool.Pool{p}, "SELECT 1")
	require.ErrorIs(t, err, puddle.ErrClosedPool)
}

func TestFallbackCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := ReadWithFallback(
		ctx,
		[]*pgxpool.Pool{{}, {}},
		func(context.Context, *pgxpool.Pool) (int, error) {
			require.Fail(t, "canceled read called")

			return 0, nil
		},
	)
	require.ErrorIs(t, err, context.Canceled)
}

func TestRepeatedPoolAttempts(t *testing.T) {
	p := new(pgxpool.Pool)
	var calls int

	value, err := ReadWithFallback(
		t.Context(),
		[]*pgxpool.Pool{p, p},
		func(context.Context, *pgxpool.Pool) (int, error) {
			calls++
			if calls == 1 {
				return 0, puddle.ErrClosedPool
			}

			return 42, nil
		},
	)
	require.NoError(t, err)
	require.Equal(t, 42, value)
	require.Equal(t, 2, calls)
}

func TestFetchValueWithFallbackEmptyPools(t *testing.T) {
	value, err := FetchValueWithFallback[int](t.Context(), nil, "")
	require.ErrorIs(t, err, ErrNoPool)
	assert.Zero(t, value)
}

func TestPageValidationBeforeFallback(t *testing.T) {
	cfg := makeValidConfig()
	cfg.Breaker = BreakerConfig{Failures: 1, OpenFor: time.Minute}
	p := makeTestPool(t, cfg)
	_, attempt, err := BreakerFor(p).Attempt(t.Context())
	require.NoError(t, err)
	attempt.Done(puddle.ErrClosedPool)
	pools := []*pgxpool.Pool{p}
	const query = "SELECT 1"

	_, _, err = FetchPageWithFallback[int](t.Context(), pools, query, nil, page.Bounds{})
	require.ErrorIs(t, err, page.ErrBounds)
	ordering := page.Sortable[string]{"id": "id"}.WithTie("id")
	_, _, err = FetchPageWithFallback[int](t.Context(), pools, query, nil, ordering.Spec(1, 0, "unknown", false))
	require.ErrorIs(t, err, page.ErrSort)
	_, _, err = FetchPageWithFallback[int](t.Context(), pools, "SELECT @missing", nil, page.Bounds{Limit: 1})
	require.ErrorContains(t, err, "missing")
	_, _, err = FetchPageWithFallback[int](t.Context(), pools, query, nil, page.Bounds{Limit: 1})
	require.ErrorIs(t, err, ErrBreakerOpen)
}

func TestTypedFallbackEmptyPools(t *testing.T) {
	ctx := t.Context()
	const sql = "SELECT 1"

	rows, err := FetchRowsWithFallback[pageItem](ctx, nil, sql)
	require.ErrorIs(t, err, ErrNoPool)
	assert.Nil(t, rows)
	row, err := FetchRowWithFallback[pageItem](ctx, nil, sql)
	require.ErrorIs(t, err, ErrNoPool)
	assert.Zero(t, row)
	values, err := FetchValuesWithFallback[int](ctx, nil, sql)
	require.ErrorIs(t, err, ErrNoPool)
	assert.Nil(t, values)
	optRow, err := FetchOptionalRowWithFallback[pageItem](ctx, nil, sql)
	require.ErrorIs(t, err, ErrNoPool)
	assert.Nil(t, optRow)
	optValue, err := FetchOptionalValueWithFallback[int](ctx, nil, sql)
	require.ErrorIs(t, err, ErrNoPool)
	assert.Nil(t, optValue)
	rows, total, err := FetchPageWithFallback[pageItem](ctx, nil, sql, nil, page.Bounds{Limit: 1})
	require.ErrorIs(t, err, ErrNoPool)
	assert.Nil(t, rows)
	assert.Zero(t, total)
}

func TestFetchCursorWithFallbackInput(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	cursor := func(row pageItem) int64 { return row.ID }
	const query = "SELECT @id AS id"

	require.Panics(t, func() {
		FetchCursorWithFallback[pageItem, int64](ctx, nil, query, nil, 0, nil)
	})

	_, _, _, err := FetchCursorWithFallback(ctx, nil, query, nil, 0, cursor)
	require.ErrorIs(t, err, page.ErrBounds)
	_, _, _, err = FetchCursorWithFallback(ctx, nil, query, nil, 1, cursor)
	require.ErrorContains(t, err, "id")

	rows, next, isMore, err := FetchCursorWithFallback(ctx, nil, query, pgx.NamedArgs{"id": 1}, 1, cursor)
	require.ErrorIs(t, err, ErrNoPool)
	require.Nil(t, rows)
	require.Zero(t, next)
	require.False(t, isMore)
}

func TestFallbackClassification(t *testing.T) {
	tests := []struct {
		name           string
		isFirstEnabled bool
		isLastEnabled  bool
		isSingle       bool
	}{
		{name: "single", isSingle: true},
		{name: "single enabled", isSingle: true, isLastEnabled: true},
		{name: "both disabled"},
		{name: "first enabled", isFirstEnabled: true},
		{name: "last enabled", isLastEnabled: true},
		{name: "both enabled", isFirstEnabled: true, isLastEnabled: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first, last := new(pgxpool.Pool), new(pgxpool.Pool)
			pools := []*pgxpool.Pool{first, last}
			if tt.isSingle {
				pools = pools[1:]
			}

			for _, pool := range pools {
				if pool == first && tt.isFirstEnabled || pool == last && tt.isLastEnabled {
					breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Minute})
					poolStates.Store(pool, &connState{breaker: breaker})
					defer poolStates.Delete(pool)
				}
			}

			firstErr, lastErr := new(unwrapProbe), new(unwrapProbe)
			_, err := ReadWithFallback(t.Context(), pools, func(_ context.Context, p *pgxpool.Pool) (int, error) {
				if p == first {
					return 0, firstErr
				}

				return 0, lastErr
			})
			if tt.isLastEnabled {
				require.Equal(t, int32(1), lastErr.calls.Load())
				require.True(t, isRefused(BreakerFor(last)))
			} else {
				require.Zero(t, lastErr.calls.Load())
			}
			if tt.isSingle {
				require.Same(t, lastErr, err)

				return
			}

			require.Equal(t, int32(1), firstErr.calls.Load())
			require.ErrorIs(t, err, firstErr)
			require.ErrorIs(t, err, lastErr)
		})
	}
}

func TestFallbackProbePanic(t *testing.T) {
	breaker, clock := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Second})
	pool := new(pgxpool.Pool)
	poolStates.Store(pool, &connState{breaker: breaker})
	defer poolStates.Delete(pool)
	openBreaker(t, breaker, clock)

	require.PanicsWithValue(t, "unwrap", func() {
		ReadWithFallback(t.Context(), []*pgxpool.Pool{pool}, func(context.Context, *pgxpool.Pool) (int, error) {
			return 0, &unwrapProbe{unwrap: func() error { panic("unwrap") }}
		})
	})
	require.False(t, isRefused(breaker))
}

func TestFallbackCanceledAfterFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cause := new(unwrapProbe)
	_, err := ReadWithFallback(ctx, []*pgxpool.Pool{{}, {}}, func(context.Context, *pgxpool.Pool) (int, error) {
		cancel()

		return 0, cause
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, cause.calls.Load())
}

func TestNestedFallback(t *testing.T) {
	primary, backup := new(pgxpool.Pool), new(pgxpool.Pool)
	breaker, _ := makeTestBreaker(t, BreakerConfig{Failures: 1, OpenFor: time.Minute})
	poolStates.Store(primary, &connState{breaker: breaker})
	defer poolStates.Delete(primary)

	ctx, outer, err := breaker.Attempt(t.Context())
	require.NoError(t, err)
	defer outer.Release()

	for _, size := range []int{1, 2} {
		cause := new(unwrapProbe)
		pools := []*pgxpool.Pool{primary, backup}[:size]
		value, err := ReadWithFallback(ctx, pools, func(ctx context.Context, p *pgxpool.Pool) (int, error) {
			if p == backup {
				return 1, nil
			}

			return 0, cause
		})
		require.Equal(t, int32(size-1), cause.calls.Load())
		if size == 1 {
			require.Same(t, cause, err)
		} else {
			require.NoError(t, err)
			require.Equal(t, 1, value)
		}
		require.False(t, isRefused(breaker))
	}
}

func BenchmarkReadWithFallback(b *testing.B) {
	for _, mode := range []string{"single", "first", "second", "breaker"} {
		b.Run(mode, func(b *testing.B) {
			p := new(pgxpool.Pool)
			pools := []*pgxpool.Pool{p, new(pgxpool.Pool)}
			if mode == "single" {
				pools = pools[:1]
			}

			if mode == "breaker" {
				poolStates.Store(p, &connState{breaker: makeBreaker(BreakerConfig{Failures: 1, OpenFor: time.Minute})})
				defer poolStates.Delete(p)
			}

			read := func(_ context.Context, pool *pgxpool.Pool) (int, error) {
				if mode == "second" && pool == p {
					return 0, puddle.ErrClosedPool
				}

				return 1, nil
			}
			ctx := b.Context()
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ReadWithFallback(ctx, pools, read); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkFallbackClassification(b *testing.B) {
	for _, name := range []string{"last", "breaker", "success", "open", "nested", "nestedNext", "timeout", "multiple"} {
		b.Run(name, func(b *testing.B) {
			ctx := b.Context()
			pool, backup := new(pgxpool.Pool), new(pgxpool.Pool)
			pools := []*pgxpool.Pool{pool}
			breaker := makeBreaker(BreakerConfig{Failures: 1 << 30, OpenFor: time.Hour})
			if name != "last" && name != "multiple" {
				poolStates.Store(pool, &connState{breaker: breaker})
				defer poolStates.Delete(pool)
			}

			cause := fmt.Errorf("read: %w", io.EOF)
			switch name {
			case "success":
				cause = nil
			case "open":
				breaker.open()
				pools = append(pools, backup)
			case "nested", "nestedNext":
				nested, attempt, err := breaker.Attempt(ctx)
				require.NoError(b, err)
				defer attempt.Release()

				ctx = nested
				if name == "nestedNext" {
					pools = append(pools, backup)
				}
			case "timeout":
				cause = wrappedTimeout{io.EOF}
			case "multiple":
				pools = append(pools, backup)
			}

			read := func(_ context.Context, p *pgxpool.Pool) (int, error) {
				if p == backup && name != "multiple" {
					return 1, nil
				}

				return 0, cause
			}
			benchmarkOperation(b, func() { _, _ = ReadWithFallback(ctx, pools, read) })
		})
	}
}
