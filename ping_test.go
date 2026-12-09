package pgfx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

type pingObservation struct{ since, at time.Time }

// Scenario: The first result arrives when the first check finishes
// Given the monitor starts with interval I and a subscriber is waiting for a result
// When less than I has elapsed since startup
// Then the first check has not started and the subscriber has not been called
// When the interval elapses and the first check starts but is held open
// Then the subscriber receives no callback while the check is in progress
// When the check succeeds
// Then checkedAt is the completion time and unavailableSince is zero
// And the next check starts one interval I after the previous check finishes
func TestMonitorIntervalStartsAfterCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := makePing()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := make(chan struct{}, 2)
		seen := make(chan pingObservation, 2)
		release := make(chan struct{})
		go h.WatchAvailability(ctx, func(since, at time.Time) { seen <- pingObservation{since, at} })
		go h.monitor(ctx, pingOptions{interval: time.Second, timeout: time.Second}, func(context.Context) error {
			calls <- struct{}{}
			<-release
			return nil
		})
		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		require.Empty(t, calls)
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Len(t, calls, 1)
		time.Sleep(time.Second / 2)
		synctest.Wait()
		require.Empty(t, seen)
		close(release)
		synctest.Wait()
		require.Len(t, seen, 1)
		require.Equal(t, pingObservation{at: time.Now()}, <-seen)
		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		require.Len(t, calls, 1)
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Len(t, calls, 2)
	})
}

// Scenario: Different error types belong to the same failure streak
// Given the monitor has completed a successful check with no subscribers
// When two subscribers join
// Then both receive the last completed result without another pool check
// When consecutive checks return PostgreSQL errors with different SQLSTATE codes and a hook error
// Then checkedAt advances and unavailableSince stays at the completion time of the first failed check
// When a check succeeds and the next check fails
// Then the success clears unavailableSince and the new failure starts a streak at its own checkedAt
func TestMonitorObservations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := makePing()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := pingOptions{interval: time.Second, timeout: time.Second}
		outcomes := []error{nil, &pgconn.PgError{Code: "08P01"}, &pgconn.PgError{Code: "53300"}, errors.New("hook failed"), nil, context.DeadlineExceeded}
		var calls int

		go h.monitor(ctx, opts, func(context.Context) error {
			err := outcomes[calls]
			calls++
			return err
		})
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()

		// A late subscriber receives the latest check before subsequent checks.
		var seen []pingObservation
		go h.WatchAvailability(ctx, func(since, at time.Time) { seen = append(seen, pingObservation{since, at}) })
		var other []pingObservation
		go h.WatchAvailability(ctx, func(since, at time.Time) { other = append(other, pingObservation{since, at}) })
		synctest.Wait()

		for range 5 {
			time.Sleep(time.Second)
			synctest.Wait()
		}

		cancel()
		synctest.Wait()

		require.Equal(t, len(outcomes), calls)
		require.Len(t, seen, calls)
		require.Equal(t, seen, other)
		for i, sample := range seen {
			require.Equal(t, time.Now().Add(-time.Duration(len(seen)-1-i)*opts.interval), sample.at)
		}
		require.True(t, seen[0].since.IsZero())
		for _, sample := range seen[1:4] {
			require.Equal(t, seen[1].at, sample.since)
		}
		require.True(t, seen[4].since.IsZero())
		require.Equal(t, seen[5].at, seen[5].since)
	})
}

func TestMonitorCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	h := makePing()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.WatchAvailability(t.Context(), func(time.Time, time.Time) { t.Error("canceled check was published") })
	}()
	h.monitor(ctx, pingOptions{interval: time.Millisecond, timeout: time.Second}, func(context.Context) error { cancel(); return io.EOF })
	<-done
	if !h.checkedAt.IsZero() || !h.failureStartedAt.IsZero() {
		t.Fatalf("canceled ping recorded a result: checkedAt=%v, unavailableSince=%v", h.checkedAt, h.failureStartedAt)
	}
}

func TestPingModuleOptions(t *testing.T) {
	for _, tc := range []struct {
		name            string
		interval        time.Duration
		timeout         time.Duration
		isErrorExpected bool
	}{
		{name: "timeout equals interval", interval: time.Second, timeout: time.Second},
		{name: "zero timeout", interval: time.Second, isErrorExpected: true},
		{name: "negative interval", interval: -time.Second, timeout: time.Second, isErrorExpected: true},
		{name: "negative timeout", interval: time.Second, timeout: -time.Second, isErrorExpected: true},
		{name: "zero interval", timeout: time.Second, isErrorExpected: true},
		{
			name:            "timeout exceeds interval",
			interval:        time.Second,
			timeout:         2 * time.Second,
			isErrorExpected: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := fx.New(
				fx.NopLogger,
				fx.Supply(makeValidConfig()),
				MakeModule(),
				PingModuleFor("", WithPingInterval(tc.interval), WithPingTimeout(tc.timeout)),
			)
			if tc.isErrorExpected {
				require.ErrorContains(t, app.Err(), "0 < timeout <= interval")
			} else {
				require.NoError(t, app.Err())
			}
		})
	}
}

// Scenario: A busy subscriber receives the latest state without delaying a fast subscriber
// Given one subscriber blocks in its callback for the first success and a second subscriber accepts every update
// When the monitor publishes several failures followed by a recovery
// Then the fast subscriber sees the failures and recovery while the slow subscriber is still blocked
// When the slow subscriber's callback is released
// Then its next observation has the recovery's checkedAt and a zero unavailableSince
func TestSlowPingSubscriberSeesRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := makePing()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		start := time.Now()
		h.publish(false, start)

		release := make(chan struct{})
		var fast, slow []pingObservation
		slowCtx, stopSlow := context.WithCancel(ctx)
		defer stopSlow()
		slowDone := make(chan struct{})
		go h.WatchAvailability(ctx, func(since, at time.Time) { fast = append(fast, pingObservation{since, at}) })
		go func() {
			defer close(slowDone)
			h.WatchAvailability(slowCtx, func(since, at time.Time) { slow = append(slow, pingObservation{since, at}); <-release })
		}()
		synctest.Wait()

		for i := 1; i <= 5; i++ {
			h.publish(i < 5, start.Add(time.Duration(i)*time.Second))
			synctest.Wait()
		}

		require.Len(t, fast, 6)
		require.Len(t, slow, 1)
		close(release)
		synctest.Wait()

		require.False(t, fast[1].since.IsZero())
		require.True(t, fast[5].since.IsZero())
		require.Len(t, slow, 2)
		require.True(t, slow[1].since.IsZero())
		require.Equal(t, start.Add(5*time.Second), slow[1].at)
		stopSlow()
		<-slowDone
		h.publish(true, start.Add(6*time.Second))
		synctest.Wait()
		require.Len(t, slow, 2)
		require.Len(t, fast, 7)
		require.Equal(t, start.Add(6*time.Second), fast[6].since)
	})
}

func TestPoolAndPingNames(t *testing.T) {
	var opts []fx.Option
	for _, name := range []string{"", "primary", `pool"db`, `pool\db`} {
		tag := ""
		if len(name) != 0 {
			tag = fmt.Sprintf("name:%q", name)
		}
		opts = append(opts,
			fx.Supply(fx.Annotate(makeValidConfig(), fx.ResultTags(tag))),
			MakeModuleFor(name),
			PingModuleFor(name),
			fx.Invoke(fx.Annotate(func(db *DB, h *Ping) {
				if db.Name() != name || h == nil {
					t.Fatalf("pool %q, expected %q", db.Name(), name)
				}
			}, fx.ParamTags(tag, tag))),
		)
	}
	if err := fx.New(append(opts, fx.NopLogger)...).Err(); err != nil {
		t.Fatal(err)
	}
}

func TestPingModuleRequiresMatchingPool(t *testing.T) {
	app := fx.New(fx.NopLogger, fx.Supply(fx.Annotate(&DB{}, fx.ResultTags(`name:"replica"`))), PingModuleFor("primary"))
	require.ErrorContains(t, app.Err(), `*pgfx.DB[name="primary"]`)
}

func TestExternalPoolMonitorRejectsRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts int
		db, err := MakeDB(t.Context(), makeValidConfig(), WithBeforeConnect(func(context.Context, *pgx.ConnConfig) error { attempts++; return io.EOF }))
		require.NoError(t, err)
		defer db.Close()
		app := fx.New(fx.NopLogger, fx.Supply(db), PingModuleFor("", WithPingInterval(time.Second), WithPingTimeout(time.Second)))
		require.NoError(t, app.Err())
		time.Sleep(time.Second)
		synctest.Wait()
		require.Zero(t, attempts)
		require.NoError(t, app.Start(t.Context()))
		time.Sleep(time.Second)
		synctest.Wait()
		require.Positive(t, attempts)
		require.NoError(t, app.Stop(t.Context()))
		require.ErrorContains(t, app.Start(t.Context()), "ping monitor cannot be restarted")
	})
}

type heldPingAcquire struct {
	entered chan struct{}
	release chan struct{}
}

func (*heldPingAcquire) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (*heldPingAcquire) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
func (h *heldPingAcquire) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	close(h.entered)
	<-h.release
	return ctx
}
func (*heldPingAcquire) TraceAcquireEnd(context.Context, *pgxpool.Pool, pgxpool.TraceAcquireEndData) {
}

// Scenario: The Stop context limits how long shutdown waits for the monitor
// Given shutdown has canceled the monitor context and its goroutine is still running
// When the OnStop hook's context deadline expires
// Then errors.Is matches context.DeadlineExceeded
// And the subscriber exits after the goroutine finishes and the canceled check is never published
func TestPingMonitorStopDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracer := &heldPingAcquire{make(chan struct{}), make(chan struct{})}
		db, err := MakeDB(t.Context(), makeValidConfig(), WithTracer(tracer), WithBeforeConnect(func(context.Context, *pgx.ConnConfig) error { return io.EOF }))
		require.NoError(t, err)
		defer db.Close()
		var lifecycle capturedLifecycle
		var monitor *Ping
		app := fx.New(fx.NopLogger, fx.Supply(db), fx.Decorate(func(fx.Lifecycle) fx.Lifecycle { return &lifecycle }), PingModuleFor("", WithPingInterval(time.Second), WithPingTimeout(time.Second)), fx.Populate(&monitor))
		require.NoError(t, app.Err())
		require.Len(t, lifecycle.hooks, 1)
		hook := lifecycle.hooks[0]
		require.NoError(t, hook.OnStart(t.Context()))
		<-tracer.entered
		done := make(chan struct{})
		go func() {
			defer close(done)
			monitor.WatchAvailability(t.Context(), func(time.Time, time.Time) { t.Error("canceled check was published") })
		}()
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		err = hook.OnStop(ctx)
		close(tracer.release)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		<-done
	})
}

func TestServiceRestartAfterInterruptedStop(t *testing.T) {
	const childEnv = "PGFX_TEST_INTERRUPT_SERVICE_STOP"
	interrupted := os.Getenv(childEnv) == "1"
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	if !interrupted {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestServiceRestartAfterInterruptedStop$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("first service: %v\n%s", err, out)
		}
	}

	var monitor *Ping
	opts := []fx.Option{
		fx.NopLogger, fx.Supply(makeValidConfig()),
		MakeModule(WithBeforeConnect(func(context.Context, *pgx.ConnConfig) error { return io.EOF })),
		PingModuleFor("", WithPingInterval(10*time.Millisecond), WithPingTimeout(10*time.Millisecond)),
		fx.Populate(&monitor),
	}
	stopCtx, interrupt := context.WithCancel(ctx)
	defer interrupt()
	if interrupted {
		opts = append(opts, fx.Invoke(func(lc fx.Lifecycle) { lc.Append(fx.StopHook(interrupt)) }))
	}
	app := fx.New(opts...)
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	watchCtx, finish := context.WithCancel(ctx)
	defer finish()
	var observed bool
	monitor.WatchAvailability(watchCtx, func(since, at time.Time) { observed = !since.IsZero() && !at.Before(since); finish() })
	if !observed {
		t.Fatal("service did not observe its own pool failure")
	}
	err := app.Stop(stopCtx)
	if interrupted {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("interrupted stop: %v", err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	monitor.WatchAvailability(ctx, func(time.Time, time.Time) { t.Error("monitor published after stop") })
	if ctx.Err() != nil {
		t.Fatal("monitor did not close during graceful stop")
	}
}

func TestPingCheckDeadlineStartsFailureStreak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		monitor := makePing()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := pingOptions{interval: time.Second, timeout: time.Millisecond}
		go monitor.monitor(ctx, opts, func(checkCtx context.Context) error {
			<-checkCtx.Done()
			return checkCtx.Err()
		})
		monitor.WatchAvailability(ctx, func(since, at time.Time) {
			cancel()
			if since.IsZero() || since != at {
				t.Errorf("first timed-out check: since=%v at=%v", since, at)
			}
		})
	})
}
