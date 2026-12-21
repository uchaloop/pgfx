//go:build integration

package pgfxtest

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx"
)

func TestPoolProviderPostgres(t *testing.T) {
	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		t.Skip("PGFX_TEST_HOST is not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db := Pool(t, pgfx.WithPoolConfig(func(poolCfg *pgxpool.Config) {
		poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			if _, err := conn.Exec(
				ctx,
				"SELECT set_config('application_name', 'pgfx_test_helper', FALSE)",
			); err != nil {
				return err
			}

			return nil
		}
	}))
	got, err := pgfx.FetchValue[string](ctx, db, "SHOW application_name")
	if err != nil || got != "pgfx_test_helper" {
		t.Fatalf("hook: %q, %v", got, err)
	}
}

func TestPoolProviderExplicitStartupPing(t *testing.T) {
	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		t.Skip("PGFX_TEST_HOST is not set")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var acquisitions int

	_, err := openTestPool(t, ctx, pgfx.WithPoolConfig(func(poolCfg *pgxpool.Config) {
		poolCfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
			acquisitions++

			return true, nil
		}
	}))
	if err != nil {
		t.Fatal(err)
	}

	if acquisitions != 1 {
		t.Fatalf("startup ping acquired a connection %d times, want 1", acquisitions)
	}
}

func TestPoolProviderPingFailure(t *testing.T) {
	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		t.Skip("PGFX_TEST_HOST is not set")
	}

	errExpected := errors.New("test hook failed")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, err := openTestPool(t, ctx, pgfx.WithPoolConfig(func(poolCfg *pgxpool.Config) {
		poolCfg.AfterConnect = func(context.Context, *pgx.Conn) error { return errExpected }
	}))
	if db != nil {
		db.Close()
		t.Fatal("failed pool returned")
	}

	if !errors.Is(err, errExpected) {
		t.Fatalf("pool startup: %v", err)
	}
}

func TestPoolProviderCancelled(t *testing.T) {
	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		t.Skip("PGFX_TEST_HOST is not set")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	db, err := openTestPool(t, ctx)
	if db != nil {
		db.Close()
		t.Fatal("pool returned with canceled context")
	}

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("pool startup: %v", err)
	}
}

func TestPoolProviderMaxConns(t *testing.T) {
	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		t.Skip("PGFX_TEST_HOST is not set")
	}

	defaults, err := pgxpool.ParseConfig("")
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		value string
		want  int32
	}{
		{value: "", want: defaults.MaxConns},
		{value: "0", want: defaults.MaxConns},
		{value: "1", want: 1},
		{value: "2", want: 2},
	}

	for _, tt := range tests {
		t.Run("limit_"+tt.value, func(t *testing.T) {
			t.Setenv("PGFX_TEST_MAX_CONNS", tt.value)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			db, err := openTestPool(t, ctx)
			if err != nil {
				t.Fatal(err)
			}

			got := db.Config().MaxConns
			if got != tt.want {
				t.Fatalf("max connections for %q: %d, want %d", tt.value, got, tt.want)
			}
		})
	}
}
