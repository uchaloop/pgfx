package pgfxtest

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx"
)

func TestPoolProviderRequiresTestTarget(t *testing.T) {
	for _, missing := range []string{"PGFX_TEST_HOST", "PGFX_TEST_DATABASE"} {
		t.Run(missing, func(t *testing.T) {
			t.Setenv("PGFX_TEST_HOST", "127.0.0.1:1")
			t.Setenv("PGFX_TEST_DATABASE", "test_db")
			t.Setenv("POSTGRES_HOST", "production.invalid")
			t.Setenv("POSTGRES_DATABASE", "production")
			t.Setenv(missing, "")
			db, err := openTestPool(t, t.Context())
			if db != nil {
				db.Close()
				require.Fail(t, "pool returned without test target")
			}

			assert.Error(t, err)
		})
	}
}

func TestPoolProviderInvalidMaxConns(t *testing.T) {
	for _, value := range []string{"invalid", "2147483648", "1.5"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("PGFX_TEST_HOST", "127.0.0.1:1")
			t.Setenv("PGFX_TEST_DATABASE", "test_db")
			t.Setenv("PGFX_TEST_MAX_CONNS", value)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()

			db, err := openTestPool(t, ctx)
			if db != nil {
				db.Close()
				require.Fail(t, "pool returned for invalid limit")
			}

			require.Error(t, err)
			assert.Contains(t, err.Error(), "PGFX_TEST_MAX_CONNS")
		})
	}
}

func openTestPool(t testing.TB, ctx context.Context, opts ...pgfx.Option) (*pgxpool.Pool, error) {
	cfg, err := Config()
	if err != nil {
		return nil, err
	}

	return startPool(t, ctx, cfg, opts...)
}
