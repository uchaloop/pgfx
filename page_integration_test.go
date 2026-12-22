//go:build integration

package pgfx_test

import (
	"context"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/page"
	"github.com/uchaloop/pgfx/pgfxtest"
)

func TestFetchPageFullTextOperator(t *testing.T) {
	ctx, db, cleanup := makeIntegrationDB(t, 20*time.Second)
	t.Cleanup(cleanup)

	const query = `
SELECT id, COUNT(*) OVER () AS total
FROM (
    VALUES
        (1, 'apple'),
        (2, 'pear')
) AS docs(id, body)
WHERE to_tsvector('simple', body) @@ plainto_tsquery('simple', @q)
`

	type item struct {
		ID int32 `db:"id"`
	}

	list, total, err := pgfx.FetchPage[item](
		ctx,
		db,
		query,
		pgx.NamedArgs{"q": "pear"},
		page.Bounds{Limit: 10},
	)
	if err != nil || total != 1 || len(list) != 1 || list[0].ID != 2 {
		t.Fatalf("got list %v, total %d, err %v", list, total, err)
	}
}

// TestFetchPageIntegration walks a table whose sort column repeats, which is
// where a page without a tie order starts losing and duplicating rows.
func TestFetchPageIntegration(t *testing.T) {
	t.Setenv("PGFX_TEST_MAX_CONNS", "1")
	ctx, db, cleanup := makeIntegrationDB(t, 20*time.Second)
	t.Cleanup(cleanup)

	const table = "pgfx_integration_pages"

	if _, err := db.Exec(ctx, "DROP TABLE IF EXISTS "+table); err != nil {
		t.Fatalf("drop stale table: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()

		_, _ = db.Exec(cleanupCtx, "DROP TABLE IF EXISTS "+table)
	})

	if _, err := db.Exec(
		ctx,
		`
CREATE TABLE `+table+` (
    id bigint PRIMARY KEY,
    grade text NOT NULL,
    country text NOT NULL
)
`,
	); err != nil {
		t.Fatalf("create table: %v", err)
	}

	if _, err := db.Exec(
		ctx,
		`
INSERT INTO `+table+` (id, grade, country)
SELECT i, 'g' || (i % 3), 'TR'
FROM generate_series(1, 10) AS i
`,
	); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	if _, err := db.Exec(
		ctx,
		`
INSERT INTO `+table+` (id, grade, country)
VALUES (99, 'g0', 'DE')
`,
	); err != nil {
		t.Fatalf("seed excluded row: %v", err)
	}

	type pageItem struct {
		ID    int64             `db:"id"`
		Grade string            `db:"grade"`
		Meta  map[string]string `db:"meta"`
	}

	pagination := page.Sortable[string]{"grade": "grade"}.WithTie("id")

	query := `
SELECT
    id,
    grade,
    jsonb_build_object('country', country) AS meta,
    COUNT(*) OVER () AS total
FROM ` + table + `
WHERE country = @country
`

	fetch := func(number int) ([]pageItem, int64, error) {
		bounds, err := page.MakeBounds(int64(number), 3)
		if err != nil {
			return nil, 0, err
		}

		return pgfx.FetchPage[pageItem](
			ctx,
			db,
			query,
			pgx.NamedArgs{"country": "TR"},
			pagination.Spec(bounds.Limit, bounds.Offset, "grade", true),
		)
	}

	seen := make(map[int64]int, 10)

	for number := 1; number <= 4; number++ {
		result, total, err := fetch(number)
		if err != nil {
			t.Fatalf("page %d: %v", number, err)
		}

		want := 3

		if number == 4 {
			want = 1
		}

		if total != 10 || len(result) != want {
			t.Fatalf("page %d: rows = %d, total = %d", number, len(result), total)
		}

		for _, item := range result {
			seen[item.ID]++

			if item.Meta["country"] != "TR" {
				t.Fatalf("map decoding: %+v", item)
			}
		}
	}

	if len(seen) != 10 {
		t.Fatalf("distinct rows = %d, want 10", len(seen))
	}

	for id, times := range seen {
		if times != 1 {
			t.Fatalf("row %d appeared %d times", id, times)
		}
	}

	result, total, err := fetch(9)
	if err != nil {
		t.Fatalf("page past the end: %v", err)
	}

	if result == nil || len(result) != 0 || total != 10 {
		t.Fatalf("result = %+v, want empty page with total", result)
	}
}

func TestEmbeddedStructPaginationIntegration(t *testing.T) {
	type Point struct {
		X int64 `db:"x" json:"axisX"`
	}
	type row struct {
		Point `db:"point" json:"point"`
		ID    int64 `db:"id" json:"id"`
	}

	ctx, db, cleanup := makeIntegrationDB(t, 10*time.Second)
	defer cleanup()

	const sql = `
SELECT *
FROM (
    VALUES
        (1::bigint, 20::bigint),
        (2, 10)
) AS items(id, x)
`

	control, err := pgfx.FetchRows[row](ctx, db, sql)
	if err != nil || len(control) != 2 || control[0].X != 20 {
		t.Fatalf("decode control: %v, %v", control, err)
	}

	for _, offset := range []int64{0, 1} {
		result, total, err := pgfx.FetchPage[row](
			ctx,
			db,
			`
SELECT id, x, COUNT(*) OVER () AS total
FROM (`+sql+`) AS items
ORDER BY x, id
`,
			nil,
			page.Bounds{Limit: 1, Offset: offset},
		)
		if err != nil {
			t.Fatal(err)
		}

		wantID, wantX := int64(2), int64(10)
		if offset == 1 {
			wantID, wantX = 1, 20
		}

		if len(result) != 1 || result[0].ID != wantID || result[0].X != wantX || total != 2 {
			t.Fatalf("page: %+v", result)
		}
	}
}

func TestFetchPageTotalIntegration(t *testing.T) {
	t.Setenv("PGFX_TEST_MAX_CONNS", "1")
	ctx, db, cleanup := makeIntegrationDB(t, 20*time.Second)
	defer cleanup()

	type item struct {
		ID int64 `db:"id"`
	}

	tests := []struct {
		name  string
		sql   string
		total int64
	}{
		{
			name: "filter",
			sql: `
SELECT id, COUNT(*) OVER () AS total
FROM generate_series(1::bigint, 10) AS items(id)
WHERE id > @min
`,
			total: 5,
		},
		{
			name: "empty",
			sql: `
SELECT id, COUNT(*) OVER () AS total
FROM generate_series(1::bigint, 10) AS items(id)
WHERE id > @min + 5
`,
		},
		{
			name: "group",
			sql: `
SELECT id % 3 AS id, COUNT(*) OVER () AS total
FROM generate_series(1::bigint, 10) AS items(id)
WHERE id > @min
GROUP BY id % 3
`,
			total: 3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, number := range []int{1, 20} {
				bounds, err := page.MakeBounds(int64(number), 2)
				if err != nil {
					t.Fatal(err)
				}

				result, total, err := pgfx.FetchPage[item](
					ctx,
					db,
					tt.sql+" ORDER BY id",
					pgx.NamedArgs{"min": 5},
					bounds,
				)
				if err != nil {
					t.Fatal(err)
				}

				want := int(min(tt.total, 2))
				if number == 20 {
					want = 0
				}

				if total != tt.total || result == nil || len(result) != want {
					t.Fatalf("page %d: %+v", number, result)
				}
			}
		})
	}

	const query = `
SELECT id
FROM generate_series(1::bigint, 3) AS items(id)
`

	_, _, err := pgfx.FetchPage[item](ctx, db, query, nil, page.Bounds{Limit: 2})
	if err == nil || !strings.Contains(err.Error(), "total") {
		t.Fatalf("missing total column: %v", err)
	}
}

func TestFetchPageSortIntegration(t *testing.T) {
	t.Setenv("PGFX_TEST_MAX_CONNS", "1")
	ctx, db, cleanup := makeIntegrationDB(t, 20*time.Second)
	defer cleanup()

	type item struct {
		ID    int64  `db:"id"`
		Score *int64 `db:"score"`
	}

	const sql = `
SELECT id, CASE WHEN id % 5 = 0 THEN NULL ELSE id % 3 END AS score
FROM generate_series(1::bigint, 30) AS items(id)
`

	tests := []struct {
		name   string
		expr   string
		isDesc bool
	}{
		{name: "ascending", expr: "score"},
		{name: "descending", expr: "score", isDesc: true},
		{name: "nulls_first", expr: "(score IS NOT NULL), score"},
		{name: "nulls_last", expr: "(score IS NULL), score", isDesc: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			order, err := page.Sortable[string]{"score": tt.expr}.OrderBy(
				[]page.Key[string]{{Name: "score", IsDesc: tt.isDesc}},
				"id",
			)
			if err != nil {
				t.Fatal(err)
			}

			want, err := pgfx.FetchRows[item](ctx, db, `
SELECT id, score
FROM (`+sql+`) AS items
ORDER BY `+order+`
`)
			if err != nil {
				t.Fatal(err)
			}

			query := `
SELECT id, score, COUNT(*) OVER () AS total
FROM (` + sql + `) AS items
ORDER BY ` + order + `
`

			var rows []item

			for number := 1; number <= 5; number++ {
				bounds, err := page.MakeBounds(int64(number), 7)
				if err != nil {
					t.Fatal(err)
				}

				result, total, err := pgfx.FetchPage[item](ctx, db, query, nil, bounds)
				if err != nil {
					t.Fatal(err)
				}

				if total != 30 {
					t.Fatalf("total=%d", total)
				}

				rows = append(rows, result...)
			}

			if !reflect.DeepEqual(rows, want) {
				t.Fatalf("rows=%+v want=%+v", rows, want)
			}
		})
	}
}

func TestTxFetchPageIntegration(t *testing.T) {
	t.Setenv("PGFX_TEST_MAX_CONNS", "1")
	ctx, db, cleanup := makeIntegrationDB(t, 20*time.Second)
	defer cleanup()

	type item struct {
		ID int64 `db:"id"`
	}

	err := pgx.BeginTxFunc(
		ctx,
		db,
		pgx.TxOptions{},
		func(tx pgx.Tx) error {
			const (
				createTable = `
CREATE TEMP TABLE page_tx_items (
    id bigint
)
ON COMMIT DROP
`
				insertItems = `
INSERT INTO page_tx_items
SELECT generate_series(1, 10)
`
				listItems = `
SELECT id, COUNT(*) OVER () AS total
FROM page_tx_items
ORDER BY id
`
			)

			if _, err := tx.Exec(ctx, createTable); err != nil {
				return err
			}

			if _, err := tx.Exec(ctx, insertItems); err != nil {
				return err
			}

			result, total, err := pgfx.FetchPage[item](ctx, tx, listItems, nil, page.Bounds{Limit: 3, Offset: 3})
			if err != nil {
				return err
			}

			if total != 10 || len(result) != 3 || result[0].ID != 4 {
				t.Fatalf("transaction result: %+v", result)
			}

			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
}

func TestOrderIntegration(t *testing.T) {
	ctx, db, cleanup := makeIntegrationDB(t, 20*time.Second)
	defer cleanup()

	ordering := page.Sortable[string]{"officeID": "id"}.WithTie("id")
	type item struct{ ID int64 }

	const query = `
SELECT id, COUNT(*) OVER () AS total
FROM generate_series(1::bigint, @max::bigint) id
WHERE $$@order$$ = '@order'
`

	args := pgx.NamedArgs{"max": 5}

	tests := []struct {
		number int
		want   []item
	}{
		{number: 1, want: []item{{ID: 5}, {ID: 4}}},
		{number: 4, want: []item{}},
	}

	for _, tt := range tests {
		got, total, err := pgfx.FetchPage[item](
			ctx,
			db,
			query,
			args,
			ordering.Spec(2, int64(tt.number-1)*2, "officeID", true),
		)
		if err != nil {
			t.Fatal(err)
		}

		if total != 5 {
			t.Fatalf("page %d: total = %d, want 5", tt.number, total)
		}

		if got == nil || !slices.Equal(got, tt.want) {
			t.Fatalf("page %d: list = %#v, want %#v", tt.number, got, tt.want)
		}
	}

	err := pgx.BeginTxFunc(
		ctx,
		db,
		pgx.TxOptions{},
		func(tx pgx.Tx) error {
			got, total, err := pgfx.FetchPage[item](ctx, tx, query, args, ordering.Spec(2, 2, "officeID", false))
			if err != nil {
				return err
			}

			if total != 5 || !slices.Equal(got, []item{{ID: 3}, {ID: 4}}) {
				t.Fatal(got)
			}

			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
}

func TestFetchCursorCompositeKey(t *testing.T) {
	ctx, db, cleanup := makeIntegrationDB(t, 20*time.Second)
	t.Cleanup(cleanup)

	const query = `
SELECT price, id
FROM (
    VALUES
        (10, 1),
        (10, 2),
        (10, 3),
        (20, 4),
        (20, 5)
) AS p(price, id)
WHERE (price, id) > (@price, @id)
ORDER BY price, id
`

	type key struct {
		Price int32 `db:"price"`
		ID    int32 `db:"id"`
	}

	check := func(q pgfx.Querier) {
		t.Helper()
		var after key

		tests := []struct {
			want []key
			next key
		}{
			{want: []key{{Price: 10, ID: 1}, {Price: 10, ID: 2}}, next: key{Price: 10, ID: 2}},
			{want: []key{{Price: 10, ID: 3}, {Price: 20, ID: 4}}, next: key{Price: 20, ID: 4}},
			{want: []key{{Price: 20, ID: 5}}, next: key{}},
		}

		for _, tt := range tests {
			cursor := func(k key) key { return k }
			list, next, isMore, err := pgfx.FetchCursor(
				ctx,
				q,
				query,
				pgx.NamedArgs{"price": after.Price, "id": after.ID},
				2,
				cursor,
			)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(list, tt.want) || next != tt.next || isMore != (tt.next != key{}) {
				t.Fatalf("after %v: got %v, next %v, more %t", after, list, next, isMore)
			}
			after = next
		}
	}

	check(db)
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	check(tx)
}

func TestFetchCursorLookahead(t *testing.T) {
	ctx, db, cleanup := makeIntegrationDB(t, 20*time.Second)
	t.Cleanup(cleanup)

	type item struct {
		ID int32 `db:"id"`
	}

	const query = `
SELECT i AS id
FROM generate_series(1, 1003) AS s(i)
ORDER BY i
`

	cursor := func(row item) int32 { return row.ID }
	list, next, isMore, err := pgfx.FetchCursor(ctx, db, query, nil, 1002, cursor)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1002 || next != 1002 || !isMore {
		t.Fatalf("got %d rows, next %d, more %t", len(list), next, isMore)
	}

	const invalid = `
SELECT NULLIF(i, 3) AS id
FROM generate_series(1, 3) AS s(i)
ORDER BY i
`

	list, next, isMore, err = pgfx.FetchCursor(ctx, db, invalid, nil, 2, cursor)
	if err == nil || list != nil || next != 0 || isMore {
		t.Fatalf("expected a lookahead scan error, got %v, %d, %t, %v", list, next, isMore, err)
	}
}

func TestPaginationParameters(t *testing.T) {
	ctx, db, cleanup := makeIntegrationDB(t, 20*time.Second)
	t.Cleanup(cleanup)

	type item struct {
		ID int64 `db:"id"`
	}

	const query = "SELECT @id::bigint AS id"

	args := pgx.NamedArgs{"id": pgx.QueryExecMode(7)}
	cursor := func(v item) int64 { return v.ID }
	for mode := pgx.QueryExecModeCacheStatement; mode <= pgx.QueryExecModeSimpleProtocol; mode++ {
		t.Run(mode.String(), func(t *testing.T) {
			cfg := db.Config()
			cfg.ConnConfig.DefaultQueryExecMode = mode
			conn, err := pgx.ConnectConfig(ctx, cfg.ConnConfig)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ctx)

			const pageQuery = query + ", 1::bigint AS total"

			list, total, err := pgfx.FetchPage[item](ctx, conn, pageQuery, args, page.Bounds{Limit: 1})
			if err != nil || len(list) != 1 || list[0].ID != 7 || total != 1 {
				t.Fatalf("page %v, total %d, error %v", list, total, err)
			}
			list, _, isMore, err := pgfx.FetchCursor(ctx, conn, query, args, 1, cursor)
			if err != nil || len(list) != 1 || list[0].ID != 7 || isMore {
				t.Fatalf("cursor %v, more %t, error %v", list, isMore, err)
			}

			const countQuery = "SELECT NULL::bigint AS id, 1::bigint AS total"

			bounds := page.Bounds{Limit: 1, Offset: 2}
			list, total, err = pgfx.FetchPage[item](ctx, conn, countQuery, nil, bounds)
			if err != nil || list == nil || len(list) != 0 || total != 1 {
				t.Fatalf("empty page %v, total %d, error %v", list, total, err)
			}

			const invalid = "SELECT 1 AS id, NULL::bigint AS total"

			if _, _, err := pgfx.FetchPage[item](ctx, conn, invalid, nil, bounds); err == nil {
				t.Fatal("expected a NULL count error")
			}
		})
	}
}

func BenchmarkPagination(b *testing.B) {
	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		b.Skip("PGFX_TEST_HOST is not set")
	}

	type item struct {
		ID   int64  `db:"id"`
		Name string `db:"name"`
	}

	const fields = "SELECT id, 'product'::text AS name"
	const source = " FROM generate_series(1, @last::int) AS items(id) ORDER BY id"

	cursor := func(v item) int64 { return v.ID }
	tests := []struct {
		name                string
		last, limit, offset int64
	}{
		{name: "empty", limit: 1000},
		{name: "partial", last: 10, limit: 1000},
		{name: "web", last: 51, limit: 50},
		{name: "full", last: 1001, limit: 1000},
		{name: "count", last: 10, limit: 1000, offset: 20},
	}
	for _, tt := range tests {
		args := pgx.NamedArgs{"last": tt.last}
		bounds := page.Bounds{Limit: tt.limit, Offset: tt.offset}
		operations := []struct {
			name     string
			isCursor bool
		}{
			{name: "page"},
			{name: "cursor", isCursor: true},
		}

		for _, op := range operations {
			if op.isCursor && tt.offset > 0 {
				continue
			}

			prepare := func(b *testing.B) func() error {
				db := pgfxtest.Pool(b)
				ctx := b.Context()

				return func() error {
					if op.isCursor {
						if _, _, _, err := pgfx.FetchCursor(
							ctx,
							db,
							fields+source,
							args,
							tt.limit,
							cursor,
						); err != nil {
							return err
						}

						return nil
					}

					const query = fields + ", COUNT(*) OVER () AS total" + source

					if _, _, err := pgfx.FetchPage[item](ctx, db, query, args, bounds); err != nil {
						return err
					}

					return nil
				}
			}

			b.Run(op.name+"/"+tt.name+"/serial", func(b *testing.B) {
				run := prepare(b)
				b.ReportAllocs()
				for b.Loop() {
					if err := run(); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run(op.name+"/"+tt.name+"/parallel", func(b *testing.B) {
				run := prepare(b)
				b.ReportAllocs()
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						if err := run(); err != nil {
							b.Error(err)

							return
						}
					}
				})
			})
		}
	}
}
