// Package pgfxtest connects integration tests to an existing PostgreSQL server.
// It does not create databases, isolate tests, run migrations or skip tests.
package pgfxtest

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/secret/v2"
	"go.uber.org/fx"
)

// Pool starts a verified test pool from PGFX_TEST_* and stops it at cleanup.
// PGFX_TEST_HOST and PGFX_TEST_DATABASE are required. Missing required
// settings or invalid configuration fail the test.
func Pool(t testing.TB, opts ...pgfx.Option) *pgxpool.Pool {
	t.Helper()
	cfg, err := Config()
	if err != nil {
		t.Fatal(err)
	}

	return PoolWithConfig(t, cfg, opts...)
}

// PoolWithConfig starts a dedicated Fx app and registers cleanup with t.
// Set Host and Database explicitly. Regardless of cfg.IsStartupPingEnabled,
// the helper pings once after startup and stops the app if the ping fails.
func PoolWithConfig(t testing.TB, cfg pgfx.Config, opts ...pgfx.Option) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool, err := startPool(t, ctx, cfg, opts...)
	if err != nil {
		t.Fatal(err)
	}

	return pool
}

func startPool(
	t testing.TB,
	ctx context.Context,
	cfg pgfx.Config,
	opts ...pgfx.Option,
) (*pgxpool.Pool, error) {
	t.Helper()
	if len(strings.TrimSpace(cfg.Host)) == 0 || len(cfg.Database) == 0 {
		return nil, errors.New("explicit test host and database required")
	}

	cfg.IsStartupPingEnabled = false
	var pool *pgxpool.Pool

	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		pgfx.Module,
		pgfx.Options(opts...),

		fx.Populate(
			&pool,
		),
	)
	if err := app.Start(context.Background()); err != nil {
		return nil, err
	}

	if err := pool.Ping(ctx); err != nil {
		return nil, errors.Join(err, app.Stop(context.Background()))
	}

	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), app.StopTimeout())
		defer cancel()
		if err := app.Stop(stop); err != nil {
			t.Error(err)
		}
	})

	return pool, nil
}

// Config reads PGFX_TEST_HOST, DATABASE, USER, PASSWORD, TLS_MODE and MAX_CONNS
// with the PGFX_TEST_ prefix. TLS defaults to disable for disposable local servers.
func Config() (pgfx.Config, error) {
	mode := os.Getenv("PGFX_TEST_TLS_MODE")
	if len(mode) == 0 {
		mode = "disable"
	}

	cfg := pgfx.Config{
		Host:     os.Getenv("PGFX_TEST_HOST"),
		Database: os.Getenv("PGFX_TEST_DATABASE"),
		User:     os.Getenv("PGFX_TEST_USER"),
		Password: secret.New(os.Getenv("PGFX_TEST_PASSWORD")),
		TLS:      pgfx.TLSConfig{Mode: mode},
	}

	if value := os.Getenv("PGFX_TEST_MAX_CONNS"); len(value) != 0 {
		maxConns, err := strconv.ParseInt(value, 10, 32)
		if err != nil {
			return pgfx.Config{}, fmt.Errorf("invalid PGFX_TEST_MAX_CONNS: %w", err)
		}

		cfg.Pool.MaxConns = int32(maxConns)
	}

	return cfg, nil
}
