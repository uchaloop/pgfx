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
		name     string
		at       int
		isCursor bool
		offset   int64
		want     []item
	}{
		{name: "page", at: 1, want: []item{{ID: 1}, {ID: 2}}},
		{name: "count", at: 2, offset: 20, want: []item{}},
		{name: "cursor", at: 1, isCursor: true, want: []item{{ID: 1}, {ID: 2}}},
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
			if tt.isCursor {
				cursor := func(v item) int64 { return v.ID }
				list, next, isMore, err := shard.FetchCursor(
					ctx,
					router,
					0,
					"SELECT id"+query,
					args,
					2,
					cursor,
				)
				require.NoError(t, err)
				require.Equal(t, tt.want, list)
				require.EqualValues(t, 2, next)
				require.True(t, isMore)
			} else {
				bounds := page.Bounds{Limit: 2, Offset: tt.offset}
				const sql = "SELECT id, count(*) OVER () AS total" + query

				list, total, err := shard.FetchPage[item](ctx, router, 0, sql, args, bounds)
				require.NoError(t, err)
				require.EqualValues(t, 7, total)
				require.Equal(t, tt.want, list)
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
	tests := []struct {
		name       string
		isFallback bool
		isCursor   bool
	}{
		{name: "primary/page"},
		{name: "primary/cursor", isCursor: true},
		{name: "fallback/page", isFallback: true},
		{name: "fallback/cursor", isFallback: true, isCursor: true},
	}

	for _, tt := range tests {
		prepare := func(b *testing.B) func() error {
			primary := testPool(b, cfg, pgfx.WithName("m"))
			replica := testPool(b, cfg, pgfx.WithName("r"))
			dbs := map[string]*pgxpool.Pool{"m": primary, "r": replica}
			router := makeRouter(b, dbs, makeLayout(b, 1, 1, "a:m|r", "a:0"))
			if tt.isFallback {
				primary.Close()
			}

			ctx := b.Context()

			return func() error {
				if tt.isCursor {
					if _, _, _, err := shard.FetchCursor(
						ctx,
						router,
						0,
						"SELECT id"+query,
						args,
						2,
						cursor,
					); err != nil {
						return err
					}

					return nil
				}

				const sql = "SELECT id, count(*) OVER () AS total" + query

				if _, _, err := shard.FetchPage[record](ctx, router, 0, sql, args, page.Bounds{Limit: 2}); err != nil {
					return err
				}

				return nil
			}
		}

		b.Run(tt.name, func(b *testing.B) {
			run := prepare(b)
			for b.Loop() {
				if err := run(); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tt.name+"/parallel", func(b *testing.B) {
			run := prepare(b)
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
