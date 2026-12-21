//go:build integration

package pgfx_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uchaloop/pgfx"
)

func TestFetchOptionalRowPostgres(t *testing.T) {
	ctx, db, cleanup := makeIntegrationDB(t, 10*time.Second)
	defer cleanup()

	type row struct {
		ID int64 `db:"id"`
	}

	check := func(t *testing.T, q pgfx.Querier) {
		t.Helper()

		got, err := pgfx.FetchOptionalRow[row](ctx, q, "SELECT $1::bigint AS id", int64(7))
		if err != nil || got == nil || got.ID != 7 {
			t.Fatalf("one row: %+v, %v", got, err)
		}

		got, err = pgfx.FetchOptionalRow[row](ctx, q, "SELECT 1::bigint AS id WHERE FALSE")
		if err != nil || got != nil {
			t.Fatalf("empty: %+v, %v", got, err)
		}

		if _, err := pgfx.FetchRow[row](ctx, q, "SELECT 1::bigint AS id WHERE FALSE"); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("FetchRow contract: %v", err)
		}

		const query = `
SELECT id
FROM generate_series(1::bigint, 2) AS items(id)
`

		got, err = pgfx.FetchOptionalRow[row](ctx, q, query)
		if !errors.Is(err, pgx.ErrTooManyRows) || got != nil {
			t.Fatalf("many: %+v, %v", got, err)
		}

		got, err = pgfx.FetchOptionalRow[row](ctx, q, "SELECT 'not an integer'::text AS id")
		if err == nil || got != nil {
			t.Fatalf("decode: %+v, %v", got, err)
		}
	}

	t.Run("pool", func(t *testing.T) {
		check(t, db)
	})

	err := pgx.BeginTxFunc(
		ctx,
		db,
		pgx.TxOptions{},
		func(tx pgx.Tx) error {
			t.Run("transaction", func(t *testing.T) {
				check(t, tx)
			})

			return nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}

	canceled, cancelNow := context.WithCancel(ctx)
	cancelNow()

	got, err := pgfx.FetchOptionalRow[row](canceled, db, "SELECT 1::bigint AS id")
	if got != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled query: %v, %v", got, err)
	}
}

func TestFetchOptionalValueNullablePostgres(t *testing.T) {
	ctx, db, cleanup := makeIntegrationDB(t, 10*time.Second)
	defer cleanup()
	tests := []struct {
		sql  string
		want *pgtype.Int8
	}{
		{sql: "SELECT NULL::bigint WHERE FALSE", want: nil},
		{sql: "SELECT NULL::bigint", want: &pgtype.Int8{}},
		{sql: "SELECT 0::bigint", want: &pgtype.Int8{Valid: true}},
	}

	for _, tt := range tests {
		got, err := pgfx.FetchOptionalValue[pgtype.Int8](ctx, db, tt.sql)
		if err != nil || (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
			t.Fatalf("%s: got %v, %v; want %v", tt.sql, got, err, tt.want)
		}
	}
}

func TestQueuePostgres(t *testing.T) {
	ctx, db, cleanup := makeIntegrationDB(t, 10*time.Second)
	defer cleanup()
	type item struct {
		ID int64 `db:"id"`
	}
	var result struct {
		Item    item
		Items   []item
		Count   int64
		IDs     []int64
		Missing *item
		Zero    *int64
	}

	result.Missing = &item{ID: 99}
	var batch pgx.Batch

	pgfx.QueueRow(&batch, &result.Item, "SELECT @id::bigint AS id", pgx.StrictNamedArgs{"id": 7})
	pgfx.QueueRows(&batch, &result.Items, "SELECT 1::bigint AS id WHERE FALSE")
	pgfx.QueueOptionalRow(&batch, &result.Missing, "SELECT 1::bigint AS id WHERE FALSE")
	pgfx.QueueOptionalValue(&batch, &result.Zero, "SELECT 0::bigint")
	pgfx.QueueValue(&batch, &result.Count, "SELECT $1::bigint", 2)
	pgfx.QueueValues(&batch, &result.IDs, "SELECT generate_series(1, 2)::bigint")
	err := db.SendBatch(ctx, &batch).Close()
	require.NoError(t, err)
	require.Equal(t, item{ID: 7}, result.Item)
	require.Equal(t, []item{}, result.Items)
	require.Nil(t, result.Missing)
	require.NotNil(t, result.Zero)
	require.Zero(t, *result.Zero)
	require.Equal(t, int64(2), result.Count)
	require.Equal(t, []int64{1, 2}, result.IDs)

	var (
		failed  pgx.Batch
		partial [3]int
	)

	pgfx.QueueValue(&failed, &partial[0], "SELECT 1")
	pgfx.QueueValue(&failed, &partial[1], "SELECT generate_series(1, 2)")
	pgfx.QueueValue(&failed, &partial[2], "SELECT 3")
	err = db.SendBatch(ctx, &failed).Close()
	require.ErrorIs(t, err, pgx.ErrTooManyRows)
	require.Equal(t, [3]int{1, 0, 0}, partial)
}

func TestQueueExecOnePostgres(t *testing.T) {
	ctx, db, cleanup := makeIntegrationDB(t, 10*time.Second)
	defer cleanup()
	tests := []struct {
		n           int
		errExpected error
	}{
		{n: 0, errExpected: pgx.ErrNoRows},
		{n: 1, errExpected: nil},
		{n: 2, errExpected: pgx.ErrTooManyRows},
	}

	for _, tt := range tests {
		err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			const (
				createTable = `
CREATE TEMP TABLE queued_items (
    id int
)
ON COMMIT DROP
`
				insertItems = `
INSERT INTO queued_items
SELECT generate_series(1, $1::int)
`
			)

			if err := pgfx.Exec(ctx, tx, createTable); err != nil {
				return err
			}

			var batch pgx.Batch

			pgfx.QueueExecOne(&batch, insertItems, tt.n)

			return tx.SendBatch(ctx, &batch).Close()
		})
		require.ErrorIs(t, err, tt.errExpected)
	}
}

func TestBatchTransactionPostgres(t *testing.T) {
	t.Setenv("PGFX_TEST_MAX_CONNS", "1")
	ctx, db, cleanup := makeIntegrationDB(t, 20*time.Second)
	defer cleanup()

	const (
		createTable = `
CREATE TEMP TABLE batch_items (
    id int UNIQUE DEFERRABLE INITIALLY DEFERRED
)
`
		insert = "INSERT INTO pg_temp.batch_items (id) VALUES ($1)"
	)

	require.NoError(t, pgfx.Exec(ctx, db, createTable))
	tests := []struct {
		name        string
		query       string
		isImplicit  bool
		isDuplicate bool
		errExpected error
		closeCode   string
		want        int
	}{
		{name: "commit", query: "SELECT 1", want: 2},
		{name: "callback", query: "SELECT generate_series(1, 2)", errExpected: pgx.ErrTooManyRows},
		{
			name:        "implicit callback",
			query:       "SELECT generate_series(1, 2)",
			isImplicit:  true,
			errExpected: pgx.ErrTooManyRows,
			want:        2,
		},
		{name: "sql", query: "SELECT 1 / 0", closeCode: pgerrcode.DivisionByZero},
		{name: "prepare", query: "SELECT * FROM pg_temp.missing_batch_items", closeCode: pgerrcode.UndefinedTable},
		{name: "deferred constraint", query: "SELECT 1", isDuplicate: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, pgfx.Exec(ctx, db, "TRUNCATE pg_temp.batch_items"))

			var (
				batch pgx.Batch
				value int
			)

			if !tt.isImplicit {
				batch.BeginTx(pgx.TxOptions{})
			}
			pgfx.QueueExecOne(&batch, insert, 1)
			pgfx.QueueValue(&batch, &value, tt.query)
			id := 2
			if tt.isDuplicate {
				id = 1
			}
			pgfx.QueueExecOne(&batch, insert, id)

			results := db.SendBatch(ctx, &batch)
			tx := results.Tx()
			closeErr := results.Close()
			if tx != nil {
				assert.Equal(t, int32(1), db.Stat().AcquiredConns())
				if closeErr != nil {
					err := tx.Rollback(ctx)
					if !errors.Is(err, pgx.ErrTxClosed) {
						require.NoError(t, err)
					}
				} else {
					err := tx.Commit(ctx)
					if tt.isDuplicate {
						pgErr, ok := errors.AsType[*pgconn.PgError](err)
						require.True(t, ok)
						require.Equal(t, pgerrcode.UniqueViolation, pgErr.Code)
					} else {
						require.NoError(t, err)
					}
				}
			}
			require.Equal(t, tt.isImplicit, tx == nil)
			if closeErr == nil {
				require.Equal(t, 1, value)
			}
			if tt.closeCode != "" {
				pgErr, ok := errors.AsType[*pgconn.PgError](closeErr)
				require.True(t, ok)
				require.Equal(t, tt.closeCode, pgErr.Code)
			} else {
				require.ErrorIs(t, closeErr, tt.errExpected)
			}

			require.Zero(t, db.Stat().AcquiredConns())
			count, err := pgfx.FetchValue[int](ctx, db, "SELECT COUNT(*) FROM pg_temp.batch_items")
			require.NoError(t, err)
			require.Equal(t, tt.want, count)
		})
	}
}

func TestBeginValuePostgres(t *testing.T) {
	t.Setenv("PGFX_TEST_MAX_CONNS", "1")

	ctx, db, cleanup := makeIntegrationDB(t, 10*time.Second)
	defer cleanup()

	if db.Config().MaxConns != 1 {
		t.Fatalf("max connections = %d, want 1", db.Config().MaxConns)
	}

	got, err := pgfx.BeginValue(ctx, db, func(tx pgx.Tx) (int, error) {
		const query = `
CREATE TEMP TABLE value_test (
    id int UNIQUE DEFERRABLE INITIALLY DEFERRED
)
ON COMMIT DROP
`

		err := pgfx.Exec(ctx, tx, query)
		if err != nil {
			return 0, err
		}

		nested, err := pgfx.BeginValue(ctx, tx, func(child pgx.Tx) (int, error) {
			const query = `
INSERT INTO value_test
VALUES (1)
RETURNING id
`

			return pgfx.FetchValue[int](ctx, child, query)
		})
		if err != nil || nested != 1 {
			t.Fatalf("savepoint: %d, %v", nested, err)
		}

		errExpected := errors.New("rollback requested")
		failed, err := pgfx.BeginValue(ctx, tx, func(child pgx.Tx) (int, error) {
			if _, err := child.Exec(ctx, "INSERT INTO value_test VALUES (2)"); err != nil {
				return 0, err
			}

			return 99, errExpected
		})
		if failed != 0 || !errors.Is(err, errExpected) {
			t.Fatalf("rollback: %d, %v", failed, err)
		}

		return pgfx.FetchValue[int](ctx, tx, "SELECT COUNT(*) FROM value_test")
	})
	if err != nil || got != 1 {
		t.Fatalf("commit: %d, %v", got, err)
	}

	got, err = pgfx.BeginTxValue(
		ctx,
		db,
		pgx.TxOptions{},
		func(tx pgx.Tx) (int, error) {
			const query = `
CREATE TEMP TABLE value_commit_failure (
    id int UNIQUE DEFERRABLE INITIALLY DEFERRED
)
ON COMMIT DROP;

INSERT INTO value_commit_failure
VALUES
    (1),
    (1)
`

			if err := pgfx.Exec(ctx, tx, query); err != nil {
				return 0, err
			}

			return 99, nil
		},
	)
	if got != 0 || pgfx.SQLState(err) != pgerrcode.UniqueViolation {
		t.Fatalf("commit failure: %d, %v", got, err)
	}

	const query = `
CREATE TEMP TABLE value_rollback (
    id int PRIMARY KEY
);

INSERT INTO value_rollback
VALUES (0)
`

	if _, err := db.Exec(ctx, query); err != nil {
		t.Fatal(err)
	}

	func() {
		defer func() {
			if recover() != "transaction panic" {
				t.Fatal("panic was not preserved")
			}
		}()

		_, _ = pgfx.BeginTxValue(
			ctx,
			db,
			pgx.TxOptions{},
			func(tx pgx.Tx) (int, error) {
				if _, err := tx.Exec(ctx, "INSERT INTO value_rollback VALUES (1)"); err != nil {
					t.Fatal(err)
				}

				panic("transaction panic")
			},
		)
	}()

	rows, err := pgfx.FetchValues[int](ctx, db, "SELECT id FROM value_rollback ORDER BY id")
	if err != nil || len(rows) != 1 || rows[0] != 0 {
		t.Fatalf("rows after panic: %v, %v", rows, err)
	}

	errExpected := errors.New("callback failed")
	got, err = pgfx.BeginTxValue(
		ctx,
		db,
		pgx.TxOptions{},
		func(tx pgx.Tx) (int, error) {
			if _, err := tx.Exec(ctx, "INSERT INTO value_rollback VALUES (2)"); err != nil {
				return 0, err
			}

			return 99, errExpected
		},
	)
	if got != 0 || !errors.Is(err, errExpected) {
		t.Fatalf("callback error: %d, %v", got, err)
	}

	rows, err = pgfx.FetchValues[int](ctx, db, "SELECT id FROM value_rollback ORDER BY id")
	if err != nil || len(rows) != 1 || rows[0] != 0 {
		t.Fatalf("rows after callback error: %v, %v", rows, err)
	}

	canceled, cancelNow := context.WithCancel(ctx)
	cancelNow()

	got, err = pgfx.BeginTxValue(
		canceled,
		db,
		pgx.TxOptions{},
		func(pgx.Tx) (int, error) {
			t.Fatal("callback called after failed begin")

			return 99, nil
		},
	)
	if got != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled begin: %d, %v", got, err)
	}
}

func TestExecOneRollbackPostgres(t *testing.T) {
	ctx, db, cleanup := makeIntegrationDB(t, 10*time.Second)
	defer cleanup()

	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		const createTable = `
CREATE TEMP TABLE exec_items (
    id int
)
ON COMMIT DROP
`

		if err := pgfx.Exec(ctx, tx, createTable); err != nil {
			return err
		}

		if err := pgfx.ExecOne(ctx, tx, "INSERT INTO exec_items VALUES ($1)", 1); err != nil {
			return err
		}

		if err := pgfx.ExecOne(ctx, tx, "INSERT INTO exec_items VALUES ($1)", 2); err != nil {
			return err
		}

		if err := pgfx.ExecOne(ctx, tx, "DELETE FROM exec_items WHERE id = $1", 3); !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("missing row: %v", err)
		}

		err := pgx.BeginFunc(ctx, tx, func(child pgx.Tx) error {
			return pgfx.ExecOne(ctx, child, "DELETE FROM exec_items")
		})
		if !errors.Is(err, pgx.ErrTooManyRows) {
			return fmt.Errorf("multiple rows: %v", err)
		}

		count, err := pgfx.FetchValue[int](ctx, tx, "SELECT COUNT(*) FROM exec_items")
		if err != nil {
			return err
		}

		if count != 2 {
			return fmt.Errorf("rows after rollback = %d, want 2", count)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
