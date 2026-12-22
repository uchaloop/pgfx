package pgfx

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func BenchmarkExec(b *testing.B) {
	const query = "DELETE FROM items WHERE id = $1"

	ctx := b.Context()
	tag := pgconn.NewCommandTag("DELETE 1")
	db := execProbe(func(context.Context, string, ...any) (pgconn.CommandTag, error) {
		return tag, nil
	})

	b.Run("exec", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := Exec(ctx, db, query, 7); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("one", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if err := ExecOne(ctx, db, query, 7); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("queue/register", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var batch pgx.Batch

			QueueExecOne(&batch, query, 7)
		}
	})
	b.Run("queue/callback", func(b *testing.B) {
		var batch pgx.Batch

		QueueExecOne(&batch, query, 7)
		callback := batch.QueuedQueries[0].Fn
		results := &batchProbe{tag: tag}
		b.ReportAllocs()
		for b.Loop() {
			if err := callback(results); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkQueue(b *testing.B) {
	var (
		item          warehouse
		items         []warehouse
		value         int64
		values        []int64
		optionalItem  *warehouse
		optionalValue *int64
	)

	tests := []struct {
		name  string
		rows  *fakeRows
		queue func(*pgx.Batch)
	}{
		{
			name:  "value",
			rows:  makeFakeRows([]string{"id"}, []any{int64(7)}),
			queue: func(batch *pgx.Batch) { QueueValue(batch, &value, "SELECT $1", 7) },
		},
		{
			name:  "row",
			rows:  makeWarehouseRows(7),
			queue: func(batch *pgx.Batch) { QueueRow(batch, &item, "SELECT $1", 7) },
		},
		{
			name:  "values",
			rows:  makeFakeRows([]string{"id"}, []any{int64(7)}, []any{int64(8)}),
			queue: func(batch *pgx.Batch) { QueueValues(batch, &values, "SELECT $1", 7) },
		},
		{
			name:  "rows",
			rows:  makeWarehouseRows(7, 8),
			queue: func(batch *pgx.Batch) { QueueRows(batch, &items, "SELECT $1", 7) },
		},
		{
			name: "optional_value",
			rows: makeFakeRows([]string{"id"}, []any{int64(7)}),
			queue: func(batch *pgx.Batch) {
				QueueOptionalValue(batch, &optionalValue, "SELECT $1", 7)
			},
		},
		{
			name: "optional_row",
			rows: makeWarehouseRows(7),
			queue: func(batch *pgx.Batch) {
				QueueOptionalRow(batch, &optionalItem, "SELECT $1", 7)
			},
		},
	}

	for _, tt := range tests {
		b.Run(tt.name+"/register", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var batch pgx.Batch

				tt.queue(&batch)
			}
		})
		b.Run(tt.name+"/callback", func(b *testing.B) {
			var batch pgx.Batch

			tt.queue(&batch)
			callback := batch.QueuedQueries[0].Fn
			results := &queuedRows{rows: tt.rows}
			b.ReportAllocs()
			for b.Loop() {
				tt.rows.index, tt.rows.isClosed = 0, false
				if err := callback(results); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkFetch(b *testing.B) {
	ctx := b.Context()
	tests := []struct {
		name string
		rows *fakeRows
		run  func(Querier) error
	}{
		{
			name: "value",
			rows: makeFakeRows([]string{"id"}, []any{int64(7)}),
			run: func(q Querier) error {
				if _, err := FetchValue[int64](ctx, q, "SELECT"); err != nil {
					return err
				}

				return nil
			},
		},
		{
			name: "values",
			rows: makeFakeRows([]string{"id"}, []any{int64(7)}, []any{int64(8)}),
			run: func(q Querier) error {
				if _, err := FetchValues[int64](ctx, q, "SELECT"); err != nil {
					return err
				}

				return nil
			},
		},
		{
			name: "row",
			rows: makeWarehouseRows(7),
			run: func(q Querier) error {
				if _, err := FetchRow[warehouse](ctx, q, "SELECT"); err != nil {
					return err
				}

				return nil
			},
		},
		{
			name: "rows",
			rows: makeWarehouseRows(7, 8),
			run: func(q Querier) error {
				if _, err := FetchRows[warehouse](ctx, q, "SELECT"); err != nil {
					return err
				}

				return nil
			},
		},
	}

	for _, tt := range tests {
		b.Run(tt.name, func(b *testing.B) {
			q := &fakeQuerier{rows: tt.rows}
			b.ReportAllocs()
			for b.Loop() {
				tt.rows.index, tt.rows.isClosed = 0, false
				if err := tt.run(q); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkBeginValue(b *testing.B) {
	ctx := b.Context()
	fn := func(pgx.Tx) (int64, error) { return 7, nil }

	b.Run("default", func(b *testing.B) {
		tx := &fakeNativeTx{}
		db := &fakeNativeTx{nested: tx}
		b.ReportAllocs()
		for b.Loop() {
			tx.isClosed = false
			if got, err := BeginValue(ctx, db, fn); err != nil || got != 7 {
				b.Fatal(got, err)
			}
		}
	})
	b.Run("options", func(b *testing.B) {
		db := &txStarter{tx: &fakeNativeTx{}}
		opts := pgx.TxOptions{IsoLevel: pgx.Serializable}
		b.ReportAllocs()
		for b.Loop() {
			db.tx.isClosed = false
			if got, err := BeginTxValue(ctx, db, opts, fn); err != nil || got != 7 {
				b.Fatal(got, err)
			}
		}
	})
}
