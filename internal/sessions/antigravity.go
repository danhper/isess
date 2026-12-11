package sessions

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/danhper/isess/internal/model"
)

// OrcaContainerName is the directory under which Orca keeps one Antigravity
// app-data root per launched session (e.g. ~/.config/orca/agy-sessions/<hash>).
const OrcaContainerName = "agy-sessions"

// AgySummary holds session metadata read from Antigravity's conversation_summaries.db.
type AgySummary struct {
	ConversationID   string    `json:"conversation_id"`
	Title            string    `json:"title,omitempty"`
	WorkingDir       string    `json:"working_dir,omitempty"`
	LastModifiedTime time.Time `json:"last_modified_time,omitempty"`
}

// OrcaContainerDirs returns candidate Orca agy-sessions container directories for goos.
func OrcaContainerDirs(home, goos string, getenv func(string) string) []string {
	if home == "" {
		return nil
	}
	if goos == "darwin" {
		return []string{filepath.Join(home, "Library", "Application Support", "orca", OrcaContainerName)}
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if getenv != nil {
		if xdg := strings.TrimSpace(getenv("XDG_DATA_HOME")); xdg != "" {
			add(filepath.Join(xdg, "orca", OrcaContainerName))
		}
		if xdg := strings.TrimSpace(getenv("XDG_CONFIG_HOME")); xdg != "" {
			add(filepath.Join(xdg, "orca", OrcaContainerName))
		}
	}
	add(filepath.Join(home, ".local", "share", "orca", OrcaContainerName))
	add(filepath.Join(home, ".config", "orca", OrcaContainerName))
	return out
}

// DefaultAntigravityRoots returns existing Antigravity roots on disk.
func DefaultAntigravityRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	candidates := append([]string{
		filepath.Join(home, ".gemini", "antigravity"),
		filepath.Join(home, ".gemini", "antigravity-cli"),
	}, OrcaContainerDirs(home, runtime.GOOS, os.Getenv)...)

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

// IsAntigravityDataRoot reports whether dir has brain/ or conversation_summaries.db.
func IsAntigravityDataRoot(dir string) bool {
	if info, err := os.Stat(filepath.Join(dir, "brain")); err == nil && info.IsDir() {
		return true
	}
	if info, err := os.Stat(filepath.Join(dir, "conversation_summaries.db")); err == nil && !info.IsDir() {
		return true
	}
	return false
}

// IsAntigravityContainer reports whether dir holds per-session Antigravity roots.
func IsAntigravityContainer(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() || IsAntigravityDataRoot(dir) {
		return false
	}
	if filepath.Base(filepath.Clean(dir)) == OrcaContainerName {
		return true
	}
	return len(agyContainerChildren(dir)) > 0
}

func agyContainerChildren(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		child := filepath.Join(dir, e.Name())
		if IsAntigravityDataRoot(child) {
			out = append(out, child)
		}
	}
	return out
}

// ExpandAntigravityRoots replaces each container dir with its child data roots.
func ExpandAntigravityRoots(roots []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		p = filepath.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, r := range roots {
		if IsAntigravityContainer(r) {
			for _, child := range agyContainerChildren(r) {
				add(child)
			}
			continue
		}
		add(r)
	}
	return out
}

func readAgySummaries(dbPath string) (map[string]AgySummary, error) {
	db, cleanup, err := openSQLiteRO(dbPath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	rows, err := db.Query(`SELECT conversation_id, title, last_modified_time, workspace_uris FROM conversation_summaries`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]AgySummary{}
	for rows.Next() {
		var id, title, rawTime, rawURIs sql.NullString
		if rows.Scan(&id, &title, &rawTime, &rawURIs) != nil || id.String == "" {
			continue
		}
		s := AgySummary{
			ConversationID: id.String,
			Title:          strings.TrimSpace(title.String),
		}
		if rawTime.String != "" {
			if t, ok := parseTime(rawTime.String); ok && t.Year() > 1970 {
				s.LastModifiedTime = t
			}
		}
		if rawURIs.String != "" {
			var uris []string
			if json.Unmarshal([]byte(rawURIs.String), &uris) == nil {
				for _, u := range uris {
					if p := uriToPath(u); p != "" {
						s.WorkingDir = p
						break
					}
				}
			}
		}
		out[id.String] = s
	}
	return out, nil
}

func discoverAntigravity(roots []string, since time.Time) ([]Discovered, []string) {
	if len(roots) == 0 {
		return nil, nil
	}
	roots = ExpandAntigravityRoots(roots)

	var out []Discovered
	seen := map[string]bool{}
	for _, root := range roots {
		var summaries map[string]AgySummary
		summariesDB := filepath.Join(root, "conversation_summaries.db")
		if _, err := os.Stat(summariesDB); err == nil {
			if s, err := readAgySummaries(summariesDB); err == nil {
				summaries = s
			}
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
			if seen[convID] {
				continue
			}
			logsDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
			txPath, info := pickAntigravityTranscript(logsDir)
			if txPath == "" {
				continue
			}
			modTime := info.ModTime().UTC()
			files := []File{{Path: txPath, Name: filepath.Base(txPath)}}
			var wd string
			if sum, ok := summaries[convID]; ok {
				wd = sum.WorkingDir
				if sum.LastModifiedTime.After(modTime) {
					modTime = sum.LastModifiedTime.UTC()
				}
				if data, err := json.Marshal(sum); err == nil {
					files = append(files, File{Name: "summary.json", Data: data})
				}
			}
			if !since.IsZero() && modTime.Before(since) {
				continue
			}
			seen[convID] = true
			out = append(out, Discovered{
				Agent:      model.AgentAntigravity,
				SessionID:  convID,
				Path:       txPath,
				WorkingDir: wd,
				ModifiedAt: modTime,
				Files:      files,
			})
		}
	}
	return out, nil
}

// pickAntigravityTranscript prefers Antigravity's untruncated
// transcript_full.jsonl and falls back to the compact transcript.jsonl when
// only the compact file is present.
func pickAntigravityTranscript(logsDir string) (string, os.FileInfo) {
	for _, name := range []string{"transcript_full.jsonl", "transcript.jsonl"} {
		p := filepath.Join(logsDir, name)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, info
		}
	}
	return "", nil
}

func parseAntigravity(d Discovered, opts model.FinalizeOptions) (*model.SessionBundle, error) {
	var txPath string
	var summary *AgySummary
	for _, f := range d.Files {
		if f.Path != "" && txPath == "" {
			txPath = f.Path
		} else if f.Name == "summary.json" && len(f.Data) > 0 {
			var s AgySummary
			if json.Unmarshal(f.Data, &s) == nil {
				summary = &s
			}
		}
	}
	if txPath == "" {
		return nil, fmt.Errorf("antigravity session has no transcript file")
	}
	f, err := os.Open(txPath)
	if err != nil {
		return nil, fmt.Errorf("reading Antigravity transcript: %w", err)
	}
	defer f.Close()
	return ParseAntigravityReader(f, d.SessionID, txPath, d.WorkingDir, d.ModifiedAt, summary, opts)
}

// ParseAntigravityReader decodes an Antigravity transcript_full.jsonl (or
// compact transcript.jsonl) stream into a finalized SessionBundle.
func ParseAntigravityReader(
	r io.Reader,
	convID, txPath, workingDir string,
	modifiedAt time.Time,
	summary *AgySummary,
	opts model.FinalizeOptions,
) (*model.SessionBundle, error) {
	sess := &model.Session{
		Agent:         model.AgentAntigravity,
		NativeID:      convID,
		WorkspacePath: workingDir,
		SourcePath:    txPath,
	}
	if summary != nil {
		if summary.Title != "" {
			sess.Title = summary.Title
		}
		if summary.WorkingDir != "" {
			sess.WorkspacePath = summary.WorkingDir
		}
		if !summary.LastModifiedTime.IsZero() {
			sess.UpdatedAt = summary.LastModifiedTime.UTC().UnixMilli()
		}
	}
	if sess.UpdatedAt == 0 && !modifiedAt.IsZero() {
		sess.UpdatedAt = modifiedAt.UTC().UnixMilli()
	}

	isFullTranscript := filepath.Base(txPath) == "transcript_full.jsonl"

	type pendingTool struct {
		msgIdx int
		name   string
		args   json.RawMessage
	}
	var pending []pendingTool
	var msgs []model.Message

	err := readJSONL(r, func(raw []byte, eof bool) error {
		var step struct {
			Type            string `json:"type"`
			Status          string `json:"status"`
			Source          string `json:"source"`
			CreatedAt       string `json:"created_at"`
			Content         string `json:"content"`
			Thinking        string `json:"thinking"`
			Model           string `json:"model"`
			InputTokens     int64  `json:"input_tokens"`
			OutputTokens    int64  `json:"output_tokens"`
			CacheReadTokens int64  `json:"cache_read_tokens"`
			ToolCalls       []struct {
				Name string          `json:"name"`
				Args json.RawMessage `json:"args"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal(raw, &step); err != nil {
			return err
		}
		ts := parseTimeMillis(step.CreatedAt)

		switch step.Type {
		case "USER_INPUT":
			pending = nil
			role := "user"
			if strings.EqualFold(step.Source, "system") {
				role = "system"
			}
			text, hadWrapper := cleanAgyUserInput(step.Content)
			if hadWrapper && text == "" {
				return nil
			}
			if strings.TrimSpace(text) != "" {
				msgs = append(msgs, model.Message{
					Role:      role,
					Content:   text,
					Timestamp: ts,
				})
			}

		case "SYSTEM_MESSAGE":
			if strings.TrimSpace(step.Content) != "" {
				msgs = append(msgs, model.Message{
					Role:      "system",
					Content:   step.Content,
					Timestamp: ts,
				})
			}

		case "PLANNER_RESPONSE":
			pending = nil
			if step.Model != "" {
				sess.Model = step.Model
			}
			inTok := max(0, step.InputTokens)
			outTok := max(0, step.OutputTokens)
			cacheTok := max(0, step.CacheReadTokens)
			sess.InputTokens += inTok
			sess.OutputTokens += outTok
			sess.CacheReadTokens += cacheTok

			if strings.TrimSpace(step.Content) != "" || strings.TrimSpace(step.Thinking) != "" {
				msgs = append(msgs, model.Message{
					Role:         "assistant",
					Content:      step.Content,
					Thinking:     step.Thinking,
					Model:        step.Model,
					Timestamp:    ts,
					InputTokens:  inTok,
					OutputTokens: outTok,
				})
			}
			for _, tc := range step.ToolCalls {
				name := strings.TrimSpace(tc.Name)
				if name == "" {
					name = "unknown"
				}
				verb := classifyToolVerb(name)
				args := normalizeAgyToolArgs(tc.Args, !isFullTranscript)
				if isFileVerb(verb) {
					if p := extractFilePath(args); p != "" {
						sess.FilesTouched = append(sess.FilesTouched, p)
					}
				}
				idx := len(msgs)
				msgs = append(msgs, model.Message{
					Role:        "tool",
					ToolName:    name,
					ToolVerb:    verb,
					ToolSummary: model.SummarizeToolCall(name, args, "", ""),
					ToolInput:   model.ToolInputText(args),
					Model:       step.Model,
					Timestamp:   ts,
				})
				pending = append(pending, pendingTool{msgIdx: idx, name: name, args: args})
			}

		case "GENERIC":
			if len(pending) == 0 {
				return nil
			}
			pt := pending[0]
			pending = pending[1:]
			content := cleanAgyToolOutput(step.Content)
			upper := strings.ToUpper(step.Status)
			var outText, errText string
			if strings.Contains(upper, "ERROR") || strings.Contains(upper, "FAILED") {
				errText = content
			} else {
				outText = content
			}
			msgs[pt.msgIdx].ToolSummary = model.SummarizeToolCall(pt.name, pt.args, outText, errText)
			msgs[pt.msgIdx].ToolOutput = model.ToolOutputText(outText, errText)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return model.FinalizeBundle(sess, msgs, opts), nil
}

// cleanAgyUserInput unwraps Antigravity's <USER_REQUEST> envelope and strips
// outer <ADDITIONAL_METADATA> / <USER_SETTINGS_CHANGE> blocks.
func cleanAgyUserInput(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return raw, false
	}
	hadWrapper := false
	for {
		stripped := false
		for _, tag := range []string{"ADDITIONAL_METADATA", "USER_SETTINGS_CHANGE"} {
			openTag, closeTag := "<"+tag+">", "</"+tag+">"
			if strings.HasPrefix(s, openTag) {
				if end := strings.Index(s, closeTag); end >= 0 {
					s = strings.TrimSpace(s[end+len(closeTag):])
					hadWrapper, stripped = true, true
					continue
				}
			}
			if strings.HasSuffix(s, closeTag) {
				if start := strings.LastIndex(s, openTag); start >= 0 {
					s = strings.TrimSpace(s[:start])
					hadWrapper, stripped = true, true
					continue
				}
			}
		}
		if !stripped {
			break
		}
	}
	const reqOpen, reqClose = "<USER_REQUEST>", "</USER_REQUEST>"
	if strings.HasPrefix(s, reqOpen) && strings.HasSuffix(s, reqClose) {
		s = strings.TrimSpace(s[len(reqOpen) : len(s)-len(reqClose)])
		hadWrapper = true
	}
	if !hadWrapper {
		return raw, false
	}
	return s, true
}

// normalizeAgyToolArgs validates tool arguments and, for Antigravity's compact
// transcript.jsonl, unwraps double-encoded JSON string values.
func normalizeAgyToolArgs(raw json.RawMessage, unwrapDoubleEncoded bool) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return json.RawMessage(`{}`)
	}
	if !unwrapDoubleEncoded {
		return trimmed
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil || len(obj) == 0 {
		return trimmed
	}
	decoded := make(map[string]json.RawMessage, len(obj))
	allJSONStrings := true
	for k, v := range obj {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			// Compact transcript.jsonl double-encodes every arg value as a JSON
			// string, so any non-string value indicates native JSON args.
			return trimmed
		}
		if inner := bytes.TrimSpace([]byte(s)); len(inner) > 0 && json.Valid(inner) {
			decoded[k] = inner
		} else {
			allJSONStrings = false
		}
	}
	out := make(map[string]json.RawMessage, len(obj))
	anyChanged := false
	for k, v := range obj {
		if inner, ok := decoded[k]; ok && (allJSONStrings || (len(inner) >= 2 && inner[0] == '"' && inner[len(inner)-1] == '"')) {
			out[k] = inner
			anyChanged = true
		} else {
			out[k] = v
		}
	}
	if !anyChanged {
		return trimmed
	}
	if marshaled, err := json.Marshal(out); err == nil {
		return marshaled
	}
	return trimmed
}

// cleanAgyToolOutput strips leading "Created At:" / "Completed At:" lines.
func cleanAgyToolOutput(raw string) string {
	s := raw
	for {
		line, rest, hasNL := strings.Cut(s, "\n")
		trimmed := strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(trimmed, "Created At: ") || strings.HasPrefix(trimmed, "Completed At: ") {
			if !hasNL {
				return ""
			}
			s = rest
			continue
		}
		break
	}
	return s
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
