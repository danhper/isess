// Package skill installs, inspects, and uninstalls the embedded isess Agent
// Skill (SKILL.md) for coding agents such as Claude Code, Codex, Cursor, and
// Antigravity.
package skill

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/danhper/indexed-sessions/internal/config"
	"github.com/danhper/indexed-sessions/sessions/agytranscript"
	"github.com/danhper/indexed-sessions/sessions/vendors"
	"github.com/danhper/indexed-sessions/skills"
)

// InstallState describes the current state of the isess skill for one agent.
type InstallState string

const (
	StateNotInstalled InstallState = "not installed"
	StateInstalled    InstallState = "installed"
	StateOutdated     InstallState = "outdated"
)

// Target identifies a coding agent (or named agent account) that supports
// SKILL.md files.
type Target struct {
	ID          string   `json:"agent"`
	Account     string   `json:"account,omitempty"`
	DisplayName string   `json:"display_name"`
	Aliases     []string `json:"-"`
	SkillDir    string   `json:"skill_dir"`
	SkillFile   string   `json:"skill_file"`
	DetectPaths []string `json:"-"`
}

// TargetStatus summarizes whether a target agent is detected on this machine
// and whether the isess skill is installed and up to date.
type TargetStatus struct {
	Agent       string       `json:"agent"`
	Account     string       `json:"account,omitempty"`
	DisplayName string       `json:"display_name"`
	State       InstallState `json:"state"`
	Detected    bool         `json:"detected"`
	SkillDir    string       `json:"skill_dir"`
	SkillFile   string       `json:"skill_file"`
}

// ActionResult reports the outcome of installing or uninstalling for one agent.
type ActionResult struct {
	Agent       string `json:"agent"`
	Account     string `json:"account,omitempty"`
	DisplayName string `json:"display_name"`
	SkillFile   string `json:"skill_file"`
	Action      string `json:"action"` // "installed", "updated", "unchanged", "removed", "not installed"
}

// Manager resolves agent skill paths and performs install/uninstall/status
// operations. HomeDir, Getenv, GOOS, Content, and Sources can be overridden in tests.
type Manager struct {
	HomeDir string
	Getenv  func(string) string
	GOOS    string
	Content []byte
	Sources []config.SourceConfig
}

// DefaultManager returns a Manager configured for the current user environment.
func DefaultManager() (*Manager, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolving home directory: %w", err)
	}
	return &Manager{
		HomeDir: home,
		Getenv:  os.Getenv,
		GOOS:    runtime.GOOS,
		Content: skills.SkillMD,
	}, nil
}

// ManagerForConfig returns a Manager aware of any [[index.sources]] configured
// in cfg.
func ManagerForConfig(cfg config.Config) (*Manager, error) {
	mgr, err := DefaultManager()
	if err != nil {
		return nil, err
	}
	mgr.Sources = cfg.Index.Sources
	return mgr, nil
}

func (m *Manager) getenv(key string) string {
	if m.Getenv != nil {
		return m.Getenv(key)
	}
	return os.Getenv(key)
}

func (m *Manager) goos() string {
	if m.GOOS != "" {
		return m.GOOS
	}
	return runtime.GOOS
}

func (m *Manager) content() []byte {
	if len(m.Content) > 0 {
		return m.Content
	}
	return skills.SkillMD
}

// Targets returns supported coding agent skill targets.
// When Sources is non-empty (from [[index.sources]] in config.toml), ONLY the
// configured sources are returned (in config order). When Sources is empty,
// all 4 default agent targets are returned.
func (m *Manager) Targets() []Target {
	home := m.HomeDir

	mkTarget := func(id, account, display string, aliases []string, skillsParent string, detect []string) Target {
		dir := filepath.Join(skillsParent, "skills", skills.Name)
		return Target{
			ID:          id,
			Account:     account,
			DisplayName: display,
			Aliases:     aliases,
			SkillDir:    dir,
			SkillFile:   filepath.Join(dir, "SKILL.md"),
			DetectPaths: detect,
		}
	}

	agentMeta := func(slug vendors.Slug) (baseID, baseDisplay string, baseAliases []string) {
		switch slug {
		case vendors.ClaudeCode:
			return "claude", "Claude Code", []string{"claude_code", "claude-code", "claudecode"}
		case vendors.Codex:
			return "codex", "Codex", []string{"openai-codex"}
		case vendors.Cursor:
			return "cursor", "Cursor", []string{"cursor_ide", "cursor_cli", "cursor-cli"}
		case vendors.Antigravity:
			return "antigravity", "Antigravity", []string{"agy", "gemini"}
		default:
			return string(slug), string(slug), nil
		}
	}

	if len(m.Sources) > 0 {
		var out []Target
		idxByFile := make(map[string]int)
		for _, sc := range m.Sources {
			slug, ok := config.ParseAgentSlug(sc.Agent)
			if !ok || len(sc.AllPaths()) == 0 {
				continue
			}
			baseID, baseDisplay, baseAliases := agentMeta(slug)
			account := strings.TrimSpace(sc.Name)
			id := baseID
			display := baseDisplay
			aliases := append([]string{baseID}, baseAliases...)
			if account != "" {
				id = baseID + "/" + account
				display = fmt.Sprintf("%s (%s)", baseDisplay, account)
				aliases = append(aliases, baseID+":"+account)
				for _, a := range baseAliases {
					aliases = append(aliases, a+"/"+account, a+":"+account)
				}
			}
			for _, rawPath := range sc.AllPaths() {
				p := filepath.Clean(expandHomeDir(rawPath, home))
				var skillsParent string
				switch slug {
				case vendors.ClaudeCode:
					if filepath.Base(p) == "projects" {
						skillsParent = filepath.Dir(p)
					} else {
						skillsParent = p
					}
				case vendors.Codex:
					if filepath.Base(p) == "sessions" {
						skillsParent = filepath.Dir(p)
					} else {
						skillsParent = p
					}
				case vendors.Cursor:
					if strings.HasSuffix(strings.ToLower(p), ".vscdb") {
						continue
					}
					if filepath.Base(p) == "projects" {
						skillsParent = filepath.Dir(p)
					} else {
						skillsParent = p
					}
				case vendors.Antigravity:
					base := filepath.Base(p)
					parentBase := filepath.Base(filepath.Dir(p))
					switch {
					case (base == "antigravity" || base == "antigravity-cli") && parentBase == ".gemini":
						skillsParent = filepath.Join(filepath.Dir(p), "config")
					case base == agytranscript.OrcaContainerName || parentBase == agytranscript.OrcaContainerName:
						// Orca's agy-sessions (or one of its per-session roots) has no
						// shared skills dir; Antigravity reads ~/.gemini/config/skills.
						skillsParent = filepath.Join(home, ".gemini", "config")
					default:
						skillsParent = p
					}
				}
				if skillsParent == "" {
					continue
				}

				t := mkTarget(id, account, display, aliases, skillsParent, []string{skillsParent, p})
				if prevIdx, exists := idxByFile[t.SkillFile]; exists {
					out[prevIdx].DetectPaths = append(out[prevIdx].DetectPaths, p)
					continue
				}
				idxByFile[t.SkillFile] = len(out)
				out = append(out, t)
			}
		}
		return out
	}

	var targets []Target

	// 1. Claude Code
	claudeRoot := filepath.Join(home, ".claude")
	if env := strings.TrimSpace(m.getenv("CLAUDE_CONFIG_DIR")); env != "" {
		claudeRoot = env
	}
	targets = append(targets, mkTarget("claude", "", "Claude Code", []string{"claude_code", "claude-code", "claudecode"}, claudeRoot, []string{claudeRoot}))

	// 2. Codex
	codexRoot := filepath.Join(home, ".codex")
	if env := strings.TrimSpace(m.getenv("CODEX_HOME")); env != "" {
		codexRoot = env
	}
	targets = append(targets, mkTarget("codex", "", "Codex", []string{"openai-codex"}, codexRoot, []string{codexRoot}))

	// 3. Cursor
	cursorRoot := filepath.Join(home, ".cursor")
	cursorDetect := []string{cursorRoot}
	if m.goos() == "darwin" {
		cursorDetect = append(cursorDetect, filepath.Join(home, "Library", "Application Support", "Cursor"))
	} else {
		cursorDetect = append(cursorDetect, filepath.Join(home, ".config", "Cursor"))
	}
	targets = append(targets, mkTarget("cursor", "", "Cursor", []string{"cursor_ide", "cursor_cli", "cursor-cli"}, cursorRoot, cursorDetect))

	// 4. Antigravity
	agySkillsRoot := filepath.Join(home, ".gemini", "config")
	agyDetect := []string{
		filepath.Join(home, ".gemini"),
		agySkillsRoot,
	}
	if m.goos() == "darwin" {
		agyDetect = append(agyDetect, filepath.Join(home, "Library", "Application Support", "orca", "agy-sessions"))
	} else {
		agyDetect = append(agyDetect, filepath.Join(home, ".config", "orca", "agy-sessions"))
	}
	targets = append(targets, mkTarget("antigravity", "", "Antigravity", []string{"agy", "gemini"}, agySkillsRoot, agyDetect))

	return targets
}

func buildTargetIndex(targets []Target) map[string][]int {
	byKey := make(map[string][]int, len(targets)*4)
	add := func(k string, idx int) {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			return
		}
		for _, prev := range byKey[k] {
			if prev == idx {
				return
			}
		}
		byKey[k] = append(byKey[k], idx)
	}
	for i, t := range targets {
		add(t.ID, i)
		for _, a := range t.Aliases {
			add(a, i)
		}
	}
	return byKey
}

// ResolveAgents resolves user-supplied agent names or aliases (including
// "<agent>/<account>" for named accounts) to canonical Targets in canonical
// order, deduplicating entries.
func (m *Manager) ResolveAgents(names []string) ([]Target, error) {
	targets := m.Targets()
	byKey := buildTargetIndex(targets)

	selected := make([]bool, len(targets))
	var unknown []string
	for _, raw := range names {
		for _, part := range splitList(raw) {
			key := strings.ToLower(part)
			if key == "all" {
				for i := range selected {
					selected[i] = true
				}
				continue
			}
			idxs, ok := byKey[key]
			if !ok {
				unknown = append(unknown, part)
				continue
			}
			for _, idx := range idxs {
				selected[idx] = true
			}
		}
	}
	if len(unknown) > 0 {
		valid := make([]string, len(targets))
		for i, t := range targets {
			valid[i] = t.ID
		}
		return nil, fmt.Errorf("unknown agent(s) %q (supported: %s)", strings.Join(unknown, ", "), strings.Join(valid, ", "))
	}

	var out []Target
	for i, t := range targets {
		if selected[i] {
			out = append(out, t)
		}
	}
	return out, nil
}

// Status inspects all supported agent targets.
func (m *Manager) Status() []TargetStatus {
	targets := m.Targets()
	out := make([]TargetStatus, 0, len(targets))
	for _, t := range targets {
		out = append(out, m.targetStatus(t))
	}
	return out
}

func (m *Manager) targetStatus(t Target) TargetStatus {
	st := TargetStatus{
		Agent:       t.ID,
		Account:     t.Account,
		DisplayName: t.DisplayName,
		State:       StateNotInstalled,
		Detected:    anyPathExists(t.DetectPaths),
		SkillDir:    t.SkillDir,
		SkillFile:   t.SkillFile,
	}
	data, err := os.ReadFile(t.SkillFile)
	if err == nil {
		if bytes.Equal(data, m.content()) {
			st.State = StateInstalled
		} else {
			st.State = StateOutdated
		}
	}
	return st
}

// Install writes the embedded SKILL.md into each selected target.
func (m *Manager) Install(targets []Target) ([]ActionResult, error) {
	want := m.content()
	results := make([]ActionResult, 0, len(targets))
	for _, t := range targets {
		res, err := m.installOne(t, want)
		if err != nil {
			return results, err
		}
		results = append(results, res)
	}
	return results, nil
}

func (m *Manager) installOne(t Target, want []byte) (ActionResult, error) {
	res := ActionResult{
		Agent:       t.ID,
		Account:     t.Account,
		DisplayName: t.DisplayName,
		SkillFile:   t.SkillFile,
	}

	// If SkillDir is an existing symlink (e.g. from another tool), replace the
	// symlink with a real directory rather than modifying whatever it points to.
	if info, err := os.Lstat(t.SkillDir); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(t.SkillDir); err != nil {
			return res, fmt.Errorf("removing existing symlink %s: %w", t.SkillDir, err)
		}
	}

	prev, err := os.ReadFile(t.SkillFile)
	existed := err == nil
	if existed && bytes.Equal(prev, want) {
		res.Action = "unchanged"
		return res, nil
	}

	if err := os.MkdirAll(t.SkillDir, 0o755); err != nil {
		return res, fmt.Errorf("creating skill directory %s: %w", t.SkillDir, err)
	}

	tmp, err := os.CreateTemp(t.SkillDir, ".SKILL.md.tmp-*")
	if err != nil {
		return res, fmt.Errorf("creating temp skill file in %s: %w", t.SkillDir, err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(want); err != nil {
		tmp.Close()
		_ = os.Remove(tmpPath)
		return res, fmt.Errorf("writing %s: %w", t.SkillFile, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		_ = os.Remove(tmpPath)
		return res, fmt.Errorf("chmod %s: %w", t.SkillFile, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return res, fmt.Errorf("closing %s: %w", t.SkillFile, err)
	}
	if err := os.Rename(tmpPath, t.SkillFile); err != nil {
		_ = os.Remove(tmpPath)
		return res, fmt.Errorf("installing %s: %w", t.SkillFile, err)
	}

	if existed {
		res.Action = "updated"
	} else {
		res.Action = "installed"
	}
	return res, nil
}

// Uninstall removes the isess skill from each selected target.
func (m *Manager) Uninstall(targets []Target) ([]ActionResult, error) {
	results := make([]ActionResult, 0, len(targets))
	for _, t := range targets {
		res, err := m.uninstallOne(t)
		if err != nil {
			return results, err
		}
		results = append(results, res)
	}
	return results, nil
}

func (m *Manager) uninstallOne(t Target) (ActionResult, error) {
	res := ActionResult{
		Agent:       t.ID,
		Account:     t.Account,
		DisplayName: t.DisplayName,
		SkillFile:   t.SkillFile,
	}

	info, err := os.Lstat(t.SkillDir)
	if errors.Is(err, os.ErrNotExist) {
		res.Action = "not installed"
		return res, nil
	}
	if err != nil {
		return res, fmt.Errorf("inspecting %s: %w", t.SkillDir, err)
	}

	if info.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(t.SkillDir); err != nil {
			return res, fmt.Errorf("removing symlink %s: %w", t.SkillDir, err)
		}
		res.Action = "removed"
		return res, nil
	}

	if err := os.Remove(t.SkillFile); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			res.Action = "not installed"
			return res, nil
		}
		return res, fmt.Errorf("removing %s: %w", t.SkillFile, err)
	}
	// Remove the skill directory only if it is now empty.
	_ = os.Remove(t.SkillDir)
	res.Action = "removed"
	return res, nil
}

// ParseSelection parses interactive prompt input (comma/space-separated 1-based
// indices or agent names/aliases, "all", "none"/"q", or empty for defaultIdx).
func (m *Manager) ParseSelection(input string, choices []Target, defaultIndices []int) ([]Target, bool, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		out := make([]Target, 0, len(defaultIndices))
		for _, idx := range defaultIndices {
			if idx >= 0 && idx < len(choices) {
				out = append(out, choices[idx])
			}
		}
		return out, false, nil
	}

	lower := strings.ToLower(trimmed)
	if lower == "none" || lower == "n" || lower == "q" || lower == "quit" || lower == "cancel" {
		return nil, true, nil
	}
	if lower == "all" || lower == "*" {
		out := make([]Target, len(choices))
		copy(out, choices)
		return out, false, nil
	}

	byKey := buildTargetIndex(choices)

	selected := make([]bool, len(choices))
	for _, tok := range splitList(trimmed) {
		if num, err := strconv.Atoi(tok); err == nil {
			if num < 1 || num > len(choices) {
				return nil, false, fmt.Errorf("selection %d out of range (1-%d)", num, len(choices))
			}
			selected[num-1] = true
			continue
		}
		idxs, ok := byKey[strings.ToLower(tok)]
		if !ok {
			return nil, false, fmt.Errorf("unknown selection %q (use numbers 1-%d, agent names, \"all\", or \"q\")", tok, len(choices))
		}
		for _, idx := range idxs {
			selected[idx] = true
		}
	}

	var out []Target
	for i, c := range choices {
		if selected[i] {
			out = append(out, c)
		}
	}
	return out, false, nil
}

func anyPathExists(paths []string) bool {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func splitList(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t'
	})
}

func expandHomeDir(p, home string) string {
	if p == "" || p[0] != '~' || home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}
