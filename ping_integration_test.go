//go:build integration

package pgfx

import (
	"context"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/fx"
)

func makePingIntegrationConfig(t *testing.T) Config {
	cfg := makeIntegrationConfig(t, time.Second)
	cfg.Pool.MaxConns = 1
	cfg.Ping = PingConfig{Interval: 100 * time.Millisecond, Timeout: 100 * time.Millisecond}

	return cfg
}

func TestPingPoolRecovery(t *testing.T) {
	cfg := makePingIntegrationConfig(t)
	cfg.Ping = PingConfig{Interval: 20 * time.Millisecond, Timeout: 10 * time.Millisecond}
	var (
		db *pgxpool.Pool
		h  *Ping
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		Module,

		fx.Populate(
			&db,
			&h,
		),
	)
	err := app.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := app.Stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	conn, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer conn.Release()
	waitForAvailability(t, ctx, h, true)
	conn.Release()
	waitForAvailability(t, ctx, h, false)
}

func waitForAvailability(
	t *testing.T,
	ctx context.Context,
	h *Ping,
	isFailed bool,
) error {
	t.Helper()
	watch, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		isMatched bool
		result    error
	)

	h.WatchAvailability(watch, func(err error) {
		if (err != nil) == isFailed {
			result = err
			isMatched = true
			cancel()
		}
	})
	if !isMatched {
		t.Fatal("missing pool observation")
	}

	return result
}

func TestPingPostgresRestart(t *testing.T) {
	ctl, data := os.Getenv("PGFX_HEALTH_PG_CTL"), os.Getenv("PGFX_HEALTH_PG_DATA")
	if len(ctl) == 0 || len(data) == 0 {
		t.Skip("requires disposable postgres cluster")
	}

	var h *Ping

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			makePingIntegrationConfig(t),
		),

		Module,

		fx.Populate(
			&h,
		),
	)
	err := app.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := app.Stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	waitForAvailability(t, ctx, h, false)
	controlPostgres(t, ctl, data, "stop")
	isStopped := true
	defer func() {
		if isStopped {
			controlPostgres(t, ctl, data, "start")
		}
	}()
	waitForAvailability(t, ctx, h, true)
	controlPostgres(t, ctl, data, "start")
	isStopped = false
	waitForAvailability(t, ctx, h, false)
}

func controlPostgres(
	t *testing.T,
	ctl string,
	data string,
	action string,
) {
	t.Helper()

	args := []string{"-D", data, "-w", action}

	if action == "stop" {
		args = append(args, "-m", "fast")
	}

	if action == "start" {
		args = append(args, "-l", data+"/health-test.log")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if output, err := exec.CommandContext(ctx, ctl, args...).CombinedOutput(); err != nil {
		t.Fatalf("pg_ctl %s: %v\n%s", action, err, output)
	}
}

func TestPingSQLStateNamedPools(t *testing.T) {
	cfg := makePingIntegrationConfig(t)
	var (
		failPrimary      atomic.Bool
		primary, replica *Ping
	)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
			fx.Annotate(
				cfg,
				fx.ResultTags(`name:"replica"`),
			),
		),

		Module,
		Options(WithPoolConfig(func(poolCfg *pgxpool.Config) {
			poolCfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
				if failPrimary.Load() {
					return true, &pgconn.PgError{Code: "08P01"}
				}

				return true, nil
			}
		})),
		ModuleFor("replica"),
		OptionsFor("replica", WithPoolConfig(func(poolCfg *pgxpool.Config) {
			poolCfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
				return true, &pgconn.PgError{Code: "53300"}
			}
		})),

		fx.Invoke(
			fx.Annotate(
				func(p, r *Ping) {
					primary, replica = p, r
				},
				fx.ParamTags("", `name:"replica"`),
			),
		),
	)
	err := app.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		if err := app.Stop(stopCtx); err != nil {
			t.Error(err)
		}
	}()

	if err := waitForAvailability(t, ctx, replica, true); SQLState(err) != "53300" {
		t.Fatalf("replica error: %v", err)
	}
	waitForAvailability(t, ctx, primary, false)
	failPrimary.Store(true)
	if err := waitForAvailability(t, ctx, primary, true); SQLState(err) != "08P01" {
		t.Fatalf("primary error: %v", err)
	}
}

func TestPingSQLStateStartupNotFiltered(t *testing.T) {
	cfg := makePingIntegrationConfig(t)
	cfg.IsStartupPingEnabled = true
	var connection *pgxpool.Pool

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		Module,
		Options(WithPoolConfig(func(poolCfg *pgxpool.Config) {
			poolCfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
				return true, &pgconn.PgError{Code: "53300"}
			}
		})),

		fx.Populate(
			&connection,
		),
	)
	err := app.Start(ctx)
	if err == nil {
		_ = app.Stop(ctx)
		t.Fatal("startup accepted a failed ping")
	}

	if SQLState(err) != "53300" {
		t.Fatalf("startup error: %v", err)
	}

	if _, ok := poolStates.Load(connection); ok {
		t.Fatal("pool metadata remained after failed start")
	}
}
