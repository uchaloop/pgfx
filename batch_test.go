package pgfx

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

type queuedRows struct {
	pgx.BatchResults
	rows pgx.Rows
}

type batchProbe struct {
	pgx.BatchResults
	tag pgconn.CommandTag
}

func (r queuedRows) Query() (pgx.Rows, error) { return r.rows, nil }

func (p batchProbe) Exec() (pgconn.CommandTag, error) { return p.tag, nil }

func TestQueueValueCardinality(t *testing.T) {
	tests := []struct {
		name        string
		values      [][]any
		errExpected error
	}{
		{name: "empty", values: nil, errExpected: pgx.ErrNoRows},
		{name: "many", values: [][]any{{int64(1)}, {int64(2)}}, errExpected: pgx.ErrTooManyRows},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var batch pgx.Batch

			value := int64(42)
			QueueValue(&batch, &value, "SELECT $1", 7)
			q := batch.QueuedQueries[0]
			require.Equal(t, "SELECT $1", q.SQL)
			require.Equal(t, []any{7}, q.Arguments)
			rows := makeFakeRows([]string{"id"}, tt.values...)
			require.ErrorIs(t, q.Fn(queuedRows{rows: rows}), tt.errExpected)
			require.Equal(t, int64(42), value)
			require.True(t, rows.isClosed)
		})
	}
}

func TestQueueOptionalValue(t *testing.T) {
	tests := []struct {
		name        string
		values      [][]any
		errExpected error
	}{
		{name: "empty", values: nil, errExpected: nil},
		{name: "zero", values: [][]any{{int64(0)}}, errExpected: nil},
		{name: "many", values: [][]any{{int64(1)}, {int64(2)}}, errExpected: pgx.ErrTooManyRows},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var batch pgx.Batch

			old := int64(42)
			value := &old
			QueueOptionalValue(&batch, &value, "SELECT id")
			rows := makeFakeRows([]string{"id"}, tt.values...)
			require.ErrorIs(t, batch.QueuedQueries[0].Fn(queuedRows{rows: rows}), tt.errExpected)
			switch {
			case tt.errExpected != nil:
				require.Same(t, &old, value)
			case len(tt.values) == 0:
				require.Nil(t, value)
			default:
				require.NotNil(t, value)
				require.Zero(t, *value)
			}
		})
	}
}

func TestQueueNilDestination(t *testing.T) {
	tests := []struct {
		name  string
		queue func(*pgx.Batch)
	}{
		{name: "row", queue: func(b *pgx.Batch) { QueueRow[warehouse](b, nil, "SELECT") }},
		{name: "rows", queue: func(b *pgx.Batch) { QueueRows[warehouse](b, nil, "SELECT") }},
		{name: "value", queue: func(b *pgx.Batch) { QueueValue[int](b, nil, "SELECT") }},
		{name: "values", queue: func(b *pgx.Batch) { QueueValues[int](b, nil, "SELECT") }},
		{name: "optional row", queue: func(b *pgx.Batch) { QueueOptionalRow[warehouse](b, nil, "SELECT") }},
		{name: "optional value", queue: func(b *pgx.Batch) { QueueOptionalValue[int](b, nil, "SELECT") }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var batch pgx.Batch

			batch.Queue("SELECT 1")
			require.PanicsWithValue(t, "pgfx: nil batch destination", func() { tt.queue(&batch) })
			require.Equal(t, 1, batch.Len())
		})
	}
}

func TestQueueExecOne(t *testing.T) {
	tests := []struct {
		tag         string
		errExpected error
	}{
		{tag: "UPDATE 0", errExpected: pgx.ErrNoRows},
		{tag: "UPDATE 1", errExpected: nil},
		{tag: "UPDATE 2", errExpected: pgx.ErrTooManyRows},
	}

	for _, tt := range tests {
		t.Run(tt.tag, func(t *testing.T) {
			var batch pgx.Batch

			const sql = "UPDATE items SET active = TRUE WHERE id = $1"

			QueueExecOne(&batch, sql, 7)
			require.Len(t, batch.QueuedQueries, 1)
			q := batch.QueuedQueries[0]
			require.Equal(t, sql, q.SQL)
			require.Equal(t, []any{7}, q.Arguments)
			require.ErrorIs(t, q.Fn(batchProbe{tag: pgconn.NewCommandTag(tt.tag)}), tt.errExpected)
		})
	}
}

func TestQueueResults(t *testing.T) {
	var (
		batch    pgx.Batch
		one      pageItem
		optional *pageItem
		list     []pageItem
		ids      []int64
	)

	QueueRows(&batch, &list, "SELECT id FROM items")
	QueueValues(&batch, &ids, "SELECT id FROM items")
	QueueRow(&batch, &one, "SELECT 7 AS id")
	QueueOptionalRow(&batch, &optional, "SELECT 7 AS id")
	require.Len(t, batch.QueuedQueries, 4)
	for i, q := range batch.QueuedQueries {
		rows := makeFakeRows([]string{"id"}, []any{int64(7)})
		if i < 2 {
			rows = makeFakeRows([]string{"id"}, []any{int64(2)}, []any{int64(1)})
		}

		require.NoError(t, q.Fn(queuedRows{rows: rows}))
		require.True(t, rows.isClosed)
	}

	require.Equal(t, []pageItem{{ID: 2}, {ID: 1}}, list)
	require.Equal(t, []int64{2, 1}, ids)
	require.Equal(t, pageItem{ID: 7}, one)
	require.Equal(t, &one, optional)
}

func TestQueueRowsFailure(t *testing.T) {
	var batch pgx.Batch

	list := []pageItem{{ID: 42}}
	QueueRows(&batch, &list, "SELECT id FROM items")
	rows := makeFakeRows([]string{"id"}, []any{int64(1)}, []any{int64(2)})
	rows.scanErrAt, rows.errScan = 2, context.Canceled
	require.ErrorIs(t, batch.QueuedQueries[0].Fn(queuedRows{rows: rows}), context.Canceled)
	require.Equal(t, []pageItem{{ID: 42}}, list)
	require.True(t, rows.isClosed)
}
