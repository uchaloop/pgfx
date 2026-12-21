package confx_test

import (
	"context"
	"crypto/rand"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/uchaloop/confx"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/secret/v2"
	"go.uber.org/fx"
)

var _ confx.AvailabilitySource = (*pgfx.Ping)(nil)

func makeConfig() pgfx.Config {
	return pgfx.Config{
		Host: "127.0.0.1:5432",
		TLS:  pgfx.TLSConfig{Mode: "disable"},
		Ping: pgfx.PingConfig{Interval: 5 * time.Millisecond, Timeout: 2 * time.Second},
	}
}

func start(t *testing.T, app *fx.App) <-chan fx.ShutdownSignal {
	t.Helper()
	require.NoError(t, app.Err())
	signals := app.Wait()
	require.NoError(t, app.Start(t.Context()))

	return signals
}

func TestShutdownPools(t *testing.T) {
	for _, name := range []string{pgfx.Default, "replica"} {
		t.Run(name, func(t *testing.T) {
			cause := errors.New("connection unavailable")
			app := fx.New(
				fx.NopLogger,

				fx.Supply(
					fx.Annotate(
						makeConfig(),
						fx.ResultTags(`name:"`+name+`"`),
					),
				),

				pgfx.ModuleFor(name),
				pgfx.OptionsFor(
					name,
					pgfx.WithPoolConfig(func(cfg *pgxpool.Config) {
						cfg.BeforeConnect = func(context.Context, *pgx.ConnConfig) error {
							return cause
						}
					}),
				),

				confx.ShutdownModule,
				confx.ShutdownOnUnavailable[*pgfx.Ping](name, time.Millisecond),
			)

			signals := start(t, app)
			select {
			case signal := <-signals:
				if signal.ExitCode != 1 {
					t.Errorf("unexpected exit code %d", signal.ExitCode)
				}
			case <-time.After(5 * time.Second):
				t.Error("missing shutdown signal")
			}

			err := app.Stop(t.Context())
			require.ErrorIs(t, err, cause)
			if name != pgfx.Default {
				require.ErrorContains(t, err, name)
			}
		})
	}
}

func TestDormantRule(t *testing.T) {
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			makeConfig(),
		),

		pgfx.Module,
		confx.ShutdownOnUnavailable[*pgfx.Ping](pgfx.Default, time.Millisecond),

		fx.Decorate(
			func(*pgfx.Ping) (*pgfx.Ping, error) {
				return nil, errors.New("unexpected subscription")
			},
		),
	)
	start(t, app)
	require.NoError(t, app.Stop(t.Context()))
}

func blockConnect(entered chan<- struct{}, release <-chan struct{}) pgfx.Option {
	var once sync.Once

	return pgfx.WithPoolConfig(func(cfg *pgxpool.Config) {
		cfg.BeforeConnect = func(ctx context.Context, _ *pgx.ConnConfig) error {
			once.Do(func() { close(entered) })
			select {
			case <-release:
				return errors.New("released")
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	})
}

func TestConcurrentShutdown(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	cause := errors.New("primary unavailable")
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			makeConfig(),
			fx.Annotate(
				makeConfig(),
				fx.ResultTags(`name:"replica"`),
			),
		),

		pgfx.Module,
		pgfx.ModuleFor("replica"),
		pgfx.Options(
			pgfx.WithPoolConfig(func(cfg *pgxpool.Config) {
				cfg.BeforeConnect = func(ctx context.Context, _ *pgx.ConnConfig) error {
					select {
					case <-entered:
						return cause
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}),
		),
		pgfx.OptionsFor(
			"replica",
			blockConnect(entered, release),
		),

		confx.ShutdownModule,
		confx.ShutdownOnUnavailable[*pgfx.Ping](pgfx.Default, 50*time.Millisecond),
		confx.ShutdownOnUnavailable[*pgfx.Ping]("replica", time.Second),
	)
	signals := start(t, app)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Error("replica check did not start")
	}
	select {
	case signal := <-signals:
		if signal.ExitCode != 1 {
			t.Errorf("unexpected exit code %d", signal.ExitCode)
		}
	case <-time.After(5 * time.Second):
		t.Error("blocked replica delayed shutdown")
	}
	close(release)
	require.ErrorIs(t, app.Stop(t.Context()), cause)
}

func TestStopDuringPing(t *testing.T) {
	var pool *pgxpool.Pool

	entered := make(chan struct{})
	release := make(chan struct{})
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			makeConfig(),
		),

		pgfx.Module,
		pgfx.Options(
			pgfx.WithName("primary"),
			blockConnect(entered, release),
		),

		confx.ShutdownModule,
		confx.ShutdownOnUnavailable[*pgfx.Ping](pgfx.Default, time.Minute),

		fx.Module(
			"consumer",

			fx.Invoke(
				func(lc fx.Lifecycle, db *pgxpool.Pool) {
					pool = db
					lc.Append(fx.StopHook(func() error {
						close(release)
						if pgfx.Name(db) != "primary" {
							return errors.New("pool closed before consumer")
						}

						return nil
					}))
				},
			),
		),
	)
	start(t, app)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Error("check did not start")
	}
	require.NoError(t, app.Stop(t.Context()))
	require.Empty(t, pgfx.Name(pool))
}

func TestRecovery(t *testing.T) {
	password := rand.Text()
	container, err := tc.Run(
		t.Context(),
		"postgres:17-alpine",
		tc.WithEnv(map[string]string{"POSTGRES_PASSWORD": password}),
		tc.WithExposedPorts("5432/tcp"),
		tc.WithWaitStrategy(wait.ForExec([]string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"})),
	)
	if container != nil {
		t.Cleanup(func() {
			require.NoError(t, tc.TerminateContainer(container))
		})
	}
	require.NoError(t, err)
	cfg := makeConfig()
	cfg.Host, err = container.PortEndpoint(t.Context(), "5432/tcp", "")
	require.NoError(t, err)
	cfg.User = "postgres"
	cfg.Database = "postgres"
	cfg.Password = secret.New(password)

	var attempts atomic.Int32

	cause := errors.New("outage after recovery")
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		pgfx.Module,
		pgfx.Options(
			pgfx.WithPoolConfig(func(pool *pgxpool.Config) {
				pool.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
					switch attempts.Add(1) {
					case 1, 3:
						return true, errors.New("transient failure")
					case 2:
						return true, nil
					default:
						return true, cause
					}
				}
			}),
		),

		confx.ShutdownModule,
		confx.ShutdownOnUnavailable[*pgfx.Ping](pgfx.Default, time.Millisecond),
	)
	signals := start(t, app)
	select {
	case <-signals:
	case <-time.After(5 * time.Second):
		t.Error("missing shutdown after renewed outage")
	}
	require.ErrorIs(t, app.Stop(t.Context()), cause)
	require.Equal(t, int32(4), attempts.Load())
}
