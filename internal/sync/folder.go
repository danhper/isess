package sync

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/store"
)

// FolderStore implements SyncStore backed by a local or cloud-synced directory
// (iCloud Drive, Syncthing, Dropbox, etc.) using atomic temp-file + rename writes.
type FolderStore struct {
	root string
}

// NewFolderStore creates a FolderStore rooted at root (creating it if needed).
func NewFolderStore(root string) (*FolderStore, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("sync folder path is empty")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("creating sync folder %s: %w", abs, err)
	}
	return &FolderStore{root: abs}, nil
}

// Root returns the absolute root directory path.
func (s *FolderStore) Root() string { return s.root }

func (s *FolderStore) resolve(key string) (string, error) {
	clean := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(key)), "/")
	if clean == "" || clean == "." {
		return s.root, nil
	}
	if strings.Contains(clean, "..") {
		return "", fmt.Errorf("invalid sync key %q", key)
	}
	return filepath.Join(s.root, filepath.FromSlash(clean)), nil
}

// List returns all non-hidden files under prefix, ordered by key.
func (s *FolderStore) List(ctx context.Context, prefix string) ([]ObjectMeta, error) {
	cleanPrefix := strings.Trim(path.Clean("/"+prefix), "/")
	startDir := s.root
	if cleanPrefix != "" && cleanPrefix != "." {
		startDir = filepath.Join(s.root, filepath.FromSlash(cleanPrefix))
	}
	if _, err := os.Stat(startDir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	var out []ObjectMeta
	err := filepath.WalkDir(startDir, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if strings.HasPrefix(name, ".") && p != s.root {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".tmp") {
			return nil
		}
		rel, err := filepath.Rel(s.root, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		out = append(out, ObjectMeta{
			Key:     filepath.ToSlash(rel),
			Size:    info.Size(),
			ModTime: info.ModTime().UTC(),
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// Get reads the complete bytes of key.
func (s *FolderStore) Get(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := s.resolve(key)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return data, err
}

// Put atomically writes data to key via temp file + fsync + rename.
func (s *FolderStore) Put(ctx context.Context, key string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := s.resolve(key)
	if err != nil {
		return err
	}
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmp := filepath.Join(dir, ".tmp-"+hex.EncodeToString(rnd[:]))

	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Delete removes key (idempotent if already absent).
func (s *FolderStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, err := s.resolve(key)
	if err != nil {
		return err
	}
	err = os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// OpenRaw opens the underlying configured SyncStore without encryption wrapping.
func OpenRaw(ctx context.Context, cfg config.SyncConfig) (SyncStore, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Backend)) {
	case "":
		return nil, fmt.Errorf("sync is not configured; run `isess setup --sync-folder <dir>` or `isess setup --sync-s3-bucket <bucket>`, or set [sync] in %s", config.DefaultConfigPath())
	case "folder":
		return NewFolderStore(cfg.FolderPath)
	case "s3":
		return NewS3Store(ctx, cfg.S3)
	default:
		return nil, fmt.Errorf("unsupported sync backend %q (supported: folder, s3)", cfg.Backend)
	}
}

// Open opens the configured SyncStore and wraps it with age encryption when enabled.
func Open(ctx context.Context, cfg config.SyncConfig) (SyncStore, error) {
	raw, err := OpenRaw(ctx, cfg)
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Encryption.Method)) {
	case "":
		return raw, nil
	case "age":
		ks, err := LoadKeySet(ctx, cfg.Encryption)
		if err != nil {
			return nil, fmt.Errorf("loading age encryption keys: %w", err)
		}
		return NewAgeStore(raw, ks)
	default:
		return nil, fmt.Errorf("unsupported sync encryption method %q (supported: age)", cfg.Encryption.Method)
	}
}

// NewEngineFromConfig builds an Engine from cfg and local SQLite store st.
func NewEngineFromConfig(ctx context.Context, cfg config.Config, st *store.Store) (*Engine, error) {
	remote, err := Open(ctx, cfg.Sync)
	if err != nil {
		return nil, err
	}
	return NewEngine(st, remote, EngineConfig{
		MachineID:        cfg.MachineID,
		IndexThinking:    cfg.Index.IndexThinking,
		CompactThreshold: cfg.Sync.CompactThreshold,
		Encryption:       cfg.Sync.Encryption.Method,
	})
}
