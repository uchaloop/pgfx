# Contributing

## Report a bug

Include the pgfx, Go and PostgreSQL versions, the expected and actual behavior,
and a minimal reproduction with the relevant schema and query. Remove credentials
and sensitive data from code, logs and connection settings.

## Submit a pull request

Keep the change focused and explain the problem it solves. Add a regression test
for bug fixes and tests for new behavior. Update examples and documentation when
public behavior changes, and record user-visible changes
under `Unreleased` in [CHANGELOG.md](CHANGELOG.md).

Run the local checks below and PostgreSQL tests for database-related changes.
Mention the checks you ran and any you could not run in the PR description.
Keep generated query plans, logs and local artifacts out of the repository.

Run commands from the repository root. The [core module](go.mod) supports Go
1.26.0 and later. The [integration module](tests/integration/go.mod) requires
Go 1.27.0 or later. Use Go 1.27.5 for the full local suite to match
[CI](.github/workflows/ci.yml). CI also tests the core module on Go 1.26.x.

## Test scenarios

Describe the expected behavior in English in `tests/<area>/*_test_cases.scenarios`
before implementing or changing a unit test. Link each scenario to its top-level
Go tests with a comma-separated comment. Use a scenario outline and an examples
table for variants with the same setup and assertions.

```gherkin
Feature: Page bounds

  # TestMakeBounds
  Scenario: Compute the offset for the third page
    Given a page size of 20
    When the caller requests page 3
    Then the limit is 20 and the offset is 40
```

Keep scenario descriptions in the specification files. Reserve Go comments
for public API documentation, build and tool directives, and executable
example output. Use isolated dependencies for unit tests. In the core module,
keep PostgreSQL checks behind the integration build tag.

CI checks references in both directions and the order of Given, When and Then.
Start with one `Given`, followed by one or more `When` and `Then` pairs.
Use `And` to extend the preceding step. End each `Scenario Outline` with one
`Examples:` table containing a header and at least one data row. Column names
must match the placeholders exactly, including case and internal spaces.
Columns may appear in any order. Keep the same number of cells in each row,
including empty values. Separate comparison operators with spaces.
Review each scenario and each Examples row against the test inputs and assertions.
Benchmarks, examples, fuzz targets and subtests do not require separate entries.

- Describe default root module tests under `tests`, outside `tests/integration`.
- Describe tests added by `-tags=integration` directly in `tests/integration/*.scenarios`.
  The tagged build must retain every default test in its original package.
- Keep scenarios for the nested module in its package directories under `tests/integration`.

The checker uses `go test -json -list '^Test'` for each build. Listing runs
package initialization and TestMain, so keep PostgreSQL setup inside the tests.
Use distinct test names across packages and build variants within each module.

## Local checks

```sh
export GOWORK=off
gofmt -l .
go mod tidy -diff
go run ./scripts/check-scenarios.go
go test scripts/check-scenarios.go scripts/check-scenarios_test.go
go vet ./...
go vet -tags=integration ./...
go install honnef.co/go/tools/cmd/staticcheck@v0.8.2
staticcheck ./...
staticcheck -tags=integration ./...
go test -count=1 -race -timeout=5m ./...
```

`gofmt -l` should print no files. Examples with output comments run as part of
`go test`. The README [Quick start](README.md#quick-start)
shows how to run an Fx application with `POSTGRES_*` settings.

## PostgreSQL integration tests

Use a disposable database: the integration tests create and drop test tables.
For example, start a local PostgreSQL container and wait for readiness:

```sh
docker run --name pgfx-docs -d \
  -p 127.0.0.1:55432:5432 \
  -e POSTGRES_DB=pgfx_test -e POSTGRES_PASSWORD=postgres postgres:17-alpine
until docker exec pgfx-docs pg_isready -h 127.0.0.1 -U postgres -d pgfx_test; do sleep 1; done

export PGFX_TEST_HOST=localhost:55432
export PGFX_TEST_DATABASE=pgfx_test
export PGFX_TEST_USER=postgres
export PGFX_TEST_PASSWORD=postgres
export PGFX_TEST_TLS_MODE=disable
```

Then run:

```sh
go test -count=1 -race -timeout=5m -tags=integration ./...
```

Remove the disposable container when finished with all database checks:

```sh
docker rm -f -v pgfx-docs
```

Database tests skip when `PGFX_TEST_HOST` is unset. `TestPagePlans` additionally requires the
opt-in lab below and is skipped by the ordinary integration command. Do not
interpret a skipped test as a verified database scenario.

In package `shard`, only `TestRouterTwoInstancesIntegration` needs a second,
independent PostgreSQL server: set `PGFX_TEST_HOST_B` to it, with the same
database, user and password. Without it this test skips. It also expects
nothing to listen on `127.0.0.1:55435`, which stands for a shard that is down.
`TestWriteConvergesWithVersion` uses two schemas on the server configured by
`PGFX_TEST_HOST` and does not require `PGFX_TEST_HOST_B`. CI starts a second
service and verifies the required tests with `jq`. `TestPartitionPartialSuccess`
uses the two schemas to check transaction rollback and retry on one shard.

Run the [routing examples](shard/example_test.go) without PostgreSQL:

```sh
go test -count=1 -run '^Example' -v ./shard
```

Tests using `pgfx/pgfxtest` share the same connection variables and manage their own
fixtures. For use in your application, see [Testing](README.md#testing).
`TestDocumentationExamples` runs query, pagination, batch, transaction,
metrics and fallback examples. Each connection creates a temporary
`products` table, so the test role needs permission to create temporary tables. The
[page package examples](page/example_test.go) need no database and run with
plain `go test`.

## Configuration, README and end-to-end tests

The integration module checks confmaker configuration, local README links
and compilation of the quick start, repo fragments and test snippet against
the pinned confx release. These checks run without Docker.

```sh
(
    set -e
    cd tests/integration
    export GOWORK=off
    go mod tidy -diff
    go vet ./...
    staticcheck ./...
    go run ../../scripts/check-scenarios.go -integration
    go test -count=1 -race ./confmaker ./readme
)
```

Start Docker for the full suite. The confx tests use PostgreSQL containers
to check pool selection, concurrent shutdown, cancellation during a ping and
recovery. The shard tests cover migration, restart and physical replication.
`TestShardDockerRecovery` retries a dual write through the original router
and pool after restarting its container.

```sh
(
    cd tests/integration || exit 1
    GOWORK=off go test -count=1 -race -timeout=5m ./...
)
```

## Additional checks

Run the relevant checks when changing pagination, TLS, monitoring or the circuit breaker.

### Pagination lab

You can run the [Pagination lab workflow](.github/workflows/pagination-lab.yml)
manually in GitHub Actions, or reproduce it locally with the commands below.
The workflow uploads query plans and results as the `pagination-lab` artifact,
available for seven days. Timings are informational, with no latency threshold.

This optional lab creates 2,000,000 synthetic rows with repeated `score` values,
text and JSONB payloads. The only index is the primary key on `id`, matching
the tested ID ordering; no secondary indexes on `score` are created.
Allow roughly 0.5 GB for the table and primary-key index, plus
PostgreSQL WAL and container storage. Use a fresh disposable cluster with no
existing `pagination_lab` role or database. The script intentionally fails
rather than replacing an existing lab.

With the `pgfx-docs` container from PostgreSQL integration tests above still running:

```sh
docker exec -i pgfx-docs psql -X -v ON_ERROR_STOP=1 -U postgres -d postgres \
  < scripts/pagination-lab.sql
mkdir -p /tmp/pgfx-page-plans
PGFX_PAGE_TEST_HOST=localhost:55432 \
PGFX_PAGE_BENCH=1 \
PGFX_PAGE_PLAN_DIR=/tmp/pgfx-page-plans \
  go test -count=1 -tags=integration -timeout=5m -run '^TestPagePlans$' -v .
```

The lab uses the local-only role, password and database `pagination_lab`, which
match the test helper. `PGFX_PAGE_TEST_HOST` is required; there is no fallback
to `PGFX_TEST_HOST`. `PGFX_PAGE_PLAN_DIR` must already exist. These credentials
and disabled TLS are only for the disposable lab.

Compare the median time for a page and its total using `FetchPage` with
`COUNT(*) OVER ()` or separate row and count queries. The lab covers the first
page, a deep offset and an offset past the end. For the empty page,
`FetchPage` repeats the query with `LIMIT 1 OFFSET 0` to read the total.

Inspect the JSON plans in `PGFX_PAGE_PLAN_DIR` for rows scanned, buffer reads
and sorts. Run timing comparisons without `-race`. Results include network
and decoding time after warmup. Record PostgreSQL version, hardware, cache
conditions, indexes and data distribution when comparing runs.

Remove the disposable container using the cleanup command in PostgreSQL integration tests above.

### TLS host fallback

Run as a non-root user with OpenSSL 3 on PATH and `initdb` next to `pg_ctl`.

```sh
PGFX_HEALTH_PG_CTL="$(command -v pg_ctl)" go test -count=1 -race -tags=integration -run '^TestTLSHostFallbackIntegration$' -v .
```

The test creates two temporary loopback-only clusters and issues separate server certificates.
It stops the first server and checks the same pool against the second through `pg_stat_ssl`.
The test permits one shutdown error on the idle connection. It also checks hostname and CA
rejection under `verify-full` and TLS negotiation under `allow` and `prefer`.
It skips when `PGFX_HEALTH_PG_CTL` is unset. No existing data directory is used.

### Ping monitor and breaker restart tests

Ordinary integration tests cover pool saturation, short failures, disabled
monitoring, named connections and stop cancellation, and the breaker's recovery
through an in-process TCP proxy. `TestPingPostgresRestart` and
`TestBreakerPostgresRestart` are separately opt-in because they stop and restart PostgreSQL. Use only
a dedicated disposable local cluster initialized with `initdb` and managed with
`pg_ctl`, with its socket/port set in `postgresql.conf` so plain `pg_ctl start`
reuses the same endpoint. Export the usual `PGFX_TEST_*` connection variables.
Then set `PGFX_HEALTH_PG_CTL` to the absolute path of `pg_ctl` and
`PGFX_HEALTH_PG_DATA` to that disposable cluster's data directory:

```sh
go test -count=1 -race -timeout=5m -tags=integration -run '^(TestPingPostgresRestart|TestBreakerPostgresRestart)$' -v .
```

The ping test observes failure and recovery across a real server restart. The breaker test stops the
server, fails operations until the breaker opens, starts the server, waits for
it independently of the breaker and checks that a probe closes the breaker. It leaves the test server
running so its owner can perform cleanup. Do not set these two variables for a
shared server or the Docker workflow above.
