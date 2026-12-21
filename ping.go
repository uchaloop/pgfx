package pgfx

import (
	"cmp"
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Ping is a lazy Fx dependency with the same name as its pool.
// Resolving it does not start any checks.
type Ping struct {
	pool *pgxpool.Pool
	cfg  PingConfig
}

func makePing(pool *pgxpool.Pool, cfg Config) *Ping {
	cfg.Ping.Interval = cmp.Or(cfg.Ping.Interval, 10*time.Second)
	cfg.Ping.Timeout = cmp.Or(cfg.Ping.Timeout, 2*time.Second)

	return &Ping{pool: pool, cfg: cfg.Ping}
}

// WatchAvailability waits one interval before each Pool.Ping and reports its
// result synchronously, including acquisition errors and check timeouts.
// Each call runs independently until ctx is canceled. The callback must return
// promptly. A check canceled by the caller does not count as a failure.
func (p *Ping) WatchAvailability(ctx context.Context, observe func(error)) {
	p.cfg.watch(ctx, p.pool.Ping, observe)
}

func (cfg PingConfig) watch(ctx context.Context, check func(context.Context) error, observe func(error)) {
	timer := time.NewTimer(cfg.Interval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		checkCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
		err := check(checkCtx)
		cancel()

		if ctx.Err() != nil {
			return
		}
		observe(err)
		timer.Reset(cfg.Interval)
	}
}
