//go:build integration

package pgfx

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/fx"
)

func TestFxAfterConnectTypes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cfg := makeIntegrationConfig(t, time.Second)
	cfg.Pool.MaxConns = 2
	admin, err := openTestPool(t, ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	defer admin.Close()

	if _, err := admin.Exec(ctx, "CREATE TYPE public.pgfx_fx_status AS ENUM ('new', 'paid')"); err != nil {
		t.Fatal(err)
	}

	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()

		if _, err := admin.Exec(cleanupCtx, "DROP TYPE public.pgfx_fx_status"); err != nil {
			t.Error(err)
		}
	}()

	register := func(label string) Option {
		return WithPoolConfig(func(poolCfg *pgxpool.Config) {
			poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
				for _, name := range []string{"public.pgfx_fx_status", "public._pgfx_fx_status"} {
					typ, err := conn.LoadType(ctx, name)
					if err != nil {
						return err
					}

					conn.TypeMap().RegisterType(typ)
				}

				if _, err := conn.Exec(ctx, "SELECT set_config('application_name', $1, FALSE)", label); err != nil {
					return err
				}

				return nil
			}
		})
	}
	var primary, replica *pgxpool.Pool

	opts := []Option{register("primary")}
	primaryOptions := Options(opts...)
	opts[0] = WithPoolConfig(func(poolCfg *pgxpool.Config) {
		poolCfg.AfterConnect = func(context.Context, *pgx.Conn) error {
			return errors.New("caller mutated options")
		}
	})
	options := fx.Options(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),
		fx.Supply(
			fx.Annotate(
				cfg,
				fx.ResultTags(`name:"replica"`),
			),
		),
		Module,
		primaryOptions,

		ModuleFor("replica"),
		OptionsFor("replica", register("replica")),

		fx.Invoke(
			fx.Annotate(
				func(p, r *pgxpool.Pool) {
					primary, replica = p, r
				},
				fx.ParamTags(``, `name:"replica"`),
			),
		),
	)
	app := fx.New(
		options,
	)
	err = app.Start(ctx)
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

	tests := []struct {
		name                string
		connection          *pgxpool.Pool
		wantApplicationName string
	}{
		{name: "primary", connection: primary, wantApplicationName: "primary"},
		{name: "replica", connection: replica, wantApplicationName: "replica"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := tt.connection

			for generation := range 2 {
				t.Run(fmt.Sprintf("generation_%d", generation), func(t *testing.T) {
					for range 2 {
						conn, err := db.Acquire(ctx)
						if err != nil {
							t.Fatal(err)
						}

						defer conn.Release()

						if _, ok := conn.Conn().TypeMap().TypeForName("public.pgfx_fx_status"); !ok {
							t.Fatal("enum not registered")
						}

						var got []string

						err = conn.QueryRow(
							ctx,
							"SELECT $1::public.pgfx_fx_status[]",
							[]string{"new", "paid"},
						).Scan(&got)
						if err != nil || !slices.Equal(got, []string{"new", "paid"}) {
							t.Fatalf("enum array: %v, %v", got, err)
						}

						var name string

						if err := conn.QueryRow(ctx, "SHOW application_name").Scan(&name); err != nil {
							t.Fatal(err)
						}

						if name != tt.wantApplicationName {
							t.Fatalf("hook leaked across pools: %q", name)
						}
					}
				})
				db.Reset()
			}
		})
	}
}

func TestFxAfterConnectFailure(t *testing.T) {
	cfg := makeIntegrationConfig(t, time.Second)
	cfg.IsStartupPingEnabled = true
	cfg.Pool.MaxConns = 1

	for _, name := range []string{"", "replica"} {
		t.Run(name, func(t *testing.T) {
			errExpected := errors.New("type registration failed")
			var connection *pgxpool.Pool

			hook := WithPoolConfig(func(poolCfg *pgxpool.Config) {
				poolCfg.AfterConnect = func(context.Context, *pgx.Conn) error { return errExpected }
			})
			supply := fx.Supply(
				cfg,
			)
			invoke := fx.Populate(
				&connection,
			)
			if len(name) != 0 {
				supply = fx.Supply(
					fx.Annotate(
						cfg,
						fx.ResultTags(`name:"replica"`),
					),
				)
				invoke = fx.Invoke(
					fx.Annotate(
						func(c *pgxpool.Pool) {
							connection = c
						},
						fx.ParamTags(`name:"replica"`),
					),
				)
			}

			options := fx.Options(
				fx.NopLogger,

				supply,
				ModuleFor(name),
				OptionsFor(name, hook),
				invoke,
			)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			testApp := fx.New(
				options,
			)
			if err := testApp.Start(ctx); !errors.Is(err, errExpected) {
				t.Fatalf("Start: %v, want hook error", err)
			}

			if connection == nil || connection.Ping(t.Context()) == nil {
				t.Fatal("expected closed pool after failed startup")
			}

		})
	}
}

func TestFxAfterConnectCancellation(t *testing.T) {
	entered := make(chan struct{}, 1)
	finished := make(chan struct{}, 1)
	var connection *pgxpool.Pool

	cfg := makeIntegrationConfig(t, 100*time.Millisecond)
	cfg.IsStartupPingEnabled = true
	cfg.Pool.MaxConns = 1
	options := fx.Options(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		Module,
		Options(WithPoolConfig(func(poolCfg *pgxpool.Config) {
			poolCfg.AfterConnect = func(ctx context.Context, _ *pgx.Conn) error {
				entered <- struct{}{}
				<-ctx.Done()
				finished <- struct{}{}

				return ctx.Err()
			}
		})),

		fx.Populate(
			&connection,
		),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	testApp := fx.New(
		options,
	)
	if err := testApp.Start(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start: %v, want deadline", err)
	}

	select {
	case <-entered:
	default:
		t.Fatal("hook did not run")
	}

	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("hook did not stop after startup cancellation")
	}

	if connection == nil || connection.Ping(t.Context()) == nil {
		t.Fatal("expected closed pool after failed startup")
	}

}

func TestFxOptionsOverrideInjectedDefaults(t *testing.T) {
	var (
		injected, explicit atomic.Int64
		connection         *pgxpool.Pool
	)

	options := fx.Options(
		fx.NopLogger,

		fx.Supply(
			makeIntegrationConfig(t, time.Second),
		),
		fx.Supply(
			QueryMetricFunc(func(QueryMetric) {
				injected.Add(1)
			}),
		),

		Module,
		Options(
			WithQueryMetrics(func(QueryMetric) {
				explicit.Add(1)
			}),
			WithPoolConfig(func(poolCfg *pgxpool.Config) {
				poolCfg.AfterConnect = func(context.Context, *pgx.Conn) error {
					return errors.New("replaced hook must not run")
				}
			}),
			WithPoolConfig(func(poolCfg *pgxpool.Config) {
				poolCfg.AfterConnect = nil
			}),
			nil,
		),

		fx.Populate(
			&connection,
		),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	app := fx.New(
		options,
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

	db := connection

	if _, err := db.Exec(ctx, "SELECT 1"); err != nil {
		t.Fatal(err)
	}

	if injected.Load() != 0 || explicit.Load() == 0 {
		t.Fatalf("metrics precedence: injected=%d explicit=%d", injected.Load(), explicit.Load())
	}
}
