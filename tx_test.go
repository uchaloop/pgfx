package pgfx

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeNativeTx struct {
	pgx.Tx
	rows          pgx.Rows
	errQuery      error
	queryCtx      context.Context
	queryCalls    int
	querySQL      string
	queryArgs     []any
	nested        pgx.Tx
	errBegin      error
	beginCalls    int
	commitCalls   int
	rollbackCalls int
	isClosed      bool
}

type valueNativeTx struct {
	fakeNativeTx
	errCommit   error
	errRollback error
}

type txStarter struct {
	tx   *fakeNativeTx
	opts pgx.TxOptions
}

func (tx *fakeNativeTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.queryCalls++
	tx.queryCtx, tx.querySQL, tx.queryArgs = ctx, sql, args

	return tx.rows, tx.errQuery
}

func (tx *fakeNativeTx) Begin(context.Context) (pgx.Tx, error) {
	tx.beginCalls++

	return tx.nested, tx.errBegin
}

func (tx *fakeNativeTx) Commit(context.Context) error {
	if tx.isClosed {
		return pgx.ErrTxClosed
	}

	tx.isClosed = true
	tx.commitCalls++

	return nil
}

func (tx *fakeNativeTx) Rollback(context.Context) error {
	if tx.isClosed {
		return pgx.ErrTxClosed
	}

	tx.isClosed = true
	tx.rollbackCalls++

	return nil
}

func (tx *valueNativeTx) Commit(ctx context.Context) error {
	_ = tx.fakeNativeTx.Commit(ctx)

	return tx.errCommit
}

func (tx *valueNativeTx) Rollback(ctx context.Context) error {
	err := tx.fakeNativeTx.Rollback(ctx)
	if err != nil {
		return err
	}

	return tx.errRollback
}

func (s *txStarter) BeginTx(_ context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	s.opts = opts

	return s.tx, nil
}

func TestTxFetchValueUsesNativeTransaction(t *testing.T) {
	native := &fakeNativeTx{
		rows: makeFakeRows([]string{"count"}, []any{int64(3)}),
	}

	got, err := FetchValue[int64](t.Context(), native, "SELECT")
	require.NoError(t, err)

	assert.EqualValues(t, 3, got)
}

func TestTxTransactionRollsBackAndRepanics(t *testing.T) {
	for _, method := range []string{"BeginFunc", "BeginValue"} {
		t.Run(method, func(t *testing.T) {
			child := &fakeNativeTx{}
			outer := &fakeNativeTx{nested: child}
			tx := outer
			const value = "panic value"

			require.PanicsWithValue(t, value, func() {
				if method == "BeginFunc" {
					_ = pgx.BeginFunc(t.Context(), tx, func(pgx.Tx) error {
						panic(value)
					})

					return
				}

				_, _ = BeginValue(t.Context(), tx, func(pgx.Tx) (int, error) {
					panic(value)
				})
			})
			assert.Equal(t, 1, child.rollbackCalls)
			assert.Zero(t, child.commitCalls)
			assert.False(t, outer.isClosed)
		})
	}
}

func TestBeginValue(t *testing.T) {
	errExpected := errors.New("operation failed")

	tests := []struct {
		name        string
		errBegin    error
		errCallback error
		errCommit   error
		errRollback error
		errExpected error
	}{
		{name: "success"},
		{name: "begin", errBegin: errExpected, errExpected: errExpected},
		{name: "callback", errCallback: errExpected, errExpected: errExpected},
		{name: "commit", errCommit: errExpected, errExpected: errExpected},
		{
			name:        "rollback",
			errCallback: errExpected,
			errRollback: errors.New("rollback failed"),
			errExpected: errExpected,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nested := &valueNativeTx{errCommit: tt.errCommit, errRollback: tt.errRollback}
			outer := &fakeNativeTx{nested: nested, errBegin: tt.errBegin}
			var calls int

			value := 7

			got, err := BeginValue(t.Context(), outer, func(tx pgx.Tx) (*int, error) {
				calls++
				require.Same(t, nested, tx)

				return &value, tt.errCallback
			})
			require.ErrorIs(t, err, tt.errExpected)
			if tt.errExpected != nil {
				assert.Nil(t, got)
			} else {
				assert.Same(t, &value, got)
				assert.Equal(t, 1, nested.commitCalls)
			}

			if tt.errBegin != nil {
				assert.Zero(t, calls)
			} else {
				assert.Equal(t, 1, calls)
			}

			assert.False(t, outer.isClosed)
		})
	}
}

func TestBeginTxValueOptions(t *testing.T) {
	db := &txStarter{tx: &fakeNativeTx{}}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	got, err := BeginTxValue(
		t.Context(),
		db,
		opts,
		func(tx pgx.Tx) (int, error) {
			require.Same(t, db.tx, tx)

			return 7, nil
		},
	)
	require.NoError(t, err)
	assert.Equal(t, opts, db.opts)
	assert.Equal(t, 7, got)
	assert.Equal(t, 1, db.tx.commitCalls)
	assert.Zero(t, db.tx.rollbackCalls)
}

func TestBeginTxValueFailure(t *testing.T) {
	db := &txStarter{tx: &fakeNativeTx{}}
	errCause := errors.New("callback failed")
	got, err := BeginTxValue(
		t.Context(),
		db,
		pgx.TxOptions{AccessMode: pgx.ReadOnly},
		func(pgx.Tx) (int, error) {
			return 42, errCause
		},
	)
	require.ErrorIs(t, err, errCause)
	assert.Zero(t, got)
	assert.Zero(t, db.tx.commitCalls)
	assert.Equal(t, 1, db.tx.rollbackCalls)
}
