package pgfx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/secret/v2"
)

func TestConfigEveryFieldSupportsEnvironmentInput(t *testing.T) {
	secretType := reflect.TypeOf(secret.Secret{})

	var walk func(reflect.Type, string)

	walk = func(typ reflect.Type, path string) {
		for i := range typ.NumField() {
			field := typ.Field(i)
			fieldPath := field.Name
			if len(path) != 0 {
				fieldPath = path + "." + field.Name
			}

			if field.Type.Kind() == reflect.Struct && field.Type != secretType {
				assert.True(t, strings.HasPrefix(field.Tag.Get("env"), "prefix="))

				walk(field.Type, fieldPath)
				continue
			}

			assert.NotEmpty(t, field.Tag.Get("env"))
		}
	}

	walk(reflect.TypeOf(Config{}), "")
}

func TestResolveEndpoint(t *testing.T) {
	t.Setenv("PGPORT", "6542")
	const dp uint16 = 6542

	tests := []struct {
		name            string
		endpoint        string
		wantHost        string
		wantPort        uint16
		isErrorExpected bool
	}{
		{
			name:     "host only",
			endpoint: "db",
			wantHost: "db",
			wantPort: dp,
		},
		{
			name:     "host:port",
			endpoint: "db:6543",
			wantHost: "db",
			wantPort: 6543,
		},
		{
			name:     "ipv4 with port",
			endpoint: "192.168.1.1:6000",
			wantHost: "192.168.1.1",
			wantPort: 6000,
		},
		{
			name:     "bare ipv6",
			endpoint: "::1",
			wantHost: "::1",
			wantPort: dp,
		},
		{
			name:     "bracketed ipv6 with port",
			endpoint: "[::1]:6543",
			wantHost: "::1",
			wantPort: 6543,
		},
		{name: "unclosed bracket", endpoint: "[::1", isErrorExpected: true},
		{name: "port overflow", endpoint: "db:65536", isErrorExpected: true},
		{name: "bad port errors", endpoint: "db:x", isErrorExpected: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Host: tt.endpoint, Database: "app", TLS: TLSConfig{Mode: "disable"}}
			pool, err := cfg.poolConfig(makeOptions())
			if tt.isErrorExpected {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.wantHost, pool.ConnConfig.Host)
			assert.Equal(t, tt.wantPort, pool.ConnConfig.Port)

		})
	}
}

func TestPoolConfigSetsConnectionAndKeepsPasswordOutOfDSN(t *testing.T) {
	cfg := Config{
		Host:     "db:6543",
		Database: "app",
		User:     "orders",
		Password: secret.New("s3cr3t"),
		AppName:  "orders-service",
		TLS:      TLSConfig{Mode: "disable"},
		Pool:     PoolConfig{MaxConns: 20},
	}

	poolCfg, err := cfg.poolConfig(makeOptions())
	require.NoError(t, err)

	require.Equal(t, "db", poolCfg.ConnConfig.Host)
	assert.EqualValues(t, 6543, poolCfg.ConnConfig.Port)

	require.Equal(t, "app", poolCfg.ConnConfig.Database)
	assert.Equal(t, "orders", poolCfg.ConnConfig.User)

	assert.Equal(t, "s3cr3t", poolCfg.ConnConfig.Password)

	assert.EqualValues(t, 20, poolCfg.MaxConns)
}

func TestPoolConfigKeepsLibpqDefaultsWhenUserPasswordEmpty(t *testing.T) {

	t.Setenv("PGUSER", "pguser")
	t.Setenv("PGPASSWORD", "pgpass")

	cfg := Config{Host: "db", Database: "app", TLS: TLSConfig{Mode: "disable"}}

	poolCfg, err := cfg.poolConfig(makeOptions())
	require.NoError(t, err)

	assert.Equal(t, "pguser", poolCfg.ConnConfig.User)

	assert.Equal(t, "pgpass", poolCfg.ConnConfig.Password)
}

func TestPoolConfigAppliesEveryPoolLimit(t *testing.T) {
	want := PoolConfig{
		MaxConns:              20,
		MinConns:              3,
		MinIdleConns:          2,
		MaxConnLifetime:       30 * time.Minute,
		MaxConnLifetimeJitter: 5 * time.Minute,
		MaxConnIdleTime:       10 * time.Minute,
		HealthPeriod:          45 * time.Second,
	}
	cfg := Config{
		Host:     "db",
		Database: "app",
		TLS:      TLSConfig{Mode: "disable"},
		Pool:     want,
	}

	poolCfg, err := cfg.poolConfig(makeOptions())
	require.NoError(t, err)

	assert.Equal(t, want.MaxConns, poolCfg.MaxConns)

	assert.Equal(t, want.MinConns, poolCfg.MinConns)

	assert.Equal(t, want.MinIdleConns, poolCfg.MinIdleConns)

	assert.Equal(t, want.MaxConnLifetime, poolCfg.MaxConnLifetime)

	assert.Equal(t, want.MaxConnLifetimeJitter, poolCfg.MaxConnLifetimeJitter)

	assert.Equal(t, want.MaxConnIdleTime, poolCfg.MaxConnIdleTime)

	assert.Equal(t, want.HealthPeriod, poolCfg.HealthCheckPeriod)
}

func TestPoolConfigZeroPoolLimitsKeepPgxDefaults(t *testing.T) {
	cfg := Config{
		Host:     "db",
		Database: "app",
		TLS:      TLSConfig{Mode: "disable"},
	}

	poolCfg, err := cfg.poolConfig(makeOptions())
	require.NoError(t, err)

	native, err := pgxpool.ParseConfig("host=db port=5432 dbname=app sslmode=disable")
	require.NoError(t, err)
	assert.Equal(t, native.MaxConns, poolCfg.MaxConns)
	assert.Equal(t, native.MinConns, poolCfg.MinConns)
	assert.Equal(t, native.MinIdleConns, poolCfg.MinIdleConns)
	assert.Equal(t, native.MaxConnLifetime, poolCfg.MaxConnLifetime)
	assert.Equal(t, native.MaxConnLifetimeJitter, poolCfg.MaxConnLifetimeJitter)
	assert.Equal(t, native.MaxConnIdleTime, poolCfg.MaxConnIdleTime)
	assert.Equal(t, native.HealthCheckPeriod, poolCfg.HealthCheckPeriod)
}

func TestConfigMasksPassword(t *testing.T) {
	assert.NotContains(t, fmt.Sprintf("%+v", Config{Password: secret.New("hunter2")}), "hunter2")
}

func TestPassfileUsesEffectiveIdentity(t *testing.T) {
	tests := []struct {
		name        string
		user        string
		database    string
		password    string
		envPassword string
		want        string
	}{
		{
			name:     "explicit identity",
			user:     "app_role",
			database: "app",
			want:     "app-password",
		},
		{name: "default user", database: "app", want: "default-user-password"},
		{
			name:     "quoted identity",
			user:     "app 'role",
			database: "app 'db",
			want:     "quoted-password",
		},
		{
			name:        "environment password",
			user:        "app_role",
			database:    "app",
			envPassword: "env-password",
			want:        "env-password",
		},
		{
			name:        "explicit password",
			user:        "app_role",
			database:    "app",
			password:    "explicit-password",
			envPassword: "env-password",
			want:        "explicit-password",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PGUSER", "default_role")
			t.Setenv("PGDATABASE", "default_db")
			t.Setenv("PGPASSWORD", tt.envPassword)
			t.Setenv("PGSERVICE", "")
			path := filepath.Join(t.TempDir(), "pgpass")
			data := "localhost:5432:default_db:default_role:wrong-password\n" +
				"localhost:5432:app:app_role:app-password\n" +
				"localhost:5432:app:default_role:default-user-password\n" +
				"localhost:5432:app 'db:app 'role:quoted-password\n"
			require.NoError(t, os.WriteFile(path, []byte(data), 0600))

			t.Setenv("PGPASSFILE", path)
			cfg := Config{
				Host:     "localhost",
				Database: tt.database,
				User:     tt.user,
				Password: secret.New(tt.password),
				TLS:      TLSConfig{Mode: "disable"},
			}
			poolCfg, err := cfg.poolConfig(makeOptions())
			require.NoError(t, err)

			assert.Equal(t, tt.want, poolCfg.ConnConfig.Password)

			assert.Equal(t, tt.database, poolCfg.ConnConfig.Database)

			if len(tt.user) != 0 {
				assert.Equal(t, tt.user, poolCfg.ConnConfig.User)
			}

			assert.False(t, strings.Contains(fmt.Sprintf("%+v", cfg), tt.want))
			assert.False(t, strings.Contains(poolCfg.ConnConfig.ConnString(), tt.want))
		})
	}
}

func TestPoolConfigTimeouts(t *testing.T) {
	t.Setenv("PGOPTIONS", "")
	t.Setenv("PGSERVICE", "")
	cfg := Config{
		Host:     "127.0.0.1:5432",
		Database: "app",
		TLS:      TLSConfig{Mode: "disable"},
		AppName:  "orders",
		Timeouts: TimeoutConfig{
			Connect:   1500 * time.Millisecond,
			Statement: 1900 * time.Microsecond,
			LockWait:  2 * time.Second,
		},
	}

	poolCfg, err := cfg.poolConfig(makeOptions())
	require.NoError(t, err)

	assert.Equal(t, 1500*time.Millisecond, poolCfg.ConnConfig.ConnectTimeout)
	params := poolCfg.ConnConfig.RuntimeParams
	assert.Equal(t, "orders", params["application_name"])
	require.Equal(t, "1", params["statement_timeout"])
	assert.Equal(t, "2000", params["lock_timeout"])

}

func TestPoolConfigOmitsZeroTimeouts(t *testing.T) {
	t.Setenv("PGOPTIONS", "")
	t.Setenv("PGSERVICE", "")
	cfg := makeValidConfig()
	poolCfg, err := cfg.poolConfig(makeOptions())
	require.NoError(t, err)

	assert.NotContains(t, poolCfg.ConnConfig.RuntimeParams, "statement_timeout")

	assert.NotContains(t, poolCfg.ConnConfig.RuntimeParams, "lock_timeout")

}

func TestRuntimeParamOverridesStatementTimeout(t *testing.T) {
	cfg := makeValidConfig()
	cfg.Timeouts = TimeoutConfig{Statement: time.Second}
	poolCfg, err := cfg.poolConfig(makeOptions(WithRuntimeParam("statement_timeout", "9")))
	require.NoError(t, err)

	assert.Equal(t, "9", poolCfg.ConnConfig.RuntimeParams["statement_timeout"])
}

func TestNativeTimeouts(t *testing.T) {
	cfg := makeValidConfig()
	cfg.Timeouts = TimeoutConfig{Connect: -time.Second, Statement: -time.Millisecond, LockWait: 500 * time.Microsecond}
	pool, _, err := preparePool(cfg, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, -time.Second, pool.ConnConfig.ConnectTimeout)
	require.Equal(t, "-1", pool.ConnConfig.RuntimeParams["statement_timeout"])
	require.Equal(t, "0", pool.ConnConfig.RuntimeParams["lock_timeout"])
}

func TestConfigNativePoolValues(t *testing.T) {
	tests := []struct {
		name string
		pool PoolConfig
	}{
		{name: "equal limits", pool: PoolConfig{MinConns: 3, MaxConns: 3}},
		{name: "minimum above maximum", pool: PoolConfig{MinConns: 3, MaxConns: 2}},
		{name: "negative minimum", pool: PoolConfig{MinConns: -1}},
		{name: "negative idle minimum", pool: PoolConfig{MinIdleConns: -1}},
		{
			name: "negative durations",
			pool: PoolConfig{
				MaxConnLifetime:       -time.Second,
				MaxConnLifetimeJitter: -2 * time.Second,
				MaxConnIdleTime:       -3 * time.Second,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := makeValidConfig()
			cfg.Pool = tt.pool
			require.NoError(t, cfg.Validate())
			got, err := cfg.poolConfig(makeOptions())
			require.NoError(t, err)
			assert.Equal(t, tt.pool.MinConns, got.MinConns)
			assert.Equal(t, tt.pool.MinIdleConns, got.MinIdleConns)
			if tt.pool.MaxConns != 0 {
				assert.Equal(t, tt.pool.MaxConns, got.MaxConns)
			}

			if tt.pool.MaxConnLifetime != 0 {
				assert.Equal(t, tt.pool.MaxConnLifetime, got.MaxConnLifetime)
				assert.Equal(t, tt.pool.MaxConnLifetimeJitter, got.MaxConnLifetimeJitter)
				assert.Equal(t, tt.pool.MaxConnIdleTime, got.MaxConnIdleTime)
			}
		})
	}
}

func TestNativePoolSettingsBeforeStart(t *testing.T) {
	cfg := makeValidConfig()
	cfg.Pool = PoolConfig{
		MaxConns:     -1,
		HealthPeriod: -time.Second,
		MinConns:     -1,
		MinIdleConns: -2,
	}

	pool, _, err := preparePool(cfg, nil, nil, nil)
	require.NoError(t, err)
	require.Equal(t, cfg.Pool.HealthPeriod, pool.HealthCheckPeriod)
	require.Equal(t, cfg.Pool.MinConns, pool.MinConns)
	require.Equal(t, cfg.Pool.MinIdleConns, pool.MinIdleConns)
	require.Equal(t, cfg.Pool.MaxConns, pool.MaxConns)
	cfg.Pool = PoolConfig{MaxConns: -1}
	db, err := openTestPool(t, t.Context(), cfg)
	require.ErrorContains(t, err, "MaxSize")
	require.Nil(t, db)
}

func clearTLSSettings(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())

	t.Setenv("PGSSLCERTMODE", "allow")

	for _, key := range []string{
		"PGSERVICE", "PGPASSFILE", "PGCONNECT_TIMEOUT", "PGTARGETSESSIONATTRS",
		"PGSSLMODE", "PGSSLROOTCERT", "PGSSLCERT", "PGSSLKEY", "PGSSLPASSWORD",
		"PGSSLNEGOTIATION", "PGSSLSNI", "PGCHANNELBINDING", "PGREQUIREAUTH",
		"PGMINPROTOCOLVERSION", "PGMAXPROTOCOLVERSION", "PGOPTIONS", "PGTZ",
	} {
		t.Setenv(key, "")
	}
}

func TestConfigTLSFallbackServerName(t *testing.T) {
	clearTLSSettings(t)
	t.Setenv("PGHOST", "first.example,second.example")
	t.Setenv("PGPORT", "5432")

	tests := []struct {
		mode       string
		serverName string
		want       []string
	}{
		{mode: "verify-full", want: []string{"first.example", "second.example"}},
		{mode: "verify-full", serverName: "db.internal", want: []string{"db.internal", "db.internal"}},
		{mode: "prefer", serverName: "db.internal", want: []string{"db.internal", "", "db.internal", ""}},
		{mode: "allow", serverName: "db.internal", want: []string{"", "db.internal", "", "db.internal"}},
	}

	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			cfg := makeValidConfig()
			cfg.Host = ""
			cfg.TLS = TLSConfig{Mode: tt.mode, ServerName: tt.serverName}
			pool, err := cfg.poolConfig(makeOptions())
			require.NoError(t, err)

			conn := pool.ConnConfig
			require.Len(t, conn.Fallbacks, len(tt.want)-1)
			for i, name := range tt.want {
				tlsConfig := conn.TLSConfig
				if i > 0 {
					tlsConfig = conn.Fallbacks[i-1].TLSConfig
				}

				if len(name) == 0 {
					assert.Nil(t, tlsConfig, "attempt %d", i)
					continue
				}

				require.NotNil(t, tlsConfig, "attempt %d", i)
				assert.Equal(t, name, tlsConfig.ServerName, "attempt %d", i)
			}
		})
	}
}

func TestConfigTLSServerName(t *testing.T) {
	clearTLSSettings(t)

	for _, mode := range []string{"require", "disable"} {
		t.Run(mode, func(t *testing.T) {
			cfg := makeValidConfig()
			cfg.TLS = TLSConfig{Mode: mode, ServerName: "db.internal"}
			pool, err := cfg.poolConfig(makeOptions())
			require.NoError(t, err)
			if mode == "disable" {
				assert.Nil(t, pool.ConnConfig.TLSConfig)

				return
			}

			require.NotNil(t, pool.ConnConfig.TLSConfig)
			assert.Equal(t, "db.internal", pool.ConnConfig.TLSConfig.ServerName)
		})
	}
}

func TestServicePoolSettingsPassThrough(t *testing.T) {
	tests := []struct {
		name, settings string
		pool           PoolConfig
	}{
		{name: "zero ticker", settings: "pool_health_check_period=0s", pool: PoolConfig{}},
		{
			name:     "negative minimums after merge",
			settings: "pool_min_idle_conns=-1",
			pool:     PoolConfig{MinConns: -1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pg_service.conf")
			require.NoError(t, os.WriteFile(path, []byte("[app]\n"+tt.settings+"\n"), 0600))
			t.Setenv("PGSERVICEFILE", path)
			t.Setenv("PGSERVICE", "app")
			cfg := makeValidConfig()
			cfg.Pool = tt.pool

			require.NoError(t, cfg.Validate())
			pool, err := cfg.poolConfig(makeOptions())
			require.NoError(t, err)
			if tt.pool.MinConns < 0 {
				require.Equal(t, int32(-1), pool.MinIdleConns)
			} else {
				require.Zero(t, pool.HealthCheckPeriod)
			}
		})
	}
}

func TestConnectTimeout(t *testing.T) {
	clearTLSSettings(t)
	service := filepath.Join(t.TempDir(), "pg_service.conf")
	require.NoError(t, os.WriteFile(service, []byte("[app]\nconnect_timeout=3\n"), 0600))
	t.Setenv("PGSERVICEFILE", service)

	tests := []struct {
		name    string
		env     string
		service string
		timeout time.Duration
		want    time.Duration
	}{
		{name: "environment", env: "1", want: time.Second},
		{name: "service", env: "1", service: "app", want: 3 * time.Second},
		{name: "override environment", env: "1", timeout: 1500 * time.Millisecond, want: 1500 * time.Millisecond},
		{
			name:    "override service",
			env:     "1",
			service: "app",
			timeout: 150 * time.Millisecond,
			want:    150 * time.Millisecond,
		},
		{name: "override invalid environment", env: "bad", timeout: time.Second, want: time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PGCONNECT_TIMEOUT", tt.env)
			t.Setenv("PGSERVICE", tt.service)
			cfg := makeValidConfig()
			cfg.Timeouts.Connect = tt.timeout
			pool, err := cfg.poolConfig(makeOptions())
			require.NoError(t, err)
			require.Equal(t, tt.want, pool.ConnConfig.ConnectTimeout)
			if tt.timeout != 0 {
				require.Contains(t, pool.ConnConfig.ConnString(), "connect_timeout=0")
			}
		})
	}

	t.Setenv("PGCONNECT_TIMEOUT", "bad")
	_, err := makeValidConfig().poolConfig(makeOptions())
	require.ErrorContains(t, err, "invalid connect_timeout")
}

func TestConnectTimeoutPoolOptions(t *testing.T) {
	clearTLSSettings(t)
	t.Setenv("PGCONNECT_TIMEOUT", "1")
	cfg := makeValidConfig()
	cfg.Timeouts.Connect = 1500 * time.Millisecond
	cause := errors.New("custom dial")
	pool, err := cfg.poolConfig(makeOptions(WithPoolConfig(func(c *pgxpool.Config) {
		require.Equal(t, cfg.Timeouts.Connect, c.ConnConfig.ConnectTimeout)
		c.ConnConfig.ConnectTimeout = 3 * time.Second
		c.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
			return nil, cause
		}
	})))
	require.NoError(t, err)
	require.Equal(t, 3*time.Second, pool.ConnConfig.ConnectTimeout)
	_, err = pool.ConnConfig.DialFunc(t.Context(), "tcp", "127.0.0.1:5432")
	require.ErrorIs(t, err, cause)
}
