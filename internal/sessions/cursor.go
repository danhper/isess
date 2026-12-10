package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/danhper/isess/internal/model"
)

const kindCursorCLI = "cursor_cli"

// DefaultCursorStorePath returns Cursor's global SQLite conversation store path.
func DefaultCursorStorePath() string {
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cfgDir, "Cursor", "User", "globalStorage", "state.vscdb")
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

func discoverCursor(storePaths, projectsDirs []string, since time.Time, noDefaults bool) ([]Discovered, []string) {
	var out []Discovered
	var warnings []string
	seenIDs := map[string]bool{}

	// 1. Cursor IDE state.vscdb stores
	if len(storePaths) == 0 && !noDefaults {
		if def := DefaultCursorStorePath(); def != "" {
			if _, err := os.Stat(def); err == nil {
				storePaths = []string{def}
			}
		}
	}
	for _, sp := range storePaths {
		if sp == "" || filepath.Ext(sp) == ".backup" {
			continue
		}
		info, err := os.Stat(sp)
		if err != nil || info.IsDir() {
			continue
		}
		if !since.IsZero() && info.ModTime().UTC().Before(since) {
			continue
		}
		cs, err := cachedCursorStore(sp, info, since, seenIDs)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("discover %s: %v", sp, err))
			continue
		}
		out = append(out, cs...)
	}

	// 2. Cursor Agent CLI JSONL transcripts (~/.cursor/projects/*/agent-transcripts)
	if len(projectsDirs) == 0 && !noDefaults {
		if home, err := os.UserHomeDir(); err == nil {
			projectsDirs = []string{filepath.Join(home, ".cursor", "projects")}
		}
	}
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
	key string
	out []Discovered
}

func cursorStoreKey(storePath string, info os.FileInfo, since time.Time) string {
	key := fmt.Sprintf("%d:%d:%d", info.Size(), info.ModTime().UnixNano(), since.UnixNano())
	if wi, err := os.Stat(storePath + "-wal"); err == nil {
		key += fmt.Sprintf(":%d:%d", wi.Size(), wi.ModTime().UnixNano())
	}
	return key
}

func cachedCursorStore(storePath string, info os.FileInfo, since time.Time, seenIDs map[string]bool) ([]Discovered, error) {
	key := cursorStoreKey(storePath, info, since)
	cursorStoreCache.Lock()
	e, ok := cursorStoreCache.m[storePath]
	cursorStoreCache.Unlock()
	if !ok || e.key != key {
		// Discover with a private seen set so the cached result is complete;
		// the caller's seenIDs is applied below.
		all, err := discoverCursorStore(storePath, info.ModTime().UTC(), since, map[string]bool{})
		if err != nil {
			return nil, err
		}
		// Only cache when the store didn't change while we read it.
		if ni, err := os.Stat(storePath); err == nil && cursorStoreKey(storePath, ni, since) == key {
			cursorStoreCache.Lock()
			cursorStoreCache.m[storePath] = cursorStoreEntry{key: key, out: all}
			cursorStoreCache.Unlock()
		}
		e.out = all
	}
	out := make([]Discovered, 0, len(e.out))
	for _, d := range e.out {
		if seenIDs[d.SessionID] {
			continue
		}
		seenIDs[d.SessionID] = true
		out = append(out, d)
	}
	return out, nil
}

func discoverCursorStore(storePath string, fileMod, since time.Time, seenIDs map[string]bool) ([]Discovered, error) {
	db, cleanup, err := openSQLiteRO(storePath)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	type headerInfo struct {
		title         string
		workingDir    string
		createdAt     int64
		lastUpdatedAt int64
		isSubagent    bool
	}
	headers := map[string]headerInfo{}
	if rows, err := db.Query(`SELECT composerId, createdAt, lastUpdatedAt, isSubagent, value FROM composerHeaders`); err == nil {
		for rows.Next() {
			var id string
			var createdAt, updatedAt, isSub sql.NullInt64
			var val []byte
			if rows.Scan(&id, &createdAt, &updatedAt, &isSub, &val) != nil || id == "" {
				continue
			}
			hi := headerInfo{
				createdAt:     createdAt.Int64,
				lastUpdatedAt: updatedAt.Int64,
				isSubagent:    isSub.Int64 != 0,
			}
			var hv struct {
				Name                string             `json:"name"`
				WorkspaceIdentifier *cursorWorkspaceID `json:"workspaceIdentifier"`
			}
			if len(val) > 0 && json.Unmarshal(val, &hv) == nil {
				hi.title = hv.Name
				hi.workingDir = hv.WorkspaceIdentifier.filePath()
			}
			headers[id] = hi
		}
		rows.Close()
	}

	composers := map[string]*cursorComposerData{}
	subagentIDs := map[string]bool{}
	rows, err := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key >= 'composerData:' AND key < 'composerData;'`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var key string
		var val []byte
		if rows.Scan(&key, &val) != nil {
			continue
		}
		id := strings.TrimPrefix(key, "composerData:")
		if id == "" || len(val) == 0 {
			continue
		}
		var cd cursorComposerData
		if json.Unmarshal(val, &cd) != nil {
			continue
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
	}
	rows.Close()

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

func loadCursorBubbles(db *sql.DB, composerID string, cd *cursorComposerData) []cursorBubble {
	prefix := "bubbleId:" + composerID + ":"
	upper := "bubbleId:" + composerID + ";"
	rows, err := db.Query(`SELECT key, value FROM cursorDiskKV WHERE key >= ? AND key < ?`, prefix, upper)
	if err != nil {
		return nil
	}
	defer rows.Close()

	byID := map[string]cursorBubble{}
	var unordered []string
	for rows.Next() {
		var key string
		var val []byte
		if rows.Scan(&key, &val) != nil || len(val) == 0 {
			continue
		}
		var b cursorBubble
		if json.Unmarshal(val, &b) != nil || (b.Type != 1 && b.Type != 2) {
			continue
		}
		bid := strings.TrimPrefix(key, prefix)
		byID[bid] = b
		unordered = append(unordered, bid)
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
	entries, err := os.ReadDir(projectsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []Discovered
	for _, proj := range entries {
		if !proj.IsDir() {
			continue
		}
		txRoot := filepath.Join(projectsDir, proj.Name(), "agent-transcripts")
		txDirs, err := os.ReadDir(txRoot)
		if err != nil {
			continue
		}
		wd := decodeCursorProjectSlug(proj.Name())
		for _, td := range txDirs {
			if !td.IsDir() {
				continue
			}
			sid := td.Name()
			if seenIDs[sid] {
				continue
			}
			jsonlPath := filepath.Join(txRoot, sid, sid+".jsonl")
			info, err := os.Stat(jsonlPath)
			if err != nil || info.IsDir() {
				continue
			}
			mod := info.ModTime().UTC()
			if !since.IsZero() && mod.Before(since) {
				continue
			}
			seenIDs[sid] = true
			out = append(out, Discovered{
				Agent:      model.AgentCursor,
				SessionID:  sid,
				Path:       jsonlPath,
				WorkingDir: wd,
				ModifiedAt: mod,
				Kind:       kindCursorCLI,
				Files:      []File{{Path: jsonlPath, Name: filepath.Base(jsonlPath)}},
			})
		}
	}
	return out, nil
}

func decodeCursorProjectSlug(slug string) string {
	if slug == "" {
		return ""
	}
	candidate := "/" + strings.ReplaceAll(slug, "-", "/")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return "/" + slug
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
	f, err := os.Open(d.Files[0].Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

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
	err = readJSONL(f, func(raw []byte, eof bool) error {
		var rec struct {
			Role    string `json:"role"`
			Message *struct {
				Content []struct {
					Type  string          `json:"type"`
					Text  string          `json:"text"`
					Name  string          `json:"name"`
					Input json.RawMessage `json:"input"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(raw, &rec); err != nil {
			return err
		}
		if rec.Message == nil {
			return nil
		}
		var texts []string
		for _, b := range rec.Message.Content {
			if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
				texts = append(texts, b.Text)
			}
		}
		if rec.Role == "user" || rec.Role == "assistant" {
			if text := strings.Join(texts, "\n"); text != "" {
				msgs = append(msgs, model.Message{
					Role:      rec.Role,
					Content:   text,
					Timestamp: ts,
				})
			}
		}
		if rec.Role == "assistant" {
			for _, b := range rec.Message.Content {
				if b.Type != "tool_use" || b.Name == "" {
					continue
				}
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
		return nil
	})
	if err != nil {
		return nil, err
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
