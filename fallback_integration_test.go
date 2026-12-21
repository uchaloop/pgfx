//go:build integration

package pgfx_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/page"
	"github.com/uchaloop/pgfx/pgfxtest"
	"go.uber.org/fx"
)

type countDisconnect struct {
	admin      *pgxpool.Pool
	calls      int
	terminated bool
	err        error
}

func (d *countDisconnect) TraceQueryStart(
	ctx context.Context,
	conn *pgx.Conn,
	data pgx.TraceQueryStartData,
) context.Context {
	if len(data.Args) == 1 {
		d.calls++
		if d.calls == 2 {
			const query = "SELECT pg_terminate_backend($1, 2000)"

			d.err = d.admin.QueryRow(ctx, query, conn.PgConn().PID()).Scan(&d.terminated)
		}
	}

	return ctx
}

func (*countDisconnect) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestReadFallbackUnavailableReplica(t *testing.T) {
	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		t.Skip("PGFX_TEST_HOST is required")
	}

	primaryCfg, err := pgfxtest.Config()
	if err != nil {
		t.Fatal(err)
	}

	replica := pgfx.Config{
		Host:     "127.0.0.1:1",
		Database: "postgres",
		TLS:      pgfx.TLSConfig{Mode: "disable"},
		Timeouts: pgfx.TimeoutConfig{Connect: time.Second},
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var primary, secondary *pgxpool.Pool

	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			primaryCfg,
			fx.Annotate(
				replica,
				fx.ResultTags(`name:"replica"`),
			),
		),

		pgfx.Module,
		pgfx.ModuleFor("replica"),

		fx.Invoke(
			fx.Annotate(
				func(m, r *pgxpool.Pool) {
					primary, secondary = m, r
				},
				fx.ParamTags("", `name:"replica"`),
			),
		),
	)
	err = app.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer func() {
		if err := app.Stop(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	value0, err := pgfx.FetchOptionalValueWithFallback[int](ctx, []*pgxpool.Pool{secondary, primary}, "SELECT 0")
	if err != nil || value0 == nil || *value0 != 0 {
		t.Fatal(value0, err)
	}

	var calls int

	value, err := pgfx.ReadWithFallback(
		ctx,
		[]*pgxpool.Pool{secondary, primary},
		func(ctx context.Context, p *pgxpool.Pool) (int, error) {
			calls++

			return pgfx.FetchValue[int](ctx, p, "SELECT 42")
		},
	)
	if err != nil || value != 42 || calls != 2 {
		t.Fatalf("calls=%d value=%d error=%v", calls, value, err)
	}

	type item struct{ ID int }
	const sql = "SELECT 42 AS id"

	row, err := pgfx.FetchRowWithFallback[item](ctx, []*pgxpool.Pool{secondary, primary}, sql)
	if err != nil || row.ID != 42 {
		t.Fatalf("row=%v err=%v", row, err)
	}

	rows, err := pgfx.FetchRowsWithFallback[item](ctx, []*pgxpool.Pool{secondary, primary}, sql)
	if err != nil || len(rows) != 1 || rows[0] != row {
		t.Fatalf("rows=%v err=%v", rows, err)
	}

	missing, err := pgfx.FetchOptionalRowWithFallback[item](
		ctx,
		[]*pgxpool.Pool{secondary, primary},
		sql+" WHERE FALSE",
	)
	if err != nil || missing != nil {
		t.Fatalf("missing=%v err=%v", missing, err)
	}

	values, err := pgfx.FetchValuesWithFallback[int](ctx, []*pgxpool.Pool{secondary, primary}, sql)
	if err != nil || len(values) != 1 || values[0] != 42 {
		t.Fatalf("values=%v err=%v", values, err)
	}

	_, err = pgfx.FetchValueWithFallback[int](ctx, []*pgxpool.Pool{secondary, primary}, sql+" WHERE FALSE")
	if !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}

	list, total, err := pgfx.FetchPageWithFallback[item](
		ctx,
		[]*pgxpool.Pool{secondary, primary},
		"SELECT 42 AS id, COUNT(*) OVER () AS total",
		nil,
		page.Bounds{Limit: 1},
	)
	if err != nil || len(list) != 1 || list[0] != row || total != 1 {
		t.Fatalf("page=%v total=%d err=%v", list, total, err)
	}
}

func TestFetchCursorWithFallbackIntegration(t *testing.T) {
	type item struct {
		ID int64 `db:"id"`
	}

	const query = `
SELECT id
FROM generate_series(1, 3) AS t(id)
WHERE id > @after
ORDER BY id
`

	ctx, primary, cleanup := makeIntegrationDB(t, 10*time.Second)
	defer cleanup()

	closed := pgfxtest.Pool(t)
	closed.Close()
	pools := []*pgxpool.Pool{closed, primary}

	var calls int

	cursor := func(row item) int64 {
		calls++

		return row.ID
	}
	args := pgx.NamedArgs{"after": 0}
	rows, next, isMore, err := pgfx.FetchCursorWithFallback(ctx, pools, query, args, 2, cursor)
	if err != nil || len(rows) != 2 || rows[0].ID != 1 || rows[1].ID != 2 || next != 2 || !isMore || calls != 1 {
		t.Fatalf("first page: %v next=%d more=%v calls=%d err=%v", rows, next, isMore, calls, err)
	}
	args["after"] = next
	rows, next, isMore, err = pgfx.FetchCursorWithFallback(ctx, pools, query, args, 2, cursor)
	if err != nil || len(rows) != 1 || rows[0].ID != 3 || next != 0 || isMore || calls != 1 {
		t.Fatalf("last page: %v next=%d more=%v calls=%d err=%v", rows, next, isMore, calls, err)
	}
}

func TestPageFallbackDuringCount(t *testing.T) {
	ctx, primary, cleanup := makeIntegrationDB(t, 20*time.Second)
	t.Cleanup(cleanup)
	tracer := &countDisconnect{admin: primary}
	replica := pgfxtest.Pool(t, pgfx.WithTracer(tracer))

	type item struct {
		ID int64 `db:"id"`
	}

	const query = `
SELECT id, COUNT(*) OVER () AS total
FROM generate_series(1, @last::int) AS items(id)
ORDER BY id
`

	list, total, err := pgfx.FetchPageWithFallback[item](
		ctx,
		[]*pgxpool.Pool{replica, primary},
		query,
		pgx.NamedArgs{"last": 7},
		page.Bounds{Limit: 2, Offset: 20},
	)
	if tracer.err != nil || !tracer.terminated || tracer.calls != 2 {
		t.Fatalf("count disconnect: calls %d, terminated %t, error %v", tracer.calls, tracer.terminated, tracer.err)
	}
	if err != nil || list == nil || len(list) != 0 || total != 7 {
		t.Fatalf("retried page %v, total %d, error %v", list, total, err)
	}
}
