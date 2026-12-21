# Changelog

All notable changes to this module are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this module adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.17.0] - 2026-12-21

### Changed

- Lower the minimum Go version for the library from 1.27.0 to 1.26.0.
  The integration test module requires Go 1.27.0.
- **Breaking**. Use `shard.Read(ctx, router, key, read)`,
  `shard.ReadFrom(ctx, target, read)` and `shard.PartitionBy(router, items, key)`
  in place of generic methods.
- **Breaking**. Pool modules now provide a lazy `*Ping`. Remove separate ping
  modules and configure checks through `Config.Ping`. Each observation reports
  the original error or nil. The caller owns observation and shutdown timing.
- Replace the standalone sharding demo with executable examples in `shard`.
  Run `go test -v -run '^Example' ./shard` without a PostgreSQL server.
- **Breaking**. Rename `shard.ModuloBuckets` and `shard.StringBuckets` to
  `shard.MakeModuloBuckets` and `shard.MakeStringBuckets`.
- **Breaking**. Rename `page.Key.Desc` to `page.Key.IsDesc`. Replace `page.Pager`
  and `page.Limits` with application-level parsing, defaults and size limits.
- **Breaking**. Replace `MakeModule` and `MakeModuleFor` with `Module` and
  `ModuleFor(name)`. Supply options separately via `Options`, `OptionsFor` or
  a matching `[]pgfx.Option` provider. Inject native `*pgxpool.Pool` through Fx.
  Register database modules before consumers so consumers stop first.
  Tests use `pgfxtest.Pool`
  or `pgfxtest.PoolWithConfig` in place of `MakeDB`.
- **Breaking**. Replace methods on `*pgfx.DB` and `*pgfx.Tx` with package
  functions accepting a pool or `pgx.Tx`. Use `BeginValue` for transactions
  and savepoints, `BeginTxValue` for explicit options and `pgx.AppendRows`
  for buffer reuse.
- **Breaking**. Optional reads return `(*T, error)`. Fallback reads take
  an ordered slice of pools and respect each pool's breaker.
- **Breaking**. Replace `WithStartupPing()` with `Config.IsStartupPingEnabled`.
  Configure `StatementCacheCapacity`, `DescriptionCacheCapacity` and
  `DefaultQueryExecMode` on `Config`.
  Set connection hooks through `WithPoolConfig`.
- **Breaking**. Compare `SQLState(err)` with `pgerrcode` constants in place
  of `IsSQLState` and individual SQLSTATE predicates. Removed `ErrNoConnState`.
- **Breaking**. Pass `page.Bounds` and named arguments to `FetchPage` and
  `FetchPageWithFallback`. Both return `([]T, int64, error)`. `MakeBounds`
  takes `int64` values. Remove
  `LIMIT @limit OFFSET @offset` and dynamic `ORDER BY @order` from queries.
  pgfx appends these clauses after rewriting filters with `pgx.StrictNamedArgs`.
  Use named filters only. Positional placeholders are no longer rejected.
- **Breaking**. Renamed `Master` to `Primary` on `shard.NodeSpec` and
  `shard.Shard`. The `SHARDS_NODES` format is unchanged. `ValidateTransition`
  rejects primary pool name changes for retained shards.
- **Breaking**. Limit shard layouts to 1,048,576 buckets and 65,535 shards.
  On cancellation, `Router.Each` skips pending work and waits for active callbacks.
- Reduced allocations for shard routing, reads and writes.
- Update pgx to v5.13.0 and OpenTelemetry SDK and trace to v1.48.0.

### Added

- `shard.Exec` for single-statement writes with per-destination results.
- Routed row, scalar, optional, page and cursor queries in `shard` using the
  same source selection and replica fallback as `shard.Read`.
- `Querier`, `Execer`, error-only `Exec` and single-row `ExecOne`.
- Optional scalar reads, `ReadWithFallback2` and eight typed fallback helpers,
  including `FetchCursorWithFallback` for keyset pagination.
- Typed batch reads and `QueueExecOne` for native pgx batches, including
  batches started with `pgx.Batch.BeginTx`.
- `FetchCursor` for keyset pagination with one lookahead row and no count query.
- `page.Sortable.WithTie` returns a `page.Order` with `Spec` and `SpecMany`.
  Use `page.MakeMappedOrder` to build a `page.MappedOrder` for custom sort keys.

### Fixed

- Bucket range normalization at the maximum integer.
- Preserve pgx connection timeout defaults when `Config.Timeouts.Connect` is
  zero and honor explicit overrides with sub-second precision.
- Distinguish wrapped network timeouts from closed connections when deciding
  whether to retry a read or count a breaker failure.

## [0.16.0] - 2026-12-09

### Changed

- **Breaking:** Moved the test helper package from `github.com/uchaloop/pgfx/test` to `github.com/uchaloop/pgfx/pgfxtest`.

- Nonzero pool settings now reach pgxpool, including signed lifetimes and individual connection minima. Zero retains the native default. Configurations with a negative maximum size, an invalid health-check interval or two negative minima are rejected before pool startup.

- Updated `shard.LayoutConfig` for confmaker v3. The four `SHARDS_*` keys are
  preserved. Set `SHARDS_NODES` and `SHARDS_RANGES` to JSON arrays of strings.
  Removed `LayoutConfig.EnvPrefix`.

- Updated `Config` tags for confmaker v3. Unnamed registrations read `POSTGRES_*`.
  Named registrations prepend the instance prefix. To keep `POSTGRES_*` for
  a registration named `postgres`, use `WithPrefix("")`. Removed `Config.EnvPrefix`.

- **Breaking:** Replaced automatic health shutdown and the health ENV block with
  `PingModuleFor` and an observable `*Ping`. Every failed pool ping counts
  towards the failure streak; a successful ping clears it. The application owns shutdown policy.

## [0.15.1] - 2026-11-20

### Changed

- Grouped database construction, transaction helpers, and pagination types with
  their related implementations. The public API and query behavior are unchanged.
- Consolidated related tests and examples and updated the README link to the
  transaction example.

## [0.15.0] - 2026-11-20

This release changes the public method signatures of `DB.FetchPage` and `Tx.FetchPage`.

### Added

- Configure page sizes with `page.MakeLimits` and optionally cap the offset
  with `Limits.WithMaxOffset`. Requests beyond the configured ceiling return
  `page.ErrBounds` before the query runs.
- Configure a reusable `page.Pager` with trusted sort expressions and a unique
  tie column. Pass the result of `Pager.Resolve` to `FetchPage` and use
  `ORDER BY @order LIMIT @limit OFFSET @offset` in the query. Filter values
  remain bound parameters.

### Changed

- `DB.FetchPage` and `Tx.FetchPage` now accept `page.Spec`. Direct calls
  with `page.Bounds` still compile. Update interfaces and function types that
  specify the old method signature.
- Page queries must contain complete `@limit` and `@offset` parameter names.
  Markers inside literals or comments do not satisfy this check.
- If a query returns more rows than the requested limit, `FetchPage` now
  returns an error and discards the partial result.

## [0.14.0] - 2026-11-19

This release contains breaking API changes.

### Added

- Package `shard` for application-level sharding: `ModuloBuckets`,
  `StringBuckets` and `MakeBuckets`; `BucketSet`; a text `LayoutConfig` for ENV,
  YAML and JSON with the `SHARDS_` prefix; `MakeLayout` and
  `ValidateTransition`; `Router` with `Route`, `Update`, `Write`, `Read`,
  `Shard.Read`, `Each` and `Partition`.
- Per-connection breaker: `Config.Breaker` (`BREAKER_FAILURES`,
  `BREAKER_OPEN_FOR`), `DB.Breaker`, `Breaker.Attempt`, `Attempt.Done` and
  `Attempt.Release`, `ErrBreakerOpen`.
- `WithName` and `DB.Name`; `MakeModuleFor` names the connection and adds it to
  the `group:"pgfx"` value group; `QueryMetric.Connection`.
- `WithStartupPing`, `IsUnavailable`, `ErrNoConnState`.
- `TimeoutConfig.Statement` and `TimeoutConfig.LockWait`, sent as
  `statement_timeout` and `lock_timeout`.
- `pgfxtest.Config`.

### Changed

- `ReadWithFallback` takes an ordered `[]*DB` and labels each cause with the
  connection name.
- `MakeModule` and `MakeModuleFor` no longer ping on start: startup does not
  wait for the server and does not fail because it is unavailable. Add
  `WithStartupPing()` to keep the previous behaviour.

## [0.13.0] - 2026-11-18

### Added

- `DB.FetchPage` and `Tx.FetchPage` read one page and the matching row count in
  a single statement: the query binds `@limit`/`@offset` through `pgx.NamedArgs`
  and ends with a `total` column such as `COUNT(*) OVER () AS total`. A page past
  the end of a non-empty result re-reads the total; the list is never nil.
- `page.MakeBounds` converts a page number and size into LIMIT/OFFSET and
  rejects values below 1 or offset overflow with `page.ErrBounds`.
- `page.Sortable[K].OrderBy` builds an ORDER BY list from whitelisted SQL
  expressions with a required tie column; unknown or repeated keys return
  `page.ErrSort`. `K` may be an application enum type.

### Removed

- `page.MakePager`, `Pager`, `page.Config`, `page.Params`, `page.ErrParams`,
  `page.Fetch`, `page.Option` and `page.WithParallel`. Package `page` now depends
  only on the standard library.

## [0.12.0] - 2026-11-17

This release contains breaking API changes.

### Added

- `ReadWithFallback` for repeatable replica reads with one master fallback on
  availability failures (including SQLSTATE 53300), shared context and preserved
  error causes. Whole-page reads can retry list and count together. Existing
  DB, Tx and Pager APIs are unchanged.

### Changed

- `Config.EnvPrefix()` declares `POSTGRES_` for compatible configuration loaders,
  without a loader dependency. Updated confmaker/confx support an untagged
  default and preserve `postgres` without duplicate prefixes. Named instances
  now use `MASTER_POSTGRES_*` / `REPLICA_POSTGRES_*` with those loaders;
  migrate ENV keys with the binary or set `WithPrefix("MASTER_")` explicitly
  to retain legacy names and unchanged Fx tags.
- Fx modules now provide `*DB` directly, using the same names as their Config.
  The embedded pool is initialized and pinged in OnStart; consumers only store
  the pointer during construction and query after startup.
- Removed `Connection`, `Connection.DB()`, `ErrConnectionNotReady` and
  `ErrConnectionClosed`.
  Health monitors remain lifecycle-owned and stop before their pools close.

## [0.11.0] - 2026-11-17

### Added

- `page.MakePager` constructs an immutable pager with configurable minimum,
  default and maximum limits (1, 10 and 100 by default).
- `Pager.Bounds` normalizes page requests and detects offset overflow;
  invalid configuration and overflowing requests return `page.ErrParams`.
- `Pager.Fetch` runs list and count sequentially in one read-only REPEATABLE READ
  transaction, preserving db-tag row mapping and returning results only after
  a successful commit. Empty pages retain the total and return a non-nil list.
- Tests cover limit normalization, shared snapshots, cancellation, callback
  failures and commit failures with rollback.


## [0.10.0] - 2026-11-15

This release contains breaking API changes.

### Added

- `FetchOptionalRow` and `TransactionValue` on `DB` and `Tx`.
- PostgreSQL error classification, constraint matching and `EscapeLike`.
- `pgfx/test` connections with configurable pool size; tests own cleanup and isolation.
- Runtime options on Fx modules, including type registration and pool lifecycle hooks.
- Optional Fx health monitoring with per-connection SQLSTATE policies and shutdown
  after sustained failures. Requires `HealthModule`; standalone `MakeDB` does not monitor.

### Changed

- Pagination uses `page.Fetch[T]` with list and count callbacks, returning
  `page.Result[T]` (`List []T`, `Total int64`).
  The default calls list then count, including for empty lists. Callback errors
  return a zero result; successful nil lists become non-nil empty slices.
- `page.WithParallel()` explicitly runs callbacks concurrently, cancels the
  sibling on the first recorded error and waits for both callbacks. Use their
  supplied contexts; do not share one transaction or connection in parallel.
- Fx modules provide a lifecycle-owned `*Connection`; callers must not close its DB.
- Database constructors use `Make` and runtime options use `With`.

### Removed

- The page SQL constructor API, request, sort and statement types and helpers.
  Applications now own SQL, request validation, sort whitelists and matching
  list/count filters. A shared snapshot requires sequential callbacks within
  an explicit REPEATABLE READ transaction.
- Cursor pagination, lookahead results and separate pagination/count helpers.

## [0.9.1] - 2026-10-01

- Removed `Config.ConfigName`; applications now register an explicit instance name.
- Added `envDescription` to all ENV fields and updated examples for confmaker
  v0.9.0 / confx v0.3.0. Existing ENV names and required/optional rules are unchanged.
- go get -u all

## [0.9.0] - 2026-09-22

### Added

- `FetchRowsInto` and `FetchValuesInto` on `DB` and `Tx` append results to
  caller-owned slices, supporting explicit capacity and buffer reuse.

### Changed

- Pagination reserves capacity from the requested size: `Size + 1` for offset
  pages and `Size` for cursor pages. The application controls the maximum size.
- Improve code spacing, document allocation behavior and use an SVG README logo.

## [0.8.1] - 2026-09-17

### Added

- `Config.ConfigName` returns `postgres`, the default instance name for confmaker
  v0.6.2 and later: `confx.Provide[pgfx.Config]()` reads `POSTGRES_*` without
  naming the instance.

### Changed

- The README shows the confmaker v0.6.2 API: `confx.Provide[pgfx.Config]()` and
  `confmaker.Manifest[pgfx.Config]()` instead of a positional instance name.

## [0.8.0] - 2026-09-14

### Added

- `FetchAfter` for keyset pages with opaque cursors, and `FetchTotal` for a
  separate count of the base filter.
- `FetchPageRows` for numbered pages without a count; it reports whether another
  page follows.
- `Query.BuildRows`, `BuildCount` and `BuildAfter` for running the statements
  directly.

### Changed

- Client sorting needs an explicit `Sortable` whitelist; `SortKeyTag` opts into
  deriving it from the model.
- The tie takes the direction of the order before it, so one composite index
  serves the whole order.
- Page statements read one row past the page; `FetchPage` counts only when more
  rows follow or the page is empty.
- `Make` rejects an unknown NULL placement and whitelist names that differ only
  in case.

## [0.7.0] - 2026-09-03

### Added

- `QueryMetric.Kind` distinguishes queries, batches and COPY operations with
  bounded `query`, `batch` and `copy_from` labels via `QueryKind.String`.
- Batch metrics aggregate observed row counts and report one operation duration
  and error. Opt-in SQL joins queued statements; COPY leaves SQL empty.

### Fixed

- `WithQueryMetrics` now observes native `SendBatch` and `CopyFrom` through pgx
  hooks, including when composed with tracing. Duplicate batch end hooks report
  only once. Early COPY failures without an end hook remain unobservable.

## [0.6.0] - 2026-09-03

### Added

- `DB.FetchPage` and `Tx.FetchPage` return one page of struct rows together
  with the number of rows the filter matches in total.
- Package `page` holds the vocabulary of a paginated query - `Request`,
  `Query`, `Order`, `Cols` - and depends on nothing but the standard library,
  so a handler or a domain interface can speak about pages without importing a
  driver.
- `page.Make` and `page.Must` bind a plain `SELECT` to its sort policy:
  `Head` for a pinned leading order, the required `Tie` for the stabilizer,
  `Sortable` to narrow the whitelist, `SortKeyTag` to take the client's field
  names from another struct tag, and `CountSQL` to count over a cheaper
  statement.
- The count statement is reported to `QueryMetricFunc` under the caller's query
  name with a `.count` suffix.
- A logo in the README.

## [0.5.0] - 2026-09-01

### Changed

- `Module`, `ModuleFor`, and `Make` now return `*DB` instead of
  `*pgxpool.Pool`.
- `FetchRows`, `FetchRow`, `FetchValues`, and `FetchValue` are Go 1.27 generic
  methods on `DB` and `Tx`, replacing the package-level helpers.
- `DB` embeds `*pgxpool.Pool` and `Tx` embeds `pgx.Tx`; the native pgx API stays
  available without forwarding methods.

### Added

- `DB.Transaction` supplies a typed `*Tx`, committing on nil and rolling back on
  error or panic.
- `Tx.Transaction` and `Tx.BeginNested` provide typed pgx savepoints.

### Fixed

- No-row errors are returned unchanged from pgx, preserving `errors.Is` matches
  for both `pgx.ErrNoRows` and `sql.ErrNoRows`.

### Removed

- The exported `Querier` and `TxBeginner` interfaces.
- The package-level `Fetch*` and `Tx` functions.

## [0.4.0] - 2026-09-01

### Changed

- The package documentation carries the config fields, the options and the
  wiring, with the reasons behind them; the README is a landing page. The package
  comment moved from `make.go` into `doc.go`.
- `Config.Validate` accumulates through `github.com/uchaloop/validate` instead of
  a hand-rolled slice and `errors.Join`. The messages and their order are
  unchanged.
- The module is built with Go 1.27, which the new dependency requires. A module
  that depends on this one has to declare 1.27 as well.

## [0.3.0] - 2026-08-25

### Changed

- `Host` and `Database` declare `notEmpty` instead of being checked in
  `Validate`. Whether a variable was supplied is the loader's question - only it
  tells an unset variable from an empty one, and only it knows the variable's
  name, since the prefix belongs to the application rather than to this module.
  `Validate` keeps what the values mean: that a host parses as an endpoint, that
  a pool size is not negative, that a minimum does not exceed its maximum.

### Removed

- The `koanf` struct tags and `config.example.toml`. Configuration is read from
  the environment only; `confx.Manifest[pgfx.Config]("postgres")` lists every
  variable a connection reads, which the example file used to do by hand.

## [0.2.1] - 2026-08-06

### Changed

- Reworked the README as concise, user-focused documentation.

## [0.2.0] - 2026-08-05

### Changed

- Updated `Config.Password` to the opaque
  `github.com/uchaloop/secret/v2.Secret`; construct values with `secret.New`.
- Every open `Config` field now supports an `env` override. Nested TLS, pool and
  timeout settings use `TLS_`, `POOL_` and `TIMEOUTS_` prefixes, enabling
  `confmaker/confx.ProvideNoFileDefault` without changing file-based loading.

## [0.1.1] - 2026-08-04

### Changed

- `Module` is now a package-level `fx.Option` variable, not a `Module()`
  function: wire it as `pgfx.Module`, not `pgfx.MakeModule()`. `ModuleFor(name)` is
  unchanged. Breaking change for callers of the default module.

## [0.1.0] - 2026-08-04

### Added

- An Fx-first Postgres layer over pgx/pgxpool. A connection is a single
  `*pgxpool.Pool` built from a plain, serializable `Config`.
- `Config` (with nested `TLS`/`Pool`/`Timeouts`) carrying `koanf` (file) and
  `env` (environment) tags plus `Validate()`. `Host` reads from file or env (env
  overrides); `Password` is env-only (`koanf:"-"`), a masked
  `github.com/uchaloop/secret.Secret` kept out of every dump and log.
- `Make(ctx, cfg, opts...)`: build a pool from a Config, without Fx.
- `Module()` and `ModuleFor(name)`: Fx modules that consume a `pgfx.Config` from
  the container and provide a `*pgxpool.Pool` (pinged on start, closed on stop).
  `Module()` is the default, untagged connection; `ModuleFor(name)` is a named
  connection tagged `name:"<name>"` for a replica or shard. The application
  supplies the Config (typically via `confmaker/confx`), so pgfx reads no config
  source itself.
- Runtime `Option`s: `WithTLS` (in-memory `*tls.Config`), `WithTracing`
  (opt-in otelpgx spans), `WithTracer` (a custom tracer, e.g. X-Ray),
  `WithQueryMetrics`, `WithSQLInQueryMetrics`, `WithBeforeConnect`,
  `WithAfterConnect`, `WithRuntimeParam`, and other pgx pool escape hatches.
- Generic scan helpers `FetchRow`/`FetchRows`/`FetchValue`/`FetchValues` over a
  `Querier`, returning `sql.ErrNoRows` on no rows.
- `Tx(ctx, db, opts, fn)`: run a function inside a transaction; `db` is a
  `TxBeginner` interface (`*pgxpool.Pool` or `*pgx.Conn`), mirroring `Querier`.
- Opt-in OpenTelemetry query spans via [`exaring/otelpgx`](https://github.com/exaring/otelpgx)
  (`WithTracing`; under Fx, on when a `trace.TracerProvider` is supplied), plus a
  dependency-free per-query metrics callback `QueryMetricFunc` with `WithQueryName`.

- Decoupled from `confmaker`: the application supplies the `Config` (its `koanf`
  and `env` tags let `confmaker/confx` fill it), so pgfx pulls in no config or env
  stack - its only config-surface dependency is the zero-dep
  `github.com/uchaloop/secret` module for the masked password.

[Unreleased]: https://github.com/uchaloop/pgfx/compare/v0.17.0...HEAD
[0.17.0]: https://github.com/uchaloop/pgfx/compare/v0.16.0...v0.17.0
[0.16.0]: https://github.com/uchaloop/pgfx/compare/v0.15.1...v0.16.0
[0.15.1]: https://github.com/uchaloop/pgfx/compare/v0.15.0...v0.15.1
[0.15.0]: https://github.com/uchaloop/pgfx/compare/v0.14.0...v0.15.0
[0.14.0]: https://github.com/uchaloop/pgfx/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/uchaloop/pgfx/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/uchaloop/pgfx/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/uchaloop/pgfx/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/uchaloop/pgfx/compare/v0.9.1...v0.10.0
[0.9.1]: https://github.com/uchaloop/pgfx/compare/v0.9.0...v0.9.1
[0.9.0]: https://github.com/uchaloop/pgfx/compare/v0.8.1...v0.9.0
[0.8.1]: https://github.com/uchaloop/pgfx/compare/v0.8.0...v0.8.1
[0.8.0]: https://github.com/uchaloop/pgfx/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/uchaloop/pgfx/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/uchaloop/pgfx/compare/v0.5.0...v0.6.0
[0.5.0]: https://github.com/uchaloop/pgfx/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/uchaloop/pgfx/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/uchaloop/pgfx/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/uchaloop/pgfx/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/uchaloop/pgfx/releases/tag/v0.2.0
[0.1.1]: https://github.com/uchaloop/pgfx/releases/tag/v0.1.1
[0.1.0]: https://github.com/uchaloop/pgfx/releases/tag/v0.1.0
