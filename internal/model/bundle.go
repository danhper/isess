// Package model defines the normalized indexed session representation shared
// between the local SQLite store, session parsers, and cross-machine sync.
package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const BundleVersion = 1

const (
	OpUpsert = "upsert"
	OpDelete = "delete"
)

// Canonical agent identifiers stored in SQLite and sync archives.
const (
	AgentClaudeCode  = "claude_code"
	AgentCodex       = "codex"
	AgentCursor      = "cursor"
	AgentAntigravity = "antigravity"
)

// AllAgents lists every supported agent in canonical order.
var AllAgents = []string{
	AgentClaudeCode,
	AgentCodex,
	AgentCursor,
	AgentAntigravity,
}

// ParseAgent normalizes a user-supplied agent name or alias to a canonical agent slug.
func ParseAgent(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude", "claude-code", "claude_code", "claudecode":
		return AgentClaudeCode, true
	case "codex", "openai-codex":
		return AgentCodex, true
	case "cursor", "cursor_ide", "cursor_cli", "cursor-cli":
		return AgentCursor, true
	case "agy", "antigravity", "gemini":
		return AgentAntigravity, true
	default:
		return "", false
	}
}

// ShortAgent returns the compact display name for tables and fzf output.
func ShortAgent(agent string) string {
	switch agent {
	case AgentClaudeCode:
		return "claude"
	case AgentAntigravity:
		return "agy"
	default:
		return agent
	}
}

// ConfigAgentKey returns the human-friendly config key for an agent slug.
func ConfigAgentKey(agent string) string {
	if agent == AgentClaudeCode {
		return "claude"
	}
	return agent
}

// Session is the normalized metadata record for one agent session.
type Session struct {
	ID              string   `json:"id"` // "<agent>:<native_id>"
	Agent           string   `json:"agent"`
	Account         string   `json:"account,omitempty"` // optional named account (e.g. "work", "personal")
	NativeID        string   `json:"native_id"`
	MachineID       string   `json:"machine_id"`
	MachineName     string   `json:"machine_name,omitempty"`
	Title           string   `json:"title,omitempty"`
	WorkspacePath   string   `json:"workspace_path,omitempty"`
	RepoName        string   `json:"repo_name,omitempty"`
	GitBranch       string   `json:"git_branch,omitempty"`
	Model           string   `json:"model,omitempty"`
	StartedAt       int64    `json:"started_at"` // unix ms
	UpdatedAt       int64    `json:"updated_at"` // unix ms
	MessageCount    int      `json:"message_count"`
	InputTokens     int64    `json:"input_tokens,omitempty"`
	OutputTokens    int64    `json:"output_tokens,omitempty"`
	CacheReadTokens int64    `json:"cache_read_tokens,omitempty"`
	FilesTouched    []string `json:"files_touched,omitempty"`
	ContentHash     string   `json:"content_hash"`
	SourcePath      string   `json:"-"` // strictly local; omitted from sync & hash
	IsLocal         bool     `json:"-"`
	NoSync          bool     `json:"-"` // strictly local; true disables pushing to remote sync store
}

// Message is one normalized turn or tool event inside a Session.
type Message struct {
	Seq          int    `json:"seq"`
	Role         string `json:"role"` // "user" | "assistant" | "tool" | "system"
	Content      string `json:"content,omitempty"`
	Thinking     string `json:"thinking,omitempty"`
	ToolName     string `json:"tool_name,omitempty"`
	ToolVerb     string `json:"tool_verb,omitempty"`
	ToolSummary  string `json:"tool_summary,omitempty"`
	ToolInput    string `json:"tool_input,omitempty"`  // every string argument of the tool call, for full-text search
	ToolOutput   string `json:"tool_output,omitempty"` // full result (or error) text of the tool call, for full-text search
	Model        string `json:"model,omitempty"`
	Timestamp    int64  `json:"timestamp,omitempty"` // unix ms
	InputTokens  int64  `json:"input_tokens,omitempty"`
	OutputTokens int64  `json:"output_tokens,omitempty"`
}

// SessionBundle is the unit serialized into immutable sync delta/compacted files.
type SessionBundle struct {
	V         int       `json:"v"`
	Op        string    `json:"op"` // "upsert" | "delete"
	SessionID string    `json:"session_id,omitempty"`
	DeletedAt int64     `json:"deleted_at,omitempty"`
	Session   *Session  `json:"session,omitempty"`
	Messages  []Message `json:"messages,omitempty"`
}

// FinalizeOptions controls how a parsed session is normalized into a SessionBundle.
type FinalizeOptions struct {
	MachineID   string
	MachineName string
	Account     string
	NoSync      bool
	// MaxMessageBytes caps each stored text field; 0 means 64 KiB and
	// NoLimit (-1) means unlimited.
	MaxMessageBytes int
	// KeepToolInput keeps Message.ToolInput; when false it is dropped so it is
	// neither stored, indexed, nor synced.
	KeepToolInput bool
	// KeepToolOutput does the same for Message.ToolOutput.
	KeepToolOutput bool
	// MaxToolOutputBytes caps a kept ToolOutput, within MaxMessageBytes; 0 or
	// NoLimit (-1) leave only MaxMessageBytes.
	MaxToolOutputBytes int
}

// NoLimit disables a byte cap in FinalizeOptions (and in config.toml).
const NoLimit = -1

// toolSummaryMaxBytes bounds the one-line tool summary regardless of other caps.
const toolSummaryMaxBytes = 4096

// minCap returns the tighter of two byte caps, where 0 means unlimited.
func minCap(a, b int) int {
	switch {
	case a == 0:
		return b
	case b == 0:
		return a
	default:
		return min(a, b)
	}
}

var dataURIRegex = regexp.MustCompile(`data:[a-zA-Z0-9.+-]+/[a-zA-Z0-9.+-]+;base64,[A-Za-z0-9+/=]{256,}`)

// FinalizeBundle normalizes a parsed Session and its Messages into a canonical,
// hash-stamped SessionBundle ready for SQLite storage and syncing.
func FinalizeBundle(sess *Session, rawMsgs []Message, opts FinalizeOptions) *SessionBundle {
	// Below, a byte cap of 0 means unlimited (see sanitizeText).
	maxBytes := opts.MaxMessageBytes
	switch {
	case maxBytes == 0:
		maxBytes = 64 * 1024
	case maxBytes < 0:
		maxBytes = 0
	}
	maxOutputBytes := maxBytes
	if opts.MaxToolOutputBytes > 0 {
		maxOutputBytes = minCap(opts.MaxToolOutputBytes, maxBytes)
	}

	s := *sess
	if s.ID == "" {
		s.ID = s.Agent + ":" + s.NativeID
	}
	s.Account = strings.TrimSpace(opts.Account)
	s.MachineID = opts.MachineID
	s.MachineName = opts.MachineName
	s.IsLocal = true
	s.NoSync = opts.NoSync
	s.Title = strings.TrimSpace(s.Title)
	s.GitBranch = strings.TrimSpace(s.GitBranch)
	if ws := strings.TrimSpace(s.WorkspacePath); ws != "" {
		s.WorkspacePath = filepath.Clean(ws)
	} else {
		s.WorkspacePath = ""
	}

	// Deduplicate, sort, and cap touched file paths.
	if len(s.FilesTouched) > 0 {
		fileSet := make(map[string]struct{}, len(s.FilesTouched))
		for _, p := range s.FilesTouched {
			if p = strings.TrimSpace(p); p != "" {
				fileSet[p] = struct{}{}
			}
		}
		if len(fileSet) > 0 {
			files := make([]string, 0, len(fileSet))
			for p := range fileSet {
				files = append(files, p)
			}
			sort.Strings(files)
			if len(files) > 200 {
				files = files[:200]
			}
			s.FilesTouched = files
		} else {
			s.FilesTouched = nil
		}
	}

	// Sanitize messages, assign sequential Seq, and track timestamp bounds & title.
	var messages []Message
	var firstUserPrompt string
	seq := 0
	for _, m := range rawMsgs {
		m.Content = sanitizeText(m.Content, maxBytes)
		m.Thinking = sanitizeText(m.Thinking, maxBytes)
		m.ToolSummary = sanitizeText(m.ToolSummary, minCap(maxBytes, toolSummaryMaxBytes))
		if opts.KeepToolInput {
			m.ToolInput = sanitizeText(m.ToolInput, maxBytes)
		} else {
			m.ToolInput = ""
		}
		if opts.KeepToolOutput {
			m.ToolOutput = sanitizeText(m.ToolOutput, maxOutputBytes)
		} else {
			m.ToolOutput = ""
		}
		if m.Content == "" && m.Thinking == "" && m.ToolSummary == "" && m.ToolName == "" {
			continue
		}
		seq++
		m.Seq = seq
		if m.Role == "user" && firstUserPrompt == "" && m.Content != "" {
			firstUserPrompt = m.Content
		}
		if m.Timestamp > 0 {
			if s.StartedAt == 0 || m.Timestamp < s.StartedAt {
				s.StartedAt = m.Timestamp
			}
			if m.Timestamp > s.UpdatedAt {
				s.UpdatedAt = m.Timestamp
			}
		}
		messages = append(messages, m)
	}
	if s.StartedAt == 0 {
		s.StartedAt = s.UpdatedAt
	}
	if s.Title == "" && firstUserPrompt != "" {
		s.Title = truncateUTF8(singleLine(firstUserPrompt), 120)
	}
	if s.WorkspacePath == "" && len(s.FilesTouched) > 0 {
		if inferred := inferWorkspaceFromFiles(s.FilesTouched); inferred != "" {
			s.WorkspacePath = inferred
		}
	}
	s.RepoName = DeriveRepoName(s.WorkspacePath)
	s.MessageCount = len(messages)

	bundle := &SessionBundle{
		V:         BundleVersion,
		Op:        OpUpsert,
		SessionID: s.ID,
		Session:   &s,
		Messages:  messages,
	}
	s.ContentHash = ComputeHash(bundle)
	return bundle
}

// ComputeHash produces a deterministic SHA-256 hex digest of a SessionBundle's
// canonical content (excluding ContentHash and local-only fields).
func ComputeHash(b *SessionBundle) string {
	if b == nil || b.Session == nil {
		return ""
	}
	copySess := *b.Session
	copySess.ContentHash = ""
	copySess.SourcePath = ""
	copySess.IsLocal = false
	copySess.NoSync = false

	payload := struct {
		V        int       `json:"v"`
		Session  Session   `json:"session"`
		Messages []Message `json:"messages"`
	}{
		V:        b.V,
		Session:  copySess,
		Messages: b.Messages,
	}
	raw, _ := json.Marshal(payload)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// SummarizeToolCall formats a compact single-line summary for a tool call and optional result.
func SummarizeToolCall(name string, input json.RawMessage, outputText, errText string) string {
	var parts []string
	if arg := ExtractKeyToolArg(input); arg != "" {
		parts = append(parts, fmt.Sprintf("%s(%s)", name, arg))
	} else {
		parts = append(parts, name)
	}
	if errText = strings.TrimSpace(errText); errText != "" {
		parts = append(parts, "ERROR: "+truncateUTF8(firstLines(errText, 4), 400))
	} else if outputText = strings.TrimSpace(outputText); outputText != "" {
		parts = append(parts, truncateUTF8(firstLines(outputText, 4), 400))
	}
	return strings.Join(parts, " -> ")
}

// ToolInputText flattens every string value of a JSON tool input (in key order,
// recursing into objects and arrays) into newline-separated text. Unlike
// ExtractKeyToolArg it keeps the full command, file content, or edit text, so
// that searches can match anything an agent ran or wrote.
func ToolInputText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	var parts []string
	var walk func(any)
	walk = func(v any) {
		switch t := v.(type) {
		case string:
			if t = strings.TrimSpace(t); t != "" {
				parts = append(parts, t)
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(t[k])
			}
		}
	}
	walk(v)
	return strings.Join(parts, "\n")
}

// ToolOutputText joins a tool call's result and error text.
func ToolOutputText(outputText, errText string) string {
	return strings.TrimSpace(strings.TrimSpace(outputText) + "\n" + strings.TrimSpace(errText))
}

// ExtractKeyToolArg pulls the most descriptive string argument from a JSON tool input.
func ExtractKeyToolArg(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	for _, k := range []string{
		"command", "cmd", "CommandLine",
		"file_path", "path", "Path", "TargetFile", "AbsolutePath",
		"pattern", "query", "Query", "SearchPath",
		"url", "Url", "description", "toolSummary",
	} {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return truncateUTF8(singleLine(v), 180)
		}
	}
	return ""
}

// DeriveRepoName resolves a cross-machine normalized repository name from a
// workspace path (e.g. "danhper/isess" from git origin remote, or
// the git root / directory basename as fallback).
func DeriveRepoName(workspacePath string) string {
	ws := strings.TrimSpace(workspacePath)
	if ws == "" {
		return ""
	}
	ws = filepath.Clean(ws)

	for dir := ws; ; {
		gitPath := filepath.Join(dir, ".git")
		if info, err := os.Stat(gitPath); err == nil {
			gitDir := resolveGitDir(dir, gitPath, info)
			if slug := parseGitRemoteSlug(filepath.Join(gitDir, "config")); slug != "" {
				return slug
			}
			return filepath.Base(dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	base := filepath.Base(ws)
	if base == "." || base == string(filepath.Separator) {
		return ""
	}
	return base
}

func resolveGitDir(dir, gitPath string, info os.FileInfo) string {
	if info.IsDir() {
		return gitPath
	}
	data, err := os.ReadFile(gitPath)
	if err != nil {
		return gitPath
	}
	line := strings.TrimSpace(string(data))
	if !strings.HasPrefix(line, "gitdir:") {
		return gitPath
	}
	target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	gitDir := filepath.Clean(target)
	if cd, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
		common := strings.TrimSpace(string(cd))
		if !filepath.IsAbs(common) {
			common = filepath.Join(gitDir, common)
		}
		gitDir = filepath.Clean(common)
	}
	return gitDir
}

func inferWorkspaceFromFiles(files []string) string {
	counts := make(map[string]int)
	for _, raw := range files {
		p := filepath.Clean(strings.TrimSpace(raw))
		if !filepath.IsAbs(p) || isAgentMetaPath(p) {
			continue
		}
		dir := p
		if info, err := os.Stat(p); err != nil || !info.IsDir() {
			dir = filepath.Dir(p)
		}
		if root := findGitRoot(dir); root != "" {
			counts[root]++
		}
	}
	best, bestCount := "", 0
	for root, n := range counts {
		if n > bestCount || (n == bestCount && (best == "" || root < best)) {
			best, bestCount = root, n
		}
	}
	return best
}

func isAgentMetaPath(p string) bool {
	slashed := filepath.ToSlash(p)
	for _, marker := range []string{"/.gemini/", "/.claude/", "/.codex/", "/.cursor/"} {
		if strings.Contains(slashed, marker) {
			return true
		}
	}
	return false
}

func findGitRoot(startDir string) string {
	for dir := filepath.Clean(startDir); ; {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func parseGitRemoteSlug(configPath string) string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	inOrigin := false
	for _, line := range strings.Split(string(data), "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			inOrigin = strings.EqualFold(t, `[remote "origin"]`)
			continue
		}
		if inOrigin && strings.HasPrefix(t, "url") {
			if _, val, ok := strings.Cut(t, "="); ok {
				return normalizeRemoteURL(strings.TrimSpace(val))
			}
		}
	}
	return ""
}

func normalizeRemoteURL(raw string) string {
	raw = strings.TrimSuffix(strings.TrimSpace(raw), ".git")
	if raw == "" {
		return ""
	}
	if idx := strings.Index(raw, ":"); idx > 0 && !strings.Contains(raw[:idx], "/") {
		return lastTwoSegments(strings.TrimPrefix(raw[idx+1:], "/"))
	}
	if idx := strings.Index(raw, "://"); idx >= 0 {
		rest := raw[idx+3:]
		if slash := strings.Index(rest, "/"); slash >= 0 {
			return lastTwoSegments(rest[slash+1:])
		}
	}
	return lastTwoSegments(raw)
}

func lastTwoSegments(p string) string {
	p = strings.Trim(p, "/")
	if p == "" {
		return ""
	}
	segs := strings.Split(p, "/")
	if len(segs) >= 2 {
		return segs[len(segs)-2] + "/" + segs[len(segs)-1]
	}
	return segs[0]
}

func singleLine(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		s = s[:idx]
	}
	return strings.Join(strings.Fields(s), " ")
}

func firstLines(s string, maxLines int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func sanitizeText(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if strings.Contains(s, ";base64,") {
		s = dataURIRegex.ReplaceAllString(s, "[base64-data-omitted]")
	}
	if maxBytes > 0 && len(s) > maxBytes {
		s = truncateUTF8(s, maxBytes) + "\n…[truncated]"
	}
	return s
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return strings.TrimSpace(s[:i])
}
