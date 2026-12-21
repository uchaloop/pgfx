// Package pgfx manages native PostgreSQL pools with Fx and provides typed
// helpers for queries, batches and transactions.
//
// # Pool lifecycle
//
// Supply a [Config] and register [Module] for an untagged pool or [ModuleFor]
// for a named pool. Both provide a lazy [Ping] under the same name.
// Register pool modules, monitoring and consumers as sibling
// modules in that order. Fx runs child invocations before parent invocations
// and stops hooks in reverse registration order.
//
// Each pool module requests its pool during graph construction even without
// a consumer. The pool can start background work immediately. Store it in
// constructors and begin queries in OnStart or later. Set
// [Config.IsStartupPingEnabled] to require connectivity during startup.
// A failed startup ping closes that pool. Each application owns one
// pool lifecycle. After Stop, build a new fx.App to obtain fresh pools.
//
// Fx can skip stop hooks on graph errors, early startup failures or shutdown
// timeouts. Treat startup failure as fatal. On normal shutdown, consumers must
// stop work and release acquired connections before Fx closes the pool.
// Close waits for borrowed connections. Do not close an injected pool yourself.
//
// # Database operations
//
// Pass a pool or transaction to [FetchRow], [FetchRows], [Exec] and related
// helpers. Use [BeginValue] to return a value after commit. [FetchPage] uses
// bounds and sort expressions from [github.com/uchaloop/pgfx/page].
//
// # Batches
//
// Queue one statement at a time with [QueueRow], [QueueValue] and related
// helpers. Check the native batch results' Close error and discard partial
// results on failure. A callback error alone cannot undo writes. When a
// batch starts its own transaction, retain the transaction from the results
// and roll it back on failure. Check commit on success. See [QueueExecOne].
//
// # Routing
//
// [ReadWithFallback] tries pools in caller-defined order. [Breaker] tracks
// failures per pool. For key-based routing see [github.com/uchaloop/pgfx/shard].
// For isolated test pools see [github.com/uchaloop/pgfx/pgfxtest].
package pgfx
