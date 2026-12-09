package pgfx

import (
	"context"
	"net"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// connectHookError preserves the cause while identifying application hook failures
// inside pgconn.ConnectError. Its message and errors.Is/errors.As behavior stay intact.
type connectHookError struct{ err error }

func (e *connectHookError) Error() string { return e.err.Error() }

func (e *connectHookError) Unwrap() error { return e.err }

func wrapConnectHookError(err error) error {
	if err == nil {
		return nil
	}

	// pgx checks this concrete type to implement prefer-standby fallback.
	if _, isOK := err.(*pgconn.NotPreferredError); isOK {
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
					// pgx closes the returned connection when AfterNetConnect fails.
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
