// Package sessions discovers and parses local coding-agent sessions from
// Claude Code, Codex, Cursor (IDE + Agent CLI), and Antigravity directly into
// model.SessionBundle values.
package sessions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/baum-ai/agentsessions/collector/model"
	imodel "github.com/danhper/isess/internal/model"
)

// File represents one local file or in-memory blob belonging to a discovered session.
type File struct {
	Path string
	Name string
	Data []byte
}

// Discovered describes one discovered agent session before parsing.
type Discovered struct {
	Agent      string
	SessionID  string
	Path       string
	WorkingDir string
	ModifiedAt time.Time
	Files      []File
	Kind       string // optional subtype (e.g. "cursor_cli")
}

// DiscoverOptions controls local session discovery across agents.
type DiscoverOptions struct {
	Agents             []string // empty means model.AllAgents
	Since              time.Time
	ClaudeProjectsDirs []string
	CodexHomeDirs      []string
	CursorStorePaths   []string
	CursorProjectsDirs []string
	AntigravityRoots   []string
	IncludeAgentRuns   bool
}

func (o DiscoverOptions) wants(agent string) bool {
	return len(o.Agents) == 0 || slices.Contains(o.Agents, agent)
}

// DiscoverAll scans the configured local agent stores and returns
// discovered sessions ordered by ModifiedAt along with any non-fatal warnings.
func DiscoverAll(opts DiscoverOptions) ([]Discovered, []string) {
	var out []Discovered
	var warnings []string

	if opts.wants(imodel.AgentClaudeCode) {
		cs, warns := discoverClaude(cleanDirs(opts.ClaudeProjectsDirs), opts.Since, opts.IncludeAgentRuns)
		out = append(out, cs...)
		warnings = append(warnings, warns...)
	}
	if opts.wants(imodel.AgentCodex) {
		cs, warns := discoverCodex(cleanDirs(opts.CodexHomeDirs), opts.Since, opts.IncludeAgentRuns)
		out = append(out, cs...)
		warnings = append(warnings, warns...)
	}
	if opts.wants(imodel.AgentCursor) {
		cs, warns := discoverCursor(opts.CursorStorePaths, cleanDirs(opts.CursorProjectsDirs), opts.Since)
		out = append(out, cs...)
		warnings = append(warnings, warns...)
	}
	if opts.wants(imodel.AgentAntigravity) {
		cs, warns := discoverAntigravity(opts.AntigravityRoots, opts.Since)
		out = append(out, cs...)
		warnings = append(warnings, warns...)
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].ModifiedAt.Equal(out[j].ModifiedAt) {
			return out[i].ModifiedAt.Before(out[j].ModifiedAt)
		}
		if out[i].Agent != out[j].Agent {
			return out[i].Agent < out[j].Agent
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out, warnings
}

// Parse decodes one discovered session directly into a finalized model.SessionBundle.
func Parse(d Discovered, opts imodel.FinalizeOptions) (*imodel.SessionBundle, error) {
	switch d.Agent {
	case imodel.AgentClaudeCode:
		return parseClaude(d, opts)
	case imodel.AgentCodex:
		return parseCodex(d, opts)
	case imodel.AgentCursor:
		return parseCursor(d, opts)
	case imodel.AgentAntigravity:
		return parseAntigravity(d, opts)
	default:
		return nil, fmt.Errorf("unsupported agent %q", d.Agent)
	}
}

// readJSONL reads non-empty lines from r, calling fn on each trimmed line.
// If the final line at EOF fails fn with a JSON syntax error (partial write
// from an active session), it is silently ignored.
func readJSONL(r io.Reader, fn func(line []byte, eof bool) error) error {
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		eof := errors.Is(err, io.EOF)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if ferr := fn(trimmed, eof); ferr != nil {
				if eof {
					return nil
				}
				return ferr
			}
		}
		if eof {
			return nil
		}
	}
}

func classifyToolVerb(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.Contains(n, "edit") || strings.Contains(n, "write") ||
		n == "apply_patch" || strings.Contains(n, "replace_file") || strings.Contains(n, "create_file"):
		return "edit"
	case strings.Contains(n, "read") || strings.Contains(n, "view_file") ||
		strings.Contains(n, "view_image") || strings.Contains(n, "list_dir"):
		return "read"
	case strings.Contains(n, "grep") || strings.Contains(n, "search") ||
		strings.Contains(n, "glob") || strings.Contains(n, "find_by_name") || strings.Contains(n, "fetch"):
		return "search"
	case n == "bash" || n == "shell" || n == "shell_command" || n == "exec" ||
		n == "exec_command" || n == "run_command" || strings.Contains(n, "terminal"):
		return "execute"
	case n == "agent" || n == "task" || strings.Contains(n, "subagent") || strings.Contains(n, "swarm"):
		return "spawn_subagent"
	default:
		return "other"
	}
}

func isFileVerb(verb string) bool {
	return verb == "read" || verb == "edit"
}

func extractFilePath(raw json.RawMessage) string {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, key := range []string{"file_path", "path", "Path", "TargetFile", "AbsolutePath", "FilePath", "notebook_path", "relative_workspace_path"} {
		if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseTimeMillis(raw string) int64 {
	t, ok := parseTime(raw)
	if !ok {
		return 0
	}
	return t.UnixMilli()
}

func parseTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999+00:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func isAgentRun(p string) bool {
	return model.IsAgentRun(p)
}

func cleanDirs(dirs []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, p := range dirs {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		c := filepath.Clean(p)
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}

type pendingToolCall struct {
	idx   int
	name  string
	input json.RawMessage
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func unquoteOrString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}
