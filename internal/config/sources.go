package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/danhper/indexed-sessions/sessions/agytranscript"
	"github.com/danhper/indexed-sessions/sessions/cursortranscript"
	"github.com/danhper/indexed-sessions/sessions/vendors"
)

var allAgents = []vendors.Slug{
	vendors.ClaudeCode,
	vendors.Codex,
	vendors.Cursor,
	vendors.Antigravity,
}

// ParseAgentSlug normalizes a user-supplied agent name or alias to a canonical
// vendors.Slug.
func ParseAgentSlug(raw string) (vendors.Slug, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude", "claude-code", "claude_code", "claudecode":
		return vendors.ClaudeCode, true
	case "codex", "openai-codex":
		return vendors.Codex, true
	case "cursor", "cursor_ide", "cursor_cli", "cursor-cli":
		return vendors.Cursor, true
	case "agy", "antigravity", "gemini":
		return vendors.Antigravity, true
	default:
		return "", false
	}
}

func (c *Config) validate() error {
	for i, s := range c.Index.Sources {
		if _, ok := ParseAgentSlug(s.Agent); !ok {
			return fmt.Errorf("index.sources[%d]: unknown agent %q (use claude, codex, cursor, antigravity)", i, s.Agent)
		}
		if strings.TrimSpace(s.Path) == "" {
			return fmt.Errorf("index.sources[%d]: path is required", i)
		}
	}
	return nil
}

// ResolvedSource describes one concrete local agent store after applying
// [[index.sources]] overrides (which replace the default for any agent that has
// configured sources) or falling back to legacy config fields, env vars, and
// OS defaults.
type ResolvedSource struct {
	Agent       vendors.Slug
	Account     string // optional account label (e.g. "work", "personal"); empty for default
	RootDir     string // agent root directory (e.g. ~/.claude, ~/.codex, ~/.cursor) if applicable
	SyncEnabled bool
	Configured  bool // true when produced from [[index.sources]]

	ClaudeProjectsDir string
	CodexHomeDir      string
	CursorStorePaths  []string
	CursorProjectsDir string
	AntigravityRoots  []string
}

// DisplayLabel returns a human-readable identifier for this source (e.g.
// "claude_code" or "claude_code (personal)").
func (s ResolvedSource) DisplayLabel() string {
	if s.Account == "" {
		return string(s.Agent)
	}
	return fmt.Sprintf("%s (%s)", s.Agent, s.Account)
}

// DetectedPaths returns existing filesystem paths associated with this source
// for display in `isess status`.
func (s ResolvedSource) DetectedPaths() []string {
	var paths []string
	addIfExists := func(p string) {
		if p == "" {
			return
		}
		if _, err := os.Stat(p); err == nil {
			paths = append(paths, p)
		}
	}

	switch s.Agent {
	case vendors.ClaudeCode:
		addIfExists(s.ClaudeProjectsDir)
	case vendors.Codex:
		if s.CodexHomeDir != "" {
			addIfExists(filepath.Join(s.CodexHomeDir, "sessions"))
		}
	case vendors.Cursor:
		for _, p := range s.CursorStorePaths {
			addIfExists(p)
		}
		addIfExists(s.CursorProjectsDir)
	case vendors.Antigravity:
		for _, r := range s.AntigravityRoots {
			addIfExists(r)
		}
	}
	return dedupePaths(paths)
}

// WatchDirs returns existing directories that the daemon should watch with
// fsnotify for this source.
func (s ResolvedSource) WatchDirs() []string {
	var dirs []string
	addDirOrParent := func(p, fallback string) {
		if p != "" {
			if info, err := os.Stat(p); err == nil && info.IsDir() {
				dirs = append(dirs, p)
				return
			}
		}
		if fallback != "" {
			if info, err := os.Stat(fallback); err == nil && info.IsDir() {
				dirs = append(dirs, fallback)
			}
		}
	}

	switch s.Agent {
	case vendors.ClaudeCode:
		addDirOrParent(s.ClaudeProjectsDir, s.RootDir)
	case vendors.Codex:
		if s.CodexHomeDir != "" {
			addDirOrParent(filepath.Join(s.CodexHomeDir, "sessions"), s.CodexHomeDir)
		}
	case vendors.Cursor:
		for _, p := range s.CursorStorePaths {
			if info, err := os.Stat(p); err == nil {
				if info.IsDir() {
					dirs = append(dirs, p)
				} else {
					dirs = append(dirs, filepath.Dir(p))
				}
			}
		}
		addDirOrParent(s.CursorProjectsDir, s.RootDir)
	case vendors.Antigravity:
		for _, r := range s.AntigravityRoots {
			if info, err := os.Stat(r); err == nil && info.IsDir() {
				dirs = append(dirs, r)
			}
			brain := filepath.Join(r, "brain")
			if info, err := os.Stat(brain); err == nil && info.IsDir() {
				dirs = append(dirs, brain)
			}
		}
	}
	return dedupePaths(dirs)
}

// ResolveSources computes the full ordered list of local agent sources from cfg.
// If [[index.sources]] defines one or more entries for an agent, those entries
// completely replace the default source for that agent while other agents keep
// their defaults.
func ResolveSources(cfg Config) ([]ResolvedSource, error) {
	home, _ := os.UserHomeDir()
	return resolveSourcesWith(cfg, home, os.Getenv, cursortranscript.DefaultStorePath, agytranscript.DefaultRoots)
}

func resolveSourcesWith(
	cfg Config,
	home string,
	getenv func(string) string,
	defaultCursorStore func() string,
	defaultAgyRoots func() []string,
) ([]ResolvedSource, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}

	byAgent := make(map[vendors.Slug][]SourceConfig)
	for _, sc := range cfg.Index.Sources {
		slug, _ := ParseAgentSlug(sc.Agent)
		byAgent[slug] = append(byAgent[slug], sc)
	}

	var out []ResolvedSource
	for _, slug := range allAgents {
		if configured := byAgent[slug]; len(configured) > 0 {
			for _, sc := range configured {
				out = append(out, resolveConfiguredSource(slug, sc))
			}
			continue
		}
		out = append(out, resolveDefaultSource(slug, cfg, home, getenv, defaultCursorStore, defaultAgyRoots))
	}
	return out, nil
}

func resolveConfiguredSource(slug vendors.Slug, sc SourceConfig) ResolvedSource {
	p := filepath.Clean(expandHome(strings.TrimSpace(sc.Path)))
	rs := ResolvedSource{
		Agent:       slug,
		Account:     strings.TrimSpace(sc.Name),
		SyncEnabled: sc.SyncEnabled(),
		Configured:  true,
	}

	switch slug {
	case vendors.ClaudeCode:
		if filepath.Base(p) == "projects" {
			rs.ClaudeProjectsDir = p
			rs.RootDir = filepath.Dir(p)
		} else {
			rs.RootDir = p
			rs.ClaudeProjectsDir = filepath.Join(p, "projects")
		}

	case vendors.Codex:
		if filepath.Base(p) == "sessions" {
			rs.CodexHomeDir = filepath.Dir(p)
			rs.RootDir = filepath.Dir(p)
		} else {
			rs.CodexHomeDir = p
			rs.RootDir = p
		}

	case vendors.Cursor:
		if strings.HasSuffix(strings.ToLower(p), ".vscdb") {
			rs.CursorStorePaths = []string{p}
		} else if filepath.Base(p) == "projects" {
			rs.CursorProjectsDir = p
			rs.RootDir = filepath.Dir(p)
		} else {
			rs.RootDir = p
			rs.CursorProjectsDir = filepath.Join(p, "projects")
			for _, cand := range []string{
				filepath.Join(p, "state.vscdb"),
				filepath.Join(p, "globalStorage", "state.vscdb"),
				filepath.Join(p, "User", "globalStorage", "state.vscdb"),
			} {
				if isRegularFile(cand) {
					rs.CursorStorePaths = append(rs.CursorStorePaths, cand)
					break
				}
			}
		}

	case vendors.Antigravity:
		rs.RootDir = p
		rs.AntigravityRoots = []string{p}
	}

	return rs
}

func resolveDefaultSource(
	slug vendors.Slug,
	cfg Config,
	home string,
	getenv func(string) string,
	defaultCursorStore func() string,
	defaultAgyRoots func() []string,
) ResolvedSource {
	rs := ResolvedSource{
		Agent:       slug,
		SyncEnabled: true,
	}

	switch slug {
	case vendors.ClaudeCode:
		switch {
		case cfg.Index.ClaudeProjectsDir != "":
			p := filepath.Clean(cfg.Index.ClaudeProjectsDir)
			rs.ClaudeProjectsDir = p
			if filepath.Base(p) == "projects" {
				rs.RootDir = filepath.Dir(p)
			} else {
				rs.RootDir = p
			}
		case strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")) != "":
			root := filepath.Clean(expandHome(strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR"))))
			rs.RootDir = root
			rs.ClaudeProjectsDir = filepath.Join(root, "projects")
		case home != "":
			root := filepath.Join(home, ".claude")
			rs.RootDir = root
			rs.ClaudeProjectsDir = filepath.Join(root, "projects")
		}

	case vendors.Codex:
		switch {
		case cfg.Index.CodexHomeDir != "":
			root := filepath.Clean(cfg.Index.CodexHomeDir)
			rs.CodexHomeDir = root
			rs.RootDir = root
		case strings.TrimSpace(getenv("CODEX_HOME")) != "":
			root := filepath.Clean(expandHome(strings.TrimSpace(getenv("CODEX_HOME"))))
			rs.CodexHomeDir = root
			rs.RootDir = root
		case home != "":
			root := filepath.Join(home, ".codex")
			rs.CodexHomeDir = root
			rs.RootDir = root
		}

	case vendors.Cursor:
		if len(cfg.Index.CursorStorePaths) > 0 {
			rs.CursorStorePaths = append([]string(nil), cfg.Index.CursorStorePaths...)
		} else if defaultCursorStore != nil {
			if def := defaultCursorStore(); def != "" {
				if _, err := os.Stat(def); err == nil {
					rs.CursorStorePaths = []string{def}
				}
			}
		}
		if cfg.Index.CursorProjectsDir != "" {
			p := filepath.Clean(cfg.Index.CursorProjectsDir)
			rs.CursorProjectsDir = p
			if filepath.Base(p) == "projects" {
				rs.RootDir = filepath.Dir(p)
			} else {
				rs.RootDir = p
			}
		} else if home != "" {
			root := filepath.Join(home, ".cursor")
			rs.RootDir = root
			rs.CursorProjectsDir = filepath.Join(root, "projects")
		}

	case vendors.Antigravity:
		if len(cfg.Index.AntigravityRoots) > 0 {
			rs.AntigravityRoots = append([]string(nil), cfg.Index.AntigravityRoots...)
		} else if defaultAgyRoots != nil {
			rs.AntigravityRoots = defaultAgyRoots()
		}
	}

	return rs
}

func isRegularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func dedupePaths(in []string) []string {
	if len(in) <= 1 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, p := range in {
		c := filepath.Clean(p)
		if seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}
