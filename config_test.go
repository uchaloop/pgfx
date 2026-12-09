package pgfx

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/confmaker/v3"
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
				if !strings.HasPrefix(field.Tag.Get("env"), "prefix=") {
					t.Errorf("%s has no env prefix", fieldPath)
				}

				walk(field.Type, fieldPath)
				continue
			}

			if len(field.Tag.Get("env")) == 0 {
				t.Errorf("%s has no env tag", fieldPath)
			}
		}
	}

	walk(reflect.TypeOf(Config{}), "")
}

// Scenario Outline: The address determines the connection host and port
// Given the database is set and Host is <address>
// When the application validates Config and builds the connection parameters if the address is valid
// Then it receives <result>
func TestResolveEndpoint(t *testing.T) {
	const dp uint16 = 5432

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
		{name: "empty errors", endpoint: "", isErrorExpected: true},
		{name: "bad port errors", endpoint: "db:x", isErrorExpected: true},
		{name: "missing host errors", endpoint: ":5432", isErrorExpected: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Host: tt.endpoint, Database: "app", TLS: TLSConfig{Mode: "disable"}}
			host, port, err := resolveEndpoint(tt.endpoint)
			if tt.isErrorExpected {
				require.Error(t, cfg.Validate())
				if err == nil {
					t.Fatalf("expected error, got host=%q port=%d", host, port)
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			require.NoError(t, cfg.Validate())
			pool, err := cfg.poolConfig(makeOptions())
			require.NoError(t, err)
			assert.Equal(t, tt.wantHost, pool.ConnConfig.Host)
			assert.Equal(t, tt.wantPort, pool.ConnConfig.Port)

			if host != tt.wantHost || port != tt.wantPort {
				t.Fatalf(
					"got host=%q port=%d, want host=%q port=%d",
					host,
					port,
					tt.wantHost,
					tt.wantPort,
				)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	// User and Password are optional; Host and Database are checked here as well
	// as by their nonempty tags, so a Config built in Go is covered too.
	valid := Config{Host: "db:5432", Database: "app"}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	cases := map[string]Config{
		"missing host":     {Database: "app"},
		"missing database": {Host: "db"},
		"bad host":         {Host: "db:x", Database: "app"},
		"negative max":     {Host: "db", Database: "app", Pool: PoolConfig{MaxConns: -1}},
		"negative connect": {Host: "db", Database: "app", Timeouts: TimeoutConfig{Connect: -1}},
	}

	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected error for %q", name)
			}
		})
	}
}

// TestConfigValidateReportsEveryProblem keeps the accumulating style: a
// deployment is fixed in a config map and rolled out, so one report per rollout
// is the difference between one round trip and three.
// Scenario: Validate reports multiple independent errors in one call
// Given Host is db:x, Database is empty, MaxConns is -1, and Connect is -1s
// When the application calls Config.Validate
// Then the result reports all four problems in any order
func TestConfigValidateReportsEveryProblem(t *testing.T) {
	cfg := Config{
		Host:     "db:x",
		Pool:     PoolConfig{MaxConns: -1},
		Timeouts: TimeoutConfig{Connect: -1},
	}

	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected all problems to be reported")
	}

	for _, want := range []string{"invalid host", "database is required", "pool.max_conns", "timeouts.connect"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the report is missing %q:\n%v", want, err)
		}
	}
}

// Scenario Outline: The manifest lists the effective environment key for every registered field
// Given Config has the registration <registration>
// When the application requests the manifest without loading environment variables
// Then each of the 22 fields has a description and an effective key with the prefix <prefix>
// And Password is marked secret and Host and Database are marked nonempty
func TestConfigManifest(t *testing.T) {
	keys := map[string]string{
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
		"Breaker.Failures":           "BREAKER_FAILURES",
		"Breaker.OpenFor":            "BREAKER_OPEN_FOR",
	}
	for _, tc := range []struct {
		label, name, prefix string
		opts                []confmaker.DescribeOption
	}{
		{label: "unnamed", prefix: "POSTGRES_"},
		{label: "named", name: "replica", prefix: "REPLICA_POSTGRES_"},
		{label: "explicit base prefix", name: "postgres", prefix: "POSTGRES_", opts: []confmaker.DescribeOption{confmaker.WithPrefix("")}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			m, err := confmaker.Manifest[Config](tc.name, tc.opts...)
			if err != nil {
				t.Fatal(err)
			}

			if len(m.Configs) != 1 || m.Configs[0].InstanceName != tc.name {
				t.Fatalf("unexpected registrations: %+v", m.Configs)
			}

			vars := m.Configs[0].Variables
			if len(vars) != len(keys) {
				t.Fatalf("got %d variables, want %d", len(vars), len(keys))
			}

			for _, v := range vars {
				suffix, ok := keys[v.FieldPath]
				if !ok || v.Name != tc.prefix+suffix {
					t.Errorf("field %s: got %s, want %s%s", v.FieldPath, v.Name, tc.prefix, suffix)
				}

				if len(v.Description) == 0 || v.Secret != (v.FieldPath == "Password") || v.NotEmpty != (v.FieldPath == "Host" || v.FieldPath == "Database") {
					t.Errorf("unexpected metadata: %+v", v)
				}
			}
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
		TLS:      TLSConfig{Mode: "disable"}, // avoid cert I/O
		Pool:     PoolConfig{MaxConns: 20},
	}

	poolCfg, err := cfg.poolConfig(makeOptions())
	if err != nil {
		t.Fatalf("poolConfig: %v", err)
	}

	if poolCfg.ConnConfig.Host != "db" || poolCfg.ConnConfig.Port != 6543 {
		t.Errorf("host/port = %q/%d, want db/6543", poolCfg.ConnConfig.Host, poolCfg.ConnConfig.Port)
	}

	if poolCfg.ConnConfig.Database != "app" || poolCfg.ConnConfig.User != "orders" {
		t.Errorf("database/user = %q/%q", poolCfg.ConnConfig.Database, poolCfg.ConnConfig.User)
	}

	if poolCfg.ConnConfig.Password != "s3cr3t" {
		t.Errorf("password not set on ConnConfig: %q", poolCfg.ConnConfig.Password)
	}

	if poolCfg.MaxConns != 20 {
		t.Errorf("max_conns = %d, want 20", poolCfg.MaxConns)
	}
}

func TestPoolConfigKeepsLibpqDefaultsWhenUserPasswordEmpty(t *testing.T) {
	// With no User/Password, poolConfig must not override the values ParseConfig
	// derives from libpq's environment - so peer auth and .pgpass keep working.
	t.Setenv("PGUSER", "pguser")
	t.Setenv("PGPASSWORD", "pgpass")

	cfg := Config{Host: "db", Database: "app", TLS: TLSConfig{Mode: "disable"}}

	poolCfg, err := cfg.poolConfig(makeOptions())
	if err != nil {
		t.Fatalf("poolConfig: %v", err)
	}

	if poolCfg.ConnConfig.User != "pguser" {
		t.Errorf("user = %q, want pguser (libpq default kept)", poolCfg.ConnConfig.User)
	}

	if poolCfg.ConnConfig.Password != "pgpass" {
		t.Error("password from PGPASSWORD was overwritten")
	}
}

// Scenario Outline: Pool settings map to pgxpool parameters
// Given the seven Pool fields have <values> in the same isolated environment
// When the application builds the pool configuration
// Then MaxConns, MinConns, MinIdleConns, connection lifetime, lifetime jitter, idle time, and the health check interval match <source>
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
	if err != nil {
		t.Fatalf("poolConfig: %v", err)
	}

	if poolCfg.MaxConns != want.MaxConns {
		t.Errorf("MaxConns = %d, want %d", poolCfg.MaxConns, want.MaxConns)
	}

	if poolCfg.MinConns != want.MinConns {
		t.Errorf("MinConns = %d, want %d", poolCfg.MinConns, want.MinConns)
	}

	if poolCfg.MinIdleConns != want.MinIdleConns {
		t.Errorf("MinIdleConns = %d, want %d", poolCfg.MinIdleConns, want.MinIdleConns)
	}

	if poolCfg.MaxConnLifetime != want.MaxConnLifetime {
		t.Errorf(
			"MaxConnLifetime = %v, want %v",
			poolCfg.MaxConnLifetime,
			want.MaxConnLifetime,
		)
	}

	if poolCfg.MaxConnLifetimeJitter != want.MaxConnLifetimeJitter {
		t.Errorf(
			"MaxConnLifetimeJitter = %v, want %v",
			poolCfg.MaxConnLifetimeJitter,
			want.MaxConnLifetimeJitter,
		)
	}

	if poolCfg.MaxConnIdleTime != want.MaxConnIdleTime {
		t.Errorf(
			"MaxConnIdleTime = %v, want %v",
			poolCfg.MaxConnIdleTime,
			want.MaxConnIdleTime,
		)
	}

	if poolCfg.HealthCheckPeriod != want.HealthPeriod {
		t.Errorf(
			"HealthCheckPeriod = %v, want %v",
			poolCfg.HealthCheckPeriod,
			want.HealthPeriod,
		)
	}
}

func TestPoolConfigZeroPoolLimitsKeepPgxDefaults(t *testing.T) {
	cfg := Config{
		Host:     "db",
		Database: "app",
		TLS:      TLSConfig{Mode: "disable"},
	}

	poolCfg, err := cfg.poolConfig(makeOptions())
	if err != nil {
		t.Fatalf("poolConfig: %v", err)
	}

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
	cfg := Config{Password: secret.New("hunter2")}
	if out := fmt.Sprintf("%+v", cfg); strings.Contains(out, "hunter2") {
		t.Fatalf("Config %%+v leaks the password: %s", out)
	}
}

// Scenario Outline: Password selection uses the effective user and database and hides the password in formatted output
// Given the passfile contains different passwords for different roles and databases
// When the pool configuration is built under the following condition: <condition>
// Then the connection uses <password>
// And the selected password appears in neither ConnString() nor Config formatted with %+v
func TestPassfileUsesEffectiveIdentity(t *testing.T) {
	for _, tc := range []struct {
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PGUSER", "default_role")
			t.Setenv("PGDATABASE", "default_db")
			t.Setenv("PGPASSWORD", tc.envPassword)
			t.Setenv("PGSERVICE", "")
			path := filepath.Join(t.TempDir(), "pgpass")
			data := "localhost:5432:default_db:default_role:wrong-password\nlocalhost:5432:app:app_role:app-password\nlocalhost:5432:app:default_role:default-user-password\nlocalhost:5432:app 'db:app 'role:quoted-password\n"
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("PGPASSFILE", path)
			cfg := Config{
				Host:     "localhost",
				Database: tc.database,
				User:     tc.user,
				Password: secret.New(tc.password),
				TLS:      TLSConfig{Mode: "disable"},
			}
			poolCfg, err := cfg.poolConfig(makeOptions())
			if err != nil {
				t.Fatal(err)
			}

			if poolCfg.ConnConfig.Password != tc.want {
				t.Error("wrong password selected for effective identity")
			}

			if poolCfg.ConnConfig.Database != tc.database {
				t.Error("database changed during parsing")
			}

			if len(tc.user) != 0 && poolCfg.ConnConfig.User != tc.user {
				t.Error("user changed during parsing")
			}

			if strings.Contains(fmt.Sprintf("%+v", cfg), tc.want) {
				t.Error("formatted Config disclosed password")
			}
			if strings.Contains(poolCfg.ConnConfig.ConnString(), tc.want) {
				t.Error("password leaked into connection string")
			}
		})
	}
}

// Scenario: The pool receives the connection timeout and session parameters in the expected units
// Given AppName=orders, Connect=1500ms, Statement=1900us, and LockWait=2s
// When the application builds the pool configuration
// Then ConnectTimeout is 1500ms and application_name is orders
// And statement_timeout is the string "1" and lock_timeout is the string "2000"
func TestPoolConfigTimeouts(t *testing.T) {
	t.Setenv("PGOPTIONS", "")
	t.Setenv("PGSERVICE", "")
	cfg := Config{
		Host:     "127.0.0.1:5432",
		Database: "app",
		TLS:      TLSConfig{Mode: "disable"},
		AppName:  "orders",
		Timeouts: TimeoutConfig{Connect: 1500 * time.Millisecond, Statement: 1900 * time.Microsecond, LockWait: 2 * time.Second},
	}

	poolCfg, err := cfg.poolConfig(makeOptions())
	if err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, 1500*time.Millisecond, poolCfg.ConnConfig.ConnectTimeout)
	params := poolCfg.ConnConfig.RuntimeParams
	assert.Equal(t, "orders", params["application_name"])
	if params["statement_timeout"] != "1" || params["lock_timeout"] != "2000" {
		t.Fatalf("runtime params = %v", params)
	}

}

// Scenario: Zero server timeouts add no startup parameters
// Given the native configuration specifies no server timeouts and Statement and LockWait are both zero
// When the application builds the pool configuration
// Then RuntimeParams contains neither statement_timeout nor lock_timeout
func TestPoolConfigOmitsZeroTimeouts(t *testing.T) {
	t.Setenv("PGOPTIONS", "")
	t.Setenv("PGSERVICE", "")
	cfg := makeValidConfig()
	poolCfg, err := cfg.poolConfig(makeOptions())
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := poolCfg.ConnConfig.RuntimeParams["statement_timeout"]; ok {
		t.Fatal("zero statement timeout was sent")
	}

	if _, ok := poolCfg.ConnConfig.RuntimeParams["lock_timeout"]; ok {
		t.Fatal("zero lock timeout was sent")
	}

}

// Scenario: An explicit runtime option overrides a parameter from Config
// Given Config sets Statement=1s and the application supplies WithRuntimeParam("statement_timeout", "9")
// When the application builds the pool configuration
// Then the effective value of statement_timeout is "9"
func TestRuntimeParamOverridesStatementTimeout(t *testing.T) {
	cfg := makeValidConfig()
	cfg.Timeouts = TimeoutConfig{Statement: time.Second}
	poolCfg, err := cfg.poolConfig(makeOptions(WithRuntimeParam("statement_timeout", "9")))
	if err != nil {
		t.Fatal(err)
	}

	if got := poolCfg.ConnConfig.RuntimeParams["statement_timeout"]; got != "9" {
		t.Fatalf("WithRuntimeParam lost to the config: %q", got)
	}
}

// Scenario Outline: Validation checks configuration limits
// Given Host=db, Database=app, User and Password are empty, and the remaining fields have their zero values
// When the application calls Validate with <condition>
// Then the result is <result>
func TestValidateTimeouts(t *testing.T) {
	cfg := makeValidConfig()
	cfg.Timeouts = TimeoutConfig{Statement: time.Millisecond, LockWait: time.Millisecond}
	require.NoError(t, cfg.Validate())
	for _, tc := range []struct {
		name     string
		timeouts TimeoutConfig
		want     string
	}{
		{name: "sub-millisecond statement", timeouts: TimeoutConfig{Statement: 500 * time.Microsecond}, want: "timeouts.statement"},
		{name: "negative lock wait", timeouts: TimeoutConfig{LockWait: -1}, want: "timeouts.lock_wait"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Host: "127.0.0.1:5432", Database: "app", Timeouts: tc.timeouts}

			err := cfg.Validate()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate = %v, want %q", err, tc.want)
			}
		})
	}
}

// Scenario Outline: Valid nonzero settings retain their values in the pgxpool configuration
// Given Host=db, Database=app, and Config.Pool contains <settings>
// When the application validates Config and builds the pool configuration
// Then both validation and configuration succeed
// And each explicitly set pgxpool field has the specified value
// And fields set to zero in Config.Pool retain the native defaults for the same environment
func TestConfigNativePoolValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		pool PoolConfig
	}{
		{"equal limits", PoolConfig{MinConns: 3, MaxConns: 3}},
		{"minimum above maximum", PoolConfig{MinConns: 3, MaxConns: 2}},
		{"negative minimum", PoolConfig{MinConns: -1}},
		{"negative idle minimum", PoolConfig{MinIdleConns: -1}},
		{"negative durations", PoolConfig{MaxConnLifetime: -time.Second, MaxConnLifetimeJitter: -2 * time.Second, MaxConnIdleTime: -3 * time.Second}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := makeValidConfig()
			cfg.Pool = tc.pool
			require.NoError(t, cfg.Validate())
			got, err := cfg.poolConfig(makeOptions())
			require.NoError(t, err)
			assert.Equal(t, tc.pool.MinConns, got.MinConns)
			assert.Equal(t, tc.pool.MinIdleConns, got.MinIdleConns)
			if tc.pool.MaxConns != 0 {
				assert.Equal(t, tc.pool.MaxConns, got.MaxConns)
			}
			if tc.pool.MaxConnLifetime != 0 {
				assert.Equal(t, tc.pool.MaxConnLifetime, got.MaxConnLifetime)
				assert.Equal(t, tc.pool.MaxConnLifetimeJitter, got.MaxConnLifetimeJitter)
				assert.Equal(t, tc.pool.MaxConnIdleTime, got.MaxConnIdleTime)
			}
		})
	}
}

// Scenario Outline: Unsafe or invalid settings produce an error before the pool starts
// Given Host=db, Database=app, and Config.Pool contains <settings>
// When the application passes Config to MakeDB
// Then MakeDB returns a nil DB and a configuration error
func TestMakeDBRejectsUnsafePool(t *testing.T) {
	for _, tc := range []struct {
		name string
		pool PoolConfig
	}{
		{"negative maximum", PoolConfig{MaxConns: -1}},
		{"negative health period", PoolConfig{HealthPeriod: -time.Nanosecond}},
		{"both minimums negative", PoolConfig{MinConns: -1, MinIdleConns: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := makeValidConfig()
			cfg.Pool = tc.pool
			require.Error(t, cfg.Validate())
			db, err := MakeDB(t.Context(), cfg)
			require.Error(t, err)
			assert.Nil(t, db)
		})
	}
}

// Scenario: Load top-level and nested settings from the environment
// Given the environment contains POSTGRES_HOST=db:6543, POSTGRES_DATABASE=app, POSTGRES_USER=reader, and POSTGRES_APP_NAME=orders
// And a test POSTGRES_PASSWORD is set and POSTGRES_TLS_MODE=require
// And POSTGRES_POOL_MAX_CONNS=12, POSTGRES_TIMEOUTS_CONNECT=1500ms, POSTGRES_BREAKER_FAILURES=2, and POSTGRES_BREAKER_OPEN_FOR=5s
// When confmaker loads the unnamed Config
// Then Host, Database, User, and AppName match the supplied strings and Password contains the supplied secret
// And TLS.Mode is require, Pool.MaxConns is 12, and Timeouts.Connect is 1500ms
// And Breaker.Failures is 2 and Breaker.OpenFor is 5s
func TestConfigLoadEnv(t *testing.T) {
	cfg, err := confmaker.Load[Config]("", confmaker.WithEnv(map[string]string{
		"POSTGRES_HOST": "db:6543", "POSTGRES_DATABASE": "app", "POSTGRES_USER": "reader", "POSTGRES_APP_NAME": "orders",
		"POSTGRES_PASSWORD": "test-password", "POSTGRES_TLS_MODE": "require", "POSTGRES_POOL_MAX_CONNS": "12",
		"POSTGRES_TIMEOUTS_CONNECT": "1500ms", "POSTGRES_BREAKER_FAILURES": "2", "POSTGRES_BREAKER_OPEN_FOR": "5s",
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
	assert.Equal(t, BreakerConfig{Failures: 2, OpenFor: 5 * time.Second}, cfg.Breaker)
}

// Scenario Outline: Loading uses the keys for the selected registration
// Given POSTGRES_HOST=base and REPLICA_POSTGRES_HOST=replica
// And the corresponding DATABASE keys are set for both prefixes
// When confmaker loads <registration>
// Then Config.Host is <host>
func TestConfigNamedEnv(t *testing.T) {
	env := confmaker.WithEnv(map[string]string{"POSTGRES_HOST": "base", "REPLICA_POSTGRES_HOST": "replica", "POSTGRES_DATABASE": "app", "REPLICA_POSTGRES_DATABASE": "app"})
	for _, tc := range []struct {
		name string
		opts []confmaker.LoadOption
		host string
	}{
		{"named", []confmaker.LoadOption{env}, "replica"},
		{"prefix disabled", []confmaker.LoadOption{env, confmaker.WithPrefix("")}, "base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := confmaker.Load[Config]("replica", tc.opts...)
			require.NoError(t, err)
			assert.Equal(t, tc.host, cfg.Host)
		})
	}
}

// Scenario Outline: The loader rejects invalid input
// Given the environment contains valid Host and Database values
// When the loader reads the environment with <change>
// Then loading fails
func TestConfigInvalidEnv(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		missing    bool
	}{
		{"POSTGRES_HOST", "", false}, {"POSTGRES_DATABASE", "", true},
		{"POSTGRES_POOL_MAX_CONNS", "many", false}, {"POSTGRES_TIMEOUTS_CONNECT", "soon", false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			env := map[string]string{"POSTGRES_HOST": "db", "POSTGRES_DATABASE": "app"}
			if tc.missing {
				delete(env, tc.key)
			} else {
				env[tc.key] = tc.value
			}
			_, err := confmaker.Load[Config]("", confmaker.WithEnv(env))
			require.Error(t, err)
		})
	}
}

// Scenario Outline: The primary TLS configuration uses the specified server name
// Given TLS.ServerName=db.internal, the mode is <mode>, and WithTLS is absent
// When the application builds the pool configuration in an environment with no external TLS settings
// Then <result>
func TestConfigTLSServerName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, key := range []string{"PGSERVICE", "PGSSLROOTCERT", "PGSSLCERT", "PGSSLKEY", "PGSSLNEGOTIATION"} {
		t.Setenv(key, "")
	}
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

func TestServiceDefaultsCannotCreateUnsafePool(t *testing.T) {
	for _, tc := range []struct {
		name, settings string
		pool           PoolConfig
	}{
		{"zero ticker", "pool_health_check_period=0s", PoolConfig{}},
		{"negative minimums after merge", "pool_min_idle_conns=-1", PoolConfig{MinConns: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pg_service.conf")
			require.NoError(t, os.WriteFile(path, []byte("[app]\n"+tc.settings+"\n"), 0600))
			t.Setenv("PGSERVICEFILE", path)
			t.Setenv("PGSERVICE", "app")
			cfg := makeValidConfig()
			cfg.Pool = tc.pool

			require.NoError(t, cfg.Validate())
			pool, err := cfg.poolConfig(makeOptions())
			require.ErrorContains(t, err, "effective pool.")
			assert.Nil(t, pool)
		})
	}
}
