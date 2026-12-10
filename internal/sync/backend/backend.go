// Package backend wires configured SyncStore backends (such as folder) and
// optional client-side encryption middleware (age) for both the CLI and daemon.
package backend

import (
	"context"
	"fmt"
	"strings"

	"github.com/danhper/indexed-sessions/internal/config"
	"github.com/danhper/indexed-sessions/internal/store"
	isync "github.com/danhper/indexed-sessions/internal/sync"
	"github.com/danhper/indexed-sessions/internal/sync/agecrypt"
	"github.com/danhper/indexed-sessions/internal/sync/folder"
)

// OpenRaw opens the underlying configured SyncStore without encryption wrapping.
func OpenRaw(cfg config.SyncConfig) (isync.SyncStore, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Backend)) {
	case "":
		return nil, fmt.Errorf("sync is not configured; run `isess init --sync-folder <dir>` or set [sync] in %s", config.DefaultConfigPath())
	case "folder":
		return folder.New(cfg.FolderPath)
	default:
		return nil, fmt.Errorf("unsupported sync backend %q (supported: folder)", cfg.Backend)
	}
}

// Open opens the configured SyncStore and wraps it with encryption middleware
// when cfg.Encryption.Enabled() is true.
func Open(ctx context.Context, cfg config.SyncConfig) (isync.SyncStore, error) {
	raw, err := OpenRaw(cfg)
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Encryption.Method)) {
	case "":
		return raw, nil
	case "age":
		ks, err := agecrypt.LoadKeySet(ctx, cfg.Encryption)
		if err != nil {
			return nil, fmt.Errorf("loading age encryption keys: %w", err)
		}
		return agecrypt.NewStore(raw, ks)
	default:
		return nil, fmt.Errorf("unsupported sync encryption method %q (supported: age)", cfg.Encryption.Method)
	}
}

// NewEngine builds a sync.Engine from cfg and local SQLite store st.
func NewEngine(ctx context.Context, cfg config.Config, st *store.Store) (*isync.Engine, error) {
	remote, err := Open(ctx, cfg.Sync)
	if err != nil {
		return nil, err
	}
	return isync.NewEngine(st, remote, isync.EngineConfig{
		MachineID:        cfg.MachineID,
		IndexThinking:    cfg.Index.IndexThinking,
		CompactThreshold: cfg.Sync.CompactThreshold,
		Encryption:       cfg.Sync.Encryption.Method,
	})
}
