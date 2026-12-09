# pgfx

<p align="center">
  <img src="logo.svg" alt="pgfx - Go gopher with elephant ears beside the pgfx wordmark" width="480">
</p>

[![Go Reference](https://pkg.go.dev/badge/github.com/uchaloop/pgfx.svg)](https://pkg.go.dev/github.com/uchaloop/pgfx) [![CI](https://github.com/uchaloop/pgfx/actions/workflows/ci.yml/badge.svg)](https://github.com/uchaloop/pgfx/actions/workflows/ci.yml) [![License: MIT](https://img.shields.io/github/license/uchaloop/pgfx)](LICENSE)

**pgfx is a thin client over [pgx](https://github.com/jackc/pgx) with
[Uber Fx](https://github.com/uber-go/fx) integration and typed query helpers.**
It provides database connections through DI and adds transactions, pagination,
error classification, observability and optional availability policies.
The `shard` package provides application-side routing through fixed buckets.
SQL stays explicit: `DB` embeds `*pgxpool.Pool`, and `Tx` embeds `pgx.Tx`, so
native queries, batches, COPY and connection acquisition remain available.

[Quick start](#quick-start-with-fx) · [Queries](#queries) · [Transactions](#transactions) · [Pagination](#pagination) · [Availability](#availability) · [Sharding](#sharding) · [Reference](#reference)

## Installation

Requires Go 1.27.0 or later; see [go.mod](go.mod).

```sh
go get github.com/uchaloop/pgfx
```

## Quick start with Fx

Supply a `Config`, register `MakeModule()` and inject `*pgfx.DB` into a consumer.
This complete program reads connection settings from the environment, prints
`1` after startup, then serves the Fx lifecycle until interrupted. It needs
an existing PostgreSQL database, but no application tables.

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/uchaloop/pgfx"
	"github.com/uchaloop/secret/v2"
	"go.uber.org/fx"
)

func main() {
	cfg := pgfx.Config{
		Host:     os.Getenv("POSTGRES_HOST"),
		Database: os.Getenv("POSTGRES_DATABASE"),
		User:     os.Getenv("POSTGRES_USER"),
		Password: secret.New(os.Getenv("POSTGRES_PASSWORD")),
		TLS: pgfx.TLSConfig{
			Mode:     os.Getenv("POSTGRES_TLS_MODE"),
			RootCert: os.Getenv("POSTGRES_TLS_ROOT_CERT"),
		},
	}

	fx.New(
		fx.Supply(cfg),
		pgfx.MakeModule(),
		fx.Invoke(registerQuery),
	).Run()
}

func registerQuery(lc fx.Lifecycle, db *pgfx.DB) {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			value, err := db.FetchValue[int](ctx, "SELECT 1")
			if err != nil {
				return err
			}

			fmt.Println(value)

			return nil
		},
	})
}
```

Set `POSTGRES_HOST` and `POSTGRES_DATABASE`, and credentials if needed.
The example reads these variables explicitly; pgfx itself does not load ENV.
For remote servers, set TLS mode to `verify-full` with a trusted root certificate.
Use `disable` only for a trusted local test server. The default `prefer` mode
allows unencrypted fallback and does not verify the server's identity.

## Connections and configuration

Fx creates providers lazily: register a consumer to activate the connection.
Constructors may store `*DB`, but its pool is initialized only in `OnStart`.
Query in consumer start hooks or after startup; finish work in `OnStop`.
Fx closes the pool after its consumers stop. Do not close an injected pool yourself.

Startup validates configuration but does not wait for database availability.
Use `pgfx.MakeModule(pgfx.WithStartupPing())` to fail startup if Ping fails.
A consumer that queries in `OnStart`, as above, can also fail startup.
Pools with `MinConns` may connect in the background even without startup Ping.

`Config` holds connection, TLS, pool, timeout and breaker settings.
`Option` values supply runtime hooks, tracers and overrides. Both Fx modules
accept the same options as `MakeDB`; explicit options override injected defaults.
See [Config](config.go) and [Option](options.go) for individual defaults.

> **Configuration loaders:** [confmaker](https://github.com/uchaloop/confmaker)
> can load `Config`, and [confx](https://github.com/uchaloop/confx) can provide it
> through Fx. Both are optional. The confmaker v3 tags declare `POSTGRES_*` keys.
> A registration named `replica` reads `REPLICA_POSTGRES_*`. Use
> `confmaker.WithPrefix("")` to read the base keys under an explicit name.

### Named connections

For a replica or another database, supply a named `Config` and use the same
name in `MakeModuleFor`. This fragment assumes `replicaCfg` is configured and
reuses `registerQuery` from Quick start:

```go
fx.Options(
	fx.Supply(fx.Annotate(replicaCfg, fx.ResultTags(`name:"replica"`))),
	pgfx.MakeModuleFor("replica"),
	fx.Invoke(fx.Annotate(registerQuery, fx.ParamTags(``, `name:"replica"`))),
)
```

Each named connection has its own options and breaker.
It is also available in the unordered `group:"pgfx"` value group and carries
its name in `DB.Name()`. The native pool is not a separate Fx dependency;
access it through `DB.Pool`.

To monitor a named pool, register `PingModuleFor` separately with the same name.
For the example above, add `pgfx.PingModuleFor("replica")` to `fx.Options`.

Without Fx, call `MakeDB(ctx, cfg, opts...)` and `defer db.Close()` after checking
the error. `WithStartupPing()` then pings before returning and closes the pool
on failure. `MakeDB` never starts the Fx ping monitor.

`Timeouts.Connect` bounds connection establishment. `Statement` and `LockWait`
set PostgreSQL startup parameters. Behind a pooler that rejects these parameters,
leave them zero and configure server-side limits instead. An operation context
deadline does not guarantee immediate cancellation of work on the server.
See [TimeoutConfig](config.go) for details.

## Queries

Use the same typed fetch helpers on `DB` and `Tx`:

| Method | Result |
| --- | --- |
| `FetchRows[T]` | Struct rows as `[]T` |
| `FetchRow[T]` | Exactly one struct row |
| `FetchOptionalRow[T]` | At most one struct row: `(T, isFound, error)` |
| `FetchValues[T]` | A single column as `[]T` |
| `FetchValue[T]` | Exactly one scalar value |
| `FetchRowsInto[T]`, `FetchValuesInto[T]` | Append results to a supplied slice |

Struct fields map by `db` tags, falling back to field names. JSON/JSONB values
use pgx codecs. Strict single-row methods return `pgx.ErrNoRows` for no rows and
`pgx.ErrTooManyRows` for more than one; optional reads return `false, nil` only
for an empty successful query. Query and decoding failures remain errors.

The examples below use an `items` table with `id bigint`, `name text` and
`price bigint`. Bind user values as query parameters.

```go
type Item struct {
	ID    int64  `db:"id"`
	Name  string `db:"name"`
	Price int64  `db:"price"`
}

func findItem(ctx context.Context, db *pgfx.DB, id int64) (Item, bool, error) {
	const query = "SELECT id, name, price FROM items WHERE id = $1"
	return db.FetchOptionalRow[Item](ctx, query, id)
}
```

`FetchRows` and `FetchValues` return non-nil empty slices for empty results.
Their `Into` variants append to a caller-owned slice. To reuse its buffer, finish
consuming the previous results, pass `dst[:0]` and use the returned slice.
On error the result is nil and the backing array may contain partial writes.
See the [buffer examples](query_example_test.go).

### Literal LIKE searches

For a literal substring search with `ILIKE $1`, bind `"%" + pgfx.EscapeLike(text) + "%"`.
`EscapeLike` escapes `%`, `_` and backslash for PostgreSQL's default LIKE escape.
See the [LIKE example](helpers_example_test.go).

## Transactions

`Transaction` commits on a nil callback error and rolls back on an error or
panic. A panic then continues unwinding. Use the callback's `Tx` for every
operation in the transaction. Calling the outer `DB` uses the pool.

`TransactionValue` returns the callback value after a successful commit and
the zero value on error. Using the `Item` defined above:

```go
func createItem(ctx context.Context, db *pgfx.DB, item Item) (int64, error) {
	const query = "INSERT INTO items (id, name, price) VALUES ($1, $2, $3) RETURNING id"
	return db.TransactionValue(ctx, pgx.TxOptions{}, func(tx *pgfx.Tx) (int64, error) {
		return tx.FetchValue[int64](ctx, query, item.ID, item.Name, item.Price)
	})
}
```

`Tx.Transaction` and `Tx.TransactionValue` use savepoints within the outer
transaction. With `Tx.BeginNested`, the caller owns the savepoint and must commit
or roll it back. A failed COMMIT can leave the outcome unknown. Retry only when
the application can safely repeat the operation. See the [transaction examples](example_test.go).

## Pagination

For a fixed SQL order, pass `page.Bounds` to `FetchPage` on a `DB` or `Tx`.
This example uses the `Item` defined above. The final `bigint` column named
`total` supplies the count of all matching rows.

```go
func listItems(ctx context.Context, db *pgfx.DB, number, size int) (page.Result[Item], error) {
	bounds, err := page.MakeBounds(number, size)
	if err != nil {
		return page.Result[Item]{}, err
	}

	const query = `
		SELECT id, name, price, count(*) OVER () AS total
		FROM items
		ORDER BY id
		LIMIT @limit OFFSET @offset
	`
	return db.FetchPage[Item](ctx, query, nil, bounds)
}
```

`MakeBounds` requires positive page numbers and sizes and applies no size cap.
For configurable limits, create `page.MakeLimits(min, max, defaultSize)` and call
`limits.Bounds(number, size)`. A nonpositive page number selects page 1 and a
nonpositive size uses the default. Positive sizes are clamped to the configured
range. An offset that overflows or exceeds a ceiling set with
`limits.WithMaxOffset(maxOffset)` returns `page.ErrBounds`.

### Sorting

For caller-selected sorting, configure a `page.Pager` once with `page.MakePager`,
trusted SQL expressions for public sort fields and a unique tie-breaker column.
Call `pager.Resolve(number, size, sort)` per request and pass its selection to
`FetchPage` with exactly one `@order` marker plus `@limit` and `@offset`. Supply
filter values in `pgx.NamedArgs`. The pager uses the first recognized field,
ignoring case and surrounding spaces. Only `desc` selects descending order.
With no recognized field, it sorts by the tie-breaker ascending. For explicit
multi-column ordering, use `Sortable.OrderBy`. See the [pagination example](query_example_test.go)
and [sorting API](page/sort.go).

### Results and query cost

`Result.List` holds the rows and is non-nil even for an empty page. `Result.Total`
counts all matches. Deduplicate before computing the window count when needed.
Excess rows produce an error and discard the partial result. Both counting and
deep offsets can be expensive.

When a positive offset returns no rows, pgfx repeats the query with limit 1 and
offset 0 to obtain the total. To read both statements from one PostgreSQL
snapshot, use `Tx.FetchPage` in a repeatable-read transaction. Under read
committed, the second statement can see concurrent commits.

## Errors

pgfx preserves PostgreSQL errors. Use `errors.Is` for sentinel errors and these
helpers for server errors:

| Helper | Purpose |
| --- | --- |
| `AsPgError`, `SQLState` | Inspect the first `*pgconn.PgError` in an error tree |
| `IsSQLState` | Match a nonempty SQLSTATE |
| `IsConstraint` | Match SQLSTATE and constraint name on that same error |
| `IsUniqueViolation`, `IsForeignKeyViolation`, other predicates | Common constraint and SQL failures |
| `IsSerializationFailure`, `IsDeadlockDetected` | Identify transaction failures; no automatic retry |

For a query against a known table, a fragment in an error-returning function:

```go
if pgfx.IsConstraint(err, "23505", "items_pkey") {
	return errors.New("item already exists")
}
return err
```

Constraint names are not globally unique; use the query's schema/table context.
Classification follows the first PostgreSQL error, not every member of
`errors.Join`, and never establishes that retrying is safe. Do not log raw
connection errors or SQL containing secrets. See [all predicates](errors.go).

## Hooks and observability

Pass runtime options directly to `MakeModule` or `MakeModuleFor`.
For example, register custom PostgreSQL types on every new physical connection:

```go
func registerTypes(ctx context.Context, conn *pgx.Conn) error {
	typ, err := conn.LoadType(ctx, "public.item_status")
	if err != nil {
		return err
	}

	conn.TypeMap().RegisterType(typ)

	return nil
}

// Use as an option in fx.New alongside the Config provider and DB consumer:
// pgfx.MakeModule(pgfx.WithAfterConnect(registerTypes))
```

Create the database type before startup. Register arrays too when needed.
Hooks must support concurrent calls on different connections, honor supplied
contexts and finish promptly. Do not retain a borrowed connection or re-enter
its pool. Repeating a hook option replaces that hook; nil clears it.

| Options | Purpose |
| --- | --- |
| `WithBeforeConnect`, `WithAfterConnect` | Credentials and connection initialization |
| `WithPrepareConn`, `WithAfterRelease` | Check a borrowed connection or decide whether to retain it |
| `WithBeforeClose`, `WithShouldPing` | Cleanup and the pool's acquisition-time Ping policy |
| `WithTLS` | Supply an in-memory TLS configuration instead of file settings |
| `WithDefaultQueryExecMode`, `WithStatementCacheCapacity` | Configure native pgx execution |
| `WithRuntimeParam` | Set a PostgreSQL startup parameter |

`WithTLS` removes configured TLS/plaintext fallbacks; nil disables TLS.
`WithShouldPing` does not suppress explicit startup or health checks.
See [hook outcomes and ownership](options.go) before implementing pool policies.

### Tracing and metrics

Fx enables otelpgx tracing when a `trace.TracerProvider` is injected.
`WithTrace` configures otelpgx explicitly, and `WithTracer` adds a custom tracer;
tracers and metrics compose. Supply `pgfx.QueryMetricFunc` through Fx, or use
`WithQueryMetrics` directly. This fragment assumes a concurrency-safe,
non-blocking `recordMetric` callback:

```go
fx.Options(
	fx.Supply(pgfx.QueryMetricFunc(recordMetric)),
	pgfx.MakeModule(),
)
```

Tag calls with `pgfx.WithQueryName(ctx, "items.list")`. Metrics cover query,
batch and COPY trace lifecycles; `Connection` identifies the named pool.
Use bounded names as labels. SQL is omitted unless `WithSQLInQueryMetrics(true)`
is enabled and may contain sensitive literals. Metrics are not proof of commit
or a complete audit of failed acquisitions; see [QueryMetricFunc](metrics.go).

## Availability

These mechanisms solve different problems and are optional:

| Mechanism | Effect |
| --- | --- |
| `ReadWithFallback` | Try another connection for an availability failure |
| `Config.Breaker` | Refuse attempts on a repeatedly failing connection |
| `PingModuleFor` | Observe pool availability |

### Read fallback

This function assumes `dbs` is an ordered list, such as master then replica:

```go
func findWithFallback(ctx context.Context, dbs []*pgfx.DB, id int64) (Item, error) {
	return pgfx.ReadWithFallback(ctx, dbs, func(ctx context.Context, db *pgfx.DB) (Item, error) {
		const query = `
			SELECT
				id,
				name,
				price
			FROM items
			WHERE id = $1
		`

		return db.FetchRow[Item](ctx, query, id)
	})
}
```

Callbacks must be repeatable reads without writes or external side effects.
Consume results before returning; do not return live `Rows` or `Tx`.
Fallback follows `IsUnavailable`, not every error: statement/decoding errors,
missing rows and ordinary operation deadlines do not trigger it. A connection
establishment timeout may allow fallback while the caller's context is live.
All attempts share the caller's context. Wrap the entire `FetchPage` call
in the callback so each attempt performs all its reads on the selected
database. Each retry starts a fresh read and replicas may lag. If an attempt
needs a consistent snapshot, begin its repeatable-read transaction inside the
callback. See [ReadWithFallback](fallback.go).

### Connection breaker

Set `Config.Breaker`, for example `BreakerConfig{Failures: 5, OpenFor: 5*time.Second}`.
The breaker belongs to one connection in one process. Helpers in `shard` use it
automatically; for direct access, request a permit explicitly:

```go
func pingWithBreaker(ctx context.Context, db *pgfx.DB) error {
	ctx, attempt, err := db.Breaker().Attempt(ctx)
	if err != nil {
		return err
	}
	defer attempt.Release()

	err = db.Ping(ctx)
	attempt.Done(err)
	if err != nil {
		return err
	}

	return nil
}
```

Repeated failures open the breaker; after `OpenFor`, one probe can test recovery.
Only the first `Done` or `Release` counts. `Release` is neutral, including during
panic. `Done(nil)` must mean a completed database operation, not validation alone.
The returned context suppresses duplicate tracer accounting for that breaker.
Direct pool calls are still allowed while open: they do not enforce the permit.
Outside an attempt, tracing accounts for individual commands, not whole transactions.
A disabled breaker grants attempts without recording them. See [Breaker](breaker.go)
for error classification, nested attempts and probe lifetime.

### Pool availability

`pgxpool` discards unusable connections and opens replacements as needed.
After PostgreSQL recovers, a later acquisition can succeed through the same pool.

For an Fx pool named `primary`, choose the checks your service needs.

| Checks | Fx configuration |
| --- | --- |
| Connect on demand | `pgfx.MakeModuleFor("primary")` |
| Verify connectivity once at startup | Add `pgfx.WithStartupPing()` to `MakeModuleFor` |
| Monitor availability periodically | Register `pgfx.PingModuleFor("primary")` alongside the pool module |

The startup check and periodic monitor can be combined. The monitor runs even
without subscribers. By default it waits 10 seconds between a completed check
and the next one, with a 2-second timeout. Set `WithPingInterval` and
`WithPingTimeout` on the monitor to change these durations. Pool acquisition
may also ping idle connections according to `ShouldPing`.

Subscribe to the named `*pgfx.Ping` through `WatchAvailability`. Its callback
receives `unavailableSince` and `checkedAt` for the latest completed check.
Consecutive failures retain the start of the outage; the first successful
check reports a zero `unavailableSince`. Pool saturation can also cause a
check to time out. Slow subscribers receive the latest observation when they
resume and can skip intermediate checks.

## Sharding

`pgfx/shard` maps keys to fixed buckets and assigns bucket ranges to named
connections. Use `ModuloBuckets[int64](1024)` for numeric keys, `StringBuckets`
for stable string hashing, or `MakeBuckets` for a deterministic custom formula.
Keep the formula and bucket count unchanged after data is written.

Supply a `shard.LayoutConfig` with connection names and complete, non-overlapping
ranges. Named `MakeModuleFor` connections are already in `group:"pgfx"`.
Register a router
consumer and enable `Config.Breaker` on each referenced connection. The
[sharding example](examples/sharding/README.md) shows the Fx wiring.
With confmaker v3, an unnamed registration reads the following environment
variables. Each node or range is one string in a JSON array. Here bucket 2
is migrating from shard a to shard b:

```sh
export SHARDS_VERSION=7
export SHARDS_BUCKETS=4
export SHARDS_NODES='["a:a-master|a-replica","b:b-master"]'
export SHARDS_RANGES='["a:0-1","a>b:2","b:3"]'
```

| Router operation | Use |
| --- | --- |
| `Write(ctx, key, fn)` | Run a callback on every write destination inside its attempt |
| `Read(ctx, key, fn)` | Read the source master, then its replicas on availability failure |
| `Partition(items, key)` | Group original input by write destination; retain `Indexes` and layout `Version` |
| `Each(ctx, limit, fn)` | Visit shards with bounded concurrency; callback chooses `Shard.Read` or `Target.Attempt` |
| `Route`, `Shards`, `Version` | Inspect one local snapshot or obtain targets for manual operations |
| `Update` | Validate a transition and atomically replace the local layout with a newer version |

`Write` can partially succeed: inspect per-shard results even when it returns
an error. During migration, writes go to both shards and reads use the source.
The application owns data copying, safe retries and coordination of cutover.
Replica reads can be stale; use the owning database for operations that lock
or delete queue entries.

See the [complete Fx and transaction examples](examples/sharding/README.md),
the [routing example](shard/example_test.go) and [package contracts](shard/doc.go).

## Testing

Use `pgfxtest.MakeDB(ctx)` to open and ping a test-owned pool against an existing
PostgreSQL database. Register `t.Cleanup(db.Close)` after checking the error.
Set `PGFX_TEST_HOST` and `PGFX_TEST_DATABASE`. For credentials, TLS, pool sizing
or configuration overrides, see the [pgfxtest package](pgfxtest/db.go).
Tests own their schema, fixtures and cleanup.

## Reference

- [API reference](https://pkg.go.dev/github.com/uchaloop/pgfx), [page](https://pkg.go.dev/github.com/uchaloop/pgfx/page) and [pgfxtest](https://pkg.go.dev/github.com/uchaloop/pgfx/pgfxtest) for published versions.
- Current source: [package overview](doc.go), [shard API](shard/doc.go), [query examples](query_example_test.go), [transaction examples](example_test.go).
- [Contributing and local checks](CONTRIBUTING.md) · [Changelog](CHANGELOG.md) · [MIT license](LICENSE).
