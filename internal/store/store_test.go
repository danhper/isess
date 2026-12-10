package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/isess/internal/model"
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
			WorkspacePath: "/Users/daniel/workspace/isess",
			RepoName:      "danhper/isess",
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

func TestStoreAccountFiltersAndNoSync(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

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

	// ListDirtyLocalSessions should exclude NoSync work session and include personal.
	dirty, err := st.ListDirtyLocalSessions(ctx, "mach-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(dirty) != 1 || dirty[0].Session.ID != "claude_code:pers-1" {
		t.Fatalf("expected only personal session in dirty list, got %+v", dirty)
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

func TestStoreSearchesFullToolInput(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	// The interesting part of the command sits far past the 180-byte summary cut.
	input := []byte(`{"command":"S=/tmp/` + strings.Repeat("x", 300) + `; git config --global user.email ghostauthor@example"}`)
	summary := model.SummarizeToolCall("Bash", input, "", "")
	if strings.Contains(summary, "ghostauthor") {
		t.Fatalf("test setup: summary unexpectedly holds the tail: %q", summary)
	}
	now := time.Date(2026, 12, 10, 13, 6, 0, 0, time.UTC).UnixMilli()
	b := &model.SessionBundle{
		V:         model.BundleVersion,
		Op:        model.OpUpsert,
		SessionID: "claude_code:tool-input",
		Session: &model.Session{
			ID: "claude_code:tool-input", Agent: "claude_code", NativeID: "tool-input",
			MachineID: "mach-a", StartedAt: now, UpdatedAt: now, MessageCount: 1,
		},
		Messages: []model.Message{{
			Seq: 1, Role: "tool", ToolName: "Bash", ToolSummary: summary,
			ToolInput: model.ToolInputText(input), ToolOutput: "line1\nline2\nline3\nline4\nline5 deepoutputmarker",
			Timestamp: now,
		}},
	}
	b.Session.ContentHash = model.ComputeHash(b)
	if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}

	hits, err := st.Search(ctx, SearchQuery{Query: "ghostauthor"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit on text past the summary cut, got %d", len(hits))
	}
	if hits, err := st.Search(ctx, SearchQuery{Query: "deepoutputmarker"}); err != nil || len(hits) != 1 {
		t.Fatalf("expected 1 hit on tool output past the summary's 4 lines, got %d (err=%v)", len(hits), err)
	}
	msgs, err := st.GetMessages(ctx, "claude_code:tool-input")
	if err != nil || len(msgs) != 1 || !strings.Contains(msgs[0].ToolInput, "ghostauthor") ||
		!strings.Contains(msgs[0].ToolOutput, "deepoutputmarker") {
		t.Fatalf("GetMessages did not round-trip ToolInput/ToolOutput: %+v err=%v", msgs, err)
	}
}

func TestOpenAddsToolInputToVersion1Database(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "index.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE messages (id INTEGER PRIMARY KEY, session_id TEXT NOT NULL, seq INTEGER NOT NULL, role TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '', thinking TEXT NOT NULL DEFAULT '', tool_name TEXT NOT NULL DEFAULT '',
			tool_verb TEXT NOT NULL DEFAULT '', tool_summary TEXT NOT NULL DEFAULT '', model TEXT NOT NULL DEFAULT '',
			timestamp INTEGER NOT NULL DEFAULT 0, input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
			UNIQUE(session_id, seq))`,
		`CREATE TABLE ingest_cursors (collector TEXT NOT NULL, source_key TEXT NOT NULL, fingerprint TEXT NOT NULL,
			updated_at INTEGER NOT NULL, PRIMARY KEY (collector, source_key))`,
		`INSERT INTO ingest_cursors VALUES ('claude', 'a.jsonl', 'fp', 1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("seeding v1 db: %v", err)
		}
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open v1 db: %v", err)
	}
	defer st.Close()
	// Upgrading must not force a full reparse: tool input is opt-in.
	if fp, ok, err := st.GetCursor(ctx, "claude", "a.jsonl"); err != nil || !ok || fp != "fp" {
		t.Fatalf("cursor changed by upgrade: fp=%q ok=%v err=%v", fp, ok, err)
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('messages') WHERE name IN ('tool_input', 'tool_output')`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("tool text columns missing after upgrade: n=%d err=%v", n, err)
	}
}
