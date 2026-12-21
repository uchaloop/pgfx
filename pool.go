package pgfx

import (
	"context"
	"net"
	"sync"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/trace"
)

var poolStates sync.Map

type connState struct {
	name                 string
	breaker              *Breaker
	isStartupPingEnabled bool
}

type connectHookError struct{ err error }

func makePool(
	cfg Config,
	tracer trace.TracerProvider,
	metrics QueryMetricFunc,
	opts []Option,
) (*pgxpool.Pool, error) {
	config, resolved, err := preparePool(cfg, tracer, metrics, opts)
	if err != nil {
		return nil, err
	}

	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		return nil, err
	}

	resolved.state.isStartupPingEnabled = cfg.IsStartupPingEnabled
	poolStates.Store(pool, resolved.state)

	return pool, nil
}

// Name returns the connection name or an empty string for unnamed or external pools.
func Name(pool *pgxpool.Pool) string {
	if state, ok := poolStates.Load(pool); ok {
		return state.(*connState).name
	}

	return ""
}

// BreakerFor returns the breaker shared with the pool tracer.
// Disabled breakers and pools outside the pgfx lifecycle return nil.
func BreakerFor(pool *pgxpool.Pool) *Breaker {
	if state, ok := poolStates.Load(pool); ok {
		return state.(*connState).breaker
	}

	return nil
}

func closePool(pool *pgxpool.Pool) {
	defer poolStates.Delete(pool)
	pool.Close()
}

func preparePool(
	cfg Config,
	tracerProvider trace.TracerProvider,
	queryMetrics QueryMetricFunc,
	explicitOpts []Option,
) (*pgxpool.Config, *options, error) {
	var opts []Option

	if tracerProvider != nil {
		opts = append(opts, WithTrace(otelpgx.WithTracerProvider(tracerProvider)))
	}

	if queryMetrics != nil {
		opts = append(opts, WithQueryMetrics(queryMetrics))
	}

	opts = append(opts, explicitOpts...)

	if err := cfg.Validate(); err != nil {
		return nil, nil, err
	}

	resolvedOpts := makeOptions(opts...)
	state := &connState{name: resolvedOpts.name, breaker: makeBreaker(cfg.Breaker)}
	resolvedOpts.state = state

	poolCfg, err := cfg.poolConfig(resolvedOpts)
	if err != nil {
		return nil, nil, err
	}

	return poolCfg, resolvedOpts, nil
}

func (e *connectHookError) Error() string { return e.err.Error() }

func (e *connectHookError) Unwrap() error { return e.err }

func wrapConnectHookError(err error) error {
	if err == nil {
		return nil
	}

	if _, ok := err.(*pgconn.NotPreferredError); ok {
		return err
	}

	return &connectHookError{err: err}
}

func wrapConnectHooks(cfg *pgxpool.Config) {
	before := cfg.BeforeConnect
	cfg.BeforeConnect = func(ctx context.Context, connCfg *pgx.ConnConfig) error {
		if before != nil {
			if err := before(ctx, connCfg); err != nil {
				return err
			}
		}

		connCfg.Config.AfterConnect = wrapConnectHook(connCfg.Config.AfterConnect)
		connCfg.ValidateConnect = wrapConnectHook(connCfg.ValidateConnect)

		if hook := connCfg.AfterNetConnect; hook != nil {
			connCfg.AfterNetConnect = func(ctx context.Context, cfg *pgconn.Config, conn net.Conn) (net.Conn, error) {
				result, err := hook(ctx, cfg, conn)
				if err != nil {

					return result, wrapConnectHookError(err)
				}

				return result, nil
			}
		}

		return nil
	}
}

func wrapConnectHook(hook func(context.Context, *pgconn.PgConn) error) func(context.Context, *pgconn.PgConn) error {
	if hook == nil {
		return nil
	}

	return func(ctx context.Context, conn *pgconn.PgConn) error {
		return wrapConnectHookError(hook(ctx, conn))
	}
}
