//go:build integration

package shard_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/page"
	"github.com/uchaloop/pgfx/pgfxtest"
	"github.com/uchaloop/pgfx/shard"
)

type disconnectTracer struct {
	admin        *pgxpool.Pool
	calls        int
	disconnectAt int
}

func (tr *disconnectTracer) TraceQueryStart(
	ctx context.Context,
	conn *pgx.Conn,
	data pgx.TraceQueryStartData,
) context.Context {
	if len(data.Args) != 1 {
		return ctx
	}
	tr.calls++
	if tr.calls == tr.disconnectAt {
		var stopped bool

		err := tr.admin.QueryRow(ctx, "SELECT pg_terminate_backend($1, 2000)", conn.PgConn().PID()).Scan(&stopped)
		if err != nil || !stopped {
			panic("failed to terminate test connection")
		}
	}

	return ctx
}

func (*disconnectTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestFetchIntegration(t *testing.T) {
	type record struct {
		ID int64 `db:"id"`
	}

	ctx := t.Context()
	dbs := makeSchemaShards(t)
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, updateNodes, "a>b:0-1;b:2-3"))
	require.NoError(t, pgfx.Exec(ctx, dbs["a"], "INSERT INTO items (id, v, version) VALUES (5, 1, 1), (9, 1, 1)"))
	require.NoError(t, pgfx.Exec(ctx, dbs["b"], upsertItem, 6, 1, 1))

	const (
		one = "SELECT id FROM items WHERE id = $1"
		all = "SELECT id FROM items ORDER BY id"
	)

	row, err := shard.FetchRow[record](ctx, router, 1, one, 5)
	require.NoError(t, err)
	require.Equal(t, record{ID: 5}, row)

	rows, err := shard.FetchRows[record](ctx, router, 1, all)
	require.NoError(t, err)
	require.Equal(t, []record{{ID: 5}, {ID: 9}}, rows)

	value, err := shard.FetchValue[int64](ctx, router, 2, one, 6)
	require.NoError(t, err)
	require.Equal(t, int64(6), value)

	values, err := shard.FetchValues[int64](ctx, router, 1, all)
	require.NoError(t, err)
	require.Equal(t, []int64{5, 9}, values)

	_, err = shard.FetchRow[record](ctx, router, 1, one, 6)
	require.ErrorIs(t, err, pgx.ErrNoRows)
	_, err = shard.FetchValue[int64](ctx, router, 1, all)
	require.ErrorIs(t, err, pgx.ErrTooManyRows)

	optional, err := shard.FetchOptionalRow[record](ctx, router, 1, one, 6)
	require.NoError(t, err)
	require.Nil(t, optional)
	optionalValue, err := shard.FetchOptionalValue[int64](ctx, router, 1, one, 6)
	require.NoError(t, err)
	require.Nil(t, optionalValue)

	const query = "SELECT id, COUNT(*) OVER () AS total FROM items WHERE id > @after ORDER BY id"

	args := pgx.NamedArgs{"after": 0}
	bounds := page.Bounds{Limit: 1, Offset: 1}
	rows, total, err := shard.FetchPage[record](ctx, router, 1, query, args, bounds)
	require.NoError(t, err)
	require.Equal(t, int64(2), total)
	require.Equal(t, []record{{ID: 9}}, rows)

	bounds.Offset = 2
	rows, total, err = shard.FetchPage[record](ctx, router, 1, query, args, bounds)
	require.NoError(t, err)
	require.Equal(t, int64(2), total)
	require.Empty(t, rows)
	require.NotNil(t, rows)

	const feed = "SELECT id FROM items WHERE id > @after ORDER BY id"

	cursor := func(r record) int64 { return r.ID }
	rows, next, isMore, err := shard.FetchCursor(ctx, router, 1, feed, args, 1, cursor)
	require.NoError(t, err)
	require.Equal(t, []record{{ID: 5}}, rows)
	require.Equal(t, int64(5), next)
	require.True(t, isMore)

	args["after"] = next
	rows, next, isMore, err = shard.FetchCursor(ctx, router, 1, feed, args, 1, cursor)
	require.NoError(t, err)
	require.Equal(t, []record{{ID: 9}}, rows)
	require.Zero(t, next)
	require.False(t, isMore)
}

func TestPaginationDisconnect(t *testing.T) {
	type item struct{ ID int64 }
	const query = " FROM generate_series(1, @last::int) AS items(id) ORDER BY id"

	tests := []struct {
		name string
		at   int
	}{
		{"page", 1}, {"count", 2}, {"cursor", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := integrationConfig(t)
			cfg.Breaker = defaultBreaker
			replica := testPool(t, cfg, pgfx.WithName("r"))
			tracer := &disconnectTracer{admin: replica, disconnectAt: tt.at}
			primary := testPool(t, cfg, pgfx.WithName("m"), pgfx.WithTracer(tracer))
			dbs := map[string]*pgxpool.Pool{"m": primary, "r": replica}
			router := makeRouter(t, dbs, makeLayout(t, 1, 1, "a:m|r", "a:0"))
			args := pgx.NamedArgs{"last": 7}
			ctx := t.Context()
			if tt.name == "cursor" {
				cursor := func(v item) int64 { return v.ID }
				list, next, more, err := shard.FetchCursor(ctx, router, 0, "SELECT id"+query, args, 2, cursor)
				require.NoError(t, err)
				require.Equal(t, []item{{1}, {2}}, list)
				require.EqualValues(t, 2, next)
				require.True(t, more)
			} else {
				bounds := page.Bounds{Limit: 2}
				if tt.name == "count" {
					bounds.Offset = 20
				}
				const sql = "SELECT id, count(*) OVER () AS total" + query

				list, total, err := shard.FetchPage[item](ctx, router, 0, sql, args, bounds)
				require.NoError(t, err)
				require.EqualValues(t, 7, total)
				if tt.name == "count" {
					require.Empty(t, list)
				} else {
					require.Equal(t, []item{{1}, {2}}, list)
				}
			}
			require.Equal(t, tt.at, tracer.calls)
			_, _, err := pgfx.BreakerFor(primary).Attempt(ctx)
			require.ErrorIs(t, err, pgfx.ErrBreakerOpen)
		})
	}
}

func TestPaginationMixedFailure(t *testing.T) {
	cfg := integrationConfig(t)
	cfg.Breaker = defaultBreaker
	primary := testPool(t, cfg, pgfx.WithName("m"))
	replica := testPool(t, cfg, pgfx.WithName("r"))
	dbs := map[string]*pgxpool.Pool{"m": primary, "r": replica}
	router := makeRouter(t, dbs, makeLayout(t, 1, 1, "a:m|r", "a:0"))
	ctx := t.Context()
	_, attempt, err := pgfx.BreakerFor(primary).Attempt(ctx)
	require.NoError(t, err)
	attempt.Done(context.DeadlineExceeded)

	const query = "SELECT 1 / 0 AS id"

	_, _, pageErr := shard.FetchPage[item](ctx, router, 0, query, nil, page.Bounds{Limit: 1})
	_, _, _, cursorErr := shard.FetchCursor(ctx, router, 0, query, nil, 1, itemKey)
	for _, failure := range []error{pageErr, cursorErr} {
		require.ErrorIs(t, failure, pgfx.ErrBreakerOpen)
		require.NotErrorIs(t, failure, shard.ErrShardUnavailable)
		require.Equal(t, pgerrcode.DivisionByZero, pgfx.SQLState(failure))
	}
}

func BenchmarkShardPagination(b *testing.B) {
	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		b.Skip("PGFX_TEST_HOST is not set")
	}
	cfg, err := pgfxtest.Config()
	require.NoError(b, err)
	cfg.Breaker = pgfx.BreakerConfig{Failures: 1 << 30, OpenFor: time.Minute}
	type record struct{ ID int64 }
	const query = " FROM generate_series(1, @last::int) AS items(id) ORDER BY id"

	args := pgx.NamedArgs{"last": 7}
	cursor := func(row record) int64 { return row.ID }
	for _, mode := range []string{"primary", "fallback"} {
		primary := testPool(b, cfg, pgfx.WithName("m"))
		replica := testPool(b, cfg, pgfx.WithName("r"))
		dbs := map[string]*pgxpool.Pool{"m": primary, "r": replica}
		router := makeRouter(b, dbs, makeLayout(b, 1, 1, "a:m|r", "a:0"))
		if mode == "fallback" {
			primary.Close()
		}
		for _, kind := range []string{"page", "cursor"} {
			run := func() {
				var err error

				if kind == "page" {
					const sql = "SELECT id, count(*) OVER () AS total" + query

					_, _, err = shard.FetchPage[record](b.Context(), router, 0, sql, args, page.Bounds{Limit: 2})
				} else {
					_, _, _, err = shard.FetchCursor(b.Context(), router, 0, "SELECT id"+query, args, 2, cursor)
				}
				if err != nil {
					panic(err)
				}
			}
			b.Run(mode+"/"+kind, func(b *testing.B) {
				for b.Loop() {
					run()
				}
			})
			b.Run(mode+"/"+kind+"/parallel", func(b *testing.B) {
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						run()
					}
				})
			})
		}
	}
}
