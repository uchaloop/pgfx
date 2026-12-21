//go:build integration

package pgfx

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/secret/v2"
	"go.uber.org/fx"
)

func makeIntegrationConfig(t *testing.T, connect time.Duration) Config {
	t.Helper()

	host := os.Getenv("PGFX_TEST_HOST")
	if len(host) == 0 {
		t.Skip("PGFX_TEST_HOST is not set")
	}

	return Config{
		Host:     host,
		Database: testEnv("PGFX_TEST_DATABASE", "pgfx_test"),
		User:     testEnv("PGFX_TEST_USER", "postgres"),
		Password: secret.New(os.Getenv("PGFX_TEST_PASSWORD")),
		TLS:      TLSConfig{Mode: "disable"},
		Timeouts: TimeoutConfig{Connect: connect},
	}
}

func TestPostgresIntegration(t *testing.T) {
	cfg := makeIntegrationConfig(t, 5*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	db, err := openTestPool(t, ctx, cfg)
	if err != nil {
		t.Fatalf("pool startup: %v", err)
	}

	pool := db

	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	one, err := FetchValue[int](ctx, db, "SELECT 1")
	if err != nil {
		t.Fatalf("FetchValue: %v", err)
	}

	if one != 1 {
		t.Fatalf("FetchValue = %d, want 1", one)
	}

	const table = "pgfx_integration_items"

	if _, err := pool.Exec(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
		t.Fatalf("drop stale table: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()

		_, _ = pool.Exec(cleanupCtx, "DROP TABLE IF EXISTS "+table)
	})
	if _, err := pool.Exec(ctx, "CREATE TABLE "+table+" (id bigint PRIMARY KEY)"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	if err := pgx.BeginTxFunc(
		ctx,
		db,
		pgx.TxOptions{},
		func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "INSERT INTO "+table+" (id) VALUES (1)")
			if err != nil {
				return err
			}

			count, err := FetchValue[int64](ctx, tx, "SELECT COUNT(*) FROM "+table)
			if err != nil {
				return err
			}

			if count != 1 {
				return errors.New("insert is not visible inside transaction")
			}

			return nil
		},
	); err != nil {
		t.Fatalf("committed Tx: %v", err)
	}

	requireIntegrationCount(t, ctx, db, table, 1)

	errRollback := errors.New("rollback requested")
	err = pgx.BeginTxFunc(
		ctx,
		db,
		pgx.TxOptions{},
		func(tx pgx.Tx) error {
			if _, errExec := tx.Exec(ctx, "INSERT INTO "+table+" (id) VALUES (2)"); errExec != nil {
				return errExec
			}

			return errRollback
		},
	)
	if !errors.Is(err, errRollback) {
		t.Fatalf("rolled-back Tx error = %v, want %v", err, errRollback)
	}

	requireIntegrationCount(t, ctx, db, table, 1)
}

func TestFxLifecycleIntegration(t *testing.T) {
	var connection *pgxpool.Pool

	options := fx.Options(
		fx.NopLogger,

		fx.Supply(
			makeIntegrationConfig(t, 5*time.Second),
		),

		Module,

		fx.Invoke(
			func(lc fx.Lifecycle, got *pgxpool.Pool) {
				connection = got
				lc.Append(fx.Hook{
					OnStart: func(ctx context.Context) error {
						return got.Ping(ctx)
					},
				})
			},
		),
	)
	startCtx, startCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer startCancel()

	app := fx.New(
		options,
	)
	err := app.Start(startCtx)
	if err != nil {
		t.Fatalf("start Fx app: %v", err)
	}

	if err := connection.Ping(startCtx); err != nil {
		t.Fatalf("ping after start: %v", err)
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer stopCancel()

	if err := app.Stop(stopCtx); err != nil {
		t.Fatalf("stop Fx app: %v", err)
	}

	if err := connection.Ping(context.Background()); err == nil {
		t.Fatal("pool remained open")
	}

}

func TestFxLifecycleStartFailsWhenPingFails(t *testing.T) {
	cfg := Config{
		IsStartupPingEnabled: true,
		Host:                 "127.0.0.1:1",
		Database:             "app",
		TLS:                  TLSConfig{Mode: "disable"},
		Timeouts:             TimeoutConfig{Connect: 200 * time.Millisecond},
	}

	var connection *pgxpool.Pool

	options := fx.Options(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		Module,

		fx.Invoke(
			func(got *pgxpool.Pool) {
				connection = got
			},
		),
	)
	startCtx, startCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer startCancel()

	app := fx.New(
		options,
	)
	if err := app.Start(startCtx); err == nil {
		_ = app.Stop(startCtx)
		t.Fatal("Fx app started with an unreachable PostgreSQL endpoint")
	}

	if connection == nil || connection.Ping(t.Context()) == nil {
		t.Fatal("expected closed pool after failed startup")
	}
}

func requireIntegrationCount(
	t *testing.T,
	ctx context.Context,
	db *pgxpool.Pool,
	table string,
	want int64,
) {
	t.Helper()

	got, err := FetchValue[int64](ctx, db, "SELECT COUNT(*) FROM "+table)
	if err != nil {
		t.Fatalf("count rows: %v", err)
	}

	if got != want {
		t.Fatalf("row count = %d, want %d", got, want)
	}
}

func testEnv(name, fallback string) string {
	if value := os.Getenv(name); len(value) != 0 {
		return value
	}

	return fallback
}

// The consumer receives the same DB before startup and stops before the pool closes.
func TestFxDBConsumerLifecycle(t *testing.T) {
	var (
		db        *pgxpool.Pool
		isStopped bool
	)

	options := fx.Options(
		fx.NopLogger,

		fx.Supply(
			makeIntegrationConfig(t, 5*time.Second),
		),

		Module,

		fx.Invoke(
			func(lc fx.Lifecycle, got *pgxpool.Pool) {
				db = got
				if db == nil {
					t.Fatal("missing pool during construction")
				}

				lc.Append(fx.Hook{
					OnStart: func(ctx context.Context) error {
						value, err := FetchValue[int](ctx, db, "SELECT 1")
						if err != nil {
							return err
						}

						if value != 1 {
							return errors.New("unexpected value")
						}

						return nil
					},
					OnStop: func(ctx context.Context) error {
						isStopped = true

						return db.Ping(ctx)
					},
				})
			},
		),
	)
	app := fx.New(
		options,
	)
	err := app.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = app.Stop(context.Background())
	})
	if err := app.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}

	if !isStopped {
		t.Fatal("consumer stop hook not called")
	}

	if err := db.Ping(t.Context()); err == nil {
		t.Fatal("pool not closed")
	}
}

// A later hook failure closes the already-started pool during startup rollback.
func TestFxDBLaterStartFailureClosesPool(t *testing.T) {
	var db *pgxpool.Pool

	errExpected := errors.New("consumer start failed")
	options := fx.Options(
		fx.NopLogger,

		fx.Supply(
			makeIntegrationConfig(t, 5*time.Second),
		),

		Module,

		fx.Invoke(
			func(lc fx.Lifecycle, got *pgxpool.Pool) {
				db = got
				lc.Append(fx.Hook{
					OnStart: func(ctx context.Context) error {
						if err := db.Ping(ctx); err != nil {
							return err
						}

						return errExpected
					},
				})
			},
		),
	)
	testApp := fx.New(
		options,
	)
	if err := testApp.Start(t.Context()); !errors.Is(err, errExpected) {
		t.Fatalf("start: %v", err)
	}

	if db == nil {
		t.Fatal("database hook did not start")
	}

	if err := db.Ping(t.Context()); err == nil {
		t.Fatal("pool not closed after rollback")
	}
}

func TestNativePoolPostgres(t *testing.T) {
	cfg := makeIntegrationConfig(t, 5*time.Second)
	cfg.IsStartupPingEnabled = true
	var pool *pgxpool.Pool

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		Module,

		fx.Populate(
			&pool,
		),
	)
	err := app.Start(ctx)
	cancel()
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := app.Stop(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	value, err := BeginTxValue(
		t.Context(),
		pool,
		pgx.TxOptions{},
		func(tx pgx.Tx) (int, error) {
			const createTable = `
CREATE TEMP TABLE native_test (
    id integer
)
ON COMMIT DROP
`

			if err := Exec(t.Context(), tx, createTable); err != nil {
				return 0, err
			}

			if err := Exec(t.Context(), tx, "INSERT INTO native_test VALUES ($1)", 42); err != nil {
				return 0, err
			}

			return FetchValue[int](t.Context(), tx, "SELECT id FROM native_test")
		},
	)
	if err != nil || value != 42 {
		t.Fatalf("value=%d err=%v", value, err)
	}
}

func TestPoolSQLStateConnectError(t *testing.T) {
	cfg := makeIntegrationConfig(t, time.Second)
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

	if _, ok := errors.AsType[*pgconn.ConnectError](err); !ok {
		t.Fatalf("expected ConnectError, got %T", err)
	}

	if state := SQLState(err); state != "3D000" {
		t.Fatalf("SQLSTATE = %q", state)
	}
}
