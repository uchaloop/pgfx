package shard_test

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/shard"
	"go.uber.org/fx"
)

func makeExampleLayout(version int64, ranges ...string) (*shard.Layout, error) {
	cfg := shard.LayoutConfig{
		Version: version,
		Buckets: 1024,
		Nodes: []shard.NodeSpec{
			{Shard: "a", Primary: "a"},
			{Shard: "b", Primary: "b"},
		},
	}
	for _, text := range ranges {
		var spec shard.RangeSpec

		if err := spec.UnmarshalText([]byte(text)); err != nil {
			return nil, err
		}
		cfg.Ranges = append(cfg.Ranges, spec)
	}

	return shard.MakeLayout(cfg)
}

func withExamplePools(run func([]*pgxpool.Pool) error) {
	cfg := pgfx.Config{
		Host:     "localhost:5432",
		Database: "example",
		TLS:      pgfx.TLSConfig{Mode: "disable"},
		Breaker:  pgfx.BreakerConfig{Failures: 2, OpenFor: time.Second},
	}

	var pools []*pgxpool.Pool

	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			fx.Annotate(
				cfg,
				fx.ResultTags(`name:"a"`),
			),
			fx.Annotate(
				cfg,
				fx.ResultTags(`name:"b"`),
			),
		),

		pgfx.ModuleFor("a"),
		pgfx.ModuleFor("b"),

		fx.Invoke(
			fx.Annotate(
				func(group []*pgxpool.Pool) { pools = group },
				fx.ParamTags(`group:"pgfx"`),
			),
		),
	)

	ctx := context.Background()
	if err := app.Start(ctx); err != nil {
		fmt.Println(err)

		return
	}
	defer func() {
		if err := app.Stop(ctx); err != nil {
			fmt.Println(err)
		}
	}()

	if err := run(pools); err != nil {
		fmt.Println(err)
	}
}

func ExampleMakeRouter() {
	withExamplePools(func(pools []*pgxpool.Pool) error {
		layout, err := makeExampleLayout(2, "a>b:0-1023")
		if err != nil {
			return err
		}

		router, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](1024), layout, pools)
		if err != nil {
			return err
		}

		route, err := router.Route(42)
		if err != nil {
			return err
		}

		fmt.Println(route.Version, route.Bucket, route.Writes[0].Shard, route.Writes[1].Shard)

		return nil
	})
	// Output: 2 42 a b
}

func withExampleRouter(run func(*shard.Router[int64]) error) {
	withExamplePools(func(pools []*pgxpool.Pool) error {
		layout, err := makeExampleLayout(2, "a:0-41", "a>b:42", "a:43-1023")
		if err != nil {
			return err
		}

		router, err := shard.MakeRouter(shard.MakeModuloBuckets[int64](1024), layout, pools)
		if err != nil {
			return err
		}

		return run(router)
	})
}

func ExampleRead() {
	withExampleRouter(func(router *shard.Router[int64]) error {
		name, err := shard.Read(
			context.Background(),
			router,
			42,
			func(_ context.Context, db *pgxpool.Pool) (string, error) {
				return pgfx.Name(db), nil
			},
		)
		if err != nil {
			return err
		}

		fmt.Println(name)

		return nil
	})
	// Output: a
}

func ExampleRouter_Write() {
	withExampleRouter(func(router *shard.Router[int64]) error {
		results, err := router.Write(
			context.Background(),
			42,
			func(_ context.Context, db *pgxpool.Pool) error {
				fmt.Println("write to", pgfx.Name(db))

				return nil
			},
		)
		for _, result := range results {
			if result.Err != nil {
				fmt.Println(result.Shard, result.Err)
			}
		}

		if err != nil {
			return err
		}

		return nil
	})
	// Output:
	// write to a
	// write to b
}

func ExamplePartitionBy() {
	withExampleRouter(func(router *shard.Router[int64]) error {
		batch, err := shard.PartitionBy(router, []int64{7, 42, 9}, func(id int64) int64 { return id })
		if err != nil {
			return err
		}

		for _, group := range batch.Groups {
			fmt.Println(group.Target.Shard, group.Items, group.Indexes)
		}

		return nil
	})
	// Output:
	// a [7 42 9] [0 1 2]
	// b [42] [1]
}

func ExampleRouter_Each() {
	withExampleRouter(func(router *shard.Router[int64]) error {
		return router.Each(
			context.Background(),
			2,
			func(_ context.Context, s shard.Shard) error {
				fmt.Println(s.Name)

				return nil
			},
		)
	})
	// Unordered output:
	// a
	// b
}

func ExampleRouter_Update() {
	withExampleRouter(func(router *shard.Router[int64]) error {

		next, err := makeExampleLayout(3, "a:0-1023")
		if err != nil {
			return err
		}

		if err := router.Update(next); err != nil {
			return err
		}

		route, err := router.Route(42)
		if err != nil {
			return err
		}

		fmt.Println(route.Version, len(route.Writes), route.Writes[0].Shard)

		return nil
	})
	// Output: 3 1 a
}
