package pgfx

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type breakerState uint8

const (
	stateClosed breakerState = iota
	stateOpen
)

type outcome uint8

const (
	outcomeNeutral outcome = iota
	outcomeFailure
	outcomeSuccess
)

// Breaker is a circuit breaker shared by all connections in an Fx pool.
// Configure it with Config.Breaker and access it with [BreakerFor].
//
// An operation asks for a permit with Attempt and reports its outcome with
// Done or Release. Failures (unavailability, timeouts, SQLSTATE 57014) count;
// a server answer, including an SQL error, resets the count; cancellation and
// application errors are neutral. Local errors that [IsUnavailable] classifies
// as connection failures also count. Queries that do not run inside an Attempt
// are counted command by command through the connection's tracer, so a
// transaction should run inside an Attempt to count as one operation.
//
// For joined errors, cancellation takes precedence and leaves the count
// unchanged. Otherwise any failure increments the count. In the absence
// of failures, a server response resets it. Other errors are neutral.
//
// An open breaker does not block queries issued directly through the pool: callers
// check Attempt first. While half-open, only the probe's owner decides the
// next state.
type Breaker struct {
	cfg BreakerConfig
	now func() time.Time

	mu         sync.Mutex
	state      breakerState
	failures   int
	generation uint64
	openedAt   time.Time
	probe      *Attempt
	probeAt    time.Time
}

// Attempt is the permit of one operation. Its first Done or Release ends it;
// later calls do nothing.
type Attempt struct {
	breaker    *Breaker
	generation uint64
	isNested   bool
	isFinished atomic.Bool
}

type attemptKey struct {
	breaker *Breaker
}

type stateTracer struct {
	breaker *Breaker
}

type traceKey struct {
	breaker *Breaker
}

type traceDecision struct {
	generation   uint64
	isSuppressed bool
	isEnded      atomic.Bool
}

func makeBreaker(cfg BreakerConfig) *Breaker {
	if cfg.Failures == 0 {
		return nil
	}

	return &Breaker{cfg: cfg, now: time.Now}
}

// Attempt returns a permit for one operation, or ErrBreakerOpen.
//
// A closed breaker always grants. An open breaker refuses until OpenFor has
// passed; then it grants one probe at a time, and a probe that is not
// finished within OpenFor is replaced by a new one.
//
// The returned context marks this breaker's operation while it is unfinished:
// the connection's tracer does not count queries started with it, and an
// Attempt with that context on the same breaker is nested - it gets no probe
// and its Done does nothing, because the outer operation reports the outcome.
// After Done or Release the mark is inert.
//
// Done(nil) means the operation really used the database: validate input and
// return early before Attempt, and finish queries and transactions before
// calling Done.
//
// A nil Breaker (disabled) grants every Attempt and records nothing.
func (b *Breaker) Attempt(ctx context.Context) (context.Context, *Attempt, error) {
	if b == nil || b.hasActiveAttempt(ctx) {
		return ctx, &Attempt{isNested: true}, nil
	}

	return b.begin(ctx)
}

func (b *Breaker) begin(ctx context.Context) (context.Context, *Attempt, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	attempt := &Attempt{breaker: b, generation: b.generation}

	if b.state == stateOpen {
		now := b.now()

		if now.Before(b.openedAt.Add(b.cfg.OpenFor)) {
			return ctx, nil, ErrBreakerOpen
		}

		if b.probe != nil && now.Before(b.probeAt.Add(b.cfg.OpenFor)) {
			return ctx, nil, ErrBreakerOpen
		}

		b.probe, b.probeAt = attempt, now
	}

	return context.WithValue(ctx, attemptKey{breaker: b}, attempt), attempt, nil
}

// Done ends the operation with its result: a failure counts towards opening,
// a server answer (nil or an SQL error) is a success, and cancellation or an
// application error is neutral. Only the first Done or Release counts.
func (a *Attempt) Done(err error) {
	if a == nil || a.isNested || a.isFinished.Load() {
		return
	}

	result, _ := classifyError(err)
	a.finish(result)
}

// Release ends the operation without a verdict, for example after a panic.
// It frees a held probe permit and leaves the failure count unchanged.
func (a *Attempt) Release() {
	if a == nil || a.isFinished.Load() {
		return
	}
	a.finish(outcomeNeutral)
}

func (a *Attempt) finish(result outcome) {
	if a == nil || a.isNested || !a.isFinished.CompareAndSwap(false, true) {
		return
	}

	a.breaker.settle(a, result)
}

func (b *Breaker) settle(attempt *Attempt, result outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state == stateOpen {
		if b.probe != attempt {
			return
		}

		b.probe = nil

		switch result {
		case outcomeFailure:
			b.open()
		case outcomeSuccess:
			b.close()
		}

		return
	}

	if attempt.generation == b.generation {
		b.count(result)
	}
}

func (b *Breaker) record(generation uint64, result outcome) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.state == stateClosed && generation == b.generation {
		b.count(result)
	}
}

func (b *Breaker) currentGeneration() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.generation
}

func (b *Breaker) hasActiveAttempt(ctx context.Context) bool {
	attempt, ok := ctx.Value(attemptKey{breaker: b}).(*Attempt)

	return ok && !attempt.isFinished.Load()
}

func (b *Breaker) count(result outcome) {
	switch result {
	case outcomeFailure:
		b.failures++

		if b.failures >= b.cfg.Failures {
			b.open()
		}
	case outcomeSuccess:
		b.failures = 0
	}
}

func (b *Breaker) open() {
	b.state = stateOpen
	b.openedAt = b.now()
	b.failures = 0
	b.generation++
	b.probe = nil
}

func (b *Breaker) close() {
	b.state = stateClosed
	b.failures = 0
	b.generation++
}

func (t stateTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return t.start(ctx)
}

func (t stateTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	t.end(ctx, data.Err, false)
}

func (t stateTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return t.start(ctx)
}

func (stateTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

// TraceBatchEnd counts once: pgx calls it after an early SendBatch error and
// again from BatchResults.Close.
func (t stateTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	t.end(ctx, data.Err, false)
}

func (t stateTracer) TraceCopyFromStart(
	ctx context.Context,
	_ *pgx.Conn,
	_ pgx.TraceCopyFromStartData,
) context.Context {
	return t.start(ctx)
}

func (t stateTracer) TraceCopyFromEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceCopyFromEndData) {
	t.end(ctx, data.Err, false)
}

func (t stateTracer) TraceAcquireStart(
	ctx context.Context,
	_ *pgxpool.Pool,
	_ pgxpool.TraceAcquireStartData,
) context.Context {
	return t.start(ctx)
}

// TraceAcquireEnd counts only failures: a successful acquisition says nothing
// about the operation that follows.
func (t stateTracer) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	t.end(ctx, data.Err, true)
}

func (t stateTracer) start(ctx context.Context) context.Context {
	breaker := t.breaker

	decision := &traceDecision{isSuppressed: breaker.hasActiveAttempt(ctx)}
	if !decision.isSuppressed {
		decision.generation = breaker.currentGeneration()
	}

	return context.WithValue(ctx, traceKey{breaker: breaker}, decision)
}

func (t stateTracer) end(ctx context.Context, err error, isFailureOnly bool) {
	breaker := t.breaker

	decision, ok := ctx.Value(traceKey{breaker: breaker}).(*traceDecision)
	if !ok || decision.isSuppressed || !decision.isEnded.CompareAndSwap(false, true) {
		return
	}

	result, _ := classifyError(err)
	if result == outcomeNeutral || (isFailureOnly && result != outcomeFailure) {
		return
	}

	breaker.record(decision.generation, result)
}
