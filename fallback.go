package pgfx

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx/internal/paging"
	"github.com/uchaloop/pgfx/page"
)

// ReadWithFallback tries pools in slice order, including repeated entries.
//
// Each attempt checks the pool's [Breaker] when enabled. The next pool is
// tried only if [IsUnavailable] reports an availability failure. Missing
// rows and statement errors stop the search. All attempts share the caller's
// deadline. Cancellation before an attempt or after a failure returns ctx.Err().
// Validate local input before the first attempt. Connection errors returned
// by a codec or the callback can trigger a retry even if no query was sent.
//
// Supply a non-nil context, callback and pool entries. An empty slice returns
// [ErrNoPool]. On failure the result is zero. A single failure is returned
// unchanged. Multiple failures are joined with pool names or positions.
//
// Use only repeatable reads without external side effects. Consume all rows
// before returning and start any transaction inside the callback. Replica
// data may lag. Never return live rows or transactions from an attempt.
func ReadWithFallback[T any](
	ctx context.Context,
	pools []*pgxpool.Pool,
	read func(context.Context, *pgxpool.Pool) (T, error),
) (T, error) {
	var zero T

	if len(pools) == 0 {
		return zero, ErrNoPool
	}

	if err := ctx.Err(); err != nil {
		return zero, err
	}

	var causes []error

	for i, db := range pools {
		value, isRetryAllowed, err := readPool(ctx, db, read, i+1 < len(pools))
		if err == nil {
			return value, nil
		}

		causes = append(causes, err)

		if errCtx := ctx.Err(); errCtx != nil {
			return zero, errCtx
		}

		if !isRetryAllowed {
			break
		}
	}

	if len(causes) == 1 {
		return zero, causes[0]
	}

	return zero, labelCauses(pools, causes)
}

// ReadWithFallback2 retries both results together and zeros both on failure.
// The same argument requirements as [ReadWithFallback] apply.
func ReadWithFallback2[A, B any](
	ctx context.Context,
	pools []*pgxpool.Pool,
	read func(context.Context, *pgxpool.Pool) (A, B, error),
) (A, B, error) {
	type pair struct {
		a A
		b B
	}

	v, err := ReadWithFallback(
		ctx,
		pools,
		func(ctx context.Context, p *pgxpool.Pool) (pair, error) {
			a, b, err := read(ctx, p)

			return pair{a: a, b: b}, err
		},
	)

	return v.a, v.b, err
}

// FetchRowsWithFallback runs [FetchRows] with the policy of [ReadWithFallback].
func FetchRowsWithFallback[T any](
	ctx context.Context,
	pools []*pgxpool.Pool,
	sql string,
	args ...any,
) ([]T, error) {
	return ReadWithFallback(
		ctx,
		pools,
		func(ctx context.Context, p *pgxpool.Pool) ([]T, error) {
			return FetchRows[T](ctx, p, sql, args...)
		},
	)
}

// FetchRowWithFallback runs [FetchRow] with the policy of [ReadWithFallback].
func FetchRowWithFallback[T any](
	ctx context.Context,
	pools []*pgxpool.Pool,
	sql string,
	args ...any,
) (T, error) {
	return ReadWithFallback(
		ctx,
		pools,
		func(ctx context.Context, p *pgxpool.Pool) (T, error) {
			return FetchRow[T](ctx, p, sql, args...)
		},
	)
}

// FetchValueWithFallback runs [FetchValue] with the policy of [ReadWithFallback].
func FetchValueWithFallback[T any](
	ctx context.Context,
	pools []*pgxpool.Pool,
	sql string,
	args ...any,
) (T, error) {
	return ReadWithFallback(
		ctx,
		pools,
		func(ctx context.Context, p *pgxpool.Pool) (T, error) {
			return FetchValue[T](ctx, p, sql, args...)
		},
	)
}

// FetchValuesWithFallback runs [FetchValues] with the policy of [ReadWithFallback].
func FetchValuesWithFallback[T any](
	ctx context.Context,
	pools []*pgxpool.Pool,
	sql string,
	args ...any,
) ([]T, error) {
	return ReadWithFallback(
		ctx,
		pools,
		func(ctx context.Context, p *pgxpool.Pool) ([]T, error) {
			return FetchValues[T](ctx, p, sql, args...)
		},
	)
}

// FetchOptionalRowWithFallback runs [FetchOptionalRow] with the policy of [ReadWithFallback].
func FetchOptionalRowWithFallback[T any](
	ctx context.Context,
	pools []*pgxpool.Pool,
	sql string,
	args ...any,
) (*T, error) {
	return ReadWithFallback(
		ctx,
		pools,
		func(ctx context.Context, p *pgxpool.Pool) (*T, error) {
			return FetchOptionalRow[T](ctx, p, sql, args...)
		},
	)
}

// FetchPageWithFallback prepares the query once, then applies [ReadWithFallback]
// to the entire [FetchPage] operation. Each attempt reads rows and total
// from the same pool. A retry starts both reads over.
func FetchPageWithFallback[T any](
	ctx context.Context,
	pools []*pgxpool.Pool,
	sql string,
	args pgx.NamedArgs,
	spec page.Bounds,
) ([]T, int64, error) {
	query, err := paging.PreparePageQuery(ctx, sql, args, spec)
	if err != nil {
		return nil, 0, err
	}

	return ReadWithFallback2(
		ctx,
		pools,
		func(ctx context.Context, p *pgxpool.Pool) ([]T, int64, error) {
			return paging.CollectPage[T](ctx, p, query, spec)
		},
	)
}

// FetchCursorWithFallback prepares the [FetchCursor] query once and uses
// [ReadWithFallback] to retry the entire page. Rows and the next cursor
// come from the same attempt. A lagging replica may report an early end
// when consecutive pages are read from different pools.
func FetchCursorWithFallback[T, C any](
	ctx context.Context,
	pools []*pgxpool.Pool,
	sql string,
	args pgx.NamedArgs,
	limit int64,
	cursor func(T) C,
) ([]T, C, bool, error) {
	type result struct {
		items  []T
		next   C
		isMore bool
	}

	sql, values, err := paging.PrepareCursorQuery(ctx, sql, args, limit, cursor)
	if err != nil {
		var zero C

		return nil, zero, false, err
	}

	v, err := ReadWithFallback(ctx, pools, func(ctx context.Context, db *pgxpool.Pool) (result, error) {
		items, next, isMore, err := paging.CollectCursor(ctx, db, sql, values, limit, cursor)

		return result{items: items, next: next, isMore: isMore}, err
	})

	return v.items, v.next, v.isMore, err
}

// FetchOptionalValueWithFallback runs [FetchOptionalValue] with the policy of [ReadWithFallback].
func FetchOptionalValueWithFallback[T any](
	ctx context.Context,
	pools []*pgxpool.Pool,
	sql string,
	args ...any,
) (*T, error) {
	return ReadWithFallback(
		ctx,
		pools,
		func(ctx context.Context, p *pgxpool.Pool) (*T, error) {
			return FetchOptionalValue[T](ctx, p, sql, args...)
		},
	)
}

func labelCauses(pools []*pgxpool.Pool, causes []error) error {
	counts := make(map[string]int, len(pools))

	for _, db := range pools {
		counts[Name(db)]++
	}

	for i, errCause := range causes {
		name := Name(pools[i])

		switch {
		case len(name) == 0:
			causes[i] = fmt.Errorf("read database %d of %d: %w", i+1, len(pools), errCause)
		case counts[name] > 1:
			causes[i] = fmt.Errorf("read %s (%d of %d): %w", name, i+1, len(pools), errCause)
		default:
			causes[i] = fmt.Errorf("read %s: %w", name, errCause)
		}
	}

	return errors.Join(causes...)
}

func readPool[T any](
	ctx context.Context,
	p *pgxpool.Pool,
	read func(context.Context, *pgxpool.Pool) (T, error),
	isNextAvailable bool,
) (T, bool, error) {
	var zero T

	breaker := BreakerFor(p)
	if breaker == nil || breaker.isAttemptActive(ctx) {
		value, err := read(ctx, p)
		if err != nil {
			return zero, isNextAvailable && ctx.Err() == nil && IsUnavailable(err), err
		}

		return value, false, nil
	}

	ctx, attempt, err := breaker.begin(ctx)
	if err != nil {
		return zero, isNextAvailable, err
	}

	defer attempt.Release()

	value, err := read(ctx, p)
	result, isUnavailable := classifyError(err)
	attempt.finish(result)

	return value, isNextAvailable && isUnavailable, err
}
