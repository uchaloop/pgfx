package pgfx

import (
	"crypto/tls"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/secret/v2"
	"github.com/uchaloop/validate"
)

var _ validate.Validator = Config{}

// Config defines one PostgreSQL pool. Unset connection fields inherit pgx
// defaults. Supply runtime dependencies and callbacks through [Option].
// The env tags support github.com/uchaloop/confmaker/v3. A loader must
// populate the struct before Fx constructs the pool.
type Config struct {
	// IsStartupPingEnabled checks connectivity in the Fx start hook.
	// By default startup does not wait for the database.
	IsStartupPingEnabled bool `env:"POSTGRES_STARTUP_PING" envDoc:"Ping during Fx startup."`

	// StatementCacheCapacity sets the prepared statement cache size.
	// Nil preserves the pgx setting. Zero disables the cache.
	StatementCacheCapacity *int `env:"POSTGRES_STATEMENT_CACHE_CAPACITY" envDoc:"Statement cache capacity per connection. Zero disables caching."`

	// DescriptionCacheCapacity sets the query description cache size.
	// Nil preserves the pgx setting. Zero disables the cache.
	DescriptionCacheCapacity *int `env:"POSTGRES_DESCRIPTION_CACHE_CAPACITY" envDoc:"Description cache capacity per connection. Zero disables caching."`

	// DefaultQueryExecMode selects the pgx execution mode. An empty value
	// preserves the driver setting. Select a compatible mode when disabling
	// caches, since an incompatible mode can fail at query time.
	DefaultQueryExecMode string `env:"POSTGRES_DEFAULT_QUERY_EXEC_MODE" envDoc:"cache_statement, cache_describe, describe_exec, exec or simple_protocol."`

	// Host accepts host, host:port or [IPv6]:port. An omitted port uses pgx defaults.
	Host string `env:"POSTGRES_HOST" envDoc:"PostgreSQL host or host:port; omitted port uses pgx defaults."`

	// Database is the PostgreSQL database name.
	Database string `env:"POSTGRES_DATABASE" envDoc:"PostgreSQL database name. Empty uses pgx defaults."`

	// User is the PostgreSQL role. When empty, pgx selects its default.
	User string `env:"POSTGRES_USER" envDoc:"PostgreSQL role; unset or empty uses PGUSER or the operating system user."`

	// Password overrides PGPASSWORD and .pgpass without entering the DSN.
	// An empty value leaves credential selection to pgx.
	Password secret.Secret `env:"POSTGRES_PASSWORD" envDoc:"PostgreSQL password; unset or empty allows PGPASSWORD or .pgpass."`

	// AppName is reported as application_name in pg_stat_activity.
	AppName string `env:"POSTGRES_APP_NAME" envDoc:"Application name reported in pg_stat_activity."`

	// TLS configures PostgreSQL transport security.
	TLS TLSConfig `env:"prefix=POSTGRES_TLS_"`

	// Pool configures pgxpool sizing and connection lifetimes.
	Pool PoolConfig `env:"prefix=POSTGRES_POOL_"`

	// Timeouts configures connection timeouts.
	Timeouts TimeoutConfig `env:"prefix=POSTGRES_TIMEOUTS_"`

	// Ping controls checks requested through [Ping.WatchAvailability].
	Ping PingConfig `env:"prefix=POSTGRES_PING_"`

	// Breaker enables a per-pool circuit breaker; disabled by default.
	Breaker BreakerConfig `env:"prefix=POSTGRES_BREAKER_"`
}

// TLSConfig holds the PostgreSQL TLS settings.
type TLSConfig struct {
	// Mode is the PostgreSQL sslmode (disable/allow/prefer/require/verify-ca/
	// verify-full). Empty inherits pgx settings.
	//
	// "allow" tries plaintext first. "prefer" tries TLS first and permits
	// plaintext fallback. "require" mandates TLS and checks the certificate
	// chain when a root CA is configured. Use "verify-full" with a trusted
	// root CA to verify both the chain and the server name.
	Mode string `env:"MODE" envDoc:"TLS mode: disable, allow, prefer, require, verify-ca or verify-full; unset uses the pgx default."`

	// Cert is the path to the client certificate.
	Cert string `env:"CERT" envDoc:"Path to the TLS client certificate."`

	// Key is the path to the client private key.
	Key string `env:"KEY" envDoc:"Path to the TLS client private key."`

	// RootCert is the path to the trusted root certificate.
	RootCert string `env:"ROOT_CERT" envDoc:"Path to the trusted TLS root certificate."`

	// ServerName overrides the server name on every pgx TLS connection attempt.
	ServerName string `env:"SERVER_NAME" envDoc:"TLS server name used for certificate verification."`
}

// PoolConfig holds pgxpool sizing and connection-lifecycle settings. Zero values
// preserve the driver settings. Validate limits before starting the pool.
// A nonpositive effective health period or two negative connection minima
// can cause a panic in a pgxpool background goroutine during operation.
type PoolConfig struct {
	// MaxConns is the maximum pool size.
	MaxConns int32 `env:"MAX_CONNS" envDoc:"Maximum pool connections; zero keeps the pgxpool default."`

	// MinConns is the minimum number of connections maintained by the pool.
	MinConns int32 `env:"MIN_CONNS" envDoc:"Minimum pool connections; zero keeps the pgxpool default."`

	// MinIdleConns is the minimum number of idle connections maintained by the
	// pool.
	MinIdleConns int32 `env:"MIN_IDLE_CONNS" envDoc:"Minimum idle pool connections; zero keeps the pgxpool default."`

	// MaxConnLifetime is the maximum lifetime of a connection.
	MaxConnLifetime time.Duration `env:"MAX_CONN_LIFETIME" envDoc:"Maximum connection lifetime; zero keeps the pgxpool default."`

	// MaxConnLifetimeJitter randomizes connection expiry to avoid synchronized
	// reconnects.
	MaxConnLifetimeJitter time.Duration `env:"MAX_CONN_LIFETIME_JITTER" envDoc:"Random connection lifetime adjustment; zero keeps the pgxpool default."`

	// MaxConnIdleTime is the maximum time a connection may remain idle.
	MaxConnIdleTime time.Duration `env:"MAX_CONN_IDLE_TIME" envDoc:"Maximum connection idle time; zero keeps the pgxpool default."`

	// HealthPeriod controls how often pgxpool checks idle connections.
	HealthPeriod time.Duration `env:"HEALTH_PERIOD" envDoc:"Interval between idle connection health checks; zero keeps the pgxpool default."`
}

// TimeoutConfig holds connection timeouts.
type TimeoutConfig struct {
	// Connect bounds connection establishment per address. A nonzero value
	// overrides connect_timeout from service files and PGCONNECT_TIMEOUT
	// without rounding to seconds or retaining the inherited dial timeout.
	// Zero preserves the pgx settings.
	Connect time.Duration `env:"CONNECT" envDoc:"Connection establishment timeout; zero keeps the pgx default."`

	// Statement is sent as the statement_timeout startup parameter in whole
	// milliseconds. Sub-millisecond values truncate to zero. Zero sends nothing.
	// PgBouncer in transaction pooling mode
	// rejects or ignores startup parameters: leave it zero there and set the
	// timeout on the server role instead.
	Statement time.Duration `env:"STATEMENT" envDoc:"Statement timeout sent as a startup parameter; zero sends nothing. Leave zero behind PgBouncer transaction pooling."`

	// LockWait is sent as the lock_timeout startup parameter in whole
	// milliseconds, with the same rules as Statement.
	LockWait time.Duration `env:"LOCK_WAIT" envDoc:"Lock wait timeout sent as a startup parameter; zero sends nothing. Leave zero behind PgBouncer transaction pooling."`
}

// BreakerConfig controls the per-pool [Breaker]. See [Breaker] for how
// operations increment, reset or preserve the failure count.
type BreakerConfig struct {
	// Failures is the threshold for opening the breaker. Zero disables it.
	Failures int `env:"FAILURES" envDoc:"Consecutive failed operations that open the connection breaker; zero disables it."`

	// OpenFor is how long the breaker refuses operations before it lets one
	// probe through. It also bounds how long an unfinished probe holds its
	// permit.
	OpenFor time.Duration `env:"OPEN_FOR" envDoc:"How long an open breaker refuses operations before one probe; required when failures is set."`
}

// PingConfig sets the timing of each independent observation.
type PingConfig struct {
	Interval time.Duration `env:"INTERVAL" envDoc:"Delay before and between checks, default 10s."`
	Timeout  time.Duration `env:"TIMEOUT" envDoc:"Deadline for one pool check, default 2s."`
}

// Validate checks the monitor and circuit breaker. pgx handles driver settings.
func (cfg Config) Validate() error {
	var errs validate.Errors

	errs.Require(cfg.Ping.Interval >= 0, "ping.interval must not be negative")
	errs.Require(cfg.Ping.Timeout >= 0, "ping.timeout must not be negative")
	errs.Require(cfg.Breaker.Failures >= 0, "breaker.failures must not be negative")
	errs.Require(cfg.Breaker.OpenFor >= 0, "breaker.open_for must not be negative")
	errs.Require(
		cfg.Breaker.Failures == 0 || cfg.Breaker.OpenFor > 0,
		"breaker.open_for must be positive when breaker.failures is set",
	)

	return errs.Err()
}

func (cfg Config) poolConfig(opts *options) (*pgxpool.Config, error) {
	var parts []string

	if host := strings.TrimSpace(cfg.Host); len(host) != 0 {
		if strings.Contains(host, ":") && net.ParseIP(host) == nil {
			h, port, err := net.SplitHostPort(host)
			if err != nil {
				return nil, err
			}

			host = h
			parts = append(parts, "port="+quoteDSN(port))
		}

		parts = append(parts, "host="+quoteDSN(host))
	}

	if len(cfg.Database) != 0 {
		parts = append(parts, "dbname="+quoteDSN(cfg.Database))
	}

	if len(cfg.DefaultQueryExecMode) != 0 {
		parts = append(parts, "default_query_exec_mode="+quoteDSN(cfg.DefaultQueryExecMode))
	}

	if len(cfg.User) != 0 {
		parts = append(parts, "user="+quoteDSN(cfg.User))
	}

	if opts.isTLSOverride {
		parts = append(parts, "sslmode=disable", "sslnegotiation=postgres", "sslrootcert=''", "sslcert=''", "sslkey=''")
	} else {
		if len(cfg.TLS.Mode) != 0 {
			parts = append(parts, "sslmode="+quoteDSN(cfg.TLS.Mode))
		}

		if len(cfg.TLS.Cert) != 0 {
			parts = append(parts, "sslcert="+quoteDSN(cfg.TLS.Cert))
		}

		if len(cfg.TLS.Key) != 0 {
			parts = append(parts, "sslkey="+quoteDSN(cfg.TLS.Key))
		}

		if len(cfg.TLS.RootCert) != 0 {
			parts = append(parts, "sslrootcert="+quoteDSN(cfg.TLS.RootCert))
		}
	}

	if cfg.Timeouts.Connect != 0 {
		parts = append(parts, "connect_timeout=0")
	}

	poolCfg, err := pgxpool.ParseConfig(strings.Join(parts, " "))
	if err != nil {
		return nil, err
	}

	if password := cfg.Password.Reveal(); len(password) != 0 {
		poolCfg.ConnConfig.Password = password
	}

	if cfg.Timeouts.Connect != 0 {
		poolCfg.ConnConfig.ConnectTimeout = cfg.Timeouts.Connect
	}

	if name := cfg.TLS.ServerName; len(name) != 0 {
		conn := poolCfg.ConnConfig
		conn.TLSConfig = withServerName(conn.TLSConfig, name)
		for _, fallback := range conn.Fallbacks {
			fallback.TLSConfig = withServerName(fallback.TLSConfig, name)
		}
	}

	if len(cfg.AppName) != 0 {
		setRuntimeParam(poolCfg.ConnConfig, "application_name", cfg.AppName)
	}

	if cfg.Timeouts.Statement != 0 {
		setRuntimeParam(
			poolCfg.ConnConfig,
			"statement_timeout",
			strconv.FormatInt(cfg.Timeouts.Statement.Milliseconds(), 10),
		)
	}

	if cfg.Timeouts.LockWait != 0 {
		setRuntimeParam(poolCfg.ConnConfig, "lock_timeout", strconv.FormatInt(cfg.Timeouts.LockWait.Milliseconds(), 10))
	}

	applyPoolLimits(poolCfg, cfg.Pool)

	if cfg.StatementCacheCapacity != nil {
		poolCfg.ConnConfig.StatementCacheCapacity = *cfg.StatementCacheCapacity
	}

	if cfg.DescriptionCacheCapacity != nil {
		poolCfg.ConnConfig.DescriptionCacheCapacity = *cfg.DescriptionCacheCapacity
	}

	for _, apply := range opts.poolOptions {
		apply(poolCfg)
		if poolCfg.ConnConfig == nil {
			return nil, errors.New("pool requires a connection config")
		}
	}

	if tracer := opts.buildTracer(); tracer != nil {
		poolCfg.ConnConfig.Tracer = tracer
	}

	if opts.isTLSOverride {
		poolCfg.ConnConfig.TLSConfig = opts.tlsConfig
		poolCfg.ConnConfig.Fallbacks = nil
	}

	wrapConnectHooks(poolCfg)

	return poolCfg, nil
}

func applyPoolLimits(poolCfg *pgxpool.Config, pool PoolConfig) {
	if pool.MaxConns != 0 {
		poolCfg.MaxConns = pool.MaxConns
	}

	if pool.MinConns != 0 {
		poolCfg.MinConns = pool.MinConns
	}

	if pool.MinIdleConns != 0 {
		poolCfg.MinIdleConns = pool.MinIdleConns
	}

	if pool.MaxConnLifetime != 0 {
		poolCfg.MaxConnLifetime = pool.MaxConnLifetime
	}

	if pool.MaxConnLifetimeJitter != 0 {
		poolCfg.MaxConnLifetimeJitter = pool.MaxConnLifetimeJitter
	}

	if pool.MaxConnIdleTime != 0 {
		poolCfg.MaxConnIdleTime = pool.MaxConnIdleTime
	}

	if pool.HealthPeriod != 0 {
		poolCfg.HealthCheckPeriod = pool.HealthPeriod
	}
}

func withServerName(cfg *tls.Config, name string) *tls.Config {
	if cfg == nil {
		return nil
	}

	clone := cfg.Clone()
	clone.ServerName = name

	return clone
}

func quoteDSN(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	value = strings.ReplaceAll(value, `'`, `\'`)

	return "'" + value + "'"
}

func setRuntimeParam(cfg *pgx.ConnConfig, key, value string) {
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = make(map[string]string)
	}

	cfg.RuntimeParams[key] = value
}
