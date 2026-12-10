package sessions_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/sessions"
	"github.com/klauspost/compress/zstd"
)

func discoverIDs(t *testing.T, opts sessions.DiscoverOptions) []string {
	t.Helper()
	opts.NoDefaults = true
	found, warns, err := sessions.DiscoverAll(opts)
	if err != nil || len(warns) != 0 {
		t.Fatalf("DiscoverAll: warns=%v err=%v", warns, err)
	}
	var ids []string
	for _, d := range found {
		ids = append(ids, d.SessionID)
	}
	return ids
}

func writeCodexRollout(t *testing.T, path, id string, mod time.Time) {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	line := `{"timestamp":"2026-12-08T10:00:00Z","type":"session_meta","payload":{"id":"` + id + `","cwd":"/work"}}` + "\n"
	data := enc.EncodeAll([]byte(line), nil)
	enc.Close()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

// The daemon caches Codex rollout headers between passes; a rewritten rollout
// must be re-read, and a removed one must disappear.
func TestCodexHeaderCacheInvalidation(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "12", "08")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "rollout-2026-12-08T10-00-00-a.jsonl.zst")
	t0 := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	writeCodexRollout(t, path, "thread-a", t0)

	opts := sessions.DiscoverOptions{Agents: []string{model.AgentCodex}, CodexHomeDirs: []string{home}}
	for range 2 { // second pass is served from cache
		if ids := discoverIDs(t, opts); len(ids) != 1 || ids[0] != "thread-a" {
			t.Fatalf("ids = %v, want [thread-a]", ids)
		}
	}

	writeCodexRollout(t, path, "thread-b", t0.Add(time.Minute))
	if ids := discoverIDs(t, opts); len(ids) != 1 || ids[0] != "thread-b" {
		t.Fatalf("after rewrite ids = %v, want [thread-b]", ids)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if ids := discoverIDs(t, opts); len(ids) != 0 {
		t.Fatalf("after remove ids = %v, want none", ids)
	}
}

// The daemon caches Cursor state.vscdb discovery between passes; writing a new
// composer must invalidate it.
func TestCursorStoreCacheInvalidation(t *testing.T) {
	vscdb := filepath.Join(t.TempDir(), "state.vscdb")
	db, err := sql.Open("sqlite", vscdb)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`CREATE TABLE cursorDiskKV (key TEXT PRIMARY KEY, value BLOB)`)
	addComposer := func(id string) {
		mustExec(`INSERT INTO cursorDiskKV VALUES (?, ?)`, "composerData:"+id,
			[]byte(`{"composerId":"`+id+`","lastUpdatedAt":1765190400000}`))
		mustExec(`INSERT INTO cursorDiskKV VALUES (?, ?)`, "bubbleId:"+id+":b1",
			[]byte(`{"type":1,"text":"hello `+id+`"}`))
	}
	addComposer("comp-1")

	opts := sessions.DiscoverOptions{Agents: []string{model.AgentCursor}, CursorStorePaths: []string{vscdb}}
	for range 2 { // second pass is served from cache
		if ids := discoverIDs(t, opts); len(ids) != 1 || ids[0] != "comp-1" {
			t.Fatalf("ids = %v, want [comp-1]", ids)
		}
	}

	addComposer("comp-2")
	// Guarantee a different mtime even on coarse-grained filesystems.
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(vscdb, later, later); err != nil {
		t.Fatal(err)
	}
	if ids := discoverIDs(t, opts); len(ids) != 2 {
		t.Fatalf("after insert ids = %v, want 2 composers", ids)
	}
}
