// Package store implements the local SQLite + FTS5 database for isess.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	tokenize = 'unicode61 remove_diacritics 2'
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

func (s *Store) initSchema() error {
	if _, err := s.db.Exec(schemaDDL); err != nil {
		return fmt.Errorf("initializing schema: %w", err)
	}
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

	ftsStmt, err := tx.PrepareContext(ctx, `
INSERT INTO messages_fts (
	session_id, seq, role, title, workspace, content, tool_summary
) VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return false, err
	}
	defer ftsStmt.Close()

	wsLabel := strings.TrimSpace(sess.RepoName + " " + sess.WorkspacePath)

	for _, m := range b.Messages {
		if _, err := msgStmt.ExecContext(ctx,
			sess.ID, m.Seq, m.Role, m.Content, m.Thinking,
			m.ToolName, m.ToolVerb, m.ToolSummary, m.ToolInput, m.ToolOutput, m.Model,
			m.Timestamp, m.InputTokens, m.OutputTokens,
		); err != nil {
			return false, fmt.Errorf("inserting message %s#%d: %w", sess.ID, m.Seq, err)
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
			sess.ID, m.Seq, m.Role, titleForFTS, wsForFTS, ftsContent, ftsTool,
		); err != nil {
			return false, fmt.Errorf("indexing FTS %s#%d: %w", sess.ID, m.Seq, err)
		}
	}

	// Ensure sessions with a title/workspace but zero messages are still searchable.
	if len(b.Messages) == 0 && (sess.Title != "" || wsLabel != "") {
		if _, err := ftsStmt.ExecContext(ctx,
			sess.ID, 0, "system", sess.Title, wsLabel, "", "",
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
}

// Search executes an FTS5 search. By default hits are grouped by session and
// ranked by BM25; when Session is set, every matching message in that session
// is returned. If the query contains punctuation that causes an FTS5 syntax
// error, Search automatically retries with safely quoted terms.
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

	hits, err := s.runSearch(ctx, q, raw, sortOrder, roles, sessionID)
	if err != nil && isFTSSyntaxErr(err) {
		safe := quoteFTSTerms(raw)
		if safe != "" && safe != raw {
			return s.runSearch(ctx, q, safe, sortOrder, roles, sessionID)
		}
	}
	return hits, err
}

func (s *Store) runSearch(ctx context.Context, q SearchQuery, ftsExpr, sortOrder string, roles []string, sessionID string) ([]SearchHit, error) {
	where, args := buildSessionFilters("s", q.Agent, q.Account, q.Repo, q.Workspace, q.Machine, q.File, q.Branch, q.Since, q.Until)
	ftsWhere := []string{"messages_fts MATCH ?"}
	ftsArgs := []any{ftsExpr}
	if sessionID != "" {
		ftsWhere = append(ftsWhere, "messages_fts.session_id = ?")
		ftsArgs = append(ftsArgs, sessionID)
	}
	if len(roles) == 1 {
		ftsWhere = append(ftsWhere, "messages_fts.role = ?")
		ftsArgs = append(ftsArgs, roles[0])
	} else if len(roles) > 1 {
		placeholders := make([]string, len(roles))
		for i, r := range roles {
			placeholders[i] = "?"
			ftsArgs = append(ftsArgs, r)
		}
		ftsWhere = append(ftsWhere, "messages_fts.role IN ("+strings.Join(placeholders, ", ")+")")
	}
	allWhere := append(ftsWhere, where...)
	allArgs := append(ftsArgs, args...)

	limit := q.Limit
	if limit <= 0 {
		limit = 30
	}
	allArgs = append(allArgs, limit, q.Offset)

	var sqlStr string
	if sessionID != "" {
		orderBy := "m.score ASC, m.seq ASC"
		if sortOrder == SortRecent {
			orderBy = "m.seq DESC"
		}
		sqlStr = `
WITH matched AS (
	SELECT
		messages_fts.session_id,
		messages_fts.seq,
		messages_fts.role,
		CASE
			WHEN snippet(messages_fts, 5, '«', '»', '…', 20) != '' THEN snippet(messages_fts, 5, '«', '»', '…', 20)
			WHEN snippet(messages_fts, 6, '«', '»', '…', 20) != '' THEN snippet(messages_fts, 6, '«', '»', '…', 20)
			ELSE snippet(messages_fts, 3, '«', '»', '…', 20)
		END AS snip,
		bm25(messages_fts, 0.0, 0.0, 0.0, 3.0, 1.5, 1.0, 0.7) AS score
	FROM messages_fts
	JOIN sessions s ON s.id = messages_fts.session_id
	WHERE ` + strings.Join(allWhere, " AND ") + `
)
SELECT ` + sessionColumns + `,
	m.snip, m.role, m.seq, COUNT(*) OVER () AS hit_count, m.score
FROM matched m
JOIN sessions s ON s.id = m.session_id
ORDER BY ` + orderBy + `
LIMIT ? OFFSET ?`
	} else {
		orderBy := "r.score ASC, s.updated_at DESC"
		if sortOrder == SortRecent {
			orderBy = "s.updated_at DESC, r.score ASC"
		}
		sqlStr = `
WITH matched AS (
	SELECT
		messages_fts.session_id,
		messages_fts.seq,
		messages_fts.role,
		CASE
			WHEN snippet(messages_fts, 5, '«', '»', '…', 20) != '' THEN snippet(messages_fts, 5, '«', '»', '…', 20)
			WHEN snippet(messages_fts, 6, '«', '»', '…', 20) != '' THEN snippet(messages_fts, 6, '«', '»', '…', 20)
			ELSE snippet(messages_fts, 3, '«', '»', '…', 20)
		END AS snip,
		bm25(messages_fts, 0.0, 0.0, 0.0, 3.0, 1.5, 1.0, 0.7) AS score
	FROM messages_fts
	JOIN sessions s ON s.id = messages_fts.session_id
	WHERE ` + strings.Join(allWhere, " AND ") + `
),
ranked AS (
	SELECT
		session_id,
		seq,
		role,
		snip,
		score,
		ROW_NUMBER() OVER (PARTITION BY session_id ORDER BY score ASC, seq ASC) AS rn,
		COUNT(*) OVER (PARTITION BY session_id) AS hit_count
	FROM matched
)
SELECT ` + sessionColumns + `,
	r.snip, r.role, r.seq, r.hit_count, r.score
FROM ranked r
JOIN sessions s ON s.id = r.session_id
WHERE r.rn = 1
ORDER BY ` + orderBy + `
LIMIT ? OFFSET ?`
	}

	rows, err := s.db.QueryContext(ctx, sqlStr, allArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SearchHit
	for rows.Next() {
		var h SearchHit
		sess, err := scanSession(rows, &h.Snippet, &h.MatchRole, &h.MatchSeq, &h.HitCount, &h.Rank)
		if err != nil {
			return nil, err
		}
		h.Session = sess
		out = append(out, h)
	}
	return out, rows.Err()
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
	rows, err := s.db.QueryContext(ctx, `
SELECT seq, role, content, thinking, tool_name, tool_verb, tool_summary,
       tool_input, tool_output, model, timestamp, input_tokens, output_tokens
FROM messages
WHERE session_id = ?
ORDER BY seq ASC`, sessionID)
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
	default:
		return "", fmt.Errorf("unknown sort %q (supported: relevance, recent)", raw)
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
