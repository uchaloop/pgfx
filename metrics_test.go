package pgfx

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

var (
	_ pgx.QueryTracer    = metricsTracer{}
	_ pgx.BatchTracer    = metricsTracer{}
	_ pgx.CopyFromTracer = metricsTracer{}
)

func makeBatch(statements ...string) *pgx.Batch {
	batch := &pgx.Batch{}

	for _, statement := range statements {
		batch.Queue(statement)
	}

	return batch
}

func TestQueryName(t *testing.T) {
	require.Equal(t, "orders.get_by_id", QueryName(WithQueryName(t.Context(), "orders.get_by_id")))

	assert.Len(t, QueryName(t.Context()), 0)
}

func TestMetricsTracerOmitsSQLByDefault(t *testing.T) {
	var got []QueryMetric

	tracer := metricsTracer{fn: func(metric QueryMetric) {
		got = append(got, metric)
	}}

	ctx := WithQueryName(t.Context(), "orders.list")
	ctx = tracer.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{SQL: "SELECT secret"})
	errExpected := errors.New("query failed")
	tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{
		CommandTag: pgconn.NewCommandTag("SELECT 3"),
		Err:        errExpected,
	})

	require.Len(t, got, 1)

	assert.Equal(t, KindQuery, got[0].Kind)

	assert.Equal(t, "orders.list", got[0].Name)

	assert.Len(t, got[0].SQL, 0)

	assert.EqualValues(t, 3, got[0].RowsAffected)

	assert.ErrorIs(t, got[0].Err, errExpected)

	assert.GreaterOrEqual(t, got[0].Duration, time.Duration(0))
}

func TestQueryKindLabels(t *testing.T) {
	for kind, want := range map[QueryKind]string{
		KindQuery:    "query",
		KindBatch:    "batch",
		KindCopyFrom: "copy_from",
		QueryKind(9): "unknown",
	} {
		assert.Equal(t, want, kind.String())
	}
}

func TestMetricsTracerBatchIsOneObservation(t *testing.T) {
	var got []QueryMetric

	tracer := metricsTracer{fn: func(metric QueryMetric) {
		got = append(got, metric)
	}}

	ctx := WithQueryName(t.Context(), "orders.sync")
	ctx = tracer.TraceBatchStart(ctx, nil, pgx.TraceBatchStartData{
		Batch: makeBatch("SELECT 1", "INSERT INTO orders VALUES (1)"),
	})

	tracer.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{
		CommandTag: pgconn.NewCommandTag("SELECT 2"),
	})
	tracer.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{
		CommandTag: pgconn.NewCommandTag("INSERT 0 3"),
	})
	tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{})

	require.Len(t, got, 1)

	assert.Equal(t, KindBatch, got[0].Kind)

	assert.Equal(t, "orders.sync", got[0].Name)

	assert.EqualValues(t, 5, got[0].RowsAffected)

	assert.Len(t, got[0].SQL, 0)

	assert.Nil(t, got[0].Err)
}

func TestMetricsTracerBatchKeepsStatementError(t *testing.T) {
	var got QueryMetric

	tracer := metricsTracer{fn: func(metric QueryMetric) {
		got = metric
	}}

	errExpected := errors.New("statement failed")
	errLater := errors.New("another statement failed")

	ctx := tracer.TraceBatchStart(t.Context(), nil, pgx.TraceBatchStartData{
		Batch: makeBatch("SELECT 1"),
	})
	tracer.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{Err: errExpected})
	tracer.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{Err: errLater})
	tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{})

	assert.ErrorIs(t, got.Err, errExpected)
}

func TestMetricsTracerBatchEndErrorWins(t *testing.T) {
	var got QueryMetric

	tracer := metricsTracer{fn: func(metric QueryMetric) {
		got = metric
	}}

	errStatement := errors.New("statement failed")
	errExpected := errors.New("batch failed")

	ctx := tracer.TraceBatchStart(t.Context(), nil, pgx.TraceBatchStartData{
		Batch: makeBatch("SELECT 1"),
	})
	tracer.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{Err: errStatement})
	tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{Err: errExpected})

	assert.ErrorIs(t, got.Err, errExpected)
}

func TestMetricsTracerBatchIncludesSQLWhenEnabled(t *testing.T) {
	var got QueryMetric

	tracer := metricsTracer{
		fn: func(metric QueryMetric) {
			got = metric
		},
		isSQLIncluded: true,
	}

	batch := makeBatch("SELECT 1", "SELECT 2")
	ctx := tracer.TraceBatchStart(t.Context(), nil, pgx.TraceBatchStartData{Batch: batch})
	batch.QueuedQueries[0].SQL = "rewritten"
	tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{})

	assert.Equal(t, "SELECT 1; SELECT 2", got.SQL)
}

func TestMetricsTracerBatchEndIsIdempotent(t *testing.T) {
	for name, errEarly := range map[string]error{"success": nil, "early_error": errors.New("prepare failed")} {
		t.Run(name, func(t *testing.T) {
			var got []QueryMetric

			tracer := metricsTracer{fn: func(m QueryMetric) {
				got = append(got, m)
			}}
			ctx := tracer.TraceBatchStart(t.Context(), nil, pgx.TraceBatchStartData{})
			start := ctx.Value(batchStartKey{}).(*batchStart)
			start.startedAt = time.Now().Add(-time.Second)
			tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{Err: errEarly})
			tracer.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{CommandTag: pgconn.NewCommandTag("SELECT 9")})
			tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{Err: errors.New("later error")})
			require.Len(t, got, 1)

			require.Equal(t, errEarly, got[0].Err)
			require.EqualValues(t, 0, got[0].RowsAffected)
			require.GreaterOrEqual(t, got[0].Duration, time.Second)

			assert.EqualValues(t, 0, start.rows)
		})
	}
}

func TestMetricsTracerConcurrentBatches(t *testing.T) {
	var (
		mu  sync.Mutex
		got []QueryMetric
	)

	tracer := metricsTracer{fn: func(m QueryMetric) {
		mu.Lock()
		defer mu.Unlock()

		got = append(got, m)
	}}
	var wg sync.WaitGroup

	for range 20 {
		wg.Go(func() {
			ctx := tracer.TraceBatchStart(t.Context(), nil, pgx.TraceBatchStartData{})
			tracer.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{CommandTag: pgconn.NewCommandTag("SELECT 2")})
			tracer.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{})
		})
	}

	wg.Wait()
	require.Len(t, got, 20)

	for _, m := range got {
		require.Equal(t, KindBatch, m.Kind)
		assert.EqualValues(t, 2, m.RowsAffected)
	}
}

func TestMetricsTracerCopyFrom(t *testing.T) {
	var got QueryMetric

	tracer := metricsTracer{
		fn: func(metric QueryMetric) {
			got = metric
		},
		isSQLIncluded: true,
	}

	errExpected := errors.New("copy failed")

	ctx := WithQueryName(t.Context(), "orders.load")
	ctx = tracer.TraceCopyFromStart(ctx, nil, pgx.TraceCopyFromStartData{
		TableName:   pgx.Identifier{"orders"},
		ColumnNames: []string{"id"},
	})
	tracer.TraceCopyFromEnd(ctx, nil, pgx.TraceCopyFromEndData{
		CommandTag: pgconn.NewCommandTag("COPY 7"),
		Err:        errExpected,
	})

	assert.Equal(t, KindCopyFrom, got.Kind)

	assert.Equal(t, "orders.load", got.Name)

	assert.EqualValues(t, 7, got.RowsAffected)

	assert.ErrorIs(t, got.Err, errExpected)

	assert.Len(t, got.SQL, 0)
}

func TestMetricsTracerIgnoresEndsWithoutStart(t *testing.T) {
	var calls int

	tracer := metricsTracer{fn: func(QueryMetric) {
		calls++
	}}

	tracer.TraceQueryEnd(t.Context(), nil, pgx.TraceQueryEndData{})
	tracer.TraceBatchQuery(t.Context(), nil, pgx.TraceBatchQueryData{})
	tracer.TraceBatchEnd(t.Context(), nil, pgx.TraceBatchEndData{})
	tracer.TraceCopyFromEnd(t.Context(), nil, pgx.TraceCopyFromEndData{})

	assert.EqualValues(t, 0, calls)
}

func TestMetricsTracerComposesWithSpans(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	t.Cleanup(func() {
		_ = provider.Shutdown(context.Background())
	})
	ctx, parent := provider.Tracer("pgfx-test").Start(t.Context(), "parent")
	defer parent.End()

	ctx = WithQueryName(ctx, "orders.sync")
	var got []QueryMetric

	tracer := makeOptions(
		WithTrace(otelpgx.WithTracerProvider(provider)),
		WithQueryMetrics(func(m QueryMetric) {
			got = append(got, m)
		}),
	).buildTracer()

	batchTracer := tracer.(pgx.BatchTracer)
	batchCtx := batchTracer.TraceBatchStart(ctx, nil, pgx.TraceBatchStartData{Batch: makeBatch("SELECT 1")})
	batchTracer.TraceBatchQuery(
		batchCtx,
		nil,
		pgx.TraceBatchQueryData{SQL: "SELECT 1", CommandTag: pgconn.NewCommandTag("SELECT 1")},
	)
	batchTracer.TraceBatchEnd(batchCtx, nil, pgx.TraceBatchEndData{})
	copyTracer := tracer.(pgx.CopyFromTracer)
	copyCtx := copyTracer.TraceCopyFromStart(ctx, nil, pgx.TraceCopyFromStartData{TableName: pgx.Identifier{"orders"}})
	copyTracer.TraceCopyFromEnd(copyCtx, nil, pgx.TraceCopyFromEndData{CommandTag: pgconn.NewCommandTag("COPY 2")})
	require.Len(t, got, 2)
	require.Equal(t, KindBatch, got[0].Kind)
	require.Equal(t, KindCopyFrom, got[1].Kind)

	require.Equal(t, "orders.sync", got[0].Name)
	require.Equal(t, "orders.sync", got[1].Name)
	require.EqualValues(t, 1, got[0].RowsAffected)
	require.EqualValues(t, 2, got[1].RowsAffected)

	var isBatchSpan, isCopySpan bool

	for _, span := range recorder.Ended() {
		isBatchSpan = isBatchSpan || span.Name() == "batch start"
		isCopySpan = isCopySpan || span.Name() == `copy_from "orders"`
	}

	require.True(t, isBatchSpan)
	assert.True(t, isCopySpan)
}
