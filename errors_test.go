package pgfx

import (
	"context"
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

type wrappedTimeout struct{ error }

type adaptedPostgresError struct{ value *pgconn.PgError }

func (e adaptedPostgresError) Error() string { return "adapted error" }

func (e adaptedPostgresError) As(target any) bool {
	p, ok := target.(**pgconn.PgError)
	if ok {
		*p = e.value
	}

	return ok
}

func (wrappedTimeout) Timeout() bool { return true }

func (wrappedTimeout) Temporary() bool { return true }

func (e wrappedTimeout) Unwrap() error { return e.error }

func TestPostgresErrorClassification(t *testing.T) {
	pgErr := &pgconn.PgError{Code: "23505", ConstraintName: "email_key"}
	errWrapped := fmt.Errorf("insert: %w", pgErr)
	errJoined := errors.Join(errors.New("cleanup"), errWrapped)

	for _, err := range []error{pgErr, errWrapped, errJoined} {
		require.Same(t, pgErr, AsPgError(err))
		assert.Equal(t, "23505", SQLState(err))
	}

	var typedNil *pgconn.PgError

	for _, err := range []error{nil, errors.New("other"), typedNil} {
		require.Nil(t, AsPgError(err))
		assert.Len(t, SQLState(err), 0)
	}
}

func TestAsPgErrorCustomAndJoinOrder(t *testing.T) {
	first := &pgconn.PgError{Code: "23505"}
	second := &pgconn.PgError{Code: "23503"}

	for _, err := range []error{adaptedPostgresError{value: first}, errors.Join(first, second)} {
		require.Same(t, first, AsPgError(err))
		assert.Equal(t, first.Code, SQLState(err))
	}
}

func TestIsConstraint(t *testing.T) {
	first := &pgconn.PgError{Code: "23505", ConstraintName: "users_email_key"}
	second := &pgconn.PgError{Code: "23503", ConstraintName: "orders_user_key"}

	for _, err := range []error{
		first,
		fmt.Errorf("insert: %w", first),
		errors.Join(first, second),
		adaptedPostgresError{value: first},
	} {
		require.True(t, IsConstraint(err, "23505", "users_email_key"))

		require.False(t, IsConstraint(err, "23503", "users_email_key"))
		require.False(t, IsConstraint(err, "23505", "orders_user_key"))
		require.False(t, IsConstraint(err, "", "users_email_key"))
		assert.False(t, IsConstraint(err, "23505", ""))
	}

	require.False(t, IsConstraint(errors.Join(first, second), "23503", "orders_user_key"))

	var typedNil *pgconn.PgError

	for _, err := range []error{nil, typedNil, errors.New("other")} {
		assert.False(t, IsConstraint(err, "23505", "users_email_key"))
	}
}

func TestTargetSessionAttrsErrors(t *testing.T) {
	for _, cause := range []error{
		pgconn.ErrPrimaryConnection,
		pgconn.ErrStandbyConnection,
		pgconn.ErrReadOnlyConnection,
		pgconn.ErrReadWriteConnection,
	} {
		t.Run(cause.Error(), func(t *testing.T) {
			wrapped := fmt.Errorf("check session: %w", cause)
			for _, err := range []error{cause, wrapped, &connectHookError{err: wrapped}} {
				assert.True(t, IsUnavailable(err))
				result, _ := classifyError(err)
				assert.Equal(t, outcomeFailure, result)
			}
		})
	}

	tests := []struct {
		name          string
		other         error
		isUnavailable bool
		expected      outcome
	}{
		{name: "role", other: pgconn.ErrReadOnlyConnection, isUnavailable: true, expected: outcomeFailure},
		{name: "application", other: errors.New("hook failed"), expected: outcomeFailure},
		{name: "canceled", other: context.Canceled, expected: outcomeNeutral},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := errors.Join(pgconn.ErrPrimaryConnection, tt.other)
			assert.Equal(t, tt.isUnavailable, IsUnavailable(err))
			result, _ := classifyError(err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestWrappedNetworkTimeout(t *testing.T) {
	cause := errors.New("timer expired")
	timeout := wrappedTimeout{cause}
	dns := &net.DNSError{IsTimeout: true, UnwrapErr: cause}
	network := &net.OpError{Op: "read", Err: cause}
	tests := []struct {
		name          string
		err           error
		isUnavailable bool
		expected      outcome
	}{
		{name: "dns", err: dns, expected: outcomeFailure},
		{name: "wrapped", err: fmt.Errorf("read: %w", timeout), expected: outcomeFailure},
		{name: "nested network", err: wrappedTimeout{network}, expected: outcomeFailure},
		{name: "ordinary network", err: network, isUnavailable: true, expected: outcomeFailure},
		{name: "joined", err: errors.Join(timeout, pgconn.ErrConnClosed), expected: outcomeFailure},
		{
			name:          "dial",
			err:           &net.OpError{Op: "dial", Err: timeout},
			isUnavailable: true,
			expected:      outcomeFailure,
		},
		{
			name:          "nested dial",
			err:           wrappedTimeout{&net.OpError{Op: "dial", Err: cause}},
			isUnavailable: true,
			expected:      outcomeFailure,
		},
		{
			name:          "dial with network cause",
			err:           &net.OpError{Op: "dial", Err: wrappedTimeout{&net.DNSError{Err: "lookup failed"}}},
			isUnavailable: true,
			expected:      outcomeFailure,
		},
		{name: "canceled", err: wrappedTimeout{context.Canceled}, expected: outcomeNeutral},
		{name: "decode", err: pgx.ScanArgError{Err: timeout}, expected: outcomeNeutral},
		{name: "statement", err: wrappedTimeout{&pgconn.PgError{Code: "22012"}}, expected: outcomeSuccess},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.isUnavailable, IsUnavailable(tt.err))
			result, _ := classifyError(tt.err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestTimeoutClosedConnection(t *testing.T) {
	for _, cause := range []error{io.EOF, io.ErrUnexpectedEOF, net.ErrClosed, pgconn.ErrConnClosed} {
		t.Run(cause.Error(), func(t *testing.T) {
			timeout := wrappedTimeout{cause}
			require.True(t, IsUnavailable(cause))
			require.True(t, IsUnavailable(&net.OpError{Op: "dial", Err: timeout}))
			require.False(t, IsUnavailable(&net.OpError{Op: "read", Err: timeout}))
			require.False(t, IsUnavailable(errors.Join(timeout, cause)))
			require.False(t, IsUnavailable(pgx.ScanArgError{Err: timeout}))
			result, retry := classifyError(timeout)
			require.Equal(t, outcomeFailure, result)
			require.False(t, retry)
		})
	}
}

func benchmarkOperation(b *testing.B, run func()) {
	b.Run("sequential", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			run()
		}
	})
	b.Run("parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				run()
			}
		})
	})
}

func BenchmarkClassifyError(b *testing.B) {
	server := &pgconn.PgError{Code: "23505"}
	joined := errors.Join(fmt.Errorf("read: %w", pgconn.ErrConnClosed), server)
	b.Run("server", func(b *testing.B) {
		benchmarkOperation(b, func() { _, _ = classifyError(server) })
	})
	b.Run("joined", func(b *testing.B) {
		benchmarkOperation(b, func() { _, _ = classifyError(joined) })
	})
}
