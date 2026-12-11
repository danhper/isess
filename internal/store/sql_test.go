package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/danhper/isess/internal/model"
)

func seedSQLTestDB(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "index.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC).UnixMilli()
	bundles := []*model.SessionBundle{
		{
			Session: &model.Session{
				ID:           "claude_code:s1",
				Agent:        "claude_code",
				Account:      "work",
				NativeID:     "s1",
				MachineID:    "m1",
				MachineName:  "devbox",
				Title:        "Migrate Postgres and Redis",
				RepoName:     "org/backend",
				GitBranch:    "feat/redis-cache",
				Model:        "claude-opus",
				StartedAt:    now - 60000,
				UpdatedAt:    now - 30000,
				MessageCount: 2,
				FilesTouched: []string{"internal/cache/redis.go", "migrations/001.sql"},
			},
			Messages: []model.Message{
				{Seq: 1, Role: "user", Content: "Let's configure Redis caching first", Timestamp: now - 60000},
				{Seq: 2, Role: "assistant", Content: "Done, now migrating Postgres schema", ToolOutput: strings.Repeat("α", 40), Timestamp: now - 30000},
			},
		},
		{
			Session: &model.Session{
				ID:           "codex:s2",
				Agent:        "codex",
				NativeID:     "s2",
				MachineID:    "m1",
				MachineName:  "devbox",
				Title:        "Only Redis tweaks",
				RepoName:     "org/frontend",
				GitBranch:    "main",
				Model:        "gpt-5",
				StartedAt:    now - 10000,
				UpdatedAt:    now,
				MessageCount: 1,
				FilesTouched: []string{"web/app.ts"},
			},
			Messages: []model.Message{
				{Seq: 1, Role: "user", Content: "Check Redis timeout setting", Timestamp: now},
			},
		},
	}
	for _, b := range bundles {
		b.Session.ContentHash = model.ComputeHash(b)
		if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
			t.Fatalf("UpsertSession(%s): %v", b.Session.ID, err)
		}
	}
	return dbPath
}

func TestOpenReadOnlyMissingDB(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.db")
	if _, err := OpenReadOnly(missing); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected missing DB error, got: %v", err)
	}
}

func TestQuerySQLReadOnlyAndFeatures(t *testing.T) {
	ctx := context.Background()
	dbPath := seedSQLTestDB(t)

	st, err := OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer st.Close()

	// Cross-message AND within a single session using CTE + INTERSECT on FTS5.
	res, err := st.QuerySQL(ctx, `
		WITH both_terms AS (
			SELECT session_id FROM messages_fts WHERE messages_fts MATCH 'Redis'
			INTERSECT
			SELECT session_id FROM messages_fts WHERE messages_fts MATCH 'Postgres'
		)
		SELECT s.id, s.git_branch
		FROM sessions s
		JOIN both_terms b ON b.session_id = s.id
	`, SQLOptions{MaxRows: 10, MaxCellChars: 100})
	if err != nil {
		t.Fatalf("QuerySQL CTE INTERSECT: %v", err)
	}
	if res.RowCount != 1 || len(res.Columns) != 2 || res.Rows[0][0] != "claude_code:s1" || res.Rows[0][1] != "feat/redis-cache" {
		t.Fatalf("unexpected CTE result: %+v", res)
	}
	if res.Truncated || res.CellsTruncated != 0 {
		t.Fatalf("did not expect truncation: %+v", res)
	}

	// json_each over files_touched.
	res, err = st.QuerySQL(ctx, `
		SELECT s.id FROM sessions s
		WHERE EXISTS (SELECT 1 FROM json_each(s.files_touched) WHERE value LIKE '%redis.go%')
	`, SQLOptions{})
	if err != nil || res.RowCount != 1 || res.Rows[0][0] != "claude_code:s1" {
		t.Fatalf("json_each query: res=%+v err=%v", res, err)
	}

	// Read-only PRAGMA table_info works.
	res, err = st.QuerySQL(ctx, `PRAGMA table_info(sessions)`, SQLOptions{})
	if err != nil || res.RowCount == 0 {
		t.Fatalf("PRAGMA table_info failed: res=%+v err=%v", res, err)
	}

	// Verify messages timestamp and partial tool_name indexes exist and are used.
	res, err = st.QuerySQL(ctx, `EXPLAIN QUERY PLAN SELECT session_id, seq FROM messages ORDER BY timestamp DESC LIMIT 5`, SQLOptions{})
	if err != nil || res.RowCount == 0 || !strings.Contains(strings.ToLower(res.Rows[0][3].(string)), "idx_messages_timestamp") {
		t.Fatalf("expected idx_messages_timestamp in query plan: res=%+v err=%v", res, err)
	}
	res, err = st.QuerySQL(ctx, `EXPLAIN QUERY PLAN SELECT session_id, seq FROM messages WHERE tool_name = 'Bash' ORDER BY timestamp DESC LIMIT 5`, SQLOptions{})
	if err != nil || res.RowCount == 0 || !strings.Contains(strings.ToLower(res.Rows[0][3].(string)), "idx_messages_tool_name") {
		t.Fatalf("expected idx_messages_tool_name in query plan: res=%+v err=%v", res, err)
	}

	// Empty result returns non-nil empty slice.
	res, err = st.QuerySQL(ctx, `SELECT id FROM sessions WHERE id = 'nope'`, SQLOptions{})
	if err != nil || res.RowCount != 0 || res.Rows == nil {
		t.Fatalf("unexpected empty result: %+v err=%v", res, err)
	}

	// Row capping sets Truncated only when additional rows exist.
	res, err = st.QuerySQL(ctx, `SELECT id FROM sessions ORDER BY id`, SQLOptions{MaxRows: 2})
	if err != nil || res.RowCount != 2 || res.Truncated {
		t.Fatalf("exact boundary MaxRows=2 should not truncate: %+v err=%v", res, err)
	}
	res, err = st.QuerySQL(ctx, `SELECT id FROM sessions ORDER BY id`, SQLOptions{MaxRows: 1})
	if err != nil || res.RowCount != 1 || !res.Truncated {
		t.Fatalf("MaxRows=1 should truncate: %+v err=%v", res, err)
	}

	// UTF-8 rune-safe cell truncation.
	res, err = st.QuerySQL(ctx, `SELECT tool_output FROM messages WHERE session_id = 'claude_code:s1' AND seq = 2`, SQLOptions{MaxCellChars: 10})
	if err != nil || res.RowCount != 1 || res.CellsTruncated != 1 {
		t.Fatalf("expected cell truncation: %+v err=%v", res, err)
	}
	gotCell, _ := res.Rows[0][0].(string)
	if gotCell != strings.Repeat("α", 10)+"…" {
		t.Fatalf("unexpected truncated UTF-8 cell: %q", gotCell)
	}
}

func TestQuerySQLRejectsWritesAndMultiStatements(t *testing.T) {
	ctx := context.Background()
	dbPath := seedSQLTestDB(t)

	st, err := OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer st.Close()

	blocked := []string{
		"",
		"   -- just a comment",
		"DELETE FROM sessions",
		"/* sneaky */ DELETE FROM sessions",
		"UPDATE sessions SET title = 'x'",
		"INSERT INTO sessions(id, agent, native_id, machine_id, content_hash) VALUES ('x','codex','x','m','h')",
		"DROP TABLE sessions",
		"CREATE TABLE evil (id INT)",
		"ALTER TABLE sessions ADD COLUMN evil TEXT",
		"ATTACH DATABASE ':memory:' AS aux",
		"PRAGMA query_only = OFF",
		"PRAGMA query_only(0)",
		"SELECT 1; DELETE FROM sessions",
		"SELECT 1; SELECT 2",
	}
	for _, q := range blocked {
		if _, err := st.QuerySQL(ctx, q, SQLOptions{}); err == nil {
			t.Errorf("expected query %q to be rejected", q)
		}
	}

	// Semicolon inside a string literal and trailing semicolon are allowed.
	res, err := st.QuerySQL(ctx, "SELECT 'a;b' AS s;", SQLOptions{})
	if err != nil || res.RowCount != 1 || res.Rows[0][0] != "a;b" {
		t.Fatalf("semicolon in literal/trailing failed: res=%+v err=%v", res, err)
	}

	// Verify DB was not modified.
	res, err = st.QuerySQL(ctx, "SELECT COUNT(*) FROM sessions", SQLOptions{})
	if err != nil || res.Rows[0][0] != int64(2) {
		t.Fatalf("expected 2 intact sessions, got %+v err=%v", res, err)
	}
}

func TestSchemaDoc(t *testing.T) {
	doc := SchemaDoc()
	for _, want := range []string{
		"CREATE TABLE sessions",
		"CREATE TABLE messages",
		"CREATE VIRTUAL TABLE messages_fts",
		"Unix milliseconds",
		"json_each",
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("expected %q in SchemaDoc():\n%s", want, doc)
		}
	}
}
