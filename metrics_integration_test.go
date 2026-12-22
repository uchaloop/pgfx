//go:build integration

package pgfx

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type failedMetricsRewriter struct{ err error }

func (r failedMetricsRewriter) RewriteQuery(
	context.Context,
	*pgx.Conn,
	string,
	[]any,
) (string, []any, error) {
	return "", nil, r.err
}

// TestQueryMetricsIntegration drives a real batch and a real copy through the
// pool: both go through pgx paths that a plain QueryTracer never sees.
func TestQueryMetricsIntegration(t *testing.T) {
	t.Run("metrics_only", func(t *testing.T) {
		testQueryMetricsIntegration(t)
	})
	t.Run("with_tracing", func(t *testing.T) {
		testQueryMetricsIntegration(t, WithTrace())
	})
}

func testQueryMetricsIntegration(t *testing.T, opts ...Option) {
	var (
		mu      sync.Mutex
		metrics []QueryMetric
	)

	collect := func(metric QueryMetric) {
		mu.Lock()
		defer mu.Unlock()

		metrics = append(metrics, metric)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	opts = append(opts, WithQueryMetrics(collect), WithSQLInQueryMetrics(true))
	db, err := openTestPool(t, ctx, makeIntegrationConfig(t, 5*time.Second), opts...)
	if err != nil {
		t.Fatalf("pool startup: %v", err)
	}

	table := fmt.Sprintf("pgfx_integration_metrics_%d", time.Now().UnixNano())
	if _, err := db.Exec(ctx, "CREATE TABLE "+table+" (id bigint PRIMARY KEY)"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanupCancel()

		if _, err := db.Exec(cleanupCtx, "DROP TABLE "+table); err != nil {
			t.Errorf("cleanup table: %v", err)
		}
	})

	batch := &pgx.Batch{}
	batch.Queue("INSERT INTO " + table + " (id) VALUES (1)")
	batch.Queue("INSERT INTO " + table + " (id) VALUES (2)")

	results := db.SendBatch(WithQueryName(ctx, "items.sync"), batch)
	defer results.Close()

	if err := results.Close(); err != nil {
		t.Fatalf("SendBatch: %v", err)
	}

	if err := results.Close(); err != nil {
		t.Fatalf("repeated Close: %v", err)
	}

	copied, err := db.CopyFrom(
		WithQueryName(ctx, "items.load"),
		pgx.Identifier{table},
		[]string{"id"},
		pgx.CopyFromRows([][]any{{int64(3)}, {int64(4)}, {int64(5)}}),
	)
	if err != nil {
		t.Fatalf("CopyFrom: %v", err)
	}

	if copied != 3 {
		t.Fatalf("copied = %d, want 3", copied)
	}

	mu.Lock()
	snapshot := append([]QueryMetric(nil), metrics...)
	mu.Unlock()

	var (
		batchMetric, copyMetric *QueryMetric
		batchCount, copyCount   int
	)

	for i, metric := range snapshot {
		switch metric.Kind {
		case KindBatch:
			batchCount++
			batchMetric = &snapshot[i]
		case KindCopyFrom:
			copyCount++
			copyMetric = &snapshot[i]
		case KindQuery:
		}
	}

	if batchCount != 1 || copyCount != 1 {
		t.Fatalf("observations: batch=%d, copy=%d; want one each", batchCount, copyCount)
	}

	if batchMetric == nil {
		t.Fatal("no batch metric was reported")
	}

	if batchMetric.Name != "items.sync" {
		t.Errorf("batch Name = %q, want items.sync", batchMetric.Name)
	}

	if batchMetric.RowsAffected != 2 {
		t.Errorf("batch RowsAffected = %d, want 2", batchMetric.RowsAffected)
	}

	if batchMetric.Duration <= 0 {
		t.Errorf("batch Duration = %v, want positive", batchMetric.Duration)
	}

	if batchMetric.Err != nil {
		t.Errorf("batch Err = %v, want nil", batchMetric.Err)
	}

	if want := "INSERT INTO " + table + " (id) VALUES (1); INSERT INTO " + table +
		" (id) VALUES (2)"; batchMetric.SQL != want {
		t.Errorf("batch SQL = %q, want %q", batchMetric.SQL, want)
	}

	if copyMetric == nil {
		t.Fatal("no copy metric was reported")
	}

	if copyMetric.Name != "items.load" {
		t.Errorf("copy Name = %q, want items.load", copyMetric.Name)
	}

	if copyMetric.RowsAffected != 3 {
		t.Errorf("copy RowsAffected = %d, want 3", copyMetric.RowsAffected)
	}

	if copyMetric.Duration <= 0 {
		t.Errorf("copy Duration = %v, want positive", copyMetric.Duration)
	}

	if copyMetric.Err != nil {
		t.Errorf("copy Err = %v, want nil", copyMetric.Err)
	}

	if len(copyMetric.SQL) != 0 {
		t.Errorf("copy SQL = %q, want empty", copyMetric.SQL)
	}

	errRewrite := errors.New("rewrite failed")
	errCallback := errors.New("callback failed")

	tests := []struct {
		name        string
		queryName   string
		batch       *pgx.Batch
		errExpected error
	}{
		{
			name:      "early_error",
			queryName: "batch_early",
			batch: func() *pgx.Batch {
				b := &pgx.Batch{}
				b.Queue("SELECT 1", failedMetricsRewriter{err: errRewrite})

				return b
			}(),
			errExpected: errRewrite,
		},
		{
			name:        "execution_error",
			queryName:   "batch_execution",
			batch:       makeBatch("INSERT INTO "+table+" VALUES (10)", "INSERT INTO "+table+" VALUES (10)"),
			errExpected: nil,
		},
		{
			name:      "scan_error",
			queryName: "batch_scan",
			batch: func() *pgx.Batch {
				b := makeBatch("SELECT 'not-an-integer'::text")
				b.QueuedQueries[0].QueryRow(func(row pgx.Row) error {
					var n int

					return row.Scan(&n)
				})

				return b
			}(),
			errExpected: nil,
		},
		{
			name:      "callback_error",
			queryName: "batch_callback",
			batch: func() *pgx.Batch {
				b := makeBatch("SELECT 1")
				b.QueuedQueries[0].Exec(func(pgconn.CommandTag) error { return errCallback })

				return b
			}(),
			errExpected: errCallback,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			br := db.SendBatch(WithQueryName(ctx, tt.queryName), tt.batch)
			defer br.Close()

			for range 2 {
				if err := br.Close(); err == nil || tt.errExpected != nil && !errors.Is(err, tt.errExpected) {
					t.Fatalf("Close = %v, want failure (%v)", err, tt.errExpected)
				}
			}

			mu.Lock()
			defer mu.Unlock()

			var matchedMetrics []QueryMetric

			for _, m := range metrics {
				if m.Name == tt.queryName {
					matchedMetrics = append(matchedMetrics, m)
				}
			}

			if len(matchedMetrics) != 1 {
				t.Fatalf("metrics = %+v, want exactly one", matchedMetrics)
			}

			m := matchedMetrics[0]
			if m.Kind != KindBatch || m.Err == nil || tt.errExpected != nil && !errors.Is(m.Err, tt.errExpected) {
				t.Fatalf("unexpected error metric: %+v", m)
			}
		})
	}

	var count int

	if err := db.QueryRow(ctx, "SELECT COUNT(*) FROM "+table+" WHERE id = 10").Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed batch should roll back: count=%d, err=%v", count, err)
	}

	t.Run("copy_error", func(t *testing.T) {
		_, err := db.CopyFrom(
			WithQueryName(ctx, "copy_error"),
			pgx.Identifier{table},
			[]string{"id"},
			pgx.CopyFromRows([][]any{{int64(20)}, {int64(20)}}),
		)
		if err == nil {
			t.Fatal("expected unique violation")
		}

		mu.Lock()
		defer mu.Unlock()

		var matchedMetrics []QueryMetric

		for _, m := range metrics {
			if m.Name == "copy_error" {
				matchedMetrics = append(matchedMetrics, m)
			}
		}

		if len(matchedMetrics) != 1 {
			t.Fatalf("metrics = %+v, want exactly one", matchedMetrics)
		}

		m := matchedMetrics[0]
		pgErr, isPgError := errors.AsType[*pgconn.PgError](m.Err)

		if m.Kind != KindCopyFrom || !isPgError || pgErr.Code != "23505" || len(m.SQL) != 0 {
			t.Fatalf("unexpected COPY error metric: %+v", m)
		}
	})
	t.Run("missing_hooks", func(t *testing.T) {
		if err := db.SendBatch(WithQueryName(ctx, "no_hooks"), &pgx.Batch{}).Close(); err != nil {
			t.Fatal(err)
		}

		_, err := db.CopyFrom(
			WithQueryName(ctx, "no_hooks"),
			pgx.Identifier{table},
			[]string{"missing_column"},
			pgx.CopyFromRows([][]any{{int64(1)}}),
		)
		if err == nil {
			t.Fatal("expected statement description error")
		}

		mu.Lock()
		defer mu.Unlock()

		for _, m := range metrics {
			if m.Name == "no_hooks" {
				t.Fatalf("unexpected metric; revisit pgx coverage docs: %+v", m)
			}
		}
	})
}
