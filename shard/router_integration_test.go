//go:build integration

package shard_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/puddle/v2"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/pgfxtest"
	"github.com/uchaloop/pgfx/shard"
	"go.uber.org/fx"
)

const upsertItem = `
INSERT INTO items (id, v, version)
VALUES ($1, $2, $3)
ON CONFLICT (id)
DO UPDATE
SET
    v = EXCLUDED.v,
    version = EXCLUDED.version
WHERE items.version < EXCLUDED.version
`

func makeSchemaShards(t *testing.T) map[string]*pgxpool.Pool {
	t.Helper()

	cfg := integrationConfig(t)

	admin := testPool(t, cfg)
	for _, schema := range []string{"shard_a", "shard_b"} {
		if _, err := admin.Exec(t.Context(), `
DROP SCHEMA IF EXISTS `+schema+` CASCADE;

CREATE SCHEMA `+schema+`;

CREATE TABLE `+schema+`.items (
    id bigint PRIMARY KEY,
    v int NOT NULL,
    version bigint NOT NULL
)
`); err != nil {
			t.Fatal(err)
		}
	}

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		_, _ = admin.Exec(ctx, "DROP SCHEMA IF EXISTS shard_a CASCADE; DROP SCHEMA IF EXISTS shard_b CASCADE")
	})

	dbs := make(map[string]*pgxpool.Pool, 2)

	for _, name := range []string{"a", "b"} {
		db := testPool(t, cfg, pgfx.WithName(name), pgfx.WithRuntimeParam("search_path", "shard_"+name))
		dbs[name] = db
	}

	return dbs
}

func integrationConfig(t *testing.T) pgfx.Config {
	t.Helper()

	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		t.Skip("PGFX_TEST_HOST is not set")
	}

	cfg, err := pgfxtest.Config()
	if err != nil {
		t.Fatal(err)
	}

	cfg.Breaker = pgfx.BreakerConfig{Failures: 2, OpenFor: time.Minute}
	cfg.Timeouts.Connect = time.Second

	return cfg
}

func versionOf(t *testing.T, db *pgxpool.Pool, id int64) int64 {
	t.Helper()

	version, err := pgfx.FetchOptionalRow[struct {
		Version int64 `db:"version"`
	}](t.Context(), db, "SELECT version FROM items WHERE id = $1", id)
	if err != nil {
		t.Fatal(err)
	}

	if version == nil {
		return 0
	}

	return version.Version
}

func TestRouterIntegration(t *testing.T) {
	dbs := makeSchemaShards(t)
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, updateNodes, "a:0-1;b:2-3"))

	write := func(id int64) error {
		if _, err := router.Write(t.Context(), id, func(ctx context.Context, db *pgxpool.Pool) error {
			if _, err := db.Exec(ctx, upsertItem, id, 1, 1); err != nil {
				return err
			}

			return nil
		}); err != nil {
			return err
		}

		return nil
	}

	if err := router.Update(makeLayout(t, 2, 4, updateNodes, "a:0-1;b>a:2-3")); err != nil {
		t.Fatal(err)
	}

	if err := write(2); err != nil {
		t.Fatal(err)
	}

	if versionOf(t, dbs["a"], 2) != 1 || versionOf(t, dbs["b"], 2) != 1 {
		t.Fatal("a migrating write did not reach both shards")
	}

	name, err := shard.Read(
		t.Context(),
		router,
		2,
		func(_ context.Context, db *pgxpool.Pool) (string, error) { return pgfx.Name(db), nil },
	)
	if err != nil || name != "b" {
		t.Fatalf("read from %q, err %v", name, err)
	}

	if err := router.Update(makeLayout(t, 3, 4, updateNodes, "a:0-3")); err != nil {
		t.Fatal(err)
	}

	if err := write(3); err != nil {
		t.Fatal(err)
	}

	if versionOf(t, dbs["a"], 3) != 1 || versionOf(t, dbs["b"], 3) != 0 {
		t.Fatal("an active write touched the old shard")
	}

	counts := make(map[string]int64)

	err = router.Each(t.Context(), 1, func(ctx context.Context, s shard.Shard) error {
		count, err := pgfx.FetchValue[int64](ctx, s.Primary, "SELECT COUNT(*) FROM items")
		if err != nil {
			return err
		}

		counts[s.Name] = count

		return nil
	})

	if err != nil || counts["a"] != 2 || counts["b"] != 1 {
		t.Fatalf("counts %v, err %v", counts, err)
	}
}

func TestWriteConvergesWithVersion(t *testing.T) {
	dbs := makeSchemaShards(t)
	router := makeRouter(t, dbs, makeLayout(t, 1, 4, updateNodes, "a>b:0-3"))

	const id = 1

	firstPaused, secondDone := make(chan struct{}), make(chan struct{})
	errs := make(chan error, 2)

	write := func(version int64, beforeTarget func()) {
		_, err := router.Write(t.Context(), id, func(ctx context.Context, db *pgxpool.Pool) error {
			if db == dbs["b"] && beforeTarget != nil {
				beforeTarget()
			}

			if _, err := db.Exec(ctx, upsertItem, id, version, version); err != nil {
				return err
			}

			return nil
		})
		errs <- err
	}

	go write(1, func() {
		close(firstPaused)
		<-secondDone
	})

	<-firstPaused
	write(2, nil)
	close(secondDone)

	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}

	if versionOf(t, dbs["a"], id) != 2 || versionOf(t, dbs["b"], id) != 2 {
		t.Fatalf("shards diverged: a=%d b=%d", versionOf(t, dbs["a"], id), versionOf(t, dbs["b"], id))
	}
}

func TestRouterTwoInstancesIntegration(t *testing.T) {
	cfgA := integrationConfig(t)

	hostB := os.Getenv("PGFX_TEST_HOST_B")
	if len(hostB) == 0 {
		t.Skip("PGFX_TEST_HOST_B is not set")
	}

	cfgB, cfgC := cfgA, cfgA
	cfgB.Host = hostB
	cfgC.Host = "127.0.0.1:55435"

	var router *shard.Router[int64]

	opts := fx.Options(
		fx.NopLogger,

		fx.Supply(
			fx.Annotate(
				cfgA,
				fx.ResultTags(`name:"a"`),
			),
			fx.Annotate(
				cfgB,
				fx.ResultTags(`name:"b"`),
			),
			fx.Annotate(
				cfgC,
				fx.ResultTags(`name:"c"`),
			),
		),

		pgfx.ModuleFor("a"),
		pgfx.ModuleFor("b"),
		pgfx.ModuleFor("c"),

		fx.Invoke(
			fx.Annotate(
				func(dbs []*pgxpool.Pool) error {
					layout, err := shard.MakeLayout(shard.LayoutConfig{
						Version: 1,
						Buckets: 3,
						Nodes:   parseNodes(t, "a:a;b:b;c:c"),
						Ranges:  parseRanges(t, "a:0;b:1;c:2"),
					})
					if err != nil {
						return err
					}

					if router, err = shard.MakeRouter(shard.MakeModuloBuckets[int64](3), layout, dbs); err != nil {
						return err
					}

					return nil
				},
				fx.ParamTags(`group:"pgfx"`),
			),
		),
	)

	startCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	app := fx.New(
		opts,
	)
	err := app.Start(startCtx)
	if err != nil {
		t.Fatalf("start with shard c down: %v", err)
	}

	t.Cleanup(func() {
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		require.NoError(t, app.Stop(stop))
		for _, node := range router.Shards() {
			require.ErrorIs(t, node.Primary.Ping(stop), puddle.ErrClosedPool)
		}
	})

	ping := func(ctx context.Context, db *pgxpool.Pool) error {
		if _, err := db.Exec(ctx, "SELECT 1"); err != nil {
			return err
		}

		return nil
	}

	for _, key := range []int64{0, 1} {
		if _, err := router.Write(t.Context(), key, ping); err != nil {
			t.Fatalf("key %d: %v", key, err)
		}
	}

	for range 2 {
		if _, err := router.Write(t.Context(), 2, ping); err == nil {
			t.Fatal("a write to the down shard succeeded")
		}
	}

	route, err := router.Route(2)
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := route.Writes[0].Attempt(t.Context()); !errors.Is(err, shard.ErrShardUnavailable) {
		t.Fatalf("Attempt on the down shard = %v", err)
	}

	err = router.Each(t.Context(), 2, func(ctx context.Context, s shard.Shard) error {
		ctx, attempt, err := shard.Target{Shard: s.Name, DB: s.Primary}.Attempt(ctx)
		if err != nil {
			return err
		}

		err = ping(ctx, s.Primary)
		attempt.Done(err)
		if err != nil {
			return err
		}

		return nil
	})
	if !errors.Is(err, shard.ErrShardUnavailable) || !strings.Contains(err.Error(), "shard c") ||
		strings.Contains(err.Error(), "shard a") || strings.Contains(err.Error(), "shard b") {
		t.Fatalf("Each = %v", err)
	}
}

func TestPartitionPartialSuccess(t *testing.T) {
	ctx := t.Context()
	dbs := makeSchemaShards(t)
	layout := makeLayout(t, 1, 4, updateNodes, "a>b:0;a:1;b:2-3")
	router := makeRouter(t, dbs, layout)
	batch, err := shard.PartitionBy(router, []int64{0, 1, 2}, func(id int64) int64 { return id })
	require.NoError(t, err)
	require.Len(t, batch.Groups, 2)
	require.Equal(t, []int{0, 1}, batch.Groups[0].Indexes)
	require.Equal(t, []int{0, 2}, batch.Groups[1].Indexes)

	require.NoError(t, pgfx.Exec(ctx, dbs["b"], "INSERT INTO items VALUES (2, 1, 1)"))
	write := func(group shard.Group[int64]) error {
		ctx, attempt, err := group.Target.Attempt(ctx)
		if err != nil {
			return err
		}
		defer attempt.Release()

		err = pgx.BeginFunc(
			ctx,
			group.Target.DB,
			func(tx pgx.Tx) error {
				for _, id := range group.Items {
					if err := pgfx.Exec(ctx, tx, "INSERT INTO items VALUES ($1, 1, 2)", id); err != nil {
						return err
					}
				}

				return nil
			},
		)
		attempt.Done(err)
		if err != nil {
			return err
		}

		return nil
	}

	require.NoError(t, write(batch.Groups[0]))
	require.Equal(t, pgerrcode.UniqueViolation, pgfx.SQLState(write(batch.Groups[1])))
	require.Equal(t, int64(2), versionOf(t, dbs["a"], 0))
	require.Equal(t, int64(2), versionOf(t, dbs["a"], 1))
	require.Zero(t, versionOf(t, dbs["b"], 0))
	require.Equal(t, int64(1), versionOf(t, dbs["b"], 2))

	require.NoError(t, pgfx.ExecOne(ctx, dbs["b"], "DELETE FROM items WHERE id = 2"))
	require.NoError(t, write(batch.Groups[1]))
	require.Equal(t, int64(2), versionOf(t, dbs["b"], 0))
	require.Equal(t, int64(2), versionOf(t, dbs["b"], 2))
}
