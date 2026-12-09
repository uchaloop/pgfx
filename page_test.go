package pgfx

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/uchaloop/pgfx/page"
)

type pageItem struct {
	ID int64 `db:"id"`
}

func TestCollectPage(t *testing.T) {
	ctx := context.Background()
	args := pgx.NamedArgs{"tenant": "a"}
	calls := 0
	rows := makeFakeRows([]string{"id", "total"}, []any{int64(1), int64(5)}, []any{int64(2), int64(5)})
	q := queryProbe(func(_ context.Context, _ string, gotArgs ...any) (pgx.Rows, error) {
		calls++
		want := pgx.NamedArgs{"tenant": "a", "limit": int64(2), "offset": int64(0)}
		if len(gotArgs) != 1 || !reflect.DeepEqual(gotArgs[0], want) {
			t.Fatalf("args = %v", gotArgs)
		}

		return rows, nil
	})

	got, err := collectPage[pageItem](ctx, q, "select @limit, @offset", args, &page.Bounds{Limit: 2})
	if err != nil || !reflect.DeepEqual(got, page.Result[pageItem]{List: []pageItem{{ID: 1}, {ID: 2}}, Total: 5}) {
		t.Fatalf("got %+v, %v", got, err)
	}

	if calls != 1 || !reflect.DeepEqual(args, pgx.NamedArgs{"tenant": "a"}) || !rows.isClosed {
		t.Fatalf("args = %v, closed = %v", args, rows.isClosed)
	}
}

func TestCollectPagePastTheEnd(t *testing.T) {
	limits, err := page.MakeLimits(1, 10, 2)
	if err != nil {
		t.Fatal(err)
	}
	pager, err := page.MakePager(limits, page.SortConfig{Tie: "id"})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := pager.Resolve(6, 2, nil)
	if err != nil {
		t.Fatal(err)
	}

	const sql = "select id, total from items where a=@tenant or b=@tenant order by @order limit @limit offset @offset"
	const boundSQL = "select id, total from items where a=$3 or b=$3 order by id ASC limit $1 offset $2"

	for _, tc := range []struct {
		name  string
		total int64
	}{
		{"past last row", 5}, {"empty dataset", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			filters := pgx.NamedArgs{"tenant": "a"}
			want := [][]any{{int64(2), int64(10), "a"}, {int64(1), int64(0), "a"}}
			var calls int
			var opened []*fakeRows
			q := queryProbe(func(gotCtx context.Context, query string, args ...any) (pgx.Rows, error) {
				if gotCtx != ctx || query != boundSQL || calls >= len(want) || !reflect.DeepEqual(args, want[calls]) {
					t.Fatalf("call %d: query %q, args %v", calls+1, query, args)
				}
				calls++
				rows := makeFakeRows([]string{"id", "total"})
				if calls == 2 && tc.total > 0 {
					rows.values = [][]any{{int64(1), tc.total}}
				}
				opened = append(opened, rows)
				return rows, nil
			})

			got, err := collectPage[pageItem](ctx, q, sql, filters, &spec)
			if err != nil || got.List == nil || len(got.List) != 0 || got.Total != tc.total || calls != 2 {
				t.Fatalf("result=%+v err=%v calls=%d", got, err, calls)
			}
			if !opened[0].isClosed || !opened[1].isClosed || !reflect.DeepEqual(filters, pgx.NamedArgs{"tenant": "a"}) {
				t.Fatal("rows left open or filter arguments modified")
			}
		})
	}
}

func TestCollectPageEmpty(t *testing.T) {
	calls := 0
	q := queryProbe(func(context.Context, string, ...any) (pgx.Rows, error) {
		calls++

		return makeFakeRows([]string{"id", "total"}), nil
	})

	got, err := collectPage[pageItem](context.Background(), q, "select @limit, @offset", nil, page.Bounds{Limit: 2})
	if err != nil || got.List == nil || len(got.List) != 0 || got.Total != 0 || calls != 1 {
		t.Fatalf("got %+v, %v, calls = %d", got, err, calls)
	}
}

func TestCollectPageRejectsBeforeQuery(t *testing.T) {
	q := queryProbe(func(context.Context, string, ...any) (pgx.Rows, error) {
		t.Fatal("unexpected Query")
		return nil, nil
	})
	limits, err := page.MakeLimits(1, 2, 1)
	if err != nil {
		t.Fatal(err)
	}
	pager, err := page.MakePager(limits, page.SortConfig{Tie: "id"})
	if err != nil {
		t.Fatal(err)
	}
	selection, err := pager.Resolve(1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	const sql = "select @filter order by @order limit @limit offset @offset"

	for _, tc := range []struct {
		name   string
		sql    string
		args   pgx.NamedArgs
		bounds page.Spec
		want   string
	}{
		{name: "missing filter", sql: sql, bounds: selection, want: "missing page query argument"},
		{name: "reserved order", sql: sql, args: pgx.NamedArgs{"order": "id"}, bounds: selection, want: "page args must not set order"},
		{name: "no offset", sql: "select @limit", bounds: page.Bounds{Limit: 1}, want: "page query must use @limit and @offset"},
		{name: "no limit", sql: "select @offset", bounds: page.Bounds{Limit: 1}, want: "page query must use @limit and @offset"},
		{name: "limit arg", sql: "select @limit, @offset", args: pgx.NamedArgs{"limit": 1}, bounds: page.Bounds{Limit: 1}, want: "page args must not set limit or offset"},
		{name: "offset arg", sql: "select @limit, @offset", args: pgx.NamedArgs{"offset": 1}, bounds: page.Bounds{Limit: 1}, want: "page args must not set limit or offset"},
		{name: "zero limit", sql: "select @limit, @offset", want: page.ErrBounds.Error()},
		{name: "negative offset", sql: "select @limit, @offset", bounds: page.Bounds{Limit: 1, Offset: -1}, want: page.ErrBounds.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := collectPage[pageItem](context.Background(), q, tc.sql, tc.args, tc.bounds)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestCollectPageRequiresTotal(t *testing.T) {
	rows := makeFakeRows([]string{"id"}, []any{int64(1)})

	got, err := collectPage[pageItem](context.Background(), fakeQuerier{rows: rows}, "select @limit, @offset", nil, page.Bounds{Limit: 1})
	if got.List != nil || got.Total != 0 || err == nil || err.Error() != "page query must end with a total column" || !rows.isClosed {
		t.Fatalf("got %v, closed = %v", err, rows.isClosed)
	}
}

type failingPageRows struct {
	*fakeRows
	failure  error
	failScan bool
}

func (r *failingPageRows) Next() bool {
	if r.index == 1 {
		if r.failScan {
			r.scanErr = r.failure
		} else {
			r.err = r.failure
		}
	}
	return r.fakeRows.Next()
}

func TestCollectPageReturnsQueryError(t *testing.T) {
	failure := errors.New("page failure")
	for _, stage := range []string{"query", "metadata", "scan", "iteration", "second query"} {
		t.Run(stage, func(t *testing.T) {
			rows := makeFakeRows([]string{"id", "total"}, []any{int64(1), int64(2)}, []any{int64(2), int64(2)})
			calls := 0
			q := queryProbe(func(context.Context, string, ...any) (pgx.Rows, error) {
				calls++
				switch stage {
				case "query":
					return nil, failure
				case "metadata":
					rows.fields = nil
					rows.err = failure
				case "scan", "iteration":
					return &failingPageRows{rows, failure, stage == "scan"}, nil
				case "second query":
					if calls == 2 {
						return nil, failure
					}
					rows.values = nil
				}
				return rows, nil
			})

			got, err := collectPage[pageItem](t.Context(), q, "select @limit, @offset", nil, page.Bounds{Limit: 2, Offset: 2})
			if !errors.Is(err, failure) || got.List != nil || got.Total != 0 {
				t.Fatalf("result=%+v err=%v", got, err)
			}
			wantCalls := 1
			if stage == "second query" {
				wantCalls = 2
			}
			if calls != wantCalls || stage != "query" && !rows.isClosed {
				t.Fatalf("calls=%d closed=%v", calls, rows.isClosed)
			}
		})
	}
}

func TestTotalRowHidesTotal(t *testing.T) {
	rows := makeFakeRows([]string{"id", "total"}, []any{int64(3), int64(9)})
	rows.Next()

	var id, total int64

	row := totalRow{Rows: rows, total: &total}
	values, err := row.Values()

	if len(row.FieldDescriptions()) != 1 || err != nil || !reflect.DeepEqual(values, []any{int64(3)}) {
		t.Fatalf("fields = %v, values = %v, %v", row.FieldDescriptions(), values, err)
	}

	if err := row.Scan(&id); err != nil || id != 3 || total != 9 {
		t.Fatalf("id = %d, total = %d, %v", id, total, err)
	}
}

func TestInvalidPageSpecs(t *testing.T) {
	var b *page.Bounds
	var s *page.Selection

	for _, spec := range []page.Spec{nil, b, s, page.Selection{}} {
		_, err := collectPage[pageItem](
			context.Background(),
			nil,
			"",
			nil,
			spec,
		)
		if !errors.Is(err, page.ErrBounds) {
			t.Fatal(err)
		}
	}
}

func TestPageRejectsExcessRows(t *testing.T) {
	rows := makeFakeRows([]string{"id", "total"}, []any{int64(1), int64(2)}, []any{int64(2), int64(2)})
	result, err := collectPage[pageItem](
		context.Background(),
		fakeQuerier{rows: rows},
		"select @limit, @offset",
		nil,
		page.Bounds{Limit: 1},
	)
	if err == nil || result.List != nil || result.Total != 0 || !rows.isClosed {
		t.Fatalf("result=%+v err=%v closed=%v", result, err, rows.isClosed)
	}
}

func TestBoundsRequireExactMarkers(t *testing.T) {
	for _, sql := range []string{"select @offset, '@limit'", "select @limit, @offsetExtra", "select @offset /* @limit */", "select @limit, $$@offset$$"} {
		if hasPageBounds(sql) {
			t.Fatal(sql)
		}
	}
	if !hasPageBounds("select @order limit @limit offset @offset") {
		t.Fatal("missing bounds")
	}
}

func TestPageOrderMarker(t *testing.T) {
	const prefix = `select '@order', "@order", $tag$@order$tag$, E'x\'@order', @orderID /* nested /* @order */ */ -- @order
order by `

	got, _, err := preparePage(prefix+"@order limit @limit offset @offset", "id DESC", map[string]any{"orderID": 1})
	if got != strings.Replace(prefix, "@orderID", "$3", 1)+"id DESC limit $1 offset $2" || err != nil {
		t.Fatal(got, err)
	}

	for _, sql := range []string{"select '@order' limit @limit offset @offset", "select @order, @order limit @limit offset @offset"} {
		if _, _, err := preparePage(sql, "id", nil); err == nil {
			t.Fatal(sql)
		}
	}
}

func TestSkipPageDollarQuote(t *testing.T) {
	for _, tc := range []struct {
		sql  string
		want int
	}{
		{sql: "$$@order$$ rest", want: 10},
		{sql: "$a$@order$a$ rest", want: 12},
		{sql: "$a$unfinished", want: 13},
		{sql: "$1", want: 1},
	} {
		if got := skipPageDollarQuote(tc.sql, 0); got != tc.want {
			t.Errorf("%q: next = %d, want %d", tc.sql, got, tc.want)
		}
	}
}
