package pgfx

import (
	"context"
	"crypto/tls"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func makeTestPoolConfig(t *testing.T, opts ...Option) *pgxpool.Config {
	t.Helper()

	cfg := Config{
		Host:     "database.internal",
		Database: "app",
		TLS:      TLSConfig{Mode: "disable"},
	}
	poolCfg, err := cfg.poolConfig(makeOptions(opts...))
	require.NoError(t, err)

	return poolCfg
}

// TestBuildTracerOptIn verifies tracing is off by default and each seam
// (WithTrace, WithQueryMetrics) turns a tracer on.
func TestBuildTracerOptIn(t *testing.T) {
	require.Nil(t, makeOptions().buildTracer())

	require.NotNil(t, makeOptions(WithTrace()).buildTracer())

	require.NotNil(t, makeOptions(WithQueryMetrics(func(QueryMetric) {})).buildTracer())

	assert.NotNil(t, makeOptions(WithTrace(), WithQueryMetrics(func(QueryMetric) {})).buildTracer())
}

func TestPoolConfigBeforeConnect(t *testing.T) {
	var isCalled bool

	poolCfg := makeTestPoolConfig(t, WithPoolConfig(func(poolCfg *pgxpool.Config) {
		poolCfg.BeforeConnect = func(_ context.Context, cfg *pgx.ConnConfig) error {
			isCalled = true
			require.NotNil(t, cfg)
			assert.Equal(t, "database.internal", cfg.Host)

			return nil
		}
	}))

	require.NotNil(t, poolCfg.BeforeConnect)

	require.NoError(t, poolCfg.BeforeConnect(t.Context(), poolCfg.ConnConfig))

	assert.True(t, isCalled)
}

func TestPoolConfigAfterConnect(t *testing.T) {
	var isCalled bool

	poolCfg := makeTestPoolConfig(t, WithPoolConfig(func(poolCfg *pgxpool.Config) {
		poolCfg.AfterConnect = func(context.Context, *pgx.Conn) error {
			isCalled = true

			return nil
		}
	}))

	require.NotNil(t, poolCfg.AfterConnect)

	require.NoError(t, poolCfg.AfterConnect(t.Context(), nil))

	assert.True(t, isCalled)
}

func TestWithRuntimeParam(t *testing.T) {
	poolCfg := makeTestPoolConfig(t, WithRuntimeParam("search_path", "orders,public"))
	require.Equal(t, "orders,public", poolCfg.ConnConfig.RuntimeParams["search_path"])

	emptyPoolCfg := &pgxpool.Config{ConnConfig: &pgx.ConnConfig{}}
	opts := makeOptions(WithRuntimeParam("application_name", "orders"))

	for _, apply := range opts.poolOptions {
		apply(emptyPoolCfg)
	}

	assert.Equal(t, "orders", emptyPoolCfg.ConnConfig.RuntimeParams["application_name"])
}

func TestDefaultQueryExecMode(t *testing.T) {
	cfg := makeValidConfig()
	cfg.DefaultQueryExecMode = "simple_protocol"
	poolCfg, _, err := preparePool(cfg, nil, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, pgx.QueryExecModeSimpleProtocol, poolCfg.ConnConfig.DefaultQueryExecMode)
}

func TestStatementCacheCapacity(t *testing.T) {
	cfg := makeValidConfig()
	n := 128
	cfg.StatementCacheCapacity = &n
	poolCfg, _, err := preparePool(cfg, nil, nil, nil)
	require.NoError(t, err)
	assert.EqualValues(t, 128, poolCfg.ConnConfig.StatementCacheCapacity)
}

func TestWithTracer(t *testing.T) {
	custom := &metricsTracer{fn: func(QueryMetric) {}}
	assert.Equal(t, custom, makeOptions(WithTracer(custom)).buildTracer())
}

func TestWithSQLInQueryMetrics(t *testing.T) {
	var got QueryMetric

	tracer := makeOptions(
		WithQueryMetrics(func(metric QueryMetric) {
			got = metric
		}),
		WithSQLInQueryMetrics(true),
	).buildTracer()

	ctx := tracer.TraceQueryStart(t.Context(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})

	assert.Equal(t, "SELECT 1", got.SQL)
}

func TestTLSOverrideReplacesMode(t *testing.T) {
	custom := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: "db.internal"}
	tests := []struct {
		name     string
		mode     string
		override *tls.Config
	}{
		{name: "default mode", override: custom},
		{name: "disable allow mode", mode: "allow"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Host:     "db.internal",
				Database: "app",
				TLS:      TLSConfig{Mode: tt.mode},
			}

			got, err := cfg.poolConfig(makeOptions(WithTLS(tt.override)))
			require.NoError(t, err)
			assert.Same(t, tt.override, got.ConnConfig.TLSConfig)
			assert.Empty(t, got.ConnConfig.Fallbacks)
		})
	}
}

func TestTLSOverrideSkipsFileConfiguration(t *testing.T) {
	absentPath := filepath.Join(t.TempDir(), "missing.pem")
	t.Setenv("PGSSLMODE", "invalid")
	t.Setenv("PGSSLROOTCERT", absentPath)
	t.Setenv("PGSSLCERT", absentPath)
	t.Setenv("PGSSLKEY", absentPath)

	cfg := Config{
		Host:     "db.internal",
		Database: "app",
		TLS: TLSConfig{
			Mode:     "invalid",
			RootCert: absentPath,
			Cert:     absentPath,
			Key:      absentPath,
		},
	}

	tests := []struct {
		name     string
		override *tls.Config
	}{
		{name: "custom", override: &tls.Config{MinVersion: tls.VersionTLS13, ServerName: "db.internal"}},
		{name: "disabled"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cfg.poolConfig(makeOptions(WithTLS(tt.override)))
			require.NoError(t, err)
			assert.Same(t, tt.override, got.ConnConfig.TLSConfig)
			assert.Empty(t, got.ConnConfig.Fallbacks)
		})
	}
}

func TestTLSOverrideLastOptionWins(t *testing.T) {
	cfg := makeValidConfig()
	custom := &tls.Config{ServerName: "db.internal", MinVersion: tls.VersionTLS12}

	tests := []struct {
		opts []Option
		want *tls.Config
	}{
		{opts: []Option{WithTLS(custom), WithTLS(nil)}, want: nil},
		{opts: []Option{WithTLS(nil), WithTLS(custom)}, want: custom},
	}

	for _, tt := range tests {
		got, err := cfg.poolConfig(makeOptions(tt.opts...))
		require.NoError(t, err)

		require.Same(t, tt.want, got.ConnConfig.TLSConfig)

		assert.Len(t, got.ConnConfig.Fallbacks, 0)
	}
}

func TestTLSWithoutOverrideStillValidatesFiles(t *testing.T) {
	cfg := makeValidConfig()
	cfg.TLS = TLSConfig{Mode: "verify-full", RootCert: filepath.Join(t.TempDir(), "missing.pem")}
	_, err := cfg.poolConfig(makeOptions())
	require.Error(t, err)
}

func TestPoolHooksNilOverrides(t *testing.T) {
	cfg := makeTestPoolConfig(
		t,
		WithPoolConfig(func(cfg *pgxpool.Config) {
			cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) { return true, nil }
			cfg.AfterRelease = func(*pgx.Conn) bool { return true }
			cfg.BeforeClose = func(*pgx.Conn) {}
			cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return true }
		}),
		WithPoolConfig(func(cfg *pgxpool.Config) {
			cfg.PrepareConn = nil
			cfg.AfterRelease = nil
			cfg.BeforeClose = nil
			cfg.ShouldPing = nil
		}),
	)
	require.Nil(t, cfg.PrepareConn)
	require.Nil(t, cfg.AfterRelease)
	require.Nil(t, cfg.BeforeClose)
	assert.Nil(t, cfg.ShouldPing)
}

func TestNativePoolConfig(t *testing.T) {
	cfg := makeValidConfig()
	var n int

	cfg.StatementCacheCapacity = &n
	cfg.DefaultQueryExecMode = "exec"
	cfg.Breaker = BreakerConfig{Failures: 1, OpenFor: time.Second}
	pool := makeTestPool(t, cfg, WithPoolConfig(func(p *pgxpool.Config) {
		p.MaxConns = 7
		p.ConnConfig.Tracer = nil
	}))
	got := pool.Config()
	require.EqualValues(t, 7, got.MaxConns)
	require.EqualValues(t, 0, got.ConnConfig.StatementCacheCapacity)
	assert.NotNil(t, got.ConnConfig.Tracer)
}

func TestEffectiveCacheSettings(t *testing.T) {
	cfg := makeValidConfig()
	zero, negative := 0, -1
	cfg.StatementCacheCapacity = &zero
	cfg.DescriptionCacheCapacity = &negative
	cfg.DefaultQueryExecMode = "cache_statement"
	pool, _, err := preparePool(cfg, nil, nil, nil)
	require.NoError(t, err)
	require.EqualValues(t, 0, pool.ConnConfig.StatementCacheCapacity)
	require.EqualValues(t, -1, pool.ConnConfig.DescriptionCacheCapacity)
	pool, _, err = preparePool(
		cfg,
		nil,
		nil,
		[]Option{WithPoolConfig(func(p *pgxpool.Config) {
			p.ConnConfig.DefaultQueryExecMode = 99
		})},
	)
	require.NoError(t, err)
	require.EqualValues(t, 99, pool.ConnConfig.DefaultQueryExecMode)
	cfg.DefaultQueryExecMode = "unknown"
	_, _, err = preparePool(cfg, nil, nil, nil)
	require.Error(t, err)
}
