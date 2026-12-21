// Package page provides pagination bounds and deterministic SQL ordering for pgfx.
// Pass [Bounds] directly for a fixed order. For dynamic sorting, configure
// [Sortable.WithTie] once and use [Order.Spec] or [Order.SpecMany]. Use
// [MakeMappedOrder] to map domain criteria without importing page in the service.
// A unique, non-null tie column orders equal values within one snapshot.
// Concurrent changes can shift rows between offset requests.
// [MakeBounds] converts one-based page numbers. Request parsing, defaults
// and maximum sizes belong to the caller.
package page
