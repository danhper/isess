// Package folder implements sync.SyncStore on top of a local or cloud-synced
// directory (iCloud Drive, Syncthing, Dropbox, etc.) using atomic temp-file +
// rename writes.
package folder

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

	isync "github.com/danhper/indexed-sessions/internal/sync"
)

// Store implements sync.SyncStore backed by a filesystem directory.
type Store struct {
	root string
}

// New creates a folder SyncStore rooted at root (creating it if needed).
func New(root string) (*Store, error) {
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
	return &Store{root: abs}, nil
}

// Root returns the absolute root directory path.
func (s *Store) Root() string { return s.root }

func (s *Store) resolve(key string) (string, error) {
	clean := path.Clean("/" + strings.TrimSpace(key))
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" || clean == "." {
		return s.root, nil
	}
	if strings.Contains(clean, "..") {
		return "", fmt.Errorf("invalid sync key %q", key)
	}
	return filepath.Join(s.root, filepath.FromSlash(clean)), nil
}

// List returns all non-hidden files under prefix, ordered by key.
func (s *Store) List(ctx context.Context, prefix string) ([]isync.ObjectMeta, error) {
	cleanPrefix := strings.Trim(path.Clean("/"+prefix), "/")
	startDir := s.root
	if cleanPrefix != "" && cleanPrefix != "." {
		startDir = filepath.Join(s.root, filepath.FromSlash(cleanPrefix))
	}
	if _, err := os.Stat(startDir); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	var out []isync.ObjectMeta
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
		// Skip hidden/temp files (.tmp-*, .DS_Store, .icloud placeholders).
		if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".tmp") {
			return nil
		}
		rel, err := filepath.Rel(s.root, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return nil
		}
		out = append(out, isync.ObjectMeta{
			Key:     key,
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
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p, err := s.resolve(key)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, isync.ErrNotFound
	}
	return data, err
}

// Put atomically writes data to key via temp file + fsync + rename.
func (s *Store) Put(ctx context.Context, key string, data []byte) error {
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
func (s *Store) Delete(ctx context.Context, key string) error {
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
