package sync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// FormatKey is the unencrypted metadata object at the root of every SyncStore.
const FormatKey = "format.json"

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
