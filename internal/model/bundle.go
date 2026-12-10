// Package model defines the normalized indexed session representation shared
// between the local SQLite store and the cross-machine sync engine.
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
	"time"
	"unicode/utf8"

	cmodel "github.com/danhper/isess/sessions/collector/model"
	"github.com/danhper/isess/sessions/session"
)

const BundleVersion = 1

const (
	OpUpsert = "upsert"
	OpDelete = "delete"
)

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

// FlattenOptions controls how a session.Graph is flattened into a SessionBundle.
type FlattenOptions struct {
	MachineID       string
	MachineName     string
	Account         string
	NoSync          bool
	MaxMessageBytes int
}

var dataURIRegex = regexp.MustCompile(`data:[a-zA-Z0-9.+-]+/[a-zA-Z0-9.+-]+;base64,[A-Za-z0-9+/=]{256,}`)

// FromGraph converts a discovered session and its mapped session.Graph into a
// canonical, hash-stamped SessionBundle ready for SQLite storage and syncing.
func FromGraph(disc cmodel.Session, g *session.Graph, opts FlattenOptions) *SessionBundle {
	maxBytes := opts.MaxMessageBytes
	if maxBytes <= 0 {
		maxBytes = 64 * 1024
	}

	agent := string(disc.Source)
	nativeID := disc.SessionID
	if nativeID == "" {
		if root := g.Root(); root != nil {
			nativeID = root.ID
		}
	}
	id := agent + ":" + nativeID

	sess := &Session{
		ID:            id,
		Agent:         agent,
		Account:       strings.TrimSpace(opts.Account),
		NativeID:      nativeID,
		MachineID:     opts.MachineID,
		MachineName:   opts.MachineName,
		WorkspacePath: disc.WorkingDir,
		SourcePath:    disc.Path,
		IsLocal:       true,
		NoSync:        opts.NoSync,
	}

	root := g.Root()
	if root != nil {
		if root.Title != nil && strings.TrimSpace(*root.Title) != "" {
			sess.Title = strings.TrimSpace(*root.Title)
		}
		if root.WorkingDir != nil && strings.TrimSpace(*root.WorkingDir) != "" {
			sess.WorkspacePath = filepath.Clean(*root.WorkingDir)
		}
		if root.GitBranch != nil && strings.TrimSpace(*root.GitBranch) != "" {
			sess.GitBranch = strings.TrimSpace(*root.GitBranch)
		}
		if root.StartedAt != nil && !root.StartedAt.IsZero() {
			sess.StartedAt = root.StartedAt.UTC().UnixMilli()
		}
		if root.EndedAt != nil && !root.EndedAt.IsZero() {
			sess.UpdatedAt = root.EndedAt.UTC().UnixMilli()
		}
	}
	if sess.UpdatedAt == 0 && !disc.ModifiedAt.IsZero() {
		sess.UpdatedAt = disc.ModifiedAt.UTC().UnixMilli()
	}
	if sess.StartedAt == 0 {
		sess.StartedAt = sess.UpdatedAt
	}

	// Index graph children by owner for deterministic chronological assembly.
	invByInput := make(map[string][]session.ModelInvocation)
	invByID := make(map[string]session.ModelInvocation)
	var latestModel string
	for _, inv := range g.ModelInvocations {
		invByInput[inv.UserInputID] = append(invByInput[inv.UserInputID], inv)
		invByID[inv.ID] = inv
		sess.InputTokens += inv.InputTokens
		sess.OutputTokens += inv.OutputTokens
		sess.CacheReadTokens += inv.CacheReadTokens
		if inv.Model != nil && *inv.Model != "" {
			latestModel = *inv.Model
		}
	}
	if sess.InputTokens == 0 && sess.OutputTokens == 0 {
		for _, tu := range g.TokenUsage {
			if tu.InputTokens != nil {
				sess.InputTokens += *tu.InputTokens
			}
			if tu.OutputTokens != nil {
				sess.OutputTokens += *tu.OutputTokens
			}
			if tu.CacheReadTokens != nil {
				sess.CacheReadTokens += *tu.CacheReadTokens
			}
			if latestModel == "" && tu.Model != nil && *tu.Model != "" {
				latestModel = *tu.Model
			}
		}
	}
	sess.Model = latestModel

	msgsByInv := make(map[string][]session.AssistantMessage)
	for _, am := range g.AssistantMessages {
		msgsByInv[am.ModelInvocationID] = append(msgsByInv[am.ModelInvocationID], am)
	}
	toolsByInv := make(map[string][]session.ToolUse)
	for _, tu := range g.ToolUses {
		toolsByInv[tu.ModelInvocationID] = append(toolsByInv[tu.ModelInvocationID], tu)
	}
	resultByTool := make(map[string]session.ToolResult)
	for _, tr := range g.ToolResults {
		resultByTool[tr.ToolUseID] = tr
	}

	// Collect unique touched file paths (capped for compactness).
	fileSet := make(map[string]struct{})
	for _, ft := range g.FileTouches {
		if p := strings.TrimSpace(ft.Path); p != "" {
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
		sess.FilesTouched = files
	}

	// Order sessions parent-before-child (already guaranteed by Graph, keep map of order).
	sessionOrder := make(map[string]int, len(g.Sessions))
	for i, s := range g.Sessions {
		sessionOrder[s.ID] = i
	}

	inputs := make([]session.UserInput, len(g.UserInputs))
	copy(inputs, g.UserInputs)
	sort.SliceStable(inputs, func(i, j int) bool {
		oi, oj := sessionOrder[inputs[i].SessionID], sessionOrder[inputs[j].SessionID]
		if oi != oj {
			return oi < oj
		}
		return inputs[i].Ordinal < inputs[j].Ordinal
	})

	var messages []Message
	seq := 0
	var firstHumanPrompt string

	appendMsg := func(m Message) {
		m.Content = sanitizeText(m.Content, maxBytes)
		m.Thinking = sanitizeText(m.Thinking, maxBytes)
		m.ToolSummary = sanitizeText(m.ToolSummary, min(maxBytes, 4096))
		if m.Content == "" && m.Thinking == "" && m.ToolSummary == "" && m.ToolName == "" {
			return
		}
		seq++
		m.Seq = seq
		if m.Timestamp > 0 {
			if sess.StartedAt == 0 || m.Timestamp < sess.StartedAt {
				sess.StartedAt = m.Timestamp
			}
			if m.Timestamp > sess.UpdatedAt {
				sess.UpdatedAt = m.Timestamp
			}
		}
		messages = append(messages, m)
	}

	for _, ui := range inputs {
		role := "user"
		if ui.Origin == session.OriginSystem {
			role = "system"
		}
		text := strings.TrimSpace(ui.Text)
		if text != "" {
			if role == "user" && ui.Origin == session.OriginHuman && firstHumanPrompt == "" {
				firstHumanPrompt = text
			}
			appendMsg(Message{
				Role:      role,
				Content:   text,
				Timestamp: timeMillis(ui.TriggeredAt),
			})
		}

		for _, inv := range invByInput[ui.ID] {
			modelName := ""
			if inv.Model != nil {
				modelName = *inv.Model
			}
			ams := msgsByInv[inv.ID]
			for idx, am := range ams {
				var content, thinking string
				if am.Text != nil {
					content = strings.TrimSpace(*am.Text)
				}
				if len(am.Content) > 0 {
					thinking = extractThinking(am.Content)
					if content == "" {
						content = extractFallbackText(am.Content)
					}
				}
				ts := timeMillis(am.Timestamp)
				if ts == 0 {
					ts = timeMillis(inv.StartedAt)
				}
				m := Message{
					Role:      "assistant",
					Content:   content,
					Thinking:  thinking,
					Model:     modelName,
					Timestamp: ts,
				}
				if idx == 0 {
					m.InputTokens = inv.InputTokens
					m.OutputTokens = inv.OutputTokens
				}
				appendMsg(m)
			}

			for _, tu := range toolsByInv[inv.ID] {
				tr, hasResult := resultByTool[tu.ID]
				summary := summarizeToolCall(tu, tr, hasResult)
				ts := timeMillis(tu.Timestamp)
				if ts == 0 {
					ts = timeMillis(inv.StartedAt)
				}
				appendMsg(Message{
					Role:        "tool",
					ToolName:    tu.Name,
					ToolVerb:    string(tu.Verb),
					ToolSummary: summary,
					Model:       modelName,
					Timestamp:   ts,
				})
			}
		}
	}

	if sess.Title == "" && firstHumanPrompt != "" {
		sess.Title = deriveTitle(firstHumanPrompt)
	}
	if sess.WorkspacePath == "" && len(sess.FilesTouched) > 0 {
		if inferred := inferWorkspaceFromFiles(sess.FilesTouched); inferred != "" {
			sess.WorkspacePath = inferred
		}
	}
	sess.RepoName = DeriveRepoName(sess.WorkspacePath)
	sess.MessageCount = len(messages)

	bundle := &SessionBundle{
		V:         BundleVersion,
		Op:        OpUpsert,
		SessionID: sess.ID,
		Session:   sess,
		Messages:  messages,
	}
	sess.ContentHash = ComputeHash(bundle)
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

// DeriveRepoName resolves a cross-machine normalized repository name from a
// workspace path (e.g. "danhper/isess" from git origin remote, or
// the git root / directory basename as fallback).
func DeriveRepoName(workspacePath string) string {
	ws := strings.TrimSpace(workspacePath)
	if ws == "" {
		return ""
	}
	ws = filepath.Clean(ws)

	// Walk up to find a .git directory or file (for worktrees).
	dir := ws
	for {
		gitPath := filepath.Join(dir, ".git")
		info, err := os.Stat(gitPath)
		if err == nil {
			gitDir := gitPath
			if !info.IsDir() {
				if data, rerr := os.ReadFile(gitPath); rerr == nil {
					line := strings.TrimSpace(string(data))
					if strings.HasPrefix(line, "gitdir:") {
						target := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
						if !filepath.IsAbs(target) {
							target = filepath.Join(dir, target)
						}
						gitDir = filepath.Clean(target)
						// Worktree gitdir is <common>/worktrees/<name>; read commondir if present.
						if cd, cerr := os.ReadFile(filepath.Join(gitDir, "commondir")); cerr == nil {
							common := strings.TrimSpace(string(cd))
							if !filepath.IsAbs(common) {
								common = filepath.Join(gitDir, common)
							}
							gitDir = filepath.Clean(common)
						}
					}
				}
			}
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

// inferWorkspaceFromFiles infers a workspace directory from touched file paths
// by finding the most frequently touched existing git repository root. Paths
// inside agent metadata directories (~/.gemini, ~/.claude, etc.) are ignored.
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
	best := ""
	bestCount := 0
	for root, n := range counts {
		if n > bestCount || (n == bestCount && (best == "" || root < best)) {
			best = root
			bestCount = n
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
	dir := filepath.Clean(startDir)
	for {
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
			parts := strings.SplitN(t, "=", 2)
			if len(parts) == 2 {
				return normalizeRemoteURL(strings.TrimSpace(parts[1]))
			}
		}
	}
	return ""
}

func normalizeRemoteURL(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.TrimSuffix(raw, ".git")
	if raw == "" {
		return ""
	}
	// git@github.com:org/repo
	if idx := strings.Index(raw, ":"); idx > 0 && !strings.Contains(raw[:idx], "/") {
		path := strings.TrimPrefix(raw[idx+1:], "/")
		return lastTwoSegments(path)
	}
	// https://github.com/org/repo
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

func extractThinking(raw json.RawMessage) string {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		if t, ok := obj["thinking"].(string); ok {
			return strings.TrimSpace(t)
		}
	}
	var blocks []map[string]any
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b["type"] == "thinking" {
				if t, ok := b["thinking"].(string); ok && strings.TrimSpace(t) != "" {
					parts = append(parts, strings.TrimSpace(t))
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func extractFallbackText(raw json.RawMessage) string {
	var blocks []map[string]any
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b["type"] == "text" {
				if t, ok := b["text"].(string); ok && strings.TrimSpace(t) != "" {
					parts = append(parts, strings.TrimSpace(t))
				}
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

func summarizeToolCall(tu session.ToolUse, tr session.ToolResult, hasResult bool) string {
	var parts []string
	if arg := extractKeyToolArg(tu.Input); arg != "" {
		parts = append(parts, fmt.Sprintf("%s(%s)", tu.Name, arg))
	} else {
		parts = append(parts, tu.Name)
	}
	if hasResult {
		if tr.ErrorText != nil && strings.TrimSpace(*tr.ErrorText) != "" {
			parts = append(parts, "ERROR: "+truncateUTF8(firstLines(*tr.ErrorText, 4), 400))
		} else if tr.OutputText != nil && strings.TrimSpace(*tr.OutputText) != "" {
			parts = append(parts, truncateUTF8(firstLines(*tr.OutputText, 4), 400))
		}
	}
	return strings.Join(parts, " -> ")
}

func extractKeyToolArg(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return ""
	}
	priorityKeys := []string{
		"command", "cmd", "CommandLine",
		"file_path", "path", "Path", "TargetFile", "AbsolutePath",
		"pattern", "query", "Query", "SearchPath",
		"url", "Url", "description", "toolSummary",
	}
	for _, k := range priorityKeys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return truncateUTF8(singleLine(v), 180)
		}
	}
	return ""
}

func deriveTitle(prompt string) string {
	s := singleLine(prompt)
	return truncateUTF8(s, 120)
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

func timeMillis(t *time.Time) int64 {
	if t == nil || t.IsZero() {
		return 0
	}
	return t.UTC().UnixMilli()
}
