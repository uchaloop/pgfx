package shard_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/shard"
)

func TestPhysicalReplica(t *testing.T) {
	ctx := t.Context()
	c := newCluster(t)
	container, primary := c.node(t, "primary")
	code, _, err := container.Exec(
		ctx,
		[]string{"sh", "-ec", `echo 'host replication postgres samenet scram-sha-256' >> "$PGDATA/pg_hba.conf"`},
	)
	require.NoError(t, err)
	require.Zero(t, code)
	require.NoError(t, pgfx.Exec(ctx, primary, "SELECT pg_reload_conf()"))

	const createTable = `
CREATE TABLE items (
    id bigint PRIMARY KEY
)
`

	require.NoError(t, pgfx.Exec(ctx, primary, createTable))
	_, replica := c.node(
		t,
		"standby",
		tc.WithEnv(map[string]string{"PGPASSWORD": c.password}),
		tc.WithEntrypoint("sh", "-ec", `
 chown postgres:postgres "$PGDATA"
 chmod 700 "$PGDATA"
 exec su postgres -c 'pg_basebackup -h primary -U postgres -D "$PGDATA" -R -X stream && exec postgres -D "$PGDATA"'
 `),
	)

	require.NoError(t, pgfx.ExecOne(ctx, primary, "INSERT INTO items VALUES (42)"))

	const checkReplica = `
SELECT
    pg_is_in_recovery()
    AND EXISTS (
        SELECT
        FROM items
        WHERE id = 42
    )
`

	require.Eventually(
		t,
		func() bool {
			ok, err := pgfx.FetchValue[bool](ctx, replica, checkReplica)

			return err == nil && ok
		},
		15*time.Second,
		100*time.Millisecond,
	)
	err = pgfx.Exec(ctx, replica, "SELECT id FROM items FOR UPDATE SKIP LOCKED")
	require.Equal(t, pgerrcode.ReadOnlySQLTransaction, pgfx.SQLState(err))
	nodes := []shard.NodeSpec{{Shard: "a", Primary: "primary", Replicas: []string{"standby"}}}
	r, err := shard.MakeRouter(
		shard.MakeModuloBuckets[int64](1024),
		layout(t, 1, nodes, "a:0-1023"),
		[]*pgxpool.Pool{primary, replica},
	)
	require.NoError(t, err)
	require.NoError(t, container.Stop(ctx, nil))
	primary.Reset()
	id, err := shard.FetchValue[int64](ctx, r, 42, "SELECT id FROM items")
	require.NoError(t, err)
	require.Equal(t, int64(42), id)
	_, err = r.Write(ctx, 42, func(context.Context, *pgxpool.Pool) error {
		t.Fatal("write reached a pool while the primary breaker was open")

		return nil
	})
	require.ErrorIs(t, err, shard.ErrShardUnavailable)
}
