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

type fakeQuerier struct {
	rows pgx.Rows
	err  error
}

func (q fakeQuerier) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return q.rows, q.err
}

var _ pgx.Rows = (*fakeRows)(nil)

type fakeRows struct {
	typeMap  *pgtype.Map
	fields   []pgconn.FieldDescription
	values   [][]any
	index    int
	current  []any
	err      error
	scanErr  error
	isClosed bool
}

func makeFakeRows(columns []string, values ...[]any) *fakeRows {
	fields := make([]pgconn.FieldDescription, len(columns))

	for i, column := range columns {
		fields[i].Name = column
	}

	return &fakeRows{fields: fields, values: values}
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
	if r.scanErr != nil {
		r.Close()

		return r.scanErr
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

// Scenario Outline: Fetch all rows in the order returned
// Given a query with two arguments returns two rows
// When the application calls <method> with the original context, SQL, and arguments
// Then the transaction receives exactly one query with the same context, SQL, and arguments in the same order
// And the result contains <values> in the order returned, with no error
// And the result set is closed
func TestTxFetchLists(t *testing.T) {
	const query = "select results where tenant = $1 and active = $2"
	args := []any{"tenant", true}
	for _, method := range []string{"FetchRows", "FetchValues"} {
		t.Run(method, func(t *testing.T) {
			ctx := t.Context()
			rows := makeWarehouseRows(2, 1)
			if method == "FetchValues" {
				rows = makeFakeRows([]string{"id"}, []any{int64(2)}, []any{int64(1)})
			}
			native := &fakeNativeTx{rows: rows}
			tx := makeTx(native)

			if method == "FetchRows" {
				got, err := tx.FetchRows[warehouse](ctx, query, args...)
				require.NoError(t, err)
				assert.Equal(t, []warehouse{{ID: 2, CityEng: "Istanbul"}, {ID: 1, CityEng: "Istanbul"}}, got)
			} else {
				got, err := tx.FetchValues[int64](ctx, query, args...)
				require.NoError(t, err)
				assert.Equal(t, []int64{2, 1}, got)
			}

			assert.Equal(t, 1, native.queryCalls)
			assert.Same(t, ctx, native.queryCtx)
			assert.Equal(t, query, native.querySQL)
			assert.Equal(t, []any{"tenant", true}, native.queryArgs)
			assert.True(t, rows.isClosed)
		})
	}
}

// Scenario Outline: A strict fetch requires exactly one row
// Given a query successfully opens a result set containing <count> rows
// When the application requests exactly one row
// Then it receives <result>
// And the result set is closed
func TestTxFetchRowCardinality(t *testing.T) {
	for _, tc := range []struct {
		name    string
		ids     []int64
		want    warehouse
		wantErr error
	}{
		{name: "empty", wantErr: pgx.ErrNoRows},
		{name: "one", ids: []int64{7}, want: warehouse{ID: 7, CityEng: "Istanbul"}},
		{name: "many", ids: []int64{7, 8}, wantErr: pgx.ErrTooManyRows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := makeWarehouseRows(tc.ids...)
			got, err := makeTx(&fakeNativeTx{rows: rows}).FetchRow[warehouse](t.Context(), "select")

			require.ErrorIs(t, err, tc.wantErr)
			if tc.wantErr == pgx.ErrNoRows {
				assert.ErrorIs(t, err, sql.ErrNoRows)
			}
			assert.Equal(t, tc.want, got)
			assert.True(t, rows.isClosed)
		})
	}
}

// Scenario Outline: An immediate query error reaches the caller
// Given a query immediately returns error E
// When the application calls <method>
// Then the application receives <value> and the original error E
func TestCollectPropagatesQueryError(t *testing.T) {
	cause := errors.New("query failed")
	tx := makeTx(&fakeNativeTx{queryErr: cause})
	t.Run("FetchValues", func(t *testing.T) {
		got, err := tx.FetchValues[int64](t.Context(), "select")
		require.Same(t, cause, err)
		assert.Nil(t, got)
	})
	t.Run("FetchValue", func(t *testing.T) {
		got, err := tx.FetchValue[int64](t.Context(), "select")
		require.Same(t, cause, err)
		assert.Zero(t, got)
	})
}

func TestFetchIntoClosesOnError(t *testing.T) {
	bad := makeFakeRows([]string{"id"}, []any{int64(1)}, []any{"invalid"})
	buffer := make([]int64, 0, 2)
	got, err := collectInto(
		context.Background(),
		fakeQuerier{rows: bad},
		buffer,
		pgx.RowTo[int64],
		"query",
	)
	if err == nil || got != nil || !bad.isClosed || buffer[:1][0] != 1 {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

func TestCollectClosesRowsOnScanError(t *testing.T) {
	errExpected := errors.New("scan failed")
	rows := makeFakeRows([]string{"id"}, []any{int64(1)})
	rows.scanErr = errExpected

	_, err := collectMany(
		context.Background(),
		fakeQuerier{rows: rows},
		pgx.RowTo[int64],
		"select",
	)
	if !errors.Is(err, errExpected) {
		t.Fatalf("collectMany error = %v, want %v", err, errExpected)
	}

	if !rows.isClosed {
		t.Fatal("collectMany did not close rows after a scan error")
	}
}

type warehouse struct {
	ID      int64  `db:"id"      json:"id"`
	CityEng string `db:"city_eng" json:"cityEng"`
}

func makeWarehouseRows(ids ...int64) *fakeRows {
	values := make([][]any, 0, len(ids))

	for _, id := range ids {
		values = append(values, []any{id, "Istanbul"})
	}

	return makeFakeRows([]string{"id", "city_eng"}, values...)
}

// Scenario: A successful query with no rows returns a non-nil empty slice
// Given a query succeeds and returns no rows
// When the application reads all values
// Then the result is a non-nil slice of length zero
// And there is no error and the result set is closed
func TestCollectManyEmptyResult(t *testing.T) {
	rows := makeWarehouseRows()
	got, err := makeTx(&fakeNativeTx{rows: rows}).FetchRows[warehouse](t.Context(), "select")

	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Empty(t, got)
	assert.True(t, rows.isClosed)
}

// Scenario Outline: An error after the first row discards the partial list
// Given the first row has been decoded successfully
// When error E occurs while <stage>
// Then the method returns nil and error E
// And the result set is closed
func TestCollectManyDiscardsPartialResult(t *testing.T) {
	for _, stage := range []string{"scan", "iteration"} {
		t.Run(stage, func(t *testing.T) {
			errExpected := errors.New("row failed")
			rows := makeFakeRows([]string{"id"}, []any{int64(1)}, []any{int64(2)})
			calls := 0
			scan := func(row pgx.CollectableRow) (int64, error) {
				calls++
				if calls == 2 {
					if stage == "scan" {
						return 0, errExpected
					}
					// Surface the iteration error after successful decoding.
					rows.err = errExpected
				}

				return pgx.RowTo[int64](row)
			}
			got, err := collectMany(
				context.Background(),
				fakeQuerier{rows: rows},
				scan,
				"select",
			)
			require.Same(t, errExpected, err)
			assert.Nil(t, got)
			assert.Equal(t, 2, calls)
			assert.True(t, rows.isClosed)
		})
	}
}

type queryProbe func(context.Context, string, ...any) (pgx.Rows, error)

func (q queryProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return q(ctx, sql, args...)
}

func TestCollectManyPreservesQueryInputs(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sql = "select id where tenant = $1 and active = $2"
	args := []any{"tenant", true}
	rows := makeFakeRows([]string{"id"}, []any{int64(7)})
	calls := 0
	q := queryProbe(func(gotCtx context.Context, gotSQL string, gotArgs ...any) (pgx.Rows, error) {
		calls++
		if gotCtx != ctx || gotSQL != sql || !reflect.DeepEqual(gotArgs, args) {
			t.Fatal("query inputs changed")
		}

		return rows, nil
	})
	got, err := collectMany(
		ctx,
		q,
		func(row pgx.CollectableRow) (int64, error) {
			value, err := pgx.RowTo[int64](row)
			if err != nil {
				return 0, err
			}

			return value * 2, nil
		},
		sql,
		args...,
	)
	if err != nil || !reflect.DeepEqual(got, []int64{14}) {
		t.Fatalf("collectMany = %v, %v; want [14]", got, err)
	}

	if calls != 1 || !rows.isClosed {
		t.Fatalf("query calls = %d, closed = %v", calls, rows.isClosed)
	}
}
