package shard

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/internal/paging"
	"github.com/uchaloop/pgfx/page"
)

// Exec runs [pgfx.Exec] on each destination selected by [Router.Write].
// The key is used only for routing. During migration the source and target
// commit independently. Check the per-shard results and use retry-safe SQL.
func Exec[K any](
	ctx context.Context,
	r *Router[K],
	key K,
	sql string,
	args ...any,
) ([]ShardResult, error) {
	return r.Write(ctx, key, func(ctx context.Context, db *pgxpool.Pool) error {
		return pgfx.Exec(ctx, db, sql, args...)
	})
}

// FetchRow runs [pgfx.FetchRow] on the source shard using [Read].
func FetchRow[T, K any](
	ctx context.Context,
	r *Router[K],
	key K,
	sql string,
	args ...any,
) (T, error) {
	return Read(ctx, r, key, func(ctx context.Context, db *pgxpool.Pool) (T, error) {
		return pgfx.FetchRow[T](ctx, db, sql, args...)
	})
}

// FetchRows runs [pgfx.FetchRows] on the source shard using [Read].
func FetchRows[T, K any](
	ctx context.Context,
	r *Router[K],
	key K,
	sql string,
	args ...any,
) ([]T, error) {
	return Read(ctx, r, key, func(ctx context.Context, db *pgxpool.Pool) ([]T, error) {
		return pgfx.FetchRows[T](ctx, db, sql, args...)
	})
}

// FetchValue runs [pgfx.FetchValue] on the source shard using [Read].
func FetchValue[T, K any](
	ctx context.Context,
	r *Router[K],
	key K,
	sql string,
	args ...any,
) (T, error) {
	return Read(ctx, r, key, func(ctx context.Context, db *pgxpool.Pool) (T, error) {
		return pgfx.FetchValue[T](ctx, db, sql, args...)
	})
}

// FetchValues runs [pgfx.FetchValues] on the source shard using [Read].
func FetchValues[T, K any](
	ctx context.Context,
	r *Router[K],
	key K,
	sql string,
	args ...any,
) ([]T, error) {
	return Read(ctx, r, key, func(ctx context.Context, db *pgxpool.Pool) ([]T, error) {
		return pgfx.FetchValues[T](ctx, db, sql, args...)
	})
}

// FetchOptionalRow runs [pgfx.FetchOptionalRow] on the source shard using [Read].
func FetchOptionalRow[T, K any](
	ctx context.Context,
	r *Router[K],
	key K,
	sql string,
	args ...any,
) (*T, error) {
	return Read(ctx, r, key, func(ctx context.Context, db *pgxpool.Pool) (*T, error) {
		return pgfx.FetchOptionalRow[T](ctx, db, sql, args...)
	})
}

// FetchOptionalValue runs [pgfx.FetchOptionalValue] on the source shard using [Read].
func FetchOptionalValue[T, K any](
	ctx context.Context,
	r *Router[K],
	key K,
	sql string,
	args ...any,
) (*T, error) {
	return Read(ctx, r, key, func(ctx context.Context, db *pgxpool.Pool) (*T, error) {
		return pgfx.FetchOptionalValue[T](ctx, db, sql, args...)
	})
}

// FetchPage runs [pgfx.FetchPage] using [Read]. Both the rows and the total
// cover only the source shard selected by key.
func FetchPage[T, K any](
	ctx context.Context,
	r *Router[K],
	key K,
	sql string,
	args pgx.NamedArgs,
	spec page.Bounds,
) ([]T, int64, error) {
	type result struct {
		items []T
		total int64
	}

	fetch := paging.LazyPage[T](sql, args, spec)
	v, err := Read(ctx, r, key, func(ctx context.Context, db *pgxpool.Pool) (result, error) {
		items, total, err := fetch(ctx, db)

		return result{items: items, total: total}, err
	})

	return v.items, v.total, err
}

// FetchCursor runs [pgfx.FetchCursor] using [Read]. Use the same routing key
// for every page. The cursor applies only to the selected source shard.
func FetchCursor[T, C, K any](
	ctx context.Context,
	r *Router[K],
	key K,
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

	fetch := paging.LazyCursor[T, C](sql, args, limit, cursor)
	v, err := Read(ctx, r, key, func(ctx context.Context, db *pgxpool.Pool) (result, error) {
		items, next, isMore, err := fetch(ctx, db)

		return result{items: items, next: next, isMore: isMore}, err
	})

	return v.items, v.next, v.isMore, err
}
