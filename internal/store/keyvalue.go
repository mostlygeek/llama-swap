package store

import "context"

// KeyValueRepository persists JSON-encoded values under string keys. Get
// decodes a stored value into value, which must be a non-nil pointer.
type KeyValueRepository interface {
	// Get returns found=false when key is not present.
	Get(ctx context.Context, key string, value any) (found bool, err error)

	// Set inserts or replaces the JSON-encoded value under key.
	Set(ctx context.Context, key string, value any) error

	// Delete removes key. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error
}
