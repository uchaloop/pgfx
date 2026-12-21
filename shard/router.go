package shard

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx"
)

// ErrShardUnavailable marks a write refused by its primary breaker or a read
// refused by every breaker before any attempt. The returned error also matches pgfx.ErrBreakerOpen.
var ErrShardUnavailable = errors.New("shard unavailable")

type resolvedLayout struct {
	*Layout
	pools [][]*pgxpool.Pool
}

// Router routes keys to shards with one immutable layout snapshot per call.
// It is safe for concurrent use; Update swaps the layout atomically.
type Router[K any] struct {
	buckets Buckets[K]
	dbs     map[string]*pgxpool.Pool

	mu     sync.Mutex
	layout atomic.Pointer[resolvedLayout]
}

// Route is where one key lives in one layout snapshot.
type Route struct {
	// Version is the version of the layout the route was built from.
	Version int64
	// Bucket is the key's bucket.
	Bucket int
	// Writes are the shards a write goes to: the source, then the target while
	// the bucket is migrating.
	Writes []Target
	// Reads are the source shard's primary, then its replicas.
	Reads []*pgxpool.Pool
}

// Target is a shard to write to and its primary connection.
type Target struct {
	Shard string
	DB    *pgxpool.Pool
}

// Shard is one shard of the current layout.
type Shard struct {
	Name     string
	Primary  *pgxpool.Pool
	Replicas []*pgxpool.Pool
}

// MakeRouter returns a router over layout. buckets and layout must have
// the same positive bucket count. dbs are the pgfx connections, matched by Name: every
// connection the layout references must be present. Breakers are optional.
// Names must be unique and non-empty. Connections the layout
// does not reference yet may be listed for later layouts. MakeRouter changes
// nothing when it fails.
func MakeRouter[K any](buckets Buckets[K], layout *Layout, dbs []*pgxpool.Pool) (*Router[K], error) {
	if layout == nil {
		return nil, fmt.Errorf("%w: nil layout", ErrLayout)
	}

	if buckets.Count() < 1 {
		return nil, fmt.Errorf("%w: bucket count must be positive", ErrLayout)
	}

	if buckets.Count() != layout.Buckets() {
		return nil, fmt.Errorf(
			"%w: buckets count %d differs from layout count %d",
			ErrLayout,
			buckets.Count(),
			layout.Buckets(),
		)
	}

	byName := make(map[string]*pgxpool.Pool, len(dbs))

	for _, db := range dbs {
		if db == nil {
			return nil, errors.New("nil database")
		}

		name := pgfx.Name(db)
		if len(name) == 0 {
			return nil, errors.New("database has no name: create it with ModuleFor or WithName")
		}

		if _, isDuplicate := byName[name]; isDuplicate {
			return nil, fmt.Errorf("database name %s is repeated", name)
		}

		byName[name] = db
	}

	router := &Router[K]{buckets: buckets, dbs: byName}

	snapshot, err := router.bind(layout)
	if err != nil {
		return nil, err
	}

	router.layout.Store(snapshot)

	return router, nil
}

// Update replaces the layout. The new layout must be a permitted transition
// from the current one (ValidateTransition), carry a higher Version, and
// reference only known connections. Concurrent calls are
// serialized; Route never waits for Update.
func (r *Router[K]) Update(layout *Layout) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	current := r.layout.Load()

	if err := ValidateTransition(current.Layout, layout); err != nil {
		return err
	}

	if layout.Version() <= current.Version() {
		return fmt.Errorf("%w: version %d is not newer than %d", ErrLayout, layout.Version(), current.Version())
	}

	snapshot, err := r.bind(layout)
	if err != nil {
		return err
	}

	r.layout.Store(snapshot)

	return nil
}

// Version returns the version of the current layout.
func (r *Router[K]) Version() int64 {
	return r.layout.Load().Version()
}

// Route returns where key lives in the current layout. A bucket outside the
// layout returns an error matching ErrLayout.
func (r *Router[K]) Route(key K) (Route, error) {
	layout := r.layout.Load()
	bucket, place, err := r.placement(layout, key)
	if err != nil {
		return Route{}, err
	}

	return Route{
		Version: layout.Version(),
		Bucket:  bucket,
		Writes:  layout.writes(place),
		Reads:   slices.Clone(layout.pools[place.source]),
	}, nil
}

// Shards returns the shards of the current layout, sorted by name.
func (r *Router[K]) Shards() []Shard {
	layout := r.layout.Load()
	shards := make([]Shard, 0, len(layout.nodes))

	for i := range layout.nodes {
		shards = append(shards, layout.shard(i))
	}

	return shards
}

// Attempt asks the target's primary breaker for a permit; see pgfx.Breaker.
// A refusal matches both ErrShardUnavailable and pgfx.ErrBreakerOpen.
func (t Target) Attempt(ctx context.Context) (context.Context, *pgfx.Attempt, error) {
	ctx, attempt, err := pgfx.BreakerFor(t.DB).Attempt(ctx)
	if err != nil {
		return ctx, nil, fmt.Errorf("%w: %s: %w", ErrShardUnavailable, t.Shard, err)
	}

	return ctx, attempt, nil
}

func (l *resolvedLayout) writes(place bucketPlacement) []Target {
	source := Target{Shard: l.nodes[place.source-1].Shard, DB: l.pools[place.source][0]}
	if place.target == 0 {
		return []Target{source}
	}

	return []Target{
		source,
		{Shard: l.nodes[place.target-1].Shard, DB: l.pools[place.target][0]},
	}
}

func (r *Router[K]) placement(layout *resolvedLayout, key K) (int, bucketPlacement, error) {
	bucket := r.buckets.Bucket(key)
	if bucket < 0 || bucket >= layout.Buckets() {
		return 0, bucketPlacement{}, fmt.Errorf("%w: bucket %d is outside 0-%d", ErrLayout, bucket, layout.Buckets()-1)
	}

	return bucket, layout.placements[bucket], nil
}

func (l *resolvedLayout) shard(i int) Shard {
	pools := l.pools[i+1]

	return Shard{Name: l.nodes[i].Shard, Primary: pools[0], Replicas: slices.Clone(pools[1:])}
}

func (r *Router[K]) bind(layout *Layout) (*resolvedLayout, error) {
	pools := make([][]*pgxpool.Pool, len(layout.nodes)+1)
	for i, node := range layout.nodes {
		names := slices.Concat([]string{node.Primary}, node.Replicas)
		reads := make([]*pgxpool.Pool, len(names))
		for j, name := range names {
			db, ok := r.dbs[name]
			if !ok {
				return nil, fmt.Errorf("%w: connection %s is not among the router's databases", ErrLayout, name)
			}
			reads[j] = db
		}
		pools[i+1] = reads
	}

	return &resolvedLayout{Layout: layout, pools: pools}, nil
}
