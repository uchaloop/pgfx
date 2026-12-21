package pgfx

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

func TestPoolProviderRejectsInvalidConfig(t *testing.T) {
	_, err := openTestPool(t, t.Context(), Config{Host: "db:invalid-port", Database: "app"})
	require.Error(t, err)
}

func TestPoolProviderLazy(t *testing.T) {
	db, err := openTestPool(t, t.Context(), Config{Host: "127.0.0.1:1", Database: "x", TLS: TLSConfig{Mode: "disable"}})
	require.NoError(t, err)

	assert.NotNil(t, db)
}

func TestPoolProviderStartupPing(t *testing.T) {
	db, err := openTestPool(t, t.Context(), Config{
		IsStartupPingEnabled: true,
		Host:                 "127.0.0.1:1",
		Database:             "x",
		TLS:                  TLSConfig{Mode: "disable"},
	})
	require.Error(t, err)
	assert.Nil(t, db)
}

func TestWithName(t *testing.T) {
	cfg := Config{Host: "127.0.0.1:1", Database: "x", TLS: TLSConfig{Mode: "disable"}}

	named := makeTestPool(t, cfg, WithName("node3"))
	unnamed := makeTestPool(t, cfg)
	require.Equal(t, "node3", Name(named))
	require.Empty(t, Name(unnamed))
	assert.Empty(t, Name(nil))
}

func TestQueryMetricConnection(t *testing.T) {
	var got QueryMetric

	tracer := makeOptions(WithName("node3"), WithQueryMetrics(func(metric QueryMetric) {
		got = metric
	})).buildTracer()
	ctx := tracer.TraceQueryStart(t.Context(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})

	assert.Equal(t, "node3", got.Connection)
}

func TestModuleForNameAndGroup(t *testing.T) {
	cfg := Config{Host: "127.0.0.1:1", Database: "x", TLS: TLSConfig{Mode: "disable"}}

	var names []string

	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			fx.Annotate(
				cfg,
				fx.ResultTags(`name:"a"`),
			),
			fx.Annotate(
				cfg,
				fx.ResultTags(`name:"b"`),
			),
		),

		ModuleFor("a"),
		OptionsFor("a", WithName("ignored")),
		ModuleFor("b"),

		fx.Invoke(
			fx.Annotate(
				func(dbs []*pgxpool.Pool) {
					for _, db := range dbs {
						names = append(names, Name(db))
					}
				},
				fx.ParamTags(`group:"pgfx"`),
			),
		),
	)
	require.NoError(t, app.Start(t.Context()))

	defer app.Stop(t.Context())
	slices.Sort(names)

	assert.Equal(t, []string{"a", "b"}, names)
}

func TestPoolMetadataSurvivesReset(t *testing.T) {
	cfg := makeValidConfig()
	cfg.Breaker = BreakerConfig{Failures: 1, OpenFor: time.Minute}
	pool := makeTestPool(t, cfg, WithName("primary"))
	breaker := BreakerFor(pool)
	require.NotNil(t, breaker)
	pool.Reset()
	require.Equal(t, "primary", Name(pool))
	assert.Same(t, breaker, BreakerFor(pool))
}

func TestConnectHookErrorContract(t *testing.T) {
	errOriginal := errors.New("hook failed")
	errWrapped := wrapConnectHookError(errOriginal)
	require.ErrorIs(t, errWrapped, errOriginal)
	require.Equal(t, errOriginal.Error(), errWrapped.Error())
	require.Nil(t, wrapConnectHookError(nil))
	preferred := &pgconn.NotPreferredError{}
	assert.Equal(t, preferred, wrapConnectHookError(preferred))
}
