// Package daemon implements the background file-watching and periodic
// index/sync runner for isess, plus OS service installation (launchd/systemd).
package daemon

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/danhper/indexed-sessions/internal/config"
	"github.com/danhper/indexed-sessions/internal/indexer"
	"github.com/danhper/indexed-sessions/internal/store"
	isync "github.com/danhper/indexed-sessions/internal/sync"
	"github.com/danhper/indexed-sessions/internal/sync/folder"
	"github.com/danhper/indexed-sessions/sessions/agytranscript"
	"github.com/danhper/indexed-sessions/sessions/cursorcli"
	"github.com/danhper/indexed-sessions/sessions/cursortranscript"
	"github.com/fsnotify/fsnotify"
)

// FileLock holds an advisory exclusive flock on a lockfile.
type FileLock struct {
	f *os.File
}

// AcquireLock acquires an advisory exclusive flock on path. When nonBlocking
// is true, returns immediately with an error if already held.
func AcquireLock(path string, nonBlocking bool) (*FileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if nonBlocking {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s already held: %w", path, err)
	}
	return &FileLock{f: f}, nil
}

// Release unlocks and closes the lockfile.
func (l *FileLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

// Run starts the foreground daemon loop (watching local agent directories +
// periodic safety sweep + periodic sync) until ctx is cancelled.
func Run(ctx context.Context, cfg config.Config, logOut io.Writer) error {
	if logOut == nil {
		logOut = os.Stderr
	}
	dataDir := filepath.Dir(cfg.DBPath)
	daemonLock, err := AcquireLock(filepath.Join(dataDir, "daemon.lock"), true)
	if err != nil {
		return fmt.Errorf("isess daemon appears to already be running: %w", err)
	}
	defer daemonLock.Release()

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return err
	}
	defer st.Close()

	var syncEng *isync.Engine
	if cfg.Sync.Backend == "folder" && cfg.Sync.FolderPath != "" {
		remote, err := folder.New(cfg.Sync.FolderPath)
		if err != nil {
			return fmt.Errorf("opening sync folder: %w", err)
		}
		syncEng, err = isync.NewEngine(st, remote, isync.EngineConfig{
			MachineID:        cfg.MachineID,
			IndexThinking:    cfg.Index.IndexThinking,
			CompactThreshold: cfg.Sync.CompactThreshold,
		})
		if err != nil {
			return err
		}
	}

	logf := func(format string, args ...any) {
		fmt.Fprintf(logOut, "%s [isess] "+format+"\n", append([]any{time.Now().Format(time.RFC3339)}, args...)...)
	}

	writeLockPath := filepath.Join(dataDir, "write.lock")
	runIndex := func() {
		lk, err := AcquireLock(writeLockPath, false)
		if err != nil {
			logf("write lock error: %v", err)
			return
		}
		defer lk.Release()

		rep, err := indexer.Run(ctx, cfg, st, indexer.Options{})
		if err != nil {
			logf("index error: %v", err)
			return
		}
		if rep.Indexed > 0 || len(rep.Errors) > 0 {
			logf("indexed=%d skipped=%d errors=%d (%dms)", rep.Indexed, rep.Skipped, len(rep.Errors), rep.DurationMs)
		}
	}

	runSync := func() {
		if syncEng == nil {
			return
		}
		lk, err := AcquireLock(writeLockPath, false)
		if err != nil {
			logf("write lock error: %v", err)
			return
		}
		defer lk.Release()

		rep, err := syncEng.Sync(ctx)
		if err != nil {
			logf("sync error: %v", err)
			return
		}
		if rep.Pull.SessionsUpdated > 0 || rep.Pull.SessionsDeleted > 0 || rep.Push.SessionsPushed > 0 || len(rep.Pull.Errors) > 0 {
			logf("sync pulled=%d deleted=%d pushed=%d compacted=%v errors=%d (%dms)",
				rep.Pull.SessionsUpdated, rep.Pull.SessionsDeleted, rep.Push.SessionsPushed,
				rep.Push.Compacted, len(rep.Pull.Errors), rep.DurationMs)
		}
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return fmt.Errorf("creating fsnotify watcher: %w", err)
	}
	defer watcher.Close()

	watched := watchDirectories(cfg)
	watchCount := 0
	for _, dir := range watched {
		if err := addWatchTree(watcher, dir, 3); err == nil {
			watchCount++
		}
	}
	logf("daemon started (machine=%s db=%s watched_roots=%d sync=%s)",
		cfg.MachineName, cfg.DBPath, watchCount, cfg.Sync.Backend)

	// Initial catch-up pass on startup.
	runIndex()
	runSync()

	sweepTicker := time.NewTicker(cfg.SweepInterval())
	defer sweepTicker.Stop()

	syncTicker := time.NewTicker(cfg.SyncInterval())
	defer syncTicker.Stop()

	var indexTimer *time.Timer
	var indexC <-chan time.Time
	var pullTimer *time.Timer
	var pullC <-chan time.Time

	debounce := cfg.DebounceDuration()
	syncRoot := ""
	if cfg.Sync.Backend == "folder" && cfg.Sync.FolderPath != "" {
		syncRoot = filepath.Clean(cfg.Sync.FolderPath)
	}

	scheduleIndex := func() {
		if indexTimer == nil {
			indexTimer = time.NewTimer(debounce)
			indexC = indexTimer.C
		} else {
			indexTimer.Reset(debounce)
		}
	}
	schedulePull := func() {
		if syncEng == nil {
			return
		}
		if pullTimer == nil {
			pullTimer = time.NewTimer(debounce)
			pullC = pullTimer.C
		} else {
			pullTimer.Reset(debounce)
		}
	}

	for {
		select {
		case <-ctx.Done():
			logf("daemon stopping")
			return nil

		case ev, ok := <-watcher.Events:
			if !ok {
				return nil
			}
			// If a new directory appeared (e.g. ~/.codex/sessions/2026/12/10), watch it too.
			if ev.Op&fsnotify.Create != 0 {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					_ = watcher.Add(ev.Name)
				}
			}
			if syncRoot != "" && strings.HasPrefix(filepath.Clean(ev.Name), syncRoot) {
				if strings.HasSuffix(ev.Name, ".jsonl.gz") {
					schedulePull()
				}
				continue
			}
			scheduleIndex()

		case werr, ok := <-watcher.Errors:
			if !ok {
				return nil
			}
			logf("watcher error: %v", werr)

		case <-indexC:
			indexC = nil
			indexTimer = nil
			runIndex()

		case <-pullC:
			pullC = nil
			pullTimer = nil
			runSync()

		case <-sweepTicker.C:
			runIndex()

		case <-syncTicker.C:
			runSync()
		}
	}
}

func watchDirectories(cfg config.Config) []string {
	var dirs []string
	home, _ := os.UserHomeDir()
	addIfDir := func(p string) {
		if p == "" {
			return
		}
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			dirs = append(dirs, p)
		}
	}

	if cfg.Index.ClaudeProjectsDir != "" {
		addIfDir(cfg.Index.ClaudeProjectsDir)
	} else if env := os.Getenv("CLAUDE_CONFIG_DIR"); env != "" {
		addIfDir(filepath.Join(env, "projects"))
	} else if home != "" {
		addIfDir(filepath.Join(home, ".claude", "projects"))
	}

	if cfg.Index.CodexHomeDir != "" {
		addIfDir(filepath.Join(cfg.Index.CodexHomeDir, "sessions"))
	} else if env := os.Getenv("CODEX_HOME"); env != "" {
		addIfDir(filepath.Join(env, "sessions"))
	} else if home != "" {
		addIfDir(filepath.Join(home, ".codex", "sessions"))
	}

	if len(cfg.Index.CursorStorePaths) > 0 {
		for _, p := range cfg.Index.CursorStorePaths {
			if info, err := os.Stat(p); err == nil {
				if info.IsDir() {
					dirs = append(dirs, p)
				} else {
					dirs = append(dirs, filepath.Dir(p))
				}
			}
		}
	} else if def := cursortranscript.DefaultStorePath(); def != "" {
		addIfDir(filepath.Dir(def))
	}
	if cfg.Index.CursorProjectsDir != "" {
		addIfDir(cfg.Index.CursorProjectsDir)
	} else if def := cursorcli.DefaultProjectsDir(); def != "" {
		addIfDir(def)
	}

	agyRoots := cfg.Index.AntigravityRoots
	if len(agyRoots) == 0 {
		agyRoots = agytranscript.DefaultRoots()
	}
	for _, r := range agyRoots {
		addIfDir(r)
		addIfDir(filepath.Join(r, "brain"))
	}

	if cfg.Sync.Backend == "folder" && cfg.Sync.FolderPath != "" {
		addIfDir(cfg.Sync.FolderPath)
		addIfDir(filepath.Join(cfg.Sync.FolderPath, "v1", "machines"))
	}
	return dirs
}

func addWatchTree(w *fsnotify.Watcher, root string, maxDepth int) error {
	baseDepth := strings.Count(filepath.Clean(root), string(filepath.Separator))
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		depth := strings.Count(filepath.Clean(p), string(filepath.Separator)) - baseDepth
		if depth > maxDepth {
			return filepath.SkipDir
		}
		_ = w.Add(p)
		return nil
	})
}
