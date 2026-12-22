package shard_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx/shard"
)

func BenchmarkRouting(b *testing.B) {
	dbs := makeDBs(b, defaultBreaker, "a", "r", "b")
	router := makeRouter(b, dbs, makeLayout(b, 1, 1024, "a:a|r;b:b", "a:0-499;a>b:500-511;b:512-1023"))
	ctx := b.Context()
	read := func(context.Context, *pgxpool.Pool) (int, error) { return 1, nil }
	write := func(context.Context, *pgxpool.Pool) error { return nil }
	tests := []struct {
		name string
		key  int64
	}{
		{name: "active", key: 42},
		{name: "moving", key: 501},
	}

	for _, tt := range tests {
		b.Run(tt.name+"/Route", func(b *testing.B) {
			for b.Loop() {
				if _, err := router.Route(tt.key); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tt.name+"/Read", func(b *testing.B) {
			for b.Loop() {
				if _, err := shard.Read(ctx, router, tt.key, read); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(tt.name+"/Write", func(b *testing.B) {
			for b.Loop() {
				if _, err := router.Write(ctx, tt.key, write); err != nil {
					b.Fatal(err)
				}
			}
		})
	}

	b.Run("Partition", func(b *testing.B) {
		items := make([]int64, 1024)
		for i := range items {
			items[i] = int64(i)
		}

		for b.Loop() {
			if _, err := shard.PartitionBy(router, items, func(k int64) int64 { return k }); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkEach(b *testing.B) {
	dbs := makeDBs(b, defaultBreaker, "a", "b", "c", "d")
	router := makeRouter(b, dbs, makeLayout(b, 1, 4, "a:a;b:b;c:c;d:d", "a:0;b:1;c:2;d:3"))
	visit := func(context.Context, shard.Shard) error { return nil }
	tests := []struct {
		name  string
		limit int
	}{
		{name: "serial", limit: 1},
		{name: "bounded", limit: 2},
		{name: "all"},
	}

	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			for b.Loop() {
				if err := router.Each(b.Context(), tt.limit, visit); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkMakeLayout(b *testing.B) {
	tests := []struct {
		name           string
		nodes, buckets int
		invalidate     func(*testing.B, *shard.LayoutConfig)
	}{
		{name: "small", nodes: 6, buckets: 1024},
		{name: "medium", nodes: 256, buckets: 16384},
		{name: "many", nodes: 4096, buckets: 65536},
		{name: "max", nodes: 6, buckets: 1 << 20},
		{
			name: "unknown", nodes: 6, buckets: 1 << 20,
			invalidate: func(_ *testing.B, cfg *shard.LayoutConfig) { cfg.Ranges[0].Shard = "ghost" },
		},
		{
			name: "outside", nodes: 6, buckets: 1024,
			invalidate: func(b *testing.B, cfg *shard.LayoutConfig) {
				ranges := make([]string, 200)
				for i := range ranges {
					ranges[i] = fmt.Sprint(cfg.Buckets + 2*i)
				}
				cfg.Ranges = append(cfg.Ranges, parseRanges(b, "s00000:"+strings.Join(ranges, ","))...)
			},
		},
		{
			name: "overlap", nodes: 6, buckets: 1024,
			invalidate: func(_ *testing.B, cfg *shard.LayoutConfig) { cfg.Ranges = append(cfg.Ranges, cfg.Ranges[0]) },
		},
	}

	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			cfg := shard.LayoutConfig{Buckets: tt.buckets}
			for i := range tt.nodes {
				name := fmt.Sprintf("s%05d", i)
				node := shard.NodeSpec{Shard: name, Primary: name + "p", Replicas: []string{name + "r"}}
				cfg.Nodes = append(cfg.Nodes, node)
				bounds := fmt.Sprintf("%d-%d", i*tt.buckets/tt.nodes, (i+1)*tt.buckets/tt.nodes-1)
				cfg.Ranges = append(cfg.Ranges, parseRanges(b, name+":"+bounds)...)
			}
			rng := rand.New(rand.NewPCG(1, 2))
			rng.Shuffle(len(cfg.Nodes), func(i, j int) { cfg.Nodes[i], cfg.Nodes[j] = cfg.Nodes[j], cfg.Nodes[i] })
			isInvalid := tt.invalidate != nil
			if isInvalid {
				tt.invalidate(b, &cfg)
			}

			b.ReportAllocs()
			for b.Loop() {
				if _, err := shard.MakeLayout(cfg); (err != nil) != isInvalid {
					b.Fatalf("unexpected layout result: %v", err)
				}
			}
		})
	}
}
