//go:build integration

package pgfx

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/fx"
)

func TestPingSQLStateConnectError(t *testing.T) {
	cfg := makePingIntegrationConfig(t)
	cfg.Database = "pgfx_missing_ping_database"
	poolCfg, err := cfg.poolConfig(makeOptions())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := pgconn.ConnectConfig(ctx, &poolCfg.ConnConfig.Config)
	if conn != nil {
		defer conn.Close(ctx)
	}
	if _, isOK := errors.AsType[*pgconn.ConnectError](err); !isOK {
		t.Fatalf("expected ConnectError, got %T", err)
	}
	if state := SQLState(err); state != "3D000" {
		t.Fatalf("SQLSTATE = %q", state)
	}
}

func TestPingSQLStateNamedPools(t *testing.T) {
	cfg := makePingIntegrationConfig(t)
	var failPrimary atomic.Bool
	var primary, replica *Ping
	app := fx.New(fx.NopLogger, fx.Supply(cfg, fx.Annotate(cfg, fx.ResultTags(`name:"replica"`))),
		MakeModule(WithPrepareConn(func(context.Context, *pgx.Conn) (bool, error) {
			if failPrimary.Load() {
				return true, &pgconn.PgError{Code: "08P01"}
			}
			return true, nil
		})), MakeModuleFor("replica", WithPrepareConn(func(context.Context, *pgx.Conn) (bool, error) { return true, &pgconn.PgError{Code: "53300"} })),
		PingModuleFor("", WithPingInterval(100*time.Millisecond), WithPingTimeout(100*time.Millisecond)),
		PingModuleFor("replica", WithPingInterval(100*time.Millisecond), WithPingTimeout(100*time.Millisecond)),
		fx.Invoke(fx.Annotate(func(p, r *Ping) { primary, replica = p, r }, fx.ParamTags("", `name:"replica"`))))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := app.Stop(stopCtx); err != nil {
			t.Error(err)
		}
	}()

	waitForAvailability(t, ctx, replica, true)
	waitForAvailability(t, ctx, primary, false)
	failPrimary.Store(true)
	waitForAvailability(t, ctx, primary, true)
}

func TestPingSQLStateStartupNotFiltered(t *testing.T) {
	cfg := makePingIntegrationConfig(t)
	var connection *DB
	app := fx.New(
		fx.NopLogger,
		fx.Supply(cfg),
		MakeModule(WithStartupPing(), WithPrepareConn(func(context.Context, *pgx.Conn) (bool, error) {
			return true, &pgconn.PgError{Code: "53300"}
		})),
		fx.Populate(&connection),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := app.Start(ctx)
	if err == nil {
		_ = app.Stop(ctx)
		t.Fatal("startup accepted a failed ping")
	}
	if SQLState(err) != "53300" {
		t.Fatalf("startup error: %v", err)
	}
	if connection.Pool != nil {
		t.Fatal("pool published before successful start")
	}
}

func TestPingConnectHookErrors(t *testing.T) {
	for _, hook := range []string{"AfterConnect", "ValidateConnect", "AfterNetConnect"} {
		t.Run(hook, func(t *testing.T) {
			for _, tc := range []struct {
				name string
				err  error
			}{
				{name: "unknown", err: errors.New("application hook failed")},
				{
					name: "57P03",
					err:  &pgconn.PgError{Code: "57P03"},
				},
				{name: "53300", err: &pgconn.PgError{Code: "53300"}},
				{name: "transport", err: io.EOF},
				{name: "network", err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}},
				{name: "TLS", err: tls.RecordHeaderError{}},
				{name: "timeout", err: context.DeadlineExceeded},
				{name: "joined", err: errors.Join(errors.New("application hook failed"), io.EOF)},
			} {
				t.Run(tc.name, func(t *testing.T) {
					cfg := makePingIntegrationConfig(t)
					db, err := MakeDB(t.Context(), cfg, WithBeforeConnect(func(_ context.Context, cfg *pgx.ConnConfig) error {
						callback := func(context.Context, *pgconn.PgConn) error { return tc.err }

						if hook == "AfterConnect" {
							cfg.Config.AfterConnect = callback
						} else if hook == "ValidateConnect" {
							cfg.ValidateConnect = callback
						} else {
							cfg.AfterNetConnect = func(_ context.Context, _ *pgconn.Config, conn net.Conn) (net.Conn, error) {
								return conn, tc.err
							}
						}

						return nil
					}))
					if err != nil {
						t.Fatal(err)
					}
					defer db.Close()

					ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
					defer cancel()
					err = db.Ping(ctx)
					if !errors.Is(err, tc.err) {
						t.Fatalf("hook error was not preserved: %v", err)
					}
					if _, isOK := errors.AsType[*pgconn.ConnectError](err); !isOK {
						t.Fatalf("expected ConnectError, got %T", err)
					}
				})
			}
		})
	}
}

func TestPingTLSRefusal(t *testing.T) {
	cfg := makePingIntegrationConfig(t)
	db, err := MakeDB(
		t.Context(),
		cfg,
		WithTLS(&tls.Config{ServerName: "localhost"}),
		WithBeforeConnect(func(_ context.Context, cfg *pgx.ConnConfig) error {
			cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) {
				client, server := net.Pipe()

				go func() {
					defer server.Close()

					var request [8]byte

					if _, err := io.ReadFull(server, request[:]); err == nil {
						_, _ = server.Write([]byte{'N'})
					}
				}()

				return client, nil
			}

			return nil
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	err = db.Ping(ctx)
	if _, isOK := errors.AsType[*pgconn.ConnectError](err); !isOK {
		t.Fatalf("expected ConnectError, got %v", err)
	}
}
