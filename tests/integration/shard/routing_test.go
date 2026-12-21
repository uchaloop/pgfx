package shard_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/pgfxtest"
	"github.com/uchaloop/pgfx/shard"
)

const (
	createItemsTable = `
CREATE TABLE items (
    id bigint PRIMARY KEY,
    version bigint NOT NULL
)
`

	upsertVersion = `
INSERT INTO items
VALUES ($1, $2)
ON CONFLICT (id)
DO UPDATE
SET version = EXCLUDED.version
WHERE items.version < EXCLUDED.version
`
)

func layout(
	t *testing.T,
	version int64,
	nodes []shard.NodeSpec,
	ranges ...string,
) *shard.Layout {
	t.Helper()
	cfg := shard.LayoutConfig{Version: version, Buckets: 1024, Nodes: nodes}
	for _, text := range ranges {
		var spec shard.RangeSpec

		require.NoError(t, spec.UnmarshalText([]byte(text)))
		cfg.Ranges = append(cfg.Ranges, spec)
	}

	l, err := shard.MakeLayout(cfg)
	require.NoError(t, err)

	return l
}

func TestMigration(t *testing.T) {
	cluster := newCluster(t)
	ctx := t.Context()
	_, a := cluster.node(t, "a")
	_, b := cluster.node(t, "b")
	_, target := cluster.node(t, "c")
	pools := []*pgxpool.Pool{a, b, target}
	nodes := []shard.NodeSpec{
		{Shard: "a", Primary: "a"},
		{Shard: "b", Primary: "b"},
		{Shard: "c", Primary: "c"},
	}
	for _, p := range pools {
		require.NoError(t, pgfx.Exec(ctx, p, createItemsTable))
	}

	active := layout(t, 1, nodes[:2], "a:0-511", "b:512-1023")
	moving := layout(t, 2, nodes, "a:0-255", "a>c:256-511", "b:512-1023")
	moved := layout(t, 3, nodes, "a:0-255", "c:256-511", "b:512-1023")
	r, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](1024), active, pools)
	require.NoError(t, err)
	const key int64 = 300

	write := func(version int64) ([]shard.ShardResult, error) {
		return shard.Exec(ctx, r, key, upsertVersion, key, version)
	}
	read := func(ctx context.Context, p *pgxpool.Pool) (int64, error) {
		return pgfx.FetchValue[int64](ctx, p, "SELECT version FROM items WHERE id = $1", key)
	}
	_, err = write(1)
	require.NoError(t, err)
	part, err := shard.PartitionBy(r, []int64{key, 900}, func(id int64) int64 { return id })
	require.NoError(t, err)
	require.NoError(t, r.Update(moving))

	stale, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](1024), active, pools)
	require.NoError(t, err)
	require.ErrorIs(t, stale.Update(moved), shard.ErrLayout)
	const lateKey int64 = 301

	late, err := stale.Write(ctx, lateKey, func(ctx context.Context, p *pgxpool.Pool) error {
		return pgfx.Exec(ctx, p, upsertVersion, lateKey, 5)
	})
	require.NoError(t, err)
	require.Len(t, late, 1)
	lateVersion, err := pgfx.FetchOptionalValue[int64](ctx, target, "SELECT version FROM items WHERE id = $1", lateKey)
	require.NoError(t, err)
	require.Nil(t, lateVersion)
	require.NoError(t, stale.Update(moving))
	snapshot, err := pgfx.FetchValue[int64](ctx, a, "SELECT version FROM items WHERE id = $1", lateKey)
	require.NoError(t, err)
	require.NoError(t, pgfx.Exec(ctx, target, upsertVersion, lateKey, snapshot))
	require.Equal(t, int64(1), part.Version)
	require.Len(t, part.Groups, 2)
	require.Same(t, a, part.Groups[0].Target.DB)

	admin, err := target.Acquire(ctx)
	require.NoError(t, err)
	defer admin.Release()
	require.NoError(t, pgfx.Exec(ctx, admin, "ALTER ROLE postgres NOLOGIN"))
	target.Reset()
	results, err := write(2)
	require.Error(t, err)
	require.Len(t, results, 2)
	require.NoError(t, results[0].Err)
	require.Error(t, results[1].Err)
	_, err = r.Write(ctx, 900, func(ctx context.Context, p *pgxpool.Pool) error {
		return pgfx.Exec(ctx, p, upsertVersion, 900, 1)
	})
	require.NoError(t, err)
	require.NoError(t, pgfx.Exec(ctx, admin, "ALTER ROLE postgres LOGIN"))
	require.Eventually(
		t,
		func() bool {
			_, err := write(2)

			return err == nil
		},
		10*time.Second,
		100*time.Millisecond,
	)
	copyDone := make(chan error, 1)
	go func() {
		copyDone <- pgfx.Exec(ctx, target, upsertVersion, key, 1)
	}()
	_, err = write(3)
	require.NoError(t, <-copyDone)
	require.NoError(t, err)

	require.NoError(t, pgfx.Exec(ctx, target, upsertVersion, key, 1))
	_, err = write(2)
	require.NoError(t, err)
	for _, p := range []*pgxpool.Pool{a, target} {
		v, err := read(ctx, p)
		require.NoError(t, err)
		require.Equal(t, int64(3), v)
	}

	require.NoError(t, r.Update(moved))
	require.NoError(t, stale.Update(moved))
	lateVersion, err = pgfx.FetchOptionalValue[int64](ctx, target, "SELECT version FROM items WHERE id = $1", lateKey)
	require.NoError(t, err)
	require.NotNil(t, lateVersion)
	require.Equal(t, int64(5), *lateVersion)
	for k := range int64(1024) {
		route, err := r.Route(k)
		require.NoError(t, err)
		want := a
		if k >= 512 {
			want = b
		} else if k >= 256 {
			want = target
		}

		require.Same(t, want, route.Reads[0])
		require.Len(t, route.Writes, 1)
		require.Same(t, want, route.Writes[0].DB)
	}

	v, err := shard.Read(ctx, r, key, read)
	require.NoError(t, err)
	require.Equal(t, int64(3), v)
}

func TestShardDockerRecovery(t *testing.T) {
	ctx := t.Context()
	cluster := newCluster(t)
	_, a := cluster.node(t, "a")
	container, cfg := cluster.server(t, "b")

	var port atomic.Uint32

	b := pgfxtest.PoolWithConfig(
		t,
		cfg,
		pgfx.WithName("b"),
		pgfx.WithPoolConfig(func(config *pgxpool.Config) {
			config.BeforeConnect = func(_ context.Context, conn *pgx.ConnConfig) error {
				if mapped := port.Load(); mapped != 0 {
					conn.Port = uint16(mapped)
				}

				return nil
			}
		}),
	)
	pools := []*pgxpool.Pool{a, b}
	nodes := []shard.NodeSpec{
		{Shard: "a", Primary: "a"},
		{Shard: "b", Primary: "b"},
	}
	moving := layout(t, 1, nodes, "a:0-41", "a>b:42", "a:43-1023")
	router, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](1024), moving, pools)
	require.NoError(t, err)
	for _, db := range pools {
		require.NoError(t, pgfx.Exec(ctx, db, createItemsTable))
	}

	write := func(id, version int64) ([]shard.ShardResult, error) {
		return router.Write(
			ctx,
			id,
			func(ctx context.Context, db *pgxpool.Pool) error {
				return pgfx.Exec(ctx, db, upsertVersion, id, version)
			},
		)
	}
	_, err = write(42, 1)
	require.NoError(t, err)

	require.NoError(t, container.Stop(ctx, nil))
	b.Reset()
	results, err := write(42, 2)
	require.Error(t, err)
	require.Len(t, results, 2)
	require.NoError(t, results[0].Err)
	require.Error(t, results[1].Err)

	_, err = write(42, 2)
	require.ErrorIs(t, err, pgfx.ErrBreakerOpen)
	_, err = write(7, 1)
	require.NoError(t, err)

	require.NoError(t, container.Start(ctx))
	mapped, err := container.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)
	port.Store(uint32(mapped.Num()))
	require.Eventually(
		t,
		func() bool {
			_, err := write(42, 2)

			return err == nil
		},
		15*time.Second,
		100*time.Millisecond,
	)

	_, err = write(42, 1)
	require.NoError(t, err)
	for _, db := range pools {
		version, err := pgfx.FetchValue[int64](ctx, db, "SELECT version FROM items WHERE id = 42")
		require.NoError(t, err)
		require.Equal(t, int64(2), version)
	}
}
