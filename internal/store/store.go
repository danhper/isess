// Package store implements the local SQLite + FTS5 database for isess.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/danhper/isess/internal/model"
	_ "modernc.org/sqlite"
)

const sessionColumns = `s.id, s.agent, s.account, s.native_id, s.machine_id, s.machine_name, s.title,
       s.workspace_path, s.repo_name, s.git_branch, s.model, s.started_at,
       s.updated_at, s.message_count, s.input_tokens, s.output_tokens,
       s.cache_read_tokens, s.files_touched, s.content_hash, s.source_path, s.is_local, s.sync_enabled`

// Store wraps the local SQLite database.
type Store struct {
	db       *sql.DB
	path     string
	readOnly bool
}

// Open opens (or creates) the SQLite database at path in WAL mode and ensures
// the schema is migrated.
func Open(path string) (*Store, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("creating db directory: %w", err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite %s: %w", path, err)
	}
	// Single connection pool avoids SQLITE_BUSY within one process while WAL
	// permits concurrent readers from other processes.
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA temp_store = MEMORY;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			db.Close()
			return nil, fmt.Errorf("applying %q: %w", p, err)
		}
	}

	s := &Store{db: db, path: path}
	if err := s.initSchema(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

const schemaDDL = `
CREATE TABLE IF NOT EXISTS sessions (
	id                TEXT PRIMARY KEY,
	agent             TEXT NOT NULL,
	account           TEXT NOT NULL DEFAULT '',
	native_id         TEXT NOT NULL,
	machine_id        TEXT NOT NULL,
	machine_name      TEXT NOT NULL DEFAULT '',
	title             TEXT NOT NULL DEFAULT '',
	workspace_path    TEXT NOT NULL DEFAULT '',
	repo_name         TEXT NOT NULL DEFAULT '',
	git_branch        TEXT NOT NULL DEFAULT '',
	model             TEXT NOT NULL DEFAULT '',
	started_at        INTEGER NOT NULL DEFAULT 0,
	updated_at        INTEGER NOT NULL DEFAULT 0,
	message_count     INTEGER NOT NULL DEFAULT 0,
	input_tokens      INTEGER NOT NULL DEFAULT 0,
	output_tokens     INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens INTEGER NOT NULL DEFAULT 0,
	files_touched     TEXT NOT NULL DEFAULT '[]',
	content_hash      TEXT NOT NULL,
	source_path       TEXT NOT NULL DEFAULT '',
	is_local          INTEGER NOT NULL DEFAULT 1,
	sync_enabled      INTEGER NOT NULL DEFAULT 1
);

CREATE INDEX IF NOT EXISTS idx_sessions_updated ON sessions(updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_agent_updated ON sessions(agent, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_account ON sessions(account, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_repo ON sessions(repo_name, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_sessions_machine ON sessions(machine_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS messages (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id    TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	seq           INTEGER NOT NULL,
	role          TEXT NOT NULL,
	content       TEXT NOT NULL DEFAULT '',
	thinking      TEXT NOT NULL DEFAULT '',
	tool_name     TEXT NOT NULL DEFAULT '',
	tool_verb     TEXT NOT NULL DEFAULT '',
	tool_summary  TEXT NOT NULL DEFAULT '',
	tool_input    TEXT NOT NULL DEFAULT '',
	tool_output   TEXT NOT NULL DEFAULT '',
	model         TEXT NOT NULL DEFAULT '',
	timestamp     INTEGER NOT NULL DEFAULT 0,
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	UNIQUE(session_id, seq)
);

CREATE INDEX IF NOT EXISTS idx_messages_session_seq ON messages(session_id, seq);
CREATE INDEX IF NOT EXISTS idx_messages_timestamp ON messages(timestamp DESC);
CREATE INDEX IF NOT EXISTS idx_messages_tool_name ON messages(tool_name, timestamp DESC);

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	session_id UNINDEXED,
	seq UNINDEXED,
	role UNINDEXED,
	title,
	workspace,
	content,
	tool_summary,
	tokenize = '` + ftsTokenizer + `'
);

CREATE TABLE IF NOT EXISTS ingest_cursors (
	collector   TEXT NOT NULL,
	source_key  TEXT NOT NULL,
	fingerprint TEXT NOT NULL,
	updated_at  INTEGER NOT NULL,
	PRIMARY KEY (collector, source_key)
);

CREATE TABLE IF NOT EXISTS sync_push_state (
	session_id   TEXT PRIMARY KEY,
	content_hash TEXT NOT NULL,
	pushed_at    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS applied_sync_objects (
	object_key TEXT PRIMARY KEY,
	machine_id TEXT NOT NULL,
	applied_at INTEGER NOT NULL
);
`

// ftsTokenizer is the messages_fts tokenizer. porter stems English words, so
// a search for "wipe" also finds "wiped" and "wiping".
const ftsTokenizer = "porter unicode61 remove_diacritics 2"

func (s *Store) initSchema() error {
	if _, err := s.db.Exec(schemaDDL); err != nil {
		return fmt.Errorf("initializing schema: %w", err)
	}
	if err := s.migrateFTSTokenizer(); err != nil {
		return fmt.Errorf("migrating search index tokenizer: %w", err)
	}
	return nil
}

// migrateFTSTokenizer rebuilds messages_fts with ftsTokenizer when the
// existing table was created with an older tokenizer, and sets each row's
// rowid to its messages.id (see UpsertSession). The FTS table stores its own
// copy of the indexed text, so the rebuild copies rows across without
// re-reading the session sources. It runs once, in a single IMMEDIATE
// transaction, so a concurrent process either waits for it or sees the
// migrated table. On a large index this takes about a minute.
func (s *Store) migrateFTSTokenizer() error {
	ctx := context.Background()
	needs := func(q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}) (bool, error) {
		var ddl string
		err := q.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'messages_fts'`).Scan(&ddl)
		if err != nil {
			return false, err
		}
		return !strings.Contains(ddl, ftsTokenizer), nil
	}
	if ok, err := needs(s.db); err != nil || !ok {
		return err
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "locked") || strings.Contains(strings.ToLower(err.Error()), "busy") {
			return fmt.Errorf("the search index needs a one-time rebuild (about a minute) but the database is busy, probably with another isess process rebuilding or indexing it; try again shortly: %w", err)
		}
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, "ROLLBACK")
		}
	}()
	// Another process may have migrated while we waited for the lock.
	if ok, err := needs(conn); err != nil || !ok {
		if err == nil {
			_, err = conn.ExecContext(ctx, "COMMIT")
			committed = err == nil
		}
		return err
	}
	fmt.Fprintln(os.Stderr, "isess: rebuilding the search index with word stemming (one-time, may take a minute)...")
	stmts := []string{
		`DROP TABLE IF EXISTS messages_fts_new`,
		`CREATE VIRTUAL TABLE messages_fts_new USING fts5(
	session_id UNINDEXED, seq UNINDEXED, role UNINDEXED,
	title, workspace, content, tool_summary,
	tokenize = '` + ftsTokenizer + `'
)`,
		`INSERT INTO messages_fts_new (rowid, session_id, seq, role, title, workspace, content, tool_summary)
SELECT COALESCE(m.id, -s.rowid), f.session_id, f.seq, f.role, f.title, f.workspace, f.content, f.tool_summary
FROM messages_fts f
LEFT JOIN messages m ON m.session_id = f.session_id AND m.seq = f.seq
LEFT JOIN sessions s ON s.id = f.session_id
WHERE m.id IS NOT NULL OR s.rowid IS NOT NULL`,
		`DROP TABLE messages_fts`,
		`ALTER TABLE messages_fts_new RENAME TO messages_fts`,
	}
	for _, st := range stmts {
		if _, err := conn.ExecContext(ctx, st); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return err
	}
	committed = true
	return nil
}

// UpsertSession atomically inserts or updates a normalized SessionBundle and
// its FTS5 index entries. Returns true if the database was modified.
func (s *Store) UpsertSession(ctx context.Context, b *model.SessionBundle, isLocal bool, indexThinking bool) (bool, error) {
	if b == nil || b.Session == nil {
		return false, errors.New("nil session bundle")
	}
	sess := b.Session
	if sess.ContentHash == "" {
		sess.ContentHash = model.ComputeHash(b)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	var existingHash string
	var existingUpdated int64
	var existingMsgCount int
	var existingSyncEnabled int
	err = tx.QueryRowContext(ctx,
		`SELECT content_hash, updated_at, message_count, sync_enabled FROM sessions WHERE id = ?`,
		sess.ID,
	).Scan(&existingHash, &existingUpdated, &existingMsgCount, &existingSyncEnabled)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	syncInt := boolInt(!sess.NoSync)
	if err == nil {
		if existingHash == sess.ContentHash {
			if isLocal && existingSyncEnabled != syncInt {
				if _, uerr := tx.ExecContext(ctx,
					`UPDATE sessions SET sync_enabled = ?, source_path = ?, is_local = 1 WHERE id = ?`,
					syncInt, sess.SourcePath, sess.ID,
				); uerr != nil {
					return false, uerr
				}
				return true, tx.Commit()
			}
			return false, nil
		}
		if !isLocal {
			var existingLastMessageAt int64
			if err := tx.QueryRowContext(ctx,
				`SELECT COALESCE(MAX(timestamp), 0) FROM messages WHERE session_id = ?`, sess.ID,
			).Scan(&existingLastMessageAt); err != nil {
				return false, err
			}
			cur := model.SessionVersion{
				LastMessageAt: existingLastMessageAt,
				UpdatedAt:     existingUpdated,
				MessageCount:  existingMsgCount,
				ContentHash:   existingHash,
			}
			if !model.BundleVersion(b).NewerThan(cur) {
				return false, nil
			}
		}
	}

	filesJSON := "[]"
	if len(sess.FilesTouched) > 0 {
		if raw, merr := json.Marshal(sess.FilesTouched); merr == nil {
			filesJSON = string(raw)
		}
	}
	localInt := boolInt(isLocal)

	_, err = tx.ExecContext(ctx, `
INSERT INTO sessions (
	id, agent, account, native_id, machine_id, machine_name, title, workspace_path,
	repo_name, git_branch, model, started_at, updated_at, message_count,
	input_tokens, output_tokens, cache_read_tokens, files_touched,
	content_hash, source_path, is_local, sync_enabled
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	agent = excluded.agent,
	account = excluded.account,
	native_id = excluded.native_id,
	machine_id = excluded.machine_id,
	machine_name = excluded.machine_name,
	title = excluded.title,
	workspace_path = excluded.workspace_path,
	repo_name = excluded.repo_name,
	git_branch = excluded.git_branch,
	model = excluded.model,
	started_at = excluded.started_at,
	updated_at = excluded.updated_at,
	message_count = excluded.message_count,
	input_tokens = excluded.input_tokens,
	output_tokens = excluded.output_tokens,
	cache_read_tokens = excluded.cache_read_tokens,
	files_touched = excluded.files_touched,
	content_hash = excluded.content_hash,
	source_path = CASE WHEN excluded.is_local = 1 THEN excluded.source_path ELSE sessions.source_path END,
	is_local = CASE WHEN excluded.is_local = 1 THEN 1 ELSE sessions.is_local END,
	sync_enabled = CASE WHEN excluded.is_local = 1 THEN excluded.sync_enabled ELSE sessions.sync_enabled END
`,
		sess.ID, sess.Agent, sess.Account, sess.NativeID, sess.MachineID, sess.MachineName,
		sess.Title, sess.WorkspacePath, sess.RepoName, sess.GitBranch, sess.Model,
		sess.StartedAt, sess.UpdatedAt, len(b.Messages),
		sess.InputTokens, sess.OutputTokens, sess.CacheReadTokens, filesJSON,
		sess.ContentHash, sess.SourcePath, localInt, syncInt,
	)
	if err != nil {
		return false, fmt.Errorf("upserting session %s: %w", sess.ID, err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ?`, sess.ID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM messages_fts WHERE session_id = ?`, sess.ID); err != nil {
		return false, err
	}

	msgStmt, err := tx.PrepareContext(ctx, `
INSERT INTO messages (
	session_id, seq, role, content, thinking, tool_name, tool_verb,
	tool_summary, tool_input, tool_output, model, timestamp, input_tokens, output_tokens
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return false, err
	}
	defer msgStmt.Close()

	// An FTS row's rowid is its messages.id, so the rows of one session form
	// a contiguous rowid range that searches can seek into (see
	// sessionRanges). The title-only row of an empty session, which has no
	// messages row, uses the negated sessions rowid instead.
	ftsStmt, err := tx.PrepareContext(ctx, `
INSERT INTO messages_fts (
	rowid, session_id, seq, role, title, workspace, content, tool_summary
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return false, err
	}
	defer ftsStmt.Close()

	wsLabel := strings.TrimSpace(sess.RepoName + " " + sess.WorkspacePath)

	for _, m := range b.Messages {
		res, err := msgStmt.ExecContext(ctx,
			sess.ID, m.Seq, m.Role, m.Content, m.Thinking,
			m.ToolName, m.ToolVerb, m.ToolSummary, m.ToolInput, m.ToolOutput, m.Model,
			m.Timestamp, m.InputTokens, m.OutputTokens,
		)
		if err != nil {
			return false, fmt.Errorf("inserting message %s#%d: %w", sess.ID, m.Seq, err)
		}
		msgID, err := res.LastInsertId()
		if err != nil {
			return false, err
		}

		ftsContent := m.Content
		if indexThinking && m.Thinking != "" {
			if ftsContent != "" {
				ftsContent += "\n" + m.Thinking
			} else {
				ftsContent = m.Thinking
			}
		}
		// The FTS tool_summary column also carries the full tool input and
		// output, so a search matches text past the summary's truncation point.
		ftsTool := m.ToolSummary
		for _, extra := range []string{m.ToolInput, m.ToolOutput} {
			if extra != "" {
				ftsTool = strings.TrimSpace(ftsTool + "\n" + extra)
			}
		}
		if ftsContent == "" && ftsTool == "" && m.Seq != 1 {
			continue
		}
		titleForFTS := ""
		wsForFTS := ""
		if m.Seq == 1 {
			titleForFTS = sess.Title
			wsForFTS = wsLabel
		}
		if _, err := ftsStmt.ExecContext(ctx,
			msgID, sess.ID, m.Seq, m.Role, titleForFTS, wsForFTS, ftsContent, ftsTool,
		); err != nil {
			return false, fmt.Errorf("indexing FTS %s#%d: %w", sess.ID, m.Seq, err)
		}
	}

	// Ensure sessions with a title/workspace but zero messages are still searchable.
	if len(b.Messages) == 0 && (sess.Title != "" || wsLabel != "") {
		var sessRowID int64
		if err := tx.QueryRowContext(ctx, `SELECT rowid FROM sessions WHERE id = ?`, sess.ID).Scan(&sessRowID); err != nil {
			return false, err
		}
		if _, err := ftsStmt.ExecContext(ctx,
			-sessRowID, sess.ID, 0, "system", sess.Title, wsLabel, "", "",
		); err != nil {
			return false, err
		}
	}

	return true, tx.Commit()
}

// ListQuery filters sessions returned by ListSessions.
type ListQuery struct {
	Agent       string
	Account     string
	Repo        string
	Workspace   string
	Machine     string
	File        string
	Branch      string
	Since       time.Time
	Until       time.Time
	MinMessages int
	Limit       int
	Offset      int
}

// ListSessions returns sessions matching q ordered by updated_at DESC.
func (s *Store) ListSessions(ctx context.Context, q ListQuery) ([]model.Session, error) {
	where, args := buildSessionFilters("s", q.Agent, q.Account, q.Repo, q.Workspace, q.Machine, q.File, q.Branch, q.Since, q.Until)
	if q.MinMessages > 0 {
		where = append(where, "s.message_count >= ?")
		args = append(args, q.MinMessages)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	sqlStr := "SELECT " + sessionColumns + " FROM sessions s"
	if len(where) > 0 {
		sqlStr += " WHERE " + strings.Join(where, " AND ")
	}
	sqlStr += " ORDER BY s.updated_at DESC LIMIT ? OFFSET ?"
	args = append(args, limit, q.Offset)

	rows, err := s.db.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

const (
	// SortRelevance orders search results by BM25 relevance (default).
	SortRelevance = "relevance"
	// SortRecent orders search results by recency (updated_at DESC across
	// sessions, or seq DESC within a single --session).
	SortRecent = "recent"
	// SortSeq orders the messages of a single --session search by seq
	// (chronologically).
	SortSeq = "seq"
)

// SearchQuery filters and configures an FTS5 search.
type SearchQuery struct {
	Query     string
	Agent     string
	Account   string
	Repo      string
	Workspace string
	Machine   string
	File      string
	Branch    string
	Session   string
	Role      string
	Roles     []string
	Sort      string
	Since     time.Time
	Until     time.Time
	Limit     int
	Offset    int
}

// SearchHit represents one session (or one message, when Session is set)
// matching an FTS5 search query.
type SearchHit struct {
	Session   model.Session `json:"session"`
	Snippet   string        `json:"snippet"`
	MatchRole string        `json:"match_role"`
	MatchSeq  int           `json:"match_seq"`
	HitCount  int           `json:"hit_count"`
	Rank      float64       `json:"rank"`
	// MatchMode says how the hit matched the query: MatchMessage (every term
	// in one message), MatchSession (every term somewhere in the session, but
	// not in one message) or MatchAnyTerm (fallback: at least one term,
	// prefix-matched, because nothing matched every term).
	MatchMode string `json:"match_mode"`
	// Context holds the messages around MatchSeq when requested by the caller
	// (see Store.GetMessageRange); Search itself never fills it.
	Context []model.Message `json:"context,omitempty"`
}

// Match modes reported in SearchHit.MatchMode.
const (
	MatchMessage = "message"
	MatchSession = "session"
	MatchAnyTerm = "any_term"
)

// Search executes an FTS5 search. By default hits are grouped by session and
// ranked by BM25; when Session is set, every matching message in that session
// is returned. If the query contains punctuation that causes an FTS5 syntax
// error, Search automatically retries with safely quoted terms.
//
// For plain queries (bare words and "quoted phrases", no FTS5 operators),
// sessions where every term appears in one message rank first. If those
// don't fill the limit, sessions that contain every term spread across
// several messages follow. If nothing contains every term, Search falls back
// to sessions matching any term by prefix, and marks those hits MatchAnyTerm.
func (s *Store) Search(ctx context.Context, q SearchQuery) ([]SearchHit, error) {
	raw := strings.TrimSpace(q.Query)
	if raw == "" {
		return nil, errors.New("empty search query")
	}
	sortOrder, err := normalizeSearchSort(q.Sort)
	if err != nil {
		return nil, err
	}
	roles, err := normalizeSearchRoles(q.Role, q.Roles)
	if err != nil {
		return nil, err
	}
	var sessionID string
	if strings.TrimSpace(q.Session) != "" {
		sess, err := s.ResolveSession(ctx, q.Session)
		if err != nil {
			return nil, err
		}
		sessionID = sess.ID
	}
	if sortOrder == SortSeq && sessionID == "" {
		return nil, errors.New("sort seq requires --session")
	}
	if q.Limit <= 0 {
		q.Limit = 30
	}

	hits, err := s.searchMessages(ctx, q, raw, sortOrder, roles, sessionID)
	if err != nil && isFTSSyntaxErr(err) {
		safe := quoteFTSTerms(raw)
		if safe == "" || safe == raw {
			return nil, err
		}
		hits, err = s.searchMessages(ctx, q, safe, sortOrder, roles, sessionID)
	}
	if err != nil {
		return nil, err
	}
	markMode(hits, MatchMessage)

	terms, plain := plainFTSTerms(raw)
	if !plain {
		return hits, nil
	}

	// Every term in the session, spread across messages.
	if sessionID == "" && len(terms) > 1 && len(hits) < q.Limit {
		exclude := make([]string, len(hits))
		for i, h := range hits {
			exclude[i] = h.Session.ID
		}
		more, err := s.searchAcrossMessages(ctx, q, terms, sortOrder, roles, exclude, q.Limit-len(hits))
		if err != nil {
			return nil, err
		}
		markMode(more, MatchSession)
		hits = append(hits, more...)
		if sortOrder == SortRecent {
			sort.SliceStable(hits, func(i, j int) bool { return hits[i].Session.UpdatedAt > hits[j].Session.UpdatedAt })
		}
	}

	// Nothing contains every term: fall back to any term, prefix-matched.
	if len(hits) == 0 {
		fallback, err := s.searchMessages(ctx, q, strings.Join(prefixFTSTerms(terms), " OR "), sortOrder, roles, sessionID)
		if err != nil {
			return nil, err
		}
		markMode(fallback, MatchAnyTerm)
		hits = fallback
	}
	return hits, nil
}

func markMode(hits []SearchHit, mode string) {
	for i := range hits {
		hits[i].MatchMode = mode
	}
}

// ftsScore is the BM25 expression used to rank messages_fts rows: content
// weighs most, then workspace, tool text and title. Lower is better.
const ftsScore = `bm25(messages_fts, 0.0, 0.0, 0.0, 3.0, 1.5, 1.0, 0.7)`

// ftsSnippet picks the best snippet of a matched row: content first, then
// tool text, then title.
const ftsSnippet = `CASE
	WHEN snippet(messages_fts, 5, '«', '»', '…', 20) != '' THEN snippet(messages_fts, 5, '«', '»', '…', 20)
	WHEN snippet(messages_fts, 6, '«', '»', '…', 20) != '' THEN snippet(messages_fts, 6, '«', '»', '…', 20)
	ELSE snippet(messages_fts, 3, '«', '»', '…', 20)
END`

// roleFilter returns an SQL condition on messages_fts.role and its args.
func roleFilter(roles []string) (string, []any) {
	if len(roles) == 0 {
		return "", nil
	}
	args := make([]any, len(roles))
	for i, r := range roles {
		args[i] = r
	}
	return " AND messages_fts.role IN (" + placeholders(len(roles)) + ")", args
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// searchMessages runs one FTS5 expression. Across sessions it returns the
// best-scoring message of each session; within sessionID it returns every
// matching message. Snippets are computed only for the returned rows, since
// snippet() over every match of a common word is what makes a search slow.
func (s *Store) searchMessages(ctx context.Context, q SearchQuery, ftsExpr, sortOrder string, roles []string, sessionID string) ([]SearchHit, error) {
	roleSQL, roleArgs := roleFilter(roles)
	type row struct {
		hit SearchHit
		rid int64
	}
	var rows []row

	if sessionID != "" {
		sess, err := s.ResolveSession(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		lo, hi, err := s.sessionRange(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		orderBy := "score ASC, seq ASC"
		switch sortOrder {
		case SortRecent:
			orderBy = "seq DESC"
		case SortSeq:
			orderBy = "seq ASC"
		}
		args := append([]any{ftsExpr, lo, hi, sessionID}, roleArgs...)
		args = append(args, q.Limit, q.Offset)
		rs, err := s.db.QueryContext(ctx, `
WITH matched AS MATERIALIZED (
	SELECT messages_fts.rowid AS rid, messages_fts.seq AS seq, `+ftsScore+` AS score
	FROM messages_fts
	WHERE messages_fts MATCH ? AND messages_fts.rowid BETWEEN ? AND ?
		AND messages_fts.session_id = ?`+roleSQL+`
)
SELECT rid, seq, COUNT(*) OVER () AS hit_count, score FROM matched
ORDER BY `+orderBy+`
LIMIT ? OFFSET ?`, args...)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			r := row{hit: SearchHit{Session: sess}}
			if err := rs.Scan(&r.rid, &r.hit.MatchSeq, &r.hit.HitCount, &r.hit.Rank); err != nil {
				rs.Close()
				return nil, err
			}
			rows = append(rows, r)
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
	} else {
		where, args := buildSessionFilters("s", q.Agent, q.Account, q.Repo, q.Workspace, q.Machine, q.File, q.Branch, q.Since, q.Until)
		sessWhere := ""
		if len(where) > 0 {
			sessWhere = " AND " + strings.Join(where, " AND ")
		}
		orderBy := "r.score ASC, s.updated_at DESC"
		if sortOrder == SortRecent {
			orderBy = "s.updated_at DESC, r.score ASC"
		}
		allArgs := append([]any{ftsExpr}, roleArgs...)
		allArgs = append(allArgs, args...)
		allArgs = append(allArgs, q.Limit, q.Offset)
		rs, err := s.db.QueryContext(ctx, `
WITH matched AS MATERIALIZED (
	SELECT messages_fts.rowid AS rid, messages_fts.session_id AS session_id, `+ftsScore+` AS score
	FROM messages_fts
	WHERE messages_fts MATCH ?`+roleSQL+`
),
ranked AS (
	SELECT m.rid, m.session_id, m.score,
		ROW_NUMBER() OVER (PARTITION BY m.session_id ORDER BY m.score ASC, m.rid ASC) AS rn,
		COUNT(*) OVER (PARTITION BY m.session_id) AS hit_count
	FROM matched m
	JOIN sessions s ON s.id = m.session_id
	WHERE 1 = 1`+sessWhere+`
)
SELECT `+sessionColumns+`, r.rid, r.hit_count, r.score
FROM ranked r
JOIN sessions s ON s.id = r.session_id
WHERE r.rn = 1
ORDER BY `+orderBy+`
LIMIT ? OFFSET ?`, allArgs...)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var r row
			sess, err := scanSession(rs, &r.rid, &r.hit.HitCount, &r.hit.Rank)
			if err != nil {
				rs.Close()
				return nil, err
			}
			r.hit.Session = sess
			rows = append(rows, r)
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
	}

	out := make([]SearchHit, 0, len(rows))
	for _, r := range rows {
		h := r.hit
		if err := s.fillSnippet(ctx, &h, ftsExpr, r.rid); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, nil
}

// fillSnippet sets the snippet, role and seq of h from the messages_fts row
// rid, highlighting ftsExpr.
func (s *Store) fillSnippet(ctx context.Context, h *SearchHit, ftsExpr string, rid int64) error {
	err := s.db.QueryRowContext(ctx, `
SELECT messages_fts.seq, messages_fts.role, `+ftsSnippet+`
FROM messages_fts
WHERE messages_fts MATCH ? AND messages_fts.rowid = ?`, ftsExpr, rid).Scan(&h.MatchSeq, &h.MatchRole, &h.Snippet)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// sessionRange returns the messages.id range of a session, which is also
// the rowid range of its messages_fts rows (see UpsertSession). lo is the
// sessions rowid negated when the session has no messages: its title-only
// FTS row uses that rowid.
func (s *Store) sessionRange(ctx context.Context, sessionID string) (lo, hi int64, err error) {
	var min, max sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT min(id), max(id) FROM messages WHERE session_id = ?`, sessionID).Scan(&min, &max); err != nil {
		return 0, 0, err
	}
	if min.Valid {
		return min.Int64, max.Int64, nil
	}
	var rowid int64
	if err := s.db.QueryRowContext(ctx, `SELECT rowid FROM sessions WHERE id = ?`, sessionID).Scan(&rowid); err != nil {
		return 0, 0, err
	}
	return -rowid, -rowid, nil
}

// searchAcrossMessages finds sessions that contain every term, in any of
// their messages, leaving out the exclude IDs. It starts from the sessions
// matching the rarest term and checks the other terms with a rowid-range
// seek into each candidate session, so common words don't force a scan of
// all their matches. Sessions rank by their best BM25 score for the rarest
// term; the snippet comes from the session's best message for any term.
func (s *Store) searchAcrossMessages(ctx context.Context, q SearchQuery, terms []string, sortOrder string, roles []string, exclude []string, limit int) ([]SearchHit, error) {
	if limit <= 0 {
		return nil, nil
	}
	// Order terms rarest first; counting a term's matches only reads its
	// doclist.
	type termCount struct {
		term string
		n    int64
	}
	counts := make([]termCount, len(terms))
	for i, t := range terms {
		counts[i].term = t
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?`, t).Scan(&counts[i].n); err != nil {
			return nil, err
		}
		if counts[i].n == 0 {
			return nil, nil
		}
	}
	sort.SliceStable(counts, func(i, j int) bool { return counts[i].n < counts[j].n })

	roleSQL, roleArgs := roleFilter(roles)
	where, filterArgs := buildSessionFilters("s", q.Agent, q.Account, q.Repo, q.Workspace, q.Machine, q.File, q.Branch, q.Since, q.Until)
	if len(exclude) > 0 {
		where = append(where, "s.id NOT IN ("+placeholders(len(exclude))+")")
		for _, id := range exclude {
			filterArgs = append(filterArgs, id)
		}
	}
	sessWhere := ""
	if len(where) > 0 {
		sessWhere = " AND " + strings.Join(where, " AND ")
	}

	inRange := func(alias string) string {
		return ` AND messages_fts.rowid BETWEEN ` + alias + `.lo AND ` + alias + `.hi AND messages_fts.session_id = ` + alias + `.sid` + roleSQL
	}
	var args []any
	args = append(args, counts[0].term)
	args = append(args, roleArgs...)
	args = append(args, filterArgs...)
	var exists []string
	for _, c := range counts[1:] {
		exists = append(exists, `EXISTS (SELECT 1 FROM messages_fts WHERE messages_fts MATCH ?`+inRange("cr")+`)`)
		args = append(args, c.term)
		args = append(args, roleArgs...)
	}
	orderBy := "sv.score ASC, s.updated_at DESC"
	if sortOrder == SortRecent {
		orderBy = "s.updated_at DESC, sv.score ASC"
	}
	args = append(args, limit)

	// Sessions rank by their best BM25 score for the rarest term, the most
	// telling one, computed in the same pass that finds the candidates. The
	// CTEs are MATERIALIZED: when SQLite flattens them, it re-runs the
	// candidate checks per row and a search takes seconds, not milliseconds.
	rs, err := s.db.QueryContext(ctx, `
WITH rare AS MATERIALIZED (
	SELECT messages_fts.session_id AS sid, `+ftsScore+` AS score
	FROM messages_fts
	WHERE messages_fts MATCH ?`+roleSQL+`
),
cand AS MATERIALIZED (
	SELECT sid, min(score) AS score FROM rare GROUP BY sid
),
cr AS MATERIALIZED (
	SELECT s.id AS sid, cand.score AS score,
		(SELECT min(id) FROM messages WHERE session_id = s.id) AS lo,
		(SELECT max(id) FROM messages WHERE session_id = s.id) AS hi
	FROM cand JOIN sessions s ON s.id = cand.sid
	WHERE 1 = 1`+sessWhere+`
),
sv AS MATERIALIZED (
	SELECT cr.sid, cr.lo, cr.hi, cr.score FROM cr WHERE cr.lo IS NOT NULL AND `+strings.Join(exists, " AND ")+`
)
SELECT `+sessionColumns+`, sv.lo, sv.hi, sv.score
FROM sv JOIN sessions s ON s.id = sv.sid
ORDER BY `+orderBy+`
LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	type found struct {
		hit    SearchHit
		lo, hi int64
	}
	var all []found
	for rs.Next() {
		var f found
		sess, err := scanSession(rs, &f.lo, &f.hi, &f.hit.Rank)
		if err != nil {
			rs.Close()
			return nil, err
		}
		f.hit.Session = sess
		all = append(all, f)
	}
	rs.Close()
	if err := rs.Err(); err != nil {
		return nil, err
	}

	anyExpr := strings.Join(terms, " OR ")
	out := make([]SearchHit, 0, len(all))
	for _, f := range all {
		h := f.hit
		var rid int64
		args := append([]any{anyExpr, f.lo, f.hi, h.Session.ID}, roleArgs...)
		err := s.db.QueryRowContext(ctx, `
WITH matched AS MATERIALIZED (
	SELECT messages_fts.rowid AS rid, `+ftsScore+` AS score
	FROM messages_fts
	WHERE messages_fts MATCH ? AND messages_fts.rowid BETWEEN ? AND ? AND messages_fts.session_id = ?`+roleSQL+`
)
SELECT rid, COUNT(*) OVER () AS hit_count FROM matched
ORDER BY score ASC, rid ASC
LIMIT 1`, args...).Scan(&rid, &h.HitCount)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			if err := s.fillSnippet(ctx, &h, anyExpr, rid); err != nil {
				return nil, err
			}
		}
		out = append(out, h)
	}
	return out, nil
}

// ResolveSession looks up a Session by exact ID, native ID, or unique prefix.
func (s *Store) ResolveSession(ctx context.Context, idOrPrefix string) (model.Session, error) {
	idOrPrefix = strings.TrimSpace(idOrPrefix)
	if idOrPrefix == "" {
		return model.Session{}, errors.New("empty session id")
	}
	rows, err := s.db.QueryContext(ctx, "SELECT "+sessionColumns+`
FROM sessions s
WHERE s.id = ? OR s.native_id = ? OR s.id LIKE ? OR s.native_id LIKE ?
ORDER BY s.updated_at DESC
LIMIT 5`, idOrPrefix, idOrPrefix, idOrPrefix+"%", idOrPrefix+"%")
	if err != nil {
		return model.Session{}, err
	}
	defer rows.Close()

	var matches []model.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return model.Session{}, err
		}
		if sess.ID == idOrPrefix || sess.NativeID == idOrPrefix {
			matches = []model.Session{sess}
			break
		}
		matches = append(matches, sess)
	}
	if err := rows.Err(); err != nil {
		return model.Session{}, err
	}
	if len(matches) == 0 {
		return model.Session{}, fmt.Errorf("session %q not found", idOrPrefix)
	}
	if len(matches) > 1 {
		ids := make([]string, len(matches))
		for i, m := range matches {
			ids[i] = m.ID
		}
		return model.Session{}, fmt.Errorf("session prefix %q is ambiguous (%s)", idOrPrefix, strings.Join(ids, ", "))
	}
	return matches[0], nil
}

// GetSessionBundle fetches a full SessionBundle by exact ID, native ID, or
// unique prefix match.
func (s *Store) GetSessionBundle(ctx context.Context, idOrPrefix string) (*model.SessionBundle, error) {
	sess, err := s.ResolveSession(ctx, idOrPrefix)
	if err != nil {
		return nil, err
	}
	msgs, err := s.GetMessages(ctx, sess.ID)
	if err != nil {
		return nil, err
	}
	return &model.SessionBundle{
		Session:  &sess,
		Messages: msgs,
	}, nil
}

// GetMessages returns all messages for sessionID ordered by seq.
func (s *Store) GetMessages(ctx context.Context, sessionID string) ([]model.Message, error) {
	return s.GetMessageRange(ctx, sessionID, 0, -1)
}

// GetMessageRange returns the messages of sessionID with fromSeq <= seq <=
// toSeq, ordered by seq. A negative toSeq means no upper bound.
func (s *Store) GetMessageRange(ctx context.Context, sessionID string, fromSeq, toSeq int) ([]model.Message, error) {
	if toSeq < 0 {
		toSeq = math.MaxInt32
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT seq, role, content, thinking, tool_name, tool_verb, tool_summary,
       tool_input, tool_output, model, timestamp, input_tokens, output_tokens
FROM messages
WHERE session_id = ? AND seq BETWEEN ? AND ?
ORDER BY seq ASC`, sessionID, fromSeq, toSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.Message
	for rows.Next() {
		var m model.Message
		if err := rows.Scan(
			&m.Seq, &m.Role, &m.Content, &m.Thinking,
			&m.ToolName, &m.ToolVerb, &m.ToolSummary, &m.ToolInput, &m.ToolOutput, &m.Model,
			&m.Timestamp, &m.InputTokens, &m.OutputTokens,
		); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetCursor returns the stored fingerprint for (collector, sourceKey).
func (s *Store) GetCursor(ctx context.Context, collector, sourceKey string) (string, bool, error) {
	var fp string
	err := s.db.QueryRowContext(ctx,
		`SELECT fingerprint FROM ingest_cursors WHERE collector = ? AND source_key = ?`,
		collector, sourceKey,
	).Scan(&fp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return fp, true, nil
}

// SetCursor upserts the stored fingerprint for (collector, sourceKey).
func (s *Store) SetCursor(ctx context.Context, collector, sourceKey, fingerprint string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO ingest_cursors(collector, source_key, fingerprint, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(collector, source_key) DO UPDATE SET
	fingerprint = excluded.fingerprint,
	updated_at = excluded.updated_at`,
		collector, sourceKey, fingerprint, time.Now().UTC().UnixMilli(),
	)
	return err
}

// ClearCursors wipes ingest_cursors (used by `isess index --full`).
func (s *Store) ClearCursors(ctx context.Context, agent string) error {
	if agent == "" {
		_, err := s.db.ExecContext(ctx, `DELETE FROM ingest_cursors`)
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM ingest_cursors WHERE collector = ?`, agent)
	return err
}

// ListDirtyLocalSessions returns full SessionBundles for local sync-enabled
// sessions owned by machineID whose content_hash has not yet been pushed.
func (s *Store) ListDirtyLocalSessions(ctx context.Context, machineID string) ([]*model.SessionBundle, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+sessionColumns+`
FROM sessions s
LEFT JOIN sync_push_state p ON p.session_id = s.id
WHERE s.is_local = 1 AND s.sync_enabled = 1 AND s.machine_id = ?
  AND (p.session_id IS NULL OR p.content_hash != s.content_hash)
ORDER BY s.updated_at ASC`, machineID)
	if err != nil {
		return nil, err
	}
	var sessions []model.Session
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		sessions = append(sessions, sess)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]*model.SessionBundle, 0, len(sessions))
	for i := range sessions {
		msgs, err := s.GetMessages(ctx, sessions[i].ID)
		if err != nil {
			return nil, err
		}
		sessCopy := sessions[i]
		out = append(out, &model.SessionBundle{
			Session:  &sessCopy,
			Messages: msgs,
		})
	}
	return out, nil
}

// MarkPushed records pushed content hashes in sync_push_state.
func (s *Store) MarkPushed(ctx context.Context, pushed map[string]string) error {
	if len(pushed) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	now := time.Now().UTC().UnixMilli()
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO sync_push_state(session_id, content_hash, pushed_at)
VALUES (?, ?, ?)
ON CONFLICT(session_id) DO UPDATE SET
	content_hash = excluded.content_hash,
	pushed_at = excluded.pushed_at`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for id, hash := range pushed {
		if _, err := stmt.ExecContext(ctx, id, hash, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AppliedObjects returns the set of remote sync object keys already applied.
func (s *Store) AppliedObjects(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT object_key FROM applied_sync_objects`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

// MarkObjectApplied records that objectKey from machineID has been applied.
func (s *Store) MarkObjectApplied(ctx context.Context, objectKey, machineID string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO applied_sync_objects(object_key, machine_id, applied_at)
VALUES (?, ?, ?)
ON CONFLICT(object_key) DO NOTHING`,
		objectKey, machineID, time.Now().UTC().UnixMilli(),
	)
	return err
}

// Stats summarizes database contents for `isess status`.
type Stats struct {
	TotalSessions int            `json:"total_sessions"`
	TotalMessages int            `json:"total_messages"`
	ByAgent       map[string]int `json:"by_agent"`
	ByAccount     map[string]int `json:"by_account,omitempty"`
	ByMachine     map[string]int `json:"by_machine"`
	LastUpdatedAt int64          `json:"last_updated_at"`
	DBSizeBytes   int64          `json:"db_size_bytes"`
}

// Stats returns aggregate counts across the local database.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	st := Stats{
		ByAgent:   make(map[string]int),
		ByMachine: make(map[string]int),
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(updated_at), 0) FROM sessions`).Scan(&st.TotalSessions, &st.LastUpdatedAt); err != nil {
		return st, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&st.TotalMessages); err != nil {
		return st, err
	}

	var err error
	if st.ByAgent, err = s.countBy(ctx, `SELECT agent, COUNT(*) FROM sessions GROUP BY agent`); err != nil {
		return st, err
	}
	if st.ByAccount, err = s.countBy(ctx, `SELECT account, COUNT(*) FROM sessions WHERE account != '' GROUP BY account`); err != nil {
		return st, err
	}
	if st.ByMachine, err = s.countBy(ctx, `SELECT CASE WHEN machine_name != '' THEN machine_name ELSE machine_id END, COUNT(*) FROM sessions GROUP BY 1`); err != nil {
		return st, err
	}

	if s.path != "" && s.path != ":memory:" {
		if info, err := os.Stat(s.path); err == nil {
			st.DBSizeBytes = info.Size()
		}
	}
	return st, nil
}

func (s *Store) countBy(ctx context.Context, query string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

func buildSessionFilters(alias, agent, account, repo, workspace, machine, file, branch string, since, until time.Time) ([]string, []any) {
	var where []string
	var args []any
	if agent != "" {
		slug, ok := model.ParseAgent(agent)
		if !ok {
			slug = strings.ToLower(strings.TrimSpace(agent))
		}
		where = append(where, alias+".agent = ?")
		args = append(args, slug)
	}
	if strings.TrimSpace(account) != "" {
		where = append(where, "LOWER("+alias+".account) = ?")
		args = append(args, strings.ToLower(strings.TrimSpace(account)))
	}
	if repo != "" {
		where = append(where, "LOWER("+alias+".repo_name) LIKE ?")
		args = append(args, "%"+strings.ToLower(repo)+"%")
	}
	if workspace != "" {
		where = append(where, "LOWER("+alias+".workspace_path) LIKE ?")
		args = append(args, "%"+strings.ToLower(workspace)+"%")
	}
	if machine != "" {
		where = append(where, "(LOWER("+alias+".machine_name) LIKE ? OR "+alias+".machine_id LIKE ?)")
		m := "%" + strings.ToLower(machine) + "%"
		args = append(args, m, machine+"%")
	}
	if strings.TrimSpace(branch) != "" {
		where = append(where, "LOWER("+alias+".git_branch) LIKE ?")
		args = append(args, "%"+strings.ToLower(strings.TrimSpace(branch))+"%")
	}
	if strings.TrimSpace(file) != "" {
		where = append(where, "EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid("+alias+".files_touched) THEN "+alias+".files_touched ELSE '[]' END) WHERE LOWER(value) LIKE ?)")
		args = append(args, "%"+strings.ToLower(strings.TrimSpace(file))+"%")
	}
	if !since.IsZero() {
		where = append(where, alias+".updated_at >= ?")
		args = append(args, since.UTC().UnixMilli())
	}
	if !until.IsZero() {
		where = append(where, alias+".updated_at <= ?")
		args = append(args, until.UTC().UnixMilli())
	}
	return where, args
}

func normalizeSearchSort(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", SortRelevance:
		return SortRelevance, nil
	case SortRecent:
		return SortRecent, nil
	case SortSeq:
		return SortSeq, nil
	default:
		return "", fmt.Errorf("unknown sort %q (supported: relevance, recent, seq)", raw)
	}
}

func normalizeSearchRoles(single string, many []string) ([]string, error) {
	inputs := make([]string, 0, len(many)+1)
	if strings.TrimSpace(single) != "" {
		inputs = append(inputs, single)
	}
	inputs = append(inputs, many...)
	if len(inputs) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(inputs))
	out := make([]string, 0, len(inputs))
	for _, item := range inputs {
		for _, part := range strings.Split(item, ",") {
			key := strings.ToLower(strings.TrimSpace(part))
			if key == "" {
				continue
			}
			switch key {
			case "user", "assistant", "tool", "system":
				if !seen[key] {
					seen[key] = true
					out = append(out, key)
				}
			default:
				return nil, fmt.Errorf("unknown role %q (supported: user, assistant, tool, system)", part)
			}
		}
	}
	return out, nil
}

func scanSession(r *sql.Rows, extra ...any) (model.Session, error) {
	var sess model.Session
	var filesJSON string
	var localInt, syncInt int
	dest := append([]any{
		&sess.ID, &sess.Agent, &sess.Account, &sess.NativeID, &sess.MachineID, &sess.MachineName,
		&sess.Title, &sess.WorkspacePath, &sess.RepoName, &sess.GitBranch, &sess.Model,
		&sess.StartedAt, &sess.UpdatedAt, &sess.MessageCount,
		&sess.InputTokens, &sess.OutputTokens, &sess.CacheReadTokens,
		&filesJSON, &sess.ContentHash, &sess.SourcePath, &localInt, &syncInt,
	}, extra...)
	if err := r.Scan(dest...); err != nil {
		return sess, err
	}
	sess.IsLocal = localInt == 1
	sess.NoSync = syncInt == 0
	_ = json.Unmarshal([]byte(filesJSON), &sess.FilesTouched)
	return sess, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isFTSSyntaxErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "fts5") || strings.Contains(msg, "syntax error") || strings.Contains(msg, "no such column")
}

// ftsColumns are the indexed messages_fts columns usable as `col:` filters.
var ftsColumns = map[string]bool{"title": true, "workspace": true, "content": true, "tool_summary": true}

// plainFTSTerms splits a query made only of bare words and "quoted phrases"
// into FTS5-safe terms: each word becomes a quoted string, a trailing `*`
// stays a prefix match, and phrases are kept whole. It reports false when the
// query uses FTS5 syntax (AND, OR, NOT, NEAR, parentheses, column filters,
// `^`, unbalanced quotes): such queries are passed through untouched, without
// the session-level or any-term fallbacks.
func plainFTSTerms(raw string) ([]string, bool) {
	var terms []string
	rest := strings.TrimSpace(raw)
	for rest != "" {
		if rest[0] == '"' {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				return nil, false
			}
			phrase := rest[:end+2]
			rest = rest[end+2:]
			if strings.HasPrefix(rest, "*") {
				phrase += "*"
				rest = rest[1:]
			}
			if strings.TrimSpace(strings.Trim(phrase, `"*`)) != "" {
				terms = append(terms, phrase)
			}
			if rest != "" && rest[0] != ' ' && rest[0] != '\t' && rest[0] != '\n' {
				return nil, false
			}
			rest = strings.TrimLeft(rest, " \t\n")
			continue
		}
		end := strings.IndexAny(rest, " \t\n")
		if end < 0 {
			end = len(rest)
		}
		word := rest[:end]
		rest = strings.TrimLeft(rest[end:], " \t\n")
		switch word {
		case "AND", "OR", "NOT":
			return nil, false
		}
		if strings.HasPrefix(word, "NEAR(") || strings.ContainsAny(word, `()"^`) {
			return nil, false
		}
		if i := strings.IndexByte(word, ':'); i > 0 && ftsColumns[word[:i]] {
			return nil, false
		}
		prefix := strings.HasSuffix(word, "*")
		word = strings.TrimRight(word, "*")
		if word == "" {
			continue
		}
		term := `"` + word + `"`
		if prefix {
			term += "*"
		}
		terms = append(terms, term)
	}
	return terms, len(terms) > 0
}

// prefixFTSTerms turns quoted single words of at least 3 characters into
// prefix matches ("wipe" → "wipe"*), so the any-term fallback also finds
// inflections such as "wiped". Phrases and short words are kept as they are.
func prefixFTSTerms(terms []string) []string {
	out := make([]string, len(terms))
	for i, t := range terms {
		out[i] = t
		if strings.HasSuffix(t, "*") {
			continue
		}
		inner := strings.Trim(t, `"`)
		if len([]rune(inner)) >= 3 && !strings.ContainsAny(inner, " \t\n") {
			out[i] = t + "*"
		}
	}
	return out
}

func quoteFTSTerms(raw string) string {
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(fields))
	for _, f := range fields {
		escaped := strings.ReplaceAll(f, `"`, `""`)
		quoted = append(quoted, `"`+escaped+`"`)
	}
	return strings.Join(quoted, " ")
}

// FilterHints explains an empty result caused by a --repo or --machine value
// that matches no session at all, such as a machine name passed as --repo.
// It returns one line per filter that matches nothing, suggesting the flag
// that does match when there is one.
func (s *Store) FilterHints(ctx context.Context, repo, machine string) ([]string, error) {
	count := func(where string, arg string) (int, error) {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM sessions WHERE `+where+` LIMIT 1)`, "%"+strings.ToLower(arg)+"%").Scan(&n)
		return n, err
	}
	const (
		repoWhere      = "LOWER(repo_name) LIKE ?"
		machineWhere   = "LOWER(machine_name) LIKE ?"
		workspaceWhere = "LOWER(workspace_path) LIKE ?"
	)
	var hints []string
	if v := strings.TrimSpace(repo); v != "" {
		n, err := count(repoWhere, v)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			hint := fmt.Sprintf("No session has a repo matching %q.", v)
			if m, err := count(machineWhere, v); err != nil {
				return nil, err
			} else if m > 0 {
				hint += fmt.Sprintf(" %q is a machine: use --machine %s.", v, v)
			} else if w, err := count(workspaceWhere, v); err != nil {
				return nil, err
			} else if w > 0 {
				hint += fmt.Sprintf(" Some workspace paths match: try --workspace %s.", v)
			}
			hints = append(hints, hint)
		}
	}
	if v := strings.TrimSpace(machine); v != "" {
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM sessions WHERE LOWER(machine_name) LIKE ? OR machine_id LIKE ? LIMIT 1)`,
			"%"+strings.ToLower(v)+"%", "%"+strings.ToLower(v)+"%").Scan(&n)
		if err != nil {
			return nil, err
		}
		if n == 0 {
			hint := fmt.Sprintf("No session is from a machine matching %q.", v)
			if r, err := count(repoWhere, v); err != nil {
				return nil, err
			} else if r > 0 {
				hint += fmt.Sprintf(" %q is a repo: use --repo %s.", v, v)
			}
			hints = append(hints, hint)
		}
	}
	return hints, nil
}
