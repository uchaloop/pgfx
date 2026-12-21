package shard_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/shard"
)

var errApp = errors.New("application error")

type item struct {
	key int64
	tag string
}

func makeRouter(t testing.TB, dbs map[string]*pgxpool.Pool, layout *shard.Layout) *shard.Router[int64] {
	t.Helper()

	router, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](layout.Buckets()), layout, values(dbs))
	require.NoError(t, err)

	return router
}

func makeEachLimitRouter(t *testing.T) *shard.Router[int64] {
	t.Helper()

	return makeRouter(
		t,
		makeDBs(t, defaultBreaker, "a", "b", "c", "d"),
		makeLayout(t, 1, 4, "a:a;b:b;c:c;d:d", "a:0;b:1;c:2;d:3"),
	)
}

func halfOpen(t *testing.T, db *pgxpool.Pool, openFor time.Duration) {
	t.Helper()

	openBreaker(t, db)
	time.Sleep(openFor)
}

func isProbeAvailable(t *testing.T, db *pgxpool.Pool) bool {
	t.Helper()

	_, attempt, err := pgfx.BreakerFor(db).Attempt(t.Context())
	if err != nil {
		return false
	}

	attempt.Release()

	return true
}

func TestWriteActive(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "node1")
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, "node1:node1", "node1:0-3"))

	var got []*pgxpool.Pool

	results, err := router.Write(t.Context(), 1, func(_ context.Context, db *pgxpool.Pool) error {
		got = append(got, db)

		return nil
	})
	require.NoError(t, err)
	require.True(t, slices.Equal(got, []*pgxpool.Pool{dbs["node1"]}))
	assert.Equal(t, []shard.ShardResult{{Shard: "node1"}}, results)
}

func TestWriteMigrationSourceFailure(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "node2", "node3")
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, "node2:node2;node3:node3", "node2>node3:0-3"))

	var got []*pgxpool.Pool

	results, err := router.Write(t.Context(), 1, func(_ context.Context, db *pgxpool.Pool) error {
		got = append(got, db)

		if db == dbs["node2"] {
			return errApp
		}

		return nil
	})

	require.True(t, slices.Equal(got, []*pgxpool.Pool{dbs["node2"], dbs["node3"]}))

	require.Len(t, results, 2)
	require.ErrorIs(t, results[0].Err, errApp)
	require.Nil(t, results[1].Err)

	require.ErrorIs(t, err, errApp)
	assert.Contains(t, err.Error(), "write node2")
}

func TestWriteMigrationTargetOpen(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "node2", "node3")
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, "node2:node2;node3:node3", "node2>node3:0-3"))
	openBreaker(t, dbs["node3"])

	var got []*pgxpool.Pool

	_, err := router.Write(t.Context(), 1, func(_ context.Context, db *pgxpool.Pool) error {
		got = append(got, db)

		return nil
	})

	require.True(t, slices.Equal(got, []*pgxpool.Pool{dbs["node2"]}))
	assert.ErrorIs(t, err, shard.ErrShardUnavailable)
}

func expectPanic(t *testing.T, run func()) {
	t.Helper()

	defer func() {
		assert.NotNil(t, recover())
	}()

	run()
}

func TestWritePanicNeutral(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		breaker := pgfx.BreakerConfig{Failures: 1, OpenFor: 50 * time.Millisecond}
		dbs := makeDBs(t, breaker, "a")
		router := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:a", "a:0-3"))
		halfOpen(t, dbs["a"], breaker.OpenFor)

		expectPanic(t, func() {
			_, _ = router.Write(t.Context(), 1, func(context.Context, *pgxpool.Pool) error {
				panic("boom")
			})
		})

		assert.True(t, isProbeAvailable(t, dbs["a"]))
	})
}

func TestReadSkipsOpenPrimary(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "m", "r")
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:m|r", "a:0-3"))
	openBreaker(t, dbs["m"])

	value, err := shard.Read(t.Context(), router, 1, func(_ context.Context, db *pgxpool.Pool) (string, error) {
		return pgfx.Name(db), nil
	})
	require.NoError(t, err)
	assert.Equal(t, "r", value)
}

func TestReadAllOpen(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "m", "r")
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:m|r", "a:0-3"))
	openBreaker(t, dbs["m"])
	openBreaker(t, dbs["r"])

	var calls int

	_, err := shard.Read(t.Context(), router, 1, func(context.Context, *pgxpool.Pool) (int, error) {
		calls++

		return 0, nil
	})
	require.EqualValues(t, 0, calls)
	require.ErrorIs(t, err, shard.ErrShardUnavailable)
	assert.ErrorIs(t, err, pgfx.ErrBreakerOpen)
}

func TestReadKeepsUnusedProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		breaker := pgfx.BreakerConfig{Failures: 1, OpenFor: 50 * time.Millisecond}
		dbs := makeDBs(t, breaker, "m", "r")
		router := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:m|r", "a:0-3"))
		openBreaker(t, dbs["m"])
		openBreaker(t, dbs["r"])
		time.Sleep(breaker.OpenFor)

		var got []*pgxpool.Pool

		if _, err := shard.Read(t.Context(), router, 1, func(_ context.Context, db *pgxpool.Pool) (int, error) {
			got = append(got, db)

			return 1, nil
		}); err != nil {
			require.NoError(t, err)
		}

		require.True(t, slices.Equal(got, []*pgxpool.Pool{dbs["m"]}))

		assert.True(t, isProbeAvailable(t, dbs["r"]))
	})
}

func TestReadShard(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "m", "r")
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:m|r", "a:0-3"))

	shards := router.Shards()
	require.Len(t, shards, 1)
	require.Same(t, dbs["m"], shards[0].Primary)
	require.True(t, slices.Equal(shards[0].Replicas, []*pgxpool.Pool{dbs["r"]}))

	value, err := shard.ReadFrom(t.Context(), shards[0], func(_ context.Context, db *pgxpool.Pool) (string, error) {
		return pgfx.Name(db), nil
	})
	require.NoError(t, err)
	assert.Equal(t, "m", value)
}

func TestReadPanicNeutral(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		breaker := pgfx.BreakerConfig{Failures: 1, OpenFor: 50 * time.Millisecond}
		dbs := makeDBs(t, breaker, "m")
		router := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:m", "a:0-3"))
		halfOpen(t, dbs["m"], breaker.OpenFor)

		expectPanic(t, func() {
			_, _ = shard.Read(t.Context(), router, 1, func(context.Context, *pgxpool.Pool) (int, error) {
				panic("boom")
			})
		})

		assert.True(t, isProbeAvailable(t, dbs["m"]))
	})
}

func TestReadShardPanicNeutral(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		breaker := pgfx.BreakerConfig{Failures: 1, OpenFor: 50 * time.Millisecond}
		dbs := makeDBs(t, breaker, "m")
		router := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:m", "a:0-3"))
		halfOpen(t, dbs["m"], breaker.OpenFor)

		expectPanic(t, func() {
			_, _ = shard.ReadFrom(t.Context(), router.Shards()[0], func(context.Context, *pgxpool.Pool) (int, error) {
				panic("boom")
			})
		})

		assert.True(t, isProbeAvailable(t, dbs["m"]))
	})
}

func TestReadUsesRouteSnapshot(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b")
	paused, release := make(chan struct{}), make(chan struct{})
	buckets := shard.MakeBuckets(4, func(key int64) int {
		close(paused)
		<-release

		return int(key)
	})
	router, err := shard.MakeRouter(buckets, makeLayout(t, 1, 4, updateNodes, "b:0-3"), values(dbs))
	require.NoError(t, err)
	var releaseOnce sync.Once

	unblock := func() {
		releaseOnce.Do(func() {
			close(release)
		})
	}
	var (
		got  string
		done = make(chan struct{})
	)

	t.Cleanup(func() {
		unblock()

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			assert.Fail(t, "Read did not return")
		}
	})

	go func() {
		defer close(done)

		got, _ = shard.Read(t.Context(), router, 1, func(_ context.Context, db *pgxpool.Pool) (string, error) {
			return pgfx.Name(db), nil
		})
	}()

	<-paused

	for _, layout := range []*shard.Layout{
		makeLayout(t, 2, 4, updateNodes, "b>a:0-3"),
		makeLayout(t, 3, 4, updateNodes, "a:0-3"),
	} {
		assert.NoError(t, router.Update(layout))
	}

	unblock()
	<-done

	assert.Equal(t, "b", got)
}

func TestEachLimitBoundsConcurrency(t *testing.T) {
	router := makeEachLimitRouter(t)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		done := make(chan error, 1)
		var started atomic.Int32

		go func() {
			done <- router.Each(t.Context(), 2, func(context.Context, shard.Shard) error {
				started.Add(1)
				<-release

				return nil
			})
		}()
		synctest.Wait()

		for want := int32(2); want <= 4; want++ {
			require.Equal(t, want, started.Load())
			release <- struct{}{}
			synctest.Wait()
		}

		release <- struct{}{}
		require.NoError(t, <-done)
	})
}

func TestEachLimitVisitsEveryShardOnce(t *testing.T) {
	router := makeEachLimitRouter(t)
	names := make(chan string, 4)
	err := router.Each(t.Context(), 2, func(_ context.Context, s shard.Shard) error {
		select {
		case names <- s.Name:
		default:
			return errors.New("unexpected extra shard")
		}

		return nil
	})
	require.NoError(t, err)
	close(names)
	var visited []string

	for name := range names {
		visited = append(visited, name)
	}

	require.ElementsMatch(t, []string{"a", "b", "c", "d"}, visited)
}

func TestEachLimitWaitsForLastHandler(t *testing.T) {
	router := makeEachLimitRouter(t)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		done := make(chan error, 1)
		var completed atomic.Int32

		go func() {
			done <- router.Each(t.Context(), 2, func(_ context.Context, s shard.Shard) error {
				if s.Name == "d" {
					<-release
				}

				completed.Add(1)

				return nil
			})
		}()
		synctest.Wait()
		assert.Equal(t, int32(3), completed.Load())
		select {
		case <-done:
			close(release)
			require.Fail(t, "Each returned before the last handler finished")
		default:
		}

		close(release)
		require.NoError(t, <-done)
		require.Equal(t, int32(4), completed.Load())
	})
}

func TestEach(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b", "c")
	router := makeRouter(t, dbs, makeLayout(t, 1, 3, "a:a;b:b;c:c", "a:0;b:1;c:2"))
	openBreaker(t, dbs["c"])

	var (
		mu     sync.Mutex
		called []string
	)

	err := router.Each(t.Context(), 0, func(_ context.Context, s shard.Shard) error {
		mu.Lock()
		called = append(called, s.Name)
		mu.Unlock()

		if s.Name == "b" {
			return errApp
		}

		return nil
	})

	slices.Sort(called)

	require.Equal(t, []string{"a", "b", "c"}, called)
	require.ErrorIs(t, err, errApp)
	assert.Contains(t, err.Error(), "shard b")
}

func TestEachReadShardPrimaryDown(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "m", "r")
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, "a:m|r", "a:0-3"))
	openBreaker(t, dbs["m"])

	var got string

	err := router.Each(t.Context(), 1, func(ctx context.Context, s shard.Shard) error {
		var err error

		if got, err = shard.ReadFrom(
			ctx,
			s,
			func(_ context.Context, db *pgxpool.Pool) (string, error) { return pgfx.Name(db), nil },
		); err != nil {
			return err
		}

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, "r", got)

	assert.False(t, isProbeAvailable(t, dbs["m"]))
}

func itemKey(it item) int64 { return it.key }

func TestPartitionMigrating(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b")
	router := makeRouter(t, dbs, makeLayout(t, 4, 4, updateNodes, "a:0-1;a>b:2-3"))

	items := []item{{key: 0}, {key: 1}, {key: 2}, {key: 3}}

	partition, err := shard.PartitionBy(router, items, itemKey)
	require.NoError(t, err)

	require.EqualValues(t, 4, partition.Version)
	require.Len(t, partition.Groups, 2)

	a, b := partition.Groups[0], partition.Groups[1]

	require.Equal(t, "a", a.Target.Shard)
	require.Equal(t, []int{0, 1, 2, 3}, a.Indexes)
	require.Equal(t, items, a.Items)

	require.Equal(t, "b", b.Target.Shard)
	require.Same(t, dbs["b"], b.Target.DB)
	assert.Equal(t, []int{2, 3}, b.Indexes)
}

func TestPartitionSingleSnapshot(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b")
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, "b:b", "b:0-3"))

	called, release := make(chan struct{}), make(chan struct{})

	var once sync.Once

	key := func(it item) int64 {
		once.Do(func() {
			close(called)
			<-release
		})

		return it.key
	}

	type result struct {
		partition shard.Partition[item]
		err       error
	}

	done := make(chan result, 1)

	go func() {
		partition, err := shard.PartitionBy(router, []item{{key: 0}, {key: 3}}, key)
		done <- result{partition: partition, err: err}
	}()

	<-called

	require.NoError(t, router.Update(makeLayout(t, 2, 4, updateNodes, "b>a:0-3")))

	close(release)

	got := <-done
	require.Nil(t, got.err)
	require.EqualValues(t, 1, got.partition.Version)
	require.Len(t, got.partition.Groups, 1)
	assert.Equal(t, "b", got.partition.Groups[0].Target.Shard)
	assert.Same(t, dbs["b"], got.partition.Groups[0].Target.DB)
}

func TestPartitionOutOfRange(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a")
	router, err := shard.MakeRouter(
		shard.MakeBuckets(4, func(k int64) int { return int(k) }),
		makeLayout(t, 1, 4, "a:a", "a:0-3"),
		values(dbs),
	)
	require.NoError(t, err)

	partition, err := shard.PartitionBy(router, []item{{key: 1}, {key: 9}}, itemKey)
	require.ErrorIs(t, err, shard.ErrLayout)
	require.Nil(t, partition.Groups)
	assert.EqualValues(t, 0, partition.Version)
}

func TestPartitionOrder(t *testing.T) {
	router := makeRouter(t, makeDBs(t, defaultBreaker, "a", "b"), makeLayout(t, 1, 4, updateNodes, "a:0-1;b:2-3"))

	partition, err := shard.PartitionBy(
		router,
		[]item{{key: 3, tag: "x"}, {key: 0, tag: "y"}, {key: 2, tag: "z"}},
		itemKey,
	)
	require.NoError(t, err)

	require.Equal(t, "a", partition.Groups[0].Target.Shard)
	require.Equal(t, "b", partition.Groups[1].Target.Shard)

	tags := []string{partition.Groups[1].Items[0].tag, partition.Groups[1].Items[1].tag}
	require.Equal(t, []string{"x", "z"}, tags)
}

func TestPartitionEmpty(t *testing.T) {
	router := makeRouter(t, makeDBs(t, defaultBreaker, "a"), makeLayout(t, 5, 4, "a:a", "a:0-3"))

	for _, items := range [][]item{nil, {}} {
		partition, err := shard.PartitionBy(router, items, itemKey)
		require.NoError(t, err)
		require.EqualValues(t, 5, partition.Version)
		assert.Len(t, partition.Groups, 0)
	}
}

func TestPartitionKeepsDuplicates(t *testing.T) {
	router := makeRouter(t, makeDBs(t, defaultBreaker, "a"), makeLayout(t, 1, 4, "a:a", "a:0-3"))

	partition, err := shard.PartitionBy(router, []item{{key: 1, tag: "v1"}, {key: 1, tag: "v2"}}, itemKey)
	require.NoError(t, err)

	group := partition.Groups[0]
	require.Len(t, group.Items, 2)
	assert.Equal(t, []int{0, 1}, group.Indexes)
}

func TestWriteCancellation(t *testing.T) {
	dbs := makeDBs(t, pgfx.BreakerConfig{}, "a", "b")
	router := makeRouter(t, dbs, makeLayout(t, 1, 1, updateNodes, "a>b:0"))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	calls := 0
	results, err := router.Write(ctx, 0, func(_ context.Context, pool *pgxpool.Pool) error {
		calls++
		require.Same(t, dbs["a"], pool)
		cancel()

		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, results, 2)
	require.NoError(t, results[0].Err)
	require.ErrorIs(t, results[1].Err, context.Canceled)
	require.Equal(t, 1, calls)

	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()

	results, err = router.Write(expired, 0, func(context.Context, *pgxpool.Pool) error { panic("expired write") })
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, results, 2)
	for _, result := range results {
		require.ErrorIs(t, result.Err, context.DeadlineExceeded)
	}
}

func TestEachCancellation(t *testing.T) {
	router := makeEachLimitRouter(t)
	failure := errors.New("handler failed")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	calls := 0
	err := router.Each(ctx, 1, func(context.Context, shard.Shard) error {
		calls++
		cancel()

		return failure
	})
	require.Equal(t, 1, calls)
	require.ErrorIs(t, err, failure)
	require.ErrorIs(t, err, context.Canceled)
	err = router.Each(ctx, 2, func(context.Context, shard.Shard) error { panic("canceled") })
	require.ErrorIs(t, err, context.Canceled)

	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()

		var finished atomic.Int32

		err := router.Each(ctx, 2, func(ctx context.Context, s shard.Shard) error {
			<-ctx.Done()
			finished.Add(1)
			if s.Name == "a" {
				return failure
			}

			return nil
		})
		require.ErrorIs(t, err, failure)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.EqualValues(t, 2, finished.Load())
	})
}

func TestEachPanicOrder(t *testing.T) {
	router := makeEachLimitRouter(t)
	for _, limit := range []int{1, 2, 0} {
		var finished atomic.Int32

		require.PanicsWithValue(t, "a", func() {
			_ = router.Each(t.Context(), limit, func(_ context.Context, s shard.Shard) error {
				defer finished.Add(1)
				panic(s.Name)
			})
		})
		require.EqualValues(t, 4, finished.Load())
	}
}

func TestPartitionOwnership(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b", "r")
	router := makeRouter(t, dbs, makeLayout(t, 1, 1, "a:a|r;b:b", "a>b:0"))
	route, err := router.Route(0)
	require.NoError(t, err)
	route.Reads[0] = nil
	router.Shards()[0].Replicas[0] = nil
	route, err = router.Route(0)
	require.NoError(t, err)
	require.Same(t, dbs["a"], route.Reads[0])
	require.Same(t, dbs["r"], route.Reads[1])
	calls := 0
	batch, err := shard.PartitionBy(router, []int64{1, 2}, func(id int64) int64 { calls++; return id })
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Len(t, batch.Groups, 2)
	for _, group := range batch.Groups {
		require.Equal(t, 2, cap(group.Items))
		require.Equal(t, 2, cap(group.Indexes))
	}
	batch.Groups[0].Items[0] = 0
	batch.Groups[0].Indexes[0] = 1
	require.EqualValues(t, 1, batch.Groups[1].Items[0])
	require.Zero(t, batch.Groups[1].Indexes[0])
}

func TestEachSnapshotUpdate(t *testing.T) {
	dbs := makeDBs(t, defaultBreaker, "a", "b", "c", "r")
	router := makeRouter(t, dbs, makeLayout(t, 1, 2, "c:c|r;b:b", "b:0;c:1"))
	next := makeLayout(t, 2, 2, "a:a;b:b;c:c|r", "b:0;c:1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var names []string

	err := router.Each(ctx, 1, func(_ context.Context, s shard.Shard) error {
		names = append(names, s.Name)
		if s.Name == "b" {
			return router.Update(next)
		}
		require.Same(t, dbs["c"], s.Primary)
		require.Len(t, s.Replicas, 1)
		s.Replicas[0] = nil
		cancel()

		return nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"b", "c"}, names)
	require.Same(t, dbs["r"], router.Shards()[2].Replicas[0])
}
