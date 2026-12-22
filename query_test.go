package pgfx

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ pgx.Rows = (*fakeRows)(nil)

type terminalRows struct {
	*fakeRows
	errTerminal error
}

type fakeQuerier struct {
	rows pgx.Rows
	err  error
}

type fakeRows struct {
	typeMap   *pgtype.Map
	fields    []pgconn.FieldDescription
	values    [][]any
	index     int
	current   []any
	err       error
	errScan   error
	scanErrAt int
	isClosed  bool
}

type warehouse struct {
	ID      int64  `db:"id"      json:"id"`
	CityEng string `db:"city_eng" json:"cityEng"`
}

type queryProbe func(context.Context, string, ...any) (pgx.Rows, error)

type execProbe func(context.Context, string, ...any) (pgconn.CommandTag, error)

func (r *terminalRows) Err() error {
	if r.isClosed {
		return r.errTerminal
	}

	return nil
}

func (q fakeQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return q.rows, q.err
}

func (r *fakeRows) Close() {
	r.isClosed = true
}

func (r *fakeRows) Err() error {
	if !r.isClosed {
		return nil
	}

	return r.err
}

func (*fakeRows) CommandTag() pgconn.CommandTag {
	return pgconn.CommandTag{}
}

func (r *fakeRows) FieldDescriptions() []pgconn.FieldDescription {
	return r.fields
}

func (r *fakeRows) Next() bool {
	if r.index >= len(r.values) || r.err != nil {
		r.Close()

		return false
	}

	r.current = r.values[r.index]
	r.index++

	return true
}

func (r *fakeRows) Scan(dest ...any) error {
	if r.errScan != nil && (r.scanErrAt == 0 || r.index == r.scanErrAt) {
		r.Close()

		return r.errScan
	}

	if len(dest) != len(r.current) {
		r.Close()

		return errors.New("destination count does not match row")
	}

	for i, value := range r.current {
		if dest[i] == nil {
			continue
		}

		target := reflect.ValueOf(dest[i])
		if target.Kind() != reflect.Pointer || target.IsNil() {
			r.Close()

			return errors.New("scan destination is not a pointer")
		}

		if value == nil {
			target.Elem().SetZero()

			continue
		}

		source := reflect.ValueOf(value)
		if source.Type().AssignableTo(target.Elem().Type()) {
			target.Elem().Set(source)
		} else if source.Type().ConvertibleTo(target.Elem().Type()) {
			target.Elem().Set(source.Convert(target.Elem().Type()))
		} else {
			r.Close()

			return errors.New("row value cannot be assigned to destination")
		}
	}

	return nil
}

func (r *fakeRows) Values() ([]any, error) {
	return r.current, nil
}

func (*fakeRows) RawValues() [][]byte {
	return nil
}

func (r *fakeRows) TypeMap() *pgtype.Map {
	if r.typeMap == nil {
		r.typeMap = pgtype.NewMap()
	}

	return r.typeMap
}

func (*fakeRows) Conn() *pgx.Conn {
	return nil
}

func (q queryProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return q(ctx, sql, args...)
}

func (e execProbe) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return e(ctx, sql, args...)
}

func makeFakeRows(columns []string, values ...[]any) *fakeRows {
	fields := make([]pgconn.FieldDescription, len(columns))

	for i, column := range columns {
		fields[i].Name = column
	}

	return &fakeRows{fields: fields, values: values}
}

func makeWarehouseRows(ids ...int64) *fakeRows {
	values := make([][]any, 0, len(ids))

	for _, id := range ids {
		values = append(values, []any{id, "Istanbul"})
	}

	return makeFakeRows([]string{"id", "city_eng"}, values...)
}

func TestTxFetchLists(t *testing.T) {
	const query = "SELECT results WHERE tenant = $1 AND active = $2"

	args := []any{"tenant", true}
	for _, method := range []string{"FetchRows", "FetchValues"} {
		t.Run(method, func(t *testing.T) {
			ctx := t.Context()
			rows := makeWarehouseRows(2, 1)
			if method == "FetchValues" {
				rows = makeFakeRows([]string{"id"}, []any{int64(2)}, []any{int64(1)})
			}

			tx := &fakeNativeTx{rows: rows}

			if method == "FetchRows" {
				got, err := FetchRows[warehouse](ctx, tx, query, args...)
				require.NoError(t, err)
				assert.Equal(t, []warehouse{{ID: 2, CityEng: "Istanbul"}, {ID: 1, CityEng: "Istanbul"}}, got)
			} else {
				got, err := FetchValues[int64](ctx, tx, query, args...)
				require.NoError(t, err)
				assert.Equal(t, []int64{2, 1}, got)
			}

			assert.Equal(t, 1, tx.queryCalls)
			assert.Same(t, ctx, tx.queryCtx)
			assert.Equal(t, query, tx.querySQL)
			assert.Equal(t, []any{"tenant", true}, tx.queryArgs)
			assert.True(t, rows.isClosed)
		})
	}
}

func TestTxFetchRowCardinality(t *testing.T) {
	tests := []struct {
		isSQLNoRowsExpected bool
		name                string
		ids                 []int64
		want                warehouse
		errExpected         error
	}{
		{name: "empty", errExpected: pgx.ErrNoRows, isSQLNoRowsExpected: true},
		{name: "one", ids: []int64{7}, want: warehouse{ID: 7, CityEng: "Istanbul"}},
		{name: "many", ids: []int64{7, 8}, errExpected: pgx.ErrTooManyRows},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := makeWarehouseRows(tt.ids...)
			got, err := FetchRow[warehouse](t.Context(), &fakeNativeTx{rows: rows}, "SELECT")

			require.ErrorIs(t, err, tt.errExpected)
			if tt.isSQLNoRowsExpected {
				assert.ErrorIs(t, err, sql.ErrNoRows)
			}

			assert.Equal(t, tt.want, got)
			assert.True(t, rows.isClosed)
		})
	}
}

func TestCollectPropagatesQueryError(t *testing.T) {
	errCause := errors.New("query failed")
	tx := &fakeNativeTx{errQuery: errCause}
	t.Run("FetchValues", func(t *testing.T) {
		got, err := FetchValues[int64](t.Context(), tx, "SELECT")
		require.Same(t, errCause, err)
		assert.Nil(t, got)
	})
	t.Run("FetchValue", func(t *testing.T) {
		got, err := FetchValue[int64](t.Context(), tx, "SELECT")
		require.Same(t, errCause, err)
		assert.Zero(t, got)
	})
}

func TestCollectClosesRowsOnScanError(t *testing.T) {
	errExpected := errors.New("scan failed")
	rows := makeFakeRows([]string{"id"}, []any{int64(1)})
	rows.errScan = errExpected

	_, err := FetchValues[int64](t.Context(), fakeQuerier{rows: rows}, "SELECT")
	require.ErrorIs(t, err, errExpected)

	assert.True(t, rows.isClosed)
}

func TestFetchListsEmptyResult(t *testing.T) {
	values, err := FetchValues[int64](t.Context(), fakeQuerier{rows: makeFakeRows([]string{"id"})}, "SELECT")
	require.NoError(t, err)
	require.NotNil(t, values)
	assert.Empty(t, values)

	rows := makeWarehouseRows()
	got, err := FetchRows[warehouse](t.Context(), &fakeNativeTx{rows: rows}, "SELECT")

	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Empty(t, got)
	assert.True(t, rows.isClosed)
}

func TestFetchValuesDiscardsPartialResult(t *testing.T) {
	tests := []struct {
		name          string
		isScanFailure bool
	}{
		{name: "scan", isScanFailure: true},
		{name: "iteration"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errExpected := errors.New("row failed")
			rows := makeFakeRows([]string{"id"}, []any{int64(1)}, []any{int64(2)})
			q := fakeQuerier{rows: rows}
			if tt.isScanFailure {
				rows.errScan = errExpected
				rows.scanErrAt = 2
			} else {
				q.rows = &terminalRows{fakeRows: rows, errTerminal: errExpected}
			}

			got, err := FetchValues[int64](t.Context(), q, "SELECT")
			require.Same(t, errExpected, err)
			assert.Nil(t, got)
			assert.Equal(t, 2, rows.index)
			assert.True(t, rows.isClosed)
		})
	}
}

func TestFetchValuesPreservesQueryInputs(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	const sql = "SELECT id WHERE tenant = $1 AND active = $2"

	args := []any{"tenant", true}
	rows := makeFakeRows([]string{"id"}, []any{int64(7)})
	var calls int

	q := queryProbe(func(gotCtx context.Context, gotSQL string, gotArgs ...any) (pgx.Rows, error) {
		calls++
		require.Same(t, ctx, gotCtx)
		require.Equal(t, sql, gotSQL)
		require.Equal(t, args, gotArgs)

		return rows, nil
	})
	got, err := FetchValues[int64](ctx, q, sql, args...)
	require.NoError(t, err)
	require.Equal(t, []int64{7}, got)

	require.EqualValues(t, 1, calls)
	assert.True(t, rows.isClosed)
}

func TestExecOne(t *testing.T) {
	const query = "DELETE FROM items WHERE id = $1"

	tests := []struct {
		tag              string
		err, errExpected error
	}{
		{tag: "DELETE 0", err: nil, errExpected: pgx.ErrNoRows},
		{tag: "DELETE 1", err: nil, errExpected: nil},
		{tag: "DELETE 2", err: nil, errExpected: pgx.ErrTooManyRows},
		{tag: "", err: context.Canceled, errExpected: context.Canceled},
	}

	for _, tt := range tests {
		t.Run(tt.tag, func(t *testing.T) {
			var calls int

			db := execProbe(func(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
				calls++
				require.Equal(t, t.Context(), ctx)
				require.Equal(t, query, sql)
				require.Equal(t, []any{42}, args)

				return pgconn.NewCommandTag(tt.tag), tt.err
			})
			require.ErrorIs(t, ExecOne(t.Context(), db, query, 42), tt.errExpected)
			require.Equal(t, 1, calls)
		})
	}
}

func TestEscapeLike(t *testing.T) {
	tests := []struct{ input, want string }{
		{input: ""},
		{input: "Иван", want: "Иван"},
		{input: `50%_off\sale`, want: `50\%\_off\\sale`},
		{input: `a|b.*`, want: `a|b.*`},
		{input: `'quote'`, want: `'quote'`},
	}

	for _, tt := range tests {
		assert.Equal(t, tt.want, EscapeLike(tt.input))
	}
}

func TestExec(t *testing.T) {
	for _, errExpected := range []error{nil, context.Canceled} {
		var calls int

		db := execProbe(func(ctx context.Context, query string, args ...any) (pgconn.CommandTag, error) {
			calls++
			require.Equal(t, t.Context(), ctx)
			require.Equal(t, "DELETE FROM items WHERE id = $1", query)
			require.Equal(t, []any{7}, args)

			return pgconn.NewCommandTag("DELETE 0"), errExpected
		})
		require.ErrorIs(t, Exec(t.Context(), db, "DELETE FROM items WHERE id = $1", 7), errExpected)
		require.Equal(t, 1, calls)
	}
}

func TestFetchValueCardinality(t *testing.T) {
	tests := []struct {
		isSQLNoRowsExpected bool
		name                string
		rows                [][]any
		want                int64
		err                 error
	}{
		{name: "empty", err: pgx.ErrNoRows, isSQLNoRowsExpected: true},
		{name: "one", rows: [][]any{{int64(7)}}, want: 7},
		{name: "many", rows: [][]any{{int64(7)}, {int64(8)}}, err: pgx.ErrTooManyRows},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := makeFakeRows([]string{"id"}, tt.rows...)
			got, err := FetchValue[int64](t.Context(), fakeQuerier{rows: rows}, "SELECT id FROM items")
			require.ErrorIs(t, err, tt.err)
			if tt.isSQLNoRowsExpected {
				require.ErrorIs(t, err, sql.ErrNoRows)
			}

			assert.Equal(t, tt.want, got)
			assert.True(t, rows.isClosed)
		})
	}
}

func TestFetchOptionalRow(t *testing.T) {
	type row struct {
		ID int64 `db:"id"`
	}

	tests := []struct {
		name        string
		values      [][]any
		errQuery    error
		errScan     error
		errRows     error
		errExpected error
		isFound     bool
	}{
		{name: "empty"},
		{name: "one", values: [][]any{{int64(7)}}, isFound: true},
		{name: "many", values: [][]any{{int64(7)}, {int64(8)}}, errExpected: pgx.ErrTooManyRows},
		{name: "query", errQuery: context.Canceled, errExpected: context.Canceled},
		{name: "query_no_rows", errQuery: pgx.ErrNoRows, errExpected: pgx.ErrNoRows},
		{
			name:        "scan",
			values:      [][]any{{int64(7)}},
			errScan:     pgx.ErrNoRows,
			errExpected: pgx.ErrNoRows,
		},
		{name: "iteration", errRows: context.Canceled, errExpected: context.Canceled},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rows := makeFakeRows([]string{"id"}, tt.values...)
			rows.errScan = tt.errScan
			rows.err = tt.errRows
			tx := &fakeNativeTx{rows: rows, errQuery: tt.errQuery}

			got, err := FetchOptionalRow[row](t.Context(), tx, "SELECT")
			require.ErrorIs(t, err, tt.errExpected)

			if tt.isFound {
				assert.Equal(t, &row{ID: 7}, got)
			} else {
				assert.Nil(t, got)
			}

			if tt.errQuery == nil {
				assert.True(t, rows.isClosed)
			}
		})
	}
}

func TestFetchOptionalRowTerminalError(t *testing.T) {
	type row struct {
		ID int64 `db:"id"`
	}

	rows := &terminalRows{
		fakeRows:    makeFakeRows([]string{"id"}, []any{int64(7)}),
		errTerminal: context.Canceled,
	}
	tx := &fakeNativeTx{rows: rows}

	got, err := FetchOptionalRow[row](t.Context(), tx, "SELECT")
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, got)

	assert.True(t, rows.isClosed)
}

func TestFetchOptionalValue(t *testing.T) {
	tests := []struct {
		rows    [][]any
		isFound bool
		err     error
	}{
		{rows: nil, isFound: false, err: nil},
		{rows: [][]any{{int64(0)}}, isFound: true, err: nil},
		{rows: [][]any{{int64(1)}, {int64(2)}}, isFound: false, err: pgx.ErrTooManyRows},
	}

	for _, tt := range tests {
		rows := makeFakeRows([]string{"id"}, tt.rows...)
		v, err := FetchOptionalValue[int64](t.Context(), fakeQuerier{rows: rows}, "SELECT id")
		if tt.isFound {
			require.NotNil(t, v)
			assert.Zero(t, *v)
		} else {
			assert.Nil(t, v)
		}
		require.ErrorIs(t, err, tt.err)
		assert.True(t, rows.isClosed)
	}
}

func TestFetchTerminalError(t *testing.T) {
	rows := &terminalRows{fakeRows: makeWarehouseRows(7), errTerminal: context.Canceled}
	item, err := FetchRow[warehouse](t.Context(), fakeQuerier{rows: rows}, "SELECT")
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, int64(7), item.ID)
	require.True(t, rows.isClosed)

	values := &terminalRows{
		fakeRows:    makeFakeRows([]string{"id"}, []any{int64(42)}),
		errTerminal: context.Canceled,
	}
	value, err := FetchValue[int64](t.Context(), fakeQuerier{rows: values}, "SELECT")
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, int64(42), value)
	require.True(t, values.isClosed)
}

func BenchmarkFetchOptional(b *testing.B) {
	type item struct {
		ID int64 `db:"id"`
	}

	b.Run("row", func(b *testing.B) {
		rows := makeFakeRows([]string{"id"}, []any{int64(42)})
		q := &fakeQuerier{rows: rows}
		ctx := b.Context()
		b.ReportAllocs()
		for b.Loop() {
			rows.index, rows.isClosed = 0, false
			v, err := FetchOptionalRow[item](ctx, q, "SELECT")
			if err != nil || v == nil || v.ID != 42 {
				b.Fatal(v, err)
			}
		}
	})
	b.Run("value", func(b *testing.B) {
		rows := makeFakeRows([]string{"id"}, []any{int64(42)})
		q := &fakeQuerier{rows: rows}
		ctx := b.Context()
		b.ReportAllocs()
		for b.Loop() {
			rows.index, rows.isClosed = 0, false
			v, err := FetchOptionalValue[int64](ctx, q, "SELECT")
			if err != nil || v == nil || *v != 42 {
				b.Fatal(v, err)
			}
		}
	})
}
