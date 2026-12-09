// Package agytranscript discovers and decodes Antigravity (agy) local sessions
// from conversation_summaries.db and brain/<id>/.system_generated/logs/transcript.jsonl.
package agytranscript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/danhper/indexed-sessions/sessions/sqliteread"
)

// ToolCall represents one tool invocation recorded in a PLANNER_RESPONSE step.
type ToolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

// Step represents one decoded JSONL line from transcript.jsonl.
type Step struct {
	StepIndex       int        `json:"step_index"`
	Type            string     `json:"type"`
	Status          string     `json:"status,omitempty"`
	Source          string     `json:"source,omitempty"`
	CreatedAt       string     `json:"created_at,omitempty"`
	Content         string     `json:"content,omitempty"`
	Thinking        string     `json:"thinking,omitempty"`
	Model           string     `json:"model,omitempty"`
	InputTokens     int64      `json:"input_tokens,omitempty"`
	OutputTokens    int64      `json:"output_tokens,omitempty"`
	CacheReadTokens int64      `json:"cache_read_tokens,omitempty"`
	ToolCalls       []ToolCall `json:"tool_calls,omitempty"`
	TruncatedFields []string   `json:"truncated_fields,omitempty"`
}

// ParsedTime parses CreatedAt into a UTC time.Time if present and valid.
func (s Step) ParsedTime() (time.Time, bool) {
	return parseTime(s.CreatedAt)
}

// Summary holds session metadata read from Antigravity's conversation_summaries.db.
type Summary struct {
	ConversationID       string    `json:"conversation_id"`
	Title                string    `json:"title,omitempty"`
	Preview              string    `json:"preview,omitempty"`
	StepCount            int64     `json:"step_count,omitempty"`
	LastModifiedTime     time.Time `json:"last_modified_time,omitempty"`
	WorkspaceURIs        []string  `json:"workspace_uris,omitempty"`
	WorkingDir           string    `json:"working_dir,omitempty"`
	Status               string    `json:"status,omitempty"`
	Source               string    `json:"source,omitempty"`
	ProjectID            string    `json:"project_id,omitempty"`
	AgentName            string    `json:"agent_name,omitempty"`
	ParentConversationID string    `json:"parent_conversation_id,omitempty"`
	GroupID              string    `json:"group_id,omitempty"`
}

// Transcript is a decoded Antigravity conversation ready for session mapping.
type Transcript struct {
	ConversationID string   `json:"conversation_id"`
	Path           string   `json:"path"`
	Summary        *Summary `json:"summary,omitempty"`
	Steps          []Step   `json:"steps"`
	TornFinalLine  bool     `json:"torn_final_line,omitempty"`
}

// DecodeFile decodes a transcript.jsonl file on disk.
func DecodeFile(path string) ([]Step, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	return Decode(f)
}

// Decode decodes an Antigravity transcript.jsonl stream. A malformed trailing
// line (such as a partial write from an active session) sets torn=true instead
// of failing the entire decode.
func Decode(r io.Reader) ([]Step, bool, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	var steps []Step
	var torn bool
	lineNo := 0
	for {
		line, err := br.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, false, err
		}
		eof := errors.Is(err, io.EOF)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			lineNo++
			var step Step
			if uerr := json.Unmarshal(trimmed, &step); uerr != nil {
				if eof {
					torn = true
					break
				}
				return nil, false, fmt.Errorf("line %d: %w", lineNo, uerr)
			}
			steps = append(steps, step)
		}
		if eof {
			break
		}
	}
	return steps, torn, nil
}

// ReadSummaries reads all rows from an Antigravity conversation_summaries.db
// using read-only WAL-safe sqliteread.
func ReadSummaries(dbPath string) (map[string]Summary, error) {
	db, err := sqliteread.Open(dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	tables := db.Tables()
	var cols []string
	for _, tbl := range tables {
		if tbl.Name == "conversation_summaries" {
			cols = tbl.Columns
			break
		}
	}
	if len(cols) == 0 {
		return map[string]Summary{}, nil
	}

	colIdx := make(map[string]int, len(cols))
	for i, c := range cols {
		colIdx[c] = i
	}
	getStr := func(row sqliteread.Row, name string) string {
		i, ok := colIdx[name]
		if !ok || i >= len(row.Values) || row.Values[i] == nil {
			return ""
		}
		switch v := row.Values[i].(type) {
		case string:
			return v
		case []byte:
			return string(v)
		default:
			return fmt.Sprint(v)
		}
	}
	getInt := func(row sqliteread.Row, name string) int64 {
		i, ok := colIdx[name]
		if !ok || i >= len(row.Values) || row.Values[i] == nil {
			return 0
		}
		if v, ok := row.Values[i].(int64); ok {
			return v
		}
		return 0
	}

	out := make(map[string]Summary)
	err = db.Scan("conversation_summaries", func(row sqliteread.Row) error {
		id := getStr(row, "conversation_id")
		if id == "" {
			return nil
		}
		s := Summary{
			ConversationID:       id,
			Title:                strings.TrimSpace(getStr(row, "title")),
			Preview:              strings.TrimSpace(getStr(row, "preview")),
			StepCount:            getInt(row, "step_count"),
			Status:               getStr(row, "status"),
			Source:               getStr(row, "source"),
			ProjectID:            getStr(row, "project_id"),
			AgentName:            getStr(row, "agent_name"),
			ParentConversationID: getStr(row, "parent_conversation_id"),
			GroupID:              getStr(row, "group_id"),
		}
		if rawTime := getStr(row, "last_modified_time"); rawTime != "" {
			if t, ok := parseTime(rawTime); ok && t.Year() > 1970 {
				s.LastModifiedTime = t
			}
		}
		if rawURIs := getStr(row, "workspace_uris"); rawURIs != "" {
			var uris []string
			if json.Unmarshal([]byte(rawURIs), &uris) == nil {
				s.WorkspaceURIs = uris
				for _, u := range uris {
					if p := uriToPath(u); p != "" {
						s.WorkingDir = p
						break
					}
				}
			}
		}
		out[id] = s
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DefaultRoots returns candidate Antigravity app-data roots that exist on disk.
func DefaultRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	var candidates []string
	candidates = append(candidates,
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(home, ".gemini", "antigravity-cli"),
	)

	var orcaBases []string
	switch runtime.GOOS {
	case "darwin":
		orcaBases = append(orcaBases, filepath.Join(home, "Library", "Application Support", "orca", "agy-sessions"))
	case "linux":
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
			orcaBases = append(orcaBases, filepath.Join(xdg, "orca", "agy-sessions"))
		}
		orcaBases = append(orcaBases,
			filepath.Join(home, ".local", "share", "orca", "agy-sessions"),
			filepath.Join(home, ".config", "orca", "agy-sessions"),
		)
	}
	for _, base := range orcaBases {
		entries, err := os.ReadDir(base)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				candidates = append(candidates, filepath.Join(base, e.Name()))
			}
		}
	}

	var roots []string
	seen := map[string]bool{}
	for _, c := range candidates {
		c = filepath.Clean(c)
		if seen[c] {
			continue
		}
		if info, err := os.Stat(c); err == nil && info.IsDir() {
			seen[c] = true
			roots = append(roots, c)
		}
	}
	sort.Strings(roots)
	return roots
}

// DiscoveredConversation represents one Antigravity conversation found on disk.
type DiscoveredConversation struct {
	ConversationID string
	Root           string
	TranscriptPath string
	SummariesDB    string
	Summary        *Summary
	ModifiedAt     time.Time
}

// Discover scans roots (or DefaultRoots() when empty) for Antigravity
// conversations modified at or after since.
func Discover(roots []string, since time.Time) ([]DiscoveredConversation, error) {
	if len(roots) == 0 {
		roots = DefaultRoots()
	}
	var out []DiscoveredConversation
	seen := map[string]bool{}
	for _, root := range roots {
		summariesDB := filepath.Join(root, "conversation_summaries.db")
		var summaries map[string]Summary
		if _, err := os.Stat(summariesDB); err == nil {
			if s, err := ReadSummaries(summariesDB); err == nil {
				summaries = s
			}
		} else {
			summariesDB = ""
		}

		brainDir := filepath.Join(root, "brain")
		entries, err := os.ReadDir(brainDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			convID := entry.Name()
			txPath := filepath.Join(brainDir, convID, ".system_generated", "logs", "transcript.jsonl")
			info, err := os.Stat(txPath)
			if err != nil || info.IsDir() {
				continue
			}
			modTime := info.ModTime().UTC()
			var sumPtr *Summary
			if summaries != nil {
				if s, ok := summaries[convID]; ok {
					sCopy := s
					sumPtr = &sCopy
					if s.LastModifiedTime.After(modTime) {
						modTime = s.LastModifiedTime.UTC()
					}
				}
			}
			if !since.IsZero() && modTime.Before(since) {
				continue
			}
			if seen[convID] {
				continue
			}
			seen[convID] = true
			out = append(out, DiscoveredConversation{
				ConversationID: convID,
				Root:           root,
				TranscriptPath: txPath,
				SummariesDB:    summariesDB,
				Summary:        sumPtr,
				ModifiedAt:     modTime,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ModifiedAt.Equal(out[j].ModifiedAt) {
			return out[i].ModifiedAt.Before(out[j].ModifiedAt)
		}
		return out[i].ConversationID < out[j].ConversationID
	})
	return out, nil
}

func uriToPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "file://") {
		if u, err := url.Parse(raw); err == nil && u.Path != "" {
			return filepath.Clean(u.Path)
		}
		return filepath.Clean(strings.TrimPrefix(raw, "file://"))
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw)
	}
	return ""
}

func parseTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999+00:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
