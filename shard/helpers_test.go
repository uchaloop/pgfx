package shard_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/page"
	"github.com/uchaloop/pgfx/shard"
)

func TestFetchUnavailable(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "m")
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:m", "a:0-3"))
	openBreaker(t, dbs["m"])

	ctx := t.Context()
	const query = "SELECT 1 AS id"

	value, err := shard.FetchOptionalValue[int](ctx, router, 1, query)
	require.ErrorIs(t, err, shard.ErrShardUnavailable)
	require.ErrorIs(t, err, pgfx.ErrBreakerOpen)
	require.Nil(t, value)

	rows, total, err := shard.FetchPage[item](ctx, router, 1, query, nil, page.Bounds{Limit: 1})
	require.ErrorIs(t, err, shard.ErrShardUnavailable)
	require.Nil(t, rows)
	require.Zero(t, total)

	rows, next, isMore, err := shard.FetchCursor(ctx, router, 1, query, nil, 1, itemKey)
	require.ErrorIs(t, err, shard.ErrShardUnavailable)
	require.Nil(t, rows)
	require.Zero(t, next)
	require.False(t, isMore)

	_, _, err = shard.FetchPage[item](ctx, router, 1, query, nil, page.Bounds{})
	require.ErrorIs(t, err, shard.ErrShardUnavailable)
	require.NotErrorIs(t, err, page.ErrBounds)
	_, _, _, err = shard.FetchCursor[item, int64](ctx, router, 1, query, nil, 0, nil)
	require.ErrorIs(t, err, shard.ErrShardUnavailable)
}

func TestExecUnavailable(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b")
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:a;b:b", "a>b:0-3"))
	openBreaker(t, dbs["a"])
	openBreaker(t, dbs["b"])

	results, err := shard.Exec(t.Context(), router, 1, "DELETE FROM items WHERE id = $1", 5)
	require.ErrorIs(t, err, shard.ErrShardUnavailable)
	require.Len(t, results, 2)
	require.Equal(t, "a", results[0].Shard)
	require.Equal(t, "b", results[1].Shard)
	for _, result := range results {
		require.ErrorIs(t, result.Err, shard.ErrShardUnavailable)
	}
}
