package sessions

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/danhper/isess/internal/model"
	"github.com/klauspost/compress/zstd"
)

type codexSessionMeta struct {
	ID             string `json:"id"`
	ParentThreadID string `json:"parent_thread_id"`
	CWD            string `json:"cwd"`
	Timestamp      string `json:"timestamp"`
	Git            *struct {
		Branch string `json:"branch"`
	} `json:"git"`
	Source json.RawMessage `json:"source"`
}

func (m *codexSessionMeta) parentID() string {
	if m.ParentThreadID != "" {
		return m.ParentThreadID
	}
	var src struct {
		Subagent struct {
			ThreadSpawn *struct {
				ParentThreadID string `json:"parent_thread_id"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	if len(m.Source) > 0 && m.Source[0] == '{' && json.Unmarshal(m.Source, &src) == nil && src.Subagent.ThreadSpawn != nil {
		return src.Subagent.ThreadSpawn.ParentThreadID
	}
	return ""
}

func (m *codexSessionMeta) isSubagent() bool {
	if m.parentID() != "" {
		return true
	}
	var src struct {
		Subagent json.RawMessage `json:"subagent"`
	}
	return len(m.Source) > 0 && m.Source[0] == '{' && json.Unmarshal(m.Source, &src) == nil && len(bytes.TrimSpace(src.Subagent)) > 0
}

func isCodexRollout(name string) bool {
	return strings.HasPrefix(name, "rollout-") && (strings.HasSuffix(name, ".jsonl") || strings.HasSuffix(name, ".jsonl.zst"))
}

// zstdDecoders pools synchronous, low-memory zstd decoders. A default
// zstd.NewReader starts async goroutines and allocates multi-MB history
// buffers, which dominated daemon allocations when opening ~1k rollouts per pass.
var zstdDecoders = sync.Pool{
	New: func() any {
		d, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
		if err != nil {
			return nil
		}
		return d
	},
}

func openCodexRollout(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(path, ".jsonl.zst") {
		return f, nil
	}
	dec, _ := zstdDecoders.Get().(*zstd.Decoder)
	if dec == nil {
		_ = f.Close()
		return nil, errors.New("creating zstd decoder")
	}
	if err := dec.Reset(f); err != nil {
		dec.Close()
		_ = f.Close()
		return nil, err
	}
	return &zstdReadCloser{dec: dec, file: f}, nil
}

type zstdReadCloser struct {
	dec  *zstd.Decoder
	file *os.File
}

func (z *zstdReadCloser) Read(p []byte) (int, error) { return z.dec.Read(p) }
func (z *zstdReadCloser) Close() error {
	if z.dec != nil {
		if z.dec.Reset(nil) == nil {
			zstdDecoders.Put(z.dec)
		} else {
			z.dec.Close()
		}
		z.dec = nil
	}
	return z.file.Close()
}

// codexHeaderCache memoizes rollout session_meta by path, keyed on size and
// mtime, so unchanged rollouts are not reopened on every daemon pass.
var codexHeaderCache = struct {
	sync.Mutex
	m map[string]codexHeaderEntry
}{m: map[string]codexHeaderEntry{}}

type codexHeaderEntry struct {
	size int64
	mod  int64
	meta *codexSessionMeta
}

// cachedCodexHeader returns the rollout's session_meta, re-reading the file
// only when its size or mtime changed. seen collects visited paths so stale
// cache entries can be pruned after a discovery pass.
func cachedCodexHeader(path string, info fs.FileInfo, seen map[string]bool) (*codexSessionMeta, error) {
	seen[path] = true
	size, mod := info.Size(), info.ModTime().UnixNano()
	codexHeaderCache.Lock()
	e, ok := codexHeaderCache.m[path]
	codexHeaderCache.Unlock()
	if ok && e.size == size && e.mod == mod {
		return e.meta, nil
	}
	meta, err := readCodexHeader(path)
	if err != nil {
		return nil, err
	}
	codexHeaderCache.Lock()
	codexHeaderCache.m[path] = codexHeaderEntry{size: size, mod: mod, meta: meta}
	codexHeaderCache.Unlock()
	return meta, nil
}

func pruneCodexHeaderCache(prefix string, seen map[string]bool) {
	codexHeaderCache.Lock()
	defer codexHeaderCache.Unlock()
	for p := range codexHeaderCache.m {
		if strings.HasPrefix(p, prefix) && !seen[p] {
			delete(codexHeaderCache.m, p)
		}
	}
}

func readCodexHeader(path string) (*codexSessionMeta, error) {
	rc, err := openCodexRollout(path)
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	br := bufio.NewReaderSize(rc, 32*1024)
	line, err := br.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	var env struct {
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(line), &env); err != nil {
		return nil, err
	}
	if env.Type != "session_meta" {
		return nil, fmt.Errorf("first record is %q, not session_meta", env.Type)
	}
	var meta codexSessionMeta
	if err := json.Unmarshal(env.Payload, &meta); err != nil {
		return nil, err
	}
	if meta.ID == "" {
		return nil, errors.New("session_meta missing id")
	}
	return &meta, nil
}

func discoverCodex(codexHomes []string, since time.Time, includeAgentRuns, noDefaults bool) ([]Discovered, []string) {
	var warnings []string
	if len(codexHomes) == 0 && !noDefaults {
		if env := os.Getenv("CODEX_HOME"); env != "" {
			codexHomes = []string{env}
		} else if home, err := os.UserHomeDir(); err == nil {
			codexHomes = []string{filepath.Join(home, ".codex")}
		}
	}

	type entry struct {
		path string
		mod  time.Time
		meta *codexSessionMeta
	}
	var out []Discovered
	seenIDs := map[string]bool{}

	for _, codexHome := range codexHomes {
		if codexHome == "" {
			continue
		}
		sessionsDir := filepath.Join(codexHome, "sessions")
		if _, err := os.Stat(sessionsDir); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				warnings = append(warnings, fmt.Sprintf("discover %s: %v", codexHome, err))
			}
			continue
		}

		var entries []entry
		seenPaths := map[string]bool{}
		walkErr := filepath.WalkDir(sessionsDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !isCodexRollout(d.Name()) {
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil {
				return nil
			}
			meta, merr := cachedCodexHeader(p, info, seenPaths)
			if merr != nil {
				warnings = append(warnings, fmt.Sprintf("discover %s: %v", p, merr))
				return nil
			}
			entries = append(entries, entry{path: p, mod: info.ModTime().UTC(), meta: meta})
			return nil
		})
		if walkErr == nil {
			pruneCodexHeaderCache(sessionsDir+string(filepath.Separator), seenPaths)
		}

		childrenByParent := map[string][]entry{}
		for _, e := range entries {
			if pid := e.meta.parentID(); pid != "" {
				childrenByParent[pid] = append(childrenByParent[pid], e)
			}
		}

		for _, e := range entries {
			if e.meta.isSubagent() || seenIDs[e.meta.ID] {
				continue
			}
			if !includeAgentRuns && isAgentRun(e.meta.CWD) {
				continue
			}

			// Collect root + descendant subagent rollouts.
			files := []File{{Path: e.path, Name: strings.TrimSuffix(filepath.Base(e.path), ".zst")}}
			mod := e.mod
			visited := map[string]bool{e.meta.ID: true}
			queue := []string{e.meta.ID}
			for len(queue) > 0 {
				cur := queue[0]
				queue = queue[1:]
				kids := childrenByParent[cur]
				sort.Slice(kids, func(i, j int) bool { return kids[i].path < kids[j].path })
				for _, k := range kids {
					if visited[k.meta.ID] {
						continue
					}
					visited[k.meta.ID] = true
					files = append(files, File{Path: k.path, Name: strings.TrimSuffix(filepath.Base(k.path), ".zst")})
					if k.mod.After(mod) {
						mod = k.mod
					}
					queue = append(queue, k.meta.ID)
				}
			}

			if !since.IsZero() && mod.Before(since) {
				continue
			}
			seenIDs[e.meta.ID] = true
			out = append(out, Discovered{
				Agent:      model.AgentCodex,
				SessionID:  e.meta.ID,
				Path:       e.path,
				WorkingDir: e.meta.CWD,
				ModifiedAt: mod,
				Files:      files,
			})
		}
	}
	return out, warnings
}

func parseCodex(d Discovered, opts model.FinalizeOptions) (*model.SessionBundle, error) {
	sess := &model.Session{
		Agent:         model.AgentCodex,
		NativeID:      d.SessionID,
		WorkspacePath: d.WorkingDir,
		SourcePath:    d.Path,
	}
	if !d.ModifiedAt.IsZero() {
		sess.UpdatedAt = d.ModifiedAt.UTC().UnixMilli()
	}

	var msgs []model.Message
	for idx, f := range d.Files {
		if f.Path == "" {
			continue
		}
		if err := parseCodexFile(f.Path, idx == 0, sess, &msgs); err != nil {
			if idx == 0 {
				return nil, fmt.Errorf("reading Codex rollout %s: %w", f.Path, err)
			}
		}
	}
	return model.FinalizeBundle(sess, msgs, opts), nil
}

type codexUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	TotalTokens       int64 `json:"total_tokens"`
}

func parseCodexFile(path string, isRoot bool, sess *model.Session, msgs *[]model.Message) error {
	rc, err := openCodexRollout(path)
	if err != nil {
		return err
	}
	defer rc.Close()

	var curModel string
	var seenUsageRecord bool
	var lastTotal *codexUsage
	toolIdxByCall := map[string]int{}
	toolNameByCall := map[string]string{}
	toolInputByCall := map[string]json.RawMessage{}

	addUsage := func(u codexUsage) {
		sess.InputTokens += u.InputTokens
		sess.OutputTokens += u.OutputTokens
		sess.CacheReadTokens += u.CachedInputTokens
	}

	recordTool := func(callID, name string, input json.RawMessage, ts int64) {
		if name == "" {
			return
		}
		verb := classifyToolVerb(name)
		if isFileVerb(verb) {
			if p := extractFilePath(input); p != "" {
				sess.FilesTouched = append(sess.FilesTouched, p)
			}
			for _, p := range extractPatchPaths(name, input) {
				sess.FilesTouched = append(sess.FilesTouched, p)
			}
		}
		idx := len(*msgs)
		*msgs = append(*msgs, model.Message{
			Role:        "tool",
			ToolName:    name,
			ToolVerb:    verb,
			ToolSummary: model.SummarizeToolCall(name, input, "", ""),
			ToolInput:   model.ToolInputText(input),
			Model:       curModel,
			Timestamp:   ts,
		})
		if callID != "" {
			toolIdxByCall[callID] = idx
			toolNameByCall[callID] = name
			toolInputByCall[callID] = input
		}
	}

	applyToolResult := func(callID, output, errText string) {
		idx, ok := toolIdxByCall[callID]
		if !ok {
			return
		}
		(*msgs)[idx].ToolSummary = model.SummarizeToolCall(toolNameByCall[callID], toolInputByCall[callID], output, errText)
		(*msgs)[idx].ToolOutput = model.ToolOutputText(output, errText)
	}

	return readJSONL(rc, func(raw []byte, eof bool) error {
		var env struct {
			Timestamp string          `json:"timestamp"`
			Type      string          `json:"type"`
			Payload   json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return err
		}
		ts := parseTimeMillis(env.Timestamp)

		switch env.Type {
		case "session_meta":
			if !isRoot {
				return nil
			}
			var meta codexSessionMeta
			if json.Unmarshal(env.Payload, &meta) == nil {
				if sess.WorkspacePath == "" && meta.CWD != "" {
					sess.WorkspacePath = meta.CWD
				}
				if sess.GitBranch == "" && meta.Git != nil && meta.Git.Branch != "" {
					sess.GitBranch = meta.Git.Branch
				}
				if mts := parseTimeMillis(meta.Timestamp); mts > 0 && (sess.StartedAt == 0 || mts < sess.StartedAt) {
					sess.StartedAt = mts
				}
			}

		case "turn_context":
			var tc struct {
				Model string `json:"model"`
				CWD   string `json:"cwd"`
			}
			if json.Unmarshal(env.Payload, &tc) == nil {
				if tc.Model != "" {
					curModel = tc.Model
					sess.Model = tc.Model
				}
				if isRoot && sess.WorkspacePath == "" && tc.CWD != "" {
					sess.WorkspacePath = tc.CWD
				}
			}

		case "token_usage_record":
			var rec struct {
				Usage codexUsage `json:"usage"`
			}
			if json.Unmarshal(env.Payload, &rec) == nil {
				seenUsageRecord = true
				addUsage(rec.Usage)
			}

		case "event_msg":
			var ev struct {
				Type    string `json:"type"`
				Message string `json:"message"`
				CallID  string `json:"call_id"`
				Info    *struct {
					TotalTokenUsage codexUsage `json:"total_token_usage"`
					LastTokenUsage  codexUsage `json:"last_token_usage"`
				} `json:"info"`
				ExitCode         *int                       `json:"exit_code"`
				Stdout           string                     `json:"stdout"`
				Stderr           string                     `json:"stderr"`
				AggregatedOutput string                     `json:"aggregated_output"`
				FormattedOutput  string                     `json:"formatted_output"`
				Success          *bool                      `json:"success"`
				Changes          map[string]json.RawMessage `json:"changes"`
			}
			if json.Unmarshal(env.Payload, &ev) != nil {
				return nil
			}
			switch ev.Type {
			case "user_message":
				if isRoot && strings.TrimSpace(ev.Message) != "" {
					*msgs = append(*msgs, model.Message{
						Role:      "user",
						Content:   ev.Message,
						Timestamp: ts,
					})
				}
			case "token_count":
				if !seenUsageRecord && ev.Info != nil {
					if lastTotal == nil || *lastTotal != ev.Info.TotalTokenUsage {
						tot := ev.Info.TotalTokenUsage
						lastTotal = &tot
						addUsage(ev.Info.LastTokenUsage)
					}
				}
			case "exec_command_end":
				out := firstNonEmpty(ev.FormattedOutput, ev.AggregatedOutput, ev.Stdout)
				var errText string
				if ev.ExitCode != nil && *ev.ExitCode != 0 {
					errText = firstNonEmpty(ev.Stderr, out)
					out = ""
				}
				if out != "" || errText != "" {
					applyToolResult(ev.CallID, out, errText)
				}
			case "patch_apply_end":
				for p := range ev.Changes {
					sess.FilesTouched = append(sess.FilesTouched, p)
				}
				if ev.Success != nil && !*ev.Success {
					applyToolResult(ev.CallID, "", firstNonEmpty(ev.Stderr, ev.Stdout, "patch failed"))
				} else if ev.Stdout != "" {
					applyToolResult(ev.CallID, ev.Stdout, "")
				}
			}

		case "response_item":
			var item struct {
				Type      string          `json:"type"`
				Role      string          `json:"role"`
				Content   json.RawMessage `json:"content"`
				Summary   json.RawMessage `json:"summary"`
				CallID    string          `json:"call_id"`
				Name      string          `json:"name"`
				Arguments string          `json:"arguments"`
				Input     string          `json:"input"`
				Output    json.RawMessage `json:"output"`
				Action    json.RawMessage `json:"action"`
			}
			if json.Unmarshal(env.Payload, &item) != nil {
				return nil
			}
			switch item.Type {
			case "message":
				if item.Role == "assistant" {
					if text := decodeCodexContent(item.Content, "output_text", "text"); text != "" {
						*msgs = append(*msgs, model.Message{
							Role:      "assistant",
							Content:   text,
							Model:     curModel,
							Timestamp: ts,
						})
					}
				}
			case "reasoning":
				thinking := firstNonEmpty(
					decodeCodexContent(item.Summary, "summary_text", "text"),
					decodeCodexContent(item.Content, "reasoning_text", "text"),
				)
				if thinking != "" {
					*msgs = append(*msgs, model.Message{
						Role:      "assistant",
						Thinking:  thinking,
						Model:     curModel,
						Timestamp: ts,
					})
				}
			case "function_call":
				input := json.RawMessage(item.Arguments)
				if !json.Valid(input) {
					input, _ = json.Marshal(item.Arguments)
				}
				recordTool(item.CallID, item.Name, input, ts)
			case "custom_tool_call":
				input, _ := json.Marshal(map[string]string{"input": item.Input})
				if strings.EqualFold(item.Name, "apply_patch") {
					input, _ = json.Marshal(item.Input)
				}
				recordTool(item.CallID, item.Name, input, ts)
			case "web_search_call":
				recordTool("", "web_search", item.Action, ts)
			case "function_call_output", "custom_tool_call_output":
				if out := unquoteOrString(item.Output); out != "" {
					applyToolResult(item.CallID, out, "")
				}
			}
		}
		return nil
	})
}

func decodeCodexContent(raw json.RawMessage, types ...string) string {
	if len(raw) == 0 {
		return ""
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return ""
	}
	var parts []string
	for _, it := range items {
		if it.Text == "" {
			continue
		}
		for _, want := range types {
			if it.Type == want {
				parts = append(parts, it.Text)
				break
			}
		}
	}
	return strings.Join(parts, "\n")
}

func extractPatchPaths(name string, input json.RawMessage) []string {
	var patch string
	if strings.EqualFold(name, "apply_patch") {
		_ = json.Unmarshal(input, &patch)
	}
	if patch == "" {
		var obj map[string]any
		if json.Unmarshal(input, &obj) == nil {
			if p, ok := obj["patch"].(string); ok {
				patch = p
			} else if p, ok := obj["input"].(string); ok {
				patch = p
			}
		}
	}
	if patch == "" {
		return nil
	}
	var out []string
	for _, line := range strings.Split(patch, "\n") {
		for _, prefix := range []string{"*** Update File: ", "*** Add File: ", "*** Delete File: ", "*** Move to: "} {
			if strings.HasPrefix(line, prefix) {
				if p := strings.TrimSpace(strings.TrimPrefix(line, prefix)); p != "" {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
