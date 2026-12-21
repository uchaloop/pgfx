package pgfx_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/page"
	"github.com/uchaloop/pgfx/pgfxtest"
	"go.uber.org/fx"
)

type Product struct {
	ID         int64  `db:"id"`
	CategoryID int64  `db:"category_id"`
	Name       string `db:"name"`
	Price      int64  `db:"price"`
}

func makeExampleDB(ctx context.Context, opts ...pgfx.Option) (*pgxpool.Pool, func()) {
	cfg, err := pgfxtest.Config()
	if err != nil {
		panic(err)
	}

	const seed = `
CREATE TEMP TABLE products (
    id bigint PRIMARY KEY,
    category_id bigint NOT NULL,
    name text NOT NULL,
    price bigint NOT NULL
);

INSERT INTO pg_temp.products VALUES (42, 1, 'Tea', 100), (43, 1, 'Coffee', 200)
`

	opts = append(opts, pgfx.WithPoolConfig(func(config *pgxpool.Config) {
		config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			return pgfx.Exec(ctx, conn, seed)
		}
	}))

	var db *pgxpool.Pool

	app := fx.New(
		fx.NopLogger,

		fx.Supply(
			cfg,
		),

		pgfx.Module,
		pgfx.Options(opts...),

		fx.Populate(
			&db,
		),
	)
	if err := app.Start(ctx); err != nil {
		panic(err)
	}

	return db, func() {
		stop, cancel := context.WithTimeout(context.Background(), app.StopTimeout())
		defer cancel()

		if err := app.Stop(stop); err != nil {
			panic(err)
		}
	}
}

func ExampleModule() {
	fx.New(
		fx.Supply(
			pgfx.Config{Host: "localhost:5432", Database: "catalog"},
		),

		pgfx.Module,

		fx.Invoke(
			registerExampleQuery,
		),
	).Run()
}

func ExampleModuleFor() {
	fx.New(
		fx.Supply(
			fx.Annotate(
				pgfx.Config{Host: "replica:5432", Database: "catalog"},
				fx.ResultTags(`name:"replica"`),
			),
		),

		pgfx.ModuleFor("replica"),

		fx.Invoke(
			fx.Annotate(
				registerExampleQuery,
				fx.ParamTags("", `name:"replica"`),
			),
		),
	).Run()
}

func registerExampleQuery(lc fx.Lifecycle, db *pgxpool.Pool) {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			value, err := pgfx.FetchValue[int](ctx, db, "SELECT 1")
			if err != nil {
				return err
			}

			fmt.Println(value)

			return nil
		},
	})
}

func ExampleFetchRow() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	const query = `
SELECT id, category_id, name, price
FROM products
WHERE id = $1
`

	product, err := pgfx.FetchRow[Product](ctx, db, query, 42)
	if err != nil {
		panic(err)
	}

	fmt.Println(product.Name, product.Price)
}

func ExampleFetchRows() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	const query = `
SELECT id, category_id, name, price
FROM products
WHERE category_id = $1
ORDER BY id
`

	products, err := pgfx.FetchRows[Product](ctx, db, query, 1)
	if err != nil {
		panic(err)
	}

	fmt.Println(products)
}

func ExampleFetchValue() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	const query = `
SELECT COUNT(*)
FROM products
`

	count, err := pgfx.FetchValue[int64](ctx, db, query)
	if err != nil {
		panic(err)
	}

	fmt.Println(count)
}

func ExampleFetchValues() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	const query = `
SELECT id
FROM products
WHERE price >= $1
ORDER BY id
`

	ids, err := pgfx.FetchValues[int64](ctx, db, query, 100)
	if err != nil {
		panic(err)
	}

	fmt.Println(ids)
}

func ExampleFetchOptionalRow() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	const query = `
SELECT id, category_id, name, price
FROM products
WHERE id = $1
`

	for _, id := range []int64{42, 99} {
		value, err := pgfx.FetchOptionalRow[Product](ctx, db, query, id)
		if err != nil {
			panic(err)
		}

		if value == nil {
			fmt.Println("not found")
			continue
		}

		fmt.Println(value.ID)
	}

}

func ExampleFetchPage() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	const query = `
SELECT id, category_id, name, price, COUNT(*) OVER () AS total
FROM products
WHERE category_id = @categoryID
`

	pagination := page.Sortable[string]{"price": "price"}.WithTie("id")
	list, total, err := pgfx.FetchPage[Product](
		ctx,
		db,
		query,
		pgx.NamedArgs{"categoryID": 1},
		pagination.Spec(1, 0, "price", true),
	)
	if err != nil {
		panic(err)
	}

	for _, product := range list {
		fmt.Println(product.Name, total)
	}
}

func ExampleFetchCursor() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	const query = `
SELECT id, category_id, name, price
FROM products
WHERE @after::bigint IS NULL OR id > @after
ORDER BY id
`

	var after *int64

	for {
		list, next, isNext, err := pgfx.FetchCursor(
			ctx,
			db,
			query,
			pgx.NamedArgs{"after": after},
			1,
			func(p Product) int64 { return p.ID },
		)
		if err != nil {
			panic(err)
		}

		for _, product := range list {
			fmt.Println(product.Name)
		}

		if !isNext {
			return
		}
		after = &next
	}
}

func ExampleBeginValue() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	const query = `
UPDATE products
SET price = price + $1
WHERE id = $2
RETURNING price
`

	value, err := pgfx.BeginValue(
		ctx,
		db,
		func(tx pgx.Tx) (int64, error) {
			price, err := pgfx.FetchValue[int64](ctx, tx, query, 10, 42)
			if err != nil {
				return 0, err
			}

			if price > 105 {
				if err := pgfx.ExecOne(ctx, tx, "UPDATE products SET price = $1 WHERE id = $2", price, 43); err != nil {
					return 0, err
				}
			}

			return price, nil
		},
	)
	if err != nil {
		panic(err)
	}

	fmt.Println(value)
}

func Example_nestedTransaction() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	err := pgx.BeginFunc(
		ctx,
		db,
		func(tx pgx.Tx) error {

			return pgx.BeginFunc(
				ctx,
				tx,
				func(nested pgx.Tx) error {
					const query = `
UPDATE products
SET price = $1
WHERE id = $2
`

					return pgfx.ExecOne(ctx, nested, query, 150, 42)
				},
			)
		},
	)
	if err != nil {
		panic(err)
	}
}

func ExampleReadWithFallback() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	replica, stopReplica := makeExampleDB(ctx, pgfx.WithName("replica"))
	defer stopReplica()
	primary, stopPrimary := makeExampleDB(ctx, pgfx.WithName("primary"))
	defer stopPrimary()

	const query = `
SELECT name
FROM products
ORDER BY id
`

	names, err := pgfx.ReadWithFallback(
		ctx,
		[]*pgxpool.Pool{replica, primary},
		func(ctx context.Context, db *pgxpool.Pool) ([]string, error) {
			return pgfx.FetchValues[string](ctx, db, query)
		},
	)
	if err != nil {
		panic(err)
	}

	fmt.Println(names)
}

func ExampleQueueValues() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	var (
		result struct {
			IDs   []int64
			Price *int64
		}
		batch pgx.Batch
	)

	const (
		listIDs = `
SELECT id
FROM products
WHERE category_id = $1
ORDER BY id
`
		fetchPrice = `
SELECT price
FROM products
WHERE id = $1
`
	)

	pgfx.QueueValues(&batch, &result.IDs, listIDs, 1)
	pgfx.QueueOptionalValue(&batch, &result.Price, fetchPrice, 99)

	if err := db.SendBatch(ctx, &batch).Close(); err != nil {
		panic(err)
	}

	fmt.Println(result.IDs, result.Price)
}

func ExampleWithQueryName() {
	fmt.Println(pgfx.QueryName(pgfx.WithQueryName(context.Background(), "products.list")))
	// Output: products.list
}

func ExampleWithQueryMetrics() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(
		ctx,
		pgfx.WithQueryMetrics(func(metric pgfx.QueryMetric) {
			if len(metric.Name) != 0 {
				fmt.Println(metric.Name, metric.Kind, metric.Duration)
			}
		}),
	)
	defer stop()

	ctx = pgfx.WithQueryName(ctx, "products.ids")

	const query = `
SELECT id
FROM products
ORDER BY id
`

	if _, err := pgfx.FetchValues[int64](ctx, db, query); err != nil {
		panic(err)
	}
}

func ExampleWithPoolConfig_types() {

	registerTypes := func(ctx context.Context, conn *pgx.Conn) error {
		for _, name := range []string{"public.product_status", "public.product_status[]"} {
			typ, err := conn.LoadType(ctx, name)
			if err != nil {
				return err
			}

			conn.TypeMap().RegisterType(typ)
		}

		return nil
	}

	err := fx.ValidateApp(
		fx.NopLogger,
		fx.Supply(
			pgfx.Config{Database: "catalog"},
		),
		pgfx.Module,
		pgfx.Options(
			pgfx.WithPoolConfig(func(cfg *pgxpool.Config) {
				cfg.AfterConnect = registerTypes
			}),
		),
		fx.Invoke(
			registerExampleQuery,
		),
	)
	fmt.Println(err)
	// Output: <nil>
}

func ExampleWithPoolConfig() {
	err := fx.ValidateApp(
		fx.NopLogger,
		fx.Supply(
			pgfx.Config{Database: "catalog"},
		),
		pgfx.Module,
		pgfx.Options(
			pgfx.WithPoolConfig(func(cfg *pgxpool.Config) {
				cfg.PrepareConn = func(ctx context.Context, conn *pgx.Conn) (bool, error) {
					const query = "SELECT set_config('statement_timeout', '5s', FALSE)"

					if _, err := conn.Exec(ctx, query); err != nil {
						return false, err
					}

					return true, nil
				}
			}),
		),
		fx.Invoke(
			registerExampleQuery,
		),
	)
	fmt.Println(err)
	// Output: <nil>
}

func ExampleSQLState() {
	err := fmt.Errorf("insert: %w", &pgconn.PgError{Code: pgerrcode.UniqueViolation, ConstraintName: "products_pkey"})
	code := pgfx.SQLState(err)
	fmt.Println(code, code == pgerrcode.UniqueViolation)
	fmt.Println(pgfx.AsPgError(err).ConstraintName)
	// Output:
	// 23505 true
	// products_pkey
}

func ExampleEscapeLike() {
	fmt.Println("%" + pgfx.EscapeLike("50%_off") + "%")
	// Output: %50\%\_off%
}

func ExampleIsConstraint() {
	err := &pgconn.PgError{Code: pgerrcode.UniqueViolation, ConstraintName: "products_pkey"}
	fmt.Println(pgfx.IsConstraint(err, pgerrcode.UniqueViolation, "products_pkey"))
	fmt.Println(pgfx.IsConstraint(err, pgerrcode.ForeignKeyViolation, "products_pkey"))
	// Output:
	// true
	// false
}

func ExampleQueueExecOne() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, stop := makeExampleDB(ctx)
	defer stop()

	update := func() (err error) {
		const query = "UPDATE products SET price = $1 WHERE id = $2"

		var batch pgx.Batch

		batch.BeginTx(pgx.TxOptions{})
		pgfx.QueueExecOne(&batch, query, 110, 42)
		pgfx.QueueExecOne(&batch, query, 210, 43)

		results := db.SendBatch(ctx, &batch)
		tx := results.Tx()
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()

			if rollbackErr := tx.Rollback(cleanup); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
				err = errors.Join(err, rollbackErr)
			}
		}()

		if err := results.Close(); err != nil {
			return err
		}

		if err := tx.Commit(ctx); err != nil {
			return err
		}

		return nil
	}

	if err := update(); err != nil {
		panic(err)
	}
}
