package shard_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/shard"
	"go.uber.org/fx"
)

const updateNodes = "a:a;b:b"

var defaultBreaker = pgfx.BreakerConfig{Failures: 1, OpenFor: time.Minute}

func makeDBs(t testing.TB, breaker pgfx.BreakerConfig, names ...string) map[string]*pgxpool.Pool {
	t.Helper()

	dbs := make(map[string]*pgxpool.Pool, len(names))

	for _, name := range names {
		db := testPool(
			t,
			pgfx.Config{
				Host:     "127.0.0.1:1",
				Database: "x",
				TLS:      pgfx.TLSConfig{Mode: "disable"},
				Breaker:  breaker,
			},
			pgfx.WithName(name),
		)
		dbs[name] = db
	}

	return dbs
}

func values(dbs map[string]*pgxpool.Pool) []*pgxpool.Pool {
	list := make([]*pgxpool.Pool, 0, len(dbs))
	for _, db := range dbs {
		list = append(list, db)
	}

	return list
}

func openBreaker(t *testing.T, db *pgxpool.Pool) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	_, err := db.Exec(ctx, "SELECT 1")
	require.Error(t, err)

	_, _, err = pgfx.BreakerFor(db).Attempt(ctx)
	require.ErrorIs(t, err, pgfx.ErrBreakerOpen)
}

func shardNames(targets []shard.Target) []string {
	names := make([]string, len(targets))
	for i, target := range targets {
		names[i] = target.Shard
	}

	return names
}

func TestRoute(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "node1", "node1-replica", "node2", "node3")
	layout := makeLayout(t, 5, 4, "node1:node1|node1-replica;node2:node2;node3:node3", "node1:0-1;node2>node3:2-3")

	router, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](4), layout, values(dbs))
	require.NoError(t, err)

	active, err := router.Route(5)
	require.NoError(t, err)

	require.EqualValues(t, 5, active.Version)
	require.EqualValues(t, 1, active.Bucket)
	require.Equal(t, []string{"node1"}, shardNames(active.Writes))
	require.True(t, slices.Equal(active.Reads, []*pgxpool.Pool{dbs["node1"], dbs["node1-replica"]}))

	migrating, err := router.Route(2)
	require.NoError(t, err)

	require.Equal(t, []string{"node2", "node3"}, shardNames(migrating.Writes))
	require.Same(t, dbs["node3"], migrating.Writes[1].DB)
	assert.True(t, slices.Equal(migrating.Reads, []*pgxpool.Pool{dbs["node2"]}))
}

func TestRouteBucketOutOfRange(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a")

	router, err := shard.MakeRouter(
		shard.MakeBuckets(4, func(int) int { return 7 }),
		makeLayout(t, 1, 4, "a:a", "a:0-3"),
		values(dbs),
	)
	require.NoError(t, err)

	_, err = router.Route(1)
	require.ErrorIs(t, err, shard.ErrLayout)
}

func TestMakeRouterRejectsZeroBuckets(t *testing.T) {
	router, err := shard.MakeRouter(shard.Buckets[int]{}, &shard.Layout{}, nil)
	require.ErrorIs(t, err, shard.ErrLayout)
	assert.Nil(t, router)
}

func TestMakeRouterRejects(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b")
	unnamed := makeDBs(t, defaultBreaker, "")
	layout := makeLayout(t, 1, 4, "a:a;b:b", "a:0-1;b:2-3")

	tests := []struct {
		name    string
		buckets int
		layout  *shard.Layout
		dbs     []*pgxpool.Pool
	}{
		{
			name:    "count mismatch",
			buckets: 8,
			layout:  layout,
			dbs:     values(dbs),
		},
		{
			name:    "missing connection",
			buckets: 4,
			layout:  layout,
			dbs:     []*pgxpool.Pool{dbs["a"]},
		},
		{
			name:    "duplicate name",
			buckets: 4,
			layout:  layout,
			dbs:     []*pgxpool.Pool{dbs["a"], dbs["b"], dbs["a"]},
		},
		{
			name:    "empty name",
			buckets: 4,
			layout:  layout,
			dbs:     []*pgxpool.Pool{dbs["a"], dbs["b"], unnamed[""]},
		},
		{
			name:    "assembled outside pgfx",
			buckets: 4,
			layout:  layout,
			dbs:     []*pgxpool.Pool{dbs["a"], dbs["b"], {}},
		},
		{name: "nil layout", buckets: 4, dbs: values(dbs)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](tt.buckets), tt.layout, tt.dbs)
			require.Error(t, err)
		})
	}
}

func TestRouterUpdate(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b")

	router, err := shard.MakeRouter(
		shard.MakeModuloBuckets[int64](4),
		makeLayout(t, 1, 4, updateNodes, "a:0-3"),
		values(dbs),
	)
	require.NoError(t, err)

	require.ErrorIs(t, router.Update(makeLayout(t, 2, 4, updateNodes, "b:0-3")), shard.ErrLayout)

	require.NoError(t, router.Update(makeLayout(t, 2, 4, updateNodes, "a:0-1;a>b:2-3")))

	route, err := router.Route(3)
	require.NoError(t, err)

	require.EqualValues(t, 2, router.Version())
	assert.Equal(t, []string{"a", "b"}, shardNames(route.Writes))
}

func TestRouterUpdateRejectsOlderVersion(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b")

	router, err := shard.MakeRouter(
		shard.MakeModuloBuckets[int64](4),
		makeLayout(t, 7, 4, updateNodes, "a:0-3"),
		values(dbs),
	)
	require.NoError(t, err)

	require.Error(t, router.Update(makeLayout(t, 6, 4, updateNodes, "a:0-3")))

	assert.EqualValues(t, 7, router.Version())
}

func TestRouterUpdateConcurrent(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b")
	v1 := makeLayout(t, 1, 4, updateNodes, "a:0-3")
	v2 := makeLayout(t, 2, 4, updateNodes, "a>b:0-3")
	v3 := makeLayout(t, 3, 4, updateNodes, "b:0-3")

	for range 200 {
		router, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](4), v1, values(dbs))
		require.NoError(t, err)

		var (
			wg           sync.WaitGroup
			errV2, errV3 error
		)

		wg.Go(func() {
			errV2 = router.Update(v2)
		})
		wg.Go(func() {
			errV3 = router.Update(v3)
		})
		wg.Wait()

		if errV3 == nil {
			assert.NoError(t, errV2)
		}
	}
}

func TestRouterUpdateRace(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b")
	layouts := []*shard.Layout{
		makeLayout(t, 1, 4, updateNodes, "a:0-3"),
		makeLayout(t, 2, 4, updateNodes, "a>b:0-3"),
		makeLayout(t, 3, 4, updateNodes, "b:0-3"),
	}
	want := map[int64][]string{1: {"a"}, 2: {"a", "b"}, 3: {"b"}}

	router, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](4), layouts[0], values(dbs))
	require.NoError(t, err)

	var wg sync.WaitGroup

	done := make(chan struct{})

	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}

				route, err := router.Route(2)
				if err != nil {
					assert.NoError(t, err)

					return
				}

				if !assert.Equal(t, want[route.Version], shardNames(route.Writes)) {
					return
				}
			}
		})
	}

	for _, layout := range layouts[1:] {
		assert.NoError(t, router.Update(layout))
	}

	close(done)
	wg.Wait()
}

func TestTargetAttempt(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a")

	router, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](4), makeLayout(t, 1, 4, "a:a", "a:0-3"), values(dbs))
	require.NoError(t, err)

	openBreaker(t, dbs["a"])

	route, err := router.Route(1)
	require.NoError(t, err)

	_, _, err = route.Writes[0].Attempt(t.Context())
	require.ErrorIs(t, err, shard.ErrShardUnavailable)
	assert.ErrorIs(t, err, pgfx.ErrBreakerOpen)
}

func TestLayoutCopiesConfig(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "m", "r", "x")

	cfg := shard.LayoutConfig{
		Version: 1,
		Buckets: 4,
		Nodes:   parseNodes(t, "a:m|r;b:x"),
		Ranges:  parseRanges(t, "a:0-3"),
	}

	layout, err := shard.MakeLayout(cfg)
	require.NoError(t, err)

	router, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](4), layout, values(dbs))
	require.NoError(t, err)

	cfg.Nodes[0].Replicas[0] = "x"

	route, err := router.Route(1)
	require.NoError(t, err)

	require.Len(t, route.Reads, 2)
	assert.Same(t, dbs["r"], route.Reads[1])
}

func testPool(t testing.TB, cfg pgfx.Config, opts ...pgfx.Option) *pgxpool.Pool {
	t.Helper()
	var pool *pgxpool.Pool

	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		pgfx.Module,
		pgfx.Options(opts...),

		fx.Populate(
			&pool,
		),
	)
	require.NoError(t, app.Start(t.Context()))
	t.Cleanup(func() {
		assert.NoError(t, app.Stop(context.Background()))
	})

	return pool
}

func TestUpdatePreservesPrimary(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "primary", "other")
	r := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:primary", "a:0-3"))
	require.ErrorIs(t, r.Update(makeLayout(t, 2, 4, "a:other", "a:0-3")), shard.ErrLayout)
	require.EqualValues(t, 1, r.Version())
	require.Same(t, dbs["primary"], r.Shards()[0].Primary)
	assert.NoError(t, r.Update(makeLayout(t, 2, 4, "a:primary|other", "a:0-3")))
}

func TestLayoutSnapshotOwnership(t *testing.T) {
	nodes := parseNodes(t, "b:b|r;a:a")
	layout, err := shard.MakeLayout(shard.LayoutConfig{
		Version: 1,
		Buckets: 1,
		Nodes:   nodes,
		Ranges:  parseRanges(t, "b:0"),
	})
	require.NoError(t, err)
	require.Equal(t, "b", nodes[0].Shard)
	nodes[0].Replicas[0] = "missing"
	nodes[0].Primary = "missing"

	dbs := makeDBs(t, defaultBreaker, "a", "b", "r")
	router := makeRouter(t, dbs, layout)
	err = router.Update(makeLayout(t, 2, 1, "b:b|missing", "b:0"))
	require.ErrorIs(t, err, shard.ErrLayout)
	route, err := router.Route(0)
	require.NoError(t, err)
	require.EqualValues(t, 1, route.Version)
	require.Len(t, route.Reads, 2)
	require.Same(t, dbs["b"], route.Reads[0])
	require.Same(t, dbs["r"], route.Reads[1])
}
