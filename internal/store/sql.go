package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// DefaultSQLMaxRows and DefaultSQLMaxCellChars are the default safety bounds
// applied by `isess sql` to keep accidental broad queries compact.
const (
	DefaultSQLMaxRows      = 100
	DefaultSQLMaxCellChars = 500
)

// SQLOptions configures read-only SQL query execution.
type SQLOptions struct {
	// MaxRows caps the number of rows returned. <= 0 means unlimited.
	MaxRows int
	// MaxCellChars caps the rune length of each string cell. <= 0 means unlimited.
	MaxCellChars int
}

// SQLResult holds the tabular output of a read-only SQL query.
type SQLResult struct {
	Columns        []string `json:"columns"`
	Rows           [][]any  `json:"rows"`
	RowCount       int      `json:"row_count"`
	Truncated      bool     `json:"truncated,omitempty"`
	CellsTruncated int      `json:"cells_truncated,omitempty"`
}

// OpenReadOnly opens an existing SQLite database strictly in read-only mode
// (`mode=ro` + `PRAGMA query_only = ON`) without running schema migrations.
func OpenReadOnly(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" {
		if _, err := os.Stat(path); err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("database %s does not exist (run `isess index` first)", path)
			}
			return nil, fmt.Errorf("checking database %s: %w", path, err)
		}
		absPath, err := filepath.Abs(path)
		if err != nil {
			return nil, fmt.Errorf("resolving database path %s: %w", path, err)
		}
		slashPath := filepath.ToSlash(absPath)
		if !strings.HasPrefix(slashPath, "/") {
			slashPath = "/" + slashPath
		}
		dsn = (&url.URL{
			Scheme:   "file",
			Path:     slashPath,
			RawQuery: "mode=ro",
		}).String()
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite read-only %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA query_only = ON;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA temp_store = MEMORY;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			db.Close()
			return nil, fmt.Errorf("applying %q: %w", p, err)
		}
	}

	return &Store{db: db, path: path, readOnly: true}, nil
}

// QuerySQL executes a single read-only SQL query and returns bounded results.
func (s *Store) QuerySQL(ctx context.Context, query string, opts SQLOptions) (*SQLResult, error) {
	trimmed := strings.TrimSpace(query)
	if err := validateReadOnlySQL(trimmed); err != nil {
		return nil, err
	}

	// Enforce SQLite-level query_only even when QuerySQL is called on a
	// writable *Store (e.g. :memory: in tests). Single-connection pool makes
	// toggling this around the query race-free.
	if !s.readOnly {
		if _, err := s.db.ExecContext(ctx, "PRAGMA query_only = ON;"); err != nil {
			return nil, fmt.Errorf("enabling read-only mode: %w", err)
		}
		defer func() {
			_, _ = s.db.Exec("PRAGMA query_only = OFF;")
		}()
	}

	rows, err := s.db.QueryContext(ctx, trimmed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	if cols == nil {
		cols = []string{}
	}

	res := &SQLResult{
		Columns: cols,
		Rows:    [][]any{},
	}

	raw := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range raw {
		ptrs[i] = &raw[i]
	}

	for rows.Next() {
		if opts.MaxRows > 0 && len(res.Rows) >= opts.MaxRows {
			res.Truncated = true
			break
		}
		for i := range raw {
			raw[i] = nil
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make([]any, len(cols))
		for i, v := range raw {
			val, truncated := normalizeSQLCell(v, opts.MaxCellChars)
			if truncated {
				res.CellsTruncated++
			}
			row[i] = val
		}
		res.Rows = append(res.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	res.RowCount = len(res.Rows)
	return res, nil
}

// SchemaDoc returns the queryable SQLite schema and concise notes for writing
// queries with `isess sql`.
func SchemaDoc() string {
	return strings.TrimSpace(`
-- Queryable tables in the isess SQLite database:

CREATE TABLE sessions (
	id                TEXT PRIMARY KEY,          -- "<agent>:<native_id>"
	agent             TEXT NOT NULL,             -- claude_code | codex | cursor | antigravity
	account           TEXT NOT NULL DEFAULT '',  -- optional account name (e.g. work, personal)
	native_id         TEXT NOT NULL,
	machine_id        TEXT NOT NULL,
	machine_name      TEXT NOT NULL DEFAULT '',
	title             TEXT NOT NULL DEFAULT '',
	workspace_path    TEXT NOT NULL DEFAULT '',
	repo_name         TEXT NOT NULL DEFAULT '',
	git_branch        TEXT NOT NULL DEFAULT '',
	model             TEXT NOT NULL DEFAULT '',
	started_at        INTEGER NOT NULL DEFAULT 0, -- Unix milliseconds
	updated_at        INTEGER NOT NULL DEFAULT 0, -- Unix milliseconds
	message_count     INTEGER NOT NULL DEFAULT 0,
	input_tokens      INTEGER NOT NULL DEFAULT 0,
	output_tokens     INTEGER NOT NULL DEFAULT 0,
	cache_read_tokens INTEGER NOT NULL DEFAULT 0,
	files_touched     TEXT NOT NULL DEFAULT '[]', -- JSON array of file paths
	content_hash      TEXT NOT NULL,
	source_path       TEXT NOT NULL DEFAULT '',
	is_local          INTEGER NOT NULL DEFAULT 1,
	sync_enabled      INTEGER NOT NULL DEFAULT 1
);

CREATE TABLE messages (
	id            INTEGER PRIMARY KEY AUTOINCREMENT,
	session_id    TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
	seq           INTEGER NOT NULL,              -- 1-based message sequence in session
	role          TEXT NOT NULL,                 -- user | assistant | tool | system
	content       TEXT NOT NULL DEFAULT '',
	thinking      TEXT NOT NULL DEFAULT '',
	tool_name     TEXT NOT NULL DEFAULT '',
	tool_verb     TEXT NOT NULL DEFAULT '',
	tool_summary  TEXT NOT NULL DEFAULT '',
	tool_input    TEXT NOT NULL DEFAULT '',
	tool_output   TEXT NOT NULL DEFAULT '',
	model         TEXT NOT NULL DEFAULT '',
	timestamp     INTEGER NOT NULL DEFAULT 0,    -- Unix milliseconds
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	UNIQUE(session_id, seq)
);

CREATE VIRTUAL TABLE messages_fts USING fts5(
	session_id UNINDEXED,
	seq UNINDEXED,
	role UNINDEXED,
	title,        -- col 3 (populated on seq = 1, or seq = 0 for empty sessions)
	workspace,    -- col 4 (populated on seq = 1, or seq = 0 for empty sessions)
	content,      -- col 5
	tool_summary, -- col 6 (also indexes tool_input and tool_output)
	tokenize = 'porter unicode61 remove_diacritics 2'
);

-- Notes:
--   * Timestamps are Unix milliseconds: datetime(updated_at/1000, 'unixepoch')
--     and (unixepoch('now') - 7*86400) * 1000 for 7 days ago.
--   * files_touched is a JSON array:
--     EXISTS (SELECT 1 FROM json_each(s.files_touched) WHERE value LIKE '%store.go%')
--   * messages_fts.rowid = messages.id (negated sessions.rowid for an empty session's title row),
--     so one session's rows can be searched with: messages_fts MATCH ? AND rowid BETWEEN lo AND hi.
--   * Tokenizer is porter-stemmed: "wipe" also matches "wiped", "wiping".
--   * Cross-message AND in one session: INTERSECT two messages_fts SELECTs on session_id.
--   * Quote punctuation in FTS5 expressions: messages_fts MATCH '"state.vscdb"'
--   * Snippet example: snippet(messages_fts, 5, '«', '»', '…', 20)
`) + "\n"
}

func normalizeSQLCell(v any, maxChars int) (any, bool) {
	switch val := v.(type) {
	case nil:
		return nil, false
	case []byte:
		var s string
		if utf8.Valid(val) {
			s = string(val)
		} else {
			s = fmt.Sprintf("0x%x", val)
		}
		return truncateSQLString(s, maxChars)
	case string:
		return truncateSQLString(val, maxChars)
	case time.Time:
		return val.UTC().Format(time.RFC3339), false
	default:
		return val, false
	}
}

func truncateSQLString(s string, maxChars int) (string, bool) {
	if maxChars <= 0 || len(s) <= maxChars {
		return s, false
	}
	count := 0
	for i := range s {
		if count == maxChars {
			return s[:i] + "…", true
		}
		count++
	}
	return s, false
}

var readOnlyPragmas = map[string]bool{
	"TABLE_INFO":       true,
	"TABLE_XINFO":      true,
	"TABLE_LIST":       true,
	"INDEX_LIST":       true,
	"INDEX_INFO":       true,
	"INDEX_XINFO":      true,
	"FOREIGN_KEY_LIST": true,
	"DATABASE_LIST":    true,
	"COMPILE_OPTIONS":  true,
	"COLLATION_LIST":   true,
	"FUNCTION_LIST":    true,
	"MODULE_LIST":      true,
	"PRAGMA_LIST":      true,
}

// validateReadOnlySQL ensures the query is a single read-only SQL statement.
// This complements SQLite's mode=ro and PRAGMA query_only = ON.
func validateReadOnlySQL(query string) error {
	var firstWord, secondWord string
	sawSemicolon := false
	hasEquals := false

	i := 0
	n := len(query)
	for i < n {
		ch := query[i]

		// Skip whitespace.
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' {
			i++
			continue
		}
		// Line comment: -- ... \n
		if ch == '-' && i+1 < n && query[i+1] == '-' {
			i += 2
			for i < n && query[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment: /* ... */
		if ch == '/' && i+1 < n && query[i+1] == '*' {
			i += 2
			for i+1 < n && !(query[i] == '*' && query[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}

		// Any non-whitespace/non-comment token after a semicolon means multiple statements.
		if sawSemicolon {
			return errors.New("multiple SQL statements are not allowed")
		}

		if ch == ';' {
			sawSemicolon = true
			i++
			continue
		}

		// Quoted string or identifier: '...', "...", `...`
		if ch == '\'' || ch == '"' || ch == '`' {
			quote := ch
			i++
			for i < n {
				if query[i] == quote {
					if i+1 < n && query[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		// Bracket-quoted identifier: [...]
		if ch == '[' {
			i++
			for i < n && query[i] != ']' {
				i++
			}
			if i < n {
				i++
			}
			continue
		}

		if ch == '=' {
			hasEquals = true
			i++
			continue
		}

		// Bare keyword / identifier.
		if unicode.IsLetter(rune(ch)) || ch == '_' {
			start := i
			for i < n && (unicode.IsLetter(rune(query[i])) || unicode.IsDigit(rune(query[i])) || query[i] == '_') {
				i++
			}
			word := strings.ToUpper(query[start:i])
			if firstWord == "" {
				firstWord = word
			} else if secondWord == "" {
				secondWord = word
			}
			continue
		}

		i++
	}

	if firstWord == "" {
		return errors.New("empty SQL query")
	}
	switch firstWord {
	case "SELECT", "WITH", "VALUES", "EXPLAIN":
		return nil
	case "PRAGMA":
		if hasEquals || !readOnlyPragmas[secondWord] {
			return fmt.Errorf("PRAGMA %s is not allowed in read-only mode", secondWord)
		}
		return nil
	default:
		return fmt.Errorf("only read-only SQL queries (SELECT, WITH, VALUES, EXPLAIN, read-only PRAGMA) are allowed, got %s", firstWord)
	}
}
