package daemon_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/isess/internal/config"
)

func TestDaemonWatchDescriptorsStayBounded(t *testing.T) {
	countFDs := func() int {
		t.Helper()
		entries, err := os.ReadDir("/dev/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}

	tmp := t.TempDir()
	root := filepath.Join(tmp, "claude")
	staged := filepath.Join(tmp, "staged")
	const batchSize = 256
	for i := range batchSize {
		writeMinimalClaudeTranscript(t, root, fmt.Sprintf("first-%d", i), "first batch")
		writeMinimalClaudeTranscript(t, staged, fmt.Sprintf("second-%d", i), "second batch")
	}

	cfg := config.Default()
	cfg.DBPath = filepath.Join(tmp, "data", "index.db")
	cfg.Index.Sources = []config.SourceConfig{{Agent: "claude", Paths: []string{root}}}
	cfg.Daemon.DebounceSeconds = 1
	cfg.Daemon.SweepIntervalSec = 3600

	before := countFDs()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d := startDaemon(t, ctx, cfg)
	checkBatch := func(n int) {
		t.Helper()
		d.wait(t, 20*time.Second, "batch indexed", func() bool {
			return strings.Count(d.logs.String(), fmt.Sprintf("indexed=%d ", batchSize)) >= n
		})
		// Allow room for SQLite, locks, and the watch root and its ancestors.
		// A kqueue watch on just one of these directories exceeds this bound.
		extra := countFDs() - before
		t.Logf("%d sessions, %d extra descriptors", n*batchSize, extra)
		if extra > 64 {
			t.Errorf("daemon held %d extra descriptors for %d files, want <= 64", extra, n*batchSize)
		}
	}
	checkBatch(1)
	if err := os.Rename(filepath.Join(staged, "projects", "-tmp-repo"), filepath.Join(root, "projects", "-tmp-other")); err != nil {
		t.Fatal(err)
	}
	checkBatch(2)

	cancel()
	select {
	case err := <-d.errCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for daemon shutdown")
	}
}
