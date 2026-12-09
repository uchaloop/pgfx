package pgfx

import (
	"context"
	"errors"
	"sync"
	"time"

	"go.uber.org/fx"
)

type pingOptions struct {
	interval, timeout time.Duration
}

// PingOption configures PingModuleFor.
type PingOption func(*pingOptions)

// WithPingInterval sets the delay before and between checks (default 10s).
func WithPingInterval(d time.Duration) PingOption {
	return func(o *pingOptions) { o.interval = d }
}

// WithPingTimeout limits a single pool check (default 2s).
func WithPingTimeout(d time.Duration) PingOption {
	return func(o *pingOptions) { o.timeout = d }
}

// Ping reports the results of one Pool.Ping call per check by [PingModuleFor].
// During acquisition, pgxpool may also ping the connection according to ShouldPing.
// The pool manages replacement connections independently of the monitor.
type Ping struct {
	mu                          sync.Mutex
	failureStartedAt, checkedAt time.Time
	changed                     chan struct{}
}

func makePing() *Ping {
	return &Ping{changed: make(chan struct{})}
}

// WatchAvailability reports the latest completed check and subsequent updates.
// Slow subscribers skip superseded samples. A zero unavailableSince means no
// confirmed failure streak. Every completed ping error starts or continues the streak;
// a successful ping clears it. It returns on cancellation or monitor stop.
func (h *Ping) WatchAvailability(ctx context.Context, observe func(unavailableSince, checkedAt time.Time)) {
	for ctx.Err() == nil {
		h.mu.Lock()
		failureStartedAt, checkedAt, changed := h.failureStartedAt, h.checkedAt, h.changed
		h.mu.Unlock()

		if changed == nil {
			return
		}

		if !checkedAt.IsZero() {
			observe(failureStartedAt, checkedAt)
		}

		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

func (h *Ping) publish(isFailed bool, checkedAt time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if !isFailed {
		h.failureStartedAt = time.Time{}
	} else if h.failureStartedAt.IsZero() {
		h.failureStartedAt = checkedAt
	}
	h.checkedAt = checkedAt

	close(h.changed)
	h.changed = make(chan struct{})
}

func (h *Ping) monitor(ctx context.Context, opts pingOptions, check func(context.Context) error) {
	defer func() {
		h.mu.Lock()
		close(h.changed)
		h.changed = nil
		h.mu.Unlock()
	}()

	timer := time.NewTimer(opts.interval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		checkCtx, cancel := context.WithTimeout(ctx, opts.timeout)
		err := check(checkCtx)
		cancel()

		if ctx.Err() != nil {
			return
		}

		h.publish(err != nil, time.Now())
		timer.Reset(opts.interval)
	}
}

// PingModuleFor starts one availability monitor for the DB with the same Fx
// name (empty for the default DB). It publishes *Ping even without subscribers.
// Each monitor can be started only once, including when the pool is externally owned.
// Checks run sequentially, with one interval between completion and the next
// check. Both durations must be positive and the timeout must fit the interval.
// OnStop cancels the monitor and waits for it to exit. If the stop context
// ends first, the hook can return its error while the monitor is still exiting.
func PingModuleFor(name string, options ...PingOption) fx.Option {
	opts := pingOptions{interval: 10 * time.Second, timeout: 2 * time.Second}
	for _, option := range options {
		if option != nil {
			option(&opts)
		}
	}

	if opts.timeout <= 0 || opts.interval <= 0 || opts.timeout > opts.interval {
		return fx.Error(errors.New("ping checks require 0 < timeout <= interval"))
	}

	tag := nameTag(name)
	return fx.Options(
		fx.Provide(fx.Annotate(func(lc fx.Lifecycle, db *DB) *Ping {
			h := makePing()
			var cancel context.CancelFunc
			done := make(chan struct{})

			lc.Append(fx.Hook{
				OnStart: func(context.Context) error {
					if cancel != nil {
						cancel()
						return errors.New("ping monitor cannot be restarted")
					}

					var ctx context.Context
					ctx, cancel = context.WithCancel(context.Background())

					go func() {
						defer close(done)
						h.monitor(ctx, opts, db.Pool.Ping)
					}()

					return nil
				},
				OnStop: func(ctx context.Context) error {
					cancel()
					select {
					case <-done:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
			})

			return h
		}, fx.ParamTags("", tag), fx.ResultTags(tag))),
		fx.Invoke(fx.Annotate(func(*Ping) {}, fx.ParamTags(tag))),
	)
}
