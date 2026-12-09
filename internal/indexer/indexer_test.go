package indexer_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/danhper/indexed-sessions/internal/config"
	"github.com/danhper/indexed-sessions/internal/indexer"
	"github.com/danhper/indexed-sessions/internal/store"
)

func boolPtr(b bool) *bool { return &b }

func writeMinimalClaudeTranscript(t *testing.T, claudeRoot, sessionID, cwd, prompt, reply string) string {
	t.Helper()
	projDir := filepath.Join(claudeRoot, "projects", "-tmp-repo")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(projDir, sessionID+".jsonl")
	content := `{"type":"user","uuid":"u1","sessionId":"` + sessionID + `","cwd":"` + cwd + `","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"` + prompt + `"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"` + sessionID + `","cwd":"` + cwd + `","timestamp":"2026-12-08T10:00:05Z","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-5","content":[{"type":"text","text":"` + reply + `"}]}}` + "\n"
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	// Backdate mtime outside the 2-second racy-mtime window so ingest_cursors caches it.
	old := time.Now().Add(-10 * time.Second)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestIndexerMultipleAccountsAndSyncControl(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	workRoot := filepath.Join(tmp, "claude-work")
	personalRoot := filepath.Join(tmp, "claude-personal")
	unusedDefault := filepath.Join(tmp, "claude-default-unused")

	writeMinimalClaudeTranscript(t, workRoot, "11111111-1111-1111-1111-111111111111", "/work/app", "fix billing bug", "fixed billing")
	writeMinimalClaudeTranscript(t, personalRoot, "22222222-2222-2222-2222-222222222222", "/home/side", "build hobby cli", "built cli")
	writeMinimalClaudeTranscript(t, unusedDefault, "33333333-3333-3333-3333-333333333333", "/ignored", "should not be indexed", "nope")

	t.Setenv("CLAUDE_CONFIG_DIR", unusedDefault)

	cfg := config.Default()
	cfg.MachineID = "mach-test"
	cfg.MachineName = "testbox"
	cfg.DBPath = filepath.Join(tmp, "index.db")
	cfg.Index.Agents = []string{"claude"}
	cfg.Index.Sources = []config.SourceConfig{
		{Agent: "claude", Name: "work", Path: workRoot, Sync: boolPtr(false)},
		{Agent: "claude", Name: "personal", Path: personalRoot},
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Index both accounts; unusedDefault must NOT be indexed because [[index.sources]] replaces default.
	rep, err := indexer.Run(ctx, cfg, st, indexer.Options{})
	if err != nil {
		t.Fatalf("indexer.Run: %v", err)
	}
	if rep.Indexed != 2 || len(rep.Errors) != 0 {
		t.Fatalf("expected 2 indexed and 0 errors, got %+v", rep)
	}
	if rep.ByAccount["work"] != 1 || rep.ByAccount["personal"] != 1 {
		t.Fatalf("unexpected ByAccount: %+v", rep.ByAccount)
	}

	// Verify account filtering in store.
	workList, err := st.ListSessions(ctx, store.ListQuery{Account: "work"})
	if err != nil || len(workList) != 1 || workList[0].NativeID != "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("ListSessions(work): %+v err=%v", workList, err)
	}
	if !workList[0].NoSync {
		t.Fatalf("expected work session NoSync=true")
	}

	personalList, err := st.ListSessions(ctx, store.ListQuery{Account: "personal"})
	if err != nil || len(personalList) != 1 || personalList[0].NativeID != "22222222-2222-2222-2222-222222222222" {
		t.Fatalf("ListSessions(personal): %+v err=%v", personalList, err)
	}
	if personalList[0].NoSync {
		t.Fatalf("expected personal session NoSync=false")
	}

	// Only the sync-enabled personal session should be dirty for push.
	dirty, err := st.ListDirtyLocalSessions(ctx, cfg.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirty) != 1 || dirty[0].Session.Account != "personal" {
		t.Fatalf("expected only personal session in dirty list, got %+v", dirty)
	}

	// 2. Re-running incrementally with unchanged config should skip both.
	rep2, err := indexer.Run(ctx, cfg, st, indexer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Indexed != 0 || rep2.Skipped != 2 {
		t.Fatalf("expected 0 indexed and 2 skipped, got %+v", rep2)
	}

	// 3. Toggling sync=true on work should automatically refresh sync_enabled without --full.
	cfg.Index.Sources[0].Sync = boolPtr(true)
	rep3, err := indexer.Run(ctx, cfg, st, indexer.Options{Accounts: []string{"work"}})
	if err != nil {
		t.Fatal(err)
	}
	if rep3.Indexed != 1 {
		t.Fatalf("expected 1 updated session after toggling sync, got %+v", rep3)
	}
	dirty, err = st.ListDirtyLocalSessions(ctx, cfg.MachineID)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirty) != 2 {
		t.Fatalf("expected 2 dirty sessions after enabling sync on work, got %d", len(dirty))
	}
}
