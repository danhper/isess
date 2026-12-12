package sessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/baum-ai/agentsessions/cursortranscript"
	"github.com/baum-ai/agentsessions/sqliteread"
	"github.com/danhper/isess/internal/model"
)

const kindCursorCLI = "cursor_cli"

// DefaultCursorStorePath returns Cursor's global SQLite conversation store path.
func DefaultCursorStorePath() string {
	return cursortranscript.DefaultStorePath()
}

type cursorComposerPayload struct {
	ComposerID string         `json:"composer_id"`
	Title      string         `json:"title,omitempty"`
	WorkingDir string         `json:"working_dir,omitempty"`
	GitBranch  string         `json:"git_branch,omitempty"`
	Model      string         `json:"model,omitempty"`
	CreatedAt  int64          `json:"created_at,omitempty"`
	UpdatedAt  int64          `json:"updated_at,omitempty"`
	Bubbles    []cursorBubble `json:"bubbles,omitempty"`
}

type cursorBubble struct {
	Type      int             `json:"type"`
	Text      string          `json:"text,omitempty"`
	Thinking  json.RawMessage `json:"thinking,omitempty"`
	CreatedAt string          `json:"createdAt,omitempty"`
	ModelInfo *struct {
		ModelName string `json:"modelName"`
	} `json:"modelInfo,omitempty"`
	TokenCount *struct {
		InputTokens  int64 `json:"inputTokens"`
		OutputTokens int64 `json:"outputTokens"`
	} `json:"tokenCount,omitempty"`
	Tool *cursorTool `json:"toolFormerData,omitempty"`
}

type cursorTool struct {
	Name    string          `json:"name"`
	Status  string          `json:"status"`
	Params  json.RawMessage `json:"params"`
	RawArgs json.RawMessage `json:"rawArgs"`
	Result  json.RawMessage `json:"result"`
	Error   json.RawMessage `json:"error"`
}

type cursorComposerData struct {
	ComposerID          string   `json:"composerId"`
	Name                string   `json:"name"`
	CreatedAt           int64    `json:"createdAt"`
	LastUpdatedAt       int64    `json:"lastUpdatedAt"`
	CreatedOnBranch     string   `json:"createdOnBranch"`
	SubagentComposerIDs []string `json:"subagentComposerIds"`
	Headers             []struct {
		BubbleID string `json:"bubbleId"`
	} `json:"fullConversationHeadersOnly"`
	ModelConfig *struct {
		ModelName string `json:"modelName"`
	} `json:"modelConfig"`
	WorkspaceIdentifier *cursorWorkspaceID `json:"workspaceIdentifier"`
}

type cursorWorkspaceID struct {
	URI struct {
		FSPath string `json:"fsPath"`
		Path   string `json:"path"`
		Scheme string `json:"scheme"`
	} `json:"uri"`
}

func (w *cursorWorkspaceID) filePath() string {
	if w == nil {
		return ""
	}
	if w.URI.FSPath != "" {
		return filepath.Clean(w.URI.FSPath)
	}
	if w.URI.Path != "" && (w.URI.Scheme == "" || w.URI.Scheme == "file") {
		return filepath.Clean(w.URI.Path)
	}
	return ""
}

func discoverCursor(storePaths, projectsDirs []string, since time.Time) ([]Discovered, []string) {
	var out []Discovered
	var warnings []string
	seenIDs := map[string]bool{}

	// 1. Cursor IDE state.vscdb stores
	for _, sp := range storePaths {
		if sp == "" || filepath.Ext(sp) == ".backup" {
			continue
		}
		info, err := os.Stat(sp)
		if err != nil || info.IsDir() {
			continue
		}
		storeMod := info.ModTime().UTC()
		if wi, err := os.Stat(sp + "-wal"); err == nil && wi.ModTime().UTC().After(storeMod) {
			storeMod = wi.ModTime().UTC()
		}
		if !since.IsZero() && storeMod.Before(since) {
			continue
		}
		cs, err := cachedCursorStore(sp, info, storeMod, since, seenIDs)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("discover %s: %v", sp, err))
			continue
		}
		out = append(out, cs...)
	}

	// 2. Cursor Agent CLI JSONL transcripts (~/.cursor/projects/*/agent-transcripts)
	for _, projectsDir := range projectsDirs {
		if projectsDir == "" {
			continue
		}
		cs, err := discoverCursorCLI(projectsDir, since, seenIDs)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("discover %s: %v", projectsDir, err))
			continue
		}
		out = append(out, cs...)
	}
	return out, warnings
}

// cursorStoreCache memoizes discovery results per state.vscdb, keyed on the
// size and mtime of the store and its WAL. Re-reading and re-marshalling every
// composer on each daemon pass dominated allocations even when Cursor was idle.
var cursorStoreCache = struct {
	sync.Mutex
	m map[string]cursorStoreEntry
}{m: map[string]cursorStoreEntry{}}

type cursorStoreEntry struct {
	key   string
	since time.Time
	out   []Discovered
}

func cursorStoreKey(storePath string, info os.FileInfo) string {
	key := fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano())
	if wi, err := os.Stat(storePath + "-wal"); err == nil {
		key += fmt.Sprintf(":%d:%d", wi.Size(), wi.ModTime().UnixNano())
	}
	return key
}

func cachedCursorStore(storePath string, info os.FileInfo, storeMod, since time.Time, seenIDs map[string]bool) ([]Discovered, error) {
	since = since.UTC()
	key := cursorStoreKey(storePath, info)
	cursorStoreCache.Lock()
	e, ok := cursorStoreCache.m[storePath]
	cursorStoreCache.Unlock()
	if !ok || e.key != key || e.since.After(since) {
		// Discover with a private seen set so the cached result is complete;
		// the caller's seenIDs is applied below.
		all, err := discoverCursorStore(storePath, storeMod, since, map[string]bool{})
		if err != nil {
			return nil, err
		}
		// Only cache when the store didn't change while we read it.
		if ni, err := os.Stat(storePath); err == nil && cursorStoreKey(storePath, ni) == key {
			cursorStoreCache.Lock()
			cursorStoreCache.m[storePath] = cursorStoreEntry{key: key, since: since, out: all}
			cursorStoreCache.Unlock()
		}
		e.out = all
	}
	out := make([]Discovered, 0, len(e.out))
	for _, d := range e.out {
		if !since.IsZero() && d.ModifiedAt.Before(since) {
			continue
		}
		if seenIDs[d.SessionID] {
			continue
		}
		seenIDs[d.SessionID] = true
		out = append(out, d)
	}
	return out, nil
}

func discoverCursorStore(storePath string, fileMod, since time.Time, seenIDs map[string]bool) ([]Discovered, error) {
	db, err := sqliteread.Open(storePath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	type headerInfo struct {
		title         string
		workingDir    string
		createdAt     int64
		lastUpdatedAt int64
		isSubagent    bool
	}
	headers := map[string]headerInfo{}
	if _, ok := db.Table("composerHeaders"); ok {
		_ = db.Scan("composerHeaders", func(row sqliteread.Row) error {
			id, ok := row.Text("composerId")
			if !ok || id == "" {
				return nil
			}
			hi := headerInfo{
				createdAt:     rowInt64(row, "createdAt"),
				lastUpdatedAt: rowInt64(row, "lastUpdatedAt"),
				isSubagent:    rowInt64(row, "isSubagent") != 0,
			}
			if raw, ok := row.Text("value"); ok && raw != "" {
				var hv struct {
					Name                string             `json:"name"`
					WorkspaceIdentifier *cursorWorkspaceID `json:"workspaceIdentifier"`
				}
				if json.Unmarshal([]byte(raw), &hv) == nil {
					hi.title = hv.Name
					hi.workingDir = hv.WorkspaceIdentifier.filePath()
				}
			}
			headers[id] = hi
			return nil
		})
	}

	composers := map[string]*cursorComposerData{}
	subagentIDs := map[string]bool{}
	if err := db.ScanPrefix("cursorDiskKV", "key", "composerData:", func(row sqliteread.Row) error {
		key, ok := row.Text("key")
		if !ok {
			return nil
		}
		id := strings.TrimPrefix(key, "composerData:")
		raw, ok := row.Text("value")
		if id == "" || !ok || raw == "" {
			return nil
		}
		var cd cursorComposerData
		if json.Unmarshal([]byte(raw), &cd) != nil {
			return nil
		}
		if cd.ComposerID == "" {
			cd.ComposerID = id
		}
		composers[id] = &cd
		for _, child := range cd.SubagentComposerIDs {
			if child != "" {
				subagentIDs[child] = true
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	var out []Discovered
	for id, cd := range composers {
		if seenIDs[id] || subagentIDs[id] || headers[id].isSubagent {
			continue
		}
		hi := headers[id]
		updatedMs := cd.LastUpdatedAt
		if updatedMs == 0 {
			updatedMs = hi.lastUpdatedAt
		}
		createdMs := cd.CreatedAt
		if createdMs == 0 {
			createdMs = hi.createdAt
		}
		mod := fileMod
		if updatedMs > 0 {
			mod = time.UnixMilli(updatedMs).UTC()
		} else if createdMs > 0 {
			mod = time.UnixMilli(createdMs).UTC()
		}
		if !since.IsZero() && mod.Before(since) {
			continue
		}

		// Collect bubbles for root composer + subagent composers.
		var bubbles []cursorBubble
		visited := map[string]bool{}
		var collect func(cid string)
		collect = func(cid string) {
			if visited[cid] {
				return
			}
			visited[cid] = true
			c := composers[cid]
			if c == nil {
				return
			}
			bubbles = append(bubbles, loadCursorBubbles(db, cid, c)...)
			for _, child := range c.SubagentComposerIDs {
				collect(child)
			}
		}
		collect(id)

		wd := hi.workingDir
		if wd == "" {
			wd = cd.WorkspaceIdentifier.filePath()
		}
		title := firstNonEmpty(cd.Name, hi.title)
		var modelName string
		if cd.ModelConfig != nil {
			modelName = cd.ModelConfig.ModelName
		}
		payload := cursorComposerPayload{
			ComposerID: id,
			Title:      title,
			WorkingDir: wd,
			GitBranch:  cd.CreatedOnBranch,
			Model:      modelName,
			CreatedAt:  createdMs,
			UpdatedAt:  updatedMs,
			Bubbles:    bubbles,
		}
		body, err := json.Marshal(payload)
		if err != nil {
			continue
		}
		seenIDs[id] = true
		out = append(out, Discovered{
			Agent:      model.AgentCursor,
			SessionID:  id,
			Path:       storePath + "#" + id,
			WorkingDir: wd,
			ModifiedAt: mod,
			Files:      []File{{Name: "composer.json", Data: body}},
		})
	}
	return out, nil
}

func rowInt64(row sqliteread.Row, col string) int64 {
	v, ok := row.Value(col)
	if !ok {
		return 0
	}
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	default:
		return 0
	}
}

func loadCursorBubbles(db *sqliteread.DB, composerID string, cd *cursorComposerData) []cursorBubble {
	prefix := "bubbleId:" + composerID + ":"
	byID := map[string]cursorBubble{}
	var unordered []string
	if err := db.ScanPrefix("cursorDiskKV", "key", prefix, func(row sqliteread.Row) error {
		key, ok := row.Text("key")
		if !ok {
			return nil
		}
		raw, ok := row.Text("value")
		if !ok || raw == "" {
			return nil
		}
		var b cursorBubble
		if json.Unmarshal([]byte(raw), &b) != nil || (b.Type != 1 && b.Type != 2) {
			return nil
		}
		bid := strings.TrimPrefix(key, prefix)
		byID[bid] = b
		unordered = append(unordered, bid)
		return nil
	}); err != nil {
		return nil
	}

	var out []cursorBubble
	if len(cd.Headers) > 0 {
		for _, h := range cd.Headers {
			if b, ok := byID[h.BubbleID]; ok {
				out = append(out, b)
			}
		}
		return out
	}
	sort.Strings(unordered)
	for _, bid := range unordered {
		out = append(out, byID[bid])
	}
	return out
}

func discoverCursorCLI(projectsDir string, since time.Time, seenIDs map[string]bool) ([]Discovered, error) {
	found, err := cursortranscript.DiscoverCLITranscripts([]string{projectsDir}, since)
	if err != nil {
		return nil, err
	}
	var out []Discovered
	for _, s := range found {
		if seenIDs[s.SessionID] {
			continue
		}
		seenIDs[s.SessionID] = true
		out = append(out, Discovered{
			Agent:      model.AgentCursor,
			SessionID:  s.SessionID,
			Path:       s.Path,
			WorkingDir: s.WorkingDir,
			ModifiedAt: s.ModifiedAt,
			Kind:       kindCursorCLI,
			Files:      []File{{Path: s.Path, Name: filepath.Base(s.Path)}},
		})
	}
	return out, nil
}

func parseCursor(d Discovered, opts model.FinalizeOptions) (*model.SessionBundle, error) {
	if d.Kind == kindCursorCLI {
		return parseCursorCLI(d, opts)
	}
	if len(d.Files) == 0 || len(d.Files[0].Data) == 0 {
		return nil, errors.New("cursor session has no composer payload")
	}
	var p cursorComposerPayload
	if err := json.Unmarshal(d.Files[0].Data, &p); err != nil {
		return nil, fmt.Errorf("decoding cursor payload: %w", err)
	}

	sess := &model.Session{
		Agent:         model.AgentCursor,
		NativeID:      d.SessionID,
		Title:         p.Title,
		WorkspacePath: firstNonEmpty(p.WorkingDir, d.WorkingDir),
		GitBranch:     p.GitBranch,
		Model:         p.Model,
		StartedAt:     p.CreatedAt,
		UpdatedAt:     p.UpdatedAt,
		SourcePath:    d.Path,
	}
	if sess.UpdatedAt == 0 && !d.ModifiedAt.IsZero() {
		sess.UpdatedAt = d.ModifiedAt.UTC().UnixMilli()
	}

	var msgs []model.Message
	for _, b := range p.Bubbles {
		ts := parseTimeMillis(b.CreatedAt)
		modelName := p.Model
		if b.ModelInfo != nil && b.ModelInfo.ModelName != "" {
			modelName = b.ModelInfo.ModelName
			sess.Model = modelName
		}
		var inTok, outTok int64
		if b.TokenCount != nil {
			inTok = b.TokenCount.InputTokens
			outTok = b.TokenCount.OutputTokens
			sess.InputTokens += inTok
			sess.OutputTokens += outTok
		}

		switch b.Type {
		case 1: // user
			if strings.TrimSpace(b.Text) != "" {
				msgs = append(msgs, model.Message{
					Role:      "user",
					Content:   b.Text,
					Timestamp: ts,
				})
			}
		case 2: // assistant
			thinking := extractCursorThinking(b.Thinking)
			if strings.TrimSpace(b.Text) != "" || thinking != "" {
				msgs = append(msgs, model.Message{
					Role:         "assistant",
					Content:      b.Text,
					Thinking:     thinking,
					Model:        modelName,
					Timestamp:    ts,
					InputTokens:  inTok,
					OutputTokens: outTok,
				})
			}
			if b.Tool != nil && b.Tool.Name != "" {
				input := unwrapJSONParam(b.Tool.Params)
				if len(input) == 0 {
					input = unwrapJSONParam(b.Tool.RawArgs)
				}
				verb := classifyToolVerb(b.Tool.Name)
				if isFileVerb(verb) {
					if fp := extractFilePath(input); fp != "" {
						if !filepath.IsAbs(fp) && sess.WorkspacePath != "" {
							fp = filepath.Join(sess.WorkspacePath, fp)
						}
						sess.FilesTouched = append(sess.FilesTouched, fp)
					}
				}
				outText := unquoteOrString(b.Tool.Result)
				errText := unquoteOrString(b.Tool.Error)
				if b.Tool.Status == "error" && errText == "" {
					errText, outText = outText, ""
				}
				msgs = append(msgs, model.Message{
					Role:        "tool",
					ToolName:    b.Tool.Name,
					ToolVerb:    verb,
					ToolSummary: model.SummarizeToolCall(b.Tool.Name, input, outText, errText),
					ToolInput:   model.ToolInputText(input),
					ToolOutput:  model.ToolOutputText(outText, errText),
					Model:       modelName,
					Timestamp:   ts,
				})
			}
		}
	}
	return model.FinalizeBundle(sess, msgs, opts), nil
}

func parseCursorCLI(d Discovered, opts model.FinalizeOptions) (*model.SessionBundle, error) {
	if len(d.Files) == 0 || d.Files[0].Path == "" {
		return nil, errors.New("cursor CLI session has no transcript file")
	}
	records, err := cursortranscript.DecodeCLITranscriptFile(d.Files[0].Path)
	if err != nil {
		return nil, err
	}

	var ts int64
	if !d.ModifiedAt.IsZero() {
		ts = d.ModifiedAt.UTC().UnixMilli()
	}
	sess := &model.Session{
		Agent:         model.AgentCursor,
		NativeID:      d.SessionID,
		WorkspacePath: d.WorkingDir,
		StartedAt:     ts,
		UpdatedAt:     ts,
		SourcePath:    d.Path,
	}

	var msgs []model.Message
	for _, rec := range records {
		if rec.Role == "user" || rec.Role == "assistant" {
			if text := rec.Text(); text != "" {
				msgs = append(msgs, model.Message{
					Role:      rec.Role,
					Content:   text,
					Timestamp: ts,
				})
			}
		}
		if rec.Role == "assistant" {
			for _, b := range rec.ToolUses() {
				verb := classifyToolVerb(b.Name)
				if isFileVerb(verb) {
					if fp := extractFilePath(b.Input); fp != "" {
						sess.FilesTouched = append(sess.FilesTouched, fp)
					}
				}
				msgs = append(msgs, model.Message{
					Role:        "tool",
					ToolName:    b.Name,
					ToolVerb:    verb,
					ToolSummary: model.SummarizeToolCall(b.Name, b.Input, "", ""),
					ToolInput:   model.ToolInputText(b.Input),
					Timestamp:   ts,
				})
			}
		}
	}
	return model.FinalizeBundle(sess, msgs, opts), nil
}

func extractCursorThinking(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return strings.TrimSpace(obj.Text)
	}
	return ""
}

func unwrapJSONParam(raw json.RawMessage) json.RawMessage {
	s := unquoteOrString(raw)
	if s == "" {
		return nil
	}
	b := []byte(strings.TrimSpace(s))
	if json.Valid(b) {
		return b
	}
	return nil
}
