package pgfx

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"

	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Scenario Outline: Fallback occurs only when the database is unavailable
// Given the original context is active and the fallback database can return 7
// When the first read returns 99 and <error>
// Then <result>
func TestReadWithFallbackErrors(t *testing.T) {
	for _, tc := range []struct {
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			replica, master := &DB{}, &DB{}
			calls := 0
			value, err := ReadWithFallback(
				t.Context(),
				[]*DB{replica, master},
				func(ctx context.Context, db *DB) (int, error) {
					calls++
					if calls == 1 {
						if db != replica {
							t.Fatal("wrong first database")
						}
						return 99, tc.err
					}
					if db != master {
						t.Fatal("wrong fallback database")
					}
					return 7, nil
				},
			)
			if tc.isFallback {
				require.NoError(t, err)
				assert.Equal(t, 2, calls)
				assert.Equal(t, 7, value)
				return
			}
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, 1, calls)
			assert.Zero(t, value)
		})
	}
}

// Scenario Outline: Every branch of a joined error must indicate unavailability for fallback to occur
// Given the original context is active and the fallback database is available
// When the first database returns a joined error containing <causes>
// Then <decision>
func TestReadWithFallbackJoinedErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		second     error
		isFallback bool
	}{
		{"all unavailable", ErrBreakerOpen, true},
		{"mixed", pgx.ErrNoRows, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := errors.Join(io.EOF, tc.second)
			calls := 0
			value, err := ReadWithFallback(t.Context(), []*DB{{}, {}}, func(context.Context, *DB) (int, error) {
				calls++
				if calls == 1 {
					return 99, cause
				}
				return 7, nil
			})

			if tc.isFallback {
				require.NoError(t, err)
				assert.Equal(t, 2, calls)
				assert.Equal(t, 7, value)
				return
			}
			require.Same(t, cause, err)
			assert.Equal(t, 1, calls)
			assert.Zero(t, value)
		})
	}

}

// Scenario Outline: Context cancellation stops further attempts
// Given the caller supplies two databases
// When the context is canceled <timing>
// Then the function returns the zero value and an error matching context.Canceled
// And the read callback runs <count> times
func TestReadWithFallbackCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		isBefore  bool
		wantCalls int
	}{
		{"before read", true, 0}, {"during read", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			if tc.isBefore {
				cancel()
			}
			calls := 0
			value, err := ReadWithFallback(ctx, []*DB{{}, {}}, func(context.Context, *DB) (int, error) {
				calls++
				cancel()
				return 99, io.EOF
			})

			require.ErrorIs(t, err, context.Canceled)
			assert.Zero(t, value)
			assert.Equal(t, tc.wantCalls, calls)
		})
	}

}

func TestReadWithFallbackConnectTimeout(t *testing.T) {
	cfg, err := pgconn.ParseConfig("host=127.0.0.1 sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, context.DeadlineExceeded }
	_, connectErr := pgconn.ConnectConfig(t.Context(), cfg)
	if !errors.Is(connectErr, context.DeadlineExceeded) {
		t.Fatalf("expected connect deadline: %v", connectErr)
	}
	calls := 0
	_, err = ReadWithFallback(
		t.Context(),
		[]*DB{{}, {}},
		func(context.Context, *DB) (int, error) {
			calls++
			if calls == 1 {
				return 0, fmt.Errorf("read: %w", connectErr)
			}
			return 1, nil
		},
	)
	if err != nil || calls != 2 {
		t.Fatalf("calls=%d error=%v", calls, err)
	}
}

// Scenario Outline: An invalid database list or callback prevents reads
// Given the caller supplies <input>
// When the caller invokes ReadWithFallback
// Then the function returns the zero value and an error without performing a read
func TestReadWithFallbackRejectsInput(t *testing.T) {
	read := func(context.Context, *DB) (int, error) { t.Fatal("callback called"); return 0, nil }
	for _, tc := range []struct {
		name string
		dbs  []*DB
		read func(context.Context, *DB) (int, error)
	}{
		{name: "empty", read: read},
		{name: "nil database", dbs: []*DB{{}, nil}, read: read},
		{name: "nil read", dbs: []*DB{{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := ReadWithFallback(t.Context(), tc.dbs, tc.read)
			require.Error(t, err)
			assert.Zero(t, value)
		})
	}
}

// Scenario: The first successful read ends the search
// Given three databases are listed in priority order and a request context is available
// When the first database is unavailable and the second returns 7
// Then the function returns 7 with no error
// And the read callback runs on the first and second databases in that order with the original context
func TestReadWithFallbackOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		want []int
	}{
		{"first succeeds", []int{0}},
		{"second succeeds", []int{0, 1}},
		{"third succeeds", []int{0, 1, 2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbs := []*DB{{}, {}, {}}
			ctx := t.Context()
			var order []int
			value, err := ReadWithFallback(ctx, dbs, func(attemptCtx context.Context, db *DB) (int, error) {
				require.Same(t, ctx, attemptCtx)
				for i, candidate := range dbs {
					if db == candidate {
						order = append(order, i)
						break
					}
				}
				if db != dbs[tc.want[len(tc.want)-1]] {
					return 99, io.EOF
				}
				return 7, nil
			})

			require.NoError(t, err)
			assert.Equal(t, 7, value)
			assert.Equal(t, tc.want, order)
		})
	}

}

// Scenario: A single attempt preserves the original query error
// Given the caller supplies two databases
// When the first database returns a nonzero result and a SQLSTATE 42P01 error
// Then the function returns the zero value and the same error object
// And the second database is never queried
func TestReadWithFallbackStopsOnQueryError(t *testing.T) {
	cause := &pgconn.PgError{Code: "42P01"}
	calls := 0

	value, err := ReadWithFallback(t.Context(), []*DB{{}, {}}, func(context.Context, *DB) (int, error) {
		calls++

		return 99, cause
	})

	require.Same(t, cause, err)
	assert.Zero(t, value)
	assert.Equal(t, 1, calls)
}

// Scenario: After multiple attempts the error contains causes only for databases that were tried
// Given the first and third of three databases are named db and the second is unnamed
// When the first database returns EOF and the second returns a SQL query error
// Then the result is zero and errors.Is matches both causes
// And the causes are labeled "read db (1 of 3)" and "read database 2 of 3"
// And the third database is never queried and its label is absent from the error
func TestReadWithFallbackLabels(t *testing.T) {
	named := func(name string) *DB { return &DB{state: &connState{name: name}} }
	for _, tc := range []struct {
		name   string
		dbs    []*DB
		labels []string
		causes []error
	}{
		{"stop on second", []*DB{named("db"), named(""), named("db")}, []string{"read db (1 of 3)", "read database 2 of 3"}, []error{io.EOF, &pgconn.PgError{Code: "42P01"}}},
		{"duplicated and empty", []*DB{named("m"), named(""), named("m")}, []string{"read m (1 of 3)", "read database 2 of 3", "read m (3 of 3)"}, []error{io.EOF, ErrBreakerOpen, pgconn.ErrConnClosed}},
		{"unique", []*DB{named("a"), named("b")}, []string{"read a", "read b"}, []error{io.EOF, ErrBreakerOpen}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			value, err := ReadWithFallback(t.Context(), tc.dbs, func(_ context.Context, db *DB) (int, error) {
				require.Less(t, calls, len(tc.causes))
				require.Same(t, tc.dbs[calls], db)
				cause := tc.causes[calls]
				calls++
				return 99, cause
			})

			require.Error(t, err)
			assert.Zero(t, value)
			assert.Equal(t, len(tc.causes), calls)
			for i, cause := range tc.causes {
				assert.ErrorIs(t, err, cause)
				assert.Contains(t, err.Error(), tc.labels[i]+":")
			}
			if calls < len(tc.dbs) {
				assert.NotContains(t, err.Error(), "read db (3 of 3)")
			}
		})
	}

}

func TestIsUnavailable(t *testing.T) {
	cfg, err := pgconn.ParseConfig("host=127.0.0.1 sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}

	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) { return nil, context.DeadlineExceeded }

	_, connectDeadline := pgconn.ConnectConfig(t.Context(), cfg)

	for _, tc := range []struct {
		name       string
		err        error
		isExpected bool
	}{
		{name: "server shutdown", err: &pgconn.PgError{Code: "57P01"}, isExpected: true},
		{name: "breaker open", err: fmt.Errorf("x: %w", ErrBreakerOpen), isExpected: true},
		{name: "connect deadline", err: connectDeadline, isExpected: true},
		{name: "undefined table", err: &pgconn.PgError{Code: "42P01"}},
		{name: "statement timeout", err: &pgconn.PgError{Code: "57014"}},
		{name: "canceled", err: context.Canceled},
		{name: "deadline", err: context.DeadlineExceeded},
		{name: "decoding EOF", err: pgx.ScanArgError{Err: io.EOF}},
		{name: "nil"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsUnavailable(tc.err); got != tc.isExpected {
				t.Fatalf("IsUnavailable(%v) = %t", tc.err, got)
			}
		})
	}
}

func TestReadUnavailableDeadlineWrappers(t *testing.T) {
	for _, tc := range []struct {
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
		{name: "mixed connect errors", err: errors.Join(context.DeadlineExceeded, &pgconn.PgError{Code: "42601"}), isConnect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isReadUnavailable(tc.err, tc.isConnect); got != tc.isExpected {
				t.Fatalf("got %t, want %t", got, tc.isExpected)
			}
		})
	}
}

func TestReadWithFallbackConnectionLimit(t *testing.T) {
	cfg, err := pgconn.ParseConfig("host=127.0.0.1 sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}

	cause := &pgconn.PgError{Code: "53300", Message: "too many connections"}
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		return nil, cause
	}
	_, err = pgconn.ConnectConfig(t.Context(), cfg)
	connectErr, isConnectError := errors.AsType[*pgconn.ConnectError](err)
	if !isConnectError || !errors.Is(err, cause) {
		t.Fatalf("expected connection error wrapping the limit error: %v", err)
	}

	replica, master := &DB{}, &DB{}
	calls := 0
	value, err := ReadWithFallback(
		t.Context(),
		[]*DB{replica, master},
		func(ctx context.Context, db *DB) (int, error) {
			calls++
			if db == replica {
				return 99, fmt.Errorf("read: %w", connectErr)
			}

			if db != master {
				t.Fatal("wrong fallback database")
			}

			return 42, nil
		},
	)
	if err != nil || calls != 2 || value != 42 {
		t.Fatalf(
			"calls=%d value=%d error=%v",
			calls,
			value,
			err,
		)
	}
}
