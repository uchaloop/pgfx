// Package pgfx extends pgx with typed queries, transaction callbacks and
// optional Fx lifecycle management. [DB] embeds the native pgxpool.Pool and
// [Tx] embeds the native pgx.Tx.
//
// # Opening a pool
//
// [MakeDB] opens a caller-owned pool. Close it when finished. With Fx, use
// [MakeModule] for a default connection or [MakeModuleFor] for a named one.
// Inject *DB into a consumer to activate its lifecycle hooks. Constructors may
// store the DB; its pool is ready for use after the database start hook succeeds.
// Fx closes the pool on stop.
//
// Use [WithStartupPing] to require connectivity at startup. For ongoing checks,
// [PingModuleFor] provides a [Ping] with the same Fx name as the pool.
// [Ping.WatchAvailability] reports completed checks to the subscriber.
//
// # Queries and transactions
//
// [DB.FetchRow] and [DB.FetchRows] scan structs. [DB.FetchValue] and
// [DB.FetchValues] scan a single column. [DB.Transaction] and
// [DB.TransactionValue] run callbacks with a [Tx], which offers the same
// typed query helpers. [DB.FetchPage] accepts bounds or a sort selection from
// [github.com/uchaloop/pgfx/page]. An empty page at a positive offset requires
// a second query for the total.
//
// [ReadWithFallback] tries databases in the supplied order on qualifying
// availability errors. [Breaker] tracks failures per connection.
// [github.com/uchaloop/pgfx/shard] routes reads and writes by key.
// [WithTrace] and [WithQueryMetrics] instrument database operations.
// [github.com/uchaloop/pgfx/pgfxtest] opens connections for integration tests.
package pgfx
