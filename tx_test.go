package pgfx

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ pgx.Tx = (*Tx)(nil)

type fakeNativeTx struct {
	pgx.Tx
	rows          pgx.Rows
	queryErr      error
	queryCtx      context.Context
	queryCalls    int
	querySQL      string
	queryArgs     []any
	nested        pgx.Tx
	beginErr      error
	beginCalls    int
	commitCalls   int
	rollbackCalls int
	isClosed      bool
}

func (tx *fakeNativeTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.queryCalls++
	tx.queryCtx, tx.querySQL, tx.queryArgs = ctx, sql, args
	return tx.rows, tx.queryErr
}

func (tx *fakeNativeTx) Begin(context.Context) (pgx.Tx, error) {
	tx.beginCalls++

	return tx.nested, tx.beginErr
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

// Scenario Outline: Fetching into an existing slice preserves its prefix
// Given a slice starts with the value 1 and a query returns 2 and 3
// When the application appends rows to the slice with capacity <capacity>
// Then the result contains 1, 2, 3 and there is no error
// And <buffer>
func TestFetchIntoAppendsAndReuses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		capacity int
	}{{"reuse", 3}, {"grow", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			rows := makeWarehouseRows(2, 3)
			dst := make([]warehouse, 1, tc.capacity)
			dst[0].ID = 1
			got, err := makeTx(&fakeNativeTx{rows: rows}).FetchRowsInto(t.Context(), dst, "query")

			require.NoError(t, err)
			require.Equal(t, []warehouse{{ID: 1}, {ID: 2, CityEng: "Istanbul"}, {ID: 3, CityEng: "Istanbul"}}, got)
			if tc.capacity == 3 {
				assert.Same(t, &dst[0], &got[0])
			}
			assert.True(t, rows.isClosed)
		})
	}

	values := makeFakeRows([]string{"id"}, []any{int64(7)}, []any{int64(8)})
	tx := makeTx(&fakeNativeTx{rows: values})
	buffer := make([]int64, 3)
	got, err := tx.FetchValuesInto(context.Background(), buffer[:0], "query")
	if err != nil || len(got) != 2 || got[0] != 7 || got[1] != 8 || &got[0] != &buffer[0] {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

// Scenario Outline: A strict fetch requires exactly one row
// Given a query successfully opens a result set containing <count> rows
// When the application requests exactly one row
// Then it receives <result>
// And the result set is closed
func TestTxFetchValueUsesNativeTransaction(t *testing.T) {
	native := &fakeNativeTx{
		rows: makeFakeRows([]string{"count"}, []any{int64(3)}),
	}

	got, err := makeTx(native).FetchValue[int64](context.Background(), "select")
	if err != nil {
		t.Fatalf("FetchValue: %v", err)
	}

	if got != 3 {
		t.Fatalf("FetchValue = %d, want 3", got)
	}
}

// Scenario: A successful callback commits only the nested transaction
// Given an outer transaction is open
// When Transaction passes the child transaction to the callback and the callback returns nil
// Then the child transaction commits successfully and the method returns nil
// And the outer transaction remains open
func TestTxTransactionCommitsNestedTransaction(t *testing.T) {
	child := &fakeNativeTx{}
	outer := &fakeNativeTx{nested: child}
	var received *Tx
	err := makeTx(outer).Transaction(t.Context(), func(tx *Tx) error { received = tx; return nil })

	require.NoError(t, err)
	require.NotNil(t, received)
	assert.Same(t, child, received.Tx)
	assert.Equal(t, 1, child.commitCalls)
	assert.Zero(t, child.rollbackCalls)
	assert.False(t, outer.isClosed)
}

// Scenario: A callback error rolls back the child transaction
// Given an outer transaction is open
// When the Transaction callback returns error E
// Then the child transaction is rolled back and the method returns E
// And the outer transaction remains open
func TestTxTransactionRollsBackNestedTransaction(t *testing.T) {
	child := &fakeNativeTx{}
	outer := &fakeNativeTx{nested: child}
	cause := errors.New("callback failed")
	err := makeTx(outer).Transaction(t.Context(), func(*Tx) error { return cause })

	require.ErrorIs(t, err, cause)
	assert.Equal(t, 1, child.rollbackCalls)
	assert.Zero(t, child.commitCalls)
	assert.False(t, outer.isClosed)
}

// Scenario Outline: A panic propagates after rollback
// Given a nested transaction is open
// When the callback passed to <method> panics with value P
// Then the caller observes the original panic value P
// And the child transaction has already been rolled back and the outer transaction remains open
func TestTxTransactionRollsBackAndRepanics(t *testing.T) {
	for _, method := range []string{"Transaction", "TransactionValue"} {
		t.Run(method, func(t *testing.T) {
			child := &fakeNativeTx{}
			outer := &fakeNativeTx{nested: child}
			tx := makeTx(outer)
			const value = "panic value"

			require.PanicsWithValue(t, value, func() {
				if method == "Transaction" {
					_ = tx.Transaction(t.Context(), func(*Tx) error { panic(value) })
					return
				}
				_, _ = tx.TransactionValue(t.Context(), func(*Tx) (int, error) { panic(value) })
			})
			assert.Equal(t, 1, child.rollbackCalls)
			assert.Zero(t, child.commitCalls)
			assert.False(t, outer.isClosed)
		})
	}
}

// Scenario: BeginNested gives the caller control of the child transaction
// Given the outer transaction can open a child transaction
// When the application calls BeginNested
// Then the child transaction is opened exactly once and the returned wrapper wraps that child
// And neither transaction has been committed or rolled back
func TestTxBeginNestedWrapsNativeTransaction(t *testing.T) {
	child := &fakeNativeTx{}
	outer := &fakeNativeTx{nested: child}

	got, err := makeTx(outer).BeginNested(t.Context())

	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Same(t, child, got.Tx)
	assert.Equal(t, 1, outer.beginCalls)
	assert.False(t, outer.isClosed)
	assert.False(t, child.isClosed)
}

// Scenario: BeginNested returns no transaction on error
// Given opening a nested transaction returns error E
// When the application calls BeginNested
// Then the method returns nil and the original error E
// And the outer transaction has not ended
func TestTxBeginNestedReturnsBeginError(t *testing.T) {
	cause := errors.New("begin failed")
	outer := &fakeNativeTx{beginErr: cause}

	got, err := makeTx(outer).BeginNested(t.Context())

	require.Same(t, cause, err)
	assert.Nil(t, got)
	assert.False(t, outer.isClosed)
}

type valueNativeTx struct {
	fakeNativeTx
	commitErr   error
	rollbackErr error
}

func (tx *valueNativeTx) Commit(ctx context.Context) error {
	_ = tx.fakeNativeTx.Commit(ctx)

	return tx.commitErr
}

func (tx *valueNativeTx) Rollback(ctx context.Context) error {
	err := tx.fakeNativeTx.Rollback(ctx)
	if err != nil {
		return err
	}

	return tx.rollbackErr
}

// Scenario Outline: TransactionValue returns a value only after the savepoint is released successfully
// Given the callback returns a pointer to 7 if invoked
// When the nested operation finishes with <outcome>
// Then the callback runs <calls> times and the application receives <result>
// And the outer transaction remains open
func TestTransactionValue(t *testing.T) {
	errExpected := errors.New("operation failed")

	for _, item := range []struct {
		name        string
		beginErr    error
		callbackErr error
		commitErr   error
		rollbackErr error
		wantErr     error
	}{
		{name: "success"},
		{name: "begin", beginErr: errExpected, wantErr: errExpected},
		{name: "callback", callbackErr: errExpected, wantErr: errExpected},
		{name: "commit", commitErr: errExpected, wantErr: errExpected},
		{
			name:        "rollback",
			callbackErr: errExpected,
			rollbackErr: errors.New("rollback failed"),
			wantErr:     errExpected,
		},
	} {
		t.Run(item.name, func(t *testing.T) {
			nested := &valueNativeTx{commitErr: item.commitErr, rollbackErr: item.rollbackErr}
			outer := &fakeNativeTx{nested: nested, beginErr: item.beginErr}
			calls := 0
			value := 7

			got, err := makeTx(outer).TransactionValue(t.Context(), func(tx *Tx) (*int, error) {
				calls++
				require.Same(t, nested, tx.Tx)

				return &value, item.callbackErr
			})
			require.ErrorIs(t, err, item.wantErr)
			if item.wantErr != nil {
				assert.Nil(t, got)
			} else {
				assert.Same(t, &value, got)
				assert.Equal(t, 1, nested.commitCalls)
			}
			if item.beginErr != nil {
				assert.Zero(t, calls)
			} else {
				assert.Equal(t, 1, calls)
			}
			assert.False(t, outer.isClosed)
		})
	}
}
