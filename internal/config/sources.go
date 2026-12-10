package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/danhper/isess/internal/model"
	"github.com/danhper/isess/internal/sessions"
)

// ParseAgentSlug normalizes a user-supplied agent name or alias to a canonical agent slug.
func ParseAgentSlug(raw string) (string, bool) {
	return model.ParseAgent(raw)
}

func (c *Config) validate() error {
	for i, s := range c.Index.Sources {
		if _, ok := ParseAgentSlug(s.Agent); !ok {
			return fmt.Errorf("index.sources[%d]: unknown agent %q (use claude, codex, cursor, antigravity)", i, s.Agent)
		}
		if len(s.AllPaths()) == 0 {
			return fmt.Errorf("index.sources[%d]: paths is required", i)
		}
	}
	switch c.Sync.Backend {
	case "", "folder", "s3":
	default:
		return fmt.Errorf("sync.backend: unsupported backend %q (supported: folder, s3)", c.Sync.Backend)
	}
	if c.Sync.Backend == "s3" {
		if c.Sync.S3.Bucket == "" {
			return fmt.Errorf("sync.s3.bucket is required when sync.backend = \"s3\"")
		}
		if strings.ContainsAny(c.Sync.S3.Bucket, "/\\ \t\r\n") {
			return fmt.Errorf("sync.s3.bucket %q must be a bucket name without slashes or whitespace (use sync.s3.prefix for key prefixes)", c.Sync.S3.Bucket)
		}
		if c.Sync.S3.Endpoint != "" {
			if err := validateEndpointURL(c.Sync.S3.Endpoint); err != nil {
				return fmt.Errorf("sync.s3.endpoint: %w", err)
			}
		}
		if c.Sync.S3.SecretAccessKey != "" && len(c.Sync.S3.SecretAccessKeyCommand) > 0 {
			return fmt.Errorf("sync.s3: cannot set both secret_access_key and secret_access_key_command")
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

func validateEndpointURL(raw string) error {
	candidate := raw
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("unsupported scheme %q (use http or https)", u.Scheme)
	}
	if u.Host == "" {
		return fmt.Errorf("missing host in %q", raw)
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
// back to env vars and OS defaults when [[index.sources]] is empty.
type ResolvedSource struct {
	Agent       string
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
	case model.AgentClaudeCode:
		for _, p := range s.ClaudeProjectsDirs {
			addIfExists(p)
		}
	case model.AgentCodex:
		for _, h := range s.CodexHomeDirs {
			addIfExists(filepath.Join(h, "sessions"))
		}
	case model.AgentCursor:
		for _, p := range s.CursorStorePaths {
			addIfExists(p)
		}
		for _, p := range s.CursorProjectsDirs {
			addIfExists(p)
		}
	case model.AgentAntigravity:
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
	case model.AgentClaudeCode:
		for _, p := range s.ClaudeProjectsDirs {
			addDirOrParent(p, filepath.Dir(p))
		}
	case model.AgentCodex:
		for _, h := range s.CodexHomeDirs {
			addDirOrParent(filepath.Join(h, "sessions"), h)
		}
	case model.AgentCursor:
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
	case model.AgentAntigravity:
		roots := append([]string(nil), s.AntigravityRoots...)
		for _, r := range s.AntigravityRoots {
			if sessions.IsAntigravityContainer(r) {
				roots = append(roots, sessions.ExpandAntigravityRoots([]string{r})...)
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
	return resolveSourcesWith(cfg, home, os.Getenv, sessions.DefaultCursorStorePath, sessions.DefaultAntigravityRoots)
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
	for _, slug := range model.AllAgents {
		out = append(out, resolveDefaultSource(slug, home, getenv, defaultCursorStore, defaultAgyRoots))
	}
	return out, nil
}

func resolveConfiguredSource(slug string, sc SourceConfig) ResolvedSource {
	rs := ResolvedSource{
		Agent:       slug,
		Account:     strings.TrimSpace(sc.Name),
		SyncEnabled: sc.SyncEnabled(),
		Configured:  true,
	}

	for _, p := range sc.AllPaths() {
		switch slug {
		case model.AgentClaudeCode:
			if filepath.Base(p) == "projects" {
				rs.ClaudeProjectsDirs = append(rs.ClaudeProjectsDirs, p)
				rs.RootDirs = append(rs.RootDirs, filepath.Dir(p))
			} else {
				rs.RootDirs = append(rs.RootDirs, p)
				rs.ClaudeProjectsDirs = append(rs.ClaudeProjectsDirs, filepath.Join(p, "projects"))
			}

		case model.AgentCodex:
			if filepath.Base(p) == "sessions" {
				parent := filepath.Dir(p)
				rs.CodexHomeDirs = append(rs.CodexHomeDirs, parent)
				rs.RootDirs = append(rs.RootDirs, parent)
			} else {
				rs.CodexHomeDirs = append(rs.CodexHomeDirs, p)
				rs.RootDirs = append(rs.RootDirs, p)
			}

		case model.AgentCursor:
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

		case model.AgentAntigravity:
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
	slug string,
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
	case model.AgentClaudeCode:
		switch {
		case strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")) != "":
			root := filepath.Clean(ExpandPathWith(strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")), home))
			rs.RootDirs = []string{root}
			rs.ClaudeProjectsDirs = []string{filepath.Join(root, "projects")}
		case home != "":
			root := filepath.Join(home, ".claude")
			rs.RootDirs = []string{root}
			rs.ClaudeProjectsDirs = []string{filepath.Join(root, "projects")}
		}

	case model.AgentCodex:
		switch {
		case strings.TrimSpace(getenv("CODEX_HOME")) != "":
			root := filepath.Clean(ExpandPathWith(strings.TrimSpace(getenv("CODEX_HOME")), home))
			rs.CodexHomeDirs = []string{root}
			rs.RootDirs = []string{root}
		case home != "":
			root := filepath.Join(home, ".codex")
			rs.CodexHomeDirs = []string{root}
			rs.RootDirs = []string{root}
		}

	case model.AgentCursor:
		if defaultCursorStore != nil {
			if def := defaultCursorStore(); def != "" {
				if _, err := os.Stat(def); err == nil {
					rs.CursorStorePaths = []string{def}
				}
			}
		}
		if home != "" {
			root := filepath.Join(home, ".cursor")
			rs.RootDirs = []string{root}
			rs.CursorProjectsDirs = []string{filepath.Join(root, "projects")}
		}

	case model.AgentAntigravity:
		if defaultAgyRoots != nil {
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
