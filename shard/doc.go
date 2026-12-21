// Package shard maps application keys to PostgreSQL pools via fixed buckets.
// Choose a deterministic key function and bucket count before writing data.
// Each [Layout] assigns every bucket to a named shard with a primary and
// optional replicas. [MakeRouter] resolves pools by name, regardless of order.
//
// A [Router] uses one layout snapshot per operation. [Read] reads the
// source primary first. Replica reads may lag. Use the owning primary for
// operations that lock or delete queue entries. [Router.Write] can partially
// succeed. Check the per-shard results even when the operation returns an error.
// [FetchRow] and the other Fetch helpers route by key and pass SQL arguments
// separately. [FetchPage] and [FetchCursor] paginate only the source shard.
// [PartitionBy] groups inputs without executing any writes.
//
// # Moving buckets
//
// The application coordinates all writers and copies the data. [Router.Update]
// validates a local transition only. It cannot verify pool identity after a
// restart or confirm that earlier operations have finished.
//
//  1. Keep the key function, bucket count and retained primary names stable.
//     Register destination pools before publishing a higher layout version
//     with a source and target for the moving range, for example a>b:42.
//  2. Wait for every writer, including retries and imports, to adopt the
//     layout and drain old operations, or reject stale writes in storage.
//     Dual writes run sequentially under one deadline and can fail independently.
//  3. Copy snapshots and deletion markers with the same version checks as live
//     writes. For full snapshots use monotonically increasing per-key versions
//     and identical content for equal versions. Retry unconfirmed destinations
//     safely. A lost commit response does not imply rollback.
//  4. Pause and drain writes to the range or establish an equivalent barrier.
//     Reconcile differences and verify keys, versions and checksums. Publish
//     the target as sole owner only after it catches up. For rollback, first
//     reconcile the source before restoring it as sole owner.
//  5. Resume writes under the confirmed layout. Retire the old copy only after
//     all readers and writers have switched and pending retries are accounted for.
package shard
