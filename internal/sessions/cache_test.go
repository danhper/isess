package sessions_test

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/sessions"
	"github.com/klauspost/compress/zstd"
)

func discoverIDs(t *testing.T, opts sessions.DiscoverOptions) []string {
	t.Helper()
	found, warns := sessions.DiscoverAll(opts)
	if len(warns) != 0 {
		t.Fatalf("DiscoverAll: warns=%v", warns)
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

func TestCursorStoreCacheWithAdvancingAndWideningSince(t *testing.T) {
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

	tOld := time.Date(2025, 1, 10, 12, 0, 0, 0, time.UTC)
	tMid := time.Date(2026, 6, 10, 12, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	addComposer := func(id string, ts time.Time) {
		mustExec(`INSERT INTO cursorDiskKV VALUES (?, ?)`, "composerData:"+id,
			[]byte(`{"composerId":"`+id+`","lastUpdatedAt":`+strconv.FormatInt(ts.UnixMilli(), 10)+`}`))
		mustExec(`INSERT INTO cursorDiskKV VALUES (?, ?)`, "bubbleId:"+id+":b1",
			[]byte(`{"type":1,"text":"hello `+id+`"}`))
	}
	addComposer("comp-old", tOld)
	addComposer("comp-mid", tMid)
	addComposer("comp-new", tNew)

	// Keep file mtime newer than all cutoffs.
	fileMod := tNew.Add(time.Hour)
	if err := os.Chtimes(vscdb, fileMod, fileMod); err != nil {
		t.Fatal(err)
	}

	baseOpts := sessions.DiscoverOptions{Agents: []string{model.AgentCursor}, CursorStorePaths: []string{vscdb}}

	// 1. Initial discovery with cutoff before tMid returns mid and new.
	o1 := baseOpts
	o1.Since = tMid.Add(-time.Hour)
	if ids := discoverIDs(t, o1); len(ids) != 2 || ids[0] != "comp-mid" || ids[1] != "comp-new" {
		t.Fatalf("o1 ids = %v, want [comp-mid comp-new]", ids)
	}

	// 2. Advancing Since past tMid filters from cache without missing comp-new.
	o2 := baseOpts
	o2.Since = tMid.Add(time.Hour)
	if ids := discoverIDs(t, o2); len(ids) != 1 || ids[0] != "comp-new" {
		t.Fatalf("o2 ids = %v, want [comp-new]", ids)
	}

	// 3. Widening Since earlier than cached cutoff re-reads store and includes comp-old.
	o3 := baseOpts
	o3.Since = tOld.Add(-time.Hour)
	if ids := discoverIDs(t, o3); len(ids) != 3 || ids[0] != "comp-old" || ids[1] != "comp-mid" || ids[2] != "comp-new" {
		t.Fatalf("o3 ids = %v, want [comp-old comp-mid comp-new]", ids)
	}

	// 4. Zero Since (no limit) also returns all three.
	if ids := discoverIDs(t, baseOpts); len(ids) != 3 {
		t.Fatalf("zero since ids = %v, want 3 composers", ids)
	}
}
