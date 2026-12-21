package shard_test

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/pgfxtest"
	"github.com/uchaloop/secret/v2"
)

type cluster struct {
	network  *tc.DockerNetwork
	password string
}

func (c cluster) node(t *testing.T, name string, opts ...tc.ContainerCustomizer) (*tc.DockerContainer, *pgxpool.Pool) {
	t.Helper()
	container, cfg := c.server(t, name, opts...)

	return container, pgfxtest.PoolWithConfig(t, cfg, pgfx.WithName(name))
}

func (c cluster) server(t *testing.T, name string, opts ...tc.ContainerCustomizer) (*tc.DockerContainer, pgfx.Config) {
	t.Helper()
	ctx := t.Context()
	base := []tc.ContainerCustomizer{
		network.WithNetwork([]string{name}, c.network),
		tc.WithEnv(map[string]string{"POSTGRES_PASSWORD": c.password}),
		tc.WithExposedPorts("5432/tcp"),
		tc.WithWaitStrategy(wait.ForExec([]string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"})),
	}
	container, err := tc.Run(ctx, "postgres:17-alpine", append(base, opts...)...)
	if container != nil {
		t.Cleanup(func() {
			require.NoError(t, tc.TerminateContainer(container))
		})
	}

	require.NoError(t, err)
	addr, err := container.PortEndpoint(ctx, "5432/tcp", "")
	require.NoError(t, err)

	return container, pgfx.Config{
		Host:     addr,
		User:     "postgres",
		Database: "postgres",
		Password: secret.New(c.password),
		TLS:      pgfx.TLSConfig{Mode: "disable"},
		Breaker:  pgfx.BreakerConfig{Failures: 1, OpenFor: time.Second},
	}
}

func newCluster(t *testing.T) cluster {
	t.Helper()
	n, err := network.New(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, n.Remove(context.Background()))
	})

	return cluster{network: n, password: rand.Text()}
}
