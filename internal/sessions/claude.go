package sessions

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/danhper/isess/internal/model"
)

func discoverClaude(projectsDirs []string, since time.Time, includeAgentRuns, noDefaults bool) ([]Discovered, []string) {
	var warnings []string
	if len(projectsDirs) == 0 && !noDefaults {
		if env := os.Getenv("CLAUDE_CONFIG_DIR"); env != "" {
			projectsDirs = []string{filepath.Join(env, "projects")}
		} else if home, err := os.UserHomeDir(); err == nil {
			projectsDirs = []string{filepath.Join(home, ".claude", "projects")}
		}
	}

	var out []Discovered
	seenIDs := map[string]bool{}
	for _, projectsDir := range projectsDirs {
		if projectsDir == "" {
			continue
		}
		entries, err := os.ReadDir(projectsDir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				warnings = append(warnings, fmt.Sprintf("discover %s: %v", projectsDir, err))
			}
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if !includeAgentRuns && isAgentRun(entry.Name()) {
				continue
			}
			dirPath := filepath.Join(projectsDir, entry.Name())
			files, err := os.ReadDir(dirPath)
			if err != nil {
				warnings = append(warnings, fmt.Sprintf("discover %s: %v", dirPath, err))
				continue
			}
			for _, f := range files {
				if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") {
					continue
				}
				sid := strings.TrimSuffix(f.Name(), ".jsonl")
				if seenIDs[sid] {
					continue
				}
				mainPath := filepath.Join(dirPath, f.Name())
				info, err := f.Info()
				if err != nil {
					continue
				}
				mod := info.ModTime().UTC()
				sFiles := claudeSessionFiles(mainPath)
				for _, sf := range sFiles[1:] {
					if sinfo, err := os.Stat(sf.Path); err == nil && sinfo.ModTime().UTC().After(mod) {
						mod = sinfo.ModTime().UTC()
					}
				}
				if !since.IsZero() && mod.Before(since) {
					continue
				}
				seenIDs[sid] = true
				out = append(out, Discovered{
					Agent:      model.AgentClaudeCode,
					SessionID:  sid,
					Path:       mainPath,
					ModifiedAt: mod,
					Files:      sFiles,
				})
			}
		}
	}
	return out, warnings
}

func claudeSessionFiles(mainPath string) []File {
	files := []File{{Path: mainPath, Name: filepath.Base(mainPath)}}
	stem := strings.TrimSuffix(filepath.Base(mainPath), filepath.Ext(mainPath))
	subDir := filepath.Join(filepath.Dir(mainPath), stem, "subagents")
	entries, err := os.ReadDir(subDir)
	if err != nil {
		return files
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, "agent-") || strings.HasPrefix(name, "agent-.") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		files = append(files, File{Path: filepath.Join(subDir, name), Name: name})
	}
	sort.Slice(files[1:], func(i, j int) bool { return files[i+1].Name < files[j+1].Name })
	return files
}

type claudeLine struct {
	Type        string `json:"type"`
	CWD         string `json:"cwd"`
	GitBranch   string `json:"gitBranch"`
	Timestamp   string `json:"timestamp"`
	IsMeta      bool   `json:"isMeta"`
	AITitle     string `json:"aiTitle"`
	CustomTitle string `json:"customTitle"`
	Message     *struct {
		ID      string          `json:"id"`
		Role    string          `json:"role"`
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
		Usage   *struct {
			InputTokens          int64 `json:"input_tokens"`
			OutputTokens         int64 `json:"output_tokens"`
			CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

func parseClaude(d Discovered, opts model.FinalizeOptions) (*model.SessionBundle, error) {
	sess := &model.Session{
		Agent:         model.AgentClaudeCode,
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
		if err := parseClaudeFile(f.Path, idx == 0, sess, &msgs); err != nil {
			if idx == 0 {
				return nil, fmt.Errorf("reading Claude transcript %s: %w", f.Path, err)
			}
		}
	}
	return model.FinalizeBundle(sess, msgs, opts), nil
}

func parseClaudeFile(path string, isMain bool, sess *model.Session, msgs *[]model.Message) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	type usageSnapshot struct {
		in, out, cache int64
		msgIdx         int
	}
	usageByMsgID := map[string]*usageSnapshot{}
	var usageOrder []string
	toolIdxByID := map[string]int{}
	toolInputByID := map[string]json.RawMessage{}
	toolNameByID := map[string]string{}

	err = readJSONL(f, func(raw []byte, eof bool) error {
		var line claudeLine
		if err := json.Unmarshal(raw, &line); err != nil {
			return err
		}
		if isMain {
			if sess.WorkspacePath == "" && line.CWD != "" {
				sess.WorkspacePath = line.CWD
			}
			if sess.GitBranch == "" && line.GitBranch != "" {
				sess.GitBranch = line.GitBranch
			}
			if line.CustomTitle != "" {
				sess.Title = line.CustomTitle
			} else if line.AITitle != "" && sess.Title == "" {
				sess.Title = line.AITitle
			}
		}
		ts := parseTimeMillis(line.Timestamp)

		switch line.Type {
		case "user":
			if line.Message == nil {
				return nil
			}
			text, results := decodeClaudeUserContent(line.Message.Content)
			for _, res := range results {
				if idx, ok := toolIdxByID[res.ToolUseID]; ok {
					resText := decodeClaudeText(res.Content)
					var outText, errText string
					if res.IsError {
						errText = resText
					} else {
						outText = resText
					}
					(*msgs)[idx].ToolSummary = model.SummarizeToolCall(toolNameByID[res.ToolUseID], toolInputByID[res.ToolUseID], outText, errText)
					(*msgs)[idx].ToolOutput = model.ToolOutputText(outText, errText)
				}
			}
			if strings.TrimSpace(text) != "" {
				role := "user"
				if line.IsMeta {
					role = "system"
				}
				*msgs = append(*msgs, model.Message{
					Role:      role,
					Content:   text,
					Timestamp: ts,
				})
			}

		case "assistant":
			if line.Message == nil {
				return nil
			}
			m := line.Message
			if m.Model != "" {
				sess.Model = m.Model
			}
			var snap *usageSnapshot
			if m.ID != "" {
				snap = usageByMsgID[m.ID]
				if snap == nil {
					snap = &usageSnapshot{msgIdx: -1}
					usageByMsgID[m.ID] = snap
					usageOrder = append(usageOrder, m.ID)
				}
				if m.Usage != nil {
					snap.in = m.Usage.InputTokens
					snap.out = m.Usage.OutputTokens
					snap.cache = m.Usage.CacheReadInputTokens
				}
			} else if m.Usage != nil {
				sess.InputTokens += m.Usage.InputTokens
				sess.OutputTokens += m.Usage.OutputTokens
				sess.CacheReadTokens += m.Usage.CacheReadInputTokens
			}

			for _, b := range decodeClaudeBlocks(m.Content) {
				switch b.Type {
				case "text":
					if strings.TrimSpace(b.Text) == "" {
						continue
					}
					if snap != nil && snap.msgIdx < 0 {
						snap.msgIdx = len(*msgs)
					}
					*msgs = append(*msgs, model.Message{
						Role:      "assistant",
						Content:   b.Text,
						Model:     m.Model,
						Timestamp: ts,
					})
				case "thinking":
					if strings.TrimSpace(b.Thinking) == "" {
						continue
					}
					if snap != nil && snap.msgIdx < 0 {
						snap.msgIdx = len(*msgs)
					}
					*msgs = append(*msgs, model.Message{
						Role:      "assistant",
						Thinking:  b.Thinking,
						Model:     m.Model,
						Timestamp: ts,
					})
				case "tool_use":
					if b.Name == "" {
						continue
					}
					verb := classifyToolVerb(b.Name)
					if isFileVerb(verb) {
						if p := extractFilePath(b.Input); p != "" {
							sess.FilesTouched = append(sess.FilesTouched, p)
						}
					}
					idx := len(*msgs)
					*msgs = append(*msgs, model.Message{
						Role:        "tool",
						ToolName:    b.Name,
						ToolVerb:    verb,
						ToolSummary: model.SummarizeToolCall(b.Name, b.Input, "", ""),
						ToolInput:   model.ToolInputText(b.Input),
						Model:       m.Model,
						Timestamp:   ts,
					})
					if b.ID != "" {
						toolIdxByID[b.ID] = idx
						toolInputByID[b.ID] = b.Input
						toolNameByID[b.ID] = b.Name
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	for _, id := range usageOrder {
		snap := usageByMsgID[id]
		sess.InputTokens += snap.in
		sess.OutputTokens += snap.out
		sess.CacheReadTokens += snap.cache
		if snap.msgIdx >= 0 && snap.msgIdx < len(*msgs) {
			(*msgs)[snap.msgIdx].InputTokens = snap.in
			(*msgs)[snap.msgIdx].OutputTokens = snap.out
		}
	}
	return nil
}

func decodeClaudeBlocks(raw json.RawMessage) []claudeBlock {
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	var blocks []claudeBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	return blocks
}

func decodeClaudeText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	var parts []string
	for _, b := range decodeClaudeBlocks(raw) {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func decodeClaudeUserContent(raw json.RawMessage) (string, []claudeBlock) {
	if len(raw) == 0 {
		return "", nil
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s, nil
	}
	var texts []string
	var results []claudeBlock
	for _, b := range decodeClaudeBlocks(raw) {
		switch b.Type {
		case "text":
			if b.Text != "" {
				texts = append(texts, b.Text)
			}
		case "tool_result":
			results = append(results, b)
		}
	}
	return strings.Join(texts, "\n"), results
}
