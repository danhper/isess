// Package sync implements cross-machine synchronization of normalized indexed
// sessions using immutable delta segments, monthly compaction, atomic folder
// and S3-compatible stores, and optional client-side age encryption.
package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNotFound is returned by SyncStore.Get when an object does not exist.
var ErrNotFound = errors.New("sync object not found")

// FormatKey is the unencrypted metadata object at the root of every SyncStore.
const FormatKey = "format.json"

// ObjectMeta describes one object in a SyncStore.
type ObjectMeta struct {
	Key     string
	Size    int64
	ModTime time.Time
}

// SyncStore is the minimal pluggable backend interface for cross-machine sync.
type SyncStore interface {
	List(ctx context.Context, prefix string) ([]ObjectMeta, error)
	Get(ctx context.Context, key string) ([]byte, error)
	Put(ctx context.Context, key string, data []byte) error
	Delete(ctx context.Context, key string) error
}

// FormatMeta describes the sync store schema version and optional encryption method.
type FormatMeta struct {
	Version    int    `json:"version"`
	Encryption string `json:"encryption,omitempty"` // "" (none) or "age"
}

// ReadFormatMeta reads and parses format.json from store.
// Returns (FormatMeta{}, false, nil) if format.json does not exist yet.
func ReadFormatMeta(ctx context.Context, s SyncStore) (FormatMeta, bool, error) {
	data, err := s.Get(ctx, FormatKey)
	if errors.Is(err, ErrNotFound) {
		return FormatMeta{}, false, nil
	}
	if err != nil {
		return FormatMeta{}, false, fmt.Errorf("reading %s: %w", FormatKey, err)
	}
	var meta FormatMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return FormatMeta{}, true, fmt.Errorf("parsing %s: %w", FormatKey, err)
	}
	meta.Encryption = strings.ToLower(strings.TrimSpace(meta.Encryption))
	return meta, true, nil
}

// WriteFormatMeta writes format.json to store.
func WriteFormatMeta(ctx context.Context, s SyncStore, meta FormatMeta) error {
	if meta.Version <= 0 {
		meta.Version = 1
	}
	meta.Encryption = strings.ToLower(strings.TrimSpace(meta.Encryption))
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return s.Put(ctx, FormatKey, raw)
}
