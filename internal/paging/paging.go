// Package paging prepares and executes paginated queries for pgfx and shard.
package paging

import (
	"context"
	"errors"
	"math"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uchaloop/pgfx/page"
)

var (
	_ pgx.QueryRewriter  = queryArgs(nil)
	_ pgx.CollectableRow = (*totalRow)(nil)
)

// Querier runs a single query on a pool, connection or transaction.
type Querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

const pageCapacity = 1000

type queryArgs []any

// PageQuery holds rewritten SQL and mutable arguments for sequential attempts.
type PageQuery struct {
	sql    string
	values queryArgs
	args   []any
}

type totalRow struct {
	pgx.CollectableRow
	total int64
	dest  []any
}

// PrepareCursorQuery rewrites filters and adds the lookahead limit.
func PrepareCursorQuery[T, C any](
	ctx context.Context,
	sql string,
	args pgx.NamedArgs,
	limit int64,
	cursor func(T) C,
) (string, []any, error) {
	if cursor == nil {
		panic("pgfx: FetchCursor requires a cursor function")
	}
	if limit <= 0 || limit == math.MaxInt64 {
		return "", nil, page.ErrBounds
	}

	sql, values, err := pgx.StrictNamedArgs(args).RewriteQuery(ctx, nil, sql, nil)
	if err != nil {
		return "", nil, err
	}

	sql += "\nLIMIT $" + strconv.Itoa(len(values)+1)
	values = append(values, limit+1)

	return sql, []any{queryArgs(values)}, nil
}

// CollectCursor reads up to one extra row to detect a following page.
func CollectCursor[T, C any](
	ctx context.Context,
	q Querier,
	sql string,
	values []any,
	limit int64,
	cursor func(T) C,
) ([]T, C, bool, error) {
	var zero C

	rows, err := q.Query(ctx, sql, values...)
	if err != nil {
		return nil, zero, false, err
	}

	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, zero, false, err
		}

		return []T{}, zero, false, nil
	}

	first, err := pgx.RowToStructByNameLax[T](rows)
	if err != nil {
		return nil, zero, false, err
	}

	items := make([]T, 1, min(limit+1, pageCapacity+1))
	items[0] = first
	items, err = pgx.AppendRows(items, rows, pgx.RowToStructByNameLax[T])
	if err != nil {
		return nil, zero, false, err
	}
	if int64(len(items)) <= limit {
		return items, zero, false, nil
	}

	clear(items[limit:])
	items = items[:limit:limit]

	return items, cursor(items[limit-1]), true, nil
}

func (args queryArgs) RewriteQuery(_ context.Context, _ *pgx.Conn, sql string, _ []any) (string, []any, error) {
	return sql, args, nil
}

// PreparePageQuery rewrites filters and appends ordering, limit and offset.
// StrictNamedArgs does not need a connection.
func PreparePageQuery(
	ctx context.Context,
	sql string,
	args pgx.NamedArgs,
	bounds page.Bounds,
) (PageQuery, error) {
	order, err := bounds.OrderBy()
	if err != nil {
		return PageQuery{}, err
	}

	sql, filters, err := pgx.StrictNamedArgs(args).RewriteQuery(ctx, nil, sql, nil)
	if err != nil {
		return PageQuery{}, err
	}

	prefix := ""
	if len(order) != 0 {
		prefix = "\nORDER BY "
	}

	n := len(filters)
	sql += prefix + order + "\nLIMIT $" + strconv.Itoa(n+1) + " OFFSET $" + strconv.Itoa(n+2)

	values := queryArgs(append(filters, nil, nil))

	return PageQuery{sql: sql, values: values, args: []any{values}}, nil
}

func (query PageQuery) rows(ctx context.Context, q Querier, limit, offset int64) (pgx.Rows, error) {
	n := len(query.values)
	query.values[n-2], query.values[n-1] = limit, offset
	rows, err := q.Query(ctx, query.sql, query.args...)
	if err != nil {
		return nil, err
	}

	fields := rows.FieldDescriptions()
	if len(fields) == 0 || fields[len(fields)-1].Name != "total" {
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}

		return nil, errors.New("page query must end with a total column")
	}

	return rows, nil
}

// CollectPage reads a page and retries the count for an offset past the end.
func CollectPage[T any](ctx context.Context, q Querier, query PageQuery, b page.Bounds) ([]T, int64, error) {
	rows, err := query.rows(ctx, q, b.Limit, b.Offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
		if b.Offset == 0 {
			return []T{}, 0, nil
		}

		total, err := query.fetchTotal(ctx, q)
		if err != nil {
			return nil, 0, err
		}

		return []T{}, total, nil
	}

	row := &totalRow{CollectableRow: rows, dest: make([]any, 0, len(rows.FieldDescriptions()))}
	var list []T

	for {
		if int64(len(list)) >= b.Limit {
			return nil, 0, errors.New("page query returned more rows than requested")
		}

		item, err := pgx.RowToStructByNameLax[T](row)
		if err != nil {
			return nil, 0, err
		}

		if list == nil {
			capacity := min(b.Limit, pageCapacity)
			if row.total > b.Offset {
				capacity = min(capacity, row.total-b.Offset)
			}

			list = make([]T, 0, capacity)
		}

		list = append(list, item)
		if !rows.Next() {
			break
		}
	}

	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	return list, row.total, nil
}

func (query PageQuery) fetchTotal(ctx context.Context, q Querier) (int64, error) {
	rows, err := query.rows(ctx, q, 1, 0)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return 0, err
		}

		return 0, nil
	}

	var total int64

	dest := make([]any, len(rows.FieldDescriptions()))
	dest[len(dest)-1] = &total
	if err := rows.Scan(dest...); err != nil {
		return 0, err
	}
	if rows.Next() {
		return 0, errors.New("page query returned more rows than requested")
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}

	return total, nil
}

func (r *totalRow) FieldDescriptions() []pgconn.FieldDescription {
	fields := r.CollectableRow.FieldDescriptions()

	return fields[:len(fields)-1]
}

func (r *totalRow) Scan(dest ...any) error {
	r.dest = append(r.dest[:0], dest...)
	r.dest = append(r.dest, &r.total)

	return r.CollectableRow.Scan(r.dest...)
}

// LazyPage prepares a page on the first admitted attempt and reuses it sequentially.
func LazyPage[T any](
	sql string,
	args pgx.NamedArgs,
	spec page.Bounds,
) func(context.Context, Querier) ([]T, int64, error) {
	var query PageQuery

	return func(ctx context.Context, db Querier) ([]T, int64, error) {
		if query.values == nil {
			var err error

			query, err = PreparePageQuery(ctx, sql, args, spec)
			if err != nil {
				return nil, 0, err
			}
		}

		return CollectPage[T](ctx, db, query, spec)
	}
}

// LazyCursor prepares a cursor on the first admitted attempt and reuses it sequentially.
func LazyCursor[T, C any](
	sql string,
	args pgx.NamedArgs,
	limit int64,
	cursor func(T) C,
) func(context.Context, Querier) ([]T, C, bool, error) {
	var values []any

	return func(ctx context.Context, db Querier) ([]T, C, bool, error) {
		if values == nil {
			var err error

			sql, values, err = PrepareCursorQuery(ctx, sql, args, limit, cursor)
			if err != nil {
				var zero C

				return nil, zero, false, err
			}
		}

		return CollectCursor(ctx, db, sql, values, limit, cursor)
	}
}
