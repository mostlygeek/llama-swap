// Package store defines the data access contracts for llama-swap's persisted
// data. It holds the domain types and repository interfaces only; concrete
// backends live in subpackages such as store/sqlite. Callers depend on the
// interfaces here so a backend can be swapped or faked without touching them.
package store

import (
	"context"
	"time"
)

// Store is the root of data access. It groups one repository per kind of
// persisted data and owns the lifecycle of the databases behind them.
// Captures live in their own database, separate from activity and cache.
type Store interface {
	// Activity returns the repository for request activity log rows.
	Activity() ActivityRepository

	// SharesActivity reports whether a row ID from the other store refers
	// to the same activity database. Captures may live elsewhere.
	SharesActivity(other Store) bool

	// Cache returns the repository for cached key/blob records.
	Cache() CacheRepository

	// KeyValue returns the repository for persistent JSON values.
	KeyValue() KeyValueRepository

	// Captures returns the repository for request/response captures.
	Captures() CaptureRepository

	// IsInMemory reports whether the activity database is not persisted to
	// disk. In-memory stores are bounded by pruning rather than by disk.
	IsInMemory() bool

	// Close releases the backing databases. It is safe to call more than once.
	Close() error
}

// ActivityRepository persists and queries activity log entries.
type ActivityRepository interface {
	// Insert stores an entry and returns it with its assigned ID. A zero
	// Timestamp is replaced with the current time.
	Insert(ctx context.Context, entry ActivityLogEntry) (ActivityLogEntry, error)

	// Update replaces the stored entry that has the same ID. It does nothing
	// when that entry was pruned.
	Update(ctx context.Context, entry ActivityLogEntry) error

	// List returns one page of entries matching the query, newest first
	// unless the query says otherwise. Page and Limit are normalized with
	// ActivityQuery.WithDefaults before use.
	List(ctx context.Context, query ActivityQuery) (ActivityPage, error)

	// Stats aggregates totals and speed histograms over the matching entries.
	Stats(ctx context.Context, query ActivityStatsQuery) (ActivityStats, error)

	// Overview groups activity over a bounded time window by bucket and model.
	Overview(ctx context.Context, filter ActivityFilter, bucket time.Duration) (ActivityOverview, error)

	// Diagnostics summarizes performance and reporting coverage for the same window.
	Diagnostics(ctx context.Context, filter ActivityFilter, bucket time.Duration) (ActivityDiagnostics, error)

	// Prune deletes all but the newest maxRows entries. A maxRows of zero or
	// less is a no-op.
	Prune(ctx context.Context, maxRows int) error
}
