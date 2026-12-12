package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/danhper/isess/internal/model"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func upsertTestSession(t *testing.T, st *Store, id string, updatedAt int64, contents ...string) {
	t.Helper()
	b := &model.SessionBundle{Session: &model.Session{
		ID: "claude_code:" + id, Agent: "claude_code", NativeID: id, MachineID: "m",
		Title: "session " + id, UpdatedAt: updatedAt,
	}}
	for i, c := range contents {
		role := "assistant"
		if i == 0 {
			role = "user"
		}
		b.Messages = append(b.Messages, model.Message{Seq: i + 1, Role: role, Content: c})
	}
	b.Session.ContentHash = model.ComputeHash(b)
	if _, err := st.UpsertSession(context.Background(), b, true, false); err != nil {
		t.Fatalf("UpsertSession(%s): %v", id, err)
	}
}

func msTime(ms int64) time.Time { return time.UnixMilli(ms) }

func hitIDs(hits []SearchHit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.Session.ID + "/" + h.MatchMode
	}
	return out
}

func TestSearchMatchesTermsSpreadAcrossMessages(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	// "one": both terms in one message. "spread": in different messages.
	// "partial": only one of the terms.
	upsertTestSession(t, st, "one", 100, "please wipe the dropbox folder")
	upsertTestSession(t, st, "spread", 300, "set up the dropbox folder", "unrelated", "now wipe everything")
	upsertTestSession(t, st, "partial", 200, "dropbox only here")

	hits, err := st.Search(ctx, SearchQuery{Query: "wipe dropbox"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	want := []string{"claude_code:one/message", "claude_code:spread/session"}
	if got := hitIDs(hits); !reflect.DeepEqual(got, want) {
		t.Fatalf("hits = %v, want %v", got, want)
	}
	if hits[1].HitCount != 2 || hits[1].Snippet == "" {
		t.Fatalf("spread hit = %+v, want 2 hits and a snippet", hits[1])
	}

	// Sorting by recency interleaves both kinds of hits.
	hits, err = st.Search(ctx, SearchQuery{Query: "wipe dropbox", Sort: SortRecent})
	if err != nil {
		t.Fatalf("Search recent: %v", err)
	}
	want = []string{"claude_code:spread/session", "claude_code:one/message"}
	if got := hitIDs(hits); !reflect.DeepEqual(got, want) {
		t.Fatalf("recent hits = %v, want %v", got, want)
	}

	// Session-level hits respect filters and the limit.
	hits, err = st.Search(ctx, SearchQuery{Query: "wipe dropbox", Limit: 1})
	if err != nil {
		t.Fatalf("Search limit: %v", err)
	}
	if got := hitIDs(hits); !reflect.DeepEqual(got, []string{"claude_code:one/message"}) {
		t.Fatalf("limited hits = %v", got)
	}
	hits, err = st.Search(ctx, SearchQuery{Query: "wipe dropbox", Since: msTime(250)})
	if err != nil {
		t.Fatalf("Search since: %v", err)
	}
	if got := hitIDs(hits); !reflect.DeepEqual(got, []string{"claude_code:spread/session"}) {
		t.Fatalf("filtered hits = %v", got)
	}

	// FTS5 syntax skips the session-level pass.
	hits, err = st.Search(ctx, SearchQuery{Query: "wipe AND dropbox"})
	if err != nil {
		t.Fatalf("Search AND: %v", err)
	}
	if got := hitIDs(hits); !reflect.DeepEqual(got, []string{"claude_code:one/message"}) {
		t.Fatalf("AND hits = %v", got)
	}
}

func TestSearchFallsBackToAnyTermByPrefix(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	upsertTestSession(t, st, "a", 100, "the migration finished")
	upsertTestSession(t, st, "b", 200, "nothing relevant")

	hits, err := st.Search(ctx, SearchQuery{Query: "migrat nonexistentword"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got := hitIDs(hits); !reflect.DeepEqual(got, []string{"claude_code:a/any_term"}) {
		t.Fatalf("hits = %v", got)
	}

	// Within one session too.
	hits, err = st.Search(ctx, SearchQuery{Query: "migrat nonexistentword", Session: "a"})
	if err != nil {
		t.Fatalf("Search session: %v", err)
	}
	if len(hits) != 1 || hits[0].MatchMode != MatchAnyTerm || hits[0].MatchSeq != 1 {
		t.Fatalf("session hits = %+v", hits)
	}

	hits, err = st.Search(ctx, SearchQuery{Query: "zzzz yyyy"})
	if err != nil || len(hits) != 0 {
		t.Fatalf("Search no match: hits=%v err=%v", hits, err)
	}
}

func TestSearchStemsWords(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	upsertTestSession(t, st, "a", 100, "I wiped the folder and it was failing")

	for _, q := range []string{"wipe", "wiping", "fails", "failed folders"} {
		hits, err := st.Search(ctx, SearchQuery{Query: q})
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		if got := hitIDs(hits); !reflect.DeepEqual(got, []string{"claude_code:a/message"}) {
			t.Fatalf("Search(%q) = %v", q, got)
		}
	}
}

func TestSearchSessionSortSeqAndRanges(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	upsertTestSession(t, st, "other", 50, "deploy deploy deploy")
	upsertTestSession(t, st, "a", 100, "deploy once", "nothing", "deploy deploy twice", "deploy")
	upsertTestSession(t, st, "later", 200, "deploy here too")

	hits, err := st.Search(ctx, SearchQuery{Query: "deploy", Session: "a", Sort: SortSeq})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	var seqs []int
	for _, h := range hits {
		seqs = append(seqs, h.MatchSeq)
		if h.Session.ID != "claude_code:a" || h.HitCount != 3 {
			t.Fatalf("hit = %+v", h)
		}
	}
	if !reflect.DeepEqual(seqs, []int{1, 3, 4}) {
		t.Fatalf("seqs = %v, want [1 3 4]", seqs)
	}

	if _, err := st.Search(ctx, SearchQuery{Query: "deploy", Sort: SortSeq}); err == nil {
		t.Fatal("expected sort seq without a session to fail")
	}

	msgs, err := st.GetMessageRange(ctx, "claude_code:a", 2, 3)
	if err != nil {
		t.Fatalf("GetMessageRange: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Seq != 2 || msgs[1].Seq != 3 {
		t.Fatalf("range = %+v", msgs)
	}
}

func TestSearchFindsEmptySessionsByTitle(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	b := &model.SessionBundle{Session: &model.Session{
		ID: "claude_code:empty", Agent: "claude_code", NativeID: "empty", MachineID: "m",
		Title: "Quarterly planning notes", UpdatedAt: 10,
	}}
	b.Session.ContentHash = model.ComputeHash(b)
	if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	upsertTestSession(t, st, "after", 20, "planning ahead")

	hits, err := st.Search(ctx, SearchQuery{Query: "quarterly"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got := hitIDs(hits); !reflect.DeepEqual(got, []string{"claude_code:empty/message"}) {
		t.Fatalf("hits = %v", got)
	}
	hits, err = st.Search(ctx, SearchQuery{Query: "planning", Session: "empty"})
	if err != nil || len(hits) != 1 {
		t.Fatalf("session search: hits=%v err=%v", hits, err)
	}
}

func TestOpenMigratesOldFTSTable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "index.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	upsertTestSession(t, st, "a", 100, "unrelated", "we wiped the dropbox folder")
	upsertTestSession(t, st, "b", 200, "dropbox", "wipe")
	st.Close()

	// Recreate the pre-stemming table, with automatic rowids, as older
	// versions wrote it.
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	for _, stmt := range []string{
		`CREATE VIRTUAL TABLE old_fts USING fts5(session_id UNINDEXED, seq UNINDEXED, role UNINDEXED, title, workspace, content, tool_summary, tokenize = 'unicode61 remove_diacritics 2')`,
		`INSERT INTO old_fts (session_id, seq, role, title, workspace, content, tool_summary) SELECT session_id, seq, role, title, workspace, content, tool_summary FROM messages_fts ORDER BY rowid DESC`,
		`DROP TABLE messages_fts`,
		`ALTER TABLE old_fts RENAME TO messages_fts`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	raw.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st.Close()
	var misaligned int
	if err := st.db.QueryRow(`SELECT count(*) FROM messages_fts f LEFT JOIN messages m ON m.id = f.rowid WHERE m.session_id IS NOT f.session_id OR m.seq IS NOT f.seq`).Scan(&misaligned); err != nil {
		t.Fatalf("checking rowids: %v", err)
	}
	if misaligned != 0 {
		t.Fatalf("%d FTS rows not aligned with messages.id", misaligned)
	}
	hits, err := st.Search(ctx, SearchQuery{Query: "wipe dropbox"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	want := []string{"claude_code:a/message", "claude_code:b/session"}
	if got := hitIDs(hits); !reflect.DeepEqual(got, want) {
		t.Fatalf("hits = %v, want %v", got, want)
	}
}

func TestPlainFTSTerms(t *testing.T) {
	cases := []struct {
		in    string
		want  []string
		plain bool
	}{
		{`wipe dropbox`, []string{`"wipe"`, `"dropbox"`}, true},
		{`rm -rf state.vscdb`, []string{`"rm"`, `"-rf"`, `"state.vscdb"`}, true},
		{`"no matches found" glob*`, []string{`"no matches found"`, `"glob"*`}, true},
		{`https://example.com/x`, []string{`"https://example.com/x"`}, true},
		{`wipe OR dropbox`, nil, false},
		{`content:wipe`, nil, false},
		{`(wipe)`, nil, false},
		{`"unbalanced`, nil, false},
		{`NEAR(a b)`, nil, false},
	}
	for _, c := range cases {
		got, plain := plainFTSTerms(c.in)
		if plain != c.plain || (plain && !reflect.DeepEqual(got, c.want)) {
			t.Errorf("plainFTSTerms(%q) = %v, %v; want %v, %v", c.in, got, plain, c.want, c.plain)
		}
	}
	if got := prefixFTSTerms([]string{`"wipe"`, `"go"`, `"a b"`, `"x"*`}); !reflect.DeepEqual(got, []string{`"wipe"*`, `"go"`, `"a b"`, `"x"*`}) {
		t.Errorf("prefixFTSTerms = %v", got)
	}
}

func TestFilterHintsSuggestTheRightFlag(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	b := &model.SessionBundle{Session: &model.Session{
		ID: "claude_code:h", Agent: "claude_code", NativeID: "h", MachineID: "m-1", MachineName: "yona",
		RepoName: "danhper/isess", WorkspacePath: "/home/d/work/scratch", UpdatedAt: 1,
	}, Messages: []model.Message{{Seq: 1, Role: "user", Content: "hello"}}}
	b.Session.ContentHash = model.ComputeHash(b)
	if _, err := st.UpsertSession(ctx, b, true, false); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		repo, machine string
		want          []string
	}{
		{"isess", "yona", nil},
		{"yona", "", []string{`No session has a repo matching "yona". "yona" is a machine: use --machine yona.`}},
		{"scratch", "", []string{`No session has a repo matching "scratch". Some workspace paths match: try --workspace scratch.`}},
		{"", "isess", []string{`No session is from a machine matching "isess". "isess" is a repo: use --repo isess.`}},
		{"nope", "", []string{`No session has a repo matching "nope".`}},
	}
	for _, c := range cases {
		got, err := st.FilterHints(ctx, c.repo, c.machine)
		if err != nil {
			t.Fatalf("FilterHints(%q, %q): %v", c.repo, c.machine, err)
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("FilterHints(%q, %q) = %q, want %q", c.repo, c.machine, got, c.want)
		}
	}
}
