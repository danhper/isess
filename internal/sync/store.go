// Package sync implements pluggable cross-machine synchronization of normalized
// indexed sessions using immutable delta segments and periodic compaction.
package sync

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned by SyncStore.Get when an object does not exist
// (for example, a superseded delta segment removed by compaction).
var ErrNotFound = errors.New("sync object not found")

// ObjectMeta describes one object in a SyncStore.
type ObjectMeta struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// SyncStore is the minimal pluggable backend interface for cross-machine sync.
// Any key-value/object backend (synced folder, S3/R2, Git, HTTP) implements it.
type SyncStore interface {
	List(ctx context.Context, prefix string) ([]ObjectMeta, error)
	Get(ctx context.Context, key string) ([]byte, error)
	Put(ctx context.Context, key string, data []byte) error
	Delete(ctx context.Context, key string) error
}
