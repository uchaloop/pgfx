package pgfx

import (
	"context"
	"errors"
	"io"
	"math"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx/internal/paging"
	"github.com/uchaloop/pgfx/page"
)

type pageProbe queryProbe

type pageItem struct {
	ID int64 `db:"id"`
}

type pageRowsWithError struct {
	*fakeRows
	errFailure            error
	isScanFailureExpected bool
}

func (q pageProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if len(args) != 1 {
		return nil, errors.New("expected one pagination rewriter")
	}
	sql, values, err := args[0].(pgx.QueryRewriter).RewriteQuery(ctx, nil, sql, nil)
	if err != nil {
		return nil, err
	}

	return q(ctx, sql, values...)
}

func (r *pageRowsWithError) Next() bool {
	if r.index == 1 {
		if r.isScanFailureExpected {
			r.errScan = r.errFailure
		} else {
			r.err = r.errFailure
		}
	}

	return r.fakeRows.Next()
}

func TestCollectPage(t *testing.T) {
	args := pgx.NamedArgs{"tenant": "a"}
	var calls int

	rows := makeFakeRows([]string{"id", "total"}, []any{int64(1), int64(5)}, []any{int64(2), int64(5)})
	q := pageProbe(func(_ context.Context, _ string, gotArgs ...any) (pgx.Rows, error) {
		calls++
		require.Equal(t, []any{"a", int64(2), int64(0)}, gotArgs)

		return rows, nil
	})

	got, total, err := FetchPage[pageItem](t.Context(), q, "SELECT @tenant", args, page.Bounds{Limit: 2})
	require.NoError(t, err)
	require.EqualValues(t, 5, total)
	require.Equal(t, []pageItem{{ID: 1}, {ID: 2}}, got)

	require.EqualValues(t, 1, calls)
	require.Equal(t, pgx.NamedArgs{"tenant": "a"}, args)
	assert.True(t, rows.isClosed)
}

func TestCollectPagePastTheEnd(t *testing.T) {
	spec := page.Sortable[string]{"id": "id"}.WithTie("id").Spec(2, 10, "id", false)
	const sql = "SELECT id, total FROM items WHERE a = @tenant OR b = @tenant"
	const boundSQL = "SELECT id, total FROM items WHERE a = $1 OR b = $1\nORDER BY id ASC\nLIMIT $2 OFFSET $3"

	tests := []struct {
		name  string
		total int64
	}{
		{name: "past last row", total: 5},
		{name: "empty dataset", total: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			filters := pgx.NamedArgs{"tenant": "a"}
			want := [][]any{{"a", int64(2), int64(10)}, {"a", int64(1), int64(0)}}
			var (
				calls  int
				opened []*fakeRows
			)

			q := pageProbe(func(gotCtx context.Context, query string, args ...any) (pgx.Rows, error) {
				require.Same(t, ctx, gotCtx)
				require.Equal(t, boundSQL, query)
				require.Less(t, calls, len(want))
				require.Equal(t, want[calls], args)
				calls++
				rows := makeFakeRows([]string{"id", "total"})
				if calls == 2 && tt.total > 0 {
					rows.values = [][]any{{int64(1), tt.total}}
				}

				opened = append(opened, rows)

				return rows, nil
			})

			got, total, err := FetchPage[pageItem](ctx, q, sql, filters, spec)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Len(t, got, 0)
			require.Equal(t, tt.total, total)
			require.EqualValues(t, 2, calls)
			require.True(t, opened[0].isClosed)
			require.True(t, opened[1].isClosed)
			assert.Equal(t, pgx.NamedArgs{"tenant": "a"}, filters)
		})
	}
}

func TestCollectPageEmpty(t *testing.T) {
	var calls int

	q := pageProbe(func(context.Context, string, ...any) (pgx.Rows, error) {
		calls++

		return makeFakeRows([]string{"id", "total"}), nil
	})

	got, total, err := FetchPage[pageItem](t.Context(), q, "SELECT 1", nil, page.Bounds{Limit: 2})
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, got, 0)
	require.EqualValues(t, 0, total)
	assert.EqualValues(t, 1, calls)
}

func TestCollectPageRejectsBeforeQuery(t *testing.T) {
	q := pageProbe(func(context.Context, string, ...any) (pgx.Rows, error) {
		require.Fail(t, "unexpected Query")

		return nil, nil
	})
	selection := page.Sortable[string]{"id": "id"}.WithTie("id").Spec(1, 0, "id", false)
	const sql = "SELECT @filter"

	tests := []struct {
		name   string
		sql    string
		args   pgx.NamedArgs
		bounds page.Bounds
		want   string
	}{
		{
			name:   "fixed missing filter",
			sql:    "SELECT @filter",
			bounds: page.Bounds{Limit: 1},
			want:   "argument filter",
		},
		{
			name:   "unused filter",
			sql:    "SELECT 1",
			args:   pgx.NamedArgs{"extra": 1},
			bounds: page.Bounds{Limit: 1},
			want:   "argument extra",
		},
		{
			name:   "missing filter",
			sql:    sql,
			bounds: selection,
			want:   "argument filter",
		},
		{name: "zero limit", sql: "SELECT 1", want: page.ErrBounds.Error()},
		{
			name:   "negative offset",
			sql:    "SELECT 1",
			bounds: page.Bounds{Limit: 1, Offset: -1},
			want:   page.ErrBounds.Error(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := FetchPage[pageItem](t.Context(), q, tt.sql, tt.args, tt.bounds)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestCollectPageRequiresTotal(t *testing.T) {
	rows := makeFakeRows([]string{"id"}, []any{int64(1)})

	got, total, err := FetchPage[pageItem](
		t.Context(),
		fakeQuerier{rows: rows},
		"SELECT 1",
		nil,
		page.Bounds{Limit: 1},
	)
	require.Nil(t, got)
	require.EqualValues(t, 0, total)
	require.Error(t, err)
	require.Equal(t, "page query must end with a total column", err.Error())
	assert.True(t, rows.isClosed)
}

func TestCollectPageReturnsQueryError(t *testing.T) {
	errFailure := errors.New("page failure")
	for _, stage := range []string{"query", "metadata", "scan", "iteration", "second query"} {
		t.Run(stage, func(t *testing.T) {
			rows := makeFakeRows([]string{"id", "total"}, []any{int64(1), int64(2)}, []any{int64(2), int64(2)})
			var calls int

			q := pageProbe(func(context.Context, string, ...any) (pgx.Rows, error) {
				calls++
				switch stage {
				case "query":
					return nil, errFailure
				case "metadata":
					rows.fields = nil
					rows.err = errFailure
				case "scan", "iteration":
					return &pageRowsWithError{
						fakeRows:              rows,
						errFailure:            errFailure,
						isScanFailureExpected: stage == "scan",
					}, nil
				case "second query":
					if calls == 2 {
						return nil, errFailure
					}
					rows.values = nil
				}

				return rows, nil
			})

			got, total, err := FetchPage[pageItem](t.Context(), q, "SELECT 1", nil, page.Bounds{Limit: 2, Offset: 2})
			require.ErrorIs(t, err, errFailure)
			require.Nil(t, got)
			require.EqualValues(t, 0, total)
			wantCalls := 1
			if stage == "second query" {
				wantCalls = 2
			}

			require.Equal(t, wantCalls, calls)
			if stage != "query" {
				assert.True(t, rows.isClosed)
			}
		})
	}
}

func TestTotalRowHidesTotal(t *testing.T) {
	rows := makeFakeRows([]string{"id", "total"}, []any{int64(3), int64(9)})
	items, total, err := FetchPage[pageItem](t.Context(), fakeQuerier{rows: rows}, "SELECT", nil, page.Bounds{Limit: 1})
	require.NoError(t, err)
	require.Equal(t, []pageItem{{ID: 3}}, items)
	assert.EqualValues(t, 9, total)
}

func TestInvalidPageSpecs(t *testing.T) {
	for _, spec := range []page.Bounds{{}, {Limit: -1}, {Limit: 1, Offset: -1}} {
		_, _, err := FetchPage[pageItem](t.Context(), nil, "", nil, spec)
		assert.ErrorIs(t, err, page.ErrBounds)
	}
}

func TestPageRejectsExcessRows(t *testing.T) {
	rows := makeFakeRows([]string{"id", "total"}, []any{int64(1), int64(2)}, []any{int64(2), int64(2)})
	result, total, err := FetchPage[pageItem](
		t.Context(),
		fakeQuerier{rows: rows},
		"SELECT 1",
		nil,
		page.Bounds{Limit: 1},
	)
	require.Error(t, err)
	require.Nil(t, result)
	require.EqualValues(t, 0, total)
	assert.True(t, rows.isClosed)
}

func TestOrderRejectedBeforeQuery(t *testing.T) {
	pagination := page.Sortable[string]{"price": "p.price"}.WithTie("p.id")
	unknown := pagination.Spec(5, 0, "Price", false)
	tests := []struct {
		spec        page.Bounds
		errExpected error
	}{
		{spec: unknown, errExpected: page.ErrSort},
		{spec: pagination.Spec(0, 0, "price", true), errExpected: page.ErrBounds},
		{spec: pagination.Spec(3, -1, "price", true), errExpected: page.ErrBounds},
	}

	for _, tt := range tests {
		_, _, err := FetchPage[pageItem](
			t.Context(),
			nil,
			"SELECT id, COUNT(*) OVER () AS total FROM products p",
			nil,
			tt.spec,
		)
		assert.ErrorIs(t, err, tt.errExpected)
	}
}

func TestPageNamedFilters(t *testing.T) {
	const base = "SELECT @limit, @offset, @order, @order, '@literal' ORDER BY id -- fixed"

	q := pageProbe(func(_ context.Context, sql string, values ...any) (pgx.Rows, error) {
		const want = "SELECT $1, $2, $3, $3, '@literal' ORDER BY id -- fixed\nLIMIT $4 OFFSET $5"

		require.Equal(t, want, sql)
		require.Equal(t, []any{1, 2, nil, int64(10), int64(0)}, values)

		return makeFakeRows([]string{"id", "total"}), nil
	})
	if _, _, err := FetchPage[pageItem](
		t.Context(),
		q,
		base,
		pgx.NamedArgs{"limit": 1, "offset": 2, "order": nil},
		page.Bounds{Limit: 10},
	); err != nil {
		require.NoError(t, err)
	}
}

func TestPageRetryRestoresBounds(t *testing.T) {
	ctx := t.Context()
	bounds := page.Bounds{Limit: 10, Offset: 30}
	query, err := paging.PreparePageQuery(
		ctx,
		"SELECT id, total FROM items WHERE tenant = @tenant ORDER BY id",
		pgx.NamedArgs{"tenant": 7},
		bounds,
	)
	require.NoError(t, err)
	first, second := new(pgxpool.Pool), new(pgxpool.Pool)
	var calls int

	items, total, err := ReadWithFallback2(
		ctx,
		[]*pgxpool.Pool{first, second},
		func(ctx context.Context, p *pgxpool.Pool) ([]pageItem, int64, error) {
			q := pageProbe(func(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
				calls++
				require.Equal(t, "SELECT id, total FROM items WHERE tenant = $1 ORDER BY id\nLIMIT $2 OFFSET $3", sql)
				if calls == 2 {
					require.Same(t, first, p)
					require.Equal(t, []any{7, int64(1), int64(0)}, args)

					return nil, io.EOF
				}

				require.Equal(t, []any{7, int64(10), int64(30)}, args)
				if calls == 1 {
					require.Same(t, first, p)

					return makeFakeRows([]string{"id", "total"}), nil
				}

				require.Same(t, second, p)

				return makeFakeRows([]string{"id", "total"}, []any{int64(31), int64(31)}), nil
			})

			return paging.CollectPage[pageItem](ctx, q, query, bounds)
		},
	)
	require.NoError(t, err)
	require.Equal(t, 3, calls)
	require.Equal(t, []pageItem{{ID: 31}}, items)
	require.Equal(t, int64(31), total)
}

func TestFetchCursor(t *testing.T) {
	const query = "SELECT id FROM items WHERE id > @after ORDER BY id"

	tests := []struct {
		name  string
		count int
		want  []pageItem
	}{
		{"empty", 0, []pageItem{}},
		{"partial", 1, []pageItem{{-1}}},
		{"exact", 2, []pageItem{{-1}, {0}}},
		{"more", 3, []pageItem{{-1}, {0}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := pgx.NamedArgs{"after": int64(-2)}
			rows := makeFakeRows([]string{"id"}, []any{int64(-1)}, []any{int64(0)}, []any{int64(1)})
			rows.values = rows.values[:tt.count]
			q := pageProbe(func(ctx context.Context, sql string, values ...any) (pgx.Rows, error) {
				assert.Same(t, t.Context(), ctx)
				assert.Equal(t, "SELECT id FROM items WHERE id > $1 ORDER BY id\nLIMIT $2", sql)
				assert.Equal(t, []any{int64(-2), int64(3)}, values)

				return rows, nil
			})
			var calls int

			list, next, more, err := FetchCursor(t.Context(), q, query, args, 2, func(item pageItem) int64 {
				calls++
				assert.Equal(t, tt.want[1], item)

				return item.ID
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, list)
			assert.Zero(t, next)
			assert.Equal(t, tt.count > 2, more)
			assert.Equal(t, pgx.NamedArgs{"after": int64(-2)}, args)
			assert.True(t, rows.isClosed)
			if tt.count > 2 {
				assert.Equal(t, 1, calls)
				assert.Equal(t, 2, cap(list))
			} else {
				assert.Zero(t, calls)
			}
		})
	}
}

func TestFetchCursorInvalidInput(t *testing.T) {
	cursor := func(item pageItem) int64 { return item.ID }
	for _, limit := range []int64{-1, 0, math.MaxInt64} {
		list, next, more, err := FetchCursor(t.Context(), nil, "", nil, limit, cursor)
		require.ErrorIs(t, err, page.ErrBounds)
		assert.Nil(t, list)
		assert.Zero(t, next)
		assert.False(t, more)
	}
	for _, args := range []pgx.NamedArgs{nil, {"id": 1, "unused": 2}} {
		_, _, _, err := FetchCursor(t.Context(), nil, "SELECT @id AS id", args, 1, cursor)
		require.Error(t, err)
	}
	assert.Panics(t, func() {
		FetchCursor[pageItem, int64](t.Context(), nil, "", nil, 1, nil)
	})
}

func TestFetchCursorErrors(t *testing.T) {
	failure := errors.New("cursor failure")
	for _, stage := range []string{"query", "scan", "iteration"} {
		t.Run(stage, func(t *testing.T) {
			rows := makeFakeRows([]string{"id"}, []any{int64(1)}, []any{int64(2)})
			q := pageProbe(func(context.Context, string, ...any) (pgx.Rows, error) {
				if stage == "query" {
					return nil, failure
				}

				return &pageRowsWithError{
					fakeRows:              rows,
					errFailure:            failure,
					isScanFailureExpected: stage == "scan",
				}, nil
			})
			list, next, more, err := FetchCursor(t.Context(), q, "SELECT id FROM items", nil, 1, func(pageItem) int64 {
				t.Fatal("unexpected cursor call")

				return 0
			})
			require.ErrorIs(t, err, failure)
			assert.Nil(t, list)
			assert.Zero(t, next)
			assert.False(t, more)
			if stage != "query" {
				assert.True(t, rows.isClosed)
			}
		})
	}
}

func TestPageCapacity(t *testing.T) {
	tests := []struct {
		name          string
		total, offset int64
		want          int
	}{
		{"last page", 100, 90, 10},
		{"large count", math.MaxInt64, 0, 1000},
		{"negative count", math.MinInt64, 1, 1000},
		{"inconsistent count", 1, 0, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := makeFakeRows([]string{"id", "total"}, []any{int64(1), tt.total}, []any{int64(2), tt.total})
			bounds := page.Bounds{Limit: 2000, Offset: tt.offset}
			list, total, err := FetchPage[pageItem](t.Context(), fakeQuerier{rows: rows}, "SELECT", nil, bounds)
			require.NoError(t, err)
			require.Equal(t, tt.total, total)
			require.Equal(t, []pageItem{{ID: 1}, {ID: 2}}, list)
			if tt.want == 2 {
				require.GreaterOrEqual(t, cap(list), tt.want)

				return
			}
			require.Equal(t, tt.want, cap(list))
		})
	}
}

func TestPaginationEmptyCapacity(t *testing.T) {
	ctx := t.Context()
	rows := makeFakeRows([]string{"id", "total"})
	list, _, err := FetchPage[pageItem](ctx, fakeQuerier{rows: rows}, "SELECT", nil, page.Bounds{Limit: 1000})
	require.NoError(t, err)
	require.NotNil(t, list)
	require.Zero(t, cap(list))

	cursor := func(item pageItem) int64 { return item.ID }
	list, _, _, err = FetchCursor(ctx, fakeQuerier{rows: makeFakeRows([]string{"id"})}, "SELECT", nil, 1000, cursor)
	require.NoError(t, err)
	require.NotNil(t, list)
	require.Zero(t, cap(list))
}

func TestPageCountScan(t *testing.T) {
	for _, stage := range []string{"skip", "missing", "extra", "scan", "iteration"} {
		t.Run(stage, func(t *testing.T) {
			rows := makeFakeRows([]string{"id", "total"}, []any{"unused", int64(7)})
			failure := errors.New("count failure")
			var calls int

			q := pageProbe(func(context.Context, string, ...any) (pgx.Rows, error) {
				calls++
				if calls == 1 {
					return makeFakeRows([]string{"id", "total"}), nil
				}
				switch stage {
				case "missing":
					rows.fields = nil
				case "extra":
					rows.values = append(rows.values, rows.values[0])
				case "scan":
					rows.errScan = failure
				case "iteration":
					return &pageRowsWithError{fakeRows: rows, errFailure: failure}, nil
				}

				return rows, nil
			})
			list, total, err := FetchPage[pageItem](t.Context(), q, "SELECT", nil, page.Bounds{Limit: 2, Offset: 10})
			require.Equal(t, 2, calls)
			require.True(t, rows.isClosed)
			if stage == "skip" {
				require.NoError(t, err)
				require.Equal(t, []pageItem{}, list)
				require.EqualValues(t, 7, total)

				return
			}
			require.Error(t, err)
			if stage == "scan" || stage == "iteration" {
				require.ErrorIs(t, err, failure)
			}
			require.Nil(t, list)
			require.Zero(t, total)
		})
	}
}
