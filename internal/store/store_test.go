package store

import (
	"context"
	"fmt"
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

func TestStoreFileBranchSortSessionAndMultiRole(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC).UnixMilli()

	// Older session: higher BM25 score for "oauth" (appears in title + multiple messages).
	older := &model.SessionBundle{
		Session: &model.Session{
			ID:           "claude_code:old-oauth",
			Agent:        "claude_code",
			NativeID:     "old-oauth",
			MachineID:    "m1",
			Title:        "OAuth token refresh",
			RepoName:     "org/app",
			GitBranch:    "feat/oauth-refresh",
			StartedAt:    base,
			UpdatedAt:    base + 1000,
			MessageCount: 4,
			FilesTouched: []string{"internal/auth/oauth.go", "internal/store/store.go"},
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "Fix oauth token refresh oauth flow", Timestamp: base},
			{Seq: 2, Role: "tool", ToolName: "Bash", ToolSummary: "go test ./internal/auth (oauth)", Timestamp: base + 300},
			{Seq: 3, Role: "assistant", Content: "Updated oauth retry handling", Timestamp: base + 600},
			{Seq: 4, Role: "user", Content: "Confirm oauth works with PKCE", Timestamp: base + 1000},
		},
	}
	older.Session.ContentHash = model.ComputeHash(older)

	// Newer session: lower BM25 score for "oauth" (only one mention in body, not title).
	newer := &model.SessionBundle{
		Session: &model.Session{
			ID:           "codex:new-misc",
			Agent:        "codex",
			NativeID:     "new-misc",
			MachineID:    "m1",
			Title:        "General cleanup",
			RepoName:     "org/app",
			GitBranch:    "chore/cleanup",
			StartedAt:    base + 50000,
			UpdatedAt:    base + 60000,
			MessageCount: 2,
			FilesTouched: []string{"README.md"},
		},
		Messages: []model.Message{
			{Seq: 1, Role: "user", Content: "Clean up lint warnings across several packages and docs", Timestamp: base + 50000},
			{Seq: 2, Role: "assistant", Content: "Also left a brief note about oauth in the changelog", Timestamp: base + 60000},
		},
	}
	newer.Session.ContentHash = model.ComputeHash(newer)

	for _, b := range []*model.SessionBundle{older, newer} {
		if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
			t.Fatal(err)
		}
	}

	// ListSessions --file and --branch filters (case-insensitive substring).
	listByFile, err := st.ListSessions(ctx, ListQuery{File: "STORE.GO"})
	if err != nil || len(listByFile) != 1 || listByFile[0].ID != "claude_code:old-oauth" {
		t.Fatalf("ListSessions(file=STORE.GO): %+v err=%v", listByFile, err)
	}
	listByBranch, err := st.ListSessions(ctx, ListQuery{Branch: "CLEANUP"})
	if err != nil || len(listByBranch) != 1 || listByBranch[0].ID != "codex:new-misc" {
		t.Fatalf("ListSessions(branch=CLEANUP): %+v err=%v", listByBranch, err)
	}

	// Search --file and --branch filters.
	hits, err := st.Search(ctx, SearchQuery{Query: "oauth", File: "readme.md"})
	if err != nil || len(hits) != 1 || hits[0].Session.ID != "codex:new-misc" {
		t.Fatalf("Search(file=readme.md): %+v err=%v", hits, err)
	}
	hits, err = st.Search(ctx, SearchQuery{Query: "oauth", Branch: "feat/oauth"})
	if err != nil || len(hits) != 1 || hits[0].Session.ID != "claude_code:old-oauth" {
		t.Fatalf("Search(branch=feat/oauth): %+v err=%v", hits, err)
	}

	// Search --sort relevance vs recent across sessions.
	relHits, err := st.Search(ctx, SearchQuery{Query: "oauth", Sort: SortRelevance})
	if err != nil || len(relHits) != 2 || relHits[0].Session.ID != "claude_code:old-oauth" {
		t.Fatalf("Search(sort=relevance): expected old-oauth first, got %+v err=%v", relHits, err)
	}
	recHits, err := st.Search(ctx, SearchQuery{Query: "oauth", Sort: SortRecent})
	if err != nil || len(recHits) != 2 || recHits[0].Session.ID != "codex:new-misc" {
		t.Fatalf("Search(sort=recent): expected new-misc first, got %+v err=%v", recHits, err)
	}
	if _, err := st.Search(ctx, SearchQuery{Query: "oauth", Sort: "bogus"}); err == nil {
		t.Fatalf("expected error for invalid --sort")
	}

	// Search --session returns ALL matching messages (not collapsed to 1) via prefix lookup.
	sessHits, err := st.Search(ctx, SearchQuery{Query: "oauth", Session: "old-oa"})
	if err != nil {
		t.Fatalf("Search(session=old-oa): %v", err)
	}
	if len(sessHits) != 4 {
		t.Fatalf("expected 4 matching messages in session, got %d: %+v", len(sessHits), sessHits)
	}
	for _, h := range sessHits {
		if h.HitCount != 4 || h.Session.ID != "claude_code:old-oauth" {
			t.Fatalf("unexpected hit metadata: %+v", h)
		}
	}

	// Within --session, --sort recent orders by seq DESC.
	sessRecent, err := st.Search(ctx, SearchQuery{Query: "oauth", Session: "old-oauth", Sort: SortRecent})
	if err != nil || len(sessRecent) != 4 {
		t.Fatalf("Search(session, sort=recent): %+v err=%v", sessRecent, err)
	}
	if sessRecent[0].MatchSeq != 4 || sessRecent[1].MatchSeq != 3 || sessRecent[2].MatchSeq != 2 || sessRecent[3].MatchSeq != 1 {
		t.Fatalf("expected seq 4,3,2,1 with --session --sort recent, got %d,%d,%d,%d",
			sessRecent[0].MatchSeq, sessRecent[1].MatchSeq, sessRecent[2].MatchSeq, sessRecent[3].MatchSeq)
	}

	// Multi-role filtering in Search.
	roleHits, err := st.Search(ctx, SearchQuery{Query: "oauth", Session: "old-oauth", Role: "user,assistant", Sort: SortRecent})
	if err != nil || len(roleHits) != 3 {
		t.Fatalf("Search(role=user,assistant): expected 3 hits, got %d (%+v) err=%v", len(roleHits), roleHits, err)
	}
	for _, h := range roleHits {
		if h.MatchRole == "tool" {
			t.Fatalf("did not expect tool role in user,assistant filter: %+v", h)
		}
	}
	if _, err := st.Search(ctx, SearchQuery{Query: "oauth", Role: "invalid"}); err == nil {
		t.Fatalf("expected error for unknown role")
	}
}

// syncedBundle builds a remote session copy whose messages are timestamped
// one second apart starting at first; updatedAt is the stored UpdatedAt, which
// older isess versions inflated with the source file mtime.
func syncedBundle(nMsgs int, first, updatedAt int64) *model.SessionBundle {
	b := &model.SessionBundle{Session: &model.Session{
		ID: "claude_code:drift", Agent: "claude_code", NativeID: "drift", MachineID: "mach-b",
		StartedAt: first, UpdatedAt: updatedAt, MessageCount: nMsgs,
	}}
	for i := range nMsgs {
		b.Messages = append(b.Messages, model.Message{
			Seq: i + 1, Role: "user", Content: fmt.Sprintf("message %d", i+1), Timestamp: first + int64(i)*1000,
		})
	}
	b.Session.ContentHash = model.ComputeHash(b)
	return b
}

func TestStoreRemoteUpsertReplacesMtimeInflatedCopy(t *testing.T) {
	ctx := context.Background()
	first := time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC).UnixMilli()
	inflated := time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC).UnixMilli()

	stale := syncedBundle(3, first, inflated)       // old isess: mtime bump stuck
	corrected := syncedBundle(3, first, first+2000) // same messages, recomputed
	grown := syncedBundle(4, first, first+3000)     // later activity, still below the inflated value
	for _, tc := range []struct {
		name  string
		order []*model.SessionBundle
		want  *model.SessionBundle
	}{
		{"corrected after stale", []*model.SessionBundle{stale, corrected}, corrected},
		{"stale after corrected", []*model.SessionBundle{corrected, stale}, corrected},
		{"grown after stale", []*model.SessionBundle{stale, grown}, grown},
		{"stale after grown", []*model.SessionBundle{grown, stale}, grown},
		{"corrected after grown", []*model.SessionBundle{grown, corrected}, grown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := Open(filepath.Join(t.TempDir(), "index.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			for _, b := range tc.order {
				cp := *b.Session
				if _, err := st.UpsertSession(ctx, &model.SessionBundle{Session: &cp, Messages: b.Messages}, false, false); err != nil {
					t.Fatal(err)
				}
			}
			gotBundle, err := st.GetSessionBundle(ctx, "claude_code:drift")
			if err != nil {
				t.Fatal(err)
			}
			got := gotBundle.Session
			if got.ContentHash != tc.want.Session.ContentHash || got.UpdatedAt != tc.want.Session.UpdatedAt ||
				got.MessageCount != len(tc.want.Messages) {
				t.Fatalf("kept updated_at=%s msgs=%d, want updated_at=%s msgs=%d",
					time.UnixMilli(got.UpdatedAt).UTC(), got.MessageCount,
					time.UnixMilli(tc.want.Session.UpdatedAt).UTC(), len(tc.want.Messages))
			}
		})
	}
}
