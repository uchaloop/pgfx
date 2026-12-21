//go:build integration

package pgfx_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx/pgfxtest"
)

func makeIntegrationDB(t *testing.T, timeout time.Duration) (context.Context, *pgxpool.Pool, func()) {
	t.Helper()

	if len(os.Getenv("PGFX_TEST_HOST")) == 0 {
		t.Skip("PGFX_TEST_HOST is not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)

	return ctx, pgfxtest.Pool(t), cancel
}
