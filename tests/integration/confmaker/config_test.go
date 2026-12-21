package confmaker_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/confmaker/v3"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/shard"
	"go.uber.org/fx"
)

func poolConfig(t *testing.T, cfg pgfx.Config) *pgxpool.Config {
	t.Helper()

	var db *pgxpool.Pool

	cfg.IsStartupPingEnabled = false
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		pgfx.Module,

		fx.Populate(
			&db,
		),
	)
	require.NoError(t, app.Err())
	require.NoError(t, app.Start(t.Context()))
	t.Cleanup(func() {
		require.NoError(t, app.Stop(context.Background()))
	})

	return db.Config()
}

func TestDriverDefaults(t *testing.T) {
	t.Setenv("PGHOST", "driver.test")
	t.Setenv("PGPORT", "6543")
	t.Setenv("PGDATABASE", "driver_db")
	cfg, err := confmaker.Load[pgfx.Config]("", confmaker.WithEnv(map[string]string{}))
	require.NoError(t, err)
	pool := poolConfig(t, cfg)
	require.Equal(t, "driver.test", pool.ConnConfig.Host)
	require.Equal(t, uint16(6543), pool.ConnConfig.Port)
	require.Equal(t, "driver_db", pool.ConnConfig.Database)
}

func TestConfigManifest(t *testing.T) {
	keys := map[string]string{
		"IsStartupPingEnabled":       "STARTUP_PING",
		"DescriptionCacheCapacity":   "DESCRIPTION_CACHE_CAPACITY",
		"StatementCacheCapacity":     "STATEMENT_CACHE_CAPACITY",
		"DefaultQueryExecMode":       "DEFAULT_QUERY_EXEC_MODE",
		"Host":                       "HOST",
		"Database":                   "DATABASE",
		"User":                       "USER",
		"Password":                   "PASSWORD",
		"AppName":                    "APP_NAME",
		"TLS.Mode":                   "TLS_MODE",
		"TLS.Cert":                   "TLS_CERT",
		"TLS.Key":                    "TLS_KEY",
		"TLS.RootCert":               "TLS_ROOT_CERT",
		"TLS.ServerName":             "TLS_SERVER_NAME",
		"Pool.MaxConns":              "POOL_MAX_CONNS",
		"Pool.MinConns":              "POOL_MIN_CONNS",
		"Pool.MinIdleConns":          "POOL_MIN_IDLE_CONNS",
		"Pool.MaxConnLifetime":       "POOL_MAX_CONN_LIFETIME",
		"Pool.MaxConnLifetimeJitter": "POOL_MAX_CONN_LIFETIME_JITTER",
		"Pool.MaxConnIdleTime":       "POOL_MAX_CONN_IDLE_TIME",
		"Pool.HealthPeriod":          "POOL_HEALTH_PERIOD",
		"Timeouts.Connect":           "TIMEOUTS_CONNECT",
		"Timeouts.Statement":         "TIMEOUTS_STATEMENT",
		"Timeouts.LockWait":          "TIMEOUTS_LOCK_WAIT",
		"Ping.Interval":              "PING_INTERVAL",
		"Ping.Timeout":               "PING_TIMEOUT",
		"Breaker.Failures":           "BREAKER_FAILURES",
		"Breaker.OpenFor":            "BREAKER_OPEN_FOR",
	}
	tests := []struct {
		label, name, prefix string
		opts                []confmaker.DescribeOption
	}{
		{label: "unnamed", prefix: "POSTGRES_"},
		{label: "named", name: "replica", prefix: "REPLICA_POSTGRES_"},
		{
			label:  "explicit base prefix",
			name:   "postgres",
			prefix: "POSTGRES_",
			opts:   []confmaker.DescribeOption{confmaker.WithPrefix("")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.label, func(t *testing.T) {
			m, err := confmaker.Manifest[pgfx.Config](tt.name, tt.opts...)
			require.NoError(t, err)

			require.Len(t, m.Configs, 1)
			require.Equal(t, tt.name, m.Configs[0].InstanceName)

			vars := m.Configs[0].Variables
			require.Len(t, vars, len(keys))

			for _, v := range vars {
				suffix, ok := keys[v.FieldPath]
				require.True(t, ok)
				assert.Equal(t, tt.prefix+suffix, v.Name)

				require.NotEmpty(t, v.Description)
				require.Equal(t, (v.FieldPath == "Password"), v.Secret)
				assert.False(t, v.NotEmpty)
			}
		})
	}
}

func TestConfigLoadEnv(t *testing.T) {
	cfg, err := confmaker.Load[pgfx.Config]("", confmaker.WithEnv(map[string]string{
		"POSTGRES_HOST":             "db:6543",
		"POSTGRES_DATABASE":         "app",
		"POSTGRES_USER":             "reader",
		"POSTGRES_APP_NAME":         "orders",
		"POSTGRES_PASSWORD":         "test-password",
		"POSTGRES_TLS_MODE":         "require",
		"POSTGRES_POOL_MAX_CONNS":   "12",
		"POSTGRES_TIMEOUTS_CONNECT": "1500ms",
		"POSTGRES_BREAKER_FAILURES": "2",
		"POSTGRES_BREAKER_OPEN_FOR": "5s",
	}))
	require.NoError(t, err)
	assert.Equal(t, "db:6543", cfg.Host)
	assert.Equal(t, "app", cfg.Database)
	assert.Equal(t, "reader", cfg.User)
	assert.Equal(t, "orders", cfg.AppName)
	assert.True(t, cfg.Password.Reveal() == "test-password")
	assert.Equal(t, "require", cfg.TLS.Mode)
	assert.Equal(t, int32(12), cfg.Pool.MaxConns)
	assert.Equal(t, 1500*time.Millisecond, cfg.Timeouts.Connect)
	assert.Equal(t, pgfx.BreakerConfig{Failures: 2, OpenFor: 5 * time.Second}, cfg.Breaker)
}

func TestConfigNamedEnv(t *testing.T) {
	env := confmaker.WithEnv(map[string]string{
		"POSTGRES_HOST":             "base",
		"REPLICA_POSTGRES_HOST":     "replica",
		"POSTGRES_DATABASE":         "app",
		"REPLICA_POSTGRES_DATABASE": "app",
	})
	tests := []struct {
		name string
		opts []confmaker.LoadOption
		host string
	}{
		{name: "named", opts: []confmaker.LoadOption{env}, host: "replica"},
		{name: "prefix disabled", opts: []confmaker.LoadOption{env, confmaker.WithPrefix("")}, host: "base"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := confmaker.Load[pgfx.Config]("replica", tt.opts...)
			require.NoError(t, err)
			assert.Equal(t, tt.host, cfg.Host)
		})
	}
}

func TestConfigInvalidEnv(t *testing.T) {
	tests := []struct {
		key, value string
	}{
		{key: "POSTGRES_POOL_MAX_CONNS", value: "many"},
		{key: "POSTGRES_TIMEOUTS_CONNECT", value: "soon"},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			_, err := confmaker.Load[pgfx.Config]("", confmaker.WithEnv(map[string]string{tt.key: tt.value}))
			require.Error(t, err)
		})
	}
}

func TestExecutionSettingsFromEnv(t *testing.T) {
	cfg, err := confmaker.Load[pgfx.Config]("", confmaker.WithEnv(map[string]string{
		"POSTGRES_HOST":                       "localhost",
		"POSTGRES_DATABASE":                   "test",
		"POSTGRES_STARTUP_PING":               "true",
		"POSTGRES_DESCRIPTION_CACHE_CAPACITY": "17",
		"POSTGRES_STATEMENT_CACHE_CAPACITY":   "0",
		"POSTGRES_DEFAULT_QUERY_EXEC_MODE":    "exec",
	}))
	require.NoError(t, err)
	require.True(t, cfg.IsStartupPingEnabled)
	require.NotNil(t, cfg.StatementCacheCapacity)
	require.Zero(t, *cfg.StatementCacheCapacity)
	require.NotNil(t, cfg.DescriptionCacheCapacity)
	require.Equal(t, 17, *cfg.DescriptionCacheCapacity)
	pool := poolConfig(t, cfg)
	require.Equal(t, 17, pool.ConnConfig.DescriptionCacheCapacity)
	require.Equal(t, "exec", cfg.DefaultQueryExecMode)
}

func TestLayoutConfigManifest(t *testing.T) {
	fields := map[string]struct{ key, format string }{
		"Version": {key: "SHARDS_VERSION", format: "text"},
		"Buckets": {key: "SHARDS_BUCKETS", format: "text"},
		"Nodes":   {key: "SHARDS_NODES", format: "json"},
		"Ranges":  {key: "SHARDS_RANGES", format: "json"},
	}

	tests := []struct{ name, prefix string }{{}, {name: "example", prefix: "EXAMPLE_"}}

	for _, tt := range tests {
		m, err := confmaker.Manifest[shard.LayoutConfig](tt.name)
		require.NoError(t, err)

		require.Len(t, m.Configs, 1)
		require.Equal(t, tt.name, m.Configs[0].InstanceName)
		require.Len(t, m.Configs[0].Variables, len(fields))

		for _, v := range m.Configs[0].Variables {
			want, ok := fields[v.FieldPath]
			require.True(t, ok)
			require.Equal(t, tt.prefix+want.key, v.Name)
			require.Equal(t, want.format, v.Format)
			assert.NotEmpty(t, v.Description)
		}
	}
}

func TestLayoutConfigLoadJSONFromEnv(t *testing.T) {
	t.Setenv("SHARDS_VERSION", "7")
	t.Setenv("SHARDS_BUCKETS", "4")
	t.Setenv("SHARDS_NODES", `["a:a-primary|a-replica","b:b-primary"]`)
	t.Setenv("SHARDS_RANGES", `["a:0-1","a>b:2","b:3"]`)
	cfg, err := confmaker.Load[shard.LayoutConfig]("")
	require.NoError(t, err)
	source, err := shard.ParseBucketSet("0-1")
	require.NoError(t, err)
	moving, err := shard.ParseBucketSet("2")
	require.NoError(t, err)
	target, err := shard.ParseBucketSet("3")
	require.NoError(t, err)

	want := shard.LayoutConfig{
		Version: 7,
		Buckets: 4,
		Nodes: []shard.NodeSpec{
			{Shard: "a", Primary: "a-primary", Replicas: []string{"a-replica"}},
			{Shard: "b", Primary: "b-primary", Replicas: []string{}},
		},
		Ranges: []shard.RangeSpec{
			{Shard: "a", Buckets: source},
			{Shard: "a", Target: "b", Buckets: moving},
			{Shard: "b", Buckets: target},
		},
	}
	assert.Equal(t, want, cfg)
}
