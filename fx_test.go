package pgfx

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

func makeValidConfig() Config {
	return Config{Host: "127.0.0.1:5432", Database: "app", TLS: TLSConfig{Mode: "disable"}}
}

func makeTestPool(t *testing.T, cfg Config, opts ...Option) *pgxpool.Pool {
	t.Helper()
	pool, err := openTestPool(t, t.Context(), cfg, opts...)
	require.NoError(t, err)

	return pool
}

// TestMultiplePoolsAreDistinct checks that named and default connections have
// independent identities before their pools start.
func TestMultiplePoolsAreDistinct(t *testing.T) {
	var primary, replica, analytics *pgxpool.Pool

	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			Config{Host: "primary:5432", Database: "app", TLS: TLSConfig{Mode: "disable"}},
		),
		fx.Supply(
			fx.Annotate(
				Config{Host: "replica:5432", Database: "app", TLS: TLSConfig{Mode: "disable"}},
				fx.ResultTags(`name:"replica"`),
			),
		),
		fx.Supply(
			fx.Annotate(
				makeValidConfig(),
				fx.ResultTags(`name:"analytics"`),
			),
		),

		Module,
		ModuleFor("replica"),
		ModuleFor("analytics"),

		fx.Invoke(
			fx.Annotate(
				func(p, r, a *pgxpool.Pool) {
					primary, replica, analytics = p, r, a
				},
				fx.ParamTags(``, `name:"replica"`, `name:"analytics"`),
			),
		),
	)
	require.NoError(t, app.Start(t.Context()))

	defer app.Stop(t.Context())
	require.NotNil(t, primary)
	require.NotNil(t, replica)
	require.NotNil(t, analytics)

	require.NotSame(t, primary, replica)
	require.NotSame(t, primary, analytics)
	assert.NotSame(t, replica, analytics)
}

// TestModuleBuildsWithoutPassword verifies that optional credentials do not
// prevent constructing the application before startup.
func TestModuleBuildsWithoutPassword(t *testing.T) {
	var pool *pgxpool.Pool

	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			Config{Host: "h", Database: "app", TLS: TLSConfig{Mode: "disable"}},
		),

		Module,

		fx.Invoke(
			func(p *pgxpool.Pool) {
				pool = p
			},
		),
	)
	require.NoError(t, app.Start(t.Context()))

	defer app.Stop(t.Context())
	assert.NotNil(t, pool)
}

// TestModuleRequiresConfig verifies the graph fails when no Config is provided.
func TestModuleRequiresConfig(t *testing.T) {
	testApp := fx.New(
		fx.NopLogger,

		Module,

		fx.Invoke(
			func(*pgxpool.Pool) {},
		),
	)
	assert.Error(t, testApp.Start(t.Context()))
}

func TestStartupPingSetting(t *testing.T) {
	unreachable := Config{Host: "127.0.0.1:1", Database: "x", TLS: TLSConfig{Mode: "disable"}}

	tests := []struct {
		name string

		isFailure bool
	}{
		{name: "lazy"},
		{name: "startup ping", isFailure: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			var pool *pgxpool.Pool

			cfg := unreachable
			cfg.IsStartupPingEnabled = tt.isFailure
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
			err := app.Start(t.Context())
			if err == nil {
				defer app.Stop(t.Context())
			}

			assert.Equal(t, tt.isFailure, (err != nil))
		})
	}
}

func openTestPool(
	t testing.TB,
	ctx context.Context,
	cfg Config,
	opts ...Option,
) (*pgxpool.Pool, error) {
	t.Helper()
	var pool *pgxpool.Pool

	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		Module,
		Options(opts...),

		fx.Populate(
			&pool,
		),
	)
	err := app.Start(ctx)
	if err != nil {
		return nil, err
	}

	t.Cleanup(func() {
		assert.NoError(t, app.Stop(context.Background()))
	})

	return pool, nil
}

func TestPoolActivatedWithoutConsumer(t *testing.T) {
	cfg := makeValidConfig()
	cfg.IsStartupPingEnabled = true
	errFailure := errors.New("startup failure")
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		Module,
		Options(WithPoolConfig(func(poolCfg *pgxpool.Config) {
			poolCfg.BeforeConnect = func(context.Context, *pgx.ConnConfig) error { return errFailure }
		})),
	)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	require.ErrorIs(t, app.Start(ctx), errFailure)
}

func TestNativeFxIsolation(t *testing.T) {
	opts := fx.Options(
		fx.NopLogger,

		fx.Supply(
			makeValidConfig(),
		),

		Module,
	)
	var a, b *pgxpool.Pool

	first := fx.New(
		opts,
		fx.Populate(
			&a,
		),
	)
	second := fx.New(
		opts,
		fx.Populate(
			&b,
		),
	)
	for _, app := range []*fx.App{first, second} {
		require.NoError(t, app.Start(t.Context()))
		t.Cleanup(func() {
			assert.NoError(t, app.Stop(context.Background()))
		})
	}

	require.NotNil(t, a)
	require.NotNil(t, b)
	assert.NotSame(t, a, b)
}

func TestPoolOptionsByName(t *testing.T) {
	type label string
	type pools struct {
		fx.In

		Primary *pgxpool.Pool
		Replica *pgxpool.Pool `name:"replica"`
		Other   *pgxpool.Pool `name:"other"`
	}

	const key = "pgfx.test_label"

	var got pools

	opts := make([]Option, 2)
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			makeValidConfig(),
			label("read"),
			fx.Annotate(
				makeValidConfig(),
				fx.ResultTags(`name:"replica"`),
			),
			fx.Annotate(
				makeValidConfig(),
				fx.ResultTags(`name:"other"`),
			),
		),

		Module,
		Options(WithRuntimeParam(key, "first"), nil, WithRuntimeParam(key, "write")),
		ModuleFor("replica"),
		ModuleFor("other"),

		fx.Provide(
			fx.Annotate(
				func(value label) []Option {
					opts[0] = WithRuntimeParam(key, string(value))

					return opts[:1]
				},
				fx.ResultTags(`name:"replica"`),
			),
		),

		fx.Invoke(
			func(in pools) { got = in },
		),
	)
	require.NoError(t, app.Start(t.Context()))
	defer func() { assert.NoError(t, app.Stop(t.Context())) }()

	assert.Equal(t, "write", got.Primary.Config().ConnConfig.RuntimeParams[key])
	assert.Equal(t, "read", got.Replica.Config().ConnConfig.RuntimeParams[key])
	assert.NotContains(t, got.Other.Config().ConnConfig.RuntimeParams, key)
	assert.Nil(t, opts[1])
}

func TestDuplicatePoolOptions(t *testing.T) {
	tests := []struct {
		name string
		pool string
	}{
		{name: "default", pool: Default},
		{name: "named", pool: "replica"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := fx.New(
				fx.NopLogger,

				OptionsFor(tt.pool),
				OptionsFor(tt.pool, WithName("duplicate")),
			)

			require.ErrorContains(t, app.Err(), "already provided")
		})
	}
}

func TestPoolOptionsSnapshot(t *testing.T) {
	const key = "pgfx.test_label"

	opts := []Option{WithName("ignored"), WithRuntimeParam(key, "original")}
	shared := fx.Options(
		ModuleFor("replica"),
		OptionsFor("replica", opts...),
	)
	opts[1] = WithRuntimeParam(key, "changed")

	for _, name := range []string{"first", "second"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var pool *pgxpool.Pool

			app := fx.New(
				fx.NopLogger,

				fx.Supply(
					fx.Annotate(
						makeValidConfig(),
						fx.ResultTags(`name:"replica"`),
					),
				),

				shared,

				fx.Invoke(
					fx.Annotate(
						func(db *pgxpool.Pool) { pool = db },
						fx.ParamTags(`name:"replica"`),
					),
				),
			)
			require.NoError(t, app.Start(t.Context()))
			defer func() { assert.NoError(t, app.Stop(t.Context())) }()

			assert.Equal(t, "replica", Name(pool))
			assert.Equal(t, "original", pool.Config().ConnConfig.RuntimeParams[key])
		})
	}
}

func TestPoolConsumerOrder(t *testing.T) {
	var (
		pool      *pgxpool.Pool
		isStopped bool
	)

	consumer := fx.Module(
		"consumer",

		fx.Invoke(
			func(lc fx.Lifecycle, p *pgxpool.Pool, h *Ping) {
				pool = p
				lc.Append(fx.StopHook(func() {
					isStopped = true
					if _, ok := poolStates.Load(pool); !ok {
						assert.Fail(t, "pool closed before consumer")
					}

					assert.Same(t, pool, h.pool)
				}))
			},
		),
	)
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			makeValidConfig(),
		),

		Module,

		consumer,
	)
	require.NoError(t, app.Start(t.Context()))
	require.NoError(t, app.Stop(t.Context()))
	_, ok := poolStates.Load(pool)
	assert.False(t, ok)
	assert.True(t, isStopped)
}

func BenchmarkPoolMetadata(b *testing.B) {
	p := new(pgxpool.Pool)
	poolStates.Store(p, &connState{name: "test"})
	defer poolStates.Delete(p)
	b.ReportAllocs()
	for b.Loop() {
		if Name(p) != "test" || BreakerFor(p) != nil {
			b.Fatal("unexpected state")
		}
	}
}
