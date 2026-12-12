package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/danhper/isess/internal/config"
	"github.com/ironpark/fswatch"
)

func TestWatcherPicksUpMissingRootsAndSkipsUnrelatedTrees(t *testing.T) {
	home := t.TempDir()
	sessions := filepath.Join(home, "sessions")
	syncRoot := filepath.Join(t.TempDir(), "sync")
	cfg := config.Default()
	cfg.Index.Sources = []config.SourceConfig{{Agent: "codex", Paths: []string{home}}}
	cfg.Sync = config.SyncConfig{Backend: "folder", FolderPath: syncRoot}

	w := newWatcher(watchDirectories(cfg), time.Second, time.Hour, t.Logf)
	defer w.Close()
	write := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("test"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	rollout := write(filepath.Join(sessions, "2026", "12", "12", "rollout-session.jsonl"))
	delta := write(filepath.Join(syncRoot, "v1", "machines", "peer", "deltas", "one.jsonl.gz.age"))
	unrelated := write(filepath.Join(home, "plugins", "other.jsonl"))
	ignored := write(filepath.Join(sessions, "node_modules", "other.jsonl"))
	deep := write(filepath.Join(sessions, "1", "2", "3", "4", "5", "6", "other.jsonl"))
	batch, err := w.Sync(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	paths := batch.Paths()
	for _, path := range []string{rollout, delta} {
		if !slices.Contains(paths, path) {
			t.Errorf("missed %s in %v", path, paths)
		}
	}
	for _, path := range []string{unrelated, ignored, deep} {
		if slices.Contains(paths, path) {
			t.Errorf("unexpected change for %s", path)
		}
	}
}

func TestWatchActions(t *testing.T) {
	for _, tt := range []struct {
		name        string
		paths       []string
		index, pull bool
	}{
		{"local", []string{"/sync-sibling/session.jsonl"}, true, false},
		{"sync metadata", []string{"/sync/format.json", "/sync/.tmp-1"}, false, false},
		{"plain delta", []string{"/sync/one.jsonl.gz"}, false, true},
		{"both", []string{"/local/session.jsonl", "/sync/two.jsonl.gz.age"}, true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var batch fswatch.Batch
			for _, path := range tt.paths {
				batch.Changes = append(batch.Changes, fswatch.Event{Path: path})
			}
			index, pull := watchActions(batch, "/sync")
			if index != tt.index || pull != tt.pull {
				t.Fatalf("got index=%t pull=%t, want index=%t pull=%t", index, pull, tt.index, tt.pull)
			}
		})
	}
}
