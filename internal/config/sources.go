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

func (c *Config) validate() error {
	if _, err := c.Index.ExcludeMatchers(); err != nil {
		return err
	}
	for i, s := range c.Index.Sources {
		if _, ok := model.ParseAgent(s.Agent); !ok {
			return fmt.Errorf("index.sources[%d]: unknown agent %q (use claude, codex, cursor, antigravity)", i, s.Agent)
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
			if _, err := ParseEndpointURL(c.Sync.S3.Endpoint); err != nil {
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
		if PathWithinDir(c.Sync.Encryption.IdentityFile, c.Sync.FolderPath) {
			return fmt.Errorf("sync.encryption.identity_file (%s) must not be inside sync.folder_path (%s)",
				c.Sync.Encryption.IdentityFile, c.Sync.FolderPath)
		}
	}
	return nil
}

// ParseEndpointURL validates and normalizes an HTTP(S) S3 endpoint URL.
func ParseEndpointURL(raw string) (*url.URL, error) {
	candidate := strings.TrimRight(strings.TrimSpace(raw), "/")
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return nil, fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported scheme %q (use http or https)", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("missing host in %q", raw)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawQuery = ""
	u.Fragment = ""
	return u, nil
}

// PathWithinDir reports whether targetPath is equal to or inside dirPath.
func PathWithinDir(targetPath, dirPath string) bool {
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
	Account     string // optional account label (e.g. "work", "personal"); empty for default
	SyncEnabled bool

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
		return s.Agent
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

// WatchDirs returns the roots the daemon should watch for this source.
func (s ResolvedSource) WatchDirs() []string {
	var dirs []string
	// The watcher can follow a missing sessions directory as it appears.
	// Avoid recursively scanning the entire agent home in the meantime.
	addSessionDir := func(p string) {
		if info, err := os.Stat(filepath.Dir(p)); err == nil && info.IsDir() {
			dirs = append(dirs, p)
		}
	}

	switch s.Agent {
	case model.AgentClaudeCode:
		for _, p := range s.ClaudeProjectsDirs {
			addSessionDir(p)
		}
	case model.AgentCodex:
		for _, h := range s.CodexHomeDirs {
			addSessionDir(filepath.Join(h, "sessions"))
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
			addSessionDir(p)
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
			slug, _ := model.ParseAgent(sc.Agent)
			if len(sc.ExplicitPaths()) == 0 {
				rs := resolveDefaultSource(slug, home, noAgentEnv(getenv), defaultCursorStore, defaultAgyRoots)
				rs.Account = strings.TrimSpace(sc.Name)
				rs.SyncEnabled = sc.SyncEnabled()
				out = append(out, rs)
				continue
			}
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
	}

	for _, p := range sc.ExplicitPaths() {
		switch slug {
		case model.AgentClaudeCode:
			if filepath.Base(p) == "projects" {
				rs.ClaudeProjectsDirs = append(rs.ClaudeProjectsDirs, p)
			} else {
				rs.ClaudeProjectsDirs = append(rs.ClaudeProjectsDirs, filepath.Join(p, "projects"))
			}

		case model.AgentCodex:
			if filepath.Base(p) == "sessions" {
				rs.CodexHomeDirs = append(rs.CodexHomeDirs, filepath.Dir(p))
			} else {
				rs.CodexHomeDirs = append(rs.CodexHomeDirs, p)
			}

		case model.AgentCursor:
			if strings.HasSuffix(strings.ToLower(p), ".vscdb") {
				rs.CursorStorePaths = append(rs.CursorStorePaths, p)
			} else if filepath.Base(p) == "projects" {
				rs.CursorProjectsDirs = append(rs.CursorProjectsDirs, p)
			} else {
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
			rs.AntigravityRoots = append(rs.AntigravityRoots, p)
		}
	}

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
			rs.ClaudeProjectsDirs = []string{filepath.Join(root, "projects")}
		case home != "":
			rs.ClaudeProjectsDirs = []string{filepath.Join(home, ".claude", "projects")}
		}

	case model.AgentCodex:
		switch {
		case strings.TrimSpace(getenv("CODEX_HOME")) != "":
			rs.CodexHomeDirs = []string{filepath.Clean(ExpandPathWith(strings.TrimSpace(getenv("CODEX_HOME")), home))}
		case home != "":
			rs.CodexHomeDirs = []string{filepath.Join(home, ".codex")}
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
			rs.CursorProjectsDirs = []string{filepath.Join(home, ".cursor", "projects")}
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

// noAgentEnv hides CLAUDE_CONFIG_DIR and CODEX_HOME. A configured source
// without paths names an account, so it must resolve to the same directory in
// every process (the daemon, or a shell where one of those is set for another
// account) instead of following the caller's environment.
func noAgentEnv(getenv func(string) string) func(string) string {
	return func(k string) string {
		switch k {
		case "CLAUDE_CONFIG_DIR", "CODEX_HOME":
			return ""
		}
		return getenv(k)
	}
}

// defaultSourcePaths returns the root paths an agent uses by default on this
// machine, in the form [[index.sources]] paths take (e.g. ~/.claude rather than
// ~/.claude/projects), ignoring CLAUDE_CONFIG_DIR and CODEX_HOME. Used for
// sources configured without paths.
func defaultSourcePaths(
	slug string,
	home string,
	getenv func(string) string,
	defaultCursorStore func() string,
	defaultAgyRoots func() []string,
) []string {
	rs := resolveDefaultSource(slug, home, noAgentEnv(getenv), defaultCursorStore, defaultAgyRoots)
	var out []string
	for _, p := range rs.ClaudeProjectsDirs {
		out = append(out, filepath.Dir(p))
	}
	out = append(out, rs.CodexHomeDirs...)
	for _, p := range rs.CursorProjectsDirs {
		out = append(out, filepath.Dir(p))
	}
	out = append(out, rs.CursorStorePaths...)
	out = append(out, rs.AntigravityRoots...)
	return out
}
