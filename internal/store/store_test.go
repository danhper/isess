package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/danhper/indexed-sessions/internal/model"
)

func TestStoreUpsertSearchAndFilters(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC).UnixMilli()
	b1 := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: "claude_code:sess-1",
		Session: &model.Session{
			ID:            "claude_code:sess-1",
			Agent:         "claude_code",
			NativeID:      "sess-1",
			MachineID:     "mach-a",
			MachineName:   "macbook",
			Title:         "Fix SQLite FTS5 indexing",
			WorkspacePath: "/Users/daniel/workspace/indexed-sessions",
			RepoName:      "danhper/indexed-sessions",
			Model:         "claude-opus",
			StartedAt:     now - 60000,
			UpdatedAt:     now,
			MessageCount:  2,
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "How do we fix hyphenated FTS5 queries like state.vscdb?", Timestamp: now - 60000},
			{Seq: 2, Role: "assistant", Content: "Fallback to quoting FTS5 terms when syntax error occurs.", Thinking: "secret-thought-xyz", Timestamp: now},
		},
	}
	b1.Session.ContentHash = model.ComputeHash(b1)

	changed, err := st.UpsertSession(ctx, b1, true, false)
	if err != nil || !changed {
		t.Fatalf("UpsertSession(1): changed=%v err=%v", changed, err)
	}
	// Second identical upsert should be a no-op.
	changed, err = st.UpsertSession(ctx, b1, true, false)
	if err != nil || changed {
		t.Fatalf("UpsertSession(duplicate): changed=%v err=%v", changed, err)
	}

	// Thinking should not match when indexThinking=false.
	hits, err := st.Search(ctx, SearchQuery{Query: "secret-thought-xyz"})
	if err != nil {
		t.Fatalf("Search thinking: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("expected 0 hits for unindexed thinking, got %d", len(hits))
	}

	// Punctuated query (state.vscdb) should safely fall back to quoted FTS5 terms.
	hits, err = st.Search(ctx, SearchQuery{Query: "state.vscdb", Agent: "claude"})
	if err != nil {
		t.Fatalf("Search state.vscdb: %v", err)
	}
	if len(hits) != 1 || hits[0].Session.ID != "claude_code:sess-1" {
		t.Fatalf("unexpected hits: %+v", hits)
	}

	// Prefix lookup should resolve cleanly.
	got, err := st.GetSessionBundle(ctx, "sess-1")
	if err != nil {
		t.Fatalf("GetSessionBundle: %v", err)
	}
	if len(got.Messages) != 2 || got.Messages[1].Thinking != "secret-thought-xyz" {
		t.Fatalf("unexpected fetched messages: %+v", got.Messages)
	}

	// Dirty local session list & mark pushed.
	dirty, err := st.ListDirtyLocalSessions(ctx, "mach-a")
	if err != nil || len(dirty) != 1 {
		t.Fatalf("ListDirtyLocalSessions: len=%d err=%v", len(dirty), err)
	}
	if err := st.MarkPushed(ctx, map[string]string{b1.Session.ID: b1.Session.ContentHash}); err != nil {
		t.Fatalf("MarkPushed: %v", err)
	}
	dirty, err = st.ListDirtyLocalSessions(ctx, "mach-a")
	if err != nil || len(dirty) != 0 {
		t.Fatalf("ListDirtyLocalSessions after push: len=%d err=%v", len(dirty), err)
	}
}

func TestStoreV1MigrationAndAccountFilters(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v1.db")

	// Simulate an existing schema v1 database without account/sync_enabled columns.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	v1DDL := `
CREATE TABLE schema_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
INSERT INTO schema_meta(key, value) VALUES ('version', '1');
CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	agent TEXT NOT NULL,
	native_id TEXT NOT NULL,
	machine_id TEXT NOT NULL,
	machine_name TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL DEFAULT '',
	workspace_path TEXT NOT NULL DEFAULT '',
	repo_name TEXT NOT NULL DEFAULT '',
	git_branch TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	started_at INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL DEFAULT 0,
	message_count INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens INTEGER NOT NULL DEFAULT 0,
	files_touched TEXT NOT NULL DEFAULT '[]',
	content_hash TEXT NOT NULL,
	source_path TEXT NOT NULL DEFAULT '',
	is_local INTEGER NOT NULL DEFAULT 1
);
INSERT INTO sessions (id, agent, native_id, machine_id, title, updated_at, message_count, content_hash, is_local)
VALUES ('claude_code:legacy-1', 'claude_code', 'legacy-1', 'mach-a', 'Legacy session', 1700000000000, 1, 'hash-legacy', 1);
`
	if _, err := rawDB.Exec(v1DDL); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(v1 migration): %v", err)
	}
	defer st.Close()

	// Legacy session should remain readable with empty account and sync enabled.
	got, err := st.GetSessionBundle(ctx, "legacy-1")
	if err != nil {
		t.Fatalf("GetSessionBundle(legacy-1): %v", err)
	}
	if got.Session.Account != "" || got.Session.NoSync {
		t.Fatalf("unexpected migrated legacy session: %+v", got.Session)
	}

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC).UnixMilli()
	workBundle := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: "claude_code:work-1",
		Session: &model.Session{
			ID:           "claude_code:work-1",
			Agent:        "claude_code",
			Account:      "work",
			NativeID:     "work-1",
			MachineID:    "mach-a",
			Title:        "Work billing task",
			UpdatedAt:    now,
			MessageCount: 1,
			NoSync:       true,
		},
		Messages: []model.Message{{Seq: 1, Role: "user", Content: "billing invoice fix"}},
	}
	workBundle.Session.ContentHash = model.ComputeHash(workBundle)

	personalBundle := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: "claude_code:pers-1",
		Session: &model.Session{
			ID:           "claude_code:pers-1",
			Agent:        "claude_code",
			Account:      "personal",
			NativeID:     "pers-1",
			MachineID:    "mach-a",
			Title:        "Personal billing notes",
			UpdatedAt:    now + 1000,
			MessageCount: 1,
		},
		Messages: []model.Message{{Seq: 1, Role: "user", Content: "billing home budget"}},
	}
	personalBundle.Session.ContentHash = model.ComputeHash(personalBundle)

	if _, err := st.UpsertSession(ctx, workBundle, true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertSession(ctx, personalBundle, true, false); err != nil {
		t.Fatal(err)
	}

	// Search filtered by account (case-insensitive).
	hits, err := st.Search(ctx, SearchQuery{Query: "billing", Account: "Personal"})
	if err != nil || len(hits) != 1 || hits[0].Session.ID != "claude_code:pers-1" {
		t.Fatalf("Search(account=Personal): %+v err=%v", hits, err)
	}

	// ListDirtyLocalSessions should exclude NoSync work session (but include legacy + personal).
	dirty, err := st.ListDirtyLocalSessions(ctx, "mach-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range dirty {
		if b.Session.ID == "claude_code:work-1" {
			t.Fatalf("expected NoSync work-1 to be excluded from dirty list")
		}
	}

	// Stats should report ByAccount counts.
	stats, err := st.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.ByAccount["work"] != 1 || stats.ByAccount["personal"] != 1 {
		t.Fatalf("unexpected Stats.ByAccount: %+v", stats.ByAccount)
	}
}
