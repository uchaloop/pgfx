package pgfx

import (
	"context"

	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Scenario Outline: An optional fetch distinguishes a missing row from an error
// Given a query yields <outcome>
// When the application calls Tx.FetchOptionalRow
// Then it receives <result>
// And if the result set was successfully opened, it is closed
func TestFetchOptionalRow(t *testing.T) {
	type row struct {
		ID int64 `db:"id"`
	}

	for _, item := range []struct {
		name     string
		values   [][]any
		queryErr error
		scanErr  error
		rowsErr  error
		wantErr  error
		isFound  bool
	}{
		{name: "empty"},
		{name: "one", values: [][]any{{int64(7)}}, isFound: true},
		{name: "many", values: [][]any{{int64(7)}, {int64(8)}}, wantErr: pgx.ErrTooManyRows},
		{name: "query", queryErr: context.Canceled, wantErr: context.Canceled},
		{name: "query_no_rows", queryErr: pgx.ErrNoRows, wantErr: pgx.ErrNoRows},
		{
			name:    "scan",
			values:  [][]any{{int64(7)}},
			scanErr: pgx.ErrNoRows,
			wantErr: pgx.ErrNoRows,
		},
		{name: "iteration", rowsErr: context.Canceled, wantErr: context.Canceled},
	} {
		t.Run(item.name, func(t *testing.T) {
			rows := makeFakeRows([]string{"id"}, item.values...)
			rows.scanErr = item.scanErr
			rows.err = item.rowsErr
			tx := makeTx(&fakeNativeTx{rows: rows, queryErr: item.queryErr})

			got, isFound, err := tx.FetchOptionalRow[row](context.Background(), "select")
			require.ErrorIs(t, err, item.wantErr)
			assert.Equal(t, item.isFound, isFound)
			if item.isFound {
				assert.Equal(t, row{ID: 7}, got)
			} else {
				assert.Zero(t, got)
			}
			if item.queryErr == nil {
				assert.True(t, rows.isClosed)
			}
		})
	}
}

type optionalTerminalRows struct {
	*fakeRows
	terminalErr error
}

func (r *optionalTerminalRows) Err() error {
	if r.isClosed {
		return r.terminalErr
	}

	return nil
}

// Scenario Outline: An optional fetch distinguishes a missing row from an error
// Given a query yields <outcome>
// When the application calls Tx.FetchOptionalRow
// Then it receives <result>
// And if the result set was successfully opened, it is closed
func TestFetchOptionalRowTerminalError(t *testing.T) {
	type row struct {
		ID int64 `db:"id"`
	}

	rows := &optionalTerminalRows{
		fakeRows:    makeFakeRows([]string{"id"}, []any{int64(7)}),
		terminalErr: context.Canceled,
	}
	tx := makeTx(&fakeNativeTx{rows: rows})

	got, isFound, err := tx.FetchOptionalRow[row](context.Background(), "select")
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, got)
	assert.False(t, isFound)
	assert.True(t, rows.isClosed)
}
