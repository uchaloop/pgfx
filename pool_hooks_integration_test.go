//go:build integration

package pgfx

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

type timeoutConn struct {
	net.Conn
	cause error
}

func (c timeoutConn) Read(buf []byte) (int, error) {
	n, err := c.Conn.Read(buf)
	if err != nil {
		if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
			return n, wrappedTimeout{c.cause}
		}

		return n, err
	}

	return n, nil
}

func makePoolHooksTestDB(t *testing.T, mode string, opts ...Option) *pgxpool.Pool {
	t.Helper()
	cfg := makeIntegrationConfig(t, time.Second)
	cfg.Pool.MaxConns = 1
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var connection *pgxpool.Pool

	supply := fx.Supply(
		cfg,
	)
	name := Default
	consumer := fx.Populate(
		&connection,
	)
	if mode == "named" {
		supply = fx.Supply(
			fx.Annotate(
				cfg,
				fx.ResultTags(`name:"replica"`),
			),
		)
		name = "replica"
		consumer = fx.Invoke(
			fx.Annotate(
				func(c *pgxpool.Pool) {
					connection = c
				},
				fx.ParamTags(`name:"replica"`),
			),
		)
	}

	app := fx.New(
		fx.NopLogger,

		supply,
		ModuleFor(name),
		OptionsFor(name, opts...),
		consumer,
	)
	err := app.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()

		if err := app.Stop(stopCtx); err != nil {
			t.Error(err)
		}
	})
	db := connection

	return db
}

func TestPoolHooksLifecycle(t *testing.T) {
	for _, mode := range []string{"default", "named"} {
		t.Run(mode, func(t *testing.T) {
			var (
				isDiscardRequested atomic.Bool
				pingPID            atomic.Uint32
			)

			closed := make(chan uint32, 4)
			db := makePoolHooksTestDB(
				t,
				mode,
				WithPoolConfig(func(poolCfg *pgxpool.Config) {
					poolCfg.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
						const query = "SELECT set_config('application_name', 'prepared', FALSE)"

						if _, err := conn.Exec(ctx, query); err != nil {
							return true, err
						}

						return true, nil
					}
					poolCfg.AfterRelease = func(*pgx.Conn) bool { return !isDiscardRequested.Load() }
					poolCfg.BeforeClose = func(conn *pgx.Conn) {
						closed <- conn.PgConn().PID()
					}
					poolCfg.ShouldPing = func(_ context.Context, params pgxpool.ShouldPingParams) bool {
						pingPID.Store(params.Conn.PgConn().PID())

						return true
					}
				}),
			)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			first, err := db.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}

			defer first.Release()

			pid := first.Conn().PgConn().PID()
			if pingPID.Load() != pid {
				t.Fatal("ShouldPing did not receive the acquired connection")
			}

			var name string

			if err := first.QueryRow(ctx, "SHOW application_name").Scan(&name); err != nil || name != "prepared" {
				t.Fatalf("PrepareConn session state: %q, %v", name, err)
			}

			first.Release()
			second, err := db.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}

			defer second.Release()

			if second.Conn().PgConn().PID() != pid {
				t.Fatal("AfterRelease(true) did not retain connection")
			}

			isDiscardRequested.Store(true)
			second.Release()

			select {
			case got := <-closed:
				if got != pid {
					t.Fatalf("BeforeClose PID=%d, want %d", got, pid)
				}
			case <-ctx.Done():
				t.Fatal("AfterRelease(false) did not close connection")
			}

			isDiscardRequested.Store(false)
			third, err := db.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}

			defer third.Release()

			if third.Conn().PgConn().PID() == pid {
				t.Fatal("discarded connection reused")
			}

			third.Release()
		})
	}
}

func TestPoolPrepareConnOutcomes(t *testing.T) {
	tests := []struct {
		name       string
		isRetained bool
		isError    bool
	}{
		{name: "keep", isRetained: true},
		{name: "retry"},
		{name: "keep_error", isRetained: true, isError: true},
		{name: "discard_error", isError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				isArmed     atomic.Bool
				rejectedPID atomic.Uint32
			)

			errExpected := errors.New("prepare rejected")
			db := makePoolHooksTestDB(t, "default", WithPoolConfig(func(poolCfg *pgxpool.Config) {
				poolCfg.PrepareConn = func(_ context.Context, conn *pgx.Conn) (bool, error) {
					if !isArmed.CompareAndSwap(true, false) {
						return true, nil
					}

					rejectedPID.Store(conn.PgConn().PID())
					if tt.isError {
						return tt.isRetained, errExpected
					}

					return tt.isRetained, nil
				}
			}))
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			isArmed.Store(true)
			conn, err := db.Acquire(ctx)
			if tt.isError {
				if !errors.Is(err, errExpected) {
					if conn != nil {
						conn.Release()
					}

					t.Fatalf("Acquire error: %v", err)
				}

				conn, err = db.Acquire(ctx)
			}

			if err != nil {
				t.Fatal(err)
			}

			defer conn.Release()

			if rejectedPID.Load() == 0 {
				t.Fatal("PrepareConn did not run")
			}

			isSame := conn.Conn().PgConn().PID() == rejectedPID.Load()
			if isSame != tt.isRetained {
				t.Fatalf("connection retained=%v, want %v", isSame, tt.isRetained)
			}
		})
	}
}

func TestPoolShouldPingDecision(t *testing.T) {
	for _, isPing := range []bool{false, true} {
		name := "skip"
		if isPing {
			name = "ping"
		}

		t.Run(name, func(t *testing.T) {
			db := makePoolHooksTestDB(t, "default", WithPoolConfig(func(poolCfg *pgxpool.Config) {
				poolCfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool {
					return isPing
				}
			}))
			admin := makePoolHooksTestDB(t, "default")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			conn, err := db.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}

			pid := conn.Conn().PgConn().PID()
			conn.Release()
			var isTerminated bool

			if err := admin.QueryRow(
				ctx,
				"SELECT pg_terminate_backend($1, 5000)",
				pid,
			).Scan(&isTerminated); err != nil || !isTerminated {
				t.Fatalf("terminate idle test connection: %v, %v", isTerminated, err)
			}

			conn, err = db.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}

			defer conn.Release()

			isReplaced := conn.Conn().PgConn().PID() != pid
			if isReplaced != isPing {
				t.Fatalf("terminated connection replaced=%v, want %v", isReplaced, isPing)
			}
		})
	}
}

func TestPoolPrepareConnCancellation(t *testing.T) {
	db := makePoolHooksTestDB(t, "default", WithPoolConfig(func(poolCfg *pgxpool.Config) {
		poolCfg.PrepareConn = func(ctx context.Context, _ *pgx.Conn) (bool, error) {
			<-ctx.Done()

			return false, ctx.Err()
		}
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	conn, err := db.Acquire(ctx)
	if conn != nil {
		conn.Release()
		t.Fatal("connection returned after cancellation")
	}

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Acquire: %v", err)
	}
}

func TestPoolConnectHookErrors(t *testing.T) {
	cfg := makeIntegrationConfig(t, time.Second)
	backup := makeTestPool(t, cfg)
	cfg.Breaker = BreakerConfig{Failures: 1, OpenFor: time.Minute}
	tests := []struct {
		name       string
		err        error
		isFallback bool
		isOpen     bool
	}{
		{name: "unknown", err: errors.New("application hook failed")},
		{name: "57P03", err: &pgconn.PgError{Code: "57P03"}, isFallback: true, isOpen: true},
		{name: "53300", err: &pgconn.PgError{Code: "53300"}, isFallback: true, isOpen: true},
		{name: "transport", err: io.EOF, isFallback: true, isOpen: true},
		{
			name:       "network",
			err:        &net.OpError{Op: "dial", Err: errors.New("connection refused")},
			isFallback: true,
			isOpen:     true,
		},
		{name: "TLS", err: tls.RecordHeaderError{}, isFallback: true, isOpen: true},
		{name: "timeout", err: context.DeadlineExceeded, isOpen: true},
		{name: "wrapped timeout", err: wrappedTimeout{errors.New("hook timer expired")}, isOpen: true},
		{name: "canceled", err: context.Canceled},
		{name: "joined", err: errors.Join(errors.New("application hook failed"), io.EOF), isOpen: true},
		{name: "role", err: fmt.Errorf("validate: %w", pgconn.ErrPrimaryConnection), isFallback: true, isOpen: true},
		{
			name:       "roles",
			err:        errors.Join(pgconn.ErrPrimaryConnection, pgconn.ErrReadOnlyConnection),
			isFallback: true,
			isOpen:     true,
		},
		{name: "mixed", err: errors.Join(errors.New("hook failed"), pgconn.ErrPrimaryConnection), isOpen: true},
	}

	for _, hook := range []string{"AfterConnect", "ValidateConnect", "AfterNetConnect"} {
		t.Run(hook, func(t *testing.T) {
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					db := makeTestPool(
						t,
						cfg,
						WithPoolConfig(func(poolCfg *pgxpool.Config) {
							poolCfg.BeforeConnect = func(_ context.Context, cfg *pgx.ConnConfig) error {
								callback := func(context.Context, *pgconn.PgConn) error { return tt.err }

								if hook == "AfterConnect" {
									cfg.Config.AfterConnect = callback
								} else if hook == "ValidateConnect" {
									cfg.ValidateConnect = callback
								} else {
									cfg.AfterNetConnect = func(
										_ context.Context,
										_ *pgconn.Config,
										conn net.Conn,
									) (net.Conn, error) {
										return conn, tt.err
									}
								}

								return nil
							}
						}),
					)
					err := checkConnectFallback(t, db, backup, tt.isFallback, tt.isOpen)
					require.ErrorIs(t, err, tt.err)
				})
			}
		})
	}
}

func checkConnectFallback(t *testing.T, db, backup *pgxpool.Pool, isFallback, isOpen bool) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var firstErr error

	isBackupUsed, err := ReadWithFallback(
		ctx,
		[]*pgxpool.Pool{db, backup},
		func(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
			if pool == backup {
				return true, pool.Ping(ctx)
			}

			firstErr = pool.Ping(ctx)

			return false, firstErr
		},
	)
	_, ok := errors.AsType[*pgconn.ConnectError](firstErr)
	require.True(t, ok, "expected ConnectError, got %v", firstErr)
	require.Equal(t, isFallback, IsUnavailable(firstErr))
	require.Equal(t, isOpen, isBreakerOpen(BreakerFor(db)))
	require.Equal(t, isFallback, isBackupUsed)
	if isFallback {
		require.NoError(t, err)
	} else {
		require.ErrorIs(t, err, firstErr)
	}

	return firstErr
}

func TestPoolRequiresStandby(t *testing.T) {
	cfg := makeIntegrationConfig(t, time.Second)
	backup := makeTestPool(t, cfg)
	t.Setenv("PGTARGETSESSIONATTRS", "standby")
	cfg.Breaker = BreakerConfig{Failures: 1, OpenFor: time.Minute}
	db := makeTestPool(t, cfg)
	err := checkConnectFallback(t, db, backup, true, true)
	require.ErrorIs(t, err, pgconn.ErrPrimaryConnection)
}

func TestPoolWrappedReadTimeout(t *testing.T) {
	for _, cause := range []error{
		errors.New("read timer expired"),
		io.EOF,
		io.ErrUnexpectedEOF,
		net.ErrClosed,
		pgconn.ErrConnClosed,
	} {
		t.Run(cause.Error(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()

			cfg := makeIntegrationConfig(t, time.Second)
			backup := makeTestPool(t, cfg)
			cfg.Breaker = BreakerConfig{Failures: 1, OpenFor: time.Minute}
			db := makeTestPool(t, cfg, WithPoolConfig(func(p *pgxpool.Config) {
				p.ConnConfig.AfterNetConnect = func(
					_ context.Context,
					_ *pgconn.Config,
					conn net.Conn,
				) (net.Conn, error) {
					return timeoutConn{Conn: conn, cause: cause}, nil
				}
			}))
			attempts := 0

			_, err := ReadWithFallback(
				ctx,
				[]*pgxpool.Pool{db, backup},
				func(ctx context.Context, pool *pgxpool.Pool) (int, error) {
					attempts++
					if pool == backup {
						return 0, pool.Ping(ctx)
					}

					conn, err := pool.Acquire(ctx)
					if err != nil {
						return 0, err
					}
					defer conn.Release()

					if err := conn.Conn().PgConn().Conn().SetReadDeadline(time.Now()); err != nil {
						return 0, err
					}

					return 0, conn.Ping(ctx)
				},
			)
			require.Equal(t, 1, attempts)
			require.True(t, pgconn.Timeout(err), "expected pgx timeout, got %v", err)
			require.ErrorIs(t, err, cause)
			_, ok := errors.AsType[wrappedTimeout](err)
			require.True(t, ok)
			require.False(t, IsUnavailable(err))
			require.True(t, isBreakerOpen(BreakerFor(db)))
		})
	}
}
