package shard

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx"
)

// ShardResult is the outcome of a write on one shard.
type ShardResult struct {
	Shard string
	Err   error
}

// Partition is a batch grouped by write destination, built from one layout
// snapshot.
type Partition[T any] struct {
	// Version is the layout version the batch was grouped with; groups that
	// are not written yet belong to operations of this version.
	Version int64
	// Groups has one group per destination shard, sorted by shard name.
	Groups []Group[T]
}

// Group is the part of a batch that goes to one shard.
type Group[T any] struct {
	// Target is the destination; the caller runs Target.Attempt.
	Target Target
	// Items are the batch items for this shard, in input order.
	Items []T
	// Indexes are the positions of Items in the input slice.
	Indexes []int
}

// Write runs write on every shard the key's route writes to, in order: the
// source, then the target while the bucket is migrating. Each call runs inside
// the shard's Attempt and reports its error with Done, so a transaction inside
// write counts as one operation. A failure on the source does not stop the
// target while ctx remains active. Skipped destinations report ctx.Err().
// A shard whose breaker refuses is skipped with an error matching
// ErrShardUnavailable. The error joins the failures as "write <shard>: …".
//
// Writes on different shards are not atomic. write must be safe to retry and,
// for concurrent changes to one key, ordered by a version check in SQL or by
// per-key serialization; see the package documentation.
func (r *Router[K]) Write(
	ctx context.Context,
	key K,
	write func(context.Context, *pgxpool.Pool) error,
) ([]ShardResult, error) {
	layout := r.layout.Load()
	_, place, err := r.placement(layout, key)
	if err != nil {
		return nil, err
	}

	targets := layout.writes(place)
	results := make([]ShardResult, 0, len(targets))

	var failures []error

	for _, target := range targets {
		err := runAttempt(ctx, target, write)
		results = append(results, ShardResult{Shard: target.Shard, Err: err})

		if err != nil {
			failures = append(failures, fmt.Errorf("write %s: %w", target.Shard, err))
		}
	}

	return results, errors.Join(failures...)
}

// Read reads the key on its source shard: the primary first, then the replicas,
// moving on when a connection is unavailable or its breaker refuses (see
// pgfx.IsUnavailable). Each read runs inside the connection's Attempt.
// When every connection refuses, the error matches ErrShardUnavailable.
// Replica data may lag behind the primary.
func Read[T, K any](
	ctx context.Context,
	r *Router[K],
	key K,
	read func(context.Context, *pgxpool.Pool) (T, error),
) (T, error) {
	layout := r.layout.Load()
	_, place, err := r.placement(layout, key)
	if err != nil {
		var zero T

		return zero, err
	}

	return readDBs(ctx, layout.pools[place.source], read)
}

// ReadFrom tries the primary of s first, then its replicas.
func ReadFrom[T any](ctx context.Context, s Shard, read func(context.Context, *pgxpool.Pool) (T, error)) (T, error) {
	return readDBs(ctx, append([]*pgxpool.Pool{s.Primary}, s.Replicas...), read)
}

// Each calls fn for every shard of the current layout, at most limit at a time
// (limit < 1 runs all at once), and waits for all of them. It does not consult
// breakers: fn chooses Target.Attempt for writes or [ReadFrom] for reads, so a
// shard with a failed primary can still be read from its replicas. The error
// joins the failures as "shard <name>: …". A panic in fn is re-raised after
// all started calls have returned. Cancellation skips pending shards and adds
// ctx.Err() if any were skipped. Errors and panics are inspected in shard order.
// Callbacks must return or panic and must not call runtime.Goexit.
func (r *Router[K]) Each(ctx context.Context, limit int, fn func(context.Context, Shard) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	layout := r.layout.Load()
	n := len(layout.nodes)
	if limit < 1 || limit > n {
		limit = n
	}

	type result struct {
		err        error
		panicValue any
	}

	results := make([]result, n)
	var skipped atomic.Bool

	run := func(i int) (isStarted bool) {
		if ctx.Err() != nil {
			skipped.Store(true)

			return false
		}

		isStarted = true
		defer func() { results[i].panicValue = recover() }()

		node := layout.shard(i)
		if err := fn(ctx, node); err != nil {
			results[i].err = fmt.Errorf("shard %s: %w", node.Name, err)
		}

		return true
	}

	if limit == 1 {
		for i := range n {
			if !run(i) {
				break
			}
		}
	} else {
		var (
			wg   sync.WaitGroup
			next atomic.Int64
		)

		for range limit {
			wg.Go(func() {
				for {
					i := int(next.Add(1)) - 1
					if i >= n || !run(i) {
						return
					}
				}
			})
		}
		wg.Wait()
	}

	var failures []error

	for _, res := range results {
		if res.panicValue != nil {
			panic(res.panicValue)
		}
		if res.err != nil {
			failures = append(failures, res.err)
		}
	}

	err := errors.Join(failures...)
	if skipped.Load() && !errors.Is(err, ctx.Err()) {
		if err == nil {
			return ctx.Err()
		}

		return errors.Join(err, ctx.Err())
	}

	if err != nil {
		return err
	}

	return nil
}

// PartitionBy groups items by the shards their keys write to, using one layout
// snapshot taken before the first key call. While a bucket migrates, its items
// appear in the source and the target group. It only groups: no SQL, no
// Attempt, no retries, and no execution order between groups - unlike Write,
// the caller may write the target before the source.
//
// Items and Indexes are new slices, but items are copied shallowly: pointers,
// maps and slices inside T stay shared, and the caller must not change them
// concurrently. Duplicate keys are kept; a batched INSERT … ON CONFLICT DO
// UPDATE fails when one key appears twice, so collapse duplicates first -
// keeping the highest version is valid only for full snapshots, not for
// deltas or increments. Any bucket outside the layout rejects the whole batch
// with ErrLayout. key must be non-nil.
func PartitionBy[T, K any](r *Router[K], items []T, key func(T) K) (Partition[T], error) {
	layout := r.layout.Load()
	indexes := make([]int, len(layout.nodes)+1)
	placements := make([]bucketPlacement, len(items))
	count := 0
	for i, item := range items {
		_, place, err := r.placement(layout, key(item))
		if err != nil {
			return Partition[T]{}, err
		}

		placements[i] = place
		for _, id := range [2]shardID{place.source, place.target} {
			if id == 0 {
				continue
			}
			if indexes[id] == 0 {
				count++
			}
			indexes[id]++
		}
	}

	groups := make([]Group[T], 0, count)
	for id, size := range indexes {
		if size == 0 {
			continue
		}
		indexes[id] = len(groups)
		groups = append(groups, Group[T]{
			Target:  Target{Shard: layout.nodes[id-1].Shard, DB: layout.pools[id][0]},
			Items:   make([]T, 0, size),
			Indexes: make([]int, 0, size),
		})
	}

	for i, place := range placements {
		for _, id := range [2]shardID{place.source, place.target} {
			if id == 0 {
				continue
			}
			group := &groups[indexes[id]]
			group.Items = append(group.Items, items[i])
			group.Indexes = append(group.Indexes, i)
		}
	}

	return Partition[T]{Version: layout.Version(), Groups: groups}, nil
}

func runAttempt(ctx context.Context, target Target, fn func(context.Context, *pgxpool.Pool) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	ctx, attempt, err := target.Attempt(ctx)
	if err != nil {
		return err
	}

	defer attempt.Release()

	err = fn(ctx, target.DB)
	attempt.Done(err)

	if err != nil {
		return err
	}

	return nil
}

func readDBs[T any](
	ctx context.Context,
	dbs []*pgxpool.Pool,
	read func(context.Context, *pgxpool.Pool) (T, error),
) (T, error) {
	var isAttempted bool

	value, err := pgfx.ReadWithFallback(
		ctx,
		dbs,
		func(ctx context.Context, pool *pgxpool.Pool) (T, error) {
			isAttempted = true

			return read(ctx, pool)
		},
	)
	if !isAttempted && errors.Is(err, pgfx.ErrBreakerOpen) {
		return value, fmt.Errorf("%w: %w", ErrShardUnavailable, err)
	}

	return value, err
}
