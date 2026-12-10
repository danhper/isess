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
		if len(s.AllPaths()) == 0 {
			return fmt.Errorf("index.sources[%d]: paths (or path) is required", i)
		}
	}
	switch c.Sync.Encryption.Method {
	case "", "age":
	default:
		return fmt.Errorf("sync.encryption.method: unsupported method %q (supported: age)", c.Sync.Encryption.Method)
	}
	if c.Sync.Encryption.IdentityFile != "" && c.Sync.FolderPath != "" {
		if pathWithinDir(c.Sync.Encryption.IdentityFile, c.Sync.FolderPath) {
			return fmt.Errorf("sync.encryption.identity_file (%s) must not be inside sync.folder_path (%s)",
				c.Sync.Encryption.IdentityFile, c.Sync.FolderPath)
		}
	}
	return nil
}

// PathWithinDir reports whether targetPath is equal to or inside dirPath.
func PathWithinDir(targetPath, dirPath string) bool {
	return pathWithinDir(targetPath, dirPath)
}

func pathWithinDir(targetPath, dirPath string) bool {
	absTarget, err := filepath.Abs(targetPath)
	if err != nil {
		return false
	}
	absDir, err := filepath.Abs(dirPath)
	if err != nil {
		return false
	}
	absDir = evalExistingSymlinks(absDir)
	absTarget = evalExistingSymlinks(absTarget)
	rel, err := filepath.Rel(absDir, absTarget)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func evalExistingSymlinks(p string) string {
	var tail []string
	cur := p
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Join(parts...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// ResolvedSource describes one concrete local agent store after applying
// [[index.sources]] (when configured, only those sources are used) or falling
// back to legacy config fields, env vars, and OS defaults when [[index.sources]]
// is empty.
type ResolvedSource struct {
	Agent       vendors.Slug
	Account     string   // optional account label (e.g. "work", "personal"); empty for default
	RootDirs    []string // agent root directories (e.g. ~/.claude, ~/.codex, ~/.cursor) if applicable
	SyncEnabled bool
	Configured  bool // true when produced from [[index.sources]]

	ClaudeProjectsDirs []string
	CodexHomeDirs      []string
	CursorStorePaths   []string
	CursorProjectsDirs []string
	AntigravityRoots   []string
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
		for _, p := range s.ClaudeProjectsDirs {
			addIfExists(p)
		}
	case vendors.Codex:
		for _, h := range s.CodexHomeDirs {
			addIfExists(filepath.Join(h, "sessions"))
		}
	case vendors.Cursor:
		for _, p := range s.CursorStorePaths {
			addIfExists(p)
		}
		for _, p := range s.CursorProjectsDirs {
			addIfExists(p)
		}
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
		for _, p := range s.ClaudeProjectsDirs {
			addDirOrParent(p, filepath.Dir(p))
		}
	case vendors.Codex:
		for _, h := range s.CodexHomeDirs {
			addDirOrParent(filepath.Join(h, "sessions"), h)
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
		for _, p := range s.CursorProjectsDirs {
			addDirOrParent(p, filepath.Dir(p))
		}
	case vendors.Antigravity:
		// Watch containers (Orca agy-sessions) themselves so new per-session
		// roots are noticed, plus every root currently inside them.
		roots := append([]string(nil), s.AntigravityRoots...)
		for _, r := range s.AntigravityRoots {
			if agytranscript.IsContainer(r) {
				roots = append(roots, agytranscript.ExpandRoots([]string{r})...)
			}
		}
		for _, r := range roots {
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

// ResolveSources computes the ordered list of local agent sources from cfg.
// When [[index.sources]] is non-empty, ONLY those configured sources are
// returned (in config order). When [[index.sources]] is empty, default sources
// for all supported agents are returned.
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

	if len(cfg.Index.Sources) > 0 {
		out := make([]ResolvedSource, 0, len(cfg.Index.Sources))
		for _, sc := range cfg.Index.Sources {
			slug, _ := ParseAgentSlug(sc.Agent)
			out = append(out, resolveConfiguredSource(slug, sc))
		}
		return out, nil
	}

	var out []ResolvedSource
	for _, slug := range allAgents {
		out = append(out, resolveDefaultSource(slug, cfg, home, getenv, defaultCursorStore, defaultAgyRoots))
	}
	return out, nil
}

func resolveConfiguredSource(slug vendors.Slug, sc SourceConfig) ResolvedSource {
	rs := ResolvedSource{
		Agent:       slug,
		Account:     strings.TrimSpace(sc.Name),
		SyncEnabled: sc.SyncEnabled(),
		Configured:  true,
	}

	for _, p := range sc.AllPaths() {
		switch slug {
		case vendors.ClaudeCode:
			if filepath.Base(p) == "projects" {
				rs.ClaudeProjectsDirs = append(rs.ClaudeProjectsDirs, p)
				rs.RootDirs = append(rs.RootDirs, filepath.Dir(p))
			} else {
				rs.RootDirs = append(rs.RootDirs, p)
				rs.ClaudeProjectsDirs = append(rs.ClaudeProjectsDirs, filepath.Join(p, "projects"))
			}

		case vendors.Codex:
			if filepath.Base(p) == "sessions" {
				parent := filepath.Dir(p)
				rs.CodexHomeDirs = append(rs.CodexHomeDirs, parent)
				rs.RootDirs = append(rs.RootDirs, parent)
			} else {
				rs.CodexHomeDirs = append(rs.CodexHomeDirs, p)
				rs.RootDirs = append(rs.RootDirs, p)
			}

		case vendors.Cursor:
			if strings.HasSuffix(strings.ToLower(p), ".vscdb") {
				rs.CursorStorePaths = append(rs.CursorStorePaths, p)
			} else if filepath.Base(p) == "projects" {
				rs.CursorProjectsDirs = append(rs.CursorProjectsDirs, p)
				rs.RootDirs = append(rs.RootDirs, filepath.Dir(p))
			} else {
				rs.RootDirs = append(rs.RootDirs, p)
				rs.CursorProjectsDirs = append(rs.CursorProjectsDirs, filepath.Join(p, "projects"))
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
			rs.RootDirs = append(rs.RootDirs, p)
			rs.AntigravityRoots = append(rs.AntigravityRoots, p)
		}
	}

	rs.RootDirs = dedupePaths(rs.RootDirs)
	rs.ClaudeProjectsDirs = dedupePaths(rs.ClaudeProjectsDirs)
	rs.CodexHomeDirs = dedupePaths(rs.CodexHomeDirs)
	rs.CursorStorePaths = dedupePaths(rs.CursorStorePaths)
	rs.CursorProjectsDirs = dedupePaths(rs.CursorProjectsDirs)
	rs.AntigravityRoots = dedupePaths(rs.AntigravityRoots)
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
			rs.ClaudeProjectsDirs = []string{p}
			if filepath.Base(p) == "projects" {
				rs.RootDirs = []string{filepath.Dir(p)}
			} else {
				rs.RootDirs = []string{p}
			}
		case strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")) != "":
			root := filepath.Clean(expandHome(strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR"))))
			rs.RootDirs = []string{root}
			rs.ClaudeProjectsDirs = []string{filepath.Join(root, "projects")}
		case home != "":
			root := filepath.Join(home, ".claude")
			rs.RootDirs = []string{root}
			rs.ClaudeProjectsDirs = []string{filepath.Join(root, "projects")}
		}

	case vendors.Codex:
		switch {
		case cfg.Index.CodexHomeDir != "":
			root := filepath.Clean(cfg.Index.CodexHomeDir)
			rs.CodexHomeDirs = []string{root}
			rs.RootDirs = []string{root}
		case strings.TrimSpace(getenv("CODEX_HOME")) != "":
			root := filepath.Clean(expandHome(strings.TrimSpace(getenv("CODEX_HOME"))))
			rs.CodexHomeDirs = []string{root}
			rs.RootDirs = []string{root}
		case home != "":
			root := filepath.Join(home, ".codex")
			rs.CodexHomeDirs = []string{root}
			rs.RootDirs = []string{root}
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
			rs.CursorProjectsDirs = []string{p}
			if filepath.Base(p) == "projects" {
				rs.RootDirs = []string{filepath.Dir(p)}
			} else {
				rs.RootDirs = []string{p}
			}
		} else if home != "" {
			root := filepath.Join(home, ".cursor")
			rs.RootDirs = []string{root}
			rs.CursorProjectsDirs = []string{filepath.Join(root, "projects")}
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
