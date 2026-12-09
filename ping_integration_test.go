//go:build integration

package pgfx

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"go.uber.org/fx"
)

func makePingIntegrationConfig(t *testing.T) Config {
	cfg := makeIntegrationConfig(t, time.Second)
	cfg.Pool.MaxConns = 1
	return cfg
}

func TestPingPoolRecovery(t *testing.T) {
	cfg := makePingIntegrationConfig(t)
	var db *DB
	var h *Ping
	app := fx.New(fx.NopLogger, fx.Supply(cfg), MakeModule(), PingModuleFor("", WithPingInterval(20*time.Millisecond), WithPingTimeout(10*time.Millisecond)), fx.Populate(&db, &h))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := app.Start(ctx); err != nil {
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

func waitForAvailability(t *testing.T, ctx context.Context, h *Ping, failed bool) {
	t.Helper()
	watch, cancel := context.WithCancel(ctx)
	defer cancel()
	matched := false
	h.WatchAvailability(watch, func(since, at time.Time) {
		if isFailed := !since.IsZero(); isFailed == failed {
			matched = true
			cancel()
		}
	})
	if !matched {
		t.Fatal("missing pool observation")
	}
}

func TestPingPostgresRestart(t *testing.T) {
	ctl, data := os.Getenv("PGFX_HEALTH_PG_CTL"), os.Getenv("PGFX_HEALTH_PG_DATA")
	if ctl == "" || data == "" {
		t.Skip("requires disposable postgres cluster")
	}
	var h *Ping
	app := fx.New(fx.NopLogger, fx.Supply(makePingIntegrationConfig(t)), MakeModule(), PingModuleFor("", WithPingInterval(100*time.Millisecond), WithPingTimeout(50*time.Millisecond)), fx.Populate(&h))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := app.Stop(ctx); err != nil {
			t.Error(err)
		}
	}()
	waitForAvailability(t, ctx, h, false)
	controlPostgres(t, ctl, data, "stop")
	stopped := true
	defer func() {
		if stopped {
			controlPostgres(t, ctl, data, "start")
		}
	}()
	waitForAvailability(t, ctx, h, true)
	controlPostgres(t, ctl, data, "start")
	stopped = false
	waitForAvailability(t, ctx, h, false)
}

// controlPostgres runs pg_ctl stop (fast) or start on a disposable cluster and
// waits for it, bounded by ten seconds.
func controlPostgres(t *testing.T, ctl, data, action string) {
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
