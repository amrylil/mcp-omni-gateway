package store

import (
	"context"
	"time"
)

// Store defines an ephemeral key-value TTL storage backend
// used for confirmation tokens, session history, handover flags, and caches.
type Store interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	// GetAndDelete atomically retrieves and deletes a key (single-use consumption).
	GetAndDelete(ctx context.Context, key string) ([]byte, bool, error)
	Delete(ctx context.Context, key string) error
	Ping(ctx context.Context) error
	Close() error
}
