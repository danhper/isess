// Package daemon implements the background file-watching and periodic
// index/sync runner for isess, plus OS service installation (launchd/systemd).
package daemon

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/indexer"
	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/store"
	isync "github.com/danhper/isess/internal/sync"
	"github.com/ironpark/fswatch"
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

	logger := log.New(logOut, "", 0)
	logf := func(format string, args ...any) {
		logger.Printf("%s [isess] "+format, append([]any{time.Now().Format(time.RFC3339)}, args...)...)
	}

	if err := enableDatalessMaterialization(); err != nil {
		logf("warning: could not enable dataless file materialization: %v", err)
	}

	profiling := startPprof(logf) != ""

	syncEnabled := strings.TrimSpace(cfg.Sync.Backend) != ""
	syncRoot := ""
	if cfg.Sync.Backend == "folder" && cfg.Sync.FolderPath != "" {
		syncRoot = filepath.Clean(cfg.Sync.FolderPath)
	}

	sweepInterval := cmp.Or(cfg.SweepInterval(), 180*time.Second)
	syncInterval := cmp.Or(cfg.SyncInterval(), 180*time.Second)
	debounce := cmp.Or(cfg.DebounceDuration(), 5*time.Second)
	retryCooldown := min(30*time.Second, syncInterval)

	watcher := newWatcher(watchDirectories(cfg), debounce, sweepInterval, logf)
	changes := make(chan fswatch.Batch)
	ready := watcher.Ready()
	var wg sync.WaitGroup
	wg.Go(func() { watcher.Run(ctx, changes) })
	defer wg.Wait()
	<-ready

	var syncEng *isync.Engine
	var lastSyncInitErr string
	var lastSyncInitAttempt time.Time
	ensureSyncEngine := func(forceRetry bool) *isync.Engine {
		if !syncEnabled {
			return nil
		}
		if syncEng != nil {
			return syncEng
		}
		if !forceRetry && !lastSyncInitAttempt.IsZero() && time.Since(lastSyncInitAttempt) < retryCooldown {
			return nil
		}
		lastSyncInitAttempt = time.Now()
		eng, err := isync.NewEngineFromConfig(ctx, cfg, st)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			msg := err.Error()
			if msg != lastSyncInitErr {
				logf("sync engine unavailable (local indexing continues; will retry): %v", err)
				lastSyncInitErr = msg
			}
			return nil
		}
		syncEng = eng
		if lastSyncInitErr != "" {
			logf("sync engine initialized; resuming sync")
			lastSyncInitErr = ""
		}
		return syncEng
	}

	writeLockPath := filepath.Join(dataDir, "write.lock")
	runIndex := func() {
		lk, err := AcquireLock(writeLockPath, false)
		if err != nil {
			logf("write lock error: %v", err)
			return
		}
		defer lk.Release()

		if profiling {
			defer beginPass().end(logf, "index")
		}
		rep, err := indexer.Run(ctx, cfg, st, indexer.Options{})
		if err != nil {
			logf("index error: %v", err)
			return
		}
		if rep.Indexed > 0 || len(rep.Errors) > 0 {
			logf("indexed=%d skipped=%d errors=%d (%dms)", rep.Indexed, rep.Skipped, len(rep.Errors), rep.DurationMs)
		}
	}

	var lastPullErrSig string
	runSync := func(forceRetry bool) {
		eng := ensureSyncEngine(forceRetry)
		if eng == nil {
			return
		}
		lk, err := AcquireLock(writeLockPath, false)
		if err != nil {
			logf("write lock error: %v", err)
			return
		}
		defer lk.Release()

		if profiling {
			defer beginPass().end(logf, "sync")
		}
		rep, err := eng.Sync(ctx)
		if err != nil {
			logf("sync error: %v", err)
			return
		}
		if rep.Pull.SessionsUpdated > 0 || rep.Push.SessionsPushed > 0 || len(rep.Pull.Errors) > 0 {
			logf("sync pulled=%d pushed=%d compacted=%v errors=%d (%dms)",
				rep.Pull.SessionsUpdated, rep.Push.SessionsPushed,
				rep.Push.Compacted, len(rep.Pull.Errors), rep.DurationMs)
		}
		if len(rep.Pull.Errors) == 0 {
			lastPullErrSig = ""
			return
		}
		sig := strings.Join(rep.Pull.Errors, "\n")
		if sig != lastPullErrSig {
			const maxLoggedPullErrors = 5
			shown := min(len(rep.Pull.Errors), maxLoggedPullErrors)
			for _, perr := range rep.Pull.Errors[:shown] {
				logf("sync pull error: %s", perr)
			}
			if extra := len(rep.Pull.Errors) - shown; extra > 0 {
				logf("sync pull error: ... and %d more", extra)
			}
			lastPullErrSig = sig
		}
	}

	encLabel := cfg.Sync.Encryption.Method
	if encLabel == "" {
		encLabel = "none"
	}
	stats := watcher.Stats()
	logf("daemon started (machine=%s db=%s watched_roots=%d watcher=%s sync=%s encryption=%s)",
		cfg.MachineName, cfg.DBPath, stats.Roots, stats.Mode, cfg.Sync.Backend, encLabel)

	// Initial catch-up pass on startup.
	runIndex()
	runSync(true)

	sweepTicker := time.NewTicker(sweepInterval)
	defer sweepTicker.Stop()

	syncTicker := time.NewTicker(syncInterval)
	defer syncTicker.Stop()

	var indexTimer *time.Timer
	var indexC <-chan time.Time
	var pullTimer *time.Timer
	var pullC <-chan time.Time

	scheduleIndex := func() {
		if indexTimer == nil {
			indexTimer = time.NewTimer(debounce)
			indexC = indexTimer.C
		} else {
			indexTimer.Reset(debounce)
		}
	}
	schedulePull := func() {
		if !syncEnabled {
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

		case batch := <-changes:
			index, pull := watchActions(batch, syncRoot)
			if index {
				scheduleIndex()
			}
			if pull {
				schedulePull()
			}

		case <-indexC:
			indexC = nil
			indexTimer = nil
			runIndex()

		case <-pullC:
			pullC = nil
			pullTimer = nil
			runSync(false)

		case <-sweepTicker.C:
			runIndex()

		case <-syncTicker.C:
			runSync(true)
		}
	}
}

func watchDirectories(cfg config.Config) []string {
	var wantAgents map[string]bool
	if len(cfg.Index.Agents) > 0 {
		wantAgents = make(map[string]bool, len(cfg.Index.Agents))
		for _, a := range cfg.Index.Agents {
			if slug, ok := model.ParseAgent(a); ok {
				wantAgents[slug] = true
			}
		}
	}

	var dirs []string
	if sources, err := config.ResolveSources(cfg); err == nil {
		for _, src := range sources {
			if len(wantAgents) > 0 && !wantAgents[src.Agent] {
				continue
			}
			dirs = append(dirs, src.WatchDirs()...)
		}
	}

	if cfg.Sync.Backend == "folder" && cfg.Sync.FolderPath != "" {
		// The watcher also handles a sync root created later by the engine.
		dirs = append(dirs, filepath.Clean(cfg.Sync.FolderPath))
	}
	return dirs
}

// Reach <container>/<hash>/brain/<convID>/.system_generated/logs.
const watchMaxDepth = 5

func shouldSkipWatchDir(name string) bool {
	switch name {
	case "builtin", "bin", "mcp", "plugin_data", "persistent_terminals",
		"steps", "chunks", "scratch", ".user_uploaded", "node_modules", ".git":
		return true
	default:
		return false
	}
}

// Use recursive FSEvents on macOS. A kqueue directory watch also holds an
// open descriptor for every entry, including files we never index.
func newWatcher(dirs []string, poll, sweep time.Duration, logf func(string, ...any)) *fswatch.Watcher {
	roots := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		roots[dir] = true
	}
	w := fswatch.New(fswatch.Options{
		Recursive: true,
		Ignore: fswatch.IgnoreFunc(func(path string, isDir bool) bool {
			if !isDir {
				return false
			}
			if shouldSkipWatchDir(filepath.Base(path)) {
				return true
			}
			// Apply the same limit at startup and when new subtrees appear.
			for range watchMaxDepth {
				path = filepath.Dir(path)
				if roots[path] {
					return false
				}
			}
			return true
		}),
		Poll:  poll,
		Sweep: sweep,
		Logf:  logf,
	})
	w.Add(dirs...)
	return w
}

func watchActions(batch fswatch.Batch, syncRoot string) (index, pull bool) {
	if syncRoot == "" {
		return len(batch.Changes) > 0, false
	}
	for _, ev := range batch.Changes {
		rel, err := filepath.Rel(syncRoot, ev.Path)
		if err != nil || !filepath.IsLocal(rel) {
			index = true
		} else if strings.HasSuffix(rel, ".jsonl.gz") || strings.HasSuffix(rel, ".jsonl.gz.age") {
			pull = true
		}
	}
	return index, pull
}
