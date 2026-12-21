package pgfx

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uchaloop/pgfx/internal/paging"
	"github.com/uchaloop/pgfx/page"
)

// Querier is the minimal surface needed by the fetch helpers. A pool, a
// connection and a transaction all satisfy it.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// Execer executes a statement on a pool, connection or transaction.
type Execer interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// Exec discards the command tag. Use the native Exec when the row count matters.
func Exec(
	ctx context.Context,
	db Execer,
	sql string,
	args ...any,
) error {
	if _, err := db.Exec(ctx, sql, args...); err != nil {
		return err
	}

	return nil
}

// ExecOne checks the command tag after execution. It returns [pgx.ErrNoRows]
// for zero affected rows and [pgx.ErrTooManyRows] for multiple rows.
// To undo a multi-row change, propagate the error from a transaction.
func ExecOne(
	ctx context.Context,
	db Execer,
	sql string,
	args ...any,
) error {
	tag, err := db.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}

	return checkOne(tag)
}

// FetchRow runs the query and decodes exactly one struct row into T. It reports
// [pgx.ErrNoRows] when the query yields no rows and [pgx.ErrTooManyRows] when it
// yields more than one. Discard the value on any error.
// For a scalar result use [FetchValue].
func FetchRow[T any](
	ctx context.Context,
	q Querier,
	sql string,
	args ...any,
) (T, error) {
	return collectOne(ctx, q, pgx.RowToStructByNameLax[T], sql, args...)
}

// FetchRows runs the query and decodes every row into a struct T. Columns map to
// struct fields by the `db:"..."` tag, falling back to the field name. For a
// single-column result use [FetchValues].
func FetchRows[T any](
	ctx context.Context,
	q Querier,
	sql string,
	args ...any,
) ([]T, error) {
	return collectRows(ctx, q, pgx.RowToStructByNameLax[T], sql, args...)
}

// FetchValue runs the query and decodes exactly one single-column row into a
// scalar T. It reports [pgx.ErrNoRows] when the query yields no rows and
// [pgx.ErrTooManyRows] when it yields more than one. Discard the value on any error.
// For a struct use [FetchRow].
func FetchValue[T any](
	ctx context.Context,
	q Querier,
	sql string,
	args ...any,
) (T, error) {
	return collectOne(ctx, q, pgx.RowTo[T], sql, args...)
}

// FetchValues runs the query and decodes a single-column result into a slice of
// scalar T (int64, string, uuid.UUID, ...). For struct rows use [FetchRows].
func FetchValues[T any](
	ctx context.Context,
	q Querier,
	sql string,
	args ...any,
) ([]T, error) {
	return collectRows(ctx, q, pgx.RowTo[T], sql, args...)
}

// FetchOptionalRow maps a single row like [FetchRow]. Only an empty successful
// query returns nil, nil. Multiple rows return [pgx.ErrTooManyRows].
func FetchOptionalRow[T any](
	ctx context.Context,
	q Querier,
	sql string,
	args ...any,
) (*T, error) {
	return collectOptional(ctx, q, pgx.RowToAddrOfStructByNameLax[T], sql, args...)
}

// FetchOptionalValue returns nil, nil for no row and [pgx.ErrTooManyRows] for
// multiple rows. Use a nullable T to distinguish SQL NULL from no row.
func FetchOptionalValue[T any](
	ctx context.Context,
	q Querier,
	sql string,
	args ...any,
) (*T, error) {
	return collectOptional(ctx, q, pgx.RowToAddrOf[T], sql, args...)
}

// FetchPage returns the rows, the total number of matches and an error.
// On failure it returns nil, zero and the error, discarding any partial rows.
// Rows map to T as in [FetchRows]. Supply a single query without a trailing
// semicolon, LIMIT or OFFSET. Pass filters as [pgx.NamedArgs].
// pgfx applies [pgx.StrictNamedArgs] rules.
// Missing or unused filter names fail. Bind nil explicitly for SQL NULL.
// Separate operators from named parameters with whitespace, for example
// vector @@ plainto_tsquery(@q). Positional placeholders can silently reuse
// filter or pagination values.
// Query tracers see one [pgx.QueryRewriter] argument containing the bound values.
// Include a fixed ORDER BY or omit it and use [page.Order.Spec] to append one.
//
// The final column must be a bigint named total, usually COUNT(*) OVER ().
// For distinct items, deduplicate before computing the window count.
// Counting all matches and skipping deep offsets can be expensive.
// More rows than the requested limit cause an error.
// An empty page has a non-nil list. When a positive offset yields no rows,
// FetchPage repeats the query with limit 1 and offset 0 to read the total.
// The second scan skips all other columns.
// Use [FetchPage] with pgx.Tx in a repeatable-read transaction if the two queries
// must see the same snapshot.
//
// Invalid bounds return [page.ErrBounds] and unknown sort keys return
// [page.ErrSort] before the query runs.
func FetchPage[T any](
	ctx context.Context,
	q Querier,
	sql string,
	args pgx.NamedArgs,
	spec page.Bounds,
) ([]T, int64, error) {
	query, err := paging.PreparePageQuery(ctx, sql, args, spec)
	if err != nil {
		return nil, 0, err
	}

	return paging.CollectPage[T](ctx, q, query, spec)
}

// FetchCursor returns rows, the next cursor and whether another page exists.
// Supply a seek predicate and a stable ORDER BY with a unique tie-breaker.
// Omit LIMIT, OFFSET and the trailing semicolon. Rows map to T as in [FetchRows].
// Pass filters as [pgx.NamedArgs]. pgfx applies [pgx.StrictNamedArgs] rules
// and rejects missing or unused names.
// Positional placeholders can silently reuse filter or pagination values.
// Query tracers see one [pgx.QueryRewriter] argument containing the bound values.
//
// FetchCursor reads one extra row. Only when that row exists does it call
// cursor on the last returned item. Otherwise the cursor is the zero value
// of C. An empty page has a non-nil slice. Errors discard partial results.
// A nonpositive limit or overflow of limit+1 returns [page.ErrBounds].
// A nil cursor function panics.
func FetchCursor[T, C any](
	ctx context.Context,
	q Querier,
	sql string,
	args pgx.NamedArgs,
	limit int64,
	cursor func(T) C,
) ([]T, C, bool, error) {
	sql, values, err := paging.PrepareCursorQuery(ctx, sql, args, limit, cursor)
	if err != nil {
		var zero C

		return nil, zero, false, err
	}

	return paging.CollectCursor(ctx, q, sql, values, limit, cursor)
}

func collectOne[T any](
	ctx context.Context,
	q Querier,
	scan pgx.RowToFunc[T],
	sql string,
	args ...any,
) (T, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		var zero T

		return zero, err
	}

	return pgx.CollectExactlyOneRow(rows, scan)
}

func collectRows[T any](
	ctx context.Context,
	q Querier,
	scan pgx.RowToFunc[T],
	sql string,
	args ...any,
) ([]T, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}

	return pgx.CollectRows(rows, scan)
}

func collectOptional[T any](
	ctx context.Context,
	q Querier,
	scan pgx.RowToFunc[*T],
	sql string,
	args ...any,
) (*T, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}

	return scanOptional(rows, scan)
}

// BeginValue runs fn in a transaction or, when db is a pgx.Tx, a savepoint.
// It returns the zero value on error. Releasing a savepoint leaves the outer
// transaction under the caller's control. Use tx for all callback queries.
func BeginValue[T any](
	ctx context.Context,
	db interface {
		Begin(context.Context) (pgx.Tx, error)
	},
	fn func(pgx.Tx) (T, error),
) (T, error) {
	var value T

	if err := pgx.BeginFunc(ctx, db, transactionCallback(&value, fn)); err != nil {
		var zero T

		return zero, err
	}

	return value, nil
}

// BeginTxValue returns the callback value only after commit succeeds.
// It returns the zero value on error. Use [pgx.BeginTxFunc] for an error-only callback.
func BeginTxValue[T any](
	ctx context.Context,
	db interface {
		BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
	},
	opts pgx.TxOptions,
	fn func(pgx.Tx) (T, error),
) (T, error) {
	var value T

	if err := pgx.BeginTxFunc(ctx, db, opts, transactionCallback(&value, fn)); err != nil {
		var zero T

		return zero, err
	}

	return value, nil
}

func transactionCallback[T any](value *T, fn func(pgx.Tx) (T, error)) func(pgx.Tx) error {
	return func(tx pgx.Tx) error {
		var err error

		if *value, err = fn(tx); err != nil {
			return err
		}

		return nil
	}
}

// QueueExecOne checks the affected row count like [ExecOne]. Propagate the
// Close error from an explicit transaction to roll back a multi-row change.
func QueueExecOne(batch *pgx.Batch, sql string, args ...any) {
	batch.Queue(sql, args...).Exec(checkOne)
}

// QueueRow queues exactly one struct row, mapped like [FetchRow].
// It panics before queuing the query if dst is nil.
func QueueRow[T any](
	batch *pgx.Batch,
	dst *T,
	sql string,
	args ...any,
) {
	queueOne(batch, dst, pgx.RowToStructByNameLax[T], sql, args...)
}

// QueueRows queues a list of structs. An empty result replaces dst with an empty slice.
// It panics before queuing the query if dst is nil.
func QueueRows[T any](
	batch *pgx.Batch,
	dst *[]T,
	sql string,
	args ...any,
) {
	queueRows(batch, dst, pgx.RowToStructByNameLax[T], sql, args...)
}

// QueueValue queues exactly one scalar value.
// It panics before queuing the query if dst is nil.
func QueueValue[T any](
	batch *pgx.Batch,
	dst *T,
	sql string,
	args ...any,
) {
	queueOne(batch, dst, pgx.RowTo[T], sql, args...)
}

// QueueValues queues a single column. An empty result replaces dst with an empty slice.
// It panics before queuing the query if dst is nil.
func QueueValues[T any](
	batch *pgx.Batch,
	dst *[]T,
	sql string,
	args ...any,
) {
	queueRows(batch, dst, pgx.RowTo[T], sql, args...)
}

// QueueOptionalRow queues at most one struct row and sets *dst to nil for no row.
// It panics before queuing the query if dst is nil.
func QueueOptionalRow[T any](
	batch *pgx.Batch,
	dst **T,
	sql string,
	args ...any,
) {
	queueOptional(batch, dst, pgx.RowToAddrOfStructByNameLax[T], sql, args...)
}

// QueueOptionalValue queues at most one scalar and sets *dst to nil for no row.
// It panics before queuing the query if dst is nil.
func QueueOptionalValue[T any](
	batch *pgx.Batch,
	dst **T,
	sql string,
	args ...any,
) {
	queueOptional(batch, dst, pgx.RowToAddrOf[T], sql, args...)
}

func requireDestination[T any](dst *T) {
	if dst == nil {
		panic("pgfx: nil batch destination")
	}
}

func queueOne[T any](
	batch *pgx.Batch,
	dst *T,
	scan pgx.RowToFunc[T],
	sql string,
	args ...any,
) {
	requireDestination(dst)
	batch.Queue(sql, args...).Query(func(rows pgx.Rows) error {
		value, err := pgx.CollectExactlyOneRow(rows, scan)
		if err != nil {
			return err
		}

		*dst = value

		return nil
	})
}

func queueRows[T any](
	batch *pgx.Batch,
	dst *[]T,
	scan pgx.RowToFunc[T],
	sql string,
	args ...any,
) {
	requireDestination(dst)
	batch.Queue(sql, args...).Query(func(rows pgx.Rows) error {
		value, err := pgx.CollectRows(rows, scan)
		if err != nil {
			return err
		}

		*dst = value

		return nil
	})
}

func queueOptional[T any](
	batch *pgx.Batch,
	dst **T,
	scan pgx.RowToFunc[*T],
	sql string,
	args ...any,
) {
	requireDestination(dst)
	batch.Queue(sql, args...).Query(func(rows pgx.Rows) error {
		value, err := scanOptional(rows, scan)
		if err != nil {
			return err
		}

		*dst = value

		return nil
	})
}

func checkOne(tag pgconn.CommandTag) error {
	switch tag.RowsAffected() {
	case 0:
		return pgx.ErrNoRows
	case 1:
		return nil
	default:
		return pgx.ErrTooManyRows
	}
}

func scanOptional[T any](rows pgx.Rows, scan pgx.RowToFunc[*T]) (*T, error) {
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}

	value, err := scan(rows)
	if err != nil {
		return nil, err
	}

	if rows.Next() {
		return nil, pgx.ErrTooManyRows
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return value, nil
}

// EscapeLike escapes backslash, percent and underscore for literal matching
// inside a LIKE or ILIKE pattern using PostgreSQL's default backslash escape.
// Add any intended wildcards after escaping and pass the pattern as a query
// parameter. This is not SQL quoting and does not escape SIMILAR TO or regex.
// It is not compatible with a different ESCAPE character or disabled escaping.
func EscapeLike(value string) string {
	return likeEscaper.Replace(value)
}
