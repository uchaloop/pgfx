# pgfx

<p align="center">
  <img src="logo.svg" alt="pgfx - Go gopher with elephant ears beside the pgfx wordmark" width="240">
</p>

[![Go Reference](https://pkg.go.dev/badge/github.com/uchaloop/pgfx.svg)](https://pkg.go.dev/github.com/uchaloop/pgfx) [![CI](https://github.com/uchaloop/pgfx/actions/workflows/ci.yml/badge.svg)](https://github.com/uchaloop/pgfx/actions/workflows/ci.yml) [![License: MIT](https://img.shields.io/github/license/uchaloop/pgfx)](LICENSE)

**pgfx integrates [pgx](https://github.com/jackc/pgx) with [Uber Fx](https://github.com/uber-go/fx).**

Fx manages PostgreSQL pools. Repos use native `*pgxpool.Pool` and
`pgx.Tx` values with typed query helpers, pagination and optional read
fallback. The `shard` package routes keys to named pools.

[Installation](#installation) · [Quick start](#quick-start) · [Configuration](#configuration) · [Queries](#queries) · [Transactions](#transactions) · [Pagination](#pagination) · [Errors and diagnostics](#errors-and-diagnostics) · [Observability](#observability) · [Availability](#availability) · [Sharding](#sharding) · [Testing](#testing) · [Reference](#reference)

The core module requires Go 1.26.0 or later. The quick start and integration tests require Go 1.27.0 or later.

## Installation

```sh
go get github.com/uchaloop/pgfx
```

## Quick start

This example uses the native pool API on this branch and the static `confx.Module` option from confx v0.10.0.
For a published release, use the README at the corresponding tag.

Install [confx](https://github.com/uchaloop/confx) for application configuration.

```sh
go get github.com/uchaloop/confx
```

Use an existing local database. No application tables are required.
Set credentials through your environment or PostgreSQL password file.

```sh
export POSTGRES_HOST=localhost:5432
export POSTGRES_DATABASE=app
export POSTGRES_USER=postgres
export POSTGRES_TLS_MODE=disable
```

Use `disable` only on a trusted local server. For remote connections use
`verify-full` with a trusted root certificate. The default `prefer` mode
allows plaintext fallback and does not verify server identity.

Save as `main.go` in your Go module.

```go
package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/confx"
	"github.com/uchaloop/pgfx"
	"go.uber.org/fx"
)

func main() {
	fx.New(
		confx.Module,
		confx.Provide[pgfx.Config](),

		pgfx.Module,

		fx.Invoke(
			register,
		),
	).Run()
}

func register(lc fx.Lifecycle, db *pgxpool.Pool) {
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
```

Run `go run main.go`. The startup hook prints `1` after the query succeeds.
Press Ctrl+C to stop the application and close the pool.

## Configuration

### Environment variables

| Variable | Purpose |
| --- | --- |
| `POSTGRES_HOST` | Host or host and port |
| `POSTGRES_DATABASE` | Database name |
| `POSTGRES_USER` | PostgreSQL role |
| `POSTGRES_PASSWORD` | Password. Keep it out of logs and source control. |
| `POSTGRES_TLS_MODE` | TLS mode |
| `POSTGRES_TLS_ROOT_CERT` | Trusted root certificate file |
| `POSTGRES_TIMEOUTS_CONNECT` | Connection timeout per address, for example `1500ms` |
| `POSTGRES_STARTUP_PING` | Fail startup if the initial ping fails |

Unset connection fields inherit pgx defaults, including `PGHOST`, `PGPORT`,
`PGDATABASE` and service settings. Set each target explicitly when using
multiple databases. See [Config](config.go) for pool, cache and timeout settings.

A nonzero `POSTGRES_TIMEOUTS_CONNECT` overrides the service file and
`PGCONNECT_TIMEOUT` with Go duration precision. Zero preserves pgx defaults,
including the service file's precedence over the environment.
`WithPoolConfig` runs last for connection timeouts. Custom dialers must honor
the supplied context and may impose a shorter deadline.

If your service already has a `pgfx.Config` value, replace the two confx
options in the quick start with `fx.Supply(cfg)`. The pgfx module does not parse `POSTGRES_*` variables.

### Named pools

`Module` supplies the untagged pool. The named pool below reads
`REPLICA_POSTGRES_*`. Configure replication and read order separately.

Register both configurations and pools in `main.go` so every domain module
can use them. Replace `example.com/shop` with your application's module path.

```go
package main

import (
	"example.com/shop/internal/product"

	"github.com/uchaloop/confx"
	"github.com/uchaloop/pgfx"
	"go.uber.org/fx"
)

func main() {
	fx.New(
		confx.Module,
		confx.Provide[pgfx.Config](),
		confx.ProvideNamed[pgfx.Config]("replica"),

		pgfx.Module,
		pgfx.Options(
			pgfx.WithRuntimeParam("application_name", "shop"),
		),

		pgfx.ModuleFor("replica"),
		pgfx.OptionsFor(
			"replica",

			pgfx.WithRuntimeParam("application_name", "shop-read"),
		),

		product.Module,
	).Run()
}
```

In `internal/product/fx.go`, use `fx.Private` to keep the repo
inside the product module. Register services that depend on `*repo`
in the same module. Fx constructs the repo when a consumer needs it.

```go
package product

import "go.uber.org/fx"

var Module = fx.Module(
	"product",

	fx.Provide(
		fx.Private,

		fx.Annotate(
			makeRepo,
			fx.ParamTags("", `name:"replica"`),
		),
	),
)
```

In `internal/product/repo.go`, the constructor receives the default
pool first and the named replica second. The imports include those used
by the repo examples below. Keep only the ones you use.

```go
package product

import (
	"context"
	"errors"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/page"
	"github.com/uchaloop/pgfx/shard"
)

type repo struct {
	primary *pgxpool.Pool
	replica *pgxpool.Pool
}

func makeRepo(primary, replica *pgxpool.Pool) *repo {
	return &repo{primary: primary, replica: replica}
}
```

### Runtime options

Register one ordered set of [options](options.go) per pool with `pgfx.Options`
or `pgfx.OptionsFor` as in [Named pools](#named-pools). Named pools do not
inherit default options.

For options that depend on other services, provide `[]pgfx.Option` through
`fx.Provide` instead. Match the pool name with ``fx.ResultTags(`name:"replica"`)``.
Fx rejects duplicate providers. Private options in a sibling module are
invisible to the pool.

| Option | Purpose |
| --- | --- |
| `WithName` | Label a pool without changing its Fx tag |
| `WithTLS` | Override TLS settings and remove pgx connection fallbacks. Nil disables TLS. |
| `WithPoolConfig` | Set native hooks such as `AfterConnect` |
| `WithRuntimeParam` | Set a PostgreSQL startup parameter |
| `WithTrace` | Enable or configure otelpgx |
| `WithTracer` | Add a custom pgx tracer |
| `WithQueryMetrics` | Observe queries, batches and COPY |
| `WithSQLInQueryMetrics` | Include raw SQL in metrics |

Hooks may run concurrently. Honor the supplied context, release borrowed
resources promptly and never re-enter the pool from a connection hook.
See the [type registration and pool hook examples](example_test.go).

### Lifecycle

1. Register pool modules, then monitors, then consumers as sibling modules.
2. Store pools in constructors. Start database work in `OnStart` or later.
3. Stop workers and release acquired connections before Fx closes the pool.

Enable startup ping to require connectivity. Fx owns the pool and closes it
on normal shutdown. Never close it yourself or reuse the app after `Stop`.
See [pool ownership and startup failure](doc.go).

## Queries

Pass a pool or transaction after the context. Bind values as parameters.
The examples use a `products` table with `id bigint PRIMARY KEY`,
`category_id bigint`, `name text` and `price bigint`, all non-null.

| Helper | Result |
| --- | --- |
| `Exec` / `ExecOne` | Error only / require exactly one affected row |
| `FetchRow` / `FetchRows` | One struct / slice of structs |
| `FetchValue` / `FetchValues` | One scalar / slice of scalars |
| `FetchOptionalRow` / `FetchOptionalValue` | Pointer or `nil, nil` for no row |
| `FetchPage` | Rows, total count and error |
| `FetchCursor` | Rows, next cursor, whether another page exists and error |

```go
type Product struct {
	ID         int64  `db:"id"`
	CategoryID int64  `db:"category_id"`
	Name       string `db:"name"`
	Price      int64  `db:"price"`
}

func (r *repo) Fetch(ctx context.Context, id int64) (Product, error) {
	const query = `
SELECT id, category_id, name, price
FROM products
WHERE id = $1
`

	return pgfx.FetchRow[Product](ctx, r.primary, query, id)
}
```

Strict single-row reads return `pgx.ErrNoRows` for no match. Both strict and
optional reads reject multiple rows with `pgx.ErrTooManyRows`. Discard results
on error. Like pgx, a strict read can return a decoded value together with
an error reported at the end of iteration. For a literal
substring search, bind `"%" + pgfx.EscapeLike(text) + "%"` to `ILIKE $1`.

### Batches

Queue one statement per call. Go infers the types from the destinations.
A nil destination panics before registration. Keep destinations valid until
`Close` finishes, discard partial results on error and use a fresh batch
for any safe retry.

- For independent reads, use `pool.SendBatch(ctx, &batch).Close()`.
  [ExampleQueueValues](example_test.go) reads IDs and an optional price.
- If a callback error must undo writes, start an explicit transaction.
  A client-side scan or row-count error can arrive after PostgreSQL has
  applied all statements, including later writes.
- For an existing transaction, use `tx.SendBatch(ctx, &batch).Close()`
  and propagate the error to the transaction owner.

To send `BEGIN` with the queries, use `batch.BeginTx` before queuing statements.
Arrange rollback even if `Close` fails and check the commit error. See
[ExampleQueueExecOne](example_test.go) for the full sequence.

### Transactions

Use `pgx.BeginFunc` for an error-only callback or `pgfx.BeginValue` for
a result after commit. Use `pgx.BeginTxFunc` or `pgfx.BeginTxValue` for explicit
options. Run every statement on the supplied transaction.
[ExampleBeginValue](example_test.go) uses the first result to decide whether
to execute a second update. A single atomic update can run directly on the pool.

```go
func (r *repo) SetPrice(ctx context.Context, id, price int64) (Product, error) {
	const query = `
UPDATE products
SET price = $1
WHERE id = $2
RETURNING id, category_id, name, price
`

	return pgfx.FetchRow[Product](ctx, r.primary, query, price, id)
}
```

`ExecOne` checks row count after execution. Propagate its error inside a
transaction to roll back a multi-row change. See [savepoints](example_test.go).

## Pagination

Configure trusted sort expressions once. Use a non-null tie-breaker that
uniquely identifies each result row. This makes the order deterministic
within one snapshot. Inserts, updates or deletes between offset requests
can still cause skipped or repeated rows.

Supply a single statement without a trailing semicolon, `LIMIT` or `OFFSET`. With
dynamic sorting omit `ORDER BY` too. Use named filters only. A positional
placeholder can silently reuse a filter or pagination value.

Pagination binds filters and bounds once per operation. Query tracers see
one `pgx.QueryRewriter` argument containing all bound values. If you record
parameters, redact the entire argument or inspect its contents before logging.
Position-based redaction of separate arguments no longer applies.

```go
var sortProducts = page.Sortable[string]{
	"id":    "p.id",
	"price": "p.price",
}.WithTie("p.id")

func (r *repo) List(
	ctx context.Context,
	categoryID int64,
	sortBy string,
	isDesc bool,
	limit int64,
	offset int64,
) ([]Product, int64, error) {
	const query = `
SELECT p.id, p.category_id, p.name, p.price, COUNT(*) OVER () AS total
FROM products AS p
WHERE p.category_id = @categoryID
`

	return pgfx.FetchPage[Product](
		ctx,
		r.primary,
		query,
		pgx.NamedArgs{"categoryID": categoryID},
		sortProducts.Spec(limit, offset, sortBy, isDesc),
	)
}
```

Pass `"price", true, 20, 0` for the first 20 products
by descending price. For fixed SQL ordering, `page.MakeBounds(number, size)`
converts a one-based page number. Enforce size limits in your application.

For multiple keys, build `page.MakeMappedOrder(fields, "p.id", mapTerm)` once
and pass `order.SpecMany(limit, offset, terms)` to `FetchPage`.
See [sorting examples](page/example_test.go).

Return a `bigint` named `total` as the last column. An empty page at a positive
offset requires a second query. Use a repeatable-read transaction if both
queries must see the same snapshot.

For keyset pagination, supply a seek predicate and a stable order with a
unique tie-breaker. [FetchCursor](helpers.go) reads one extra row without counting
matches. Use the next cursor only when `isNext` is true.
[ExampleFetchCursor](example_test.go) walks the products by ID.

## Errors and diagnostics

Use `errors.Is` for sentinel errors and [pgerrcode](https://github.com/jackc/pgerrcode)
for SQLSTATE constants. Check the constraint in the context of the affected
table. Constraint names can repeat across schemas and tables.

```go
var ErrProductExists = errors.New("product already exists")

func productError(err error) error {
	if pgfx.IsConstraint(err, pgerrcode.UniqueViolation, "products_pkey") {
		return ErrProductExists
	}

	return err
}
```

## Observability

Fx activates otelpgx when a `trace.TracerProvider` is available. Supply a
concurrency-safe, fast `pgfx.QueryMetricFunc` to collect [driver metrics](metrics.go).
Use bounded labels such as `pgfx.WithQueryName(ctx, "products.list")`.

SQL literals can expose sensitive data. Metrics omit SQL by default.
`WithSQLInQueryMetrics` only affects metrics. To omit SQL text from otelpgx
span attributes, use `pgfx.WithTrace(otelpgx.WithDisableSQLStatementInAttributes())`.
This option enables tracing.

pgx can include argument values in encoding errors. Redact sensitive data
before logging these errors, even when SQL collection is disabled.

## Availability

### Read fallback

List pools in the desired order for each read. A replica may lag behind
the primary. The following method retries on [availability errors](errors.go).

```go
func (r *repo) Read(ctx context.Context, id int64) (Product, error) {
	const query = `
SELECT id, category_id, name, price
FROM products
WHERE id = $1
`

	return pgfx.FetchRowWithFallback[Product](ctx, []*pgxpool.Pool{r.replica, r.primary}, query, id)
}
```

Use [ReadWithFallback](fallback.go) for repeatable reads without side effects.
All attempts share one deadline. Missing rows and ordinary statement errors
stop the search. Use `FetchPageWithFallback` to retry rows and count together.
`FetchCursorWithFallback` takes the same arguments as `FetchCursor` with a
pool slice in place of the querier. It prepares the query once and retries
the whole page. Switching to a lagging replica between pages can end a feed
early. Use the primary for the entire traversal when freshness matters.

### Circuit breaker

Set `Config.Breaker.Failures` and a positive `OpenFor` to enable the
[per-pool breaker](breaker.go). Direct pool calls bypass its admission check.
Fallback and routed reads and writes request permits automatically.
A statement timeout can count toward opening the breaker without triggering fallback.

For local failures in custom codecs and read callbacks, return an application
error that does not wrap a connection error. For example, if a codec wraps
`io.ErrUnexpectedEOF` while reading local input, [IsUnavailable](errors.go)
can classify it as a connection failure. The read may retry on other pools
and each attempt can count against a healthy pool's breaker.

### Pool monitor

Each pool provides a lazy `*pgfx.Ping` under its Fx name. To request shutdown
after two minutes of unavailability, add `confx.ShutdownModule` once and
`confx.ShutdownOnUnavailable[*pgfx.Ping]("replica", 2*time.Minute)` after
`pgfx.ModuleFor("replica")` and before consumers in [Named pools](#named-pools).
Import `time` in `main.go`.

Only the selected pool is monitored. Set `REPLICA_POSTGRES_PING_INTERVAL`
(default `10s`) and `REPLICA_POSTGRES_PING_TIMEOUT` (default `2s`) for this example.
Pool exhaustion can trigger shutdown even when PostgreSQL is reachable.
For custom monitoring see [Ping.WatchAvailability](ping.go).

## Sharding

Map keys to a fixed number of buckets with `shard.MakeModuloBuckets`,
`shard.MakeStringBuckets` or `shard.MakeBuckets`. Keep the formula and
bucket count stable. Register named pools and pass the
unordered `group:"pgfx"` to `shard.MakeRouter`. It resolves pools by name.
A layout supports up to 1,048,576 buckets and 65,535 shards.
See [routing and migration guarantees](shard/doc.go).

[LayoutConfig](shard/layout.go) accepts JSON arrays in the environment.
Here bucket 2 moves from a to b.

```sh
export SHARDS_VERSION=7
export SHARDS_BUCKETS=4
export SHARDS_NODES='["a:a-primary|a-replica","b:b-primary"]'
export SHARDS_RANGES='["a:0-1","a>b:2","b:3"]'
```

| Operation | Purpose |
| --- | --- |
| `shard.Read` | Try the source primary for a key, then its replicas |
| `shard.ReadFrom` | Try the primary and replicas of a specific shard |
| `Router.Write` | Run a callback on every write destination for a key |
| `shard.Exec` | Execute one statement per destination and return each outcome |
| `shard.PartitionBy` | Group inputs by destination and preserve original indexes |
| `Each` | Visit shards with bounded concurrency |
| `Route` / `Shards` / `Version` | Inspect a routing snapshot |
| `Update` | Apply a newer valid layout |

The routing key selects a shard. Pass it again as a SQL argument when needed.
`shard.FetchPage` and `shard.FetchCursor` paginate one source shard. Keep the
routing key stable between pages and include tenant filters in the query.

```go
func fetchProduct(ctx context.Context, r *shard.Router[int64], id int64) (Product, error) {
	const query = "SELECT id, category_id, name, price FROM products WHERE id = $1"

	return shard.FetchRow[Product](ctx, r, id, query, id)
}

func groupProducts(r *shard.Router[int64], products []Product) (shard.Partition[Product], error) {
	return shard.PartitionBy(r, products, func(p Product) int64 { return p.ID })
}
```

During migration a product can appear in two groups. Source and target commit
independently. Inspect every result from `shard.Exec` even on error and make
writes safe to retry. See [safe bucket moves](shard/doc.go) and
[routing examples](shard/example_test.go).

## Testing

Set `PGFX_TEST_HOST` and `PGFX_TEST_DATABASE` for a disposable database.
Test TLS defaults to disabled. The helper verifies and closes the pool.
Your test owns schema isolation and fixtures. Save as `pool_test.go`.

```go
package main

import (
	"testing"

	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/pgfx/pgfxtest"
)

func TestPool(t *testing.T) {
	db := pgfxtest.Pool(t)
	if err := pgfx.Exec(t.Context(), db, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
}
```

## Reference

- [Go API](https://pkg.go.dev/github.com/uchaloop/pgfx) · [page](https://pkg.go.dev/github.com/uchaloop/pgfx/page) · [shard](https://pkg.go.dev/github.com/uchaloop/pgfx/shard) · [pgfxtest](https://pkg.go.dev/github.com/uchaloop/pgfx/pgfxtest)
- [Go examples](example_test.go) · [Testing helpers](pgfxtest/pool.go)
- [Contributing](CONTRIBUTING.md) · [Changelog](CHANGELOG.md) · [MIT license](LICENSE)
