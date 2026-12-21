package pgfx

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

func TestPingSchedule(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := PingConfig{Interval: time.Second, Timeout: 5 * time.Second}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var calls []time.Duration
		var results []error

		start := time.Now()
		errDown := errors.New("offline")
		cfg.watch(ctx, func(context.Context) error {
			calls = append(calls, time.Since(start))
			if len(calls) == 1 {
				time.Sleep(2 * time.Second)

				return errDown
			}

			return nil
		}, func(err error) {
			results = append(results, err)
			if len(results) == 2 {
				cancel()
			}
		})
		require.Equal(t, []time.Duration{time.Second, 4 * time.Second}, calls)
		require.Equal(t, []error{errDown, nil}, results)
	})
}

func TestPingCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := PingConfig{Interval: time.Second, Timeout: 2 * time.Second}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		var results []error

		cfg.watch(ctx, func(checkCtx context.Context) error {
			<-checkCtx.Done()

			return checkCtx.Err()
		}, func(err error) { results = append(results, err) })
		require.Equal(t, []error{context.DeadlineExceeded}, results)
	})
}

func TestPingConfig(t *testing.T) {
	tests := []struct {
		name string
		ping PingConfig
		want string
	}{
		{name: "defaults"},
		{name: "equal", ping: PingConfig{Interval: time.Second, Timeout: time.Second}},
		{name: "long timeout", ping: PingConfig{Interval: time.Second, Timeout: 2 * time.Second}},
		{name: "negative interval", ping: PingConfig{Interval: -time.Second}, want: "ping.interval"},
		{name: "negative timeout", ping: PingConfig{Timeout: -time.Second}, want: "ping.timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := makeValidConfig()
			cfg.Ping = tt.ping
			app := fx.New(
				fx.NopLogger,

				fx.Supply(
					cfg,
				),

				Module,
			)
			if len(tt.want) != 0 {
				require.ErrorContains(t, app.Err(), tt.want)

				return
			}
			require.NoError(t, app.Start(t.Context()))
			require.NoError(t, app.Stop(t.Context()))
		})
	}
}

func TestPoolAndPingNames(t *testing.T) {
	opts := []fx.Option{fx.NopLogger}

	for i, name := range []string{Default, "primary", `pool"db`, `pool\db`} {
		tag := nameTag(name)
		cfg := makeValidConfig()
		cfg.Ping.Interval = time.Duration(i) * time.Second
		want := cfg.Ping
		want.Timeout = 2 * time.Second
		if i == 0 {
			want.Interval = 10 * time.Second
		}

		opts = append(opts,
			fx.Supply(
				fx.Annotate(
					cfg,
					fx.ResultTags(tag),
				),
			),
			ModuleFor(name),
			fx.Invoke(
				fx.Annotate(
					func(db *pgxpool.Pool, h *Ping) {
						assert.Equal(t, name, Name(db))
						assert.Same(t, db, h.pool)
						assert.Equal(t, want, h.cfg)
					},
					fx.ParamTags(tag, tag),
				),
			),
		)
	}
	app := fx.New(
		opts...,
	)
	require.NoError(t, app.Start(t.Context()))
	require.NoError(t, app.Stop(t.Context()))
}

func TestLazyPing(t *testing.T) {
	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			makeValidConfig(),
		),

		Module,

		fx.Decorate(
			func(*Ping) *Ping { panic("unexpected monitor request") },
		),
	)
	require.NoError(t, app.Start(t.Context()))
	require.NoError(t, app.Stop(t.Context()))
}

func TestIndependentPingObservers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := PingConfig{Interval: time.Second, Timeout: time.Second}
		check := func(context.Context) error { return nil }
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			cfg.watch(ctx, check, func(error) { <-release })
		}()
		time.Sleep(2 * time.Second)

		other, stop := context.WithCancel(t.Context())
		defer stop()
		cfg.watch(other, check, func(error) { stop() })
		require.Empty(t, done)
		cancel()
		close(release)
		<-done
	})
}
