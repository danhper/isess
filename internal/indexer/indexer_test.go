package indexer_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/danhper/isess/internal/config"
	"github.com/danhper/isess/internal/indexer"
	"github.com/danhper/isess/internal/store"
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
		{Agent: "claude", Name: "work", Paths: []string{workRoot}, Sync: boolPtr(false)},
		{Agent: "claude", Name: "personal", Paths: []string{personalRoot}},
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

func TestIndexerMaxAgeDaysAndPersistence(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	claudeRoot := filepath.Join(tmp, "claude")

	writeAtAge := func(sessionID, prompt string, ageDays int) {
		t.Helper()
		p := writeMinimalClaudeTranscript(t, claudeRoot, sessionID, "/work/app", prompt, "ok")
		mod := time.Now().UTC().AddDate(0, 0, -ageDays)
		if ageDays == 0 {
			mod = time.Now().UTC().Add(-10 * time.Second)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}

	writeAtAge("sess-recent", "recent session within week", 5)
	writeAtAge("sess-mid", "mid session within year", 100)
	writeAtAge("sess-ancient", "ancient session beyond year", 400)

	cfg := config.Default()
	cfg.MachineID = "mach-age-test"
	cfg.MachineName = "agebox"
	cfg.DBPath = filepath.Join(tmp, "index.db")
	cfg.Index.Agents = []string{"claude"}
	cfg.Index.Sources = []config.SourceConfig{
		{Agent: "claude", Paths: []string{claudeRoot}},
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// 1. Default max_age_days (365) indexes recent and mid, skips ancient (> 365d).
	rep, err := indexer.Run(ctx, cfg, st, indexer.Options{})
	if err != nil {
		t.Fatalf("indexer.Run default: %v", err)
	}
	if rep.Indexed != 2 || rep.Discovered != 2 {
		t.Fatalf("default 365d: got discovered=%d indexed=%d, want 2 and 2", rep.Discovered, rep.Indexed)
	}
	got, err := st.ListSessions(ctx, store.ListQuery{Limit: 10})
	if err != nil || len(got) != 2 {
		t.Fatalf("ListSessions after default run: len=%d err=%v", len(got), err)
	}

	// 2. Narrower max_age_days (30) only scans recent, and does NOT delete the
	// already-persisted mid session (even on --full).
	cfg.Index.MaxAgeDays = 30
	rep2, err := indexer.Run(ctx, cfg, st, indexer.Options{Full: true})
	if err != nil {
		t.Fatalf("indexer.Run 30d full: %v", err)
	}
	if rep2.Discovered != 1 {
		t.Fatalf("30d full: got discovered=%d, want 1", rep2.Discovered)
	}
	got, err = st.ListSessions(ctx, store.ListQuery{Limit: 10})
	if err != nil || len(got) != 2 {
		t.Fatalf("persisted mid session should remain after tighter max_age_days: len=%d err=%v", len(got), err)
	}

	// 3. Explicit opts.Since overrides cfg.Index.MaxAgeDays (can look further back).
	rep3, err := indexer.Run(ctx, cfg, st, indexer.Options{Since: time.Now().UTC().AddDate(0, 0, -500)})
	if err != nil {
		t.Fatalf("indexer.Run explicit since: %v", err)
	}
	if rep3.Discovered != 3 || rep3.Indexed != 1 {
		t.Fatalf("explicit 500d since: got discovered=%d indexed=%d, want 3 and 1", rep3.Discovered, rep3.Indexed)
	}
	got, err = st.ListSessions(ctx, store.ListQuery{Limit: 10})
	if err != nil || len(got) != 3 {
		t.Fatalf("ListSessions after explicit since: len=%d err=%v", len(got), err)
	}

	// 4. Re-running with default 365d still keeps the persisted ancient session intact.
	cfg.Index.MaxAgeDays = config.DefaultMaxAgeDays
	if _, err := indexer.Run(ctx, cfg, st, indexer.Options{}); err != nil {
		t.Fatalf("indexer.Run 365d after backfill: %v", err)
	}
	hits, err := st.Search(ctx, store.SearchQuery{Query: "ancient session beyond year"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("persisted ancient session must remain searchable: hits=%d err=%v", len(hits), err)
	}

	// 5. max_age_days = -1 disables the limit completely.
	stAll, err := store.Open(filepath.Join(tmp, "index-all.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer stAll.Close()
	cfg.Index.MaxAgeDays = -1
	repAll, err := indexer.Run(ctx, cfg, stAll, indexer.Options{})
	if err != nil {
		t.Fatalf("indexer.Run unlimited: %v", err)
	}
	if repAll.Discovered != 3 || repAll.Indexed != 3 {
		t.Fatalf("max_age_days=-1: got discovered=%d indexed=%d, want 3 and 3", repAll.Discovered, repAll.Indexed)
	}
}

func TestIndexerExcludeMatching(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "claude")
	const keepID = "44444444-4444-4444-4444-444444444444"
	const runID = "55555555-5555-5555-5555-555555555555"
	writeMinimalClaudeTranscript(t, root, keepID, "/home/me/repo", "real work", "done")
	writeMinimalClaudeTranscript(t, root, runID, "/tmp/agent-run-123/repo", "headless run", "done")

	cfg := config.Default()
	cfg.MachineID = "mach-test"
	cfg.MachineName = "testbox"
	cfg.DBPath = filepath.Join(tmp, "index.db")
	cfg.Index.Agents = []string{"claude"}
	cfg.Index.Sources = []config.SourceConfig{{Agent: "claude", Paths: []string{root}}}
	cfg.Index.ExcludeMatching = []string{`^/tmp/agent-run-\d+(/|$)`}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	listIDs := func() map[string]bool {
		t.Helper()
		list, err := st.ListSessions(ctx, store.ListQuery{})
		if err != nil {
			t.Fatal(err)
		}
		ids := map[string]bool{}
		for _, s := range list {
			ids[s.NativeID] = true
		}
		return ids
	}

	rep, err := indexer.Run(ctx, cfg, st, indexer.Options{})
	if err != nil || len(rep.Errors) != 0 {
		t.Fatalf("indexer.Run: %+v err=%v", rep, err)
	}
	if rep.Indexed != 1 || rep.Skipped != 1 {
		t.Fatalf("expected 1 indexed and 1 skipped, got %+v", rep)
	}
	if ids := listIDs(); !ids[keepID] || ids[runID] {
		t.Fatalf("unexpected indexed sessions: %v", ids)
	}

	// Claude sessions are only excluded after parsing; the cursor must still be
	// recorded so an unchanged excluded session is not reparsed every pass.
	if _, ok, err := st.GetCursor(ctx, "claude_code", runID); err != nil || !ok {
		t.Fatalf("expected a cursor for the excluded session, ok=%v err=%v", ok, err)
	}

	// Dropping the rule changes the fingerprint, so the session is picked up
	// by an incremental pass.
	cfg.Index.ExcludeMatching = nil
	rep, err = indexer.Run(ctx, cfg, st, indexer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if ids := listIDs(); !ids[runID] {
		t.Fatalf("expected excluded session to be indexed after removing the rule, got %v (report %+v)", ids, rep)
	}
}
